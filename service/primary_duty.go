package service

import (
	"context"
	"fmt"
	"sync"

	"github.com/QuantumNous/new-api/common"
)

var (
	primaryDutyLifecycleMu    sync.Mutex
	primaryDutyStopping       bool
	primaryDutyWorkers        sync.WaitGroup
	primaryDutyCancels        = map[string]context.CancelFunc{}
	primaryDutyWorkerSequence uint64
)

// beginPrimaryDuty starts one leader-only duty and returns a context that is
// canceled when leadership is being released. The caller must invoke finish
// after the duty returns.
func beginPrimaryDuty(name string) (context.Context, func(), bool) {
	primaryDutyLifecycleMu.Lock()
	defer primaryDutyLifecycleMu.Unlock()
	if !common.IsLeaderNode() || primaryDutyStopping {
		return nil, nil, false
	}

	primaryDutyWorkerSequence++
	workerID := fmt.Sprintf("%s-%d", name, primaryDutyWorkerSequence)
	ctx, cancel := context.WithCancel(context.Background())
	primaryDutyCancels[workerID] = cancel
	primaryDutyWorkers.Add(1)
	var finishOnce sync.Once
	finish := func() {
		finishOnce.Do(func() {
			cancel()
			primaryDutyLifecycleMu.Lock()
			delete(primaryDutyCancels, workerID)
			primaryDutyLifecycleMu.Unlock()
			primaryDutyWorkers.Done()
		})
	}
	return ctx, finish, true
}

// BeginPrimaryDuty starts one leader-only duty outside the service package.
// The caller must invoke the returned finish function after the duty returns.
func BeginPrimaryDuty(name string) (context.Context, func(), bool) {
	return beginPrimaryDuty(name)
}

func stopPrimaryDuties(ctx context.Context) error {
	primaryDutyLifecycleMu.Lock()
	primaryDutyStopping = true
	cancels := make([]context.CancelFunc, 0, len(primaryDutyCancels))
	for _, cancel := range primaryDutyCancels {
		cancels = append(cancels, cancel)
	}
	primaryDutyLifecycleMu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}

	workersDone := make(chan struct{})
	go func() {
		primaryDutyWorkers.Wait()
		close(workersDone)
	}()
	select {
	case <-workersDone:
		return nil
	case <-ctx.Done():
		go func() {
			<-workersDone
			resumePrimaryDuties()
		}()
		return fmt.Errorf("primary duties did not stop before leadership handover deadline: %w", ctx.Err())
	}
}

func resumePrimaryDuties() {
	primaryDutyLifecycleMu.Lock()
	primaryDutyStopping = false
	primaryDutyLifecycleMu.Unlock()
}

func primaryDutyCanStart() bool {
	primaryDutyLifecycleMu.Lock()
	defer primaryDutyLifecycleMu.Unlock()
	return common.IsLeaderNode() && !primaryDutyStopping
}

func primaryDutyStoppingState() bool {
	primaryDutyLifecycleMu.Lock()
	defer primaryDutyLifecycleMu.Unlock()
	return primaryDutyStopping
}
