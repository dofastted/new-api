package service

import (
	"context"
	"net/http"
	"testing"

	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func forceOfflineCatalogFetch(t *testing.T) {
	t.Helper()
	previous := GetHttpClient()
	SetHttpClientForTest(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, assert.AnError
	})})
	t.Cleanup(func() {
		SetHttpClientForTest(previous)
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSyncService_DryRunHasNoWrites(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	forceOfflineCatalogFetch(t)

	require.NoError(t, model.DB.Create(&model.OfficialModelPrice{
		Provider:        OfficialPricingProviderOpenAI,
		ModelName:       "gpt-dry-run-active",
		SourceURL:       OfficialPricingOpenAIURL,
		ModelRatio:      1.5,
		CompletionRatio: 2,
		Active:          true,
		SnapshotID:      "op_before_dry_run",
	}).Error)

	beforeRows, err := model.GetActiveOfficialPricingRows()
	require.NoError(t, err)
	beforeOverrides, err := model.GetAllModelPricingOverrides()
	require.NoError(t, err)
	beforeRevision, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)

	// Offline fetch with previous rows carries stale candidates; dry-run must not
	// mutate SSOT (active rows, overrides, revision, source baselines).
	result, err := RunCatalogSync(context.Background(), CatalogSyncRequest{
		Mode:    CatalogSyncModeDryRun,
		Trigger: "test",
	})
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, CatalogSyncStatusDryRun, result.Status)
	assert.Greater(t, result.CarriedCount, 0)

	afterRows, err := model.GetActiveOfficialPricingRows()
	require.NoError(t, err)
	afterOverrides, err := model.GetAllModelPricingOverrides()
	require.NoError(t, err)
	afterRevision, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)
	assert.Equal(t, len(beforeRows), len(afterRows))
	assert.Equal(t, len(beforeOverrides), len(afterOverrides))
	assert.Equal(t, beforeRevision, afterRevision)
	// Active snapshot id unchanged.
	assert.Equal(t, "op_before_dry_run", afterRows[0].SnapshotID)
}

func TestSyncService_MetadataOnlyUsesActiveSnapshot(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)

	require.NoError(t, model.DB.Create(&model.OfficialModelPrice{
		Provider:        OfficialPricingProviderOpenAI,
		ModelName:       "gpt-metadata-only-sync",
		SourceURL:       OfficialPricingOpenAIURL,
		ModelRatio:      1.25,
		CompletionRatio: 4,
		Active:          true,
		SnapshotID:      "op_meta_only",
	}).Error)

	result, err := RunCatalogSync(context.Background(), CatalogSyncRequest{
		Mode:    CatalogSyncModeMetadataOnly,
		Trigger: "test_metadata_only",
	})
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, CatalogSyncModeMetadataOnly, result.Mode)
	assert.Equal(t, CatalogSyncStatusSucceeded, result.Status)
	require.NotNil(t, result.MetadataSync)
	assert.Equal(t, 1, result.MetadataSync.CreatedModels)

	var synced model.Model
	require.NoError(t, model.DB.Where("model_name = ?", "gpt-metadata-only-sync").First(&synced).Error)
	assert.Equal(t, 1, synced.SyncOfficial)
}

func TestSyncService_NeverWritesManualOverride(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)

	manualRatio := 9.0
	cfg := model.ModelPricingConfig{
		Mode:  model.ModelPricingModePerToken,
		Ratio: &manualRatio,
	}
	require.NoError(t, model.UpsertModelPricingOverrideTx(model.DB, "manual-keep-model", cfg, model.ModelPricingOverrideOriginAdmin))

	require.NoError(t, model.DB.Create(&model.OfficialModelPrice{
		Provider:        OfficialPricingProviderOpenAI,
		ModelName:       "manual-keep-model",
		SourceURL:       OfficialPricingOpenAIURL,
		ModelRatio:      1,
		CompletionRatio: 2,
		Active:          true,
		SnapshotID:      "op_manual_keep",
	}).Error)

	before, err := model.GetAllModelPricingOverrides()
	require.NoError(t, err)
	require.Len(t, before, 1)

	result, err := RunCatalogSync(context.Background(), CatalogSyncRequest{
		Mode:    CatalogSyncModeMetadataOnly,
		Trigger: "test_manual_preserve",
	})
	require.NoError(t, err)
	require.NotNil(t, result)

	after, err := model.GetAllModelPricingOverrides()
	require.NoError(t, err)
	require.Len(t, after, 1)
	assert.Equal(t, before[0].ModelName, after[0].ModelName)
	assert.Equal(t, before[0].PricingConfig, after[0].PricingConfig)
}

func TestSyncService_UnsupportedMode(t *testing.T) {
	_, err := RunCatalogSync(context.Background(), CatalogSyncRequest{Mode: "nope"})
	require.Error(t, err)
}

func TestCatalogSyncModes_Phase3Contracts(t *testing.T) {
	t.Run("full", func(t *testing.T) {
		assert.Equal(t, "full", CatalogSyncModeFull)
	})
	t.Run("pricing-only", func(t *testing.T) {
		assert.Equal(t, "pricing-only", CatalogSyncModePricingOnly)
	})
	t.Run("metadata-only", func(t *testing.T) {
		assert.Equal(t, "metadata-only", CatalogSyncModeMetadataOnly)
	})
	t.Run("dry-run", func(t *testing.T) {
		assert.Equal(t, "dry-run", CatalogSyncModeDryRun)
	})
}
