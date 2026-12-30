package service

import (
	"os"
	"path/filepath"
	"testing"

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
