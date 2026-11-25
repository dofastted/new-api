package common

import (
	"sync"
	"time"
)

type InMemoryRateLimiter struct {
	store              map[string]*[]int64
	inflight           map[string]int
	mutex              sync.Mutex
	expirationDuration time.Duration
}

func (l *InMemoryRateLimiter) Init(expirationDuration time.Duration) {
	if l.store == nil {
		l.mutex.Lock()
		if l.store == nil {
			l.store = make(map[string]*[]int64)
			l.inflight = make(map[string]int)
			l.expirationDuration = expirationDuration
			if expirationDuration > 0 {
				go l.clearExpiredItems()
			}
		}
		l.mutex.Unlock()
	}
}

func (l *InMemoryRateLimiter) clearExpiredItems() {
	for {
		time.Sleep(l.expirationDuration)
		l.mutex.Lock()
		now := time.Now().Unix()
		for key := range l.store {
			queue := l.store[key]
			size := len(*queue)
			if size == 0 || now-(*queue)[size-1] > int64(l.expirationDuration.Seconds()) {
				delete(l.store, key)
			}
		}
		l.mutex.Unlock()
	}
}

func pruneRateLimitQueue(queue *[]int64, now int64, duration int64) {
	if queue == nil || len(*queue) == 0 {
		return
	}
	i := 0
	for i < len(*queue) && now-(*queue)[i] >= duration {
		i++
	}
	if i > 0 {
		*queue = (*queue)[i:]
	}
}

func (l *InMemoryRateLimiter) usedCount(key string, now int64, duration int64) int {
	queue := l.store[key]
	pruneRateLimitQueue(queue, now, duration)
	count := l.inflight[key]
	if queue != nil {
		count += len(*queue)
	}
	return count
}

func (l *InMemoryRateLimiter) Request(key string, maxRequestNum int, duration int64) bool {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	now := time.Now().Unix()
	if maxRequestNum > 0 && l.usedCount(key, now, duration) >= maxRequestNum {
		return false
	}
	queue, ok := l.store[key]
	if !ok {
		s := make([]int64, 0, 8)
		l.store[key] = &s
		queue = l.store[key]
	}
	*queue = append(*queue, now)
	return true
}

// Allow checks whether a request would fit in the current window without
// recording it. In-flight reservations count against the limit.
func (l *InMemoryRateLimiter) Allow(key string, maxRequestNum int, duration int64) bool {
	if maxRequestNum == 0 {
		return true
	}

	l.mutex.Lock()
	defer l.mutex.Unlock()
	return l.usedCount(key, time.Now().Unix(), duration) < maxRequestNum
}

// RateLimitReservation counts an active request towards admission until its
// outcome is known. Failed requests release the slot without consuming quota.
type RateLimitReservation struct {
	limiter  *InMemoryRateLimiter
	key      string
	duration int64
	done     bool
}

// Reserve admits a request when accepted requests plus in-flight reservations
// stay below maxRequests. It returns nil when the key is saturated.
func (l *InMemoryRateLimiter) Reserve(key string, maxRequests int, duration int64) *RateLimitReservation {
	if maxRequests == 0 {
		return &RateLimitReservation{}
	}
	l.mutex.Lock()
	defer l.mutex.Unlock()
	if l.usedCount(key, time.Now().Unix(), duration) >= maxRequests {
		return nil
	}
	if l.inflight == nil {
		l.inflight = make(map[string]int)
	}
	l.inflight[key]++
	return &RateLimitReservation{limiter: l, key: key, duration: duration}
}

// Complete releases the reservation. A successful outcome records the request
// in the key's sliding window; a failed one only frees the slot.
func (r *RateLimitReservation) Complete(success bool) {
	if r == nil || r.limiter == nil || r.done {
		return
	}
	r.done = true
	r.limiter.mutex.Lock()
	defer r.limiter.mutex.Unlock()
	if r.limiter.inflight[r.key] > 0 {
		r.limiter.inflight[r.key]--
		if r.limiter.inflight[r.key] == 0 {
			delete(r.limiter.inflight, r.key)
		}
	}
	if !success {
		return
	}
	now := time.Now().Unix()
	queue, ok := r.limiter.store[r.key]
	if !ok {
		s := make([]int64, 0, 8)
		r.limiter.store[r.key] = &s
		queue = r.limiter.store[r.key]
	}
	pruneRateLimitQueue(queue, now, r.duration)
	*queue = append(*queue, now)
}
