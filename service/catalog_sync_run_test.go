package service

import (
	"fmt"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupCatalogSyncRunTestDB(t *testing.T) {
	t.Helper()
	dsn := fmt.Sprintf("file:catalog_sync_run_%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(4)

	oldDB := model.DB
	oldLogDB := model.LOG_DB
	model.DB = db
	model.LOG_DB = db
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	t.Cleanup(func() {
		model.DB = oldDB
		model.LOG_DB = oldLogDB
		_ = sqlDB.Close()
	})

	require.NoError(t, db.AutoMigrate(
		&model.Option{},
		&model.SystemTask{},
		&model.SystemTaskLock{},
		&model.OfficialPricingSnapshot{},
		&model.OfficialModelPrice{},
		&model.ModelPricingOverride{},
	))
	require.NoError(t, model.EnsureCatalogFoundation())
}

func TestCatalogSyncRequestHashIgnoresCalibrate(t *testing.T) {
	full := CatalogSyncRequestHash(CatalogSyncModeFull, false)
	calibrate := CatalogSyncRequestHash(CatalogSyncModeFull, true)
	assert.Equal(t, full, calibrate, "calibrate collapsed into full activation")
	assert.Equal(t, full, CatalogSyncRequestHash("", false))
	assert.Equal(t, full, CatalogSyncRequestHash(CatalogSyncModeMetadataOnly, true))
}

func TestNormalizeCatalogWriteModeRejectsDeprecated(t *testing.T) {
	mode, err := NormalizeCatalogWriteMode(CatalogSyncModeFull)
	require.NoError(t, err)
	assert.Equal(t, CatalogSyncModeFull, mode)

	_, err = NormalizeCatalogWriteMode(CatalogSyncModeMetadataOnly)
	require.ErrorIs(t, err, ErrCatalogSyncInvalidMode)
	_, err = NormalizeCatalogWriteMode(CatalogSyncModePricingOnly)
	require.ErrorIs(t, err, ErrCatalogSyncInvalidMode)
	_, err = NormalizeCatalogWriteMode(CatalogSyncModeDryRun)
	require.ErrorIs(t, err, ErrCatalogSyncInvalidMode)
}

func TestEnqueueCatalogSync_IdempotentResumeAndMismatch(t *testing.T) {
	setupCatalogSyncRunTestDB(t)

	first, err := EnqueueCatalogSync(CatalogSyncRequest{
		Mode:        CatalogSyncModeFull,
		Trigger:     "test",
		RequestedBy: "alice",
		RunID:       "cr_idempotent_1",
	})
	require.NoError(t, err)
	require.True(t, first.Created)
	require.NotNil(t, first.Task)
	require.NotNil(t, first.Run)
	assert.Equal(t, model.SystemTaskTypeCatalogSync, first.Task.Type)
	assert.Equal(t, "alice", first.Run.RequestedBy)
	assert.Equal(t, CatalogSyncRequestHash(CatalogSyncModeFull, false), first.Run.RequestHash)

	// Identical retry resumes.
	second, err := EnqueueCatalogSync(CatalogSyncRequest{
		Mode:        CatalogSyncModeFull,
		Trigger:     "test-retry",
		RequestedBy: "alice",
		RunID:       "cr_idempotent_1",
	})
	require.NoError(t, err)
	assert.True(t, second.Resumed)
	assert.False(t, second.Created)
	assert.Equal(t, first.Task.TaskID, second.Task.TaskID)

	// Different request hash with same run_id is rejected.
	require.NoError(t, model.DB.Model(&model.CatalogSyncRun{}).
		Where("run_id = ?", "cr_idempotent_1").
		Update("request_hash", "different-hash-seed").Error)
	_, err = EnqueueCatalogSync(CatalogSyncRequest{
		Mode:        CatalogSyncModeFull,
		Trigger:     "test",
		RequestedBy: "alice",
		RunID:       "cr_idempotent_1",
	})
	require.ErrorIs(t, err, ErrCatalogSyncRunRequestMismatch)
}

func TestEnqueueCatalogSync_CoalesceSameHashOnly(t *testing.T) {
	setupCatalogSyncRunTestDB(t)

	first, err := EnqueueCatalogSync(CatalogSyncRequest{
		Mode:        CatalogSyncModeFull,
		Trigger:     "a",
		RequestedBy: "root",
	})
	require.NoError(t, err)
	require.True(t, first.Created)

	// Same hash coalesces to active task even with new run_id request.
	same, err := EnqueueCatalogSync(CatalogSyncRequest{
		Mode:        CatalogSyncModeFull,
		Trigger:     "b",
		RequestedBy: "root",
		RunID:       "cr_other",
	})
	require.NoError(t, err)
	assert.True(t, same.Resumed)
	assert.Equal(t, first.Task.TaskID, same.Task.TaskID)

	// While an active catalog_sync task exists, a second distinct active writer
	// cannot start. Same hash coalesces (covered above); seed a foreign active
	// task payload hash to prove the guard still rejects divergence.
	require.NoError(t, model.DB.Model(&model.SystemTask{}).
		Where("task_id = ?", first.Task.TaskID).
		Update("payload", `{"run_id":"cr_x","request_hash":"foreign-hash","mode":"full"}`).Error)
	_, err = EnqueueCatalogSync(CatalogSyncRequest{
		Mode:        CatalogSyncModeFull,
		Trigger:     "c",
		RequestedBy: "root",
		RunID:       "cr_other_hash",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "different request hash")
}

func TestEnqueueCatalogSync_InvalidModeCreatesNoTask(t *testing.T) {
	setupCatalogSyncRunTestDB(t)
	_, err := EnqueueCatalogSync(CatalogSyncRequest{Mode: CatalogSyncModeMetadataOnly})
	require.ErrorIs(t, err, ErrCatalogSyncInvalidMode)

	var count int64
	require.NoError(t, model.DB.Model(&model.SystemTask{}).Count(&count).Error)
	assert.Equal(t, int64(0), count)
}

func TestEnqueueCatalogSync_TerminalRunMissingTaskDoesNotRefetch(t *testing.T) {
	setupCatalogSyncRunTestDB(t)

	runID := "cr_terminal_missing_task"
	reqHash := CatalogSyncRequestHash(CatalogSyncModeFull, false)
	require.NoError(t, model.UpsertCatalogSyncRun(&model.CatalogSyncRun{
		RunID:       runID,
		RequestHash: reqHash,
		Mode:        CatalogSyncModeFull,
		Trigger:     "prior",
		RequestedBy: "alice",
		Status:      model.CatalogSyncRunStatusSucceeded,
	}))

	// No system task row for this run_id.
	var taskCount int64
	require.NoError(t, model.DB.Model(&model.SystemTask{}).Count(&taskCount).Error)
	assert.Equal(t, int64(0), taskCount)

	result, err := EnqueueCatalogSync(CatalogSyncRequest{
		Mode:        CatalogSyncModeFull,
		Trigger:     "retry-after-success",
		RequestedBy: "alice",
		RunID:       runID,
	})
	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotNil(t, result.Run)
	assert.False(t, result.Created)
	assert.False(t, result.Resumed)
	assert.Nil(t, result.Task)
	assert.Equal(t, model.CatalogSyncRunStatusSucceeded, result.Run.Status)
	assert.Equal(t, runID, result.Run.RunID)

	require.NoError(t, model.DB.Model(&model.SystemTask{}).Count(&taskCount).Error)
	assert.Equal(t, int64(0), taskCount, "terminal run must not create a new system task")

	// committed_publish_pending is also fail-closed (no publish-only resume yet).
	committedID := "cr_committed_missing_task"
	require.NoError(t, model.UpsertCatalogSyncRun(&model.CatalogSyncRun{
		RunID:       committedID,
		RequestHash: reqHash,
		Mode:        CatalogSyncModeFull,
		Trigger:     "prior",
		RequestedBy: "alice",
		Status:      model.CatalogSyncRunStatusCommittedPublishPending,
	}))
	committed, err := EnqueueCatalogSync(CatalogSyncRequest{
		Mode:  CatalogSyncModeFull,
		RunID: committedID,
	})
	require.NoError(t, err)
	assert.False(t, committed.Created)
	assert.Nil(t, committed.Task)
	assert.Equal(t, model.CatalogSyncRunStatusCommittedPublishPending, committed.Run.Status)

	require.NoError(t, model.DB.Model(&model.SystemTask{}).Count(&taskCount).Error)
	assert.Equal(t, int64(0), taskCount)

	// superseded is a hard terminal: never refetch or recreate task.
	supersededID := "cr_superseded_missing_task"
	require.NoError(t, model.UpsertCatalogSyncRun(&model.CatalogSyncRun{
		RunID:       supersededID,
		RequestHash: reqHash,
		Mode:        CatalogSyncModeFull,
		Trigger:     "prior",
		RequestedBy: "alice",
		Status:      model.CatalogSyncRunStatusSuperseded,
		ErrorDetails: "superseded: committed revision=1 snapshot=op_a; active revision=2 snapshot=op_b",
	}))
	superseded, err := EnqueueCatalogSync(CatalogSyncRequest{
		Mode:  CatalogSyncModeFull,
		RunID: supersededID,
	})
	require.NoError(t, err)
	assert.False(t, superseded.Created)
	assert.Nil(t, superseded.Task)
	assert.Equal(t, model.CatalogSyncRunStatusSuperseded, superseded.Run.Status)
	require.NoError(t, model.DB.Model(&model.SystemTask{}).Count(&taskCount).Error)
	assert.Equal(t, int64(0), taskCount)

	// Request hash mismatch still rejects even for terminal runs.
	require.NoError(t, model.DB.Model(&model.CatalogSyncRun{}).
		Where("run_id = ?", runID).
		Update("request_hash", "terminal-other-hash").Error)
	_, err = EnqueueCatalogSync(CatalogSyncRequest{
		Mode:  CatalogSyncModeFull,
		RunID: runID,
	})
	require.ErrorIs(t, err, ErrCatalogSyncRunRequestMismatch)

	// Non-terminal run with missing task may recreate the task.
	pendingID := "cr_pending_missing_task"
	require.NoError(t, model.UpsertCatalogSyncRun(&model.CatalogSyncRun{
		RunID:       pendingID,
		RequestHash: reqHash,
		Mode:        CatalogSyncModeFull,
		Trigger:     "prior",
		RequestedBy: "alice",
		Status:      model.CatalogSyncRunStatusPending,
	}))
	pending, err := EnqueueCatalogSync(CatalogSyncRequest{
		Mode:  CatalogSyncModeFull,
		RunID: pendingID,
	})
	require.NoError(t, err)
	require.NotNil(t, pending.Task)
	assert.True(t, pending.Created)
	assert.Equal(t, pendingID, pending.Run.RunID)
}


func TestDrainLegacyOfficialPricingSyncTasks(t *testing.T) {
	setupCatalogSyncRunTestDB(t)
	legacy, err := model.CreateSystemTask(model.SystemTaskTypeOfficialPricingSync, map[string]string{"mode": "full"}, nil)
	require.NoError(t, err)
	require.NoError(t, DrainLegacyOfficialPricingSyncTasks())

	reloaded, err := model.GetSystemTaskByTaskID(legacy.TaskID)
	require.NoError(t, err)
	require.NotNil(t, reloaded)
	assert.Equal(t, model.SystemTaskStatusFailed, reloaded.Status)
	assert.Nil(t, reloaded.ActiveKey)

	active, err := model.GetActiveSystemTask(model.SystemTaskTypeOfficialPricingSync)
	require.NoError(t, err)
	assert.Nil(t, active)
}
