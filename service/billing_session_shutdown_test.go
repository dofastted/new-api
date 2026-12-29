package service

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
)

type blockingRefundFunding struct {
	refundStarted chan struct{}
	allowRefund   chan struct{}
}

type recordingFunding struct {
	settleDeltas []int
	refunds      int
}

func (f *recordingFunding) Source() string { return BillingSourceWallet }

func (f *recordingFunding) PreConsume(int) error { return nil }

func (f *recordingFunding) Settle(delta int) error {
	f.settleDeltas = append(f.settleDeltas, delta)
	return nil
}

func (f *recordingFunding) Refund() error {
	f.refunds++
	return nil
}

func (f *blockingRefundFunding) Source() string { return BillingSourceWallet }

func (f *blockingRefundFunding) PreConsume(int) error { return nil }

func (f *blockingRefundFunding) Settle(int) error { return nil }

func (f *blockingRefundFunding) Refund() error {
	close(f.refundStarted)
	<-f.allowRefund
	return nil
}

func TestBillingSessionRefundWaitsForPersistence(t *testing.T) {
	funding := &blockingRefundFunding{
		refundStarted: make(chan struct{}),
		allowRefund:   make(chan struct{}),
	}
	session := &BillingSession{
		relayInfo: &relaycommon.RelayInfo{
			UserId:       1,
			IsPlayground: true,
		},
		funding:       funding,
		tokenConsumed: 1,
	}
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())

	refundDone := make(chan struct{})
	go func() {
		session.Refund(c)
		close(refundDone)
	}()

	select {
	case <-funding.refundStarted:
	case <-time.After(time.Second):
		require.FailNow(t, "refund did not start")
	}

	select {
	case <-refundDone:
		assert.Fail(t, "Refund returned before the funding persistence completed")
	case <-time.After(50 * time.Millisecond):
	}

	close(funding.allowRefund)
	select {
	case <-refundDone:
	case <-time.After(time.Second):
		require.FailNow(t, "Refund did not finish after the funding persistence completed")
	}
}

func TestBillingSessionDrainAccountingScenarios(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("normal completion settles the positive delta once", func(t *testing.T) {
		funding := &recordingFunding{}
		session := &BillingSession{
			relayInfo:        &relaycommon.RelayInfo{UserId: 1, IsPlayground: true},
			funding:          funding,
			preConsumedQuota: 100,
		}

		require.NoError(t, session.Settle(125))
		require.NoError(t, session.Settle(125))
		assert.Equal(t, []int{25}, funding.settleDeltas)
		assert.Zero(t, funding.refunds)
	})

	t.Run("stopping before the first byte refunds the reservation", func(t *testing.T) {
		funding := &recordingFunding{}
		session := &BillingSession{
			relayInfo:        &relaycommon.RelayInfo{UserId: 1, IsPlayground: true},
			funding:          funding,
			preConsumedQuota: 100,
			tokenConsumed:    100,
		}
		context, _ := gin.CreateTestContext(httptest.NewRecorder())

		session.Refund(context)
		session.Refund(context)
		assert.Empty(t, funding.settleDeltas)
		assert.Equal(t, 1, funding.refunds)
		assert.False(t, session.NeedsRefund())
	})

	t.Run("stopping after observed usage settles the partial delta", func(t *testing.T) {
		funding := &recordingFunding{}
		session := &BillingSession{
			relayInfo:        &relaycommon.RelayInfo{UserId: 1, IsPlayground: true},
			funding:          funding,
			preConsumedQuota: 100,
		}

		require.NoError(t, session.Settle(40))
		assert.Equal(t, []int{-60}, funding.settleDeltas)
		assert.Zero(t, funding.refunds)
		assert.False(t, session.NeedsRefund())
	})
}

func TestDrainFlushesWalletRefundOnce(t *testing.T) {
	const userID = 98001
	require.NoError(t, model.DB.Unscoped().Where("id = ?", userID).Delete(&model.User{}).Error)
	previousBatchEnabled := common.BatchUpdateEnabled
	common.BatchUpdateEnabled = true
	t.Cleanup(func() {
		common.BatchUpdateEnabled = previousBatchEnabled
		_ = model.DB.Unscoped().Where("id = ?", userID).Delete(&model.User{}).Error
	})
	require.NoError(t, model.DB.Create(&model.User{
		Id:       userID,
		Username: "drain_wallet_refund",
		AffCode:  "drain-wallet-refund",
		Quota:    12,
		Status:   common.UserStatusEnabled,
	}).Error)

	session := &BillingSession{
		relayInfo:     &relaycommon.RelayInfo{UserId: userID, IsPlayground: true},
		funding:       &WalletFunding{userId: userID, consumed: 8},
		tokenConsumed: 8,
	}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	session.Refund(c)
	session.Refund(c)
	require.Equal(t, 12, getUserQuota(t, userID))
	require.NoError(t, model.FlushBatchUpdates())
	require.NoError(t, model.FlushBatchUpdates())
	require.Equal(t, 20, getUserQuota(t, userID))
}
