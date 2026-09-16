package model

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormmysql "gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

type pricingCutoverNamedDialector struct {
	gorm.Dialector
	name string
}

func (d pricingCutoverNamedDialector) Name() string { return d.name }

func openPricingCutoverTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:pricing_cutover_%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.Exec("PRAGMA busy_timeout = 5000").Error)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(8)

	oldDB, oldLogDB := DB, LOG_DB
	DB, LOG_DB = db, db
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	t.Cleanup(func() {
		DB, LOG_DB = oldDB, oldLogDB
		_ = sqlDB.Close()
	})
	return db
}

func TestPricingCutoverRollbackSnapshotJSONDatabaseType(t *testing.T) {
	tests := []struct {
		name      string
		dialector gorm.Dialector
		want      string
	}{
		{name: "postgres", dialector: postgres.Open(""), want: "text"},
		{name: "mysql", dialector: gormmysql.Open(""), want: "longtext"},
		{name: "sqlite", dialector: sqlite.Open(""), want: "text"},
		{
			name: "unknown dialect fallback",
			dialector: pricingCutoverNamedDialector{
				Dialector: sqlite.Open(""),
				name:      "unknown",
			},
			want: "text",
		},
	}

	payload := PricingCutoverRollbackSnapshotJSON("")
	assert.Equal(t, "text", payload.GormDataType())
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			db := &gorm.DB{Config: &gorm.Config{Dialector: test.dialector}}
			assert.Equal(t, test.want, payload.GormDBDataType(db, nil))
		})
	}
}

func TestAppliedPricingManifestRollbackSnapshotJSONRoundTrip(t *testing.T) {
	snapshot := PricingCutoverRollbackSnapshot{
		PricingRevision:    42,
		OfficialSnapshotID: "snapshot-42",
		DeletedAliasKeys:   []string{"legacy-alias"},
		MaterializedModels: []string{"priced-model"},
		PointerProvenance:  "runtime_state:42:snapshot-42",
	}
	raw, err := MarshalRollbackSnapshot(snapshot)
	require.NoError(t, err)

	manifest := AppliedPricingManifest{
		RollbackSnapshotJSON: PricingCutoverRollbackSnapshotJSON(raw),
	}
	encoded, err := common.Marshal(manifest)
	require.NoError(t, err)
	assert.Contains(t, string(encoded), `"rollback_snapshot_json":"{\"pricing_revision\":42`)

	var decodedManifest AppliedPricingManifest
	require.NoError(t, common.Unmarshal(encoded, &decodedManifest))
	assert.Equal(t, manifest.RollbackSnapshotJSON, decodedManifest.RollbackSnapshotJSON)

	decodedSnapshot, err := UnmarshalRollbackSnapshot(string(decodedManifest.RollbackSnapshotJSON))
	require.NoError(t, err)
	assert.Equal(t, snapshot, decodedSnapshot)
}

func preparePricingCutoverApply(t *testing.T) *gorm.DB {
	t.Helper()
	db := openPricingCutoverTestDB(t)
	require.NoError(t, db.AutoMigrate(
		&Option{},
		&Ability{},
		&Task{},
		&SystemTaskLock{},
		&OfficialPricingSnapshot{},
		&OfficialModelPrice{},
		&ModelPricingOverride{},
	))
	require.NoError(t, EnsureCatalogFoundation())
	require.NoError(t, EnsurePricingCutoverApplySchema())
	return db
}

func TestPricingCutoverApplySchemaIdempotentAndSeparated(t *testing.T) {
	db := openPricingCutoverTestDB(t)
	require.NoError(t, db.AutoMigrate(
		&Option{},
		&Ability{},
		&OfficialPricingSnapshot{},
		&OfficialModelPrice{},
		&ModelPricingOverride{},
	))
	require.NoError(t, EnsureCatalogFoundation())

	// Foundation preflight must succeed without apply-only tables.
	require.NoError(t, RequireCatalogFoundationSchema())
	require.Error(t, RequirePricingCutoverApplySchema())

	require.NoError(t, EnsurePricingCutoverApplySchema())
	require.NoError(t, EnsurePricingCutoverApplySchema()) // idempotent
	require.NoError(t, RequirePricingCutoverApplySchema())
	require.NoError(t, RequireCatalogFoundationSchema())

	assert.True(t, db.Migrator().HasTable(&PricingMaintenanceLease{}))
	assert.True(t, db.Migrator().HasTable(&AppliedPricingManifest{}))
	assert.True(t, db.Migrator().HasTable(&PricingUsageFence{}))
	// Apply tables are not foundation models.
	for _, m := range CatalogFoundationModels() {
		_, isLease := m.(*PricingMaintenanceLease)
		_, isApplied := m.(*AppliedPricingManifest)
		assert.False(t, isLease || isApplied)
	}
}

func TestMaintenanceLeaseAcquireContentionExpiryToken(t *testing.T) {
	preparePricingCutoverApply(t)

	first, err := AcquirePricingMaintenanceLease("owner-a", PricingMaintenancePurposeCutover, "t1", 60)
	require.NoError(t, err)
	require.NotEmpty(t, first.LeaseToken)

	_, err = AcquirePricingMaintenanceLease("owner-b", PricingMaintenancePurposeLocalPricing, "t2", 60)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrPricingMaintenanceLeaseHeld))

	held, err := LeaseStillHeld("owner-a", first.LeaseToken)
	require.NoError(t, err)
	assert.True(t, held)

	renewed, err := RenewPricingMaintenanceLease("owner-a", first.LeaseToken, 120)
	require.NoError(t, err)
	assert.Equal(t, first.LeaseToken, renewed.LeaseToken)
	assert.Greater(t, renewed.LockedUntil, first.LockedUntil)

	_, err = RenewPricingMaintenanceLease("owner-a", "bad-token", 60)
	assert.ErrorIs(t, err, ErrPricingMaintenanceLeaseTokenMismatch)
	assert.ErrorIs(t, ReleasePricingMaintenanceLease("owner-a", "bad-token"), ErrPricingMaintenanceLeaseTokenMismatch)

	require.NoError(t, ReleasePricingMaintenanceLease("owner-a", first.LeaseToken))
	held, err = LeaseStillHeld("owner-a", first.LeaseToken)
	require.NoError(t, err)
	assert.False(t, held)

	// Expired lease can be taken by another owner.
	expired, err := AcquirePricingMaintenanceLease("owner-a", PricingMaintenancePurposeCutover, "exp", 2)
	require.NoError(t, err)
	require.NoError(t, DB.Model(&PricingMaintenanceLease{}).
		Where("id = ?", PricingMaintenanceLeaseSingletonID).
		Update("locked_until", common.GetTimestamp()-1).Error)
	taken, err := AcquirePricingMaintenanceLease("owner-b", PricingMaintenancePurposeLocalPricing, "after-exp", 60)
	require.NoError(t, err)
	assert.Equal(t, "owner-b", taken.Owner)
	assert.NotEqual(t, expired.LeaseToken, taken.LeaseToken)
	require.NoError(t, ReleasePricingMaintenanceLease("owner-b", taken.LeaseToken))

	// catalog_sync system task lock blocks cutover acquire.
	now := common.GetTimestamp()
	require.NoError(t, DB.Create(&SystemTaskLock{
		Type:        SystemTaskTypeCatalogSync,
		TaskID:      "cr_lock",
		LockedBy:    "runner",
		LockedUntil: now + 300,
		UpdatedAt:   now,
	}).Error)
	_, err = AcquirePricingMaintenanceLease("owner-c", PricingMaintenancePurposeCutover, "blocked", 60)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrPricingMaintenanceLeaseHeld))
	require.NoError(t, DB.Where("type = ?", SystemTaskTypeCatalogSync).Delete(&SystemTaskLock{}).Error)

	// Conflict checker surfaces held lease.
	live, err := AcquirePricingMaintenanceLease("owner-d", PricingMaintenancePurposeCutover, "chk", 60)
	require.NoError(t, err)
	require.Error(t, CheckPricingMaintenanceAvailability(PricingMaintenancePurposeLocalPricing))
	require.NoError(t, ReleasePricingMaintenanceLease("owner-d", live.LeaseToken))
	require.NoError(t, CheckPricingMaintenanceAvailability(PricingMaintenancePurposeLocalPricing))
}

func TestMaintenanceLeaseConcurrentAcquire(t *testing.T) {
	preparePricingCutoverApply(t)

	const workers = 8
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(i int) {
			defer wg.Done()
			_, err := AcquirePricingMaintenanceLease(fmt.Sprintf("w-%d", i), PricingMaintenancePurposeCutover, "race", 30)
			if err == nil {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	assert.Equal(t, 1, wins)
}

func TestSelectionHashDeterministic(t *testing.T) {
	a := SelectionHashFromIDs([]string{"b", "a", "c"}, map[string]string{"z": "1", "y": "2"})
	b := SelectionHashFromIDs([]string{"c", "a", "b"}, map[string]string{"y": "2", "z": "1"})
	c := SelectionHashFromIDs([]string{"a", "b"}, map[string]string{"y": "2", "z": "1"})
	assert.Equal(t, a, b)
	assert.NotEqual(t, a, c)
	assert.Len(t, a, 64)
}

func TestBulkCutoverWriteNoPerRowRevisionBumpAndRollback(t *testing.T) {
	preparePricingCutoverApply(t)

	complete, err := NormalizeCompleteModelPricingConfig(ModelPricingConfig{
		Mode:  ModelPricingModePerToken,
		Ratio: floatPtr(1.5),
	})
	require.NoError(t, err)

	before, err := GetPricingRuntimeRevision()
	require.NoError(t, err)

	err = DB.Transaction(func(tx *gorm.DB) error {
		if _, err := WriteLocalCompletePriceForCutoverTx(tx, LocalPriceWriteOptions{
			CanonicalModelID: "cutover-a",
			Config:           complete,
			Actor:            "tester",
		}, before+1); err != nil {
			return err
		}
		next, err := NormalizeCompleteModelPricingConfig(ModelPricingConfig{
			Mode:  ModelPricingModePerToken,
			Ratio: floatPtr(2.5),
		})
		if err != nil {
			return err
		}
		if _, err := WriteLocalCompletePriceForCutoverTx(tx, LocalPriceWriteOptions{
			CanonicalModelID: "cutover-b",
			Config:           next,
			Actor:            "tester",
		}, before+1); err != nil {
			return err
		}
		// Single CAS bump owned by caller.
		_, err = BumpPricingRuntimeRevisionTx(tx)
		return err
	})
	require.NoError(t, err)

	after, err := GetPricingRuntimeRevision()
	require.NoError(t, err)
	assert.Equal(t, before+1, after)

	var audits int64
	require.NoError(t, DB.Model(&ModelPricingRevision{}).Count(&audits).Error)
	assert.Equal(t, int64(2), audits)

	// Tx rollback leaves no rows / no bump.
	before2, err := GetPricingRuntimeRevision()
	require.NoError(t, err)
	err = DB.Transaction(func(tx *gorm.DB) error {
		if _, err := WriteLocalCompletePriceForCutoverTx(tx, LocalPriceWriteOptions{
			CanonicalModelID: "cutover-rollback",
			Config:           complete,
			Actor:            "tester",
		}, before2+1); err != nil {
			return err
		}
		return fmt.Errorf("force rollback")
	})
	require.Error(t, err)
	var count int64
	require.NoError(t, DB.Model(&ModelPricingOverride{}).Where("model_name = ?", "cutover-rollback").Count(&count).Error)
	assert.Equal(t, int64(0), count)
	after2, err := GetPricingRuntimeRevision()
	require.NoError(t, err)
	assert.Equal(t, before2, after2)
}

func TestTaskBillingContextCaptureAndSnapshotRoundtrip(t *testing.T) {
	preparePricingCutoverApply(t)

	task := &Task{
		TaskID:     "task_cutover_1",
		Platform:   "test",
		Status:     TaskStatusInProgress,
		SubmitTime: time.Now().Unix(),
		PrivateData: TaskPrivateData{
			BillingContext: &TaskBillingContext{
				ModelPrice:      1.2,
				OriginModelName: "alias-model",
			},
		},
	}
	require.NoError(t, task.Insert())

	config, err := NormalizeCompleteModelPricingConfig(ModelPricingConfig{Mode: ModelPricingModePerRequest, Price: floatPtr(1.2)})
	require.NoError(t, err)
	configPayload, err := common.Marshal(config)
	require.NoError(t, err)
	configHash, err := ModelPricingConfigHash(config)
	require.NoError(t, err)
	policyJSON, policyHash, err := MarshalBillingModifierPolicyDocument(BillingModifierPolicyDocument{SchemaVersion: BillingModifierPolicySchemaV1})
	require.NoError(t, err)
	capture := PricingCutoverTaskCapture{
		TaskRowID: task.ID, TaskID: task.TaskID, ModelName: "alias-model",
		RequestedModelID: "alias-model", OriginModelName: "alias-model",
		CanonicalModelID: "canonical-model", Authority: "local",
		ConfigJSON: string(configPayload), ConfigHash: configHash,
		PolicyKey: BillingModifierPolicyKeyDefault, PolicyJSON: policyJSON, PolicyHash: policyHash,
		PricingRevision: 42, GenerationInputsHash: "generation-inputs-42", ManifestHash: "manifest-42",
	}
	require.NoError(t, DB.Transaction(func(tx *gorm.DB) error {
		return ApplyTaskSettlementCaptureTx(tx, capture)
	}))

	var reloaded Task
	require.NoError(t, DB.First(&reloaded, task.ID).Error)
	require.NotNil(t, reloaded.PrivateData.BillingContext)
	assert.Equal(t, "alias-model", reloaded.PrivateData.BillingContext.RequestedModelID)
	assert.Equal(t, "canonical-model", reloaded.PrivateData.BillingContext.CanonicalModelID)
	assert.Equal(t, "local", reloaded.PrivateData.BillingContext.Authority)
	assert.Equal(t, string(configPayload), reloaded.PrivateData.BillingContext.ConfigJSON)
	assert.Equal(t, configHash, reloaded.PrivateData.BillingContext.ConfigHash)
	assert.Equal(t, policyJSON, reloaded.PrivateData.BillingContext.PolicyJSON)
	assert.Equal(t, policyHash, reloaded.PrivateData.BillingContext.PolicyHash)
	assert.Equal(t, int64(42), reloaded.PrivateData.BillingContext.Revision)
	assert.Equal(t, configHash, reloaded.PrivateData.BillingContext.CapturedConfigHash)
	assert.Equal(t, policyHash, reloaded.PrivateData.BillingContext.CapturedPolicyHash)
	assert.Equal(t, int64(42), reloaded.PrivateData.BillingContext.CapturedPricingRevision)
	assert.Equal(t, "alias-model", reloaded.PrivateData.BillingContext.OriginModelName)

	snap := PricingCutoverRollbackSnapshot{
		PricingRevision:    42,
		OfficialSnapshotID: "op_snap",
		Overrides: []ModelPricingOverride{
			{ModelName: "m2", PricingConfig: `{"mode":"per_token"}`, ConfigHash: "h2"},
			{ModelName: "m1", PricingConfig: `{"mode":"per_token"}`, ConfigHash: "h1"},
		},
		Policies: []BillingModifierPolicy{
			{PolicyKey: "default", PolicyJSON: `{}`, PolicyHash: "p"},
		},
		TaskCaptures:       []PricingCutoverTaskCapture{capture},
		DeletedAliasKeys:   []string{"old-alias"},
		MaterializedModels: []string{"m1", "m2"},
		PointerProvenance:  "active=op_snap",
	}
	raw, err := MarshalRollbackSnapshot(snap)
	require.NoError(t, err)
	raw2, err := MarshalRollbackSnapshot(snap)
	require.NoError(t, err)
	assert.Equal(t, raw, raw2)

	back, err := UnmarshalRollbackSnapshot(raw)
	require.NoError(t, err)
	assert.Equal(t, snap.PricingRevision, back.PricingRevision)
	assert.Equal(t, snap.OfficialSnapshotID, back.OfficialSnapshotID)
	assert.Equal(t, snap.PointerProvenance, back.PointerProvenance)
	require.Len(t, back.TaskCaptures, 1)
	assert.Equal(t, "canonical-model", back.TaskCaptures[0].CanonicalModelID)
}

func TestAppliedPricingManifestUniqueness(t *testing.T) {
	preparePricingCutoverApply(t)

	row := AppliedPricingManifest{
		ManifestHash:    "mh-1",
		SelectionHash:   "sh-1",
		SchemaVersion:   1,
		BackupReference: "backup/ref-001",
		Status:          AppliedPricingManifestStatusPrepared,
		Actor:           "tester",
	}
	require.NoError(t, DB.Create(&row).Error)

	dup := row
	dup.ID = 0
	err := DB.Create(&dup).Error
	require.Error(t, err)

	got, err := GetAppliedPricingManifestByHash("mh-1")
	require.NoError(t, err)
	assert.Equal(t, "sh-1", got.SelectionHash)
	assert.Equal(t, AppliedPricingManifestStatusPrepared, got.Status)

	_, err = GetAppliedPricingManifestByHash("missing")
	assert.ErrorIs(t, err, ErrPricingCutoverNotFound)

	require.NoError(t, MarkAppliedPricingManifestPublishResult("mh-1", false, "publish pending"))
	got, err = GetAppliedPricingManifestByHash("mh-1")
	require.NoError(t, err)
	assert.Equal(t, AppliedPricingManifestStatusCommittedPublishPending, got.Status)

	pending, err := ListCommittedPublishPendingAppliedManifests(10)
	require.NoError(t, err)
	require.Len(t, pending, 1)

	require.NoError(t, MarkAppliedPricingManifestPublishResult("mh-1", true, ""))
	got, err = GetAppliedPricingManifestByHash("mh-1")
	require.NoError(t, err)
	assert.Equal(t, AppliedPricingManifestStatusSucceeded, got.Status)
	require.NoError(t, DB.Model(&AppliedPricingManifest{}).Where("manifest_hash = ?", "mh-1").
		Update("status", AppliedPricingManifestStatusRolledBack).Error)
	require.NoError(t, MarkAppliedPricingManifestPublishResult("mh-1", false, "rollback publish pending"))
	got, err = GetAppliedPricingManifestByHash("mh-1")
	require.NoError(t, err)
	assert.Equal(t, AppliedPricingManifestStatusRollbackPublishPending, got.Status)
	pending, err = ListCommittedPublishPendingAppliedManifests(10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.Equal(t, AppliedPricingManifestStatusRollbackPublishPending, pending[0].Status)
	require.NoError(t, MarkAppliedPricingManifestPublishResult("mh-1", true, ""))
	got, err = GetAppliedPricingManifestByHash("mh-1")
	require.NoError(t, err)
	assert.Equal(t, AppliedPricingManifestStatusRolledBack, got.Status)
}

func TestPricingUsageFenceRejectsMutationBeforeWrite(t *testing.T) {
	preparePricingCutoverApply(t)
	fence, err := AcquirePricingUsageFence("cutover-test", 7, 60)
	require.NoError(t, err)

	mutated := false
	err = RunPricingUsageMutation(DB, "test quota mutation", func(tx *gorm.DB) error {
		mutated = true
		return tx.Create(&Option{Key: "fenced-mutation", Value: "unexpected"}).Error
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrPricingUsageMaintenance)
	var typed *PricingMaintenanceError
	assert.ErrorAs(t, err, &typed)
	assert.False(t, mutated)

	var count int64
	require.NoError(t, DB.Model(&Option{}).Where("key = ?", "fenced-mutation").Count(&count).Error)
	assert.Zero(t, count)
	require.NoError(t, ReleasePricingUsageFence(fence.Owner, fence.Token))
}

func TestPricingUsageFenceExpiryRecoveryAndTokenSafeRelease(t *testing.T) {
	preparePricingCutoverApply(t)
	first, err := AcquirePricingUsageFence("cutover-a", 10, 60)
	require.NoError(t, err)

	_, err = AcquirePricingUsageFence("cutover-b", 10, 60)
	assert.ErrorIs(t, err, ErrPricingUsageFenceHeld)
	require.NoError(t, DB.Model(&PricingUsageFence{}).
		Where("id = ?", PricingUsageFenceSingletonID).
		Update("expires_at", common.GetTimestamp()-1).Error)

	second, err := AcquirePricingUsageFence("cutover-b", 11, 60)
	require.NoError(t, err)
	assert.NotEqual(t, first.Token, second.Token)
	assert.Equal(t, int64(11), second.Revision)
	assert.ErrorIs(t, ReleasePricingUsageFence(first.Owner, first.Token), ErrPricingUsageFenceToken)

	var stored PricingUsageFence
	require.NoError(t, DB.First(&stored, PricingUsageFenceSingletonID).Error)
	assert.Equal(t, second.Owner, stored.Owner)
	assert.Equal(t, second.Token, stored.Token)
	assert.Equal(t, PricingUsageFenceStatusActive, stored.Status)
	require.NoError(t, ReleasePricingUsageFence(second.Owner, second.Token))
}

func TestPricingUsageFenceRenewAndSharedPoolIdentity(t *testing.T) {
	preparePricingCutoverApply(t)
	assert.True(t, SamePrimaryLogDatabase())

	fence, err := AcquirePricingUsageFence("cutover-renew", 12, 2)
	require.NoError(t, err)
	renewed, err := RenewPricingUsageFence(fence.Owner, fence.Token, 120)
	require.NoError(t, err)
	assert.Greater(t, renewed.ExpiresAt, fence.ExpiresAt)
	_, err = RenewPricingUsageFence(fence.Owner, "wrong-token", 120)
	assert.ErrorIs(t, err, ErrPricingUsageFenceToken)
	require.NoError(t, ReleasePricingUsageFence(fence.Owner, fence.Token))

	other, err := gorm.Open(sqlite.Open("file:pricing_cutover_other?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	otherSQL, err := other.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = otherSQL.Close() })
	LOG_DB = other
	assert.False(t, SamePrimaryLogDatabase())
}

func TestPricingMaintenanceLeaseBlocksEffectivePricingWriters(t *testing.T) {
	preparePricingCutoverApply(t)
	lease, err := AcquirePricingMaintenanceLease("cutover-owner", PricingMaintenancePurposeCutover, "writer gate test", 60)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ReleasePricingMaintenanceLease(lease.Owner, lease.LeaseToken) })

	config, err := NormalizeCompleteModelPricingConfig(ModelPricingConfig{Mode: ModelPricingModePerToken, Ratio: floatPtr(1)})
	require.NoError(t, err)
	tests := []struct {
		name string
		run  func(*gorm.DB) error
	}{
		{
			name: "local override write",
			run: func(tx *gorm.DB) error {
				_, err := WriteLocalCompletePriceTx(tx, LocalPriceWriteOptions{CanonicalModelID: "lease-blocked", Config: config, Actor: "test"})
				return err
			},
		},
		{
			name: "local override delete",
			run: func(tx *gorm.DB) error {
				_, err := DeleteLocalCompletePriceTx(tx, "lease-blocked", "test", "", 0)
				return err
			},
		},
		{
			name: "bulk override delete",
			run: func(tx *gorm.DB) error {
				_, err := DeleteModelPricingOverridesTx(tx, []string{"lease-blocked"})
				return err
			},
		},
		{
			name: "modifier policy seed",
			run:  EnsureDefaultBillingModifierPolicyTemplateTx,
		},
		{
			name: "catalog activation",
			run: func(tx *gorm.DB) error {
				_, err := ActivateCatalogGenerationTx(tx, CatalogActivationInput{
					SnapshotID: "lease-blocked-snapshot",
					Prices:     []OfficialModelPrice{{ModelName: "lease-blocked"}},
				})
				return err
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := DB.Transaction(test.run)
			assert.ErrorIs(t, err, ErrPricingMaintenanceLeaseHeld)
		})
	}
}

func TestPricingUsageFencePreE3NoOpAndSchemaFailClosed(t *testing.T) {
	db := openPricingCutoverTestDB(t)
	require.NoError(t, db.AutoMigrate(&Option{}))
	assert.False(t, PricingUsageFenceSchemaExists(db))

	mutated := false
	require.NoError(t, RunPricingUsageMutation(db, "pre-e3", func(tx *gorm.DB) error {
		mutated = true
		return tx.Create(&Option{Key: "pre-e3-ok", Value: "1"}).Error
	}))
	assert.True(t, mutated)

	require.NoError(t, EnsurePricingCutoverApplySchema())
	assert.True(t, PricingUsageFenceSchemaExists(db))
	fence, err := AcquirePricingUsageFence("pre-e3-owner", 1, 30)
	require.NoError(t, err)
	mutated = false
	err = RunPricingUsageMutation(db, "post-e3", func(tx *gorm.DB) error {
		mutated = true
		return tx.Create(&Option{Key: "post-e3-blocked", Value: "1"}).Error
	})
	require.ErrorIs(t, err, ErrPricingUsageMaintenance)
	assert.False(t, mutated)
	require.NoError(t, ReleasePricingUsageFence(fence.Owner, fence.Token))
}

func TestPricingUsageFenceConcurrentWritersSeeActiveFence(t *testing.T) {
	preparePricingCutoverApply(t)
	fence, err := AcquirePricingUsageFence("race-owner", 3, 60)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ReleasePricingUsageFence(fence.Owner, fence.Token) })

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs <- RunPricingUsageMutation(DB, fmt.Sprintf("race-%d", i), func(tx *gorm.DB) error {
				return tx.Create(&Option{Key: fmt.Sprintf("race-key-%d", i), Value: "x"}).Error
			})
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.ErrorIs(t, err, ErrPricingUsageMaintenance)
	}
	var count int64
	require.NoError(t, DB.Model(&Option{}).Where("key LIKE ?", "race-key-%").Count(&count).Error)
	assert.Zero(t, count)
}
