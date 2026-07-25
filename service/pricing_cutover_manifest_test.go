package service

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func prepareCutoverManifestTest(t *testing.T) {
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
		&model.Task{},
		&model.Log{},
	))
	require.NoError(t, model.EnsureCatalogFoundation())
	require.NoError(t, model.DB.Where("1 = 1").Delete(&model.ModelPricingOverride{}).Error)
	require.NoError(t, model.DB.Where("1 = 1").Delete(&model.ModelPricingRevision{}).Error)
	require.NoError(t, model.DB.Where("1 = 1").Delete(&model.OfficialModelPrice{}).Error)
	require.NoError(t, model.DB.Where("1 = 1").Delete(&model.CatalogModelAlias{}).Error)
	require.NoError(t, model.DB.Where("1 = 1").Delete(&model.OfficialPricingSnapshot{}).Error)
	require.NoError(t, model.DB.Where("1 = 1").Delete(&model.Ability{}).Error)
	require.NoError(t, model.DB.Where("1 = 1").Delete(&model.Model{}).Error)
	require.NoError(t, model.DB.Where("1 = 1").Delete(&model.Task{}).Error)
	if model.LOG_DB != nil {
		_ = model.LOG_DB.Where("1 = 1").Delete(&model.Log{}).Error
	}
}
func seedReviewFixture26Routable10Unpriced(t *testing.T) {
	t.Helper()
	// Abilities join requires an enabled channel row.
	require.NoError(t, model.DB.Where("1 = 1").Delete(&model.Channel{}).Error)
	require.NoError(t, model.DB.Create(&model.Channel{
		Id:     1,
		Name:   "fixture-channel",
		Type:   1,
		Status: common.ChannelStatusEnabled,
	}).Error)

	snapshotID := "op_e2_fixture"
	require.NoError(t, model.DB.Create(&model.OfficialPricingSnapshot{
		SnapshotID: snapshotID,
		Status:     model.OfficialPricingSnapshotStatusSucceeded,
	}).Error)
	require.NoError(t, model.DB.Model(&model.PricingRuntimeState{}).
		Where("id = ?", model.PricingRuntimeStateSingletonID).
		Update("active_official_snapshot_id", snapshotID).Error)

	// 26 routable models via enabled abilities.
	// 16 have exact official price; 10 lack exact official/manual (exact-unpriced).
	for i := 1; i <= 26; i++ {
		name := fixtureModelName(i)
		require.NoError(t, model.DB.Create(&model.Model{
			ModelName: name,
			Status:    1,
		}).Error)
		require.NoError(t, model.DB.Create(&model.Ability{
			Group:     "default",
			Model:     name,
			ChannelId: 1,
			Enabled:   true,
		}).Error)
		if i <= 16 {
			require.NoError(t, model.DB.Create(&model.OfficialModelPrice{
				SnapshotID:      snapshotID,
				Provider:        "openai",
				ModelName:       name,
				ModelRatio:      float64(i),
				CompletionRatio: 2,
				Active:          true,
				Lifecycle:       model.OfficialPriceLifecycleFresh,
			}).Error)
		}
	}

	// Alias conflict: two local prices for same family.
	require.NoError(t, model.DB.Create(&model.CatalogModelAlias{
		SnapshotID:           snapshotID,
		NormalizedExpression: "fixture-alias",
		MatchKind:            model.CatalogAliasMatchExact,
		CanonicalModelID:     fixtureModelName(1),
		Source:               model.CatalogAliasSourceOfficial,
	}).Error)
	require.NoError(t, model.DB.Transaction(func(tx *gorm.DB) error {
		if err := model.UpsertModelPricingOverrideTx(tx, fixtureModelName(1), model.ModelPricingConfig{
			Mode:  model.ModelPricingModePerToken,
			Ratio: pricingFloat(9),
		}, model.ModelPricingOverrideOriginAdmin); err != nil {
			return err
		}
		return model.UpsertModelPricingOverrideTx(tx, "fixture-alias", model.ModelPricingConfig{
			Mode:  model.ModelPricingModePerToken,
			Ratio: pricingFloat(11),
		}, model.ModelPricingOverrideOriginAdmin)
	}))

	// Invalid local config blocker.
	require.NoError(t, model.DB.Create(&model.ModelPricingOverride{
		ModelName:     "fixture-invalid-config",
		PricingConfig: `{"mode":"per-token","ratio":`,
		Origin:        model.ModelPricingOverrideOriginAdmin,
	}).Error)
}

func fixtureModelName(i int) string {
	return fmt.Sprintf("fixture-routable-%02d", i)
}

func TestGeneratePricingCutoverManifestDeterministicAndZeroWrite(t *testing.T) {
	prepareCutoverManifestTest(t)
	seedReviewFixture26Routable10Unpriced(t)

	var overrideBefore, officialBefore, abilityBefore, logBefore int64
	require.NoError(t, model.DB.Model(&model.ModelPricingOverride{}).Count(&overrideBefore).Error)
	require.NoError(t, model.DB.Model(&model.OfficialModelPrice{}).Count(&officialBefore).Error)
	require.NoError(t, model.DB.Model(&model.Ability{}).Count(&abilityBefore).Error)
	if model.LOG_DB != nil {
		_ = model.LOG_DB.Model(&model.Log{}).Count(&logBefore).Error
	}

	m1, err := GeneratePricingCutoverManifest(PricingCutoverInventoryOptions{})
	require.NoError(t, err)
	require.NotNil(t, m1)
	assert.Equal(t, PricingCutoverManifestSchemaV1, m1.SchemaVersion)
	assert.NotEmpty(t, m1.ManifestHash)
	assert.Equal(t, 26, m1.Counts.Routable)
	assert.Equal(t, 10, m1.Counts.ExactUnpriced)
	assert.Greater(t, m1.Counts.Candidates, 0)
	assert.NotEmpty(t, m1.ModifierPolicyHash)

	// Unresolved alias conflict + invalid config are blockers.
	var hasAliasBlocker, hasInvalidBlocker bool
	for _, b := range m1.Blockers {
		if b.Source == CutoverSourceAliasConflict && b.Blocker {
			hasAliasBlocker = true
		}
		if b.Source == CutoverSourceInvalidConfig || (b.Blocker && b.ModelName == "fixture-invalid-config") {
			hasInvalidBlocker = true
		}
	}
	assert.True(t, hasAliasBlocker, "alias conflict must be blocker")
	assert.True(t, hasInvalidBlocker, "invalid config must be blocker")

	m2, err := GeneratePricingCutoverManifest(PricingCutoverInventoryOptions{})
	require.NoError(t, err)
	assert.Equal(t, m1.ManifestHash, m2.ManifestHash, "two runs on same data must match hash")
	assert.Equal(t, len(m1.Candidates), len(m2.Candidates))

	var overrideAfter, officialAfter, abilityAfter, logAfter int64
	require.NoError(t, model.DB.Model(&model.ModelPricingOverride{}).Count(&overrideAfter).Error)
	require.NoError(t, model.DB.Model(&model.OfficialModelPrice{}).Count(&officialAfter).Error)
	require.NoError(t, model.DB.Model(&model.Ability{}).Count(&abilityAfter).Error)
	if model.LOG_DB != nil {
		_ = model.LOG_DB.Model(&model.Log{}).Count(&logAfter).Error
	}
	assert.Equal(t, overrideBefore, overrideAfter, "generation must not write overrides")
	assert.Equal(t, officialBefore, officialAfter, "generation must not write official prices")
	assert.Equal(t, abilityBefore, abilityAfter, "generation must not write abilities")
	assert.Equal(t, logBefore, logAfter, "generation must not write logs")
}

func TestGeneratePricingCutoverManifestLogDBFailClosed(t *testing.T) {
	prepareCutoverManifestTest(t)
	seedReviewFixture26Routable10Unpriced(t)

	m, err := GeneratePricingCutoverManifest(PricingCutoverInventoryOptions{FailLogDB: true})
	require.NoError(t, err)
	assert.True(t, m.UsageUnknown)
	assert.True(t, m.BlocksDestructive)
	// Local candidates should carry fail-closed flags for destructive proposals.
	var saw bool
	for _, c := range m.Candidates {
		if c.Source == CutoverSourceLocalOverride {
			assert.True(t, c.UsageUnknown)
			assert.True(t, c.BlocksDestructive)
			saw = true
		}
	}
	assert.True(t, saw)
}

func TestWritePricingCutoverManifestArtifacts(t *testing.T) {
	prepareCutoverManifestTest(t)
	seedReviewFixture26Routable10Unpriced(t)

	m, err := GeneratePricingCutoverManifest(PricingCutoverInventoryOptions{SkipLogDB: true})
	require.NoError(t, err)

	dir := t.TempDir()
	jsonPath, csvPath, err := WritePricingCutoverManifestArtifacts(m, dir)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(dir, "pricing-cutover-manifest.json"), jsonPath)
	assert.Equal(t, filepath.Join(dir, "pricing-cutover-manifest.csv"), csvPath)

	jsonBytes, err := os.ReadFile(jsonPath)
	require.NoError(t, err)
	assert.Contains(t, string(jsonBytes), m.ManifestHash)
	csvBytes, err := os.ReadFile(csvPath)
	require.NoError(t, err)
	assert.Contains(t, string(csvBytes), "source,model_name,canonical_target")
}
