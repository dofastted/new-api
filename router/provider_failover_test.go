package router

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	primaryAuth  = "Bearer upstream-key"
	backupAuth   = "Bearer backup-key"
	failoverBody = `{"model":"gpt-6-sol","input":"hi","stream":false}`
	failoverOK   = `{"id":"resp_1","object":"response","status":"completed","model":"gpt-6-sol","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`
)

// failoverRouter serves gpt-6-sol from channel 17 first and channel 18 next. Both
// sit in the "codex" group, or, for an auto token, 18 sits in the following group.
func failoverRouter(t *testing.T, auto bool, limits model.ProviderChannelLimits, upstream http.HandlerFunc) *gin.Engine {
	t.Helper()
	engine := nativeRouter(t, upstream)
	retries, cooldown := common.RetryTimes, setting.ChannelRateLimitCooldownSeconds
	common.RetryTimes, setting.ChannelRateLimitCooldownSeconds = 1, 0
	model.ResetChannelCircuit(17)
	t.Cleanup(func() {
		common.RetryTimes, setting.ChannelRateLimitCooldownSeconds = retries, cooldown
		model.ResetChannelCircuit(17)
	})

	var primary model.Channel
	require.NoError(t, model.DB.First(&primary, 17).Error)
	backupGroupID, backupGroup := 2, "codex"
	if auto {
		backupGroupID, backupGroup = 3, "backup"
		require.NoError(t, model.DB.Create(&[]model.ProviderGroup{
			{Id: 3, Name: "backup", DisplayName: "backup", Status: model.ProviderGroupStatusEnabled},
			{Id: 4, Name: "auto", DisplayName: "auto", Status: model.ProviderGroupStatusEnabled, IsAuto: true},
		}).Error)
		require.NoError(t, model.DB.Create(&[]model.ProviderGroupAutoRule{
			{RouteType: model.ProviderRouteTypeResponses, CandidateGroup: "codex", SortOrder: 0, Enabled: true},
			{RouteType: model.ProviderRouteTypeResponses, CandidateGroup: "backup", SortOrder: 1, Enabled: true},
		}).Error)
		require.NoError(t, model.DB.Model(&model.Token{}).Where("user_id = ?", 1).Update("group", "auto").Error)
	}
	primaryPriority, backupPriority := int64(2), int64(1)
	require.NoError(t, model.DB.Create(&model.Channel{Id: 18, Type: constant.ChannelTypeOpenAI, Key: "backup-key", Status: common.ChannelStatusEnabled, Name: "backup", BaseURL: primary.BaseURL, Group: backupGroup, Models: "gpt-6-sol"}).Error)
	require.NoError(t, model.DB.Create(&model.ProviderGroupChannel{ProviderGroupId: backupGroupID, GroupName: backupGroup, ChannelId: 18, Priority: &backupPriority, Enabled: true}).Error)
	require.NoError(t, model.DB.Model(&model.ProviderGroupChannel{}).Where("channel_id = ?", 17).Updates(map[string]any{
		"priority":        primaryPriority,
		"max_concurrency": limits.MaxConcurrency,
		"max_failures":    limits.MaxFailures,
	}).Error)
	require.NoError(t, model.RebuildAbilitiesFromProviderGroups())
	enableFreeResponsesRelay(t)
	return engine
}

func TestProviderFailureLimitSwitchesProvider(t *testing.T) {
	tests := []struct {
		name          string
		maxFailures   int
		failureStatus int
		failures      int
		want          []string
		wantStatus    int
	}{
		{"second failure switches", 2, http.StatusServiceUnavailable, 2, []string{primaryAuth, primaryAuth, backupAuth}, http.StatusOK},
		{"upstream 429 counts as failure", 2, http.StatusTooManyRequests, 2, []string{primaryAuth, primaryAuth, backupAuth}, http.StatusOK},
		{"recovery keeps the provider", 2, http.StatusServiceUnavailable, 1, []string{primaryAuth, primaryAuth}, http.StatusOK},
		{"client error is not repeated", 2, http.StatusBadRequest, 2, []string{primaryAuth}, http.StatusBadRequest},
		{"unset switches on the first failure", 0, http.StatusServiceUnavailable, 2, []string{primaryAuth, backupAuth}, http.StatusOK},
		{"unset returns upstream 429", 0, http.StatusTooManyRequests, 2, []string{primaryAuth}, http.StatusTooManyRequests},
	}
	for _, auto := range []bool{false, true} {
		for _, tt := range tests {
			name := "group token/" + tt.name
			if auto {
				name = "auto token/" + tt.name
			}
			t.Run(name, func(t *testing.T) {
				var attempts []string
				engine := failoverRouter(t, auto, model.ProviderChannelLimits{MaxFailures: tt.maxFailures}, func(writer http.ResponseWriter, request *http.Request) {
					attempts = append(attempts, request.Header.Get("Authorization"))
					writer.Header().Set("Content-Type", "application/json")
					if len(attempts) <= tt.failures && request.Header.Get("Authorization") == primaryAuth {
						writer.WriteHeader(tt.failureStatus)
						_, _ = io.WriteString(writer, `{"error":{"message":"pool overloaded","type":"upstream_error"}}`)
						return
					}
					_, _ = io.WriteString(writer, failoverOK)
				})

				response := postNative(engine, "owner", "/v1/responses", failoverBody)

				assert.Equal(t, tt.wantStatus, response.Code, response.Body.String())
				assert.Equal(t, tt.want, attempts)
			})
		}
	}
}

func TestProviderConcurrencyLimitSwitchesProvider(t *testing.T) {
	for _, auto := range []bool{false, true} {
		name := "group token"
		if auto {
			name = "auto token"
		}
		t.Run(name, func(t *testing.T) {
			var lock sync.Mutex
			var attempts []string
			entered, finish := make(chan struct{}), make(chan struct{})
			engine := failoverRouter(t, auto, model.ProviderChannelLimits{MaxConcurrency: 1}, func(writer http.ResponseWriter, request *http.Request) {
				lock.Lock()
				attempts = append(attempts, request.Header.Get("Authorization"))
				first := len(attempts) == 1
				lock.Unlock()
				if first {
					close(entered)
					<-finish
				}
				writer.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(writer, failoverOK)
			})

			held := make(chan *httptest.ResponseRecorder, 1)
			go func() { held <- postNative(engine, "owner", "/v1/responses", failoverBody) }()
			select {
			case <-entered:
			case <-time.After(10 * time.Second):
				close(finish)
				require.FailNow(t, "first request never reached the primary provider")
			}

			overflow := postNative(engine, "owner", "/v1/responses", failoverBody)
			close(finish)
			first := <-held
			afterRelease := postNative(engine, "owner", "/v1/responses", failoverBody)

			assert.Equal(t, http.StatusOK, overflow.Code, overflow.Body.String())
			assert.Equal(t, http.StatusOK, first.Code, first.Body.String())
			assert.Equal(t, http.StatusOK, afterRelease.Code, afterRelease.Body.String())
			assert.Equal(t, []string{primaryAuth, backupAuth, primaryAuth}, attempts)
		})
	}
}

func TestProviderConcurrencySlotIsReleasedAfterFailure(t *testing.T) {
	var attempts []string
	engine := failoverRouter(t, false, model.ProviderChannelLimits{MaxConcurrency: 1, MaxFailures: 2}, func(writer http.ResponseWriter, request *http.Request) {
		attempts = append(attempts, request.Header.Get("Authorization"))
		writer.Header().Set("Content-Type", "application/json")
		if request.Header.Get("Authorization") == primaryAuth {
			writer.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(writer, `{"error":{"message":"pool overloaded","type":"upstream_error"}}`)
			return
		}
		_, _ = io.WriteString(writer, failoverOK)
	})

	for range 2 {
		response := postNative(engine, "owner", "/v1/responses", failoverBody)
		assert.Equal(t, http.StatusOK, response.Code, response.Body.String())
	}
	assert.Equal(t, []string{primaryAuth, primaryAuth, backupAuth, primaryAuth, primaryAuth, backupAuth}, attempts)
}

func TestAutoWaitReconsidersGroupsSkippedAsFull(t *testing.T) {
	failoverRouter(t, true, model.ProviderChannelLimits{}, func(http.ResponseWriter, *http.Request) {})
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	param := &service.RetryParam{Ctx: ctx, TokenGroup: "auto", ModelName: "gpt-6-sol", RequestPath: "/v1/responses"}
	next := func() int {
		channel, _, err := service.CacheGetRandomSatisfiedChannel(param)
		require.NoError(t, err)
		if channel == nil {
			return 0
		}
		return channel.Id
	}

	require.Equal(t, 17, next())
	param.ExcludeRateLimitedChannel(17)
	require.Equal(t, 18, next())
	param.ExcludeRateLimitedChannel(18)
	require.Equal(t, 0, next())

	param.ResetRateLimitedChannelExclusions()
	assert.Equal(t, 17, next())
}
