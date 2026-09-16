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

func TestSyncService_DeprecatedModesNormalizeToFull(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	forceOfflineCatalogFetch(t)

	require.NoError(t, model.DB.Create(&model.OfficialModelPrice{
		Provider:        OfficialPricingProviderOpenAI,
		ModelName:       "gpt-mode-collapse",
		SourceURL:       OfficialPricingOpenAIURL,
		ModelRatio:      1.25,
		CompletionRatio: 4,
		Active:          true,
		SnapshotID:      "op_mode_collapse",
	}).Error)

	for _, mode := range []string{CatalogSyncModeMetadataOnly, CatalogSyncModePricingOnly} {
		result, err := RunCatalogSync(context.Background(), CatalogSyncRequest{
			Mode:    mode,
			Trigger: "test_mode_collapse",
			RunID:   "cr_mode_" + mode,
		})
		require.NoError(t, err, mode)
		require.NotNil(t, result, mode)
		assert.Equal(t, CatalogSyncModeFull, result.Mode, mode)
		assert.Equal(t, CatalogSyncStatusSucceeded, result.Status, mode)
	}
}

func TestSyncService_NeverWritesManualOverride(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	forceOfflineCatalogFetch(t)

	manualRatio := 9.0
	cfg, err := model.NormalizeCompleteModelPricingConfig(model.ModelPricingConfig{
		Mode:  model.ModelPricingModePerToken,
		Ratio: &manualRatio,
	})
	require.NoError(t, err)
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
		Mode:    CatalogSyncModeFull,
		Trigger: "test_manual_preserve",
		RunID:   "cr_manual_preserve",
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

func TestCatalogSyncModes_C3Contracts(t *testing.T) {
	t.Run("full", func(t *testing.T) {
		assert.Equal(t, "full", CatalogSyncModeFull)
	})
	t.Run("deprecated modes normalize to full", func(t *testing.T) {
		mode, err := normalizeCatalogSyncMode(CatalogSyncModePricingOnly, false)
		require.NoError(t, err)
		assert.Equal(t, CatalogSyncModeFull, mode)
		mode, err = normalizeCatalogSyncMode(CatalogSyncModeMetadataOnly, false)
		require.NoError(t, err)
		assert.Equal(t, CatalogSyncModeFull, mode)
	})
	t.Run("dry-run", func(t *testing.T) {
		assert.Equal(t, "dry-run", CatalogSyncModeDryRun)
	})
}

func TestCatalogSync_NoLegacyOfficialPricingSyncProducer(t *testing.T) {
	// Only catalog_sync may be newly enqueued. Historical official_pricing_sync
	// remains readable via DrainLegacy path; no dual-track flag remains.
	setupOfficialMetadataServiceTestDB(t)
	enqueue, err := EnqueueCatalogSync(CatalogSyncRequest{
		Mode:    CatalogSyncModeFull,
		Trigger: "c3_single_lease",
		RunID:   "cr_c3_lease",
	})
	require.NoError(t, err)
	require.NotNil(t, enqueue.Task)
	assert.Equal(t, model.SystemTaskTypeCatalogSync, enqueue.Task.Type)

	// Same request hash coalesces to the single active lease.
	again, err := EnqueueCatalogSync(CatalogSyncRequest{
		Mode:    CatalogSyncModeFull,
		Trigger: "c3_single_lease_2",
		RunID:   "cr_c3_lease_2",
	})
	require.NoError(t, err)
	assert.True(t, again.Resumed)
	assert.Equal(t, enqueue.Task.TaskID, again.Task.TaskID)

	status, err := GetCatalogSyncStatus(context.Background())
	require.NoError(t, err)
	assert.Equal(t, model.SystemTaskTypeCatalogSync, status.Coordinator)
}
