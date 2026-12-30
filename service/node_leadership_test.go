package service

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/require"
)

func TestNodeLeadershipActivationLossRequiresLeaseRelease(t *testing.T) {
	originalMaster := common.IsMasterNode
	t.Cleanup(func() {
		common.IsMasterNode = originalMaster
		common.ConfigureNodeLeadership(false)
	})

	common.IsMasterNode = false
	common.ConfigureNodeLeadership(true)
	activationFile := filepath.Join(t.TempDir(), "leader-active")
	t.Setenv("NEW_API_LEADER_WAIT_FOR_HANDOVER", "true")
	t.Setenv("NEW_API_LEADER_ACTIVATION_FILE", activationFile)

	require.NoError(t, os.WriteFile(activationFile, nil, 0o600))
	require.False(t, shouldReleaseNodeLeadership())
	require.NoError(t, os.Remove(activationFile))
	require.True(t, shouldReleaseNodeLeadership())
}

func TestPrimaryDutyReleaseCancelsLeaderRoundsAndBlocksNewRounds(t *testing.T) {
	originalLeader := common.IsLeaderNode()
	originalLeadershipEnabled := common.NodeLeadershipEnabled()
	t.Cleanup(func() {
		common.ConfigureNodeLeadership(originalLeadershipEnabled)
		if originalLeadershipEnabled {
			common.SetNodeLeader(originalLeader)
		}
		resumePrimaryDuties()
	})
	common.ConfigureNodeLeadership(true)
	common.SetNodeLeader(true)
	resumePrimaryDuties()

	dutyNames := []string{
		"codex credential refresh",
		"subscription quota reset",
		"channel balance update",
	}
	canceled := make(chan string, len(dutyNames))
	for _, dutyName := range dutyNames {
		dutyContext, finishDuty, ok := beginPrimaryDuty(dutyName)
		require.True(t, ok)
		go func(name string, ctx context.Context, finish func()) {
			<-ctx.Done()
			canceled <- name
			finish()
		}(dutyName, dutyContext, finishDuty)
	}

	releaseContext, cancelRelease := context.WithTimeout(context.Background(), time.Second)
	defer cancelRelease()
	releaseDone := make(chan error, 1)
	go func() { releaseDone <- stopPrimaryDuties(releaseContext) }()

	seen := make(map[string]bool, len(dutyNames))
	for range dutyNames {
		select {
		case name := <-canceled:
			seen[name] = true
		case <-time.After(time.Second):
			require.FailNow(t, "a leader duty was not canceled")
		}
	}
	for _, dutyName := range dutyNames {
		require.True(t, seen[dutyName], "leader duty was not canceled: %s", dutyName)
	}
	require.False(t, primaryDutyCanStart())
	require.NoError(t, <-releaseDone)
	require.True(t, primaryDutyStoppingState())
}

func TestPrimaryDutyStopTimeoutRestoresGateAfterCurrentDutyFinishes(t *testing.T) {
	originalLeader := common.IsLeaderNode()
	originalLeadershipEnabled := common.NodeLeadershipEnabled()
	t.Cleanup(func() {
		common.ConfigureNodeLeadership(originalLeadershipEnabled)
		if originalLeadershipEnabled {
			common.SetNodeLeader(originalLeader)
		}
		resumePrimaryDuties()
	})
	common.ConfigureNodeLeadership(true)
	common.SetNodeLeader(true)
	resumePrimaryDuties()

	dutyContext, finishDuty, ok := beginPrimaryDuty("codex credential refresh")
	require.True(t, ok)
	releaseContext, cancelRelease := context.WithCancel(context.Background())
	cancelRelease()
	require.Error(t, stopPrimaryDuties(releaseContext))
	require.False(t, primaryDutyCanStart())

	select {
	case <-dutyContext.Done():
	default:
		require.FailNow(t, "timed out primary duty was not canceled")
	}
	finishDuty()
	require.Eventually(t, primaryDutyCanStart, time.Second, 10*time.Millisecond)
}
