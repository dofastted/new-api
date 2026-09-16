package helper

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/pkg/pricingruntime"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func pricingHelperGeneration(revision int64, configs map[string]string) *pricingruntime.PricingGeneration {
	const policyJSON = `{"schema_version":1}`
	policySum := sha256.Sum256([]byte(policyJSON))
	prices := make(map[string]pricingruntime.ResolvedPrice, len(configs))
	for modelName, configJSON := range configs {
		price := pricingruntime.ResolvedPrice{
			CanonicalModelID: modelName,
			Authority:        pricingruntime.AuthorityOfficial,
			ConfigJSON:       configJSON,
		}
		if configJSON == "" {
			price.Authority = pricingruntime.AuthorityUnpriced
		} else {
			configSum := sha256.Sum256([]byte(configJSON))
			price.ConfigHash = fmt.Sprintf("%x", configSum)
		}
		prices[modelName] = price
	}
	return &pricingruntime.PricingGeneration{
		Revision:            revision,
		OfficialSnapshotID:  fmt.Sprintf("snapshot-%d", revision),
		BuiltFromInputsHash: fmt.Sprintf("inputs-%d", revision),
		ExactAliases:        map[string]string{},
		PatternAliases:      []pricingruntime.AliasBinding{},
		Prices:              prices,
		ModifierPolicies: map[string]pricingruntime.ModifierPolicy{
			model.BillingModifierPolicyKeyDefault: {
				PolicyKey:     model.BillingModifierPolicyKeyDefault,
				SchemaVersion: 1,
				PolicyJSON:    policyJSON,
				PolicyHash:    fmt.Sprintf("%x", policySum),
			},
		},
	}
}

func installPricingHelperGeneration(t *testing.T, generation *pricingruntime.PricingGeneration) {
	t.Helper()
	require.NoError(t, generation.Validate())
	previous := pricingruntime.Global.SwapForTest(generation)
	t.Cleanup(func() {
		pricingruntime.Global.RestoreForTest(previous)
	})
}

func TestHandleGroupRatioUsesProviderGroupBeforeLegacyRatio(t *testing.T) {
	gin.SetMode(gin.TestMode)

	oldDB := model.DB
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	model.DB = db
	t.Cleanup(func() {
		model.DB = oldDB
	})
	require.NoError(t, db.AutoMigrate(&model.ProviderGroup{}))

	oldGroupRatio := ratio_setting.GroupRatio2JSONString()
	oldGroupGroupRatio := ratio_setting.GroupGroupRatio2JSONString()
	t.Cleanup(func() {
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(oldGroupRatio))
		require.NoError(t, ratio_setting.UpdateGroupGroupRatioByJSONString(oldGroupGroupRatio))
	})
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"sync-ratio":9,"legacy-ratio":0.5}`))
	require.NoError(t, ratio_setting.UpdateGroupGroupRatioByJSONString(`{"default":{"sync-ratio":8,"legacy-ratio":7}}`))
	require.NoError(t, db.Create(&model.ProviderGroup{
		Name:        "sync-ratio",
		DisplayName: "sync-ratio",
		Status:      model.ProviderGroupStatusEnabled,
		UsageRatio:  0.25,
	}).Error)

	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	providerInfo := &relaycommon.RelayInfo{UserGroup: "default", UsingGroup: "sync-ratio"}
	providerRatio := HandleGroupRatio(ctx, providerInfo)
	require.Equal(t, 0.25, providerRatio.GroupRatio)
	require.False(t, providerRatio.HasSpecialRatio)

	legacyInfo := &relaycommon.RelayInfo{UsingGroup: "legacy-ratio"}
	legacyRatio := HandleGroupRatio(ctx, legacyInfo)
	require.Equal(t, 0.5, legacyRatio.GroupRatio)
}

func TestModelPriceHelperTieredUsesPreloadedRequestInput(t *testing.T) {
	gin.SetMode(gin.TestMode)
	installPricingHelperGeneration(t, pricingHelperGeneration(101, map[string]string{
		"tiered-test-model": `{"schema_version":1,"mode":"tiered_expr","ratio":7,"billing_expr":"param(\"stream\") == true ? tier(\"stream\", p * 3) : tier(\"base\", p * 2)"}`,
	}))

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	req := httptest.NewRequest(http.MethodPost, "/api/channel/test/1", nil)
	req.Body = nil
	req.ContentLength = 0
	req.Header.Set("Content-Type", "application/json")
	ctx.Request = req
	ctx.Set("group", "default")

	info := &relaycommon.RelayInfo{
		OriginModelName: "tiered-test-model",
		UserGroup:       "default",
		UsingGroup:      "default",
		RequestHeaders:  map[string]string{"Content-Type": "application/json"},
		BillingRequestInput: &billingexpr.RequestInput{
			Headers: map[string]string{"Content-Type": "application/json"},
			Body:    []byte(`{"stream":true}`),
		},
	}

	priceData, err := ModelPriceHelper(ctx, info, 1000, &types.TokenCountMeta{})
	require.NoError(t, err)
	require.Equal(t, 1500, priceData.QuotaToPreConsume)
	require.Equal(t, 7.0, priceData.ModelRatio)
	require.Equal(t, int64(101), priceData.BillingDecision.Revision)
	require.Equal(t, model.BillingModifierPolicyKeyDefault, priceData.BillingDecision.PolicyKey)
	require.NotNil(t, info.TieredBillingSnapshot)
	require.Equal(t, "stream", info.TieredBillingSnapshot.EstimatedTier)
	require.Equal(t, pricingruntime.PricingModeTieredExpr, info.TieredBillingSnapshot.BillingMode)
	require.Equal(t, common.QuotaPerUnit, info.TieredBillingSnapshot.QuotaPerUnit)
	require.Equal(t, priceData, info.PriceData)
}

func TestModelPriceHelperProjectsCapturedModes(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("per-token projects every complete field before preconsume", func(t *testing.T) {
		installPricingHelperGeneration(t, pricingHelperGeneration(102, map[string]string{
			"token-model": `{"schema_version":1,"mode":"per-token","ratio":2,"completion_ratio":3,"cache_ratio":0.4,"create_cache_ratio":1.25,"create_cache_5m_ratio":1.25,"create_cache_1h_ratio":2,"image_ratio":1.5,"audio_ratio":0.75,"audio_completion_ratio":1.8}`,
		}))
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		info := &relaycommon.RelayInfo{OriginModelName: "token-model"}

		priceData, err := ModelPriceHelper(ctx, info, 1000, &types.TokenCountMeta{MaxTokens: 200})
		require.NoError(t, err)
		require.False(t, priceData.UsePrice)
		require.Equal(t, 2.0, priceData.ModelRatio)
		require.Equal(t, 3.0, priceData.CompletionRatio)
		require.Equal(t, 0.4, priceData.CacheRatio)
		require.Equal(t, 1.25, priceData.CacheCreationRatio)
		require.Equal(t, 1.25, priceData.CacheCreation5mRatio)
		require.Equal(t, 2.0, priceData.CacheCreation1hRatio)
		require.Equal(t, 1.5, priceData.ImageRatio)
		require.Equal(t, 0.75, priceData.AudioRatio)
		require.Equal(t, 1.8, priceData.AudioCompletionRatio)
		preConsumedTokens := common.Max(1000, common.PreConsumedQuota) + 200
		require.Equal(t, preConsumedTokens*2, priceData.QuotaToPreConsume)
		require.Equal(t, priceData.BillingDecision.ConfigHash, info.PriceData.BillingDecision.ConfigHash)
	})

	t.Run("per-request applies image multiplier after base capture", func(t *testing.T) {
		installPricingHelperGeneration(t, pricingHelperGeneration(103, map[string]string{
			"request-model": `{"schema_version":1,"mode":"per-request","price":2}`,
		}))
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		info := &relaycommon.RelayInfo{OriginModelName: "request-model"}

		priceData, err := ModelPriceHelper(ctx, info, 1000, &types.TokenCountMeta{ImagePriceRatio: 1.5})
		require.NoError(t, err)
		require.True(t, priceData.UsePrice)
		require.Equal(t, 3.0, priceData.ModelPrice)
		require.Equal(t, 2.0, *priceData.BillingDecision.Config.Price)
		require.Equal(t, int(3*common.QuotaPerUnit), priceData.QuotaToPreConsume)
	})
}

func TestModelPriceHelperPerCallUsesCapturedMode(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tests := []struct {
		name      string
		modelName string
		config    string
		wantPrice float64
		wantRatio float64
		wantQuota int
	}{
		{name: "per-request", modelName: "per-call-price", config: `{"schema_version":1,"mode":"per-request","price":2}`, wantPrice: 2, wantQuota: int(2 * common.QuotaPerUnit)},
		{name: "per-token", modelName: "per-call-ratio", config: `{"schema_version":1,"mode":"per-token","ratio":4,"completion_ratio":2,"cache_ratio":0,"create_cache_ratio":0,"create_cache_5m_ratio":0,"create_cache_1h_ratio":0,"image_ratio":0,"audio_ratio":0,"audio_completion_ratio":0}`, wantPrice: -1, wantRatio: 4, wantQuota: int(2 * common.QuotaPerUnit)},
	}
	for index, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			installPricingHelperGeneration(t, pricingHelperGeneration(int64(110+index), map[string]string{test.modelName: test.config}))
			ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
			info := &relaycommon.RelayInfo{OriginModelName: test.modelName}

			priceData, err := ModelPriceHelperPerCall(ctx, info)
			require.NoError(t, err)
			require.Equal(t, test.wantPrice, priceData.ModelPrice)
			require.Equal(t, test.wantRatio, priceData.ModelRatio)
			require.Equal(t, test.wantQuota, priceData.Quota)
			require.Equal(t, priceData, info.PriceData)
		})
	}
}

func TestHasModelBillingConfigAcceptsExplicitZeroAndRejectsTypedUnpriced(t *testing.T) {
	gin.SetMode(gin.TestMode)
	installPricingHelperGeneration(t, pricingHelperGeneration(120, map[string]string{
		"zero-token": `{"schema_version":1,"mode":"per-token","ratio":0,"completion_ratio":0,"cache_ratio":0,"create_cache_ratio":0,"create_cache_5m_ratio":0,"create_cache_1h_ratio":0,"image_ratio":0,"audio_ratio":0,"audio_completion_ratio":0}`,
		"zero-call":  `{"schema_version":1,"mode":"per-request","price":0}`,
		"unpriced":   "",
	}))

	require.True(t, HasModelBillingConfig("zero-token"))
	require.True(t, HasModelBillingConfig("zero-call"))
	require.False(t, HasModelBillingConfig("unpriced"))

	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	zeroData, err := ModelPriceHelper(ctx, &relaycommon.RelayInfo{OriginModelName: "zero-token"}, 1000, &types.TokenCountMeta{})
	require.NoError(t, err)
	require.Zero(t, zeroData.ModelRatio)
	require.Equal(t, pricingruntime.AuthorityOfficial, zeroData.BillingDecision.Authority)

	unpricedInfo := &relaycommon.RelayInfo{OriginModelName: "unpriced"}
	unpricedInfo.UserSetting.AcceptUnsetRatioModel = true
	_, err = ModelPriceHelper(ctx, unpricedInfo, 1000, &types.TokenCountMeta{})
	require.ErrorIs(t, err, pricingruntime.ErrModelUnpriced)
	var typed *pricingruntime.ModelUnpricedError
	require.True(t, errors.As(err, &typed))
	require.Equal(t, "unpriced", typed.RequestedModelID)
}

type publishOnRead struct {
	reader  io.Reader
	once    sync.Once
	publish func()
}

func (r *publishOnRead) Read(p []byte) (int, error) {
	r.once.Do(r.publish)
	return r.reader.Read(p)
}

func TestModelPriceHelperKeepsOneDecisionAcrossMidRequestPublication(t *testing.T) {
	gin.SetMode(gin.TestMode)
	oldGeneration := pricingHelperGeneration(130, map[string]string{
		"moving-model": `{"schema_version":1,"mode":"tiered_expr","billing_expr":"tier(\"old\", p * 2)"}`,
	})
	installPricingHelperGeneration(t, oldGeneration)
	newGeneration := pricingHelperGeneration(131, map[string]string{
		"moving-model": `{"schema_version":1,"mode":"tiered_expr","billing_expr":"tier(\"new\", p * 99)"}`,
	})
	require.NoError(t, newGeneration.Validate())

	published := false
	body := &publishOnRead{
		reader: bytes.NewBufferString(`{"stream":true}`),
		publish: func() {
			published = true
			pricingruntime.Global.SwapForTest(newGeneration)
		},
	}
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", body)
	ctx.Request.Header.Set("Content-Type", "application/json")
	info := &relaycommon.RelayInfo{
		OriginModelName: "moving-model",
		RequestHeaders:  map[string]string{"Content-Type": "application/json"},
	}

	priceData, err := ModelPriceHelper(ctx, info, 1000, &types.TokenCountMeta{})
	require.NoError(t, err)
	require.True(t, published)
	require.Equal(t, int64(130), priceData.BillingDecision.Revision)
	require.Equal(t, oldGeneration.Prices["moving-model"].ConfigHash, priceData.BillingDecision.ConfigHash)
	require.Equal(t, `tier("old", p * 2)`, priceData.BillingDecision.Config.BillingExpr)
	require.Equal(t, priceData.BillingDecision, info.PriceData.BillingDecision)
	require.Equal(t, priceData.BillingDecision.Config.BillingExpr, info.TieredBillingSnapshot.ExprString)
	require.Equal(t, "old", info.TieredBillingSnapshot.EstimatedTier)
	require.Equal(t, 1000, priceData.QuotaToPreConsume)
}
