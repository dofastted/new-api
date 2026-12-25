package service

import (
	"sync"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
)

const channelConcurrencySlotContextKey = "_channel_concurrency_slot"

// In-flight requests per channel, counted by this process only: a shared counter
// would keep the slots of a node that died mid-request.
var (
	channelConcurrencyLock sync.Mutex
	channelConcurrency     = make(map[int]int)
)

// selectedProviderGroup is the provider group the request's current channel was
// picked from: the group the auto walk is on, or the group the token is bound to.
func selectedProviderGroup(c *gin.Context) string {
	group := common.GetContextKeyString(c, constant.ContextKeyUsingGroup)
	if group == "auto" {
		return common.GetContextKeyString(c, constant.ContextKeyAutoGroup)
	}
	return group
}

// TryAcquireChannelConcurrency takes an in-flight slot on the channel for this
// request, or reports false when the channel is at the selected group's limit.
// Every request is counted, limited or not, so the limit is compared with the
// channel's real load. ReleaseChannelConcurrency must follow each attempt.
func TryAcquireChannelConcurrency(c *gin.Context, channelID int) bool {
	limit := model.GetProviderChannelLimits(selectedProviderGroup(c), channelID).MaxConcurrency
	channelConcurrencyLock.Lock()
	defer channelConcurrencyLock.Unlock()
	if limit > 0 && channelConcurrency[channelID] >= limit {
		return false
	}
	channelConcurrency[channelID]++
	c.Set(channelConcurrencySlotContextKey, channelID)
	return true
}

// ReleaseChannelConcurrency gives back the slot the request holds, if any.
func ReleaseChannelConcurrency(c *gin.Context) {
	channelID := c.GetInt(channelConcurrencySlotContextKey)
	if channelID == 0 {
		return
	}
	c.Set(channelConcurrencySlotContextKey, 0)
	channelConcurrencyLock.Lock()
	defer channelConcurrencyLock.Unlock()
	channelConcurrency[channelID]--
	if channelConcurrency[channelID] <= 0 {
		delete(channelConcurrency, channelID)
	}
}
