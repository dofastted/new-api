package service

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// NEW_API_TEST_POSTGRES_DSN accepts a libpq keyword DSN for a test database.
func TestSubscriptionSettlementPostgres(t *testing.T) {
	dsn := os.Getenv("NEW_API_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set NEW_API_TEST_POSTGRES_DSN to run the PostgreSQL settlement tests")
	}
	schema := fmt.Sprintf("settlement_%d", time.Now().UnixNano())
	db, err := gorm.Open(postgres.Open(dsn+" search_path="+schema), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, pool.Close()) })
	require.NoError(t, db.Exec("CREATE SCHEMA "+schema).Error)
	t.Cleanup(func() { assert.NoError(t, db.Exec("DROP SCHEMA "+schema+" CASCADE").Error) })
	previous, previousLog := model.DB, model.LOG_DB
	previousType, previousLogType := common.MainDatabaseType(), common.LogDatabaseType()
	model.DB, model.LOG_DB = db, db
	common.SetDatabaseTypes(common.DatabaseTypePostgreSQL, common.DatabaseTypePostgreSQL)
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previous, previousLog
		common.SetDatabaseTypes(previousType, previousLogType)
	})
	require.NoError(t, db.AutoMigrate(&model.SubscriptionPlan{}, &model.UserSubscription{}, &model.SubscriptionPreConsumeRecord{},
		&model.Channel{}, &model.User{}, &model.Log{}, &model.Token{}, &model.Task{}))
	plan := model.SubscriptionPlan{Id: 8017, Title: "fixture", QuotaResetPeriod: model.SubscriptionResetCustom, QuotaResetCustomSeconds: 3600}
	require.NoError(t, db.Create(&plan).Error)
	now := model.GetDBTimestamp()
	for id := 1; id <= 6; id++ {
		sub := model.UserSubscription{Id: id, UserId: id, PlanId: plan.Id, AmountTotal: 10, AmountUsed: 5,
			Status: "active", StartTime: now - 7200, EndTime: now + 7200, LastResetTime: now, NextResetTime: now + 3600}
		require.NoError(t, db.Create(&sub).Error)
	}
	start := func(id, request int) (*BillingSession, *relaycommon.RelayInfo, error) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		info := &relaycommon.RelayInfo{UserId: id, RequestId: fmt.Sprintf("fixture-%d-%d", id, request), IsPlayground: true}
		info.UserSetting.BillingPreference = "subscription_only"
		session, apiErr := NewBillingSession(c, info, 1)
		if apiErr != nil {
			return nil, info, apiErr
		}
		return session, info, nil
	}
	t.Run("last request closes admission until reset", func(t *testing.T) {
		session, info, err := start(1, 1)
		require.NoError(t, err)
		require.Error(t, session.Reserve(10))
		require.Equal(t, int64(6), getSubscriptionUsed(t, 1))
		assert.NoError(t, session.Settle(10))
		assert.NoError(t, session.Settle(10))
		require.NoError(t, model.RefundSubscriptionPreConsume(info.RequestId))
		assert.Equal(t, int64(10), getSubscriptionUsed(t, 1))
		assert.False(t, session.NeedsRefund())
		other := map[string]any{}
		appendBillingInfo(info, other)
		assert.Equal(t, int64(10), other["subscription_requested"])
		assert.Equal(t, int64(5), other["subscription_consumed"])
		assert.Equal(t, int64(5), other["subscription_shortfall"])
		for request := 2; request <= 3; request++ {
			next, _, err := start(1, request)
			assert.ErrorContains(t, err, "subscription quota insufficient")
			assert.Nil(t, next)
		}
		assert.Equal(t, int64(10), getSubscriptionUsed(t, 1))
		require.NoError(t, db.Model(&model.UserSubscription{}).Where("id = ?", 1).Updates(map[string]any{
			"last_reset_time": now - 3700, "next_reset_time": now - 100,
		}).Error)
		count, err := model.ResetDueSubscriptions(1)
		require.NoError(t, err)
		require.Equal(t, 1, count)
		require.NoError(t, session.Settle(10))
		_, _, err = start(1, 1)
		require.Error(t, err)
		assert.Zero(t, getSubscriptionUsed(t, 1))
		_, _, err = start(1, 4)
		require.NoError(t, err)
		assert.Equal(t, int64(1), getSubscriptionUsed(t, 1))
	})
	t.Run("simultaneous settlements share the remainder", func(t *testing.T) {
		var sessions []*BillingSession
		for i := range 3 {
			session, _, err := start(2, i)
			require.NoError(t, err)
			sessions = append(sessions, session)
		}
		ready := make(chan struct{})
		results := make(chan error, len(sessions))
		for _, session := range sessions {
			go func() {
				<-ready
				results <- session.Settle(10)
			}()
		}
		close(ready)
		for range sessions {
			assert.NoError(t, <-results)
		}
		var charged, missing int64
		for _, session := range sessions {
			other := map[string]any{}
			appendBillingInfo(session.relayInfo, other)
			require.IsType(t, int64(0), other["subscription_consumed"])
			require.IsType(t, int64(0), other["subscription_shortfall"])
			charged += other["subscription_consumed"].(int64)
			missing += other["subscription_shortfall"].(int64)
			assert.Equal(t, int64(0), other["subscription_remain"])
		}
		assert.Equal(t, int64(5), charged)
		assert.Equal(t, int64(25), missing)
		assert.Equal(t, int64(10), getSubscriptionUsed(t, 2))
	})
	t.Run("minimum precharges exhaust admission", func(t *testing.T) {
		type admission struct {
			session *BillingSession
			err     error
		}
		ready := make(chan struct{})
		results := make(chan admission, 6)
		for i := range 6 {
			go func() {
				<-ready
				session, _, err := start(3, i)
				results <- admission{session, err}
			}()
		}
		close(ready)
		var sessions []*BillingSession
		for range 6 {
			result := <-results
			if result.err != nil {
				assert.ErrorContains(t, result.err, "subscription quota insufficient")
				continue
			}
			sessions = append(sessions, result.session)
		}
		require.Len(t, sessions, 5)
		assert.Equal(t, int64(10), getSubscriptionUsed(t, 3))
		var charged int64
		for _, session := range sessions {
			require.NoError(t, session.Settle(10))
			charged += session.relayInfo.SubscriptionPreConsumed + session.relayInfo.SubscriptionPostDelta
		}
		assert.Equal(t, int64(45), 50-charged)
		assert.Equal(t, int64(10), getSubscriptionUsed(t, 3))
	})
	t.Run("duplicate settlement and refund while capacity remains", func(t *testing.T) {
		session, info, err := start(4, 1)
		require.NoError(t, err)
		duplicate, _, err := start(4, 1)
		require.NoError(t, err)
		require.NoError(t, session.Settle(2))
		require.NoError(t, session.Settle(2))
		require.Error(t, duplicate.Settle(2))
		require.NoError(t, model.RefundSubscriptionPreConsume(info.RequestId))
		assert.Equal(t, int64(7), getSubscriptionUsed(t, 4))
		_, failed, err := start(4, 2)
		require.NoError(t, err)
		require.NoError(t, model.RefundSubscriptionPreConsume(failed.RequestId))
		require.NoError(t, model.RefundSubscriptionPreConsume(failed.RequestId))
		assert.Equal(t, int64(7), getSubscriptionUsed(t, 4))
	})
	t.Run("task recalculation and refund", func(t *testing.T) {
		seedUser(t, 5, 20)
		seedChannel(t, 5)
		seedToken(t, 5, 5, "fixture", 20)
		require.NoError(t, model.DecreaseTokenQuota(5, "fixture", 1))
		session, info, err := start(5, 1)
		require.NoError(t, err)
		info.IsPlayground, info.TokenId = false, 5
		info.ChannelMeta = &relaycommon.ChannelMeta{ChannelId: 5}
		require.NoError(t, session.Settle(10))
		task := model.InitTask("", info)
		task.PrivateData.BillingSource = BillingSourceSubscription
		task.PrivateData.SubscriptionId, task.PrivateData.TokenId = 5, 5
		task.Quota = 10
		require.NoError(t, db.Create(task).Error)
		var stored model.Task
		require.NoError(t, db.First(&stored, task.ID).Error)
		assert.Equal(t, 15, getTokenRemainQuota(t, 5))
		RecalculateTaskQuota(context.Background(), &stored, 8, "fixture")
		assert.Equal(t, int64(10), getSubscriptionUsed(t, 5))
		assert.Equal(t, 15, getTokenRemainQuota(t, 5))
		RecalculateTaskQuota(context.Background(), &stored, 12, "fixture")
		log := getLastLog(t)
		require.NotNil(t, log)
		assert.Contains(t, log.Other, `"subscription_shortfall":7`)
		RefundTaskQuota(context.Background(), &stored, "fixture")
		assert.Equal(t, int64(5), getSubscriptionUsed(t, 5))
		assert.Equal(t, 20, getTokenRemainQuota(t, 5))
		assert.Equal(t, 20, getUserQuota(t, 5))
		assert.Equal(t, 5, getLastLog(t).Quota)
	})
	t.Run("drain outstanding refund", func(t *testing.T) {
		session, _, err := start(6, 0)
		require.NoError(t, err)
		require.Equal(t, int64(6), getSubscriptionUsed(t, 6))
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		session.Refund(c)
		WaitForBillingRefunds()
		require.Equal(t, int64(5), getSubscriptionUsed(t, 6))
	})
	t.Run("legacy settlement", func(t *testing.T) {
		_, info, err := start(6, 1)
		require.NoError(t, err)
		info.UserSetting.QuotaWarningThreshold = -1
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		require.NoError(t, SettleBilling(c, info, 10))
		require.NoError(t, SettleBilling(c, info, 10))
		assert.Equal(t, int64(10), getSubscriptionUsed(t, 6))
		other := map[string]any{}
		appendBillingInfo(info, other)
		assert.Equal(t, int64(5), other["subscription_consumed"])
		assert.Equal(t, int64(5), other["subscription_shortfall"])
		require.NoError(t, model.RefundSubscriptionPreConsume(info.RequestId))
		assert.Equal(t, int64(10), getSubscriptionUsed(t, 6))
	})
}

func TestTaskSubscriptionShortfallRefund(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	prev, prevLog := model.DB, model.LOG_DB
	model.DB, model.LOG_DB = db, db
	t.Cleanup(func() {
		model.DB, model.LOG_DB = prev, prevLog
		assert.NoError(t, pool.Close())
	})
	require.NoError(t, db.AutoMigrate(&model.UserSubscription{}, &model.User{}, &model.Channel{}, &model.Log{}))
	seedSubscription(t, 1, 1, 10, 6)
	seedUser(t, 1, 20)
	seedChannel(t, 1)
	task := makeTask(1, 1, 1, 0, BillingSourceSubscription, 1)
	RecalculateTaskQuota(context.Background(), task, 10, "fixture")
	assert.Equal(t, int64(10), getSubscriptionUsed(t, 1))
	log := getLastLog(t)
	require.NotNil(t, log)
	assert.Contains(t, log.Other, `"subscription_shortfall":5`)
	RecalculateTaskQuota(context.Background(), task, 10, "fixture")
	assert.Equal(t, int64(1), countLogs(t))
	RefundTaskQuota(context.Background(), task, "fixture")
	assert.Equal(t, int64(5), getSubscriptionUsed(t, 1))
	assert.Equal(t, 5, getLastLog(t).Quota)
}

func TestDrainFlushesWalletRefundOnce(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	old, batch := model.DB, common.BatchUpdateEnabled
	model.DB, common.BatchUpdateEnabled = db, true
	t.Cleanup(func() {
		model.DB, common.BatchUpdateEnabled = old, batch
		assert.NoError(t, pool.Close())
	})
	require.NoError(t, db.AutoMigrate(&model.User{}))
	seedUser(t, 1, 12)
	session := &BillingSession{
		relayInfo:     &relaycommon.RelayInfo{UserId: 1, IsPlayground: true},
		funding:       &WalletFunding{userId: 1, consumed: 8},
		tokenConsumed: 8,
	}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	session.Refund(c)
	session.Refund(c)
	WaitForBillingRefunds()
	require.Equal(t, 12, getUserQuota(t, 1))
	model.FlushBatchUpdates()
	model.FlushBatchUpdates()
	require.Equal(t, 20, getUserQuota(t, 1))
}
