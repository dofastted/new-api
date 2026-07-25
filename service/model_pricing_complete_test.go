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

func TestListModelPricingHidesOrphansByDefault(t *testing.T) {
	prepareServiceCompletePricingTest(t)

	// Orphan override: no registry/official/ability.
	require.NoError(t, model.DB.Transaction(func(tx *gorm.DB) error {
		return model.UpsertModelPricingOverrideTx(tx, "orphan-only-model", model.ModelPricingConfig{
			Mode:  model.ModelPricingModePerToken,
			Ratio: pricingFloat(2),
		}, model.ModelPricingOverrideOriginAdmin)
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
