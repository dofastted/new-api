package controller

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestSettleTestQuotaUsesTieredBilling(t *testing.T) {
	expr := `param("stream") == true ? tier("stream", p * 3) : tier("base", p * 2)`
	priceData := types.PriceData{
		BillingDecision:   capturedChannelTestBillingDecision(t, "channel-test-model", expr),
		ModelRatio:        1,
		CompletionRatio:   2,
		QuotaToPreConsume: 1500,
		GroupRatioInfo:    types.GroupRatioInfo{GroupRatio: 1},
	}
	info := &relaycommon.RelayInfo{
		OriginModelName: "channel-test-model",
		PriceData:       priceData,
		TieredBillingSnapshot: &billingexpr.BillingSnapshot{
			BillingMode:               "tiered_expr",
			ModelName:                 "channel-test-model",
			ExprString:                expr,
			ExprHash:                  billingexpr.ExprHashString(expr),
			GroupRatio:                1,
			EstimatedPromptTokens:     1000,
			EstimatedQuotaBeforeGroup: 1500,
			EstimatedQuotaAfterGroup:  1500,
			EstimatedTier:             "stream",
			QuotaPerUnit:              common.QuotaPerUnit,
			ExprVersion:               1,
		},
		BillingRequestInput: &billingexpr.RequestInput{
			Body: []byte(`{"stream":true}`),
		},
		FinalPreConsumedQuota: 1500,
	}

	quota, result := settleTestQuota(info, priceData, &dto.Usage{
		PromptTokens: 1000,
	})

	require.Equal(t, 1500, quota)
	require.NotNil(t, result)
	require.Equal(t, "stream", result.MatchedTier)
}

func TestBuildTestLogOtherInjectsTieredInfo(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())

	expr := `tier("base", p * 2)`
	priceData := types.PriceData{
		BillingDecision: capturedChannelTestBillingDecision(t, "channel-test-model", expr),
		GroupRatioInfo:  types.GroupRatioInfo{GroupRatio: 1},
	}
	info := &relaycommon.RelayInfo{
		OriginModelName: "channel-test-model",
		PriceData:       priceData,
		TieredBillingSnapshot: &billingexpr.BillingSnapshot{
			BillingMode: "tiered_expr",
			ExprString:  expr,
			ExprHash:    billingexpr.ExprHashString(expr),
			GroupRatio:  1,
		},
		ChannelMeta: &relaycommon.ChannelMeta{},
	}
	usage := &dto.Usage{
		PromptTokensDetails: dto.InputTokenDetails{
			CachedTokens: 12,
		},
	}

	other := buildTestLogOther(ctx, info, priceData, usage, &billingexpr.TieredResult{
		MatchedTier: "base",
	})

	require.Equal(t, "tiered_expr", other["billing_mode"])
	require.Equal(t, "base", other["matched_tier"])
	require.NotEmpty(t, other["expr_b64"])
	require.Equal(t, priceData.BillingDecision.ConfigHash, other["pricing_config_hash"])
	require.Equal(t, priceData.BillingDecision.PolicyHash, other["billing_policy_hash"])
}

func TestResolveChannelTestUserIDUsesRequestUser(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Set("id", 2)

	userID, err := resolveChannelTestUserID(ctx)

	require.NoError(t, err)
	require.Equal(t, 2, userID)
}

func TestSelectChannelsForAutomaticTestPassiveRecoveryOnlyUsesAutoDisabled(t *testing.T) {
	channels := []*model.Channel{
		{Id: 1, Status: common.ChannelStatusEnabled},
		{Id: 2, Status: common.ChannelStatusAutoDisabled},
		{Id: 3, Status: common.ChannelStatusManuallyDisabled},
	}

	selected := selectChannelsForAutomaticTest(channels, operation_setting.ChannelTestModePassiveRecovery)

	require.Len(t, selected, 1)
	require.Equal(t, 2, selected[0].Id)
}

func TestSelectChannelsForAutomaticTestScheduledSkipsManualDisabled(t *testing.T) {
	channels := []*model.Channel{
		{Id: 1, Status: common.ChannelStatusEnabled},
		{Id: 2, Status: common.ChannelStatusAutoDisabled},
		{Id: 3, Status: common.ChannelStatusManuallyDisabled},
	}

	selected := selectChannelsForAutomaticTest(channels, operation_setting.ChannelTestModeScheduledAll)

	require.Len(t, selected, 2)
	require.Equal(t, 1, selected[0].Id)
	require.Equal(t, 2, selected[1].Id)
}

func TestTestAllChannelsRejectsExistingActiveTask(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.SystemTask{}, &model.SystemTaskLock{}))

	existing, err := model.CreateSystemTask(model.SystemTaskTypeChannelTest, nil, nil)
	require.NoError(t, err)

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/channel/test", nil)

	TestAllChannels(ctx)

	require.Equal(t, http.StatusConflict, recorder.Code)
	require.Contains(t, recorder.Body.String(), existing.TaskID)
	require.Contains(t, recorder.Body.String(), "已有通道测试任务正在运行或等待中")
}

func resetChannelTestResultCacheForTest(t *testing.T) {
	t.Helper()
	oldRedisEnabled := common.RedisEnabled
	common.RedisEnabled = false
	service.PurgeChannelTestResultCache()
	t.Cleanup(func() {
		service.PurgeChannelTestResultCache()
		common.RedisEnabled = oldRedisEnabled
	})
}

func TestChannelRunsManualClaudeProbeDespiteCachedFailure(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.ChannelEndpoint{}))
	service.InitHttpClient()
	resetChannelTestResultCacheForTest(t)
	oldLogConsumeEnabled := common.LogConsumeEnabled
	common.LogConsumeEnabled = false
	t.Cleanup(func() {
		common.LogConsumeEnabled = oldLogConsumeEnabled
	})

	modelName := "grok-claude"
	publishModelListPricingGeneration(t, map[string]string{modelName: modelListTestPerRequestConfig})
	probeCalls := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probeCalls++
		require.Equal(t, "/v1/messages", r.URL.Path)
		requestBody, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.Contains(t, string(requestBody), `"model":"grok-claude"`)
		require.Contains(t, string(requestBody), `"content":"hi"`)
		w.Header().Set("Content-Type", "application/json")
		_, err = w.Write([]byte(`{"id":"msg_test","type":"message","role":"assistant","model":"grok-claude","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`))
		require.NoError(t, err)
	}))
	t.Cleanup(upstream.Close)

	require.NoError(t, db.Create(&model.User{
		Id:       1,
		Username: "root",
		Password: "password123",
		Role:     common.RoleRootUser,
		Status:   common.UserStatusEnabled,
		Group:    "default",
		Setting:  `{"accept_unset_model_ratio_model":true}`,
		Quota:    1000000,
	}).Error)
	require.NoError(t, db.Create(&model.Channel{
		Id:      101,
		Type:    constant.ChannelTypeAnthropic,
		Name:    "grok-claude-manual",
		Key:     "sk-test",
		BaseURL: common.GetPointer(upstream.URL),
		Models:  modelName,
		Status:  common.ChannelStatusEnabled,
	}).Error)
	setCachedChannelTestResult(channelTestCacheKey(101, modelName, "", false), channelTestCachedResult{
		Success:  false,
		Message:  "cached stale failure",
		Time:     9.99,
		TestedAt: 12345,
	})

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Params = gin.Params{{Key: "id", Value: "101"}}
	ctx.Set("id", 1)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/api/channel/test/101?model=grok-claude", nil)

	TestChannel(ctx)

	require.Equal(t, http.StatusOK, recorder.Code)
	require.Equal(t, 1, probeCalls)
	var body map[string]any
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &body))
	require.Equal(t, true, body["success"])
	require.Equal(t, false, body["cached"])
	cached, found := service.GetCachedChannelTestResult(channelTestCacheKey(101, modelName, "", false))
	require.True(t, found)
	require.True(t, cached.Success)
}
