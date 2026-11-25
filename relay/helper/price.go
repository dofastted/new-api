package helper

import (
	"errors"
	"fmt"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/pkg/pricingruntime"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/setting/reasoning"
	"github.com/QuantumNous/new-api/types"

	"github.com/gin-gonic/gin"
)

func billingConfigValue(value *float64) float64 {
	if value == nil {
		return 0
	}
	return *value
}
func captureOrReuseBillingDecision(info *relaycommon.RelayInfo) (pricingruntime.BillingDecision, error) {
	if strings.TrimSpace(info.PriceData.BillingDecision.ConfigJSON) != "" {
		return info.PriceData.BillingDecision, nil
	}
	var lastErr error
	for _, name := range reasoning.BillingNameCandidates(info.OriginModelName) {
		decision, err := pricingruntime.CaptureBilling(name, model.BillingModifierPolicyKeyDefault)
		if err == nil {
			decision.RequestedModelID = info.OriginModelName
			return decision, nil
		}
		lastErr = err
		var unpriced *pricingruntime.ModelUnpricedError
		if !errors.As(err, &unpriced) {
			return pricingruntime.BillingDecision{}, err
		}
	}
	if lastErr == nil {
		return pricingruntime.BillingDecision{}, pricingruntime.ErrRequestedModelIDRequired
	}
	return pricingruntime.BillingDecision{}, lastErr
}

func priceDataFromBillingDecision(decision pricingruntime.BillingDecision) types.PriceData {
	config := decision.Config
	return types.PriceData{
		BillingDecision:      decision,
		ModelPrice:           billingConfigValue(config.Price),
		ModelRatio:           billingConfigValue(config.Ratio),
		CompletionRatio:      billingConfigValue(config.CompletionRatio),
		CacheRatio:           billingConfigValue(config.CacheRatio),
		CacheCreationRatio:   billingConfigValue(config.CreateCacheRatio),
		CacheCreation5mRatio: billingConfigValue(config.CreateCache5mRatio),
		CacheCreation1hRatio: billingConfigValue(config.CreateCache1hRatio),
		ImageRatio:           billingConfigValue(config.ImageRatio),
		AudioRatio:           billingConfigValue(config.AudioRatio),
		AudioCompletionRatio: billingConfigValue(config.AudioCompletionRatio),
		UsePrice:             config.Mode == pricingruntime.PricingModePerRequest,
	}
}

// HandleGroupRatio checks for "auto_group" in the context and updates the group ratio and relayInfo.UsingGroup if present
func HandleGroupRatio(ctx *gin.Context, relayInfo *relaycommon.RelayInfo) types.GroupRatioInfo {
	groupRatioInfo := types.GroupRatioInfo{
		GroupRatio:        1.0, // default ratio
		GroupSpecialRatio: -1,
	}

	// check auto group
	autoGroup, exists := ctx.Get("auto_group")
	if exists {
		logger.LogDebug(ctx, "final group: %s", autoGroup)
		relayInfo.UsingGroup = autoGroup.(string)
	}

	if groupRatio, ok := model.ProviderGroupUsageRatio(relayInfo.UsingGroup); ok {
		groupRatioInfo.GroupRatio = groupRatio
		return groupRatioInfo
	}

	groupRatioInfo.GroupRatio = ratio_setting.GetGroupRatio(relayInfo.UsingGroup)

	return groupRatioInfo
}

func ModelPriceHelper(c *gin.Context, info *relaycommon.RelayInfo, promptTokens int, meta *types.TokenCountMeta) (types.PriceData, error) {
	decision, err := captureOrReuseBillingDecision(info)
	if err != nil {
		return types.PriceData{}, err
	}

	priceData := priceDataFromBillingDecision(decision)
	priceData.GroupRatioInfo = HandleGroupRatio(c, info)

	if decision.Config.Mode == pricingruntime.PricingModeTieredExpr {
		return modelPriceHelperTiered(c, info, promptTokens, meta, priceData)
	}

	switch decision.Config.Mode {
	case pricingruntime.PricingModePerToken:
		preConsumedTokens := common.Max(promptTokens, common.PreConsumedQuota)
		if meta != nil && meta.MaxTokens != 0 {
			preConsumedTokens += meta.MaxTokens
		}
		ratio := priceData.ModelRatio * priceData.GroupRatioInfo.GroupRatio
		priceData.QuotaToPreConsume = int(float64(preConsumedTokens) * ratio)
	case pricingruntime.PricingModePerRequest:
		// Keep request-specific image pricing after immutable base-price capture.
		if meta != nil && meta.ImagePriceRatio != 0 {
			priceData.ModelPrice *= meta.ImagePriceRatio
		}
		priceData.QuotaToPreConsume = int(priceData.ModelPrice * common.QuotaPerUnit * priceData.GroupRatioInfo.GroupRatio)
	}

	if !operation_setting.GetQuotaSetting().EnableFreeModelPreConsume {
		if priceData.GroupRatioInfo.GroupRatio == 0 ||
			(priceData.UsePrice && priceData.ModelPrice == 0) ||
			(!priceData.UsePrice && priceData.ModelRatio == 0) {
			priceData.QuotaToPreConsume = 0
			priceData.FreeModel = true
		}
	}

	if common.DebugEnabled {
		logger.LogDebug(c, "model_price_helper result: %s", priceData.ToSetting())
	}
	info.PriceData = priceData
	return priceData, nil
}

// ModelPriceHelperPerCall 按次/按量计费的 PriceHelper (MJ、Task)
func ModelPriceHelperPerCall(c *gin.Context, info *relaycommon.RelayInfo) (types.PriceData, error) {
	decision, err := captureOrReuseBillingDecision(info)
	if err != nil {
		return types.PriceData{}, err
	}

	priceData := priceDataFromBillingDecision(decision)
	priceData.GroupRatioInfo = HandleGroupRatio(c, info)

	if priceData.UsePrice {
		priceData.Quota = int(priceData.ModelPrice * common.QuotaPerUnit * priceData.GroupRatioInfo.GroupRatio)
	} else {
		// 按量计费：以模型倍率的一半作为预扣额度
		priceData.Quota = int(priceData.ModelRatio / 2 * common.QuotaPerUnit * priceData.GroupRatioInfo.GroupRatio)
		priceData.ModelPrice = -1
	}

	if !operation_setting.GetQuotaSetting().EnableFreeModelPreConsume {
		if priceData.GroupRatioInfo.GroupRatio == 0 ||
			(priceData.UsePrice && priceData.ModelPrice == 0) ||
			(!priceData.UsePrice && priceData.ModelRatio == 0) {
			priceData.Quota = 0
			priceData.FreeModel = true
		}
	}

	info.PriceData = priceData
	return priceData, nil
}

func HasModelBillingConfig(modelName string) bool {
	_, err := pricingruntime.CaptureBilling(modelName, model.BillingModifierPolicyKeyDefault)
	return err == nil
}

func modelPriceHelperTiered(c *gin.Context, info *relaycommon.RelayInfo, promptTokens int, meta *types.TokenCountMeta, priceData types.PriceData) (types.PriceData, error) {
	exprStr := priceData.BillingDecision.Config.BillingExpr
	estimatedCompletionTokens := 0
	if meta != nil && meta.MaxTokens != 0 {
		estimatedCompletionTokens = meta.MaxTokens
	}

	requestInput, err := ResolveIncomingBillingExprRequestInput(c, info)
	if err != nil {
		return types.PriceData{}, err
	}

	rawCost, trace, err := billingexpr.RunExprWithRequest(exprStr, billingexpr.TokenParams{
		P:   float64(promptTokens),
		C:   float64(estimatedCompletionTokens),
		Len: float64(promptTokens),
	}, requestInput)
	if err != nil {
		return types.PriceData{}, fmt.Errorf("model %s tiered expr run failed: %w", info.OriginModelName, err)
	}

	// Expression coefficients are $/1M tokens prices; convert to quota the same way per-call billing does.
	quotaBeforeGroup := rawCost / 1_000_000 * common.QuotaPerUnit
	priceData.QuotaToPreConsume = billingexpr.QuotaRound(quotaBeforeGroup * priceData.GroupRatioInfo.GroupRatio)

	if !operation_setting.GetQuotaSetting().EnableFreeModelPreConsume && priceData.GroupRatioInfo.GroupRatio == 0 {
		priceData.QuotaToPreConsume = 0
		priceData.FreeModel = true
	}

	snapshot := &billingexpr.BillingSnapshot{
		BillingMode:               pricingruntime.PricingModeTieredExpr,
		ModelName:                 info.OriginModelName,
		ExprString:                exprStr,
		ExprHash:                  billingexpr.ExprHashString(exprStr),
		GroupRatio:                priceData.GroupRatioInfo.GroupRatio,
		EstimatedPromptTokens:     promptTokens,
		EstimatedCompletionTokens: estimatedCompletionTokens,
		EstimatedQuotaBeforeGroup: quotaBeforeGroup,
		EstimatedQuotaAfterGroup:  priceData.QuotaToPreConsume,
		EstimatedTier:             trace.MatchedTier,
		QuotaPerUnit:              common.QuotaPerUnit,
		ExprVersion:               billingexpr.ExprVersion(exprStr),
	}
	info.TieredBillingSnapshot = snapshot
	info.BillingRequestInput = &requestInput

	logger.LogDebug(c, "model_price_helper_tiered result: model=%s preConsume=%d quotaBeforeGroup=%.2f groupRatio=%.2f tier=%s", info.OriginModelName, priceData.QuotaToPreConsume, quotaBeforeGroup, priceData.GroupRatioInfo.GroupRatio, trace.MatchedTier)

	info.PriceData = priceData
	return priceData, nil
}
