package model

import (
	"errors"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"

	"github.com/bytedance/gopkg/util/gopool"
	"gorm.io/gorm"
)

const (
	BatchUpdateTypeUserQuota = iota
	BatchUpdateTypeTokenQuota
	BatchUpdateTypeUsedQuota
	BatchUpdateTypeChannelUsedQuota
	BatchUpdateTypeRequestCount
	BatchUpdateTypeCount // if you add a new type, you need to add a new map and a new lock
)

var batchUpdateStores []map[int]int
var batchUpdateLocks []sync.Mutex
var batchUpdateRunLock sync.Mutex

func init() {
	for i := 0; i < BatchUpdateTypeCount; i++ {
		batchUpdateStores = append(batchUpdateStores, make(map[int]int))
		batchUpdateLocks = append(batchUpdateLocks, sync.Mutex{})
	}
}

func InitBatchUpdater() {
	gopool.Go(func() {
		for {
			select {
			case <-time.After(time.Duration(common.BatchUpdateInterval) * time.Second):
				if err := FlushBatchUpdates(); err != nil {
					common.SysLog("failed to flush batch updates: " + err.Error())
				}
			case <-common.ShutdownSignal():
				return
			}
		}
	})
}

func addNewRecord(type_ int, id int, value int) {
	batchUpdateLocks[type_].Lock()
	defer batchUpdateLocks[type_].Unlock()
	if _, ok := batchUpdateStores[type_][id]; !ok {
		batchUpdateStores[type_][id] = value
	} else {
		batchUpdateStores[type_][id] += value
	}
}

// FlushBatchUpdates persists all pending in-process accounting deltas. Failed
// individual deltas are put back into the pending stores so a later flush can
// retry them without repeating successful writes.
func FlushBatchUpdates() error {
	batchUpdateRunLock.Lock()
	defer batchUpdateRunLock.Unlock()
	return flushBatchUpdatesLocked()
}

func flushBatchUpdatesLocked() error {
	// check if there's any data to update
	hasData := false
	for i := 0; i < BatchUpdateTypeCount; i++ {
		batchUpdateLocks[i].Lock()
		if len(batchUpdateStores[i]) > 0 {
			hasData = true
			batchUpdateLocks[i].Unlock()
			break
		}
		batchUpdateLocks[i].Unlock()
	}

	if !hasData {
		return nil
	}

	common.SysLog("batch update started")
	stores := make([]map[int]int, BatchUpdateTypeCount)
	for i := 0; i < BatchUpdateTypeCount; i++ {
		batchUpdateLocks[i].Lock()
		stores[i] = batchUpdateStores[i]
		batchUpdateStores[i] = make(map[int]int)
		batchUpdateLocks[i].Unlock()
	}

	var flushErr error
	for i, store := range stores {
		if i == BatchUpdateTypeUserQuota || i == BatchUpdateTypeUsedQuota || i == BatchUpdateTypeRequestCount {
			continue
		}
		for key, value := range store {
			var err error
			switch i {
			case BatchUpdateTypeTokenQuota:
				err = increaseTokenQuota(key, value)
			case BatchUpdateTypeChannelUsedQuota:
				err = updateChannelUsedQuota(key, value)
			}
			if err != nil {
				flushErr = errors.Join(flushErr, err)
				addNewRecord(i, key, value)
			}
		}
	}

	userQuotaStore := stores[BatchUpdateTypeUserQuota]
	usedQuotaStore := stores[BatchUpdateTypeUsedQuota]
	requestCountStore := stores[BatchUpdateTypeRequestCount]

	userIDs := make(map[int]struct{}, len(userQuotaStore)+len(usedQuotaStore)+len(requestCountStore))
	for key := range userQuotaStore {
		userIDs[key] = struct{}{}
	}
	for key := range usedQuotaStore {
		userIDs[key] = struct{}{}
	}
	for key := range requestCountStore {
		userIDs[key] = struct{}{}
	}
	for key := range userIDs {
		if err := updateUserQuotaUsedQuotaAndRequestCount(key, userQuotaStore[key], usedQuotaStore[key], requestCountStore[key]); err != nil {
			flushErr = errors.Join(flushErr, err)
			if userQuotaStore[key] != 0 {
				addNewRecord(BatchUpdateTypeUserQuota, key, userQuotaStore[key])
			}
			if usedQuotaStore[key] != 0 {
				addNewRecord(BatchUpdateTypeUsedQuota, key, usedQuotaStore[key])
			}
			if requestCountStore[key] != 0 {
				addNewRecord(BatchUpdateTypeRequestCount, key, requestCountStore[key])
			}
		}
	}
	common.SysLog("batch update finished")
	return flushErr
}

func RecordExist(err error) (bool, error) {
	if err == nil {
		return true, nil
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	return false, err
}

func shouldUpdateRedis(fromDB bool, err error) bool {
	return common.RedisEnabled && fromDB && err == nil
}
