package service

import (
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestCacheGetRandomSatisfiedChannelSkipsCachedFailedAnthropic(t *testing.T) {
	db := setupChannelHealthRoutingTestDB(t)
	failed := seedHealthRoutingChannel(t, db, 41001, constant.ChannelTypeAnthropic, 100)
	available := seedHealthRoutingChannel(t, db, 41002, constant.ChannelTypeAnthropic, 0)
	model.InitChannelCache()
	SetCachedChannelTestResult(ChannelTestCacheKey(failed.Id, "", "", ChannelTestUsesStream(failed)), ChannelTestCachedResult{
		Success:  false,
		Message:  "status_code=502, Upstream access forbidden, please contact administrator",
		TestedAt: 123,
	})

	param := &RetryParam{
		Ctx:        newHealthRoutingContext(),
		TokenGroup: "claude-sub",
		ModelName:  "claude-sonnet-4-6",
		Retry:      common.GetPointer(0),
	}
	channel, group, err := CacheGetRandomSatisfiedChannel(param)

	require.NoError(t, err)
	require.NotNil(t, channel)
	assert.Equal(t, available.Id, channel.Id)
	assert.Equal(t, "claude-sub", group)
	assert.Contains(t, param.ExcludedChannelIds, failed.Id)
}

// Auto tokens walk their ordered provider-group list without any per-token
// option, so a failed channel in the first group hands the next attempt to the
// next group in admin order.
func TestPrepareRetryAfterChannelFailureSwitchesAutoProviderGroup(t *testing.T) {
	db := setupChannelHealthRoutingTestDB(t)
	primary := seedHealthRoutingChannelForGroup(t, db, 41009, constant.ChannelTypeAnthropic, "claude-sub", "claude-sonnet-4-6", 100)
	fallback := seedHealthRoutingChannelForGroup(t, db, 41010, constant.ChannelTypeAnthropic, "claude-p-max", "claude-sonnet-4-6", 100)
	model.InitChannelCache()

	oldAutoGroups := setting.AutoGroups2JsonString()
	t.Cleanup(func() {
		require.NoError(t, setting.UpdateAutoGroupsByJsonString(oldAutoGroups))
	})
	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["claude-sub","claude-p-max"]`))

	ctx := newHealthRoutingContext()
	ctx.Request = httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}]}`))
	ctx.Request.Header.Set("Content-Type", "application/json")
	param := &RetryParam{
		Ctx:         ctx,
		TokenGroup:  "auto",
		ModelName:   "claude-sonnet-4-6",
		RequestPath: "/v1/messages",
		Retry:       common.GetPointer(0),
	}

	channel, group, err := CacheGetRandomSatisfiedChannel(param)
	require.NoError(t, err)
	require.NotNil(t, channel)
	assert.Equal(t, primary.Id, channel.Id)
	assert.Equal(t, "claude-sub", group)

	PrepareRetryAfterChannelFailure(param, channel)
	param.IncreaseRetry()
	next, nextGroup, err := CacheGetRandomSatisfiedChannel(param)

	require.NoError(t, err)
	require.NotNil(t, next)
	assert.Equal(t, fallback.Id, next.Id)
	assert.Equal(t, "claude-p-max", nextGroup)
	assert.Contains(t, param.ExcludedChannelIds, primary.Id)
}

// An auto token walks one ordered candidate list: every channel of the first
// provider group before the next group, and the next group once the first has
// none left. RetryTimes bounds retries inside a group, never the walk across
// the ordered groups.
func TestCacheGetRandomSatisfiedChannelWalksGroupChannelsBeforeNextAutoGroup(t *testing.T) {
	db := setupChannelHealthRoutingTestDB(t)
	primary := seedHealthRoutingChannelForGroup(t, db, 41031, constant.ChannelTypeAnthropic, "claude-sub", "claude-sonnet-4-6", 100)
	sibling := seedHealthRoutingChannelForGroup(t, db, 41032, constant.ChannelTypeAnthropic, "claude-sub", "claude-sonnet-4-6", 100)
	fallback := seedHealthRoutingChannelForGroup(t, db, 41033, constant.ChannelTypeAnthropic, "claude-p-max", "claude-sonnet-4-6", 100)
	model.InitChannelCache()

	oldAutoGroups := setting.AutoGroups2JsonString()
	oldRetryTimes := common.RetryTimes
	t.Cleanup(func() {
		require.NoError(t, setting.UpdateAutoGroupsByJsonString(oldAutoGroups))
		common.RetryTimes = oldRetryTimes
	})
	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["claude-sub","claude-p-max"]`))
	common.RetryTimes = 2

	ctx := newHealthRoutingContext()
	ctx.Request = httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}]}`))
	ctx.Request.Header.Set("Content-Type", "application/json")
	param := &RetryParam{
		Ctx:         ctx,
		TokenGroup:  "auto",
		ModelName:   "claude-sonnet-4-6",
		RequestPath: "/v1/messages",
		Retry:       common.GetPointer(0),
	}

	var walked []int
	var groups []string
	for range 3 {
		channel, group, err := CacheGetRandomSatisfiedChannel(param)
		require.NoError(t, err)
		require.NotNil(t, channel)
		assert.Positive(t, param.RemainingRetries())
		walked = append(walked, channel.Id)
		groups = append(groups, group)
		PrepareRetryAfterChannelFailure(param, channel)
		param.IncreaseRetry()
	}

	assert.ElementsMatch(t, []int{primary.Id, sibling.Id}, walked[:2])
	assert.Equal(t, []string{"claude-sub", "claude-sub"}, groups[:2])
	assert.Equal(t, fallback.Id, walked[2])
	assert.Equal(t, "claude-p-max", groups[2])
}

// A subscription-scoped auto token whose allowed groups run out still hands the
// request to the all-groups fallback, so the retry budget must count the groups
// that fallback can reach. Counting only the allowed groups reported 0 retries
// left at the last allowed group and ended the request before the fallback ran.
func TestRemainingRetriesCountsSubscriptionFallbackAutoGroups(t *testing.T) {
	db := setupChannelHealthRoutingTestDB(t)
	allowed := seedHealthRoutingChannelForGroup(t, db, 41041, constant.ChannelTypeAnthropic, "claude-sub", "claude-sonnet-4-6", 100)
	outside := seedHealthRoutingChannelForGroup(t, db, 41042, constant.ChannelTypeAnthropic, "claude-p-max", "claude-sonnet-4-6", 100)
	model.InitChannelCache()

	oldAutoGroups := setting.AutoGroups2JsonString()
	oldRetryTimes := common.RetryTimes
	t.Cleanup(func() {
		require.NoError(t, setting.UpdateAutoGroupsByJsonString(oldAutoGroups))
		common.RetryTimes = oldRetryTimes
	})
	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["claude-sub","claude-p-max"]`))
	common.RetryTimes = 0

	ctx := newHealthRoutingContext()
	ctx.Request = httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}]}`))
	ctx.Request.Header.Set("Content-Type", "application/json")
	param := &RetryParam{
		Ctx:                 ctx,
		TokenGroup:          "auto",
		ModelName:           "claude-sonnet-4-6",
		RequestPath:         "/v1/messages",
		Retry:               common.GetPointer(0),
		AllowedGroups:       []string{"claude-sub"},
		FallbackToAllGroups: true,
	}

	first, firstGroup, err := CacheGetRandomSatisfiedChannel(param)
	require.NoError(t, err)
	require.NotNil(t, first)
	assert.Equal(t, allowed.Id, first.Id)
	assert.Equal(t, "claude-sub", firstGroup)
	assert.Positive(t, param.RemainingRetries())

	PrepareRetryAfterChannelFailure(param, first)
	param.IncreaseRetry()

	next, nextGroup, err := CacheGetRandomSatisfiedChannel(param)
	require.NoError(t, err)
	require.NotNil(t, next)
	assert.Equal(t, outside.Id, next.Id)
	assert.Equal(t, "claude-p-max", nextGroup)
}

// A subscription-scoped auto token keeps walking once the fallback has taken
// over: a provider the fallback supplied must advance the cursor and reset the
// per-group retry counter like any other. Looking the failed group up in the
// allowed chain alone left both untouched, so relay.go's own guard
// (retry > common.RetryTimes) ended the request at the second provider and the
// third was never tried.
func TestAutoWalkReachesThirdGroupAfterSubscriptionFallbackFailure(t *testing.T) {
	db := setupChannelHealthRoutingTestDB(t)
	allowed := seedHealthRoutingChannelForGroup(t, db, 41051, constant.ChannelTypeAnthropic, "claude-sub", "claude-sonnet-4-6", 100)
	second := seedHealthRoutingChannelForGroup(t, db, 41052, constant.ChannelTypeAnthropic, "claude-p-max", "claude-sonnet-4-6", 100)
	third := seedHealthRoutingChannelForGroup(t, db, 41053, constant.ChannelTypeAnthropic, "anthropic", "claude-sonnet-4-6", 100)
	model.InitChannelCache()

	oldAutoGroups := setting.AutoGroups2JsonString()
	oldRetryTimes := common.RetryTimes
	t.Cleanup(func() {
		require.NoError(t, setting.UpdateAutoGroupsByJsonString(oldAutoGroups))
		common.RetryTimes = oldRetryTimes
	})
	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["claude-sub","claude-p-max","anthropic"]`))
	common.RetryTimes = 0

	ctx := newHealthRoutingContext()
	ctx.Request = httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}]}`))
	ctx.Request.Header.Set("Content-Type", "application/json")
	param := &RetryParam{
		Ctx:                 ctx,
		TokenGroup:          "auto",
		ModelName:           "claude-sonnet-4-6",
		RequestPath:         "/v1/messages",
		Retry:               common.GetPointer(0),
		AllowedGroups:       []string{"claude-sub"},
		FallbackToAllGroups: true,
	}

	var walkedIds []int
	var walkedGroups []string
	for attempt := range 3 {
		// relay.go breaks out of its retry loop on this condition.
		require.LessOrEqual(t, param.GetRetry(), common.RetryTimes,
			"relay retry guard would have ended the walk before attempt %d", attempt+1)

		channel, group, err := CacheGetRandomSatisfiedChannel(param)
		require.NoError(t, err)
		require.NotNil(t, channel, "no channel on attempt %d", attempt+1)
		walkedIds = append(walkedIds, channel.Id)
		walkedGroups = append(walkedGroups, group)

		if attempt < 2 {
			assert.Positive(t, param.RemainingRetries(), "budget exhausted on attempt %d", attempt+1)
		}
		PrepareRetryAfterChannelFailure(param, channel)
		param.IncreaseRetry()
	}

	assert.Equal(t, []int{allowed.Id, second.Id, third.Id}, walkedIds)
	assert.Equal(t, []string{"claude-sub", "claude-p-max", "anthropic"}, walkedGroups)
}

func TestCacheGetRandomSatisfiedChannelPollsSamePrioritySiblingAfterFailure(t *testing.T) {
	db := setupChannelHealthRoutingTestDB(t)
	primary := seedHealthRoutingChannelForGroup(t, db, 41021, constant.ChannelTypeOpenAI, "codex-test", "gpt-5.6-luna", 100)
	sibling := seedHealthRoutingChannelForGroup(t, db, 41022, constant.ChannelTypeOpenAI, "codex-test", "gpt-5.6-luna", 100)
	lower := seedHealthRoutingChannelForGroup(t, db, 41023, constant.ChannelTypeOpenAI, "codex-test", "gpt-5.6-luna", 10)
	model.InitChannelCache()

	param := &RetryParam{
		Ctx:        newHealthRoutingContext(),
		TokenGroup: "codex-test",
		ModelName:  "gpt-5.6-luna",
		Retry:      common.GetPointer(0),
	}

	first, group, err := CacheGetRandomSatisfiedChannel(param)
	require.NoError(t, err)
	require.NotNil(t, first)
	assert.Equal(t, "codex-test", group)
	assert.Contains(t, []int{primary.Id, sibling.Id}, first.Id)

	PrepareRetryAfterChannelFailure(param, first)
	param.IncreaseRetry()

	second, nextGroup, err := CacheGetRandomSatisfiedChannel(param)
	require.NoError(t, err)
	require.NotNil(t, second)
	assert.Equal(t, "codex-test", nextGroup)
	assert.NotEqual(t, first.Id, second.Id)
	assert.Contains(t, []int{primary.Id, sibling.Id}, second.Id)
	assert.NotEqual(t, lower.Id, second.Id)
	assert.Contains(t, param.ExcludedChannelIds, first.Id)
}

func TestRetryParamKeepsFailedExclusionsWhenRateLimitResets(t *testing.T) {
	param := &RetryParam{}

	param.ExcludeFailedChannel(41011)
	param.ExcludeRateLimitedChannel(41012)
	assert.Contains(t, param.SelectionExcludedChannelIds(), 41011)
	assert.Contains(t, param.SelectionExcludedChannelIds(), 41012)

	param.ResetRateLimitedChannelExclusions()

	assert.Contains(t, param.SelectionExcludedChannelIds(), 41011)
	assert.NotContains(t, param.SelectionExcludedChannelIds(), 41012)
	assert.Contains(t, param.ExcludedChannelIds, 41011)
	assert.NotContains(t, param.ExcludedChannelIds, 41012)
}

func TestCacheGetRandomSatisfiedChannelSkipsOpenCircuitClaudeMaxFallback(t *testing.T) {
	db := setupChannelHealthRoutingTestDB(t)
	primary := seedHealthRoutingChannelForGroup(t, db, 34, constant.ChannelTypeAnthropic, "claude-max", "claude-sonnet-4-6", 100)
	fallback := seedHealthRoutingChannelForGroup(t, db, 24, constant.ChannelTypeAnthropic, "claude-max", "claude-sonnet-4-6", 0)
	model.InitChannelCache()
	RecordChannelFailure(primary.Id, ChannelCircuitClassHighLoadTemporarilyUnavailable, model.ChannelCircuitPolicy{
		FailureThreshold: 1,
		OpenSeconds:      300,
	})
	t.Cleanup(func() {
		ResetChannelCircuit(primary.Id)
		ResetChannelCircuit(fallback.Id)
	})
	require.Equal(t, model.ChannelCircuitOpen, GetChannelCircuitStatus(primary.Id).State)

	ctx := newHealthRoutingContext()
	ctx.Request = httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}]}`))
	ctx.Request.Header.Set("User-Agent", "claude-code/1.0")
	channel, group, err := CacheGetRandomSatisfiedChannel(&RetryParam{
		Ctx:        ctx,
		TokenGroup: "claude-max",
		ModelName:  "claude-sonnet-4-6",
		Retry:      common.GetPointer(0),
	})

	require.NoError(t, err)
	require.NotNil(t, channel)
	assert.Equal(t, fallback.Id, channel.Id)
	assert.NotEqual(t, primary.Id, channel.Id)
	assert.Equal(t, "claude-max", group)
}

func TestCacheGetRandomSatisfiedChannelKeepsCachedHealthyAnthropic(t *testing.T) {
	db := setupChannelHealthRoutingTestDB(t)
	healthy := seedHealthRoutingChannel(t, db, 41003, constant.ChannelTypeAnthropic, 100)
	seedHealthRoutingChannel(t, db, 41004, constant.ChannelTypeAnthropic, 0)
	model.InitChannelCache()
	SetCachedChannelTestResult(ChannelTestCacheKey(healthy.Id, "", "", ChannelTestUsesStream(healthy)), ChannelTestCachedResult{
		Success:  true,
		TestedAt: 456,
	})

	channel, _, err := CacheGetRandomSatisfiedChannel(&RetryParam{
		Ctx:        newHealthRoutingContext(),
		TokenGroup: "claude-sub",
		ModelName:  "claude-sonnet-4-6",
		Retry:      common.GetPointer(0),
	})

	require.NoError(t, err)
	require.NotNil(t, channel)
	assert.Equal(t, healthy.Id, channel.Id)
}

func TestCacheGetRandomSatisfiedChannelKeepsUncachedAnthropic(t *testing.T) {
	db := setupChannelHealthRoutingTestDB(t)
	uncached := seedHealthRoutingChannel(t, db, 41005, constant.ChannelTypeAnthropic, 100)
	seedHealthRoutingChannel(t, db, 41006, constant.ChannelTypeAnthropic, 0)
	model.InitChannelCache()

	channel, _, err := CacheGetRandomSatisfiedChannel(&RetryParam{
		Ctx:        newHealthRoutingContext(),
		TokenGroup: "claude-sub",
		ModelName:  "claude-sonnet-4-6",
		Retry:      common.GetPointer(0),
	})

	require.NoError(t, err)
	require.NotNil(t, channel)
	assert.Equal(t, uncached.Id, channel.Id)
}

func TestCacheGetRandomSatisfiedChannelDoesNotApplyClaudeCacheToOtherProviders(t *testing.T) {
	db := setupChannelHealthRoutingTestDB(t)
	openAI := seedHealthRoutingChannel(t, db, 41007, constant.ChannelTypeOpenAI, 100)
	seedHealthRoutingChannel(t, db, 41008, constant.ChannelTypeOpenAI, 0)
	model.InitChannelCache()
	SetCachedChannelTestResult(ChannelTestCacheKey(openAI.Id, "", "", ChannelTestUsesStream(openAI)), ChannelTestCachedResult{
		Success:  false,
		Message:  "cached probe failed",
		TestedAt: 789,
	})

	channel, _, err := CacheGetRandomSatisfiedChannel(&RetryParam{
		Ctx:        newHealthRoutingContext(),
		TokenGroup: "claude-sub",
		ModelName:  "claude-sonnet-4-6",
		Retry:      common.GetPointer(0),
	})

	require.NoError(t, err)
	require.NotNil(t, channel)
	assert.Equal(t, openAI.Id, channel.Id)
}

func setupChannelHealthRoutingTestDB(t *testing.T) *gorm.DB {
	t.Helper()

	oldDB := model.DB
	oldLogDB := model.LOG_DB
	oldRedisEnabled := common.RedisEnabled
	oldMemoryCacheEnabled := common.MemoryCacheEnabled
	oldIsMasterNode := common.IsMasterNode
	oldSQLitePath := common.SQLitePath
	oldMainDatabaseType := common.MainDatabaseType()
	oldLogDatabaseType := common.LogDatabaseType()
	oldSQLDSN, hadSQLDSN := os.LookupEnv("SQL_DSN")

	common.IsMasterNode = false
	common.SQLitePath = fmt.Sprintf("file:%s_init?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	require.NoError(t, os.Setenv("SQL_DSN", "local"))
	require.NoError(t, model.InitDB())
	if model.DB != nil {
		sqlDB, err := model.DB.DB()
		if err == nil {
			_ = sqlDB.Close()
		}
	}

	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	model.DB = db
	model.LOG_DB = db
	common.RedisEnabled = false
	common.MemoryCacheEnabled = true
	PurgeChannelTestResultCache()
	require.NoError(t, db.AutoMigrate(&model.Channel{}, &model.Ability{}))

	t.Cleanup(func() {
		PurgeChannelTestResultCache()
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
		model.DB = oldDB
		model.LOG_DB = oldLogDB
		common.RedisEnabled = oldRedisEnabled
		common.MemoryCacheEnabled = oldMemoryCacheEnabled
		common.IsMasterNode = oldIsMasterNode
		common.SQLitePath = oldSQLitePath
		common.SetDatabaseTypes(oldMainDatabaseType, oldLogDatabaseType)
		if hadSQLDSN {
			_ = os.Setenv("SQL_DSN", oldSQLDSN)
		} else {
			_ = os.Unsetenv("SQL_DSN")
		}
	})

	return db
}

func seedHealthRoutingChannel(t *testing.T, db *gorm.DB, id int, channelType int, priorityValue int64) *model.Channel {
	t.Helper()
	return seedHealthRoutingChannelForGroup(t, db, id, channelType, "claude-sub", "claude-sonnet-4-6", priorityValue)
}

func seedHealthRoutingChannelForGroup(t *testing.T, db *gorm.DB, id int, channelType int, group string, modelName string, priorityValue int64) *model.Channel {
	t.Helper()
	weight := uint(1)
	channel := &model.Channel{
		Id:       id,
		Type:     channelType,
		Key:      "sk-test",
		Name:     fmt.Sprintf("health-routing-%d", id),
		Models:   modelName,
		Status:   common.ChannelStatusEnabled,
		Priority: &priorityValue,
		Weight:   &weight,
	}
	require.NoError(t, db.Create(channel).Error)
	require.NoError(t, db.Create(&model.Ability{
		Group:     group,
		Model:     modelName,
		ChannelId: id,
		Enabled:   true,
		Priority:  &priorityValue,
		Weight:    weight,
	}).Error)
	return channel
}

func newHealthRoutingContext() *gin.Context {
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	return ctx
}
