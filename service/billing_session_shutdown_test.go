package service

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
)

type blockingRefundFunding struct {
	refundStarted chan struct{}
	allowRefund   chan struct{}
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
