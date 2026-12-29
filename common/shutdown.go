package common

import "sync"

var (
	shutdownSignal     = make(chan struct{})
	shutdownSignalOnce sync.Once
)

// BeginShutdown tells background workers to stop starting new work. The HTTP
// server closes its listener separately, after this signal has been published.
func BeginShutdown() {
	shutdownSignalOnce.Do(func() {
		close(shutdownSignal)
	})
}

// ShutdownSignal is closed once graceful shutdown has started.
func ShutdownSignal() <-chan struct{} {
	return shutdownSignal
}

func ShutdownRequested() bool {
	select {
	case <-shutdownSignal:
		return true
	default:
		return false
	}
}
