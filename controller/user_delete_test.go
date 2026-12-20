package controller

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDeleteUserEndpoints(t *testing.T) {
	for _, action := range []string{"self", "manage", "hard"} {
		t.Run(action, func(t *testing.T) {
			oldDB, oldLog, oldRedis := model.DB, model.LOG_DB, common.RedisEnabled
			t.Cleanup(func() { model.DB, model.LOG_DB, common.RedisEnabled = oldDB, oldLog, oldRedis })
			db := setupTokenControllerTestDB(t)
			require.NoError(t, db.AutoMigrate(&model.User{}, &model.Log{}, &model.UserOAuthBinding{}))
			u := model.User{Id: 2, Username: "testuser", Role: common.RoleCommonUser}
			u.SetAccessToken("access")
			require.NoError(t, db.Create(&u).Error)
			seedToken(t, db, u.Id, "api", "testkey")
			c, w := newAuthenticatedContext(t, http.MethodPost, "/api/user/manage", gin.H{"action": "delete", "id": u.Id}, 1)
			c.Set("role", common.RoleRootUser)
			switch action {
			case "self":
				r := gin.New()
				r.Use(sessions.Sessions("session", cookie.NewStore([]byte("delete-self-test"))))
				r.DELETE("/self", func(c *gin.Context) {
					c.Set("id", u.Id)
					sessions.Default(c).Set("id", u.Id)
					DeleteSelf(c)
				})
				r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/self", nil))
				cookies := w.Result().Cookies()
				require.Len(t, cookies, 1)
				assert.Negative(t, cookies[0].MaxAge)
			case "manage":
				ManageUser(c)
			case "hard":
				c.Params = gin.Params{{Key: "id", Value: "2"}}
				DeleteUser(c)
			}
			require.True(t, decodeAPIResponse(t, w).Success)
			var n int64
			require.NoError(t, db.Unscoped().Model(&model.Token{}).Where("user_id = ?", u.Id).Count(&n).Error)
			assert.Zero(t, n)
			_, err := model.GetUserById(u.Id, false)
			assert.Error(t, err)
		})
	}
}
