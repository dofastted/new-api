package service

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"

	"github.com/bytedance/gopkg/util/gopool"
)

const (
	nodeLeadershipLeaseTTL      = 15 * time.Second
	nodeLeadershipRenewInterval = 5 * time.Second
)

var nodeLeadershipOnce sync.Once

// InitializeNodeLeadership acquires the primary lease synchronously before
// any scheduled primary work starts, then renews it until shutdown.
func InitializeNodeLeadership() error {
	if !common.NodeLeadershipEnabled() {
		return nil
	}

	var initializeErr error
	nodeLeadershipOnce.Do(func() {
		nodeID := strings.TrimSpace(common.NodeName)
		if nodeID == "" {
			initializeErr = fmt.Errorf("node leadership requires NODE_NAME")
			return
		}
		if !leaderActivationReady() {
			common.SetNodeLeader(false)
		} else if !acquireNodeLeadership(nodeID) && common.IsMasterNode {
			initializeErr = fmt.Errorf("primary node could not acquire the leadership lease")
		}

		gopool.Go(func() {
			runNodeLeadershipLease(nodeID)
		})
	})
	return initializeErr
}

func leaderActivationReady() bool {
	if common.IsMasterNode || !common.GetEnvOrDefaultBool("NEW_API_LEADER_WAIT_FOR_HANDOVER", false) {
		return true
	}
	activationFile := strings.TrimSpace(os.Getenv("NEW_API_LEADER_ACTIVATION_FILE"))
	return activationFile != "" && fileExists(activationFile)
}

func shouldReleaseNodeLeadership() bool {
	return common.NodeLeadershipEnabled() && !common.IsMasterNode && !leaderActivationReady()
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func acquireNodeLeadership(nodeID string) bool {
	now := common.GetTimestamp()
	acquired, err := model.AcquireNodeLeadership(nodeID, now, now+int64(nodeLeadershipLeaseTTL/time.Second))
	if err != nil {
		logger.LogWarn(context.Background(), fmt.Sprintf("node leadership lease acquire failed: %v", err))
		common.SetNodeLeader(false)
		return false
	}
	common.SetNodeLeader(acquired)
	return acquired
}

// ReleaseNodeLeadership relinquishes the lease before the database is closed
// so a replacement process can take over without waiting for lease expiry.
func ReleaseNodeLeadership() {
	if !common.NodeLeadershipEnabled() {
		return
	}
	nodeID := strings.TrimSpace(common.NodeName)
	if nodeID != "" {
		if err := model.ReleaseNodeLeadership(nodeID); err != nil {
			logger.LogWarn(context.Background(), fmt.Sprintf("node leadership lease release failed: %v", err))
		}
	}
	common.SetNodeLeader(false)
}

func runNodeLeadershipLease(nodeID string) {
	ticker := time.NewTicker(nodeLeadershipRenewInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if common.ShutdownRequested() {
				ReleaseNodeLeadership()
				return
			}
			if shouldReleaseNodeLeadership() {
				ReleaseNodeLeadership()
				continue
			}
			acquireNodeLeadership(nodeID)
		case <-common.ShutdownSignal():
			ReleaseNodeLeadership()
			return
		}
	}
}
