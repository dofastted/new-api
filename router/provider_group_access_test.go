package router

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/pricingruntime"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/bytedance/gopkg/util/gopool"
	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type accessTestEnv struct {
	engine   *gin.Engine
	upstream *httptest.Server
	adminID  int
	insider  int
	outsider int
	cookies  map[int][]*http.Cookie
	redis    *fakeRedisServer
}

func setupProviderGroupAccessEnv(t *testing.T, upstreamHandler http.HandlerFunc) *accessTestEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)
	require.NoError(t, i18n.Init())

	if upstreamHandler == nil {
		upstreamHandler = func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.HasSuffix(r.URL.Path, "/chat/completions"):
				_, _ = io.WriteString(w, `{"id":"chatcmpl_1","object":"chat.completion","model":"gpt-shared","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
			case strings.HasSuffix(r.URL.Path, "/ps/mcp"):
				_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":9007199254740993,"result":{}}`)
			default:
				_, _ = io.WriteString(w, `{"id":"resp_1","object":"response","status":"completed","model":"gpt-shared","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`)
			}
		}
	}
	server := httptest.NewServer(upstreamHandler)
	t.Cleanup(server.Close)

	previousDB, previousLogDB := model.DB, model.LOG_DB
	previousRedisEnabled, previousRDB := common.RedisEnabled, common.RDB
	previousMemoryCache := common.MemoryCacheEnabled
	previousSQLitePath, previousMaster := common.SQLitePath, common.IsMasterNode
	mainType, logType := common.MainDatabaseType(), common.LogDatabaseType()
	previousClient := service.GetHttpClient()
	previousRetryTimes := common.RetryTimes
	previousCooldown := setting.ChannelRateLimitCooldownSeconds
	previousSelfUse := operation_setting.SelfUseModeEnabled
	previousPayment := *operation_setting.GetPaymentSetting()
	previousGroupRatio := ratio_setting.GroupRatio2JSONString()
	previousAutoGroups := setting.AutoGroups2JsonString()
	previousUsableGroups := setting.UserUsableGroups2JSONString()

	t.Setenv("SQL_DSN", "")
	t.Setenv("LOG_SQL_DSN", "")
	t.Setenv("SQL_MAX_OPEN_CONNS", "1")
	t.Setenv("CODEX_NATIVE_CHANNEL_ID", "101")
	common.SQLitePath, common.IsMasterNode = ":memory:", false
	common.RedisEnabled, common.RDB = false, nil
	common.MemoryCacheEnabled = false
	common.RetryTimes = 1
	setting.ChannelRateLimitCooldownSeconds = 0
	operation_setting.SelfUseModeEnabled = false
	operation_setting.GetPaymentSetting().ComplianceConfirmed = true
	operation_setting.GetPaymentSetting().ComplianceTermsVersion = operation_setting.CurrentComplianceTermsVersion

	require.NoError(t, model.InitDB())
	db := model.DB
	model.LOG_DB = db
	sqlDB, err := db.DB()
	require.NoError(t, err)
	service.SetHttpClientForTest(server.Client())

	t.Cleanup(func() {
		require.Eventually(t, func() bool { return gopool.WorkerCount() == 0 }, 3*time.Second, time.Millisecond)
		model.InvalidatePricingCache()
		service.ClearChannelAffinityCacheAll()
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.RedisEnabled, common.RDB = previousRedisEnabled, previousRDB
		common.MemoryCacheEnabled = previousMemoryCache
		common.SQLitePath, common.IsMasterNode = previousSQLitePath, previousMaster
		common.SetMainDatabaseType(mainType)
		common.SetLogDatabaseType(logType)
		service.SetHttpClientForTest(previousClient)
		common.RetryTimes = previousRetryTimes
		setting.ChannelRateLimitCooldownSeconds = previousCooldown
		operation_setting.SelfUseModeEnabled = previousSelfUse
		*operation_setting.GetPaymentSetting() = previousPayment
		_ = ratio_setting.UpdateGroupRatioByJSONString(previousGroupRatio)
		_ = setting.UpdateAutoGroupsByJsonString(previousAutoGroups)
		_ = setting.UpdateUserUsableGroupsByJSONString(previousUsableGroups)
		require.NoError(t, sqlDB.Close())
	})

	require.NoError(t, db.AutoMigrate(
		&model.User{},
		&model.Token{},
		&model.Channel{},
		&model.ChannelEndpoint{},
		&model.Ability{},
		&model.Model{},
		&model.Vendor{},
		&model.ProviderGroup{},
		&model.ProviderGroupChannel{},
		&model.ProviderGroupAutoRule{},
		&model.SubscriptionPlan{},
		&model.UserSubscription{},
		&model.SubscriptionPreConsumeRecord{},
		&model.PerfMetric{},
		&model.Log{},
		&model.QuotaData{},
	))

	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1,"public-group":1,"restricted-group":1.1}`))
	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`[]`))
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default","public-group":"Public"}`))

	adminUser := model.User{
		Id:       1,
		Username: "admin",
		Role:     common.RoleAdminUser,
		Status:   common.UserStatusEnabled,
		Group:    "default",
		Quota:    1_000_000,
		AffCode:  "adm1",
	}
	insiderUser := model.User{
		Id:       2,
		Username: "insider",
		Role:     common.RoleCommonUser,
		Status:   common.UserStatusEnabled,
		Group:    "alpha-users",
		Quota:    1_000_000,
		AffCode:  "ins1",
	}
	outsiderUser := model.User{
		Id:       3,
		Username: "outsider",
		Role:     common.RoleCommonUser,
		Status:   common.UserStatusEnabled,
		Group:    "default",
		Quota:    1_000_000,
		AffCode:  "out1",
	}
	require.NoError(t, db.Create(&[]model.User{adminUser, insiderUser, outsiderUser}).Error)

	require.NoError(t, db.Create(&[]model.ProviderGroup{
		{Id: 10, Name: "public-group", DisplayName: "Public Group", Description: "Public provider group", Status: model.ProviderGroupStatusEnabled, UsageRatio: 1.0, SortOrder: 1},
		{Id: 11, Name: "restricted-group", DisplayName: "Restricted Group", Description: "Restricted provider group", Status: model.ProviderGroupStatusEnabled, UsageRatio: 1.1, SortOrder: 2},
		{Id: 12, Name: "auto", DisplayName: "Auto", Description: "Auto routing", Status: model.ProviderGroupStatusEnabled, UsageRatio: 1.0, IsAuto: true, SortOrder: 0},
	}).Error)

	require.NoError(t, db.Create(&[]model.Channel{
		{Id: 100, Type: constant.ChannelTypeOpenAI, Key: "public-upstream-key", Status: common.ChannelStatusEnabled, Name: "public-ch", BaseURL: &server.URL, Group: "public-group", Models: "gpt-shared,gpt-public-only"},
		{Id: 101, Type: constant.ChannelTypeOpenAI, Key: "restricted-upstream-key", Status: common.ChannelStatusEnabled, Name: "restricted-ch", BaseURL: &server.URL, Group: "restricted-group", Models: "gpt-shared,gpt-restricted-only"},
	}).Error)

	p1, p2 := int64(10), int64(10)
	w1, w2 := uint(10), uint(10)
	require.NoError(t, db.Create(&[]model.ProviderGroupChannel{
		{ProviderGroupId: 10, GroupName: "public-group", ChannelId: 100, Priority: &p1, Weight: &w1, RouteTypes: `["completions","responses","messages","other"]`, Enabled: true, SortOrder: 0},
		{ProviderGroupId: 11, GroupName: "restricted-group", ChannelId: 101, Priority: &p2, Weight: &w2, RouteTypes: `["completions","responses","messages","other"]`, Enabled: true, SortOrder: 0},
	}).Error)

	require.NoError(t, db.Create(&[]model.ProviderGroupAutoRule{
		{RouteType: model.ProviderRouteTypeResponses, CandidateGroup: "restricted-group", SortOrder: 0, Enabled: true},
		{RouteType: model.ProviderRouteTypeResponses, CandidateGroup: "public-group", SortOrder: 1, Enabled: true},
		{RouteType: model.ProviderRouteTypeCompletions, CandidateGroup: "restricted-group", SortOrder: 0, Enabled: true},
		{RouteType: model.ProviderRouteTypeCompletions, CandidateGroup: "public-group", SortOrder: 1, Enabled: true},
		{RouteType: model.ProviderRouteTypeOther, CandidateGroup: "restricted-group", SortOrder: 0, Enabled: true},
		{RouteType: model.ProviderRouteTypeOther, CandidateGroup: "public-group", SortOrder: 1, Enabled: true},
	}).Error)

	require.NoError(t, model.RebuildAbilitiesFromProviderGroups())

	// Publish deterministic pricing for shared, public-only, and restricted-only models.
	perReqConfig := `{"schema_version":1,"mode":"per-request","price":0.1}`
	policyJSON := `{"schema_version":1}`
	hashOf := func(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }
	prevPricing := pricingruntime.Global.SwapForTest(&pricingruntime.PricingGeneration{
		Revision: 1, OfficialSnapshotID: "test", BuiltFromInputsHash: "test",
		ExactAliases: map[string]string{}, PatternAliases: []pricingruntime.AliasBinding{},
		Prices: map[string]pricingruntime.ResolvedPrice{
			"gpt-shared":          {CanonicalModelID: "gpt-shared", Authority: pricingruntime.AuthorityOfficial, ConfigJSON: perReqConfig, ConfigHash: hashOf(perReqConfig)},
			"gpt-public-only":     {CanonicalModelID: "gpt-public-only", Authority: pricingruntime.AuthorityOfficial, ConfigJSON: perReqConfig, ConfigHash: hashOf(perReqConfig)},
			"gpt-restricted-only": {CanonicalModelID: "gpt-restricted-only", Authority: pricingruntime.AuthorityOfficial, ConfigJSON: perReqConfig, ConfigHash: hashOf(perReqConfig)},
		},
		ModifierPolicies: map[string]pricingruntime.ModifierPolicy{
			model.BillingModifierPolicyKeyDefault: {PolicyKey: model.BillingModifierPolicyKeyDefault, SchemaVersion: 1, PolicyJSON: policyJSON, PolicyHash: hashOf(policyJSON)},
		},
	})
	t.Cleanup(func() { pricingruntime.Global.RestoreForTest(prevPricing) })
	model.InvalidatePricingCache()

	common.MemoryCacheEnabled = true
	model.InitChannelCache()

	engine := gin.New()
	engine.Use(sessions.Sessions("session", cookie.NewStore([]byte("provider-group-access-test-secret"))))
	engine.GET("/test-login/:id", func(c *gin.Context) {
		uid, _ := strconv.Atoi(c.Param("id"))
		var user model.User
		if err := model.DB.First(&user, uid).Error; err != nil {
			c.Status(http.StatusNotFound)
			return
		}
		sess := sessions.Default(c)
		sess.Set("id", user.Id)
		sess.Set("username", user.Username)
		sess.Set("role", user.Role)
		sess.Set("status", user.Status)
		sess.Set("group", user.Group)
		require.NoError(t, sess.Save())
		c.Status(http.StatusNoContent)
	})
	SetApiRouter(engine)
	SetRelayRouter(engine)

	env := &accessTestEnv{
		engine:   engine,
		upstream: server,
		adminID:  adminUser.Id,
		insider:  insiderUser.Id,
		outsider: outsiderUser.Id,
		cookies:  make(map[int][]*http.Cookie),
	}
	for _, uid := range []int{adminUser.Id, insiderUser.Id, outsiderUser.Id} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/test-login/%d", uid), nil)
		engine.ServeHTTP(rec, req)
		require.Equal(t, http.StatusNoContent, rec.Code)
		env.cookies[uid] = rec.Result().Cookies()
	}

	return env
}

func (e *accessTestEnv) doSession(t *testing.T, userID int, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := common.Marshal(body)
		require.NoError(t, err)
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if userID > 0 {
		req.Header.Set("New-Api-User", strconv.Itoa(userID))
		for _, c := range e.cookies[userID] {
			req.AddCookie(c)
		}
	}
	rec := httptest.NewRecorder()
	e.engine.ServeHTTP(rec, req)
	return rec
}

func (e *accessTestEnv) doToken(t *testing.T, tokenKey, method, path string, body string) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer sk-"+tokenKey)
	rec := httptest.NewRecorder()
	e.engine.ServeHTTP(rec, req)
	return rec
}

func (e *accessTestEnv) setAllowedUserGroups(t *testing.T, groupID int, allowed []string) {
	t.Helper()
	rec := e.doSession(t, e.adminID, http.MethodPut, fmt.Sprintf("/api/provider-group/%d/configuration", groupID), map[string]any{
		"metadata": map[string]any{
			"display_name":        "Restricted Group",
			"description":         "Restricted provider group",
			"status":              model.ProviderGroupStatusEnabled,
			"usage_ratio":         1.1,
			"allowed_user_groups": allowed,
		},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp struct {
		Success bool `json:"success"`
		Data    struct {
			Group struct {
				AllowedUserGroups []string `json:"allowed_user_groups"`
			} `json:"group"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &resp))
	require.True(t, resp.Success, rec.Body.String())
	require.Equal(t, allowed, resp.Data.Group.AllowedUserGroups)
}

func (e *accessTestEnv) createToken(t *testing.T, userID int, key, group string, quota int) model.Token {
	t.Helper()
	tok := model.Token{
		UserId:      userID,
		Name:        "tok-" + key,
		Key:         key,
		Status:      common.TokenStatusEnabled,
		Group:       group,
		RemainQuota: quota,
		ExpiredTime: -1,
	}
	require.NoError(t, model.DB.Create(&tok).Error)
	return tok
}

// fakeRedisServer is an in-process RESP server supporting the hash/key subset
// used by model/user_cache.go so user-group cache invalidation and stale-cache
// bypass are verified deterministically without an external Redis daemon.
type fakeRedisServer struct {
	listener net.Listener
	mu       sync.Mutex
	hashes   map[string]map[string]string
	ttls     map[string]int64
}

func startFakeRedisServer(t *testing.T) (*fakeRedisServer, *redis.Client) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := &fakeRedisServer{
		listener: ln,
		hashes:   make(map[string]map[string]string),
		ttls:     make(map[string]int64),
	}
	go s.serve()
	client := redis.NewClient(&redis.Options{Addr: ln.Addr().String()})
	t.Cleanup(func() {
		_ = client.Close()
		_ = ln.Close()
	})
	return s, client
}

func (s *fakeRedisServer) setHash(key string, fields map[string]string, ttl int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	copied := make(map[string]string, len(fields))
	for k, v := range fields {
		copied[k] = v
	}
	s.hashes[key] = copied
	s.ttls[key] = ttl
}

func (s *fakeRedisServer) getHashField(key, field string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h, ok := s.hashes[key]
	if !ok {
		return "", false
	}
	v, ok := h[field]
	return v, ok
}

func (s *fakeRedisServer) serve() {
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return
		}
		go s.handleConn(conn)
	}
}

func (s *fakeRedisServer) handleConn(conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	w := bufio.NewWriter(conn)
	inMulti := false
	var queued [][]string
	for {
		args, err := readRESPArray(r)
		if err != nil || len(args) == 0 {
			return
		}
		cmd := strings.ToUpper(args[0])
		if cmd == "MULTI" {
			inMulti = true
			queued = nil
			_, _ = w.WriteString("+OK\r\n")
			_ = w.Flush()
			continue
		}
		if cmd == "EXEC" {
			inMulti = false
			_, _ = fmt.Fprintf(w, "*%d\r\n", len(queued))
			for _, q := range queued {
				s.writeCommandReply(w, q)
			}
			queued = nil
			_ = w.Flush()
			continue
		}
		if inMulti {
			queued = append(queued, args)
			_, _ = w.WriteString("+QUEUED\r\n")
			_ = w.Flush()
			continue
		}
		s.writeCommandReply(w, args)
		_ = w.Flush()
	}
}

func (s *fakeRedisServer) writeCommandReply(w *bufio.Writer, args []string) {
	cmd := strings.ToUpper(args[0])
	s.mu.Lock()
	defer s.mu.Unlock()
	switch cmd {
	case "PING":
		_, _ = w.WriteString("+PONG\r\n")
	case "HSET":
		if len(args) < 4 {
			_, _ = w.WriteString("-ERR wrong number of arguments\r\n")
			return
		}
		key := args[1]
		if s.hashes[key] == nil {
			s.hashes[key] = make(map[string]string)
		}
		added := 0
		for i := 2; i+1 < len(args); i += 2 {
			if _, exists := s.hashes[key][args[i]]; !exists {
				added++
			}
			s.hashes[key][args[i]] = args[i+1]
		}
		_, _ = fmt.Fprintf(w, ":%d\r\n", added)
	case "HGETALL":
		key := args[1]
		h := s.hashes[key]
		_, _ = fmt.Fprintf(w, "*%d\r\n", len(h)*2)
		for k, v := range h {
			writeRESPBulk(w, k)
			writeRESPBulk(w, v)
		}
	case "EXPIRE":
		key := args[1]
		ttl, _ := strconv.ParseInt(args[2], 10, 64)
		if _, ok := s.hashes[key]; ok {
			s.ttls[key] = ttl
			_, _ = w.WriteString(":1\r\n")
		} else {
			_, _ = w.WriteString(":0\r\n")
		}
	case "TTL":
		key := args[1]
		if _, ok := s.hashes[key]; !ok {
			_, _ = w.WriteString(":-2\r\n")
			return
		}
		ttl := s.ttls[key]
		if ttl <= 0 {
			ttl = 300
		}
		_, _ = fmt.Fprintf(w, ":%d\r\n", ttl)
	case "DEL":
		deleted := 0
		for _, key := range args[1:] {
			if _, ok := s.hashes[key]; ok {
				delete(s.hashes, key)
				delete(s.ttls, key)
				deleted++
			}
		}
		_, _ = fmt.Fprintf(w, ":%d\r\n", deleted)
	case "HINCRBY":
		key, field := args[1], args[2]
		delta, _ := strconv.ParseInt(args[3], 10, 64)
		if s.hashes[key] == nil {
			s.hashes[key] = make(map[string]string)
		}
		cur, _ := strconv.ParseInt(s.hashes[key][field], 10, 64)
		cur += delta
		s.hashes[key][field] = strconv.FormatInt(cur, 10)
		_, _ = fmt.Fprintf(w, ":%d\r\n", cur)
	case "EXISTS":
		count := 0
		for _, key := range args[1:] {
			if _, ok := s.hashes[key]; ok {
				count++
			}
		}
		_, _ = fmt.Fprintf(w, ":%d\r\n", count)
	default:
		_, _ = w.WriteString("+OK\r\n")
	}
}

func readRESPArray(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimRight(line, "\r\n")
	if !strings.HasPrefix(line, "*") {
		return nil, fmt.Errorf("expected array, got %q", line)
	}
	count, err := strconv.Atoi(line[1:])
	if err != nil {
		return nil, err
	}
	args := make([]string, 0, count)
	for i := 0; i < count; i++ {
		hdr, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		hdr = strings.TrimRight(hdr, "\r\n")
		n, err := strconv.Atoi(hdr[1:])
		if err != nil {
			return nil, err
		}
		buf := make([]byte, n+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		args = append(args, string(buf[:n]))
	}
	return args, nil
}

func writeRESPBulk(w *bufio.Writer, s string) {
	_, _ = fmt.Fprintf(w, "$%d\r\n%s\r\n", len(s), s)
}

func TestProviderGroupAllowedUserGroupsEmptyPreservesPublicBehavior(t *testing.T) {
	env := setupProviderGroupAccessEnv(t, nil)
	env.createToken(t, env.outsider, "tokopenrestricted", "restricted-group", 500_000)

	// Unauthenticated pricing sees both groups when allowed_user_groups is empty.
	rec := env.doSession(t, 0, http.MethodGet, "/api/pricing", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var pricingResp struct {
		Success     bool               `json:"success"`
		UsableGroup map[string]string  `json:"usable_group"`
		GroupRatio  map[string]float64 `json:"group_ratio"`
		AutoGroups  []string           `json:"auto_groups"`
	}
	require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &pricingResp))
	assert.Contains(t, pricingResp.UsableGroup, "restricted-group")
	assert.Contains(t, pricingResp.UsableGroup, "public-group")
	assert.Equal(t, 1.1, pricingResp.GroupRatio["restricted-group"])
	assert.Contains(t, pricingResp.AutoGroups, "restricted-group")

	// Outsider sees restricted-group in /api/user/self/groups and can create tokens and relay.
	groupsRec := env.doSession(t, env.outsider, http.MethodGet, "/api/user/self/groups", nil)
	require.Equal(t, http.StatusOK, groupsRec.Code)
	var groupsResp struct {
		Data map[string]any `json:"data"`
	}
	require.NoError(t, common.Unmarshal(groupsRec.Body.Bytes(), &groupsResp))
	assert.Contains(t, groupsResp.Data, "restricted-group")

	createRec := env.doSession(t, env.outsider, http.MethodPost, "/api/token/", map[string]any{
		"name":            "open-token",
		"group":           "restricted-group",
		"unlimited_quota": true,
		"expired_time":    -1,
	})
	require.Equal(t, http.StatusOK, createRec.Code)
	var createResp struct {
		Success bool `json:"success"`
	}
	require.NoError(t, common.Unmarshal(createRec.Body.Bytes(), &createResp))
	assert.True(t, createResp.Success)

	relayRec := env.doToken(t, "tokopenrestricted", http.MethodPost, "/v1/responses", `{"model":"gpt-shared","input":"hi","stream":false}`)
	assert.Equal(t, http.StatusOK, relayRec.Code, relayRec.Body.String())
}

func TestProviderGroupAllowedUserGroupsVisibilityAcrossListsPricingModelsSubscriptionsAndAdmin(t *testing.T) {
	env := setupProviderGroupAccessEnv(t, nil)
	env.setAllowedUserGroups(t, 11, []string{"alpha-users"})

	// Seed subscription plans: unrestricted, mixed, and restricted-only.
	require.NoError(t, model.DB.Create(&[]model.SubscriptionPlan{
		{Id: 1, Title: "All Plan", PriceAmount: 10, Enabled: true, ProviderGroups: nil},
		{Id: 2, Title: "Mixed Plan", PriceAmount: 20, Enabled: true, ProviderGroups: model.NewJSONStringList([]string{"public-group", "restricted-group"})},
		{Id: 3, Title: "Private Plan", PriceAmount: 30, Enabled: true, ProviderGroups: model.NewJSONStringList([]string{"restricted-group"})},
	}).Error)

	// Seed perf metrics for both groups.
	now := time.Now().Unix()
	require.NoError(t, model.DB.Create(&[]model.PerfMetric{
		{ModelName: "gpt-shared", Group: "public-group", BucketTs: now, RequestCount: 1, SuccessCount: 1, TotalLatencyMs: 100, TtftSumMs: 50, TtftCount: 1, OutputTokens: 10, GenerationMs: 100},
		{ModelName: "gpt-shared", Group: "restricted-group", BucketTs: now, RequestCount: 1, SuccessCount: 1, TotalLatencyMs: 80, TtftSumMs: 40, TtftCount: 1, OutputTokens: 10, GenerationMs: 80},
	}).Error)

	// 1. Group lists: /api/user/self/groups and /api/user/groups (logged in & unauthenticated).
	checkGroupList := func(userID int, path string, wantRestricted bool) {
		rec := env.doSession(t, userID, http.MethodGet, path, nil)
		require.Equal(t, http.StatusOK, rec.Code, path)
		var resp struct {
			Data map[string]map[string]any `json:"data"`
		}
		require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Contains(t, resp.Data, "public-group")
		if wantRestricted {
			require.Contains(t, resp.Data, "restricted-group")
			assert.Equal(t, 1.1, resp.Data["restricted-group"]["ratio"])
		} else {
			assert.NotContains(t, resp.Data, "restricted-group")
		}
	}
	checkGroupList(0, "/api/user/groups", false)
	checkGroupList(env.outsider, "/api/user/groups", false)
	checkGroupList(env.outsider, "/api/user/self/groups", false)
	checkGroupList(env.insider, "/api/user/groups", true)
	checkGroupList(env.insider, "/api/user/self/groups", true)

	// 2. Pricing: unauthenticated, outsider, and insider.
	checkPricing := func(userID int, wantRestricted bool) {
		rec := env.doSession(t, userID, http.MethodGet, "/api/pricing", nil)
		require.Equal(t, http.StatusOK, rec.Code)
		var resp struct {
			Data        []model.Pricing    `json:"data"`
			UsableGroup map[string]string  `json:"usable_group"`
			GroupRatio  map[string]float64 `json:"group_ratio"`
			AutoGroups  []string           `json:"auto_groups"`
		}
		require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &resp))

		modelsByName := make(map[string]model.Pricing, len(resp.Data))
		for _, item := range resp.Data {
			modelsByName[item.ModelName] = item
		}
		assert.Contains(t, resp.UsableGroup, "public-group")
		assert.Contains(t, modelsByName, "gpt-public-only")
		require.Contains(t, modelsByName, "gpt-shared")

		if wantRestricted {
			assert.Contains(t, resp.UsableGroup, "restricted-group")
			assert.Equal(t, 1.1, resp.GroupRatio["restricted-group"])
			assert.Contains(t, resp.AutoGroups, "restricted-group")
			assert.Contains(t, modelsByName, "gpt-restricted-only")
			assert.Contains(t, modelsByName["gpt-shared"].EnableGroup, "restricted-group")
		} else {
			assert.NotContains(t, resp.UsableGroup, "restricted-group")
			assert.NotContains(t, resp.GroupRatio, "restricted-group")
			assert.NotContains(t, resp.AutoGroups, "restricted-group")
			assert.NotContains(t, modelsByName, "gpt-restricted-only")
			assert.NotContains(t, modelsByName["gpt-shared"].EnableGroup, "restricted-group")
			assert.Contains(t, modelsByName["gpt-shared"].EnableGroup, "public-group")
		}
	}
	checkPricing(0, false)
	checkPricing(env.outsider, false)
	checkPricing(env.insider, true)

	// 3. Perf metrics on pricing page: unauthenticated and outsider must not see restricted-group.
	for _, tc := range []struct {
		userID int
		want   bool
	}{
		{0, false},
		{env.outsider, false},
		{env.insider, true},
	} {
		rec := env.doSession(t, tc.userID, http.MethodGet, "/api/perf-metrics?model=gpt-shared&hours=24", nil)
		require.Equal(t, http.StatusOK, rec.Code)
		var resp struct {
			Data struct {
				Groups []struct {
					Group string `json:"group"`
				} `json:"groups"`
			} `json:"data"`
		}
		require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &resp))
		var seen []string
		for _, g := range resp.Data.Groups {
			seen = append(seen, g.Group)
		}
		if tc.want {
			assert.Contains(t, seen, "restricted-group")
		} else {
			assert.NotContains(t, seen, "restricted-group")
		}
	}

	// 4. Available models: /api/user/models and /v1/models (auto and direct token).
	outsiderModelsRec := env.doSession(t, env.outsider, http.MethodGet, "/api/user/models", nil)
	require.Equal(t, http.StatusOK, outsiderModelsRec.Code)
	var outsiderModels struct {
		Data []string `json:"data"`
	}
	require.NoError(t, common.Unmarshal(outsiderModelsRec.Body.Bytes(), &outsiderModels))
	assert.Contains(t, outsiderModels.Data, "gpt-public-only")
	assert.NotContains(t, outsiderModels.Data, "gpt-restricted-only")

	insiderModelsRec := env.doSession(t, env.insider, http.MethodGet, "/api/user/models", nil)
	require.Equal(t, http.StatusOK, insiderModelsRec.Code)
	var insiderModels struct {
		Data []string `json:"data"`
	}
	require.NoError(t, common.Unmarshal(insiderModelsRec.Body.Bytes(), &insiderModels))
	assert.Contains(t, insiderModels.Data, "gpt-public-only")
	assert.Contains(t, insiderModels.Data, "gpt-restricted-only")

	env.createToken(t, env.outsider, "outsiderauto", "auto", 500_000)
	env.createToken(t, env.outsider, "outsiderrestricted", "restricted-group", 500_000)
	env.createToken(t, env.insider, "insiderauto", "auto", 500_000)
	env.createToken(t, env.insider, "insiderrestricted", "restricted-group", 500_000)

	v1OutsiderAuto := env.doToken(t, "outsiderauto", http.MethodGet, "/v1/models", "")
	require.Equal(t, http.StatusOK, v1OutsiderAuto.Code)
	assert.NotContains(t, v1OutsiderAuto.Body.String(), "gpt-restricted-only")
	assert.Contains(t, v1OutsiderAuto.Body.String(), "gpt-public-only")

	v1OutsiderDirect := env.doToken(t, "outsiderrestricted", http.MethodGet, "/v1/models", "")
	assert.Equal(t, http.StatusForbidden, v1OutsiderDirect.Code)

	v1InsiderAuto := env.doToken(t, "insiderauto", http.MethodGet, "/v1/models", "")
	require.Equal(t, http.StatusOK, v1InsiderAuto.Code)
	assert.Contains(t, v1InsiderAuto.Body.String(), "gpt-restricted-only")

	v1InsiderDirect := env.doToken(t, "insiderrestricted", http.MethodGet, "/v1/models", "")
	require.Equal(t, http.StatusOK, v1InsiderDirect.Code)
	assert.Contains(t, v1InsiderDirect.Body.String(), "gpt-restricted-only")

	// 5. Subscription plans: restricted group must not appear for outsiders.
	outsiderPlansRec := env.doSession(t, env.outsider, http.MethodGet, "/api/subscription/plans", nil)
	require.Equal(t, http.StatusOK, outsiderPlansRec.Code)
	var plansResp struct {
		Data []struct {
			Plan struct {
				Id             int      `json:"id"`
				Title          string   `json:"title"`
				ProviderGroups []string `json:"provider_groups"`
			} `json:"plan"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(outsiderPlansRec.Body.Bytes(), &plansResp))
	outsiderPlans := map[int][]string{}
	for _, item := range plansResp.Data {
		outsiderPlans[item.Plan.Id] = item.Plan.ProviderGroups
	}
	assert.Contains(t, outsiderPlans, 1)
	assert.Equal(t, []string{"public-group"}, outsiderPlans[2])
	assert.NotContains(t, outsiderPlans, 3)

	insiderPlansRec := env.doSession(t, env.insider, http.MethodGet, "/api/subscription/plans", nil)
	require.Equal(t, http.StatusOK, insiderPlansRec.Code)
	plansResp.Data = nil
	require.NoError(t, common.Unmarshal(insiderPlansRec.Body.Bytes(), &plansResp))
	insiderPlans := map[int][]string{}
	for _, item := range plansResp.Data {
		insiderPlans[item.Plan.Id] = item.Plan.ProviderGroups
	}
	assert.Contains(t, insiderPlans, 1)
	assert.Equal(t, []string{"public-group", "restricted-group"}, insiderPlans[2])
	assert.Equal(t, []string{"restricted-group"}, insiderPlans[3])

	// 6. Admin in dashboard always sees and can edit restricted group even when admin's user group is default.
	adminListRec := env.doSession(t, env.adminID, http.MethodGet, "/api/provider-group/", nil)
	require.Equal(t, http.StatusOK, adminListRec.Code)
	assert.Contains(t, adminListRec.Body.String(), `"restricted-group"`)
	assert.Contains(t, adminListRec.Body.String(), `"alpha-users"`)

	// Admin user-groups suggestion endpoint includes known user groups.
	userGroupsRec := env.doSession(t, env.adminID, http.MethodGet, "/api/provider-group/user-groups", nil)
	require.Equal(t, http.StatusOK, userGroupsRec.Code)
	assert.Contains(t, userGroupsRec.Body.String(), `"alpha-users"`)
	assert.Contains(t, userGroupsRec.Body.String(), `"default"`)

	// Multi-group allowlist via PUT /api/provider-group/:id allows both listed user groups.
	putRec := env.doSession(t, env.adminID, http.MethodPut, "/api/provider-group/11", map[string]any{
		"display_name":        "Restricted Group",
		"description":         "Restricted provider group",
		"status":              model.ProviderGroupStatusEnabled,
		"usage_ratio":         1.1,
		"allowed_user_groups": []string{"alpha-users", "beta-users"},
	})
	require.Equal(t, http.StatusOK, putRec.Code, putRec.Body.String())
	assert.Contains(t, putRec.Body.String(), `"beta-users"`)

	require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", env.outsider).Update("group", "beta-users").Error)
	checkGroupList(env.outsider, "/api/user/self/groups", true)
	require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", env.outsider).Update("group", "default").Error)
	checkGroupList(env.outsider, "/api/user/self/groups", false)
}

func TestProviderGroupAllowedUserGroupsTokenCRUDRelayPlaygroundAndNoBilling(t *testing.T) {
	var upstreamAuths []string
	env := setupProviderGroupAccessEnv(t, func(w http.ResponseWriter, r *http.Request) {
		upstreamAuths = append(upstreamAuths, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/chat/completions") {
			_, _ = io.WriteString(w, `{"id":"chatcmpl_1","object":"chat.completion","model":"gpt-shared","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"resp_1","object":"response","status":"completed","model":"gpt-shared","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`)
	})
	env.setAllowedUserGroups(t, 11, []string{"alpha-users"})

	// 1. Create token: outsider rejected, insider allowed.
	outsiderCreate := env.doSession(t, env.outsider, http.MethodPost, "/api/token/", map[string]any{
		"name":            "blocked-tok",
		"group":           "restricted-group",
		"unlimited_quota": true,
		"expired_time":    -1,
	})
	require.Equal(t, http.StatusOK, outsiderCreate.Code)
	var apiResp struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	require.NoError(t, common.Unmarshal(outsiderCreate.Body.Bytes(), &apiResp))
	assert.False(t, apiResp.Success)
	assert.Contains(t, apiResp.Message, "无权")

	insiderCreate := env.doSession(t, env.insider, http.MethodPost, "/api/token/", map[string]any{
		"name":            "allowed-tok",
		"group":           "restricted-group",
		"unlimited_quota": true,
		"expired_time":    -1,
	})
	require.Equal(t, http.StatusOK, insiderCreate.Code)
	apiResp = struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}{}
	require.NoError(t, common.Unmarshal(insiderCreate.Body.Bytes(), &apiResp))
	assert.True(t, apiResp.Success, insiderCreate.Body.String())

	// 2. Edit token: outsider cannot switch an existing public token to restricted-group.
	outsiderPublicTok := env.createToken(t, env.outsider, "outsiderpubedit", "public-group", 500_000)
	outsiderEdit := env.doSession(t, env.outsider, http.MethodPut, "/api/token/", map[string]any{
		"id":              outsiderPublicTok.Id,
		"name":            "outsider-pub-edit",
		"group":           "restricted-group",
		"unlimited_quota": true,
		"expired_time":    -1,
	})
	require.Equal(t, http.StatusOK, outsiderEdit.Code)
	apiResp = struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}{}
	require.NoError(t, common.Unmarshal(outsiderEdit.Body.Bytes(), &apiResp))
	assert.False(t, apiResp.Success)
	assert.Contains(t, apiResp.Message, "无权")

	// 3. Existing token already bound to restricted-group: outsider gets 403, clear Chinese error, zero billing (wallet, token, and subscription)!
	outsiderPreBound := env.createToken(t, env.outsider, "outsiderprebound", "restricted-group", 500_000)
	outsiderSub := model.UserSubscription{
		UserId:         env.outsider,
		PlanId:         1,
		AmountTotal:    500_000,
		AmountUsed:     0,
		StartTime:      time.Now().Add(-time.Hour).Unix(),
		EndTime:        time.Now().Add(time.Hour).Unix(),
		Status:         "active",
		ProviderGroups: model.NewJSONStringList([]string{"restricted-group"}),
	}
	require.NoError(t, model.DB.Create(&outsiderSub).Error)
	var beforeUser model.User
	require.NoError(t, model.DB.First(&beforeUser, env.outsider).Error)

	blockedRelay := env.doToken(t, outsiderPreBound.Key, http.MethodPost, "/v1/responses", `{"model":"gpt-shared","input":"hi","stream":false}`)
	assert.Equal(t, http.StatusForbidden, blockedRelay.Code, blockedRelay.Body.String())
	assert.Contains(t, blockedRelay.Body.String(), "无权")
	assert.Empty(t, upstreamAuths, "blocked request must never reach upstream")

	var afterUser model.User
	require.NoError(t, model.DB.First(&afterUser, env.outsider).Error)
	assert.Equal(t, beforeUser.Quota, afterUser.Quota, "blocked request must not deduct user wallet quota")
	var afterTok model.Token
	require.NoError(t, model.DB.First(&afterTok, outsiderPreBound.Id).Error)
	assert.Equal(t, outsiderPreBound.RemainQuota, afterTok.RemainQuota, "blocked request must not deduct token quota")
	var afterSub model.UserSubscription
	require.NoError(t, model.DB.First(&afterSub, outsiderSub.Id).Error)
	assert.Equal(t, int64(0), afterSub.AmountUsed, "blocked request must not deduct subscription quota")

	// 4. Playground: outsider blocked with 403 and zero billing; insider allowed.
	pgOutsider := env.doSession(t, env.outsider, http.MethodPost, "/pg/chat/completions", map[string]any{
		"model":    "gpt-shared",
		"group":    "restricted-group",
		"messages": []map[string]string{{"role": "user", "content": "hi"}},
	})
	assert.Equal(t, http.StatusForbidden, pgOutsider.Code, pgOutsider.Body.String())
	assert.Contains(t, pgOutsider.Body.String(), "无权")
	assert.Empty(t, upstreamAuths)

	pgInsider := env.doSession(t, env.insider, http.MethodPost, "/pg/chat/completions", map[string]any{
		"model":    "gpt-shared",
		"group":    "restricted-group",
		"messages": []map[string]string{{"role": "user", "content": "hi"}},
	})
	assert.Equal(t, http.StatusOK, pgInsider.Code, pgInsider.Body.String())
	assert.Equal(t, []string{"Bearer restricted-upstream-key"}, upstreamAuths)

	// 5. Insider using bound restricted token succeeds and applies 1.1 ratio.
	upstreamAuths = nil
	insiderTok := env.createToken(t, env.insider, "insiderbound", "restricted-group", 500_000)
	var beforeInsider model.User
	require.NoError(t, model.DB.First(&beforeInsider, env.insider).Error)

	allowedRelay := env.doToken(t, insiderTok.Key, http.MethodPost, "/v1/responses", `{"model":"gpt-shared","input":"hi","stream":false}`)
	assert.Equal(t, http.StatusOK, allowedRelay.Code, allowedRelay.Body.String())
	assert.Equal(t, []string{"Bearer restricted-upstream-key"}, upstreamAuths)

	var afterInsider model.User
	require.NoError(t, model.DB.First(&afterInsider, env.insider).Error)
	// Per-request price 0.1 * QuotaPerUnit(500000) * groupRatio(1.1) = 55000.
	expectedDeduct := int(0.1 * common.QuotaPerUnit * 1.1)
	assert.Equal(t, expectedDeduct, beforeInsider.Quota-afterInsider.Quota, "insider billing must keep group ratio 1.1")
}

func TestProviderGroupAllowedUserGroupsAutoRoutingCrossGroupRetryAffinityAndCodexNative(t *testing.T) {
	var failPublic atomic.Bool
	var attempts []string
	var mu sync.Mutex
	env := setupProviderGroupAccessEnv(t, func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		mu.Lock()
		attempts = append(attempts, auth)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if failPublic.Load() && auth == "Bearer public-upstream-key" {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":{"message":"public overloaded","type":"upstream_error"}}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/ps/mcp") {
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":9007199254740993,"result":{}}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"resp_1","object":"response","status":"completed","model":"gpt-shared","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`)
	})
	env.setAllowedUserGroups(t, 11, []string{"alpha-users"})

	env.createToken(t, env.outsider, "outsiderautor", "auto", 500_000)
	env.createToken(t, env.insider, "insiderautor", "auto", 500_000)
	env.createToken(t, env.outsider, "outsiderrestrictedr", "restricted-group", 500_000)

	// 1. Auto order is [restricted-group, public-group]: outsider skips restricted-group and hits public-group.
	res := env.doToken(t, "outsiderautor", http.MethodPost, "/v1/responses", `{"model":"gpt-shared","input":"hi","stream":false}`)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	assert.Equal(t, []string{"Bearer public-upstream-key"}, attempts)

	// 2. Insider with auto hits restricted-group first, recording channel affinity on channel 101.
	attempts = nil
	affinityBody := `{"model":"gpt-shared","input":"hi","stream":false,"prompt_cache_key":"affinity-key-1"}`
	res = env.doToken(t, "insiderautor", http.MethodPost, "/v1/responses", affinityBody)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	assert.Equal(t, []string{"Bearer restricted-upstream-key"}, attempts)

	// 3. Move insider out of alpha-users to default: channel affinity must NOT reuse channel 101!
	require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", env.insider).Update("group", "default").Error)
	attempts = nil
	res = env.doToken(t, "insiderautor", http.MethodPost, "/v1/responses", affinityBody)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	assert.Equal(t, []string{"Bearer public-upstream-key"}, attempts, "channel affinity must not reuse restricted channel after user leaves allowed group")

	// Move insider back to alpha-users for retry + codex native tests.
	require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", env.insider).Update("group", "alpha-users").Error)

	// 4. Cross-group retry: reorder auto rules to [public-group, restricted-group] and fail public-group with 503.
	require.NoError(t, model.DB.Where("route_type = ?", model.ProviderRouteTypeResponses).Delete(&model.ProviderGroupAutoRule{}).Error)
	require.NoError(t, model.DB.Create(&[]model.ProviderGroupAutoRule{
		{RouteType: model.ProviderRouteTypeResponses, CandidateGroup: "public-group", SortOrder: 0, Enabled: true},
		{RouteType: model.ProviderRouteTypeResponses, CandidateGroup: "restricted-group", SortOrder: 1, Enabled: true},
	}).Error)
	failPublic.Store(true)

	// Outsider must NOT failover into restricted-group.
	attempts = nil
	res = env.doToken(t, "outsiderautor", http.MethodPost, "/v1/responses", `{"model":"gpt-shared","input":"hi","stream":false}`)
	assert.NotEqual(t, http.StatusOK, res.Code)
	assert.NotContains(t, attempts, "Bearer restricted-upstream-key", "outsider cross-group retry must never touch restricted-group")

	// Insider DOES failover from public-group into restricted-group.
	attempts = nil
	res = env.doToken(t, "insiderautor", http.MethodPost, "/v1/responses", `{"model":"gpt-shared","input":"hi","stream":false}`)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	assert.Equal(t, []string{"Bearer public-upstream-key", "Bearer restricted-upstream-key"}, attempts)

	// 5. Codex native: channel 101 belongs ONLY to restricted-group.
	failPublic.Store(false)
	attempts = nil
	mcpInit := `{"jsonrpc":"2.0","id":9007199254740993,"method":"initialize","params":{}}`
	codexOutsiderDirect := env.doToken(t, "outsiderrestrictedr", http.MethodPost, "/v1/ps/mcp", mcpInit)
	assert.Equal(t, http.StatusForbidden, codexOutsiderDirect.Code)
	assert.Empty(t, attempts)

	codexOutsiderAuto := env.doToken(t, "outsiderautor", http.MethodPost, "/v1/ps/mcp", mcpInit)
	assert.Equal(t, http.StatusForbidden, codexOutsiderAuto.Code)
	assert.Empty(t, attempts)

	codexInsiderAuto := env.doToken(t, "insiderautor", http.MethodPost, "/v1/ps/mcp", mcpInit)
	assert.Equal(t, http.StatusOK, codexInsiderAuto.Code, codexInsiderAuto.Body.String())
	assert.Equal(t, []string{"Bearer restricted-upstream-key"}, attempts)
}

func TestProviderGroupAllowedUserGroupsUserGroupChangeTakesEffectImmediatelyWithRedisCache(t *testing.T) {
	var attempts []string
	env := setupProviderGroupAccessEnv(t, func(w http.ResponseWriter, r *http.Request) {
		attempts = append(attempts, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_1","object":"response","status":"completed","model":"gpt-shared","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`)
	})
	env.setAllowedUserGroups(t, 11, []string{"alpha-users"})

	fakeRedis, redisClient := startFakeRedisServer(t)
	common.RDB = redisClient
	common.RedisEnabled = true

	env.createToken(t, env.insider, "switchrestricted", "restricted-group", 500_000)
	env.createToken(t, env.insider, "switchauto", "auto", 500_000)

	// Warm Redis cache with insider in alpha-users via a real request.
	firstRelay := env.doToken(t, "switchrestricted", http.MethodPost, "/v1/responses", `{"model":"gpt-shared","input":"hi","stream":false}`)
	require.Equal(t, http.StatusOK, firstRelay.Code, firstRelay.Body.String())
	require.Eventually(t, func() bool {
		g, ok := fakeRedis.getHashField(fmt.Sprintf("user:%d", env.insider), "Group")
		return ok && g == "alpha-users"
	}, 2*time.Second, 10*time.Millisecond)

	// Warm pricing cache too.
	warmPricing := env.doSession(t, env.insider, http.MethodGet, "/api/pricing", nil)
	require.Equal(t, http.StatusOK, warmPricing.Code)
	assert.Contains(t, warmPricing.Body.String(), `"restricted-group"`)

	// Step A: Admin moves insider from alpha-users -> default via PUT /api/user/ (User.Edit).
	editRec := env.doSession(t, env.adminID, http.MethodPut, "/api/user/", map[string]any{
		"id":           env.insider,
		"username":     "insider",
		"display_name": "insider",
		"group":        "default",
		"role":         common.RoleCommonUser,
	})
	require.Equal(t, http.StatusOK, editRec.Code, editRec.Body.String())
	var editResp struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	require.NoError(t, common.Unmarshal(editRec.Body.Bytes(), &editResp))
	require.True(t, editResp.Success, editRec.Body.String())

	// Redis cache must immediately hold the updated group (not stale alpha-users).
	cachedGroup, ok := fakeRedis.getHashField(fmt.Sprintf("user:%d", env.insider), "Group")
	require.True(t, ok)
	assert.Equal(t, "default", cachedGroup, "User.Edit must refresh Redis user cache with the new group")

	// Immediately blocked across all entry points.
	afterEditGroups := env.doSession(t, env.insider, http.MethodGet, "/api/user/self/groups", nil)
	assert.NotContains(t, afterEditGroups.Body.String(), `"restricted-group"`)

	afterEditPricing := env.doSession(t, env.insider, http.MethodGet, "/api/pricing", nil)
	assert.NotContains(t, afterEditPricing.Body.String(), `"restricted-group"`)

	afterEditModels := env.doSession(t, env.insider, http.MethodGet, "/api/user/models", nil)
	assert.NotContains(t, afterEditModels.Body.String(), `"gpt-restricted-only"`)

	attempts = nil
	afterEditRelay := env.doToken(t, "switchrestricted", http.MethodPost, "/v1/responses", `{"model":"gpt-shared","input":"hi","stream":false}`)
	assert.Equal(t, http.StatusForbidden, afterEditRelay.Code, afterEditRelay.Body.String())
	assert.Empty(t, attempts)

	attempts = nil
	afterEditAuto := env.doToken(t, "switchauto", http.MethodPost, "/v1/responses", `{"model":"gpt-shared","input":"hi","stream":false}`)
	require.Equal(t, http.StatusOK, afterEditAuto.Code, afterEditAuto.Body.String())
	assert.Equal(t, []string{"Bearer public-upstream-key"}, attempts)

	// Step B: Simulate stale Redis cache (Redis still says alpha-users while DB says default).
	fakeRedis.setHash(fmt.Sprintf("user:%d", env.insider), map[string]string{
		"Id":       strconv.Itoa(env.insider),
		"Group":    "alpha-users",
		"Status":   strconv.Itoa(common.UserStatusEnabled),
		"Quota":    "1000000",
		"Username": "insider",
	}, 300)

	attempts = nil
	staleOutRelay := env.doToken(t, "switchrestricted", http.MethodPost, "/v1/responses", `{"model":"gpt-shared","input":"hi","stream":false}`)
	assert.Equal(t, http.StatusForbidden, staleOutRelay.Code, "stale Redis cache must not grant access after DB group removal")
	assert.Empty(t, attempts)

	attempts = nil
	staleOutAuto := env.doToken(t, "switchauto", http.MethodPost, "/v1/responses", `{"model":"gpt-shared","input":"hi","stream":false}`)
	require.Equal(t, http.StatusOK, staleOutAuto.Code, staleOutAuto.Body.String())
	assert.Equal(t, []string{"Bearer public-upstream-key"}, attempts)

	// Step C: Move user back to alpha-users in DB while Redis still holds stale default -> immediately regains access.
	require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", env.insider).Update("group", "alpha-users").Error)
	fakeRedis.setHash(fmt.Sprintf("user:%d", env.insider), map[string]string{
		"Id":       strconv.Itoa(env.insider),
		"Group":    "default",
		"Status":   strconv.Itoa(common.UserStatusEnabled),
		"Quota":    "1000000",
		"Username": "insider",
	}, 300)

	attempts = nil
	staleInRelay := env.doToken(t, "switchrestricted", http.MethodPost, "/v1/responses", `{"model":"gpt-shared","input":"hi","stream":false}`)
	assert.Equal(t, http.StatusOK, staleInRelay.Code, staleInRelay.Body.String())
	assert.Equal(t, []string{"Bearer restricted-upstream-key"}, attempts)
}

func TestProviderGroupEmptyAllowlistLegacyParityPlaygroundAndUserModels(t *testing.T) {
	var upstreamAuths []string
	env := setupProviderGroupAccessEnv(t, func(w http.ResponseWriter, r *http.Request) {
		upstreamAuths = append(upstreamAuths, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl_1","object":"chat.completion","model":"gpt-shared","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	})

	// Setup three groups with EMPTY allowed_user_groups (or no provider_groups row at all):
	// 1. public-group: in provider_groups, empty allowlist, IN UserUsableGroups.
	// 2. restricted-group: in provider_groups, empty allowlist, NOT in UserUsableGroups.
	// 3. default: NO provider_groups record at all, user's own group.
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default","public-group":"Public"}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1,"public-group":1,"restricted-group":1.1}`))

	// Seed a channel + abilities for legacy "default" (no provider_groups row).
	require.NoError(t, model.DB.Create(&model.Channel{
		Id:      102,
		Type:    constant.ChannelTypeOpenAI,
		Key:     "default-upstream-key",
		Status:  common.ChannelStatusEnabled,
		Name:    "default-ch",
		BaseURL: &env.upstream.URL,
		Group:   "default",
		Models:  "gpt-shared,gpt-default-only",
	}).Error)
	pDef, wDef := int64(10), uint(10)
	require.NoError(t, model.DB.Create(&[]model.Ability{
		{Group: "default", Model: "gpt-shared", ChannelId: 102, Enabled: true, Priority: &pDef, Weight: wDef},
		{Group: "default", Model: "gpt-default-only", ChannelId: 102, Enabled: true, Priority: &pDef, Weight: wDef},
	}).Error)
	model.InitChannelCache()
	model.InvalidatePricingCache()

	// 1. /api/user/models for user in "default":
	// Must match pre-change GetUserUsableGroups("default") behavior:
	// - includes public-group (in UserUsableGroups) and default (no provider_groups row)
	// - MUST NOT include restricted-group (empty allowlist, NOT in UserUsableGroups)
	modelsRec := env.doSession(t, env.outsider, http.MethodGet, "/api/user/models", nil)
	require.Equal(t, http.StatusOK, modelsRec.Code)
	var modelsResp struct {
		Success bool     `json:"success"`
		Data    []string `json:"data"`
	}
	require.NoError(t, common.Unmarshal(modelsRec.Body.Bytes(), &modelsResp))
	require.True(t, modelsResp.Success)
	assert.Contains(t, modelsResp.Data, "gpt-public-only", "empty-allowlist group in UserUsableGroups must remain visible")
	assert.Contains(t, modelsResp.Data, "gpt-default-only", "default without provider_groups record must remain visible")
	assert.NotContains(t, modelsResp.Data, "gpt-restricted-only", "empty-allowlist group NOT in UserUsableGroups must NOT leak into /api/user/models")

	// 2. Playground (/pg/chat/completions) for user in "default":
	// - public-group (empty allowlist, in UserUsableGroups) -> 200
	upstreamAuths = nil
	pgPublic := env.doSession(t, env.outsider, http.MethodPost, "/pg/chat/completions", map[string]any{
		"model":    "gpt-shared",
		"group":    "public-group",
		"messages": []map[string]string{{"role": "user", "content": "hi"}},
	})
	assert.Equal(t, http.StatusOK, pgPublic.Code, pgPublic.Body.String())
	assert.Equal(t, []string{"Bearer public-upstream-key"}, upstreamAuths)

	// - default (no provider_groups record, matches user's own group) -> 200 (must NOT say offline)
	upstreamAuths = nil
	pgDefault := env.doSession(t, env.outsider, http.MethodPost, "/pg/chat/completions", map[string]any{
		"model":    "gpt-shared",
		"group":    "default",
		"messages": []map[string]string{{"role": "user", "content": "hi"}},
	})
	assert.Equal(t, http.StatusOK, pgDefault.Code, pgDefault.Body.String())
	assert.Equal(t, []string{"Bearer default-upstream-key"}, upstreamAuths)

	// - restricted-group (empty allowlist, NOT in UserUsableGroups) -> 403 (legacy behavior preserved)
	upstreamAuths = nil
	pgUnlisted := env.doSession(t, env.outsider, http.MethodPost, "/pg/chat/completions", map[string]any{
		"model":    "gpt-shared",
		"group":    "restricted-group",
		"messages": []map[string]string{{"role": "user", "content": "hi"}},
	})
	assert.Equal(t, http.StatusForbidden, pgUnlisted.Code, pgUnlisted.Body.String())
	assert.Empty(t, upstreamAuths, "empty-allowlist group outside UserUsableGroups must stay blocked in Playground")

	// 3. Pricing with empty allowlists must preserve non-provider group entries (like "default") in enable_groups.
	pricingRec := env.doSession(t, 0, http.MethodGet, "/api/pricing", nil)
	require.Equal(t, http.StatusOK, pricingRec.Code)
	var pricingResp struct {
		Data []model.Pricing `json:"data"`
	}
	require.NoError(t, common.Unmarshal(pricingRec.Body.Bytes(), &pricingResp))
	var sharedPricing *model.Pricing
	for i := range pricingResp.Data {
		if pricingResp.Data[i].ModelName == "gpt-shared" {
			sharedPricing = &pricingResp.Data[i]
			break
		}
	}
	require.NotNil(t, sharedPricing)
	assert.Contains(t, sharedPricing.EnableGroup, "default", "pricing must not strip non-provider group entries when no restricted groups are hidden")
}

func TestProviderGroupRestrictedAllowlistPlaygroundAndUserModels(t *testing.T) {
	var upstreamAuths []string
	env := setupProviderGroupAccessEnv(t, func(w http.ResponseWriter, r *http.Request) {
		upstreamAuths = append(upstreamAuths, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl_1","object":"chat.completion","model":"gpt-shared","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	})

	// Add:
	// - unlisted-public: enabled, empty allowlist, NOT in UserUsableGroups.
	// - restricted-in-usable: enabled, allowed_user_groups=["alpha-users"], IS in UserUsableGroups.
	// - restricted-disabled: disabled, allowed_user_groups=["alpha-users"].
	// - default: NO provider_groups row, IN UserUsableGroups.
	// And keep:
	// - public-group: enabled, empty allowlist, IN UserUsableGroups.
	// - restricted-group: enabled, allowed_user_groups=["alpha-users"], NOT in UserUsableGroups.
	require.NoError(t, model.DB.Create(&[]model.ProviderGroup{
		{Id: 13, Name: "unlisted-public", DisplayName: "Unlisted Public", Status: model.ProviderGroupStatusEnabled, UsageRatio: 1.0, SortOrder: 3},
		{Id: 14, Name: "restricted-in-usable", DisplayName: "Restricted In Usable", Status: model.ProviderGroupStatusEnabled, UsageRatio: 1.0, AllowedUserGroups: model.JSONStringList{"alpha-users"}, SortOrder: 4},
		{Id: 15, Name: "restricted-disabled", DisplayName: "Restricted Disabled", Status: model.ProviderGroupStatusEnabled, UsageRatio: 1.0, AllowedUserGroups: model.JSONStringList{"alpha-users"}, SortOrder: 5},
	}).Error)
	require.NoError(t, model.DB.Model(&model.ProviderGroup{}).Where("id = ?", 15).Update("status", model.ProviderGroupStatusDisabled).Error)
	env.setAllowedUserGroups(t, 11, []string{"alpha-users"})

	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default","public-group":"Public","restricted-in-usable":"Restricted In Usable"}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1,"public-group":1,"restricted-group":1.1,"unlisted-public":1,"restricted-in-usable":1}`))

	require.NoError(t, model.DB.Create(&[]model.Channel{
		{Id: 102, Type: constant.ChannelTypeOpenAI, Key: "default-upstream-key", Status: common.ChannelStatusEnabled, Name: "default-ch", BaseURL: &env.upstream.URL, Group: "default", Models: "gpt-shared,gpt-default-only"},
		{Id: 103, Type: constant.ChannelTypeOpenAI, Key: "unlisted-upstream-key", Status: common.ChannelStatusEnabled, Name: "unlisted-ch", BaseURL: &env.upstream.URL, Group: "unlisted-public", Models: "gpt-shared,gpt-unlisted-only"},
		{Id: 104, Type: constant.ChannelTypeOpenAI, Key: "restricted-usable-key", Status: common.ChannelStatusEnabled, Name: "restricted-usable-ch", BaseURL: &env.upstream.URL, Group: "restricted-in-usable", Models: "gpt-shared,gpt-restricted-usable-only"},
		{Id: 105, Type: constant.ChannelTypeOpenAI, Key: "restricted-disabled-key", Status: common.ChannelStatusEnabled, Name: "restricted-disabled-ch", BaseURL: &env.upstream.URL, Group: "restricted-disabled", Models: "gpt-shared,gpt-restricted-disabled-only"},
	}).Error)
	p, w := int64(10), uint(10)
	require.NoError(t, model.DB.Create(&[]model.ProviderGroupChannel{
		{ProviderGroupId: 13, GroupName: "unlisted-public", ChannelId: 103, Priority: &p, Weight: &w, RouteTypes: `["completions","responses","messages","other"]`, Enabled: true},
		{ProviderGroupId: 14, GroupName: "restricted-in-usable", ChannelId: 104, Priority: &p, Weight: &w, RouteTypes: `["completions","responses","messages","other"]`, Enabled: true},
		{ProviderGroupId: 15, GroupName: "restricted-disabled", ChannelId: 105, Priority: &p, Weight: &w, RouteTypes: `["completions","responses","messages","other"]`, Enabled: true},
	}).Error)
	require.NoError(t, model.RebuildAbilitiesFromProviderGroups())
	require.NoError(t, model.DB.Create(&[]model.Ability{
		{Group: "default", Model: "gpt-shared", ChannelId: 102, Enabled: true, Priority: &p, Weight: w},
		{Group: "default", Model: "gpt-default-only", ChannelId: 102, Enabled: true, Priority: &p, Weight: w},
	}).Error)
	// Force-enable the disabled group's ability row to verify policy filtering does not rely solely on ability rebuilds.
	require.NoError(t, model.DB.Model(&model.Ability{}).
		Where(&model.Ability{Group: "restricted-disabled", Model: "gpt-restricted-disabled-only", ChannelId: 105}).
		Update("enabled", true).Error)
	model.InitChannelCache()

	getUserModels := func(uid int) []string {
		rec := env.doSession(t, uid, http.MethodGet, "/api/user/models", nil)
		require.Equal(t, http.StatusOK, rec.Code)
		var resp struct {
			Data []string `json:"data"`
		}
		require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &resp))
		return resp.Data
	}

	callPlayground := func(uid int, group string) *httptest.ResponseRecorder {
		upstreamAuths = nil
		return env.doSession(t, uid, http.MethodPost, "/pg/chat/completions", map[string]any{
			"model":    "gpt-shared",
			"group":    group,
			"messages": []map[string]string{{"role": "user", "content": "hi"}},
		})
	}

	// --- Insider (group = alpha-users) ---
	insiderModels := getUserModels(env.insider)
	assert.Contains(t, insiderModels, "gpt-public-only")
	assert.Contains(t, insiderModels, "gpt-default-only")
	assert.Contains(t, insiderModels, "gpt-restricted-only", "listed user must see restricted group models even when not in UserUsableGroups")
	assert.Contains(t, insiderModels, "gpt-restricted-usable-only")
	assert.NotContains(t, insiderModels, "gpt-unlisted-only", "empty-allowlist group outside UserUsableGroups must remain hidden")
	assert.NotContains(t, insiderModels, "gpt-restricted-disabled-only", "disabled restricted group must remain hidden")

	assert.Equal(t, http.StatusOK, callPlayground(env.insider, "restricted-group").Code)
	assert.Equal(t, []string{"Bearer restricted-upstream-key"}, upstreamAuths)
	assert.Equal(t, http.StatusOK, callPlayground(env.insider, "restricted-in-usable").Code)
	assert.Equal(t, []string{"Bearer restricted-usable-key"}, upstreamAuths)
	assert.Equal(t, http.StatusOK, callPlayground(env.insider, "public-group").Code)
	assert.Equal(t, http.StatusOK, callPlayground(env.insider, "default").Code)
	assert.Equal(t, http.StatusForbidden, callPlayground(env.insider, "unlisted-public").Code)
	assert.Empty(t, upstreamAuths)
	pgDisabled := callPlayground(env.insider, "restricted-disabled")
	assert.Equal(t, http.StatusForbidden, pgDisabled.Code)
	assert.Contains(t, pgDisabled.Body.String(), model.ProviderGroupOfflineMessage)
	assert.Empty(t, upstreamAuths)

	// --- Outsider (group = default) ---
	outsiderModels := getUserModels(env.outsider)
	assert.Contains(t, outsiderModels, "gpt-public-only")
	assert.Contains(t, outsiderModels, "gpt-default-only")
	assert.NotContains(t, outsiderModels, "gpt-unlisted-only")
	assert.NotContains(t, outsiderModels, "gpt-restricted-only")
	assert.NotContains(t, outsiderModels, "gpt-restricted-usable-only", "restricted allowlist must override UserUsableGroups for outsiders")

	assert.Equal(t, http.StatusOK, callPlayground(env.outsider, "public-group").Code)
	assert.Equal(t, http.StatusOK, callPlayground(env.outsider, "default").Code)
	assert.Equal(t, http.StatusForbidden, callPlayground(env.outsider, "unlisted-public").Code)
	assert.Empty(t, upstreamAuths)
	pgOutsiderRestricted := callPlayground(env.outsider, "restricted-group")
	assert.Equal(t, http.StatusForbidden, pgOutsiderRestricted.Code)
	assert.Contains(t, pgOutsiderRestricted.Body.String(), model.ProviderGroupNoAccessMessage)
	assert.Empty(t, upstreamAuths)
	pgOutsiderUsableRestricted := callPlayground(env.outsider, "restricted-in-usable")
	assert.Equal(t, http.StatusForbidden, pgOutsiderUsableRestricted.Code)
	assert.Contains(t, pgOutsiderUsableRestricted.Body.String(), model.ProviderGroupNoAccessMessage)
	assert.Empty(t, upstreamAuths)

	// --- Stale Redis cache check for /api/user/models and Playground ---
	fakeRedis, redisClient := startFakeRedisServer(t)
	common.RDB = redisClient
	common.RedisEnabled = true

	// Move insider to default in DB while Redis still says alpha-users -> immediately blocked.
	require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", env.insider).Update("group", "default").Error)
	fakeRedis.setHash(fmt.Sprintf("user:%d", env.insider), map[string]string{
		"Id":       strconv.Itoa(env.insider),
		"Group":    "alpha-users",
		"Status":   strconv.Itoa(common.UserStatusEnabled),
		"Quota":    "1000000",
		"Username": "insider",
	}, 300)

	staleOutModels := getUserModels(env.insider)
	assert.NotContains(t, staleOutModels, "gpt-restricted-only")
	assert.NotContains(t, staleOutModels, "gpt-restricted-usable-only")
	assert.Equal(t, http.StatusForbidden, callPlayground(env.insider, "restricted-group").Code)
	assert.Equal(t, http.StatusForbidden, callPlayground(env.insider, "restricted-in-usable").Code)

	// Move insider back to alpha-users in DB while Redis still says default -> immediately allowed.
	require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", env.insider).Update("group", "alpha-users").Error)
	fakeRedis.setHash(fmt.Sprintf("user:%d", env.insider), map[string]string{
		"Id":       strconv.Itoa(env.insider),
		"Group":    "default",
		"Status":   strconv.Itoa(common.UserStatusEnabled),
		"Quota":    "1000000",
		"Username": "insider",
	}, 300)

	staleInModels := getUserModels(env.insider)
	assert.Contains(t, staleInModels, "gpt-restricted-only")
	assert.Contains(t, staleInModels, "gpt-restricted-usable-only")
	assert.Equal(t, http.StatusOK, callPlayground(env.insider, "restricted-group").Code)
}
