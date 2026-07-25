package service

import (
	"testing"

	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPlanOrphanOverrideCleanupKeepsCatalogAndRegistry(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)

	ratio := 2.0
	cfg := model.ModelPricingConfig{Mode: model.ModelPricingModePerToken, Ratio: &ratio}
	require.NoError(t, model.UpsertModelPricingOverrideTx(model.DB, "keep-registry-model", cfg, model.ModelPricingOverrideOriginLegacyOption))
	require.NoError(t, model.UpsertModelPricingOverrideTx(model.DB, "orphan-legacy-model", cfg, model.ModelPricingOverrideOriginLegacyOption))
	require.NoError(t, model.UpsertModelPricingOverrideTx(model.DB, "orphan-admin-model", cfg, model.ModelPricingOverrideOriginAdmin))

	require.NoError(t, model.DB.Create(&model.Model{
		ModelName:    "keep-registry-model",
		Status:       1,
		SyncOfficial: 1,
	}).Error)

	report, err := PlanOrphanOverrideCleanup(false)
	require.NoError(t, err)
	require.NotNil(t, report)
	assert.True(t, report.DryRun)
	assert.Equal(t, 3, report.TotalOverrides)
	require.Len(t, report.Candidates, 1)
	assert.Equal(t, "orphan-legacy-model", report.Candidates[0].ModelName)

	_, err = ApplyOrphanOverrideCleanup("wrong", false)
	require.Error(t, err)

	applied, err := ApplyOrphanOverrideCleanup("DELETE_ORPHAN_OVERRIDES", false)
	require.NoError(t, err)
	assert.False(t, applied.DryRun)
	assert.Equal(t, 1, applied.DeletedCount)

	remaining, err := model.GetAllModelPricingOverrides()
	require.NoError(t, err)
	names := map[string]struct{}{}
	for _, item := range remaining {
		names[item.ModelName] = struct{}{}
	}
	_, hasOrphan := names["orphan-legacy-model"]
	assert.False(t, hasOrphan)
	_, hasKeep := names["keep-registry-model"]
	assert.True(t, hasKeep)
	_, hasAdmin := names["orphan-admin-model"]
	assert.True(t, hasAdmin)
}

func TestBuildPricingResolverHidesOrphansWhenRequested(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	ratio := 3.0
	cfg := model.ModelPricingConfig{Mode: model.ModelPricingModePerToken, Ratio: &ratio}
	require.NoError(t, model.UpsertModelPricingOverrideTx(model.DB, "pure-orphan-override", cfg, model.ModelPricingOverrideOriginLegacyOption))
	require.NoError(t, model.DB.Create(&model.OfficialModelPrice{
		Provider:        OfficialPricingProviderOpenAI,
		ModelName:       "catalog-model",
		SourceURL:       OfficialPricingOpenAIURL,
		ModelRatio:      1,
		CompletionRatio: 2,
		Active:          true,
	}).Error)

	core, err := BuildPricingResolver(PricingResolveOptions{IncludeOrphans: false})
	require.NoError(t, err)
	_, hasOrphan := core.Resolve("pure-orphan-override")
	assert.False(t, hasOrphan)
	_, hasCatalog := core.Resolve("catalog-model")
	assert.True(t, hasCatalog)

	all, err := BuildPricingResolver(PricingResolveOptions{IncludeOrphans: true})
	require.NoError(t, err)
	_, hasOrphan = all.Resolve("pure-orphan-override")
	assert.True(t, hasOrphan)
}
