package model

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/pricingruntime"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupRegistrySuppressionTestDB(t *testing.T) {
	t.Helper()
	dsn := fmt.Sprintf("file:registry_suppress_%s?mode=memory&cache=shared&_pragma=busy_timeout(5000)", strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.Exec("PRAGMA busy_timeout = 5000").Error)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(8)

	oldDB := DB
	oldLogDB := LOG_DB
	DB = db
	LOG_DB = db
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	previousStore := pricingruntime.Global.SnapshotForTest()
	pricingruntime.Global.ClearForTest()
	t.Cleanup(func() {
		DB = oldDB
		LOG_DB = oldLogDB
		registryAuthorityLockHook = nil
		pricingruntime.Global.RestoreForTest(previousStore)
		_ = sqlDB.Close()
	})

	require.NoError(t, db.AutoMigrate(
		&Option{},
		&OfficialModelPrice{},
		&OfficialPricingSnapshot{},
		&Model{},
		&ModelPricingOverride{},
		&CatalogSourceState{},
		&CatalogSyncRun{},
		&CatalogModelAlias{},
		&ModelRegistrySuppression{},
		&PricingRuntimeState{},
		&Ability{},
		&Channel{},
		&Vendor{},
	))
	require.NoError(t, EnsureCatalogFoundation())
}

func seedOfficialPrice(t *testing.T, snapshotID, modelName, hash string, revision int64) {
	t.Helper()
	if snapshotID != "" {
		require.NoError(t, DB.Where("snapshot_id = ?", snapshotID).FirstOrCreate(&OfficialPricingSnapshot{
			SnapshotID: snapshotID,
			Status:     OfficialPricingSnapshotStatusSucceeded,
		}, OfficialPricingSnapshot{
			SnapshotID: snapshotID,
			Status:     OfficialPricingSnapshotStatusSucceeded,
		}).Error)
		require.NoError(t, DB.Model(&PricingRuntimeState{}).Where("id = ?", PricingRuntimeStateSingletonID).Updates(map[string]any{
			"active_official_snapshot_id": snapshotID,
			"revision":                    revision,
		}).Error)
	}
	require.NoError(t, DB.Create(&OfficialModelPrice{
		SnapshotID:      snapshotID,
		Provider:        "openai",
		ModelName:       modelName,
		ModelRatio:      1,
		CompletionRatio: 2,
		Active:          true,
		Lifecycle:       OfficialPriceLifecycleFresh,
		ContentHash:     hash,
	}).Error)
}

func TestDeleteOfficialRegistryWritesSuppressionAndSkipsRecreate(t *testing.T) {
	setupRegistrySuppressionTestDB(t)
	seedOfficialPrice(t, "op_sup_1", "gpt-suppress-me", "hash-gpt-suppress", 3)

	m := &Model{ModelName: "gpt-suppress-me", Status: 0, Description: "local note", Icon: "X"}
	require.NoError(t, m.Insert())

	require.NoError(t, DB.Create(&Channel{Id: 1, Name: "ch", Type: 1, Status: 1}).Error)
	require.NoError(t, DB.Create(&Ability{Group: "default", Model: "gpt-suppress-me", ChannelId: 1, Enabled: true}).Error)

	var suppressed bool
	require.NoError(t, DB.Transaction(func(tx *gorm.DB) error {
		var item Model
		require.NoError(t, tx.First(&item, m.Id).Error)
		var err error
		suppressed, err = DeleteModelRegistryWithOptionalSuppression(tx, &item, "root", "admin_delete")
		return err
	}))
	assert.True(t, suppressed)

	var count int64
	require.NoError(t, DB.Model(&Model{}).Where("model_name = ?", "gpt-suppress-me").Count(&count).Error)
	assert.Equal(t, int64(0), count)

	sup, err := GetActiveModelRegistrySuppression("gpt-suppress-me")
	require.NoError(t, err)
	assert.Equal(t, "gpt-suppress-me", sup.CanonicalModelID)
	assert.Equal(t, ModelRegistrySuppressionStatusActive, sup.Status)
	assert.Equal(t, "root", sup.Actor)
	assert.Equal(t, "admin_delete", sup.Reason)
	assert.Equal(t, "op_sup_1", sup.SourceSnapshotID)
	assert.Equal(t, "hash-gpt-suppress", sup.SourceCandidateHash)
	assert.Equal(t, int64(3), sup.SourceRevision)
	assert.Empty(t, sup.RestoredBy)
	assert.Equal(t, int64(0), sup.RestoredAt)

	require.NoError(t, DB.Model(&OfficialModelPrice{}).Where("model_name = ? AND active = ?", "gpt-suppress-me", true).Count(&count).Error)
	assert.Equal(t, int64(1), count)
	require.NoError(t, DB.Model(&Ability{}).Where("model = ?", "gpt-suppress-me").Count(&count).Error)
	assert.Equal(t, int64(1), count)

	// Pricing revision must not move for metadata-only suppress.
	state, err := GetPricingRuntimeState()
	require.NoError(t, err)
	assert.Equal(t, int64(3), state.Revision)

	n, names, err := CreateMissingRegistryDrafts([]OfficialModelPrice{{
		ModelName: "gpt-suppress-me",
		Active:    true,
	}})
	require.NoError(t, err)
	assert.Equal(t, 0, n)
	assert.Empty(t, names)
	require.NoError(t, DB.Model(&Model{}).Where("model_name = ?", "gpt-suppress-me").Count(&count).Error)
	assert.Equal(t, int64(0), count)
}

func TestDeleteLocalOnlyRegistryDoesNotSuppress(t *testing.T) {
	setupRegistrySuppressionTestDB(t)

	m := &Model{ModelName: "local-only-custom", Status: 1, Description: "mine"}
	require.NoError(t, m.Insert())

	var suppressed bool
	require.NoError(t, DB.Transaction(func(tx *gorm.DB) error {
		var item Model
		require.NoError(t, tx.First(&item, m.Id).Error)
		var err error
		suppressed, err = DeleteModelRegistryWithOptionalSuppression(tx, &item, "admin", "admin_delete")
		return err
	}))
	assert.False(t, suppressed)

	var count int64
	require.NoError(t, DB.Model(&ModelRegistrySuppression{}).Count(&count).Error)
	assert.Equal(t, int64(0), count)
	require.NoError(t, DB.Model(&Model{}).Where("model_name = ?", "local-only-custom").Count(&count).Error)
	assert.Equal(t, int64(0), count)
}

func TestRestoreSuppressionCreatesFreshDraftOnly(t *testing.T) {
	setupRegistrySuppressionTestDB(t)
	seedOfficialPrice(t, "op_restore_me", "gpt-restore-me", "", 1)

	old := &Model{
		ModelName:     "gpt-restore-me",
		Status:        1,
		Description:   "old description",
		Icon:          "Old.Icon",
		PricingConfig: `{"mode":"per-token","ratio":9}`,
		SyncOfficial:  1,
	}
	require.NoError(t, old.Insert())
	require.NoError(t, DB.Transaction(func(tx *gorm.DB) error {
		var item Model
		require.NoError(t, tx.First(&item, old.Id).Error)
		_, err := DeleteModelRegistryWithOptionalSuppression(tx, &item, "root-deleter", "admin_delete")
		return err
	}))

	draft, err := RestoreModelRegistryDraft("gpt-restore-me", "root-restorer")
	require.NoError(t, err)
	require.NotNil(t, draft)
	assert.Equal(t, "gpt-restore-me", draft.ModelName)
	assert.Equal(t, 0, draft.Status)
	assert.Equal(t, 0, draft.SyncOfficial)
	assert.Empty(t, draft.Description)
	assert.Empty(t, draft.Icon)
	assert.Empty(t, draft.PricingConfig)

	// Active tombstone cleared; durable restore audit retained on same row.
	_, err = GetActiveModelRegistrySuppression("gpt-restore-me")
	require.Error(t, err)
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)

	sup, err := GetModelRegistrySuppression("gpt-restore-me")
	require.NoError(t, err)
	assert.Equal(t, ModelRegistrySuppressionStatusRestored, sup.Status)
	assert.Equal(t, "root-deleter", sup.Actor)
	assert.Equal(t, "admin_delete", sup.Reason)
	assert.Equal(t, "root-restorer", sup.RestoredBy)
	assert.Greater(t, sup.RestoredAt, int64(0))

	var price OfficialModelPrice
	require.NoError(t, DB.Where("model_name = ? AND active = ?", "gpt-restore-me", true).First(&price).Error)
	assert.Equal(t, 1.0, price.ModelRatio)

	// Restored history must not block later activation when no live row... but live draft exists.
	n, _, err := CreateMissingRegistryDrafts([]OfficialModelPrice{{ModelName: "gpt-restore-me", Active: true}})
	require.NoError(t, err)
	assert.Equal(t, 0, n)
}

func TestRestorePollutedLiveRowForcesFreshMinimalDraft(t *testing.T) {
	setupRegistrySuppressionTestDB(t)
	seedOfficialPrice(t, "", "gpt-polluted", "", 0)

	// Active suppression + polluted live row (ghost/race laundering case).
	require.NoError(t, DB.Create(&ModelRegistrySuppression{
		CanonicalModelID: "gpt-polluted",
		ModelName:        "gpt-polluted",
		Status:           ModelRegistrySuppressionStatusActive,
		Actor:            "root",
		Reason:           "admin_delete",
	}).Error)
	polluted := &Model{
		ModelName:     "gpt-polluted",
		Status:        1,
		Description:   "ghost pollution",
		Icon:          "Ghost",
		PricingConfig: `{"mode":"per-token","ratio":99}`,
		SyncOfficial:  1,
	}
	require.NoError(t, polluted.Insert())

	draft, err := RestoreModelRegistryDraft("gpt-polluted", "auditor")
	require.NoError(t, err)
	require.NotNil(t, draft)
	// SQLite may reuse rowids after hard-delete; field minimality is the contract.
	assert.Equal(t, "gpt-polluted", draft.ModelName)
	assert.Equal(t, 0, draft.Status)
	assert.Equal(t, 0, draft.SyncOfficial)
	assert.Empty(t, draft.Description)
	assert.Empty(t, draft.Icon)
	assert.Empty(t, draft.PricingConfig)

	var count int64
	require.NoError(t, DB.Model(&Model{}).Where("model_name = ?", "gpt-polluted").Count(&count).Error)
	assert.Equal(t, int64(1), count)
	require.NoError(t, DB.Unscoped().Model(&Model{}).Where("model_name = ?", "gpt-polluted").Count(&count).Error)
	assert.Equal(t, int64(1), count) // no soft-deleted leftovers

	sup, err := GetModelRegistrySuppression("gpt-polluted")
	require.NoError(t, err)
	assert.Equal(t, ModelRegistrySuppressionStatusRestored, sup.Status)
	assert.Equal(t, "auditor", sup.RestoredBy)
	assert.Equal(t, "root", sup.Actor) // delete evidence retained
}

func TestRepeatDeleteRestoreLifecycle(t *testing.T) {
	setupRegistrySuppressionTestDB(t)
	seedOfficialPrice(t, "op_cycle", "gpt-cycle", "hash-cycle-1", 5)

	m := &Model{ModelName: "gpt-cycle", Status: 0, Description: "v1"}
	require.NoError(t, m.Insert())
	require.NoError(t, DB.Transaction(func(tx *gorm.DB) error {
		var item Model
		require.NoError(t, tx.First(&item, m.Id).Error)
		_, err := DeleteModelRegistryWithOptionalSuppression(tx, &item, "deleter-1", "first_delete")
		return err
	}))

	draft, err := RestoreModelRegistryDraft("gpt-cycle", "restorer-1")
	require.NoError(t, err)
	require.NotNil(t, draft)

	// Second delete re-activates same row with fresh evidence.
	require.NoError(t, DB.Model(&PricingRuntimeState{}).Where("id = ?", PricingRuntimeStateSingletonID).Updates(map[string]any{
		"revision": 9,
	}).Error)
	require.NoError(t, DB.Model(&OfficialModelPrice{}).Where("model_name = ?", "gpt-cycle").
		Update("content_hash", "hash-cycle-2").Error)

	require.NoError(t, DB.Transaction(func(tx *gorm.DB) error {
		var item Model
		require.NoError(t, tx.Where("model_name = ?", "gpt-cycle").First(&item).Error)
		_, err := DeleteModelRegistryWithOptionalSuppression(tx, &item, "deleter-2", "second_delete")
		return err
	}))

	sup, err := GetActiveModelRegistrySuppression("gpt-cycle")
	require.NoError(t, err)
	assert.Equal(t, ModelRegistrySuppressionStatusActive, sup.Status)
	assert.Equal(t, "deleter-2", sup.Actor)
	assert.Equal(t, "second_delete", sup.Reason)
	assert.Equal(t, "hash-cycle-2", sup.SourceCandidateHash)
	assert.Equal(t, int64(9), sup.SourceRevision)
	assert.Empty(t, sup.RestoredBy)
	assert.Equal(t, int64(0), sup.RestoredAt)

	var rowCount int64
	require.NoError(t, DB.Model(&ModelRegistrySuppression{}).Where("canonical_model_id = ?", "gpt-cycle").Count(&rowCount).Error)
	assert.Equal(t, int64(1), rowCount) // single durable row, not physical churn

	draft2, err := RestoreModelRegistryDraft("gpt-cycle", "restorer-2")
	require.NoError(t, err)
	assert.Equal(t, 0, draft2.Status)
	sup2, err := GetModelRegistrySuppression("gpt-cycle")
	require.NoError(t, err)
	assert.Equal(t, ModelRegistrySuppressionStatusRestored, sup2.Status)
	assert.Equal(t, "restorer-2", sup2.RestoredBy)
	assert.Equal(t, "deleter-2", sup2.Actor)
}

func TestAliasDeleteSuppressesCanonicalFamily(t *testing.T) {
	setupRegistrySuppressionTestDB(t)

	require.NoError(t, DB.Create(&OfficialPricingSnapshot{
		SnapshotID: "op_alias",
		Status:     OfficialPricingSnapshotStatusSucceeded,
	}).Error)
	require.NoError(t, DB.Model(&PricingRuntimeState{}).Where("id = ?", PricingRuntimeStateSingletonID).Updates(map[string]any{
		"active_official_snapshot_id": "op_alias",
		"revision":                    1,
	}).Error)
	require.NoError(t, DB.Create(&OfficialModelPrice{
		SnapshotID:      "op_alias",
		Provider:        "openai",
		ModelName:       "gpt-canonical-family",
		ModelRatio:      1,
		CompletionRatio: 2,
		Active:          true,
	}).Error)
	require.NoError(t, DB.Create(&CatalogModelAlias{
		SnapshotID:           "op_alias",
		NormalizedExpression: "gpt-alias-name",
		MatchKind:            CatalogAliasMatchExact,
		CanonicalModelID:     "gpt-canonical-family",
	}).Error)

	m := &Model{ModelName: "gpt-alias-name", Status: 0}
	require.NoError(t, m.Insert())

	require.NoError(t, DB.Transaction(func(tx *gorm.DB) error {
		var item Model
		require.NoError(t, tx.First(&item, m.Id).Error)
		_, err := DeleteModelRegistryWithOptionalSuppression(tx, &item, "root", "admin_delete")
		return err
	}))

	sup, err := GetActiveModelRegistrySuppression("gpt-canonical-family")
	require.NoError(t, err)
	assert.Equal(t, "gpt-canonical-family", sup.CanonicalModelID)
	assert.Equal(t, "gpt-alias-name", sup.ModelName)
	assert.Equal(t, ModelRegistrySuppressionStatusActive, sup.Status)

	n, _, err := CreateMissingRegistryDrafts([]OfficialModelPrice{
		{ModelName: "gpt-canonical-family", Active: true},
		{ModelName: "gpt-alias-name", Active: true},
	})
	require.NoError(t, err)
	assert.Equal(t, 0, n)

	// Restore purges alias-named soft-delete and creates canonical draft.
	draft, err := RestoreModelRegistryDraft("gpt-canonical-family", "root")
	require.NoError(t, err)
	assert.Equal(t, "gpt-canonical-family", draft.ModelName)
	var count int64
	require.NoError(t, DB.Unscoped().Model(&Model{}).Where("model_name IN ?", []string{"gpt-canonical-family", "gpt-alias-name"}).Count(&count).Error)
	assert.Equal(t, int64(1), count)
}

func TestResolveCanonicalModelIDTx_UsesSingletonExactAndPatternAliases(t *testing.T) {
	setupRegistrySuppressionTestDB(t)
	seedOfficialPrice(t, "op_resolve_generation", "family-canonical", "content", 7)
	require.NoError(t, DB.Create([]CatalogModelAlias{
		{
			SnapshotID: "op_resolve_generation", NormalizedExpression: "family-exact",
			MatchKind: CatalogAliasMatchExact, CanonicalModelID: "family-canonical", Precedence: 20,
		},
		{
			SnapshotID: "op_resolve_generation", NormalizedExpression: "family-*",
			MatchKind: CatalogAliasMatchPattern, CanonicalModelID: "family-canonical", Precedence: 10,
		},
	}).Error)

	require.NoError(t, DB.Transaction(func(tx *gorm.DB) error {
		exact, err := ResolveCanonicalModelIDTx(tx, "FAMILY-EXACT")
		require.NoError(t, err)
		assert.Equal(t, "family-canonical", exact)
		pattern, err := ResolveCanonicalModelIDTx(tx, "family-versioned")
		require.NoError(t, err)
		assert.Equal(t, "family-canonical", pattern)
		unknown, err := ResolveCanonicalModelIDTx(tx, "local-only-name")
		require.NoError(t, err)
		assert.Equal(t, "local-only-name", unknown)
		return nil
	}))
}

func TestOfficialSuppressionEvidenceUsesSingletonPointerSnapshot(t *testing.T) {
	setupRegistrySuppressionTestDB(t)
	const pointerSnapshot = "op_suppression_pointer"
	const contradictoryActiveSnapshot = "op_suppression_stale_active"
	require.NoError(t, DB.Create([]OfficialPricingSnapshot{
		{SnapshotID: pointerSnapshot, Status: OfficialPricingSnapshotStatusSucceeded, CandidateHash: "pointer-candidate"},
		{SnapshotID: contradictoryActiveSnapshot, Status: OfficialPricingSnapshotStatusSucceeded, CandidateHash: "stale-candidate"},
	}).Error)
	require.NoError(t, DB.Create([]OfficialModelPrice{
		{
			SnapshotID: pointerSnapshot, Provider: "pointer", ModelName: "pointer-official",
			ModelRatio: 1, CompletionRatio: 2, Active: false, ContentHash: "pointer-row-hash",
		},
		{
			SnapshotID: contradictoryActiveSnapshot, Provider: "stale", ModelName: "pointer-official",
			ModelRatio: 99, CompletionRatio: 99, Active: true, ContentHash: "stale-row-hash",
		},
		{
			SnapshotID: contradictoryActiveSnapshot, Provider: "stale", ModelName: "stale-active-only",
			ModelRatio: 99, CompletionRatio: 99, Active: true, ContentHash: "stale-only-hash",
		},
	}).Error)
	require.NoError(t, DB.Model(&PricingRuntimeState{}).Where("id = ?", PricingRuntimeStateSingletonID).
		Updates(map[string]any{"active_official_snapshot_id": pointerSnapshot, "revision": int64(17)}).Error)

	official, err := IsOfficialDiscoveredCanonical("pointer-official")
	require.NoError(t, err)
	assert.True(t, official, "pointer row remains authoritative even with active=false")
	evidence, err := LoadOfficialSuppressionEvidence("pointer-official")
	require.NoError(t, err)
	assert.Equal(t, OfficialSuppressionEvidence{
		SourceSnapshotID: pointerSnapshot, SourceCandidateHash: "pointer-row-hash", SourceRevision: 17,
	}, evidence)

	official, err = IsOfficialDiscoveredCanonical("stale-active-only")
	require.NoError(t, err)
	assert.False(t, official, "active=true outside the pointer snapshot must not confer authority")
	evidence, err = LoadOfficialSuppressionEvidence("stale-active-only")
	require.NoError(t, err)
	assert.Equal(t, OfficialSuppressionEvidence{}, evidence)

	staleOnly := &Model{ModelName: "stale-active-only", Status: 0}
	require.NoError(t, staleOnly.Insert())
	require.NoError(t, DB.Transaction(func(tx *gorm.DB) error {
		var item Model
		require.NoError(t, tx.First(&item, staleOnly.Id).Error)
		suppressed, err := DeleteModelRegistryWithOptionalSuppression(tx, &item, "root", "pointer-test")
		assert.False(t, suppressed)
		return err
	}))

	pointerModel := &Model{ModelName: "pointer-official", Status: 0}
	require.NoError(t, pointerModel.Insert())
	require.NoError(t, DB.Transaction(func(tx *gorm.DB) error {
		var item Model
		require.NoError(t, tx.First(&item, pointerModel.Id).Error)
		suppressed, err := DeleteModelRegistryWithOptionalSuppression(tx, &item, "root", "pointer-test")
		assert.True(t, suppressed)
		return err
	}))
	suppression, err := GetActiveModelRegistrySuppression("pointer-official")
	require.NoError(t, err)
	assert.Equal(t, pointerSnapshot, suppression.SourceSnapshotID)
	assert.Equal(t, "pointer-row-hash", suppression.SourceCandidateHash)
	assert.Equal(t, int64(17), suppression.SourceRevision)

	require.NoError(t, DB.Model(&PricingRuntimeState{}).Where("id = ?", PricingRuntimeStateSingletonID).
		Update("active_official_snapshot_id", "").Error)
	official, err = IsOfficialDiscoveredCanonical("pointer-official")
	require.NoError(t, err)
	assert.False(t, official)
	evidence, err = LoadOfficialSuppressionEvidence("pointer-official")
	require.NoError(t, err)
	assert.Equal(t, OfficialSuppressionEvidence{}, evidence, "empty pointer must have no official row evidence")
}

func TestDeleteSuppressionSerializesPointerChangeAcrossCanonicalAndEvidence(t *testing.T) {
	setupRegistrySuppressionTestDB(t)
	seedOfficialPrice(t, "op_delete_old", "family-old", "old-row-hash", 11)
	require.NoError(t, DB.Create(&CatalogModelAlias{
		SnapshotID: "op_delete_old", NormalizedExpression: "family-alias",
		MatchKind: CatalogAliasMatchExact, CanonicalModelID: "family-old",
	}).Error)
	require.NoError(t, DB.Create(&OfficialPricingSnapshot{
		SnapshotID: "op_delete_new", Status: OfficialPricingSnapshotStatusSucceeded,
	}).Error)
	require.NoError(t, DB.Create(&OfficialModelPrice{
		SnapshotID: "op_delete_new", Provider: "openai", ModelName: "family-new",
		ModelRatio: 9, CompletionRatio: 9, ContentHash: "new-row-hash",
	}).Error)
	require.NoError(t, DB.Create(&CatalogModelAlias{
		SnapshotID: "op_delete_new", NormalizedExpression: "family-alias",
		MatchKind: CatalogAliasMatchExact, CanonicalModelID: "family-new",
	}).Error)
	item := &Model{ModelName: "family-alias", Status: 0}
	require.NoError(t, item.Insert())

	deleteLocked := make(chan struct{})
	releaseDelete := make(chan struct{})
	var once sync.Once
	registryAuthorityLockHook = func(phase, op string) {
		if phase == "locked" && op == "delete" {
			once.Do(func() { close(deleteLocked) })
			<-releaseDelete
		}
	}
	t.Cleanup(func() { registryAuthorityLockHook = nil })

	deleteDone := make(chan error, 1)
	go func() {
		deleteDone <- DB.Transaction(func(tx *gorm.DB) error {
			var current Model
			if err := tx.First(&current, item.Id).Error; err != nil {
				return err
			}
			_, err := DeleteModelRegistryWithOptionalSuppression(tx, &current, "root", "serialized")
			return err
		})
	}()
	<-deleteLocked

	pointerDone := make(chan error, 1)
	go func() {
		pointerDone <- DB.Transaction(func(tx *gorm.DB) error {
			if err := LockPricingRuntimeAuthorityTx(tx, "pointer_change_test"); err != nil {
				return err
			}
			return tx.Model(&PricingRuntimeState{}).Where("id = ?", PricingRuntimeStateSingletonID).
				Updates(map[string]any{"active_official_snapshot_id": "op_delete_new", "revision": int64(12)}).Error
		})
	}()
	select {
	case err := <-pointerDone:
		require.FailNow(t, "pointer change crossed suppression authority fence", "%v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(releaseDelete)
	require.NoError(t, <-deleteDone)
	require.NoError(t, <-pointerDone)

	suppression, err := GetActiveModelRegistrySuppression("family-old")
	require.NoError(t, err)
	assert.Equal(t, "family-old", suppression.CanonicalModelID)
	assert.Equal(t, "op_delete_old", suppression.SourceSnapshotID)
	assert.Equal(t, "old-row-hash", suppression.SourceCandidateHash)
	assert.Equal(t, int64(11), suppression.SourceRevision)
}

func TestConcurrentDeleteAndDraftCreateNoGhost(t *testing.T) {
	setupRegistrySuppressionTestDB(t)
	seedOfficialPrice(t, "op_race", "gpt-race", "", 1)

	m := &Model{ModelName: "gpt-race", Status: 0}
	require.NoError(t, m.Insert())

	// No post-race cleanup: final state must already be suppressed with no live row.
	var wg sync.WaitGroup
	wg.Add(2)
	errCh := make(chan error, 2)
	go func() {
		defer wg.Done()
		errCh <- DB.Transaction(func(tx *gorm.DB) error {
			var item Model
			if err := tx.First(&item, m.Id).Error; err != nil {
				if err == gorm.ErrRecordNotFound {
					return nil
				}
				return err
			}
			_, err := DeleteModelRegistryWithOptionalSuppression(tx, &item, "root", "race")
			return err
		})
	}()
	go func() {
		defer wg.Done()
		_, _, err := CreateMissingRegistryDrafts([]OfficialModelPrice{{ModelName: "gpt-race", Active: true}})
		errCh <- err
	}()
	wg.Wait()
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}

	var modelCount, activeSupCount int64
	require.NoError(t, DB.Model(&Model{}).Where("model_name = ?", "gpt-race").Count(&modelCount).Error)
	require.NoError(t, DB.Model(&ModelRegistrySuppression{}).
		Where("canonical_model_id = ? AND (status = ? OR status = '' OR status IS NULL)",
			"gpt-race", ModelRegistrySuppressionStatusActive).
		Count(&activeSupCount).Error)
	assert.Equal(t, int64(0), modelCount, "no ghost live registry row after concurrent delete+create")
	assert.Equal(t, int64(1), activeSupCount, "active suppression must remain")

	n, _, err := CreateMissingRegistryDrafts([]OfficialModelPrice{{ModelName: "gpt-race", Active: true}})
	require.NoError(t, err)
	assert.Equal(t, 0, n)
}

func TestRegistryAuthorityLockOrdersDeleteAndCreate(t *testing.T) {
	// Proves both interleavings under an explicit lock/order hook (MySQL/Postgres
	// semantics exercised via hook on SQLite execution): after both ops,
	// suppressed => no live row. Restore interleaving yields one fresh draft.
	setupRegistrySuppressionTestDB(t)
	seedOfficialPrice(t, "op_lock_order", "gpt-lock-order", "", 1)

	t.Run("delete_then_create_no_ghost", func(t *testing.T) {
		m := &Model{ModelName: "gpt-lock-order", Status: 0, Description: "x"}
		require.NoError(t, m.Insert())

		deleteLocked := make(chan struct{})
		var once sync.Once
		var orderMu sync.Mutex
		var order []string
		registryAuthorityLockHook = func(phase, op string) {
			orderMu.Lock()
			order = append(order, phase+":"+op)
			orderMu.Unlock()
			if phase == "locked" && op == "delete" {
				once.Do(func() { close(deleteLocked) })
			}
			if phase == "before_lock" && op == "create_drafts" {
				select {
				case <-deleteLocked:
				case <-time.After(3 * time.Second):
				}
			}
		}
		t.Cleanup(func() { registryAuthorityLockHook = nil })

		var wg sync.WaitGroup
		wg.Add(2)
		errCh := make(chan error, 2)
		go func() {
			defer wg.Done()
			errCh <- DB.Transaction(func(tx *gorm.DB) error {
				var item Model
				if err := tx.First(&item, m.Id).Error; err != nil {
					return err
				}
				_, err := DeleteModelRegistryWithOptionalSuppression(tx, &item, "root", "ordered")
				return err
			})
		}()
		go func() {
			defer wg.Done()
			// Let delete race toward the lock first.
			time.Sleep(15 * time.Millisecond)
			_, _, err := CreateMissingRegistryDrafts([]OfficialModelPrice{{ModelName: "gpt-lock-order", Active: true}})
			errCh <- err
		}()
		wg.Wait()
		close(errCh)
		for err := range errCh {
			require.NoError(t, err)
		}

		var modelCount, activeSup int64
		require.NoError(t, DB.Model(&Model{}).Where("model_name = ?", "gpt-lock-order").Count(&modelCount).Error)
		require.NoError(t, DB.Model(&ModelRegistrySuppression{}).
			Where("canonical_model_id = ? AND status = ?", "gpt-lock-order", ModelRegistrySuppressionStatusActive).
			Count(&activeSup).Error)
		assert.Equal(t, int64(0), modelCount)
		assert.Equal(t, int64(1), activeSup)
	})

	t.Run("restore_then_create_unique_fresh_draft", func(t *testing.T) {
		require.NoError(t, DB.Unscoped().Where("model_name = ?", "gpt-lock-order").Delete(&Model{}).Error)
		require.NoError(t, DB.Where("canonical_model_id = ?", "gpt-lock-order").Delete(&ModelRegistrySuppression{}).Error)

		require.NoError(t, DB.Create(&ModelRegistrySuppression{
			CanonicalModelID: "gpt-lock-order",
			ModelName:        "gpt-lock-order",
			Status:           ModelRegistrySuppressionStatusActive,
			Actor:            "root",
			Reason:           "prep",
		}).Error)

		registryAuthorityLockHook = nil

		var wg sync.WaitGroup
		wg.Add(2)
		errCh := make(chan error, 2)
		go func() {
			defer wg.Done()
			_, err := RestoreModelRegistryDraft("gpt-lock-order", "restorer")
			errCh <- err
		}()
		go func() {
			defer wg.Done()
			_, _, err := CreateMissingRegistryDrafts([]OfficialModelPrice{{ModelName: "gpt-lock-order", Active: true}})
			errCh <- err
		}()
		wg.Wait()
		close(errCh)
		for err := range errCh {
			require.NoError(t, err)
		}

		var models []Model
		require.NoError(t, DB.Where("model_name = ?", "gpt-lock-order").Find(&models).Error)
		require.Len(t, models, 1)
		assert.Equal(t, 0, models[0].Status)
		assert.Equal(t, 0, models[0].SyncOfficial)
		assert.Empty(t, models[0].Description)

		sup, err := GetModelRegistrySuppression("gpt-lock-order")
		require.NoError(t, err)
		assert.Equal(t, ModelRegistrySuppressionStatusRestored, sup.Status)
		assert.Equal(t, "restorer", sup.RestoredBy)
	})
}

func TestListSuppressionsDistinguishesActiveAndHistory(t *testing.T) {
	setupRegistrySuppressionTestDB(t)
	require.NoError(t, DB.Create(&ModelRegistrySuppression{
		CanonicalModelID: "a-active",
		ModelName:        "a-active",
		Status:           ModelRegistrySuppressionStatusActive,
		Actor:            "x",
		UpdatedAt:        200,
	}).Error)
	require.NoError(t, DB.Create(&ModelRegistrySuppression{
		CanonicalModelID: "b-restored",
		ModelName:        "b-restored",
		Status:           ModelRegistrySuppressionStatusRestored,
		Actor:            "y",
		RestoredBy:       "z",
		RestoredAt:       150,
		UpdatedAt:        150,
	}).Error)

	all, err := ListModelRegistrySuppressions()
	require.NoError(t, err)
	require.Len(t, all, 2)

	active, err := ListActiveModelRegistrySuppressions()
	require.NoError(t, err)
	require.Len(t, active, 1)
	assert.Equal(t, "a-active", active[0].CanonicalModelID)
}
