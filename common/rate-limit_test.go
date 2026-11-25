package common

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInMemoryRateLimiterReserveFailedRequestDoesNotConsumeQuota(t *testing.T) {
	limiter := &InMemoryRateLimiter{}
	limiter.Init(0)

	first := limiter.Reserve("k", 1, 60)
	require.NotNil(t, first)
	assert.Nil(t, limiter.Reserve("k", 1, 60))

	first.Complete(false)
	second := limiter.Reserve("k", 1, 60)
	require.NotNil(t, second)
	second.Complete(true)

	assert.False(t, limiter.Allow("k", 1, 60))
}

func TestInMemoryRateLimiterReserveSuccessConsumesQuota(t *testing.T) {
	limiter := &InMemoryRateLimiter{}
	limiter.Init(0)

	reservation := limiter.Reserve("ok", 1, 60)
	require.NotNil(t, reservation)
	reservation.Complete(true)
	assert.Nil(t, limiter.Reserve("ok", 1, 60))
}

func TestInMemoryRateLimiterReserveConcurrent(t *testing.T) {
	limiter := &InMemoryRateLimiter{}
	limiter.Init(0)

	const workers = 32
	var wg sync.WaitGroup
	admitted := make(chan *RateLimitReservation, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if reservation := limiter.Reserve("race", 1, 60); reservation != nil {
				admitted <- reservation
			}
		}()
	}
	wg.Wait()
	close(admitted)

	count := 0
	for reservation := range admitted {
		count++
		reservation.Complete(false)
	}
	assert.Equal(t, 1, count)
}
