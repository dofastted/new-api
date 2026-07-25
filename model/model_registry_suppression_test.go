package model

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupRegistrySuppressionTestDB(t *testing.T) {
	t.Helper()
	dsn := fmt.Sprintf("file:registry_suppress_%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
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
	t.Cleanup(func() {
		DB = oldDB
		LOG_DB = oldLogDB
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

func TestDeleteOfficialRegistryWritesSuppressionAndSkipsRecreate(t *testing.T) {
	setupRegistrySuppressionTestDB(t)

	require.NoError(t, DB.Create(&OfficialPricingSnapshot{
		SnapshotID: "op_sup_1",
		Status:     OfficialPricingSnapshotStatusSucceeded,
	}).Error)
	require.NoError(t, DB.Model(&PricingRuntimeState{}).Where("id = ?", PricingRuntimeStateSingletonID).Updates(map[string]any{
		"active_official_snapshot_id": "op_sup_1",
		"revision":                    3,
	}).Error)
	require.NoError(t, DB.Create(&OfficialModelPrice{
		SnapshotID:      "op_sup_1",
		Provider:        "openai",
		ModelName:       "gpt-suppress-me",
		ModelRatio:      1,
		CompletionRatio: 2,
		Active:          true,
		Lifecycle:       OfficialPriceLifecycleFresh,
		ContentHash:     "hash-gpt-suppress",
	}).Error)

	m := &Model{ModelName: "gpt-suppress-me", Status: 0, Description: "local note", Icon: "X"}
	require.NoError(t, m.Insert())

	// Ability must survive delete.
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

	sup, err := GetModelRegistrySuppression("gpt-suppress-me")
	require.NoError(t, err)
	assert.Equal(t, "gpt-suppress-me", sup.CanonicalModelID)
	assert.Equal(t, "root", sup.Actor)
	assert.Equal(t, "admin_delete", sup.Reason)
	assert.Equal(t, "op_sup_1", sup.SourceSnapshotID)
	assert.Equal(t, "hash-gpt-suppress", sup.SourceCandidateHash)
	assert.Equal(t, int64(3), sup.SourceRevision)

	// Official price + ability remain.
	require.NoError(t, DB.Model(&OfficialModelPrice{}).Where("model_name = ? AND active = ?", "gpt-suppress-me", true).Count(&count).Error)
	assert.Equal(t, int64(1), count)
	require.NoError(t, DB.Model(&Ability{}).Where("model = ?", "gpt-suppress-me").Count(&count).Error)
	assert.Equal(t, int64(1), count)

	// Activation/sync draft path must not recreate.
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

	require.NoError(t, DB.Create(&OfficialModelPrice{
		Provider:        "openai",
		ModelName:       "gpt-restore-me",
		ModelRatio:      1,
		CompletionRatio: 2,
		Active:          true,
	}).Error)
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
		_, err := DeleteModelRegistryWithOptionalSuppression(tx, &item, "root", "admin_delete")
		return err
	}))

	draft, err := RestoreModelRegistryDraft("gpt-restore-me", "root")
	require.NoError(t, err)
	require.NotNil(t, draft)
	assert.Equal(t, "gpt-restore-me", draft.ModelName)
	assert.Equal(t, 0, draft.Status)
	assert.Equal(t, 0, draft.SyncOfficial)
	assert.Empty(t, draft.Description)
	assert.Empty(t, draft.Icon)
	assert.Empty(t, draft.PricingConfig)

	// Suppression cleared.
	_, err = GetModelRegistrySuppression("gpt-restore-me")
	require.Error(t, err)

	// Official price untouched.
	var price OfficialModelPrice
	require.NoError(t, DB.Where("model_name = ? AND active = ?", "gpt-restore-me", true).First(&price).Error)
	assert.Equal(t, 1.0, price.ModelRatio)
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

	// Local registry row stored under alias expression.
	m := &Model{ModelName: "gpt-alias-name", Status: 0}
	require.NoError(t, m.Insert())

	require.NoError(t, DB.Transaction(func(tx *gorm.DB) error {
		var item Model
		require.NoError(t, tx.First(&item, m.Id).Error)
		_, err := DeleteModelRegistryWithOptionalSuppression(tx, &item, "root", "admin_delete")
		return err
	}))

	sup, err := GetModelRegistrySuppression("gpt-canonical-family")
	require.NoError(t, err)
	assert.Equal(t, "gpt-canonical-family", sup.CanonicalModelID)
	assert.Equal(t, "gpt-alias-name", sup.ModelName)

	// Neither alias nor canonical may be recreated as draft.
	// Also suppress alias key lookup via model_name.
	n, _, err := CreateMissingRegistryDrafts([]OfficialModelPrice{
		{ModelName: "gpt-canonical-family", Active: true},
		{ModelName: "gpt-alias-name", Active: true},
	})
	require.NoError(t, err)
	assert.Equal(t, 0, n)
}

func TestConcurrentDeleteAndDraftCreateNoGhost(t *testing.T) {
	setupRegistrySuppressionTestDB(t)

	require.NoError(t, DB.Create(&OfficialModelPrice{
		Provider:        "openai",
		ModelName:       "gpt-race",
		ModelRatio:      1,
		CompletionRatio: 2,
		Active:          true,
	}).Error)
	m := &Model{ModelName: "gpt-race", Status: 0}
	require.NoError(t, m.Insert())

	var wg sync.WaitGroup
	wg.Add(2)
	errCh := make(chan error, 2)
	go func() {
		defer wg.Done()
		errCh <- DB.Transaction(func(tx *gorm.DB) error {
			var item Model
			if err := tx.First(&item, m.Id).Error; err != nil {
				// Already deleted by the other path is acceptable.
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

	// Ensure suppression exists (delete may have raced past create).
	var item Model
	if err := DB.Where("model_name = ?", "gpt-race").First(&item).Error; err == nil {
		require.NoError(t, DB.Transaction(func(tx *gorm.DB) error {
			_, err := DeleteModelRegistryWithOptionalSuppression(tx, &item, "root", "race-finalize")
			return err
		}))
	}

	// Final state: suppressed, no live registry row (ghost recreate forbidden).
	var modelCount, supCount int64
	require.NoError(t, DB.Model(&Model{}).Where("model_name = ?", "gpt-race").Count(&modelCount).Error)
	require.NoError(t, DB.Model(&ModelRegistrySuppression{}).Where("canonical_model_id = ?", "gpt-race").Count(&supCount).Error)
	assert.Equal(t, int64(0), modelCount)
	assert.Equal(t, int64(1), supCount)

	// Post-race sync still cannot recreate.
	n, _, err := CreateMissingRegistryDrafts([]OfficialModelPrice{{ModelName: "gpt-race", Active: true}})
	require.NoError(t, err)
	assert.Equal(t, 0, n)
}
