package service

import (
	"context"
	"errors"
	"testing"

	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func prepareServiceCompletePricingTest(t *testing.T) {
	t.Helper()
	isolateCatalogPricingTestGlobals(t)
	require.NoError(t, model.DB.AutoMigrate(
		&model.Model{},
		&model.Vendor{},
		&model.Channel{},
		&model.Ability{},
		&model.Option{},
		&model.ModelPricingOverride{},
		&model.OfficialPricingSnapshot{},
		&model.OfficialModelPrice{},
	))
	require.NoError(t, model.EnsureCatalogFoundation())
	require.NoError(t, model.DB.Where("1 = 1").Delete(&model.ModelPricingOverride{}).Error)
	require.NoError(t, model.DB.Where("1 = 1").Delete(&model.ModelPricingRevision{}).Error)
	require.NoError(t, model.DB.Where("1 = 1").Delete(&model.OfficialModelPrice{}).Error)
	require.NoError(t, model.DB.Where("1 = 1").Delete(&model.CatalogModelAlias{}).Error)
	require.NoError(t, model.DB.Where("1 = 1").Delete(&model.OfficialPricingSnapshot{}).Error)
	require.NoError(t, model.DB.Model(&model.PricingRuntimeState{}).
		Where("id = ?", model.PricingRuntimeStateSingletonID).
		Updates(map[string]any{"active_official_snapshot_id": "", "revision": int64(0)}).Error)
}

func TestSaveModelPricingBatchCanonicalAliasAndComplete(t *testing.T) {
	prepareServiceCompletePricingTest(t)

	snapshotID := "op_e1_alias"
	require.NoError(t, model.DB.Create(&model.OfficialPricingSnapshot{
		SnapshotID: snapshotID,
		Status:     model.OfficialPricingSnapshotStatusSucceeded,
	}).Error)
	require.NoError(t, model.DB.Create(&model.OfficialModelPrice{
		SnapshotID:      snapshotID,
		Provider:        "openai",
		ModelName:       "gpt-family",
		ModelRatio:      1,
		CompletionRatio: 2,
		Active:          true,
		Lifecycle:       model.OfficialPriceLifecycleFresh,
	}).Error)
	require.NoError(t, model.DB.Model(&model.PricingRuntimeState{}).
		Where("id = ?", model.PricingRuntimeStateSingletonID).
		Update("active_official_snapshot_id", snapshotID).Error)
	require.NoError(t, model.DB.Create(&model.CatalogModelAlias{
		SnapshotID:           snapshotID,
		NormalizedExpression: "gpt-alias",
		MatchKind:            model.CatalogAliasMatchExact,
		CanonicalModelID:     "gpt-family",
		Source:               model.CatalogAliasSourceOfficial,
	}).Error)
	require.NoError(t, model.RefreshPricingRuntime())

	result, err := SaveModelPricingBatch(context.Background(), ModelPricingBatchRequest{
		Actor: "admin",
		Upserts: []ModelPricingMutation{{
			ModelName: "gpt-alias",
			Config: model.ModelPricingConfig{
				Mode:  model.ModelPricingModePerToken,
				Ratio: pricingFloat(9),
			},
		}},
	})
	require.NoError(t, err)
	assert.Equal(t, 1, result.Updated)
	assert.Greater(t, result.Revision, int64(0))

	var rows []model.ModelPricingOverride
	require.NoError(t, model.DB.Find(&rows).Error)
	require.Len(t, rows, 1)
	assert.Equal(t, "gpt-family", rows[0].ModelName)
	cfg, ok, err := model.ParseModelPricingConfig(rows[0].PricingConfig)
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, model.ValidateCompleteModelPricingConfig(cfg))
	assert.Equal(t, 9.0, *cfg.Ratio)
	require.NotNil(t, cfg.CreateCache5mRatio)
	require.NotNil(t, cfg.CreateCache1hRatio)

	_, err = SaveModelPricingBatch(context.Background(), ModelPricingBatchRequest{
		Upserts: []ModelPricingMutation{{
			ModelName:          "gpt-family",
			ExpectedVersion:    999,
			ExpectedConfigHash: rows[0].ConfigHash,
			Config: model.ModelPricingConfig{
				Mode:  model.ModelPricingModePerToken,
				Ratio: pricingFloat(11),
			},
		}},
	})
	require.Error(t, err)
	assert.True(t, errors.Is(err, model.ErrLocalPriceVersionConflict))

	result, err = SaveModelPricingBatch(context.Background(), ModelPricingBatchRequest{
		Actor:   "admin",
		Restore: []string{"gpt-alias"},
	})
	require.NoError(t, err)
	assert.Equal(t, 1, result.Restored)
	require.NoError(t, model.DB.Find(&rows).Error)
	assert.Len(t, rows, 0)

	var restoreAudits int64
	require.NoError(t, model.DB.Model(&model.ModelPricingRevision{}).
		Where("canonical_model_id = ? AND reason = ?", "gpt-family", model.ModelPricingRevisionReasonRestore).
		Count(&restoreAudits).Error)
	assert.Equal(t, int64(1), restoreAudits)
}

func TestSaveModelPricingBatchUpdatesLegacy5mAnd1hCreateCacheRatios(t *testing.T) {
	prepareServiceCompletePricingTest(t)
	require.NoError(t, model.RefreshPricingRuntime())

	initial, err := SaveModelPricingBatch(context.Background(), ModelPricingBatchRequest{
		Actor: "admin",
		Upserts: []ModelPricingMutation{{
			ModelName: "claude-opus-5-5",
			Config: model.ModelPricingConfig{
				Mode:               model.ModelPricingModePerToken,
				Ratio:              pricingFloat(2),
				CompletionRatio:    pricingFloat(5),
				CacheRatio:         pricingFloat(0.05),
				CreateCache5mRatio: pricingFloat(1.25),
				CreateCache1hRatio: pricingFloat(2.0),
			},
		}},
	})
	require.NoError(t, err)
	assert.Equal(t, 1, initial.Updated)

	// Editing only legacy create_cache_ratio must update 5m and preserve 1h.
	updated, err := SaveModelPricingBatch(context.Background(), ModelPricingBatchRequest{
		Actor: "admin",
		Upserts: []ModelPricingMutation{{
			ModelName: "claude-opus-5-5",
			Config: model.ModelPricingConfig{
				Mode:             model.ModelPricingModePerToken,
				CreateCacheRatio: pricingFloat(1.5),
			},
		}},
	})
	require.NoError(t, err)
	assert.Equal(t, 1, updated.Updated)

	var row model.ModelPricingOverride
	require.NoError(t, model.DB.Where("model_name = ?", "claude-opus-5-5").First(&row).Error)
	cfg, ok, err := model.ParseModelPricingConfig(row.PricingConfig)
	require.NoError(t, err)
	require.True(t, ok)
	require.NotNil(t, cfg.CreateCacheRatio)
	require.NotNil(t, cfg.CreateCache5mRatio)
	require.NotNil(t, cfg.CreateCache1hRatio)
	assert.Equal(t, 1.5, *cfg.CreateCacheRatio)
	assert.Equal(t, 1.5, *cfg.CreateCache5mRatio)
	assert.Equal(t, 2.0, *cfg.CreateCache1hRatio)
}

func TestListModelPricingHidesOrphansByDefault(t *testing.T) {
	prepareServiceCompletePricingTest(t)

	// Orphan override: no registry/official/ability.
	require.NoError(t, model.DB.Transaction(func(tx *gorm.DB) error {
		return model.UpsertModelPricingOverrideTx(tx, "orphan-only-model", completePricingConfigForTest(t, model.ModelPricingConfig{
			Mode:  model.ModelPricingModePerToken,
			Ratio: pricingFloat(2),
		}), model.ModelPricingOverrideOriginAdmin)
	}))

	// Keep one non-orphan via official active row.
	snapshotID := "op_e1_list"
	require.NoError(t, model.DB.Create(&model.OfficialPricingSnapshot{
		SnapshotID: snapshotID,
		Status:     model.OfficialPricingSnapshotStatusSucceeded,
	}).Error)
	require.NoError(t, model.DB.Create(&model.OfficialModelPrice{
		SnapshotID:      snapshotID,
		Provider:        "openai",
		ModelName:       "listed-model",
		ModelRatio:      1,
		CompletionRatio: 1,
		Active:          true,
		Lifecycle:       model.OfficialPriceLifecycleFresh,
	}).Error)
	require.NoError(t, model.DB.Model(&model.PricingRuntimeState{}).
		Where("id = ?", model.PricingRuntimeStateSingletonID).
		Update("active_official_snapshot_id", snapshotID).Error)

	require.NoError(t, model.RefreshPricingRuntime())
	defaultList, err := ListModelPricing(context.Background())
	require.NoError(t, err)
	names := make(map[string]bool, len(defaultList))
	for _, item := range defaultList {
		names[item.ModelName] = true
	}
	assert.False(t, names["orphan-only-model"], "orphans hidden by default")
	assert.True(t, names["listed-model"])

	withOrphans, err := ListModelPricingWithOptions(context.Background(), PricingResolveOptions{IncludeOrphans: true})
	require.NoError(t, err)
	orphanNames := make(map[string]bool, len(withOrphans))
	for _, item := range withOrphans {
		orphanNames[item.ModelName] = true
	}
	assert.True(t, orphanNames["orphan-only-model"])
}

func TestSaveModelPricingBatchUnchangedOfficialDoesNotFreeze(t *testing.T) {
	prepareServiceCompletePricingTest(t)

	snapshotID := "op_e1_nofreeze"
	require.NoError(t, model.DB.Create(&model.OfficialPricingSnapshot{
		SnapshotID: snapshotID,
		Status:     model.OfficialPricingSnapshotStatusSucceeded,
	}).Error)
	require.NoError(t, model.DB.Create(&model.OfficialModelPrice{
		SnapshotID:      snapshotID,
		Provider:        "openai",
		ModelName:       "gpt-official-nofreeze",
		ModelRatio:      2,
		CompletionRatio: 4,
		Active:          true,
		Lifecycle:       model.OfficialPriceLifecycleFresh,
	}).Error)
	require.NoError(t, model.DB.Model(&model.PricingRuntimeState{}).
		Where("id = ?", model.PricingRuntimeStateSingletonID).
		Update("active_official_snapshot_id", snapshotID).Error)
	require.NoError(t, model.RefreshPricingRuntime())

	prevRevision, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)

	// Sparse payload that normalizes equal to official complete config.
	result, err := SaveModelPricingBatch(context.Background(), ModelPricingBatchRequest{
		Actor: "admin",
		Upserts: []ModelPricingMutation{{
			ModelName: "gpt-official-nofreeze",
			Config: model.ModelPricingConfig{
				Mode:            model.ModelPricingModePerToken,
				Ratio:           pricingFloat(2),
				CompletionRatio: pricingFloat(4),
			},
		}},
	})
	require.NoError(t, err)
	assert.Equal(t, 0, result.Updated)

	var overrideCount int64
	require.NoError(t, model.DB.Model(&model.ModelPricingOverride{}).
		Where("model_name = ?", "gpt-official-nofreeze").Count(&overrideCount).Error)
	assert.Zero(t, overrideCount)
	revAfter, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)
	assert.Equal(t, prevRevision, revAfter)

	// Intentional difference establishes local.
	result, err = SaveModelPricingBatch(context.Background(), ModelPricingBatchRequest{
		Actor: "admin",
		Upserts: []ModelPricingMutation{{
			ModelName: "gpt-official-nofreeze",
			Config: model.ModelPricingConfig{
				Mode:            model.ModelPricingModePerToken,
				Ratio:           pricingFloat(9),
				CompletionRatio: pricingFloat(4),
			},
		}},
	})
	require.NoError(t, err)
	assert.Equal(t, 1, result.Updated)
	require.NoError(t, model.DB.Model(&model.ModelPricingOverride{}).
		Where("model_name = ?", "gpt-official-nofreeze").Count(&overrideCount).Error)
	assert.Equal(t, int64(1), overrideCount)

	// Re-saving identical local content is a no-op (no extra audit/revision).
	var row model.ModelPricingOverride
	require.NoError(t, model.DB.Where("model_name = ?", "gpt-official-nofreeze").First(&row).Error)
	var auditBefore int64
	require.NoError(t, model.DB.Model(&model.ModelPricingRevision{}).
		Where("canonical_model_id = ?", "gpt-official-nofreeze").Count(&auditBefore).Error)
	revBeforeLocal, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)
	result, err = SaveModelPricingBatch(context.Background(), ModelPricingBatchRequest{
		Actor: "admin",
		Upserts: []ModelPricingMutation{{
			ModelName:          "gpt-official-nofreeze",
			ExpectedConfigHash: row.ConfigHash,
			ExpectedVersion:    row.Version,
			Config: model.ModelPricingConfig{
				Mode:            model.ModelPricingModePerToken,
				Ratio:           pricingFloat(9),
				CompletionRatio: pricingFloat(4),
			},
		}},
	})
	require.NoError(t, err)
	assert.Equal(t, 0, result.Updated)
	var auditAfter int64
	require.NoError(t, model.DB.Model(&model.ModelPricingRevision{}).
		Where("canonical_model_id = ?", "gpt-official-nofreeze").Count(&auditAfter).Error)
	assert.Equal(t, auditBefore, auditAfter)
	revAfterLocal, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)
	assert.Equal(t, revBeforeLocal, revAfterLocal)
}

func TestSaveModelPricingBatchRejectsDirectAliasWrite(t *testing.T) {
	prepareServiceCompletePricingTest(t)

	snapshotID := "op_e1_service_alias"
	require.NoError(t, model.DB.Create(&model.OfficialPricingSnapshot{
		SnapshotID: snapshotID,
		Status:     model.OfficialPricingSnapshotStatusSucceeded,
	}).Error)
	require.NoError(t, model.DB.Model(&model.PricingRuntimeState{}).
		Where("id = ?", model.PricingRuntimeStateSingletonID).
		Update("active_official_snapshot_id", snapshotID).Error)
	require.NoError(t, model.DB.Create(&model.CatalogModelAlias{
		SnapshotID:           snapshotID,
		NormalizedExpression: "svc-alias",
		MatchKind:            model.CatalogAliasMatchExact,
		CanonicalModelID:     "svc-canonical",
		Source:               model.CatalogAliasSourceOfficial,
	}).Error)
	require.NoError(t, model.DB.Create(&model.OfficialModelPrice{
		SnapshotID: snapshotID, Provider: "official", ModelName: "svc-canonical",
		ModelRatio: 1, CompletionRatio: 2, Lifecycle: model.OfficialPriceLifecycleFresh,
		ContentHash: "svc-canonical-complete",
	}).Error)
	require.NoError(t, model.RefreshPricingRuntime())

	// Service resolves alias → canonical before write, so mutation by alias is OK
	// and lands on the family row.
	result, err := SaveModelPricingBatch(context.Background(), ModelPricingBatchRequest{
		Actor: "admin",
		Upserts: []ModelPricingMutation{{
			ModelName: "svc-alias",
			Config: model.ModelPricingConfig{
				Mode:            model.ModelPricingModePerToken,
				Ratio:           pricingFloat(2),
				CompletionRatio: pricingFloat(2),
			},
		}},
	})
	require.NoError(t, err)
	assert.Equal(t, 1, result.Updated)
	var rows []model.ModelPricingOverride
	require.NoError(t, model.DB.Find(&rows).Error)
	require.Len(t, rows, 1)
	assert.Equal(t, "svc-canonical", rows[0].ModelName)

	// Direct model boundary still rejects alias keys.
	err = model.DB.Transaction(func(tx *gorm.DB) error {
		_, err := model.WriteLocalCompletePriceTx(tx, model.LocalPriceWriteOptions{
			CanonicalModelID: "svc-alias",
			Config: model.ModelPricingConfig{
				Mode:            model.ModelPricingModePerToken,
				Ratio:           pricingFloat(3),
				CompletionRatio: pricingFloat(3),
			},
		})
		return err
	})
	require.Error(t, err)
	assert.True(t, errors.Is(err, model.ErrAliasSpecificLocalPrice))
}

func TestSaveModelPricingBatch_PointerSnapshotWinsOverActiveRows(t *testing.T) {
	prepareServiceCompletePricingTest(t)
	const pointerSnapshot = "op_pointer_authority"
	const staleActiveSnapshot = "op_stale_active_selector"
	require.NoError(t, model.DB.Create([]model.OfficialPricingSnapshot{
		{SnapshotID: pointerSnapshot, Status: model.OfficialPricingSnapshotStatusSucceeded},
		{SnapshotID: staleActiveSnapshot, Status: model.OfficialPricingSnapshotStatusSucceeded},
	}).Error)
	require.NoError(t, model.DB.Create([]model.OfficialModelPrice{
		{
			SnapshotID: pointerSnapshot, Provider: "pointer", ModelName: "pointer-family",
			ModelRatio: 2, CompletionRatio: 3, Active: false,
		},
		{
			SnapshotID: staleActiveSnapshot, Provider: "stale", ModelName: "pointer-family",
			ModelRatio: 99, CompletionRatio: 88, Active: true,
		},
	}).Error)
	require.NoError(t, model.DB.Create(&model.CatalogModelAlias{
		SnapshotID: pointerSnapshot, NormalizedExpression: "pointer-alias",
		MatchKind: model.CatalogAliasMatchExact, CanonicalModelID: "pointer-family", Precedence: 10,
	}).Error)
	require.NoError(t, model.DB.Model(&model.PricingRuntimeState{}).
		Where("id = ?", model.PricingRuntimeStateSingletonID).
		Update("active_official_snapshot_id", pointerSnapshot).Error)
	require.NoError(t, model.RefreshPricingRuntime())

	result, err := SaveModelPricingBatch(context.Background(), ModelPricingBatchRequest{
		Upserts: []ModelPricingMutation{{
			ModelName: "pointer-alias",
			Config: model.ModelPricingConfig{
				CompletionRatio: pricingFloat(7),
			},
		}},
	})
	require.NoError(t, err)
	assert.Equal(t, 1, result.Updated)

	var saved model.ModelPricingOverride
	require.NoError(t, model.DB.Where("model_name = ?", "pointer-family").First(&saved).Error)
	cfg, ok, err := model.ParseModelPricingConfig(saved.PricingConfig)
	require.NoError(t, err)
	require.True(t, ok)
	require.NotNil(t, cfg.Ratio)
	assert.Equal(t, 2.0, *cfg.Ratio, "edit base must come from the singleton pointer snapshot")
	require.NotNil(t, cfg.CompletionRatio)
	assert.Equal(t, 7.0, *cfg.CompletionRatio)
}
