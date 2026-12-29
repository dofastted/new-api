package router

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/pricingruntime"
	"github.com/QuantumNous/new-api/service"
	"github.com/bytedance/gopkg/util/gopool"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const nativeCreate = `{"file_name":"clip.mp4","file_size":4,"use_case":"codex","codex_model":"gpt-6-sol","codex_thread_id":"thread-1"}`
const nativeInitialize = `{"jsonrpc":"2.0","id":9007199254740993,"method":"initialize","params":{}}`
const nativeView = `{"jsonrpc":"2.0","id":"view","method":"tools/call","params":{"name":"video_understanding.video_view","arguments":{"source_ref":"sediment://file_1"}}}`
const nativeMetadata = `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"video_understanding.get_metadata","arguments":{"path":{"file_id":"file_1","download_url":"https://storage.example/clip"}}}}`

func nativeRouter(t *testing.T, upstream http.HandlerFunc) *gin.Engine {
	t.Helper()
	require.NoError(t, i18n.Init())
	server := httptest.NewServer(upstream)
	t.Cleanup(server.Close)
	previousDB, redis, memory := model.DB, common.RedisEnabled, common.MemoryCacheEnabled
	previousPath, master := common.SQLitePath, common.IsMasterNode
	mainType, logType := common.MainDatabaseType(), common.LogDatabaseType()
	previousClient := service.GetHttpClient()
	t.Setenv("SQL_DSN", "")
	t.Setenv("LOG_SQL_DSN", "")
	t.Setenv("SQL_MAX_OPEN_CONNS", "1")
	common.SQLitePath, common.IsMasterNode = ":memory:", false
	common.RedisEnabled, common.MemoryCacheEnabled = false, false
	require.NoError(t, model.InitDB())
	database := model.DB
	connection, err := database.DB()
	require.NoError(t, err)
	service.SetHttpClientForTest(server.Client())
	t.Cleanup(func() {
		// Async relay metrics still read RedisEnabled after ServeHTTP returns.
		require.Eventually(t, func() bool { return gopool.WorkerCount() == 0 }, 3*time.Second, time.Millisecond)
		model.DB, common.RedisEnabled, common.MemoryCacheEnabled = previousDB, redis, memory
		common.SQLitePath, common.IsMasterNode = previousPath, master
		common.SetMainDatabaseType(mainType)
		common.SetLogDatabaseType(logType)
		service.SetHttpClientForTest(previousClient)
		require.NoError(t, connection.Close())
	})
	t.Setenv("CODEX_NATIVE_CHANNEL_ID", "17")
	require.NoError(t, database.AutoMigrate(&model.User{}, &model.Token{}, &model.Channel{}, &model.ChannelEndpoint{}, &model.Ability{}, &model.ProviderGroup{}, &model.ProviderGroupChannel{}, &model.ProviderGroupAutoRule{}, &model.UserSubscription{}))
	require.NoError(t, database.Create(&model.User{Id: 1, Username: "tester", Status: common.UserStatusEnabled, Group: "default", Quota: 100}).Error)
	for _, key := range []string{"owner", "other"} {
		require.NoError(t, database.Create(&model.Token{UserId: 1, Key: key, Group: "codex", RemainQuota: 100, ExpiredTime: -1}).Error)
	}
	require.NoError(t, database.Create(&model.ProviderGroup{Id: 2, Name: "codex", DisplayName: "codex", Status: model.ProviderGroupStatusEnabled}).Error)
	require.NoError(t, database.Create(&model.Channel{Id: 17, Type: constant.ChannelTypeOpenAI, Key: "upstream-key", Status: common.ChannelStatusEnabled, Name: "native", BaseURL: &server.URL, Group: "codex", Models: "gpt-6-sol"}).Error)
	require.NoError(t, database.Create(&model.ProviderGroupChannel{ProviderGroupId: 2, GroupName: "codex", ChannelId: 17, RouteTypes: `["other","responses"]`, Enabled: true}).Error)
	require.NoError(t, database.Create(&model.Ability{Group: "codex", Model: "gpt-6-sol", ChannelId: 17, Enabled: true}).Error)
	engine := gin.New()
	SetRelayRouter(engine)
	return engine
}

func postNative(engine *gin.Engine, key, path, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer sk-"+key)
	request.Header.Set("Cookie", "session=private")
	request.Header.Set("X-Kin-Account-Ref", "private")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	return response
}

func TestCodexNativeVideo(t *testing.T) {
	var calls, confirmations atomic.Int32
	engine := nativeRouter(t, func(writer http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		assert.Equal(t, http.MethodPost, request.Method)
		assert.Equal(t, "Bearer upstream-key", request.Header.Get("Authorization"))
		assert.Empty(t, request.Header.Get("Cookie"))
		assert.Empty(t, request.Header.Get("X-Kin-Account-Ref"))
		assert.Empty(t, request.URL.RawQuery)
		body, err := io.ReadAll(request.Body)
		assert.NoError(t, err)
		writer.Header().Set("Content-Type", "application/json")
		writer.Header().Set("Set-Cookie", "secret=value")
		switch request.URL.Path {
		case "/v1/openai/backend-api/files":
			assert.Equal(t, nativeCreate, string(body))
			_, _ = io.WriteString(writer, `{"file_id":"file_1","upload_url":"https://storage.example/upload","upload_headers":{"x-ms-blob-type":"BlockBlob"}}`)
		case "/v1/openai/backend-api/files/file_1/uploaded":
			assert.Equal(t, "{}", string(body))
			if confirmations.Add(1) == 1 {
				_, _ = io.WriteString(writer, `{"status":"retry"}`)
				return
			}
			_, _ = io.WriteString(writer, `{"status":"success","download_url":"https://storage.example/clip"}`)
		case "/v1/openai/backend-api/ps/mcp":
			switch string(body) {
			case nativeInitialize:
				_, _ = io.WriteString(writer, `{"jsonrpc":"2.0","id":9007199254740993,"result":{}}`)
			case `{"jsonrpc":"2.0","method":"notifications/initialized"}`:
				writer.WriteHeader(http.StatusAccepted)
			case nativeView:
				_, _ = io.WriteString(writer, `{"jsonrpc":"2.0","id":"view","result":{"content":[]}}`)
			case nativeMetadata:
				_, _ = io.WriteString(writer, `{"jsonrpc":"2.0","id":3,"result":{"structuredContent":{"source_ref":"sediment://file_1"}}}`)
			default:
				t.Errorf("unexpected MCP request: %s", body)
			}
		default:
			t.Errorf("unexpected path: %s", request.URL.Path)
		}
	})
	for _, path := range []string{"/v1/ps/mcp", "/ps/mcp", "/backend-api/ps/mcp", "/v1/api/codex/ps/mcp", "/v1/openai/backend-api/ps/mcp"} {
		response := postNative(engine, "owner", path, nativeInitialize)
		assert.Equal(t, 200, response.Code, path)
		assert.Equal(t, `{"jsonrpc":"2.0","id":9007199254740993,"result":{}}`, response.Body.String())
		assert.Empty(t, response.Header().Get("Set-Cookie"))
	}
	notification := postNative(engine, "owner", "/v1/ps/mcp", `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	assert.Equal(t, 202, notification.Code)
	assert.Empty(t, notification.Body.String())
	created := postNative(engine, "owner", "/v1/files", nativeCreate)
	require.Equal(t, 200, created.Code, created.Body.String())
	assert.JSONEq(t, `{"file_id":"file_1","upload_url":"https://storage.example/upload","upload_headers":{"x-ms-blob-type":"BlockBlob"}}`, created.Body.String())
	assert.Equal(t, 404, postNative(engine, "other", "/v1/files/file_1/uploaded", "{}").Code)
	assert.JSONEq(t, `{"status":"retry"}`, postNative(engine, "owner", "/v1/files/file_1/uploaded", "{}").Body.String())
	assert.Equal(t, 404, postNative(engine, "owner", "/v1/ps/mcp", nativeView).Code)
	assert.JSONEq(t, `{"status":"success","download_url":"https://storage.example/clip"}`, postNative(engine, "owner", "/v1/openai/backend-api/files/file_1/uploaded", "{}").Body.String())
	assert.Equal(t, 404, postNative(engine, "other", "/v1/openai/backend-api/ps/mcp", nativeView).Code)
	assert.Equal(t, 404, postNative(engine, "owner", "/v1/ps/mcp", strings.Replace(nativeMetadata, "/clip", "/different", 1)).Code)
	assert.JSONEq(t, `{"jsonrpc":"2.0","id":3,"result":{"structuredContent":{"source_ref":"sediment://file_1"}}}`, postNative(engine, "owner", "/v1/ps/mcp", nativeMetadata).Body.String())
	assert.JSONEq(t, `{"jsonrpc":"2.0","id":"view","result":{"content":[]}}`, postNative(engine, "owner", "/v1/ps/mcp", nativeView).Body.String())
	channel, err := model.GetChannelById(17, true)
	require.NoError(t, err)
	for _, body := range []string{
		`{"input":[{"type":"input_file","file_id":"file_1"}]}`,
		`{"tools":[{"container":{"file_ids":["file_1"]}}]}`,
		`{"input":[{"image_url":"SEDIMENT:\/\/file_1"}]}`,
		`{"prompt":{"variables":{"schema":{"file_id":"file_1"}}}}`,
	} {
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
		ctx.Request.Header.Set("Content-Type", "application/json")
		ctx.Set("id", 1)
		ctx.Set("channel_id", 17)
		ctx.Set("base_url", channel.GetBaseURL())
		ctx.Set("channel_key", "upstream-key")
		ctx.Set("token_key", "owner")
		ctx.Set("token_id", 1)
		storage, err := common.GetBodyStorage(ctx)
		require.NoError(t, err)
		require.Nil(t, service.CheckCodexFileReferences(ctx, storage))
		ctx.Set("token_key", "other")
		ctx.Set("token_id", 2)
		denied := service.CheckCodexFileReferences(ctx, storage)
		require.NotNil(t, denied, body)
		assert.Equal(t, 404, denied.StatusCode)
		common.CleanupBodyStorage(ctx)
	}
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"input":[{"type":"input_text","text":"sediment://example"}],"tools":[{"parameters":{"example":{"file_id":"file_1"}}}],"metadata":{"file_id":"doc"}}`))
	ctx.Request.Header.Set("Content-Type", "application/json")
	ctx.Set("channel_id", 17)
	storage, err := common.GetBodyStorage(ctx)
	require.NoError(t, err)
	defer common.CleanupBodyStorage(ctx)
	assert.Nil(t, service.CheckCodexFileReferences(ctx, storage))
	require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", 17).Update("key", "rotated").Error)
	assert.Equal(t, 404, postNative(engine, "owner", "/v1/ps/mcp", nativeView).Code)
	assert.EqualValues(t, 11, calls.Load())
}

func TestCodexNativeAccess(t *testing.T) {
	var calls atomic.Int32
	engine := nativeRouter(t, func(writer http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		_, _ = io.WriteString(writer, `{"jsonrpc":"2.0","id":9007199254740993,"result":{}}`)
	})
	for _, test := range []struct {
		path, key, body string
		status          int
	}{
		{"/ps/mcp", "invalid", nativeInitialize, 401},
		{"/v1/files", "invalid", nativeCreate, 401},
		{"/v1/files", "owner", `{"file_name":"a","content_base64":"data"}`, 400},
		{"/v1/files", "owner", strings.Replace(nativeCreate, "codex_model", "model", 1), 400},
		{"/v1/files", "owner", strings.Replace(nativeCreate, "gpt-6-sol", "unavailable", 1), 403},
		{"/v1/files", "owner", strings.Repeat("x", 128<<10+1), 413},
		{"/v1/files/../uploaded", "owner", `{}`, 400},
		{"/v1/files/unknown/uploaded", "owner", `{}`, 404},
		{"/v1/ps/mcp", "owner", strings.Replace(nativeView, "video_understanding.video_view", "unknown", 1), 400},
		{"/v1/ps/mcp", "owner", `{"jsonrpc":"2.0","id":1,"method":"ping"} {}`, 400},
	} {
		response := postNative(engine, test.key, test.path, test.body)
		assert.Equal(t, test.status, response.Code, "%s: %s", test.path, response.Body.String())
	}
	t.Setenv("CODEX_NATIVE_CHANNEL_ID", "")
	assert.Equal(t, 501, postNative(engine, "owner", "/v1/files", nativeCreate).Code)
	t.Setenv("CODEX_NATIVE_CHANNEL_ID", "17")
	require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", 1).Updates(map[string]any{"model_limits_enabled": true, "model_limits": "different"}).Error)
	assert.Equal(t, 403, postNative(engine, "owner", "/v1/ps/mcp", nativeInitialize).Code)
	require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", 1).Update("model_limits", "gpt-6-sol").Error)
	assert.Equal(t, 403, postNative(engine, "owner", "/v1/files", `{"file_name":"clip.mp4","file_size":4,"use_case":"codex"}`).Code)
	require.NoError(t, model.DB.Model(&model.ProviderGroup{}).Where("id = ?", 2).Update("required_client_family", "codex").Error)
	assert.Equal(t, 403, postNative(engine, "owner", "/v1/ps/mcp", nativeInitialize).Code)
	require.NoError(t, model.DB.Model(&model.ProviderGroup{}).Where("id = ?", 2).Update("required_client_family", "any").Error)
	require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", 1).Update("setting", `{"billing_preference":"subscription_only"}`).Error)
	assert.Equal(t, 403, postNative(engine, "owner", "/v1/ps/mcp", nativeInitialize).Code)
	require.NoError(t, model.DB.Create(&model.UserSubscription{UserId: 1, Status: "active", AmountTotal: 10, AmountUsed: 10, EndTime: time.Now().Add(time.Hour).Unix(), ProviderGroups: model.JSONStringList{"codex"}}).Error)
	assert.Equal(t, 403, postNative(engine, "owner", "/v1/ps/mcp", nativeInitialize).Code)
	require.NoError(t, model.DB.Model(&model.UserSubscription{}).Where("user_id = ?", 1).Update("amount_used", 0).Error)
	assert.Equal(t, 200, postNative(engine, "owner", "/v1/ps/mcp", nativeInitialize).Code)
	require.NoError(t, model.DB.Model(&model.ProviderGroupChannel{}).Where("channel_id = ?", 17).Update("enabled", false).Error)
	assert.Equal(t, 403, postNative(engine, "owner", "/v1/ps/mcp", nativeInitialize).Code)
	assert.EqualValues(t, 1, calls.Load())
}

func TestCodexNativeAutoResponsesPolicy(t *testing.T) {
	var calls atomic.Int32
	engine := nativeRouter(t, func(writer http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		_, _ = io.WriteString(writer, `{"jsonrpc":"2.0","id":9007199254740993,"result":{}}`)
	})
	require.NoError(t, model.DB.Create(&model.ProviderGroup{Name: "auto", DisplayName: "auto", Status: model.ProviderGroupStatusEnabled, IsAuto: true}).Error)
	require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", 1).Update("group", "auto").Error)
	require.NoError(t, model.DB.Create(&model.ProviderGroupAutoRule{RouteType: model.ProviderRouteTypeResponses, CandidateGroup: "codex", Enabled: true}).Error)
	assert.Equal(t, 200, postNative(engine, "owner", "/v1/ps/mcp", nativeInitialize).Code)
	require.NoError(t, model.DB.Model(&model.ProviderGroupChannel{}).Where("channel_id = ?", 17).Update("route_types", `["other"]`).Error)
	assert.Equal(t, 403, postNative(engine, "owner", "/ps/mcp", nativeInitialize).Code)
	require.NoError(t, model.DB.Model(&model.ProviderGroupChannel{}).Where("channel_id = ?", 17).Update("route_types", `["other","responses"]`).Error)
	require.NoError(t, model.DB.Create(&model.ProviderGroupAutoRule{RouteType: model.ProviderRouteTypeOther, CandidateGroup: "unrelated", Enabled: true}).Error)
	assert.Equal(t, 403, postNative(engine, "owner", "/v1/ps/mcp", nativeInitialize).Code)
	assert.EqualValues(t, 1, calls.Load())
}

func TestCodexNativeDirectUpload(t *testing.T) {
	var uploaded atomic.Bool
	blob := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		assert.Equal(t, http.MethodPut, request.Method)
		assert.Empty(t, request.Header.Get("Authorization"))
		assert.Equal(t, "BlockBlob", request.Header.Get("X-Ms-Blob-Type"))
		contents, err := io.ReadAll(request.Body)
		assert.NoError(t, err)
		assert.Equal(t, "clip", string(contents))
		uploaded.Store(true)
		writer.WriteHeader(http.StatusCreated)
	}))
	defer blob.Close()
	engine := nativeRouter(t, func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/v1/openai/backend-api/files":
			_, _ = io.WriteString(writer, `{"file_id":"file_direct","upload_url":"`+blob.URL+`/upload","upload_headers":{"x-ms-blob-type":"BlockBlob"}}`)
		case "/v1/openai/backend-api/files/file_direct/uploaded":
			assert.True(t, uploaded.Load())
			_, _ = io.WriteString(writer, `{"status":"success","download_url":"https://storage.example/clip"}`)
		default:
			t.Error("unexpected upstream path", request.URL.Path)
		}
	})
	require.NoError(t, model.DB.Create(&model.ProviderGroup{Name: "auto", DisplayName: "auto", Status: model.ProviderGroupStatusEnabled, IsAuto: true}).Error)
	require.NoError(t, model.DB.Create(&model.ProviderGroupAutoRule{RouteType: model.ProviderRouteTypeOther, CandidateGroup: "codex", Enabled: true}).Error)
	require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", 1).Update("group", "auto").Error)
	created := postNative(engine, "owner", "/v1/openai/backend-api/files", `{"file_name":"clip.mp4","file_size":4,"use_case":"codex"}`)
	require.Equal(t, 200, created.Code, created.Body.String())
	var target struct {
		ID      string            `json:"file_id"`
		URL     string            `json:"upload_url"`
		Headers map[string]string `json:"upload_headers"`
	}
	require.NoError(t, common.Unmarshal(created.Body.Bytes(), &target))
	require.Equal(t, blob.URL+"/upload", target.URL)
	put, err := http.NewRequest(http.MethodPut, target.URL, strings.NewReader("clip"))
	require.NoError(t, err)
	for name, value := range target.Headers {
		put.Header.Set(name, value)
	}
	response, err := blob.Client().Do(put)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, 201, response.StatusCode)
	confirmed := postNative(engine, "owner", "/v1/files/"+target.ID+"/uploaded", `{}`)
	require.Equal(t, 200, confirmed.Code)
	assert.JSONEq(t, `{"status":"success","download_url":"https://storage.example/clip"}`, confirmed.Body.String())
}

func TestCodexNativeGatewayResponses(t *testing.T) {
	var calls atomic.Int32
	engine := nativeRouter(t, func(writer http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		body, err := io.ReadAll(request.Body)
		assert.NoError(t, err)
		switch string(body) {
		case `{"jsonrpc":"2.0","id":1,"method":"ping"}`:
			_, _ = io.WriteString(writer, `{"jsonrpc":"2.0","id":1,"result":{}}`)
		case `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`:
			_, _ = io.WriteString(writer, `{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"video_understanding.video_view"}]}}`)
		case `{"jsonrpc":"2.0","id":3,"method":"ping"}`:
			writer.Header().Set("Location", "/secret")
			writer.WriteHeader(307)
		case `{"jsonrpc":"2.0","id":4,"method":"ping"}`:
			writer.WriteHeader(501)
			_, _ = io.WriteString(writer, `{"error":{"code":"codex_kernel_capability_unsupported","message":"secret"}}`)
		case `{"jsonrpc":"2.0","id":5,"method":"ping"}`:
			_, _ = io.WriteString(writer, `<html>secret</html>`)
		case `{"jsonrpc":"2.0","id":6,"method":"ping"}`:
			_, _ = io.WriteString(writer, `{"jsonrpc":"2.0","id":7,"result":"secret"}`)
		case `{"jsonrpc":"2.0","id":"call","method":"tools/list"}`:
			_, _ = io.WriteString(writer, `{"jsonrpc":"2.0","id":"call","error":{"code":-32601,"message":"secret","data":"secret"}}`)
		default:
			t.Error("unexpected upstream request")
		}
	})
	for _, test := range []struct {
		body   string
		status int
		want   string
	}{
		{`{"jsonrpc":"2.0","id":1,"method":"ping"}`, 200, `"result":{}`},
		{`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, 200, "video_understanding.video_view"},
		{`{"jsonrpc":"2.0","id":3,"method":"ping"}`, 502, "bad_response"},
		{`{"jsonrpc":"2.0","id":4,"method":"ping"}`, 501, "codex_kernel_capability_unsupported"},
		{`{"jsonrpc":"2.0","id":5,"method":"ping"}`, 502, "bad_response"},
		{`{"jsonrpc":"2.0","id":6,"method":"ping"}`, 502, "bad_response"},
		{`{"jsonrpc":"2.0","id":"call","method":"tools/list"}`, 200, `"code":-32601`},
	} {
		response := postNative(engine, "owner", "/ps/mcp", test.body)
		assert.Equal(t, test.status, response.Code)
		assert.Contains(t, response.Body.String(), test.want)
		assert.NotContains(t, response.Body.String(), "secret")
		assert.Empty(t, response.Header().Get("Location"))
	}
	assert.EqualValues(t, 7, calls.Load())
}

// enableFreeResponsesRelay adds what a full relay needs on top of nativeRouter:
// the log table, a zero price for gpt-6-sol, and the channel cache.
func enableFreeResponsesRelay(t *testing.T) {
	t.Helper()
	previousLog := model.LOG_DB
	model.LOG_DB = model.DB
	t.Cleanup(func() { model.LOG_DB = previousLog })
	require.NoError(t, model.DB.AutoMigrate(&model.Log{}))
	configJSON, policyJSON := `{"schema_version":1,"mode":"per-request","price":0}`, `{"schema_version":1}`
	previousPricing := pricingruntime.Global.SwapForTest(&pricingruntime.PricingGeneration{
		Revision: 1, OfficialSnapshotID: "test", BuiltFromInputsHash: "test",
		ExactAliases: map[string]string{}, PatternAliases: []pricingruntime.AliasBinding{},
		Prices: map[string]pricingruntime.ResolvedPrice{"gpt-6-sol": {
			CanonicalModelID: "gpt-6-sol", Authority: pricingruntime.AuthorityOfficial,
			ConfigJSON: configJSON, ConfigHash: fmt.Sprintf("%x", sha256.Sum256([]byte(configJSON))),
		}},
		ModifierPolicies: map[string]pricingruntime.ModifierPolicy{model.BillingModifierPolicyKeyDefault: {
			PolicyKey: model.BillingModifierPolicyKeyDefault, SchemaVersion: 1,
			PolicyJSON: policyJSON, PolicyHash: fmt.Sprintf("%x", sha256.Sum256([]byte(policyJSON))),
		}},
	})
	t.Cleanup(func() { pricingruntime.Global.RestoreForTest(previousPricing) })
	common.MemoryCacheEnabled = true
	model.InitChannelCache()
}

func TestResponsesRetryUsesCurrentBodyLength(t *testing.T) {
	var attempts []string
	const body = `{"model":"gpt-6-sol","input":"describe the clip","stream":false,"client_only_field":"dropped by conversion, kept by pass-through"}`
	engine := nativeRouter(t, func(writer http.ResponseWriter, request *http.Request) {
		received, err := io.ReadAll(request.Body)
		assert.NoError(t, err)
		attempts = append(attempts, request.Header.Get("Authorization"))
		if len(attempts) == 1 {
			assert.NotEqual(t, len(body), len(received))
			writer.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(writer, `{"error":{"message":"Insufficient user quota","type":"new_api_error"}}`)
			return
		}
		assert.Equal(t, body, string(received))
		writer.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(writer, `{"id":"resp_1","object":"response","status":"completed","model":"gpt-6-sol","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`)
	})
	retries := common.RetryTimes
	common.RetryTimes = 1
	t.Cleanup(func() { common.RetryTimes = retries })
	var first model.Channel
	require.NoError(t, model.DB.First(&first, 17).Error)
	setting := `{"pass_through_body_enabled":true}`
	require.NoError(t, model.DB.Create(&model.Channel{Id: 18, Type: constant.ChannelTypeOpenAI, Key: "pass-through-key", Status: common.ChannelStatusEnabled, Name: "pass-through", BaseURL: first.BaseURL, Group: "codex", Models: "gpt-6-sol", Setting: &setting}).Error)
	require.NoError(t, model.DB.Create(&model.ProviderGroupChannel{ProviderGroupId: 2, GroupName: "codex", ChannelId: 18, RouteTypes: `["responses"]`, Enabled: true}).Error)
	require.NoError(t, model.DB.Create(&model.Ability{Group: "codex", Model: "gpt-6-sol", ChannelId: 18, Enabled: true}).Error)
	priority := int64(10)
	require.NoError(t, model.DB.Model(&model.Ability{}).Where("channel_id = ?", 17).Update("priority", priority).Error)
	require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", 17).Update("priority", priority).Error)

	enableFreeResponsesRelay(t)

	response := postNative(engine, "owner", "/v1/responses", body)
	assert.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Equal(t, []string{"Bearer upstream-key", "Bearer pass-through-key"}, attempts)
}

func TestNativeResponsesRoundTrip(t *testing.T) {
	const requestBody = `{ "model":"gpt-6-sol", "input":"test", "stream":true, "extra":9007199254740993 }`
	const body = ": ping\r\nid: foo\r\nretry: 12\r\nevent: response.failed\r\ndata: {\"type\":\"response.failed\",\"error\":{\"message\":\"fixture\"}}\r\n\r\ndata: invalid\n\n: tail"
	var calls atomic.Int32
	engine := nativeRouter(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		got, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.Equal(t, requestBody, string(got))
		assert.Empty(t, r.Header.Get("Cookie"))
		assert.Empty(t, r.Header.Get("X-Kin-Account-Ref"))
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		for _, s := range []string{body[:4], body[4:]} {
			_, err = w.Write([]byte(s))
			assert.NoError(t, err)
			w.(http.Flusher).Flush()
		}
	})
	require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", 17).Updates(map[string]any{"setting": `{"pass_through_body_enabled":true,"pass_through_response_enabled":true}`, "header_override": `{"*":""}`}).Error)
	enableFreeResponsesRelay(t)
	r := postNative(engine, "owner", "/v1/responses", requestBody)
	assert.Equal(t, http.StatusOK, r.Code)
	assert.Equal(t, body, r.Body.String())
	assert.EqualValues(t, 1, calls.Load())
}
