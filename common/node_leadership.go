package common

import "sync/atomic"

var (
	nodeLeadershipEnabled atomic.Bool
	nodeLeader            atomic.Bool
)

// ConfigureNodeLeadership selects whether the process must hold the database
// leadership lease before it runs primary-node maintenance. The initial value
// is deliberately false so a new process cannot start maintenance before its
// lease has been acquired.
func ConfigureNodeLeadership(enabled bool) {
	nodeLeadershipEnabled.Store(enabled)
	nodeLeader.Store(false)
}

// NodeLeadershipEnabled reports whether primary duties are guarded by a
// database lease.
func NodeLeadershipEnabled() bool {
	return nodeLeadershipEnabled.Load()
}

// SetNodeLeader updates the local view after a lease acquire or loss.
func SetNodeLeader(leader bool) {
	nodeLeader.Store(leader)
}

// IsLeaderNode reports whether this process may execute primary-node duties.
// Existing deployments retain NODE_TYPE behavior until lease mode is enabled.
func IsLeaderNode() bool {
	if !NodeLeadershipEnabled() {
		return IsMasterNode
	}
	return nodeLeader.Load()
}
