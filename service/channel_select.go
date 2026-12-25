package service

import (
	"errors"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
)

type RetryParam struct {
	Ctx         *gin.Context
	TokenGroup  string
	ModelName   string
	RequestPath string
	Retry       *int
	// ExcludedChannelIds is a compatibility snapshot of request-local exclusions.
	// New retry code should update it through the methods below so durable
	// provider failures are not lost when transient rate-limit exclusions reset.
	ExcludedChannelIds    map[int]struct{}
	FailedChannelIds      map[int]struct{}
	RateLimitedChannelIds map[int]struct{}
	AllowedGroups         []string
	FallbackToAllGroups   bool
	resetNextTry          bool
	channelFailures       map[int]int
	// repeatChannelID is the channel the next attempt stays on because it has not
	// used up its group's failure limit; 0 selects a channel as usual.
	repeatChannelID int
	// Where the auto walk stood when it first skipped a rate-limited channel, so
	// waiting for a slot reconsiders the groups passed since then.
	limitedAutoCursor   int
	limitedAutoFallback bool
}

func (p *RetryParam) GetRetry() int {
	if p.Retry == nil {
		return 0
	}
	return *p.Retry
}

// RemainingRetries is how many further channel attempts this request may make.
// A plain token is bounded by common.RetryTimes. An "auto" token walks an
// ordered provider-group list, so a group whose retries are spent still hands
// the request to the next group: its budget is what is left in the current
// group plus one attempt for every group the walk can still reach.
func (p *RetryParam) RemainingRetries() int {
	if p == nil {
		return 0
	}
	remaining := common.RetryTimes - p.GetRetry()
	if p.repeatChannelID != 0 {
		// Repeating a provider is not a switch, so it has its own allowance.
		remaining++
	}
	if p.TokenGroup != "auto" {
		return remaining
	}
	return remaining + remainingAutoGroups(p)
}

// remainingAutoGroups is how many provider groups the auto walk can still
// reach, counted on the chain it is on. A subscription-scoped walk has two
// phases, as CacheGetRandomSatisfiedChannel runs them: the groups its
// subscription allows, and then — when it may fall back — the full auto order,
// whose cursor restarts. Counting only the first phase ended the request at the
// last allowed group while the fallback still had providers to try.
func remainingAutoGroups(param *RetryParam) int {
	cursor := autoGroupCursor(param.Ctx)
	userGroup := common.GetContextKeyString(param.Ctx, constant.ContextKeyUserGroup)
	autoGroups := GetRequestAutoGroup(param.Ctx, userGroup)
	if len(param.AllowedGroups) == 0 || autoFallbackActive(param.Ctx) {
		return max(len(autoGroups)-cursor-1, 0)
	}
	allowedGroups := filterAllowedProviderGroups(autoGroups, param.AllowedGroups)
	if len(allowedGroups) == 0 {
		if param.FallbackToAllGroups {
			return max(len(autoGroups)-cursor-1, 0)
		}
		return 0
	}
	remaining := max(len(allowedGroups)-cursor-1, 0)
	if param.FallbackToAllGroups {
		remaining += len(autoGroups) - len(allowedGroups)
	}
	return remaining
}

func (p *RetryParam) SetRetry(retry int) {
	p.Retry = &retry
}

func (p *RetryParam) IncreaseRetry() {
	if p.resetNextTry {
		p.resetNextTry = false
		return
	}
	if p.Retry == nil {
		p.Retry = new(int)
	}
	*p.Retry++
}

func (p *RetryParam) ResetRetryNextTry() {
	p.resetNextTry = true
}

// CountChannelFailure counts a failed attempt on the channel and decides whether
// the next attempt stays on it. It returns the failure limit the selected provider
// group sets for the channel; 0 means none is set and the first failure switches.
func (p *RetryParam) CountChannelFailure(channelID int) int {
	limit := model.GetProviderChannelLimits(selectedProviderGroup(p.Ctx), channelID).MaxFailures
	if p.channelFailures == nil {
		p.channelFailures = make(map[int]int)
	}
	p.channelFailures[channelID]++
	p.repeatChannelID = 0
	if p.channelFailures[channelID] < limit && !model.IsChannelCircuitOpen(channelID) {
		p.repeatChannelID = channelID
	}
	return limit
}

func (p *RetryParam) ExcludeChannel(channelID int) {
	p.ExcludeFailedChannel(channelID)
}

func (p *RetryParam) ExcludeFailedChannel(channelID int) {
	if p == nil || channelID <= 0 {
		return
	}
	if p.FailedChannelIds == nil {
		p.FailedChannelIds = make(map[int]struct{})
	}
	p.FailedChannelIds[channelID] = struct{}{}
	p.syncExcludedChannelIds()
}

func (p *RetryParam) ExcludeRateLimitedChannel(channelID int) bool {
	if p == nil || channelID <= 0 || p.IsChannelExcluded(channelID) {
		return false
	}
	if p.RateLimitedChannelIds == nil {
		p.RateLimitedChannelIds = make(map[int]struct{})
		if p.TokenGroup == "auto" {
			p.limitedAutoCursor = autoGroupCursor(p.Ctx)
			p.limitedAutoFallback = autoFallbackActive(p.Ctx)
		}
	}
	p.RateLimitedChannelIds[channelID] = struct{}{}
	p.syncExcludedChannelIds()
	return true
}

func (p *RetryParam) ResetRateLimitedChannelExclusions() {
	if p == nil {
		return
	}
	if p.TokenGroup == "auto" && p.RateLimitedChannelIds != nil {
		setAutoGroupCursor(p.Ctx, p.limitedAutoCursor)
		common.SetContextKey(p.Ctx, constant.ContextKeyAutoGroupFallback, p.limitedAutoFallback)
	}
	p.RateLimitedChannelIds = nil
	p.syncExcludedChannelIds()
}

func (p *RetryParam) IsChannelExcluded(channelID int) bool {
	if p == nil || channelID <= 0 {
		return false
	}
	if _, ok := p.FailedChannelIds[channelID]; ok {
		return true
	}
	if _, ok := p.RateLimitedChannelIds[channelID]; ok {
		return true
	}
	_, ok := p.ExcludedChannelIds[channelID]
	return ok
}

func (p *RetryParam) SelectionExcludedChannelIds() map[int]struct{} {
	if p == nil {
		return nil
	}
	return mergeChannelExclusionMaps(p.ExcludedChannelIds, p.FailedChannelIds, p.RateLimitedChannelIds)
}

func (p *RetryParam) syncExcludedChannelIds() {
	if p == nil {
		return
	}
	p.ExcludedChannelIds = mergeChannelExclusionMaps(p.FailedChannelIds, p.RateLimitedChannelIds)
}

func mergeChannelExclusionMaps(maps ...map[int]struct{}) map[int]struct{} {
	size := 0
	for _, m := range maps {
		size += len(m)
	}
	if size == 0 {
		return nil
	}
	merged := make(map[int]struct{}, size)
	for _, m := range maps {
		for id := range m {
			merged[id] = struct{}{}
		}
	}
	return merged
}

// CacheGetRandomSatisfiedChannel tries to get a random channel that satisfies the requirements.
// 尝试获取一个满足要求的随机渠道。
//
// An "auto" token walks one ordered candidate list: the admin-ordered provider
// groups (model.GetProviderAutoGroups), and within each group its channels by
// priority. A failed channel is excluded for the rest of the request, so the
// next attempt takes the next channel of the same group, and the first channel
// of the next group once that group has none left or has spent its
// common.RetryTimes budget. Walking the order is what "auto" means, so it is
// never conditional on a per-token option.
// "auto" 令牌只走一条有序候选链：管理员排序的供应商分组，组内按优先级排列渠道。
// 失败的渠道在本次请求内被排除，因此下一次尝试落到同组的下一个渠道；当该组没有
// 可用渠道或组内重试次数用尽时，继续走到下一个分组的首个渠道。
//
// ContextKeyAutoGroupIndex is the cursor into that list. It lives in the request
// context, not on RetryParam, so the group the distributor picked is the group
// the relay retry loop continues from.
// ContextKeyAutoGroupIndex 是该候选链的游标，存放于请求上下文而非 RetryParam，
// 以保证分发器选中的分组与中继重试循环续walk的分组一致。
func CacheGetRandomSatisfiedChannel(param *RetryParam) (*model.Channel, string, error) {
	var channel *model.Channel
	var err error
	selectGroup := param.TokenGroup
	userGroup := common.GetContextKeyString(param.Ctx, constant.ContextKeyUserGroup)

	if repeatID := param.repeatChannelID; repeatID != 0 {
		param.repeatChannelID = 0
		channel, err = model.CacheGetChannel(repeatID)
		if err == nil && channel.Status == common.ChannelStatusEnabled {
			return channel, selectedProviderGroup(param.Ctx), nil
		}
	}

	if param.TokenGroup == "auto" {
		autoGroups := GetRequestAutoGroup(param.Ctx, userGroup)
		if len(autoGroups) == 0 {
			if accessErr := RestrictedAutoGroupAccessError(param.Ctx, userGroup); accessErr != nil {
				return nil, selectGroup, accessErr
			}
			return nil, selectGroup, errors.New("auto groups is not enabled")
		}

		// The allowed phase runs only while the walk is still on it. Once it
		// has run out the walk is on the full auto order, and re-entering the
		// allowed phase would restart its cursor and lose the fallback's place.
		if len(param.AllowedGroups) > 0 && !autoFallbackActive(param.Ctx) {
			allowedGroups := filterAllowedProviderGroups(autoGroups, param.AllowedGroups)
			if len(allowedGroups) == 0 && !param.FallbackToAllGroups {
				return nil, selectGroup, model.ErrSubscriptionProviderGroupNotAllowed
			}
			if len(allowedGroups) > 0 {
				channel, selectGroup, err = selectAutoSatisfiedChannel(param, allowedGroups, selectGroup)
				if channel != nil || err != nil || !param.FallbackToAllGroups {
					return channel, selectGroup, err
				}
				markAutoFallbackActive(param.Ctx)
				resetAutoGroupRetryState(param)
			}
		}

		return selectAutoSatisfiedChannel(param, autoGroups, selectGroup)
	} else {
		if accessErr := ProviderGroupAccessError(param.Ctx, param.TokenGroup); accessErr != nil {
			return nil, param.TokenGroup, accessErr
		}
		channel, err = selectCachedHealthyChannel(param, param.TokenGroup, param.GetRetry())
		if err != nil {
			return nil, param.TokenGroup, err
		}
	}
	return channel, selectGroup, nil
}

func selectAutoSatisfiedChannel(param *RetryParam, autoGroups []string, selectGroup string) (*model.Channel, string, error) {
	startGroupIndex := autoGroupCursor(param.Ctx)
	for i := startGroupIndex; i < len(autoGroups); i++ {
		autoGroup := autoGroups[i]
		priorityRetry := param.GetRetry()
		if i > startGroupIndex {
			// A later group starts its own retry budget: the attempts already
			// spent were the exhausted group's.
			// 后续分组重新开始自己的重试预算：已消耗的次数属于被用尽的那个分组。
			priorityRetry = 0
			param.SetRetry(0)
		}

		channel, _ := selectCachedHealthyChannel(param, autoGroup, priorityRetry)
		if channel == nil {
			logger.LogDebug(param.Ctx, "No available channel in group %s for model %s, walking to next auto group", autoGroup, param.ModelName)
			setAutoGroupCursor(param.Ctx, i+1)
			continue
		}

		common.SetContextKey(param.Ctx, constant.ContextKeyAutoGroup, autoGroup)
		setAutoGroupCursor(param.Ctx, i)
		logger.LogDebug(param.Ctx, "Auto selected group %s (%d/%d) for model %s", autoGroup, i+1, len(autoGroups), param.ModelName)
		return channel, autoGroup, nil
	}
	return nil, selectGroup, nil
}

// autoGroupCursor is how far the request has walked into its ordered auto
// provider-group list.
func autoGroupCursor(ctx *gin.Context) int {
	value, exists := common.GetContextKey(ctx, constant.ContextKeyAutoGroupIndex)
	if !exists {
		return 0
	}
	index, ok := value.(int)
	if !ok || index < 0 {
		return 0
	}
	return index
}

func setAutoGroupCursor(ctx *gin.Context, index int) {
	common.SetContextKey(ctx, constant.ContextKeyAutoGroupIndex, index)
}

func filterAllowedProviderGroups(groups []string, allowedGroups []string) []string {
	allowed := make(map[string]struct{}, len(allowedGroups))
	for _, group := range allowedGroups {
		allowed[group] = struct{}{}
	}
	result := make([]string, 0, len(groups))
	for _, group := range groups {
		if _, ok := allowed[group]; ok {
			result = append(result, group)
		}
	}
	return result
}

func resetAutoGroupRetryState(param *RetryParam) {
	param.SetRetry(0)
	setAutoGroupCursor(param.Ctx, 0)
}

// PrepareRetryAfterChannelFailure leaves a channel that CountChannelFailure keeps
// selectable, and otherwise excludes the failed channel and keeps an auto token's
// ordered walk moving: while the current provider group has retries
// left the next attempt takes its next channel, and once that budget is spent
// the cursor moves past the group and the budget starts again on the next one.
// The group is looked up in the chain the walk is actually on, so a group the
// subscription fallback supplied is found too; looked up in the allowed chain
// alone it was not, leaving the cursor and the retry counter untouched until
// the relay loop's own guard ended the request mid-walk.
func PrepareRetryAfterChannelFailure(param *RetryParam, channel *model.Channel) {
	if param == nil || channel == nil {
		return
	}
	if param.repeatChannelID == channel.Id {
		param.ResetRetryNextTry()
		return
	}
	param.ExcludeChannel(channel.Id)
	if param.TokenGroup != "auto" || param.GetRetry() < common.RetryTimes {
		return
	}
	selectedGroup := common.GetContextKeyString(param.Ctx, constant.ContextKeyAutoGroup)
	if selectedGroup == "" {
		return
	}
	autoGroups := retryAutoGroups(param)
	for i, group := range autoGroups {
		if group != selectedGroup {
			continue
		}
		setAutoGroupCursor(param.Ctx, i+1)
		param.SetRetry(0)
		param.ResetRetryNextTry()
		return
	}
}

// retryAutoGroups is the ordered chain the walk is on now: the full auto order
// once the subscription fallback has taken over, else the groups the
// subscription allows.
func retryAutoGroups(param *RetryParam) []string {
	userGroup := common.GetContextKeyString(param.Ctx, constant.ContextKeyUserGroup)
	autoGroups := GetRequestAutoGroup(param.Ctx, userGroup)
	if len(param.AllowedGroups) == 0 || autoFallbackActive(param.Ctx) {
		return autoGroups
	}
	allowedGroups := filterAllowedProviderGroups(autoGroups, param.AllowedGroups)
	if len(allowedGroups) > 0 || !param.FallbackToAllGroups {
		return allowedGroups
	}
	return autoGroups
}

// autoFallbackActive says the subscription-scoped walk has exhausted its
// allowed groups and handed over to the full auto order.
func autoFallbackActive(ctx *gin.Context) bool {
	return common.GetContextKeyBool(ctx, constant.ContextKeyAutoGroupFallback)
}

func markAutoFallbackActive(ctx *gin.Context) {
	common.SetContextKey(ctx, constant.ContextKeyAutoGroupFallback, true)
}

func selectCachedHealthyChannel(param *RetryParam, group string, retry int) (*model.Channel, error) {
	// After durable channel failures, always re-select from the highest remaining
	// priority among non-excluded channels. Reusing the attempt counter as a
	// priority-tier index would skip same-priority siblings and block polling.
	priorityRetry := retry
	if param != nil && len(param.FailedChannelIds) > 0 {
		priorityRetry = 0
	}
	for {
		channel, err := model.GetRandomSatisfiedChannel(group, param.ModelName, priorityRetry, param.RequestPath, param.SelectionExcludedChannelIds())
		if err != nil || channel == nil {
			return channel, err
		}
		if !excludeCachedUnhealthyChannel(param, channel) {
			return channel, nil
		}
	}
}

func excludeCachedUnhealthyChannel(param *RetryParam, channel *model.Channel) bool {
	if !ShouldExcludeChannelByCachedHealth(channel) {
		return false
	}
	param.ExcludeFailedChannel(channel.Id)
	logger.LogDebug(param.Ctx, "channel #%d skipped because cached health probe failed", channel.Id)
	return true
}
