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
	cfg := completePricingConfigForTest(t, model.ModelPricingConfig{Mode: model.ModelPricingModePerToken, Ratio: &ratio})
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
	assert.Equal(t, 0, report.DeletedCount)

	// Apply is fail-closed for every token / include_all_origins combination.
	for _, includeAll := range []bool{false, true} {
		for _, token := range []string{"", "wrong", "DELETE_ORPHAN_OVERRIDES"} {
			applied, applyErr := ApplyOrphanOverrideCleanup(token, includeAll)
			require.ErrorIs(t, applyErr, ErrOrphanOverrideCleanupApplyDisabled)
			assert.Nil(t, applied)
		}
	}

	remaining, err := model.GetAllModelPricingOverrides()
	require.NoError(t, err)
	names := map[string]struct{}{}
	for _, item := range remaining {
		names[item.ModelName] = struct{}{}
	}
	_, hasOrphan := names["orphan-legacy-model"]
	assert.True(t, hasOrphan, "fail-closed apply must not delete candidates")
	_, hasKeep := names["keep-registry-model"]
	assert.True(t, hasKeep)
	_, hasAdmin := names["orphan-admin-model"]
	assert.True(t, hasAdmin)
	assert.Equal(t, 3, len(names))
}

func TestApplyOrphanOverrideCleanupFailClosedNeverDeletes(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)

	ratio := 4.0
	cfg := completePricingConfigForTest(t, model.ModelPricingConfig{Mode: model.ModelPricingModePerToken, Ratio: &ratio})
	require.NoError(t, model.UpsertModelPricingOverrideTx(model.DB, "pure-orphan-a", cfg, model.ModelPricingOverrideOriginLegacyOption))
	require.NoError(t, model.UpsertModelPricingOverrideTx(model.DB, "pure-orphan-b", cfg, model.ModelPricingOverrideOriginAdmin))

	plan, err := PlanOrphanOverrideCleanup(true)
	require.NoError(t, err)
	require.GreaterOrEqual(t, plan.CandidateCount, 2)

	before, err := model.GetAllModelPricingOverrides()
	require.NoError(t, err)
	require.Len(t, before, 2)

	cases := []struct {
		token      string
		includeAll bool
	}{
		{token: "", includeAll: false},
		{token: "", includeAll: true},
		{token: "DELETE_ORPHAN_OVERRIDES", includeAll: false},
		{token: "DELETE_ORPHAN_OVERRIDES", includeAll: true},
		{token: "yes", includeAll: true},
	}
	for _, tc := range cases {
		applied, applyErr := ApplyOrphanOverrideCleanup(tc.token, tc.includeAll)
		require.ErrorIs(t, applyErr, ErrOrphanOverrideCleanupApplyDisabled)
		assert.Nil(t, applied)
	}

	after, err := model.GetAllModelPricingOverrides()
	require.NoError(t, err)
	assert.Len(t, after, 2)
	assert.Equal(t, 0, countDeletedOrphans(before, after))
}

func countDeletedOrphans(before, after []model.ModelPricingOverride) int {
	remaining := make(map[string]struct{}, len(after))
	for _, item := range after {
		remaining[item.ModelName] = struct{}{}
	}
	deleted := 0
	for _, item := range before {
		if _, ok := remaining[item.ModelName]; !ok {
			deleted++
		}
	}
	return deleted
}

func TestBuildPricingResolverHidesOrphansWhenRequested(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	ratio := 3.0
	cfg := completePricingConfigForTest(t, model.ModelPricingConfig{Mode: model.ModelPricingModePerToken, Ratio: &ratio})
	require.NoError(t, model.UpsertModelPricingOverrideTx(model.DB, "pure-orphan-override", cfg, model.ModelPricingOverrideOriginLegacyOption))
	require.NoError(t, model.DB.Create(&model.OfficialModelPrice{
		SnapshotID:      "op_orphan_resolver",
		Provider:        OfficialPricingProviderOpenAI,
		ModelName:       "catalog-model",
		SourceURL:       OfficialPricingOpenAIURL,
		ModelRatio:      1,
		CompletionRatio: 2,
		Active:          true,
	}).Error)
	require.NoError(t, model.DB.Model(&model.PricingRuntimeState{}).
		Where("id = ?", model.PricingRuntimeStateSingletonID).
		Update("active_official_snapshot_id", "op_orphan_resolver").Error)
	require.NoError(t, model.RefreshPricingRuntime())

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
