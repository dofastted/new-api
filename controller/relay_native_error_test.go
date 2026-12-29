package controller

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type nativeErrorTransport func(*http.Request) (*http.Response, error)

func (f nativeErrorTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRelayNativeUpstreamError(t *testing.T) {
	restoreRelayCircuitTestState(t, 811, 812)
	previousDB, previousLog := model.DB, model.LOG_DB
	client, retries, cache := service.GetHttpClient(), common.RetryTimes, common.MemoryCacheEnabled
	precharge := operation_setting.GetQuotaSetting().EnableFreeModelPreConsume
	previousRetry := operation_setting.AutomaticRetryStatusCodeRanges
	rewrite := operation_setting.ErrorRewriteEnabled
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLog
		service.SetHttpClientForTest(client)
		common.RetryTimes, common.MemoryCacheEnabled = retries, cache
		operation_setting.GetQuotaSetting().EnableFreeModelPreConsume = precharge
		operation_setting.AutomaticRetryStatusCodeRanges = previousRetry
		operation_setting.ErrorRewriteEnabled = rewrite
	})
	common.MemoryCacheEnabled = false
	operation_setting.GetQuotaSetting().EnableFreeModelPreConsume = false
	require.NoError(t, operation_setting.AutomaticRetryStatusCodesFromString("500,502"))
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.ChannelEndpoint{}))
	publishModelListPricingGeneration(t, map[string]string{"fixture": `{"schema_version":1,"mode":"per-request","price":0}`})
	settings := dto.ChannelSettings{PassThroughBodyEnabled: true, PassThroughResponseEnabled: true}
	backup := model.Channel{Id: 812, Type: constant.ChannelTypeOpenAI, Status: common.ChannelStatusEnabled}
	backup.SetSetting(settings)
	require.NoError(t, db.Create(&backup).Error)
	require.NoError(t, db.Create(&model.Ability{Group: "fixture", Model: "fixture", ChannelId: backup.Id, Enabled: true}).Error)
	const body = " {\"error\": {\"message\":\"upstream failure\",\"extra\":42}}\r\n"
	const messages = `{"model":"fixture","stream":true,"max_tokens":1,"messages":[{"role":"user","content":"test"}]}`
	for _, tt := range []struct {
		name          string
		format        types.RelayFormat
		channel       int
		path, request string
		status        int
	}{
		{"claude", types.RelayFormatClaude, constant.ChannelTypeAnthropic, "/v1/messages", messages, 502},
		{"responses", types.RelayFormatOpenAIResponses, constant.ChannelTypeOpenAI, "/v1/responses", `{"model":"fixture","input":"test"}`, 500},
		{"gemini", types.RelayFormatGemini, constant.ChannelTypeGemini, "/v1beta/models/fixture:generateContent", `{"contents":[{"parts":[{"text":"test"}]}]}`, 413},
		{"chat", types.RelayFormatOpenAI, constant.ChannelTypeOpenAI, "/v1/chat/completions", messages, 502},
		{"disabled", types.RelayFormatOpenAI, constant.ChannelTypeOpenAI, "/v1/chat/completions", messages, 502},
		{"disabled with rewrite", types.RelayFormatOpenAI, constant.ChannelTypeOpenAI, "/v1/chat/completions", messages, 502},
		{"mapped", types.RelayFormatOpenAI, constant.ChannelTypeOpenAI, "/v1/chat/completions", messages, 502},
		{"retry", types.RelayFormatOpenAI, constant.ChannelTypeOpenAI, "/v1/chat/completions", messages, 502},
		{"local after retry", types.RelayFormatOpenAI, constant.ChannelTypeOpenAI, "/v1/chat/completions", messages, 502},
	} {
		t.Run(tt.name, func(t *testing.T) {
			operation_setting.ErrorRewriteEnabled = tt.name != "disabled" && tt.name != "local after retry"
			common.RetryTimes = 0
			if tt.name == "retry" || tt.name == "local after retry" {
				common.RetryTimes = 1
			}
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, tt.path, strings.NewReader(tt.request))
			c.Request.Header.Set("Content-Type", "application/json")
			c.Set(common.RequestIdKey, "gateway-id")
			common.SetContextKey(c, constant.ContextKeyChannelType, tt.channel)
			common.SetContextKey(c, constant.ContextKeyChannelId, 811)
			common.SetContextKey(c, constant.ContextKeyOriginalModel, "fixture")
			common.SetContextKey(c, constant.ContextKeyUsingGroup, "fixture")
			common.SetContextKey(c, constant.ContextKeyTokenGroup, "fixture")
			cfg := settings
			cfg.PassThroughResponseEnabled = !strings.HasPrefix(tt.name, "disabled")
			common.SetContextKey(c, constant.ContextKeyChannelSetting, cfg)
			if tt.name == "mapped" {
				c.Set("status_code_mapping", `{"502":400}`)
			}
			calls := 0
			service.SetHttpClientForTest(&http.Client{Transport: nativeErrorTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				assert.False(t, c.Writer.Written())
				if calls == 2 && tt.name == "local after retry" {
					return nil, errors.New("offline")
				}
				payload := body
				if calls == 1 && common.RetryTimes == 1 {
					payload = "discard this attempt"
				}
				h := http.Header{}
				h.Set("Content-Type", "application/problem+json")
				h.Set("Retry-After", "7")
				h.Set("Request-Id", "upstream-id")
				h.Set("Connection", "X-Request-Id")
				for _, key := range []string{"X-Request-Id", "Set-Cookie", "Authorization", "X-Api-Key", "Proxy-Authenticate"} {
					h.Set(key, "omit")
				}
				return &http.Response{StatusCode: tt.status, Header: h, Body: io.NopCloser(strings.NewReader(payload)), Request: r}, nil
			})})
			Relay(c, tt.format)
			require.Equal(t, common.RetryTimes+1, calls, recorder.Body.String())
			if tt.name == "disabled with rewrite" {
				assert.Equal(t, http.StatusServiceUnavailable, recorder.Code)
				assert.JSONEq(t, `{"error":{"message":"The service encountered a temporary issue. Please retry later.","type":"server_error","param":"","code":"server_error"}}`, recorder.Body.String())
				return
			}
			if tt.name == "disabled" || tt.name == "local after retry" {
				assert.Equal(t, http.StatusServiceUnavailable, recorder.Code)
				assert.Contains(t, recorder.Body.String(), "gateway-id")
				assert.Empty(t, recorder.Header().Get("Request-Id"))
				return
			}
			assert.Equal(t, tt.status, recorder.Code)
			assert.Equal(t, body, recorder.Body.String())
			assert.Equal(t, "application/problem+json", recorder.Header().Get("Content-Type"))
			assert.Equal(t, "7", recorder.Header().Get("Retry-After"))
			assert.Equal(t, "upstream-id", recorder.Header().Get("Request-Id"))
			for _, key := range []string{"Connection", "X-Request-Id", "Set-Cookie", "Authorization", "X-Api-Key", "Proxy-Authenticate"} {
				assert.Empty(t, recorder.Header().Values(key), key)
			}
		})
	}

	// Exercise the distributor too: the only channel is excluded after the 502.
	common.RetryTimes = 1
	operation_setting.ErrorRewriteEnabled = true
	for _, tt := range []struct {
		name, group string
		native      bool
		wantCalls   int
	}{
		{"single channel", "fixture", true, 1},
		{"single channel disabled", "fixture", false, 1},
		{"no initial channel", "empty", true, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// Earlier retry cases also count toward this channel's circuit threshold.
			service.ResetChannelCircuit(backup.Id)
			cfg := settings
			cfg.PassThroughResponseEnabled = tt.native
			backup.SetSetting(cfg)
			require.NoError(t, db.Model(&backup).Update("setting", backup.Setting).Error)
			calls := 0
			service.SetHttpClientForTest(&http.Client{Transport: nativeErrorTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				h := http.Header{"Content-Type": {"application/problem+json"}, "Retry-After": {"7"}, "Request-Id": {"upstream-id"}}
				return &http.Response{StatusCode: 502, Header: h, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})})
			router := gin.New()
			router.POST("/v1/chat/completions", func(c *gin.Context) {
				common.SetContextKey(c, constant.ContextKeyUsingGroup, tt.group)
				common.SetContextKey(c, constant.ContextKeyTokenGroup, tt.group)
			}, middleware.Distribute(), func(c *gin.Context) { Relay(c, types.RelayFormatOpenAI) })
			recorder := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(messages))
			req.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(recorder, req)
			require.Equal(t, tt.wantCalls, calls, recorder.Body.String())
			if !tt.native || tt.wantCalls == 0 {
				assert.Equal(t, http.StatusServiceUnavailable, recorder.Code)
				assert.Contains(t, recorder.Body.String(), `"error":`)
				assert.NotContains(t, recorder.Body.String(), "upstream failure")
				assert.Empty(t, recorder.Header().Get("Request-Id"))
				return
			}
			assert.Equal(t, http.StatusBadGateway, recorder.Code)
			assert.Equal(t, body, recorder.Body.String())
			assert.Equal(t, "application/problem+json", recorder.Header().Get("Content-Type"))
			assert.Equal(t, "7", recorder.Header().Get("Retry-After"))
			assert.Equal(t, "upstream-id", recorder.Header().Get("Request-Id"))
		})
	}
}
