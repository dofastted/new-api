package service

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/pricingruntime"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

var (
	// ErrTaskPricingCaptureInvalid is returned when cutover capture fields are
	// present but frozen config cannot be reconstructed/verified. Callers must
	// fail closed: keep precharge, never fall back to live maps.
	ErrTaskPricingCaptureInvalid = errors.New("task pricing cutover capture invalid")
)

// LogTaskConsumption 记录任务消费日志和统计信息（仅记录，不涉及实际扣费）。
// 实际扣费已由 BillingSession（PreConsumeBilling + SettleBilling）完成。
func LogTaskConsumption(c *gin.Context, info *relaycommon.RelayInfo) {
	tokenName := c.GetString("token_name")
	logContent := fmt.Sprintf("操作 %s", info.Action)
	// 支持任务仅按次计费
	if common.StringsContains(constant.TaskPricePatches, info.OriginModelName) {
		logContent = fmt.Sprintf("%s，按次计费", logContent)
	} else {
		if len(info.PriceData.OtherRatios) > 0 {
			var contents []string
			for key, ra := range info.PriceData.OtherRatios {
				if 1.0 != ra {
					contents = append(contents, fmt.Sprintf("%s: %.2f", key, ra))
				}
			}
			if len(contents) > 0 {
				logContent = fmt.Sprintf("%s, 计算参数：%s", logContent, strings.Join(contents, ", "))
			}
		}
	}
	other := make(map[string]interface{})
	other["is_task"] = true
	other["request_path"] = c.Request.URL.Path
	other["model_price"] = info.PriceData.ModelPrice
	if info.PriceData.ModelRatio > 0 {
		other["model_ratio"] = info.PriceData.ModelRatio
	}
	other["group_ratio"] = info.PriceData.GroupRatioInfo.GroupRatio
	if info.PriceData.GroupRatioInfo.HasSpecialRatio {
		other["user_group_ratio"] = info.PriceData.GroupRatioInfo.GroupSpecialRatio
	}
	if info.IsModelMapped {
		other["is_model_mapped"] = true
		other["upstream_model_name"] = info.UpstreamModelName
	}
	model.RecordConsumeLog(c, info.UserId, model.RecordConsumeLogParams{
		ChannelId: info.ChannelId,
		ModelName: info.OriginModelName,
		TokenName: tokenName,
		Quota:     info.PriceData.Quota,
		Content:   logContent,
		TokenId:   info.TokenId,
		Group:     info.UsingGroup,
		Other:     other,
	})
	model.UpdateUserUsedQuotaAndRequestCount(info.UserId, info.PriceData.Quota)
	model.UpdateChannelUsedQuota(info.ChannelId, info.PriceData.Quota)
}

// ---------------------------------------------------------------------------
// 异步任务计费辅助函数
// ---------------------------------------------------------------------------

// resolveTokenKey 通过 TokenId 运行时获取令牌 Key（用于 Redis 缓存操作）。
// 如果令牌已被删除或查询失败，返回空字符串。
func resolveTokenKey(ctx context.Context, tokenId int, taskID string) string {
	token, err := model.GetTokenById(tokenId)
	if err != nil {
		logger.LogWarn(ctx, fmt.Sprintf("获取令牌 key 失败 (tokenId=%d, task=%s): %s", tokenId, taskID, err.Error()))
		return ""
	}
	return token.Key
}

// taskIsSubscription 判断任务是否通过订阅计费。
func taskIsSubscription(task *model.Task) bool {
	return task.PrivateData.BillingSource == BillingSourceSubscription && task.PrivateData.SubscriptionId > 0
}

// taskAdjustFunding 调整任务的资金来源（钱包或订阅），delta > 0 表示扣费，delta < 0 表示退还。
func taskAdjustFunding(task *model.Task, delta int) error {
	if taskIsSubscription(task) {
		return model.PostConsumeUserSubscriptionDelta(task.PrivateData.SubscriptionId, int64(delta))
	}
	if delta > 0 {
		return model.DecreaseUserQuota(task.UserId, delta, false)
	}
	return model.IncreaseUserQuota(task.UserId, -delta, false)
}

// taskAdjustTokenQuota 调整任务的令牌额度，delta > 0 表示扣费，delta < 0 表示退还。
// 需要通过 resolveTokenKey 运行时获取 key（不从 PrivateData 中读取）。
func taskAdjustTokenQuota(ctx context.Context, task *model.Task, delta int) {
	if task.PrivateData.TokenId <= 0 || delta == 0 {
		return
	}
	tokenKey := resolveTokenKey(ctx, task.PrivateData.TokenId, task.TaskID)
	if tokenKey == "" {
		return
	}
	var err error
	if delta > 0 {
		err = model.DecreaseTokenQuota(task.PrivateData.TokenId, tokenKey, delta)
	} else {
		err = model.IncreaseTokenQuota(task.PrivateData.TokenId, tokenKey, -delta)
	}
	if err != nil {
		logger.LogWarn(ctx, fmt.Sprintf("调整令牌额度失败 (delta=%d, task=%s): %s", delta, task.TaskID, err.Error()))
	}
}

// taskBillingOther 从 task 的 BillingContext 构建日志 Other 字段。
func taskBillingOther(task *model.Task) map[string]interface{} {
	other := make(map[string]interface{})
	if bc := task.PrivateData.BillingContext; bc != nil {
		other["model_price"] = bc.ModelPrice
		if bc.ModelRatio > 0 {
			other["model_ratio"] = bc.ModelRatio
		}
		other["group_ratio"] = bc.GroupRatio
		if len(bc.OtherRatios) > 0 {
			for k, v := range bc.OtherRatios {
				other[k] = v
			}
		}
		if bc.HasPricingCutoverCapture() {
			if id := strings.TrimSpace(bc.CanonicalModelID); id != "" {
				other["canonical_model_id"] = id
			}
			if h := strings.TrimSpace(bc.CapturedConfigHash); h != "" {
				other["captured_config_hash"] = h
			}
			if h := strings.TrimSpace(bc.CapturedPolicyHash); h != "" {
				other["captured_policy_hash"] = h
			}
			if bc.CapturedPricingRevision > 0 {
				other["captured_pricing_revision"] = bc.CapturedPricingRevision
			}
		}
	}
	props := task.Properties
	if props.UpstreamModelName != "" && props.UpstreamModelName != props.OriginModelName {
		other["is_model_mapped"] = true
		other["upstream_model_name"] = props.UpstreamModelName
	}
	return other
}

// taskModelName 从 BillingContext 或 Properties 中获取模型名称。
func taskModelName(task *model.Task) string {
	if bc := task.PrivateData.BillingContext; bc != nil && bc.OriginModelName != "" {
		return bc.OriginModelName
	}
	return task.Properties.OriginModelName
}

// RefundTaskQuota 统一的任务失败退款逻辑。
// 当异步任务失败时，将预扣的 quota 退还给用户（支持钱包和订阅），并退还令牌额度。
func RefundTaskQuota(ctx context.Context, task *model.Task, reason string) {
	quota := task.Quota
	if quota == 0 {
		return
	}

	// 1. 退还资金来源（钱包或订阅）
	if err := taskAdjustFunding(task, -quota); err != nil {
		logger.LogWarn(ctx, fmt.Sprintf("退还资金来源失败 task %s: %s", task.TaskID, err.Error()))
		return
	}

	// 2. 退还令牌额度
	taskAdjustTokenQuota(ctx, task, -quota)

	// 3. 记录日志
	other := taskBillingOther(task)
	other["task_id"] = task.TaskID
	other["reason"] = reason
	model.RecordTaskBillingLog(model.RecordTaskBillingLogParams{
		UserId:    task.UserId,
		LogType:   model.LogTypeRefund,
		Content:   "",
		ChannelId: task.ChannelId,
		ModelName: taskModelName(task),
		Quota:     quota,
		TokenId:   task.PrivateData.TokenId,
		Group:     task.Group,
		Other:     other,
	})
}

// RecalculateTaskQuota 通用的异步差额结算。
// actualQuota 是任务完成后的实际应扣额度，与预扣额度 (task.Quota) 做差额结算。
// reason 用于日志记录（例如 "token重算" 或 "adaptor调整"）。
func RecalculateTaskQuota(ctx context.Context, task *model.Task, actualQuota int, reason string) {
	if actualQuota <= 0 {
		return
	}
	preConsumedQuota := task.Quota
	quotaDelta := actualQuota - preConsumedQuota

	if quotaDelta == 0 {
		logger.LogInfo(ctx, fmt.Sprintf("任务 %s 预扣费准确（%s，%s）",
			task.TaskID, logger.LogQuota(actualQuota), reason))
		return
	}

	logger.LogInfo(ctx, fmt.Sprintf("任务 %s 差额结算：delta=%s（实际：%s，预扣：%s，%s）",
		task.TaskID,
		logger.LogQuota(quotaDelta),
		logger.LogQuota(actualQuota),
		logger.LogQuota(preConsumedQuota),
		reason,
	))

	// 调整资金来源
	if err := taskAdjustFunding(task, quotaDelta); err != nil {
		logger.LogError(ctx, fmt.Sprintf("差额结算资金调整失败 task %s: %s", task.TaskID, err.Error()))
		return
	}

	// 调整令牌额度
	taskAdjustTokenQuota(ctx, task, quotaDelta)

	task.Quota = actualQuota

	var logType int
	var logQuota int
	if quotaDelta > 0 {
		logType = model.LogTypeConsume
		logQuota = quotaDelta
		model.UpdateUserUsedQuotaAndRequestCount(task.UserId, quotaDelta)
		model.UpdateChannelUsedQuota(task.ChannelId, quotaDelta)
	} else {
		logType = model.LogTypeRefund
		logQuota = -quotaDelta
	}
	other := taskBillingOther(task)
	other["task_id"] = task.TaskID
	other["pre_consumed_quota"] = preConsumedQuota
	other["actual_quota"] = actualQuota
	model.RecordTaskBillingLog(model.RecordTaskBillingLogParams{
		UserId:    task.UserId,
		LogType:   logType,
		Content:   reason,
		ChannelId: task.ChannelId,
		ModelName: taskModelName(task),
		Quota:     logQuota,
		TokenId:   task.PrivateData.TokenId,
		Group:     task.Group,
		Other:     other,
	})
}

// RecalculateTaskQuotaByTokens 根据实际 token 消耗重新计费（异步差额结算）。
// 当任务成功且返回了 totalTokens 时，根据模型倍率和分组倍率重新计算实际扣费额度，
// 与预扣费的差额进行补扣或退还。支持钱包和订阅计费来源。
//
// Cutover capture: when CapturedConfigHash/PolicyHash/PricingRevision are set,
// rates are resolved only from the frozen generation/config identity. Live
// mutable ratio maps and the current pricing revision are never consulted.
// Hash mismatch or missing frozen config fails closed (keeps precharge).
func RecalculateTaskQuotaByTokens(ctx context.Context, task *model.Task, totalTokens int) {
	if totalTokens <= 0 {
		return
	}

	modelRatio, finalGroupRatio, otherMultiplier, err := resolveTaskTokenSettlementRates(task)
	if err != nil {
		logger.LogError(ctx, fmt.Sprintf(
			"任务 %s cutover capture token 结算 fail-closed: %s（保持预扣，禁止 live fallback）",
			task.TaskID, err.Error(),
		))
		return
	}
	if modelRatio <= 0 {
		// Legacy no-op: unpriced / fixed-price without token ratio.
		return
	}

	// 计算实际应扣费额度: totalTokens * modelRatio * groupRatio * otherMultiplier
	actualQuota := int(float64(totalTokens) * modelRatio * finalGroupRatio * otherMultiplier)

	reason := fmt.Sprintf("token重算：tokens=%d, modelRatio=%.2f, groupRatio=%.2f, otherMultiplier=%.4f", totalTokens, modelRatio, finalGroupRatio, otherMultiplier)
	if bc := task.PrivateData.BillingContext; bc != nil && bc.HasPricingCutoverCapture() {
		reason = fmt.Sprintf("%s, capture_rev=%d, config_hash=%s", reason, bc.CapturedPricingRevision, strings.TrimSpace(bc.CapturedConfigHash))
	}
	RecalculateTaskQuota(ctx, task, actualQuota, reason)
}

// resolveTaskTokenSettlementRates resolves model/group/other multipliers for
// async token settlement. Capture path is fail-closed and never reads live maps.
func resolveTaskTokenSettlementRates(task *model.Task) (modelRatio, groupRatio, otherMultiplier float64, err error) {
	otherMultiplier = 1.0
	bc := task.PrivateData.BillingContext
	if bc != nil {
		for _, r := range bc.OtherRatios {
			if r != 1.0 && r > 0 {
				otherMultiplier *= r
			}
		}
	}

	if bc != nil && bc.HasPricingCutoverCapture() {
		cfg, resolveErr := resolveCapturedTaskPricingConfig(bc)
		if resolveErr != nil {
			return 0, 0, 0, resolveErr
		}
		if err := verifyCapturedPolicyHash(bc); err != nil {
			return 0, 0, 0, err
		}
		switch cfg.Mode {
		case model.ModelPricingModePerToken:
			if cfg.Ratio == nil || *cfg.Ratio <= 0 {
				return 0, 0, 0, fmt.Errorf("%w: captured per-token config missing ratio", ErrTaskPricingCaptureInvalid)
			}
			// Group ratio stays the submit-time freeze on BillingContext; never live.
			return *cfg.Ratio, bc.GroupRatio, otherMultiplier, nil
		case model.ModelPricingModePerRequest:
			// Token settlement is not applicable to per-request freeze; fail closed
			// rather than consulting live model-ratio maps.
			return 0, 0, 0, fmt.Errorf("%w: captured per-request config cannot token-settle", ErrTaskPricingCaptureInvalid)
		default:
			return 0, 0, 0, fmt.Errorf("%w: unsupported captured pricing mode %q", ErrTaskPricingCaptureInvalid, cfg.Mode)
		}
	}

	// ---- legacy pre-E3 path (no capture) ----
	modelName := taskModelName(task)
	if bc != nil && bc.ModelRatio > 0 {
		return bc.ModelRatio, bc.GroupRatio, otherMultiplier, nil
	}

	var hasRatioSetting bool
	modelRatio, hasRatioSetting, _ = ratio_setting.GetModelRatio(modelName)
	if !hasRatioSetting || modelRatio <= 0 {
		return 0, 0, otherMultiplier, nil
	}

	group := task.Group
	if group == "" {
		user, userErr := model.GetUserById(task.UserId, false)
		if userErr == nil {
			group = user.Group
		}
	}
	if group == "" {
		return 0, 0, otherMultiplier, nil
	}

	if providerGroupRatio, ok := model.ProviderGroupUsageRatio(group); ok {
		groupRatio = providerGroupRatio
	} else if userGroupRatio, ok := ratio_setting.GetGroupGroupRatio(group, group); ok {
		groupRatio = userGroupRatio
	} else {
		groupRatio = ratio_setting.GetGroupRatio(group)
	}
	return modelRatio, groupRatio, otherMultiplier, nil
}

// resolveCapturedTaskPricingConfig reconstructs or looks up the frozen complete
// config and verifies it against CapturedConfigHash. Never returns live maps.
func resolveCapturedTaskPricingConfig(bc *model.TaskBillingContext) (model.ModelPricingConfig, error) {
	if bc == nil || !bc.HasPricingCutoverCapture() {
		return model.ModelPricingConfig{}, fmt.Errorf("%w: missing capture", ErrTaskPricingCaptureInvalid)
	}
	wantHash := strings.TrimSpace(bc.CapturedConfigHash)
	if wantHash == "" {
		return model.ModelPricingConfig{}, fmt.Errorf("%w: captured_config_hash required", ErrTaskPricingCaptureInvalid)
	}

	// 1) Prefer reconstruct from BillingContext (cutover inventory source of truth).
	if complete, ok, err := bc.ReconstructCapturedPricingConfig(); err != nil {
		return model.ModelPricingConfig{}, fmt.Errorf("%w: reconstruct billing context: %v", ErrTaskPricingCaptureInvalid, err)
	} else if ok {
		hash, hashErr := model.ModelPricingConfigHash(complete)
		if hashErr != nil {
			return model.ModelPricingConfig{}, fmt.Errorf("%w: hash reconstruct: %v", ErrTaskPricingCaptureInvalid, hashErr)
		}
		if hash != wantHash {
			return model.ModelPricingConfig{}, fmt.Errorf("%w: billing context config hash mismatch (have %s want %s)", ErrTaskPricingCaptureInvalid, hash, wantHash)
		}
		return complete, nil
	}

	// 2) Immutable generation store (shadow) by revision + hash.
	if cfg, ok := lookupCapturedConfigFromGeneration(bc, wantHash); ok {
		return cfg, nil
	}

	// 3) Local complete override / audit rows keyed by config hash (not live ratio maps).
	if cfg, ok, err := lookupCapturedConfigFromDB(bc, wantHash); err != nil {
		return model.ModelPricingConfig{}, fmt.Errorf("%w: %v", ErrTaskPricingCaptureInvalid, err)
	} else if ok {
		return cfg, nil
	}

	return model.ModelPricingConfig{}, fmt.Errorf("%w: frozen config not found for hash %s rev=%d", ErrTaskPricingCaptureInvalid, wantHash, bc.CapturedPricingRevision)
}

func lookupCapturedConfigFromGeneration(bc *model.TaskBillingContext, wantHash string) (model.ModelPricingConfig, bool) {
	gen := pricingruntime.Global.Load()
	if gen == nil {
		return model.ModelPricingConfig{}, false
	}
	// Prefer exact revision match; same-revision identity is the freeze point.
	if bc.CapturedPricingRevision > 0 && gen.Revision != bc.CapturedPricingRevision {
		return model.ModelPricingConfig{}, false
	}
	canonical := strings.TrimSpace(bc.CanonicalModelID)
	if canonical != "" {
		if price, ok := gen.Prices[canonical]; ok {
			if strings.TrimSpace(price.ConfigHash) == wantHash {
				if cfg, parsed, err := model.ParseModelPricingConfig(price.ConfigJSON); err == nil && parsed {
					if complete, nerr := model.NormalizeCompleteModelPricingConfig(cfg); nerr == nil {
						if h, herr := model.ModelPricingConfigHash(complete); herr == nil && h == wantHash {
							return complete, true
						}
					}
				}
			}
		}
	}
	for _, price := range gen.Prices {
		if strings.TrimSpace(price.ConfigHash) != wantHash {
			continue
		}
		cfg, parsed, err := model.ParseModelPricingConfig(price.ConfigJSON)
		if err != nil || !parsed {
			continue
		}
		complete, nerr := model.NormalizeCompleteModelPricingConfig(cfg)
		if nerr != nil {
			continue
		}
		h, herr := model.ModelPricingConfigHash(complete)
		if herr != nil || h != wantHash {
			continue
		}
		return complete, true
	}
	return model.ModelPricingConfig{}, false
}

func lookupCapturedConfigFromDB(bc *model.TaskBillingContext, wantHash string) (model.ModelPricingConfig, bool, error) {
	if model.DB == nil {
		return model.ModelPricingConfig{}, false, nil
	}
	canonical := strings.TrimSpace(bc.CanonicalModelID)

	// Active local complete row with matching hash (may still be the freeze target).
	var override model.ModelPricingOverride
	q := model.DB.Where("config_hash = ?", wantHash)
	if canonical != "" {
		q = q.Where("model_name = ?", canonical)
	}
	err := q.Order("version DESC").First(&override).Error
	if err == nil {
		cfg, ok, parseErr := model.ParseModelPricingConfig(override.PricingConfig)
		if parseErr != nil {
			return model.ModelPricingConfig{}, false, parseErr
		}
		if ok {
			complete, nerr := model.NormalizeCompleteModelPricingConfig(cfg)
			if nerr != nil {
				return model.ModelPricingConfig{}, false, nerr
			}
			h, herr := model.ModelPricingConfigHash(complete)
			if herr != nil {
				return model.ModelPricingConfig{}, false, herr
			}
			if h == wantHash {
				return complete, true, nil
			}
		}
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return model.ModelPricingConfig{}, false, err
	}

	// Immutable audit trail: new_config_hash or old_config_hash at captured revision.
	var rev model.ModelPricingRevision
	rq := model.DB.Where("new_config_hash = ? OR old_config_hash = ?", wantHash, wantHash)
	if canonical != "" {
		rq = rq.Where("canonical_model_id = ?", canonical)
	}
	if bc.CapturedPricingRevision > 0 {
		rq = rq.Where("pricing_revision = ?", bc.CapturedPricingRevision)
	}
	if err := rq.Order("id DESC").First(&rev).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return model.ModelPricingConfig{}, false, nil
		}
		return model.ModelPricingConfig{}, false, err
	}
	raw := rev.NewConfig
	if strings.TrimSpace(rev.NewConfigHash) != wantHash {
		raw = rev.OldConfig
	}
	cfg, ok, parseErr := model.ParseModelPricingConfig(raw)
	if parseErr != nil {
		return model.ModelPricingConfig{}, false, parseErr
	}
	if !ok {
		return model.ModelPricingConfig{}, false, nil
	}
	complete, nerr := model.NormalizeCompleteModelPricingConfig(cfg)
	if nerr != nil {
		return model.ModelPricingConfig{}, false, nerr
	}
	h, herr := model.ModelPricingConfigHash(complete)
	if herr != nil {
		return model.ModelPricingConfig{}, false, herr
	}
	if h != wantHash {
		return model.ModelPricingConfig{}, false, nil
	}
	return complete, true, nil
}

func verifyCapturedPolicyHash(bc *model.TaskBillingContext) error {
	want := strings.TrimSpace(bc.CapturedPolicyHash)
	if want == "" {
		return nil
	}
	// Prefer immutable generation store at the captured revision.
	if gen := pricingruntime.Global.Load(); gen != nil {
		if bc.CapturedPricingRevision > 0 && gen.Revision != bc.CapturedPricingRevision {
			// Generation moved; cannot prove policy identity from live gen — do not
			// consult live policy rows as a substitute for a different revision.
			// Policy is a freeze stamp; absence of matching gen is OK when config
			// already verified. Only fail when gen matches revision but hash drifts.
			return nil
		}
		if bc.CapturedPricingRevision == 0 || gen.Revision == bc.CapturedPricingRevision {
			for _, policy := range gen.ModifierPolicies {
				if strings.TrimSpace(policy.PolicyHash) == want {
					return nil
				}
			}
			if len(gen.ModifierPolicies) > 0 {
				return fmt.Errorf("%w: captured policy hash %s not in generation rev=%d", ErrTaskPricingCaptureInvalid, want, gen.Revision)
			}
		}
	}
	// No generation policies loaded: accept opaque policy stamp after config verify.
	return nil
}

// assertTaskPricingCaptureSettling validates capture before any delta settlement
// (adaptor adjust or token recalculate). Fail closed keeps precharge recoverable.
func assertTaskPricingCaptureSettling(task *model.Task) error {
	bc := task.PrivateData.BillingContext
	if bc == nil || !bc.HasPricingCutoverCapture() {
		return nil
	}
	_, err := resolveCapturedTaskPricingConfig(bc)
	if err != nil {
		return err
	}
	return verifyCapturedPolicyHash(bc)
}
