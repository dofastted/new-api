package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupSessionTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	previous, redisEnabled := model.DB, common.RedisEnabled
	model.DB, common.RedisEnabled = db, false
	t.Cleanup(func() {
		model.DB, common.RedisEnabled = previous, redisEnabled
		_ = sqlDB.Close()
	})
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}))
	return db
}

func TestDeletedUserCookieRejected(t *testing.T) {
	db := setupSessionTestDB(t)
	user := model.User{Id: 1, Username: "tester", Role: common.RoleAdminUser, Status: common.UserStatusEnabled}
	require.NoError(t, db.Create(&user).Error)
	r := gin.New()
	r.Use(sessions.Sessions("session", cookie.NewStore([]byte("user-deletion-test"))))
	r.GET("/login", func(c *gin.Context) {
		s := sessions.Default(c)
		s.Set("id", user.Id)
		s.Set("username", user.Username)
		s.Set("status", user.Status)
		s.Set("role", user.Role)
		require.NoError(t, s.Save())
	})
	identity := func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"id": c.GetInt("id")}) }
	r.GET("/admin", AdminAuth(), identity)
	r.GET("/user", UserAuth(), identity)
	r.GET("/optional", TryUserAuth(), identity)
	r.GET("/mixed", TokenOrUserAuth(), identity)
	login := httptest.NewRecorder()
	r.ServeHTTP(login, httptest.NewRequest(http.MethodGet, "/login", nil))
	cookies := login.Result().Cookies()
	require.Len(t, cookies, 1)
	request := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("New-Api-User", "1")
		req.AddCookie(cookies[0])
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	paths := []string{"/admin", "/user", "/mixed", "/optional"}
	for _, path := range paths {
		require.JSONEq(t, `{"id":1}`, request(path).Body.String(), path)
	}
	require.NoError(t, user.Delete())
	for _, path := range paths {
		w := request(path)
		if path == "/optional" {
			assert.JSONEq(t, `{"id":0}`, w.Body.String())
		} else {
			assert.Equal(t, http.StatusUnauthorized, w.Code, path)
		}
		cleared := w.Result().Cookies()
		require.Len(t, cleared, 1, path)
		assert.Negative(t, cleared[0].MaxAge, path)
	}
}
