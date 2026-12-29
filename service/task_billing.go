package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/pricingruntime"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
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
	if info.PriceData.BillingDecision.Config.Mode == pricingruntime.PricingModePerRequest {
		logContent = fmt.Sprintf("%s，按次计费", logContent)
	} else if len(info.PriceData.OtherRatios) > 0 {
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
	other := make(map[string]interface{})
	other["is_task"] = true
	appendBillingInfo(info, other)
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
func taskAdjustFunding(task *model.Task, delta int) (int, error) {
	if taskIsSubscription(task) {
		applied, err := model.SettleUserSubscriptionDelta(task.PrivateData.SubscriptionId, int64(delta), "")
		return int(applied), err
	}
	if delta > 0 {
		return delta, model.DecreaseUserQuota(task.UserId, delta, false)
	}
	return delta, model.IncreaseUserQuota(task.UserId, -delta, false)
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
			if id := strings.TrimSpace(bc.RequestedModelID); id != "" {
				other["requested_model_id"] = id
			}
			if id := strings.TrimSpace(bc.CanonicalModelID); id != "" {
				other["canonical_model_id"] = id
			}
			if authority := strings.TrimSpace(bc.Authority); authority != "" {
				other["pricing_authority"] = authority
			}
			if hash := strings.TrimSpace(bc.ConfigHash); hash != "" {
				other["config_hash"] = hash
			} else if hash = strings.TrimSpace(bc.CapturedConfigHash); hash != "" {
				other["captured_config_hash"] = hash
			}
			if hash := strings.TrimSpace(bc.PolicyHash); hash != "" {
				other["policy_hash"] = hash
			} else if hash = strings.TrimSpace(bc.CapturedPolicyHash); hash != "" {
				other["captured_policy_hash"] = hash
			}
			if bc.Revision > 0 {
				other["pricing_revision"] = bc.Revision
			} else if bc.CapturedPricingRevision > 0 {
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
	if taskIsSubscription(task) {
		quota -= task.PrivateData.SubscriptionShortfall
	}
	if quota <= 0 {
		return
	}

	// 1. 退还资金来源（钱包或订阅）
	if _, err := taskAdjustFunding(task, -quota); err != nil {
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

	// A downward revision cancels uncollected usage before refunding paid quota.
	fundingDelta := quotaDelta
	if taskIsSubscription(task) && quotaDelta < 0 {
		fundingDelta = min(0, quotaDelta+task.PrivateData.SubscriptionShortfall)
	}
	applied, err := taskAdjustFunding(task, fundingDelta)
	if err != nil {
		logger.LogError(ctx, fmt.Sprintf("差额结算资金调整失败 task %s: %s", task.TaskID, err.Error()))
		return
	}
	if taskIsSubscription(task) {
		task.PrivateData.SubscriptionShortfall = max(0, task.PrivateData.SubscriptionShortfall+quotaDelta-applied)
	}

	// 调整令牌额度
	taskAdjustTokenQuota(ctx, task, applied)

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
		logQuota = -applied
	}
	other := taskBillingOther(task)
	other["task_id"] = task.TaskID
	other["pre_consumed_quota"] = preConsumedQuota
	other["actual_quota"] = actualQuota
	if gap := task.PrivateData.SubscriptionShortfall; gap > 0 {
		other["subscription_requested"] = actualQuota
		other["subscription_consumed"] = actualQuota - gap
		other["subscription_shortfall"] = gap
	}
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
// Complete captures resolve only from their stored exact config/policy JSON.
// Any partial capture, malformed JSON, identity gap, or hash mismatch fails
// closed and keeps the precharge. Only zero-capture legacy tasks read live maps.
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
		reason = fmt.Sprintf("%s, capture_rev=%d, config_hash=%s", reason, bc.Revision, strings.TrimSpace(bc.ConfigHash))
	}
	RecalculateTaskQuota(ctx, task, actualQuota, reason)
}

// resolveTaskTokenSettlementRates resolves model/group/other multipliers for
// async token settlement. A captured task reads only its stored decision.
func resolveTaskTokenSettlementRates(task *model.Task) (modelRatio, groupRatio, otherMultiplier float64, err error) {
	otherMultiplier = 1.0
	bc := task.PrivateData.BillingContext
	if bc != nil {
		for _, ratio := range bc.OtherRatios {
			if ratio != 1.0 && ratio > 0 {
				otherMultiplier *= ratio
			}
		}
	}

	if bc != nil && bc.HasPricingCutoverCapture() {
		config, resolveErr := resolveCapturedTaskPricingConfig(bc)
		if resolveErr != nil {
			return 0, 0, 0, resolveErr
		}
		switch config.Mode {
		case pricingruntime.PricingModePerToken:
			if config.Ratio == nil {
				return 0, 0, 0, fmt.Errorf("%w: captured per-token config missing ratio", ErrTaskPricingCaptureInvalid)
			}
			// Explicit zero is complete and valid. It intentionally produces no
			// polling delta instead of falling back to a current ratio map.
			return *config.Ratio, bc.GroupRatio, otherMultiplier, nil
		case pricingruntime.PricingModePerRequest:
			return 0, 0, 0, fmt.Errorf("%w: captured per-request config cannot token-settle", ErrTaskPricingCaptureInvalid)
		default:
			return 0, 0, 0, fmt.Errorf("%w: unsupported captured pricing mode %q", ErrTaskPricingCaptureInvalid, config.Mode)
		}
	}

	// ---- isolated legacy path: old tasks with every capture field zero ----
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

// resolveCapturedTaskPricingConfig parses and validates the exact complete
// config stored on the task. It never loads a pricing generation or DB row.
func resolveCapturedTaskPricingConfig(bc *model.TaskBillingContext) (pricingruntime.CompletePricingConfig, error) {
	if err := validateCapturedTaskIdentity(bc); err != nil {
		return pricingruntime.CompletePricingConfig{}, err
	}

	var config pricingruntime.CompletePricingConfig
	decoder := json.NewDecoder(strings.NewReader(bc.ConfigJSON))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&config); err != nil {
		return pricingruntime.CompletePricingConfig{}, fmt.Errorf("%w: decode config JSON: %v", ErrTaskPricingCaptureInvalid, err)
	}
	if err := requireTaskCaptureJSONEnd(decoder); err != nil {
		return pricingruntime.CompletePricingConfig{}, fmt.Errorf("%w: decode config JSON: %v", ErrTaskPricingCaptureInvalid, err)
	}
	if err := config.Validate(); err != nil {
		return pricingruntime.CompletePricingConfig{}, fmt.Errorf("%w: invalid complete config: %v", ErrTaskPricingCaptureInvalid, err)
	}
	if got := taskCaptureRawHash(bc.ConfigJSON); got != strings.TrimSpace(bc.ConfigHash) {
		return pricingruntime.CompletePricingConfig{}, fmt.Errorf("%w: config hash mismatch (have %s want %s)", ErrTaskPricingCaptureInvalid, got, strings.TrimSpace(bc.ConfigHash))
	}
	if err := validateCapturedTaskPolicy(bc); err != nil {
		return pricingruntime.CompletePricingConfig{}, err
	}
	return config, nil
}

func validateCapturedTaskIdentity(bc *model.TaskBillingContext) error {
	if bc == nil || !bc.HasPricingCutoverCapture() {
		return fmt.Errorf("%w: missing capture", ErrTaskPricingCaptureInvalid)
	}
	required := []struct {
		name  string
		value string
	}{
		{name: "requested_model_id", value: bc.RequestedModelID},
		{name: "canonical_model_id", value: bc.CanonicalModelID},
		{name: "authority", value: bc.Authority},
		{name: "config_json", value: bc.ConfigJSON},
		{name: "config_hash", value: bc.ConfigHash},
		{name: "policy_key", value: bc.PolicyKey},
		{name: "policy_json", value: bc.PolicyJSON},
		{name: "policy_hash", value: bc.PolicyHash},
		{name: "generation_inputs_hash", value: bc.GenerationInputsHash},
	}
	for _, field := range required {
		if strings.TrimSpace(field.value) == "" {
			return fmt.Errorf("%w: %s required", ErrTaskPricingCaptureInvalid, field.name)
		}
	}
	if bc.Revision <= 0 {
		return fmt.Errorf("%w: positive revision required", ErrTaskPricingCaptureInvalid)
	}
	if bc.Authority != string(pricingruntime.AuthorityLocal) && bc.Authority != string(pricingruntime.AuthorityOfficial) {
		return fmt.Errorf("%w: invalid authority %q", ErrTaskPricingCaptureInvalid, bc.Authority)
	}
	if bc.CapturedConfigHash != "" && strings.TrimSpace(bc.CapturedConfigHash) != strings.TrimSpace(bc.ConfigHash) {
		return fmt.Errorf("%w: conflicting config hash aliases", ErrTaskPricingCaptureInvalid)
	}
	if bc.CapturedPolicyHash != "" && strings.TrimSpace(bc.CapturedPolicyHash) != strings.TrimSpace(bc.PolicyHash) {
		return fmt.Errorf("%w: conflicting policy hash aliases", ErrTaskPricingCaptureInvalid)
	}
	if bc.CapturedPricingRevision != 0 && bc.CapturedPricingRevision != bc.Revision {
		return fmt.Errorf("%w: conflicting revision aliases", ErrTaskPricingCaptureInvalid)
	}
	return nil
}

func validateCapturedTaskPolicy(bc *model.TaskBillingContext) error {
	var envelope struct {
		SchemaVersion int `json:"schema_version"`
	}
	decoder := json.NewDecoder(strings.NewReader(bc.PolicyJSON))
	if err := decoder.Decode(&envelope); err != nil {
		return fmt.Errorf("%w: decode policy JSON: %v", ErrTaskPricingCaptureInvalid, err)
	}
	if err := requireTaskCaptureJSONEnd(decoder); err != nil {
		return fmt.Errorf("%w: decode policy JSON: %v", ErrTaskPricingCaptureInvalid, err)
	}
	if envelope.SchemaVersion <= 0 {
		return fmt.Errorf("%w: policy schema_version must be positive", ErrTaskPricingCaptureInvalid)
	}
	if got := taskCaptureRawHash(bc.PolicyJSON); got != strings.TrimSpace(bc.PolicyHash) {
		return fmt.Errorf("%w: policy hash mismatch (have %s want %s)", ErrTaskPricingCaptureInvalid, got, strings.TrimSpace(bc.PolicyHash))
	}
	return nil
}

func requireTaskCaptureJSONEnd(decoder *json.Decoder) error {
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return fmt.Errorf("multiple JSON values are not allowed")
		}
		return err
	}
	return nil
}

func taskCaptureRawHash(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return fmt.Sprintf("%x", sum)
}

// assertTaskPricingCaptureSettling validates capture before any delta settlement
// (adaptor adjust or token recalculate). Fail closed keeps precharge recoverable.
func assertTaskPricingCaptureSettling(task *model.Task) error {
	bc := task.PrivateData.BillingContext
	if bc == nil || !bc.HasPricingCutoverCapture() {
		return nil
	}
	_, err := resolveCapturedTaskPricingConfig(bc)
	return err
}
