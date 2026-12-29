package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRequestTrackerRejectsNewRequestsAfterDrainBegins(t *testing.T) {
	tracker := newRequestTracker()
	require.True(t, tracker.enter())
	tracker.beginDrain()

	drainDone := make(chan struct{})
	go func() {
		tracker.beginDrainAndWait()
		close(drainDone)
	}()

	assert.False(t, tracker.enter())
	select {
	case <-drainDone:
		assert.Fail(t, "drain completed while an active request was still running")
	case <-time.After(50 * time.Millisecond):
	}

	tracker.leave()
	select {
	case <-drainDone:
	case <-time.After(time.Second):
		require.FailNow(t, "drain did not complete after the active request finished")
	}
}
