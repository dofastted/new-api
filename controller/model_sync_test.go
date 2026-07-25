package controller

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type modelSyncFailRoundTripper struct{}

func (modelSyncFailRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("offline official pricing fetch")
}

func forceOfflineOfficialPricingFetch(t *testing.T) {
	t.Helper()
	previous := service.GetHttpClient()
	service.SetHttpClientForTest(&http.Client{Transport: modelSyncFailRoundTripper{}})
	t.Cleanup(func() {
		service.SetHttpClientForTest(previous)
	})
}

func setupModelSyncControllerOfficialPricingDB(t *testing.T) {
	t.Helper()
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(
		&model.OfficialModelPrice{},
		&model.OfficialPricingSnapshot{},
		&model.ModelPricingOverride{},
		&model.Option{},
		&model.SystemTask{},
		&model.SystemTaskLock{},
	))
	require.NoError(t, model.EnsureCatalogFoundation())
	require.NoError(t, db.Exec("DELETE FROM official_model_prices").Error)
	require.NoError(t, db.Exec("DELETE FROM official_pricing_snapshots").Error)
}

func seedActiveOfficialModelPrice(t *testing.T, modelName string) {
	t.Helper()
	require.NoError(t, model.DB.Create(&model.OfficialModelPrice{
		Provider:        service.OfficialPricingProviderOpenAI,
		ModelName:       modelName,
		SourceURL:       service.OfficialPricingOpenAIURL,
		ModelRatio:      1.5,
		CompletionRatio: 2.5,
		Active:          true,
	}).Error)
}

func TestSyncUpstreamPreviewUsesSeededOfficialPricingRows(t *testing.T) {
	forceOfflineOfficialPricingFetch(t)
	setupModelSyncControllerOfficialPricingDB(t)
	seedActiveOfficialModelPrice(t, "gpt-preview-contract-test")

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/channel/sync-upstream-preview", nil)

	SyncUpstreamPreview(ctx)

	require.Equal(t, http.StatusOK, recorder.Code)
	var response struct {
		Success bool                                 `json:"success"`
		Message string                               `json:"message"`
		Data    service.OfficialModelMetadataPreview `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	assert.True(t, response.Success)
	assert.Empty(t, response.Message)
	assert.Equal(t, "official-pricing", response.Data.Source.Name)
	assert.Equal(t, 1, response.Data.Source.ModelCount)
	assert.Empty(t, response.Data.Conflicts)
	require.Len(t, response.Data.Missing, 1)
	assert.Equal(t, "gpt-preview-contract-test", response.Data.Missing[0].ModelName)
	assert.Equal(t, "OpenAI", response.Data.Missing[0].Vendor)
}

func TestSyncUpstreamModelsUsesSeededOfficialPricingRows(t *testing.T) {
	forceOfflineOfficialPricingFetch(t)
	setupModelSyncControllerOfficialPricingDB(t)
	seedActiveOfficialModelPrice(t, "gpt-sync-contract-test")

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/channel/sync-upstream-models", nil)
	ctx.Set("username", "root")

	SyncUpstreamModels(ctx)

	require.Equal(t, http.StatusOK, recorder.Code)
	var response struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
		Data    struct {
			Task    model.SystemTaskResponse `json:"task"`
			Run     *model.CatalogSyncRun    `json:"run"`
			Created bool                     `json:"created"`
			Resumed bool                     `json:"resumed"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	assert.True(t, response.Success, response.Message)
	assert.Empty(t, response.Message)
	assert.True(t, response.Data.Created)
	assert.False(t, response.Data.Resumed)
	assert.Equal(t, model.SystemTaskTypeCatalogSync, response.Data.Task.Type)
	assert.Equal(t, model.SystemTaskStatusPending, response.Data.Task.Status)
	require.NotNil(t, response.Data.Run)
	assert.Equal(t, service.CatalogSyncModeFull, response.Data.Run.Mode)
	assert.Equal(t, "legacy_models_sync_upstream", response.Data.Run.Trigger)
	assert.Equal(t, "root", response.Data.Run.RequestedBy)
	assert.Equal(t, model.CatalogSyncRunStatusPending, response.Data.Run.Status)

	// Write path is enqueue-only: no synchronous metadata mutation.
	var count int64
	require.NoError(t, model.DB.Model(&model.Model{}).Where("model_name = ?", "gpt-sync-contract-test").Count(&count).Error)
	assert.Equal(t, int64(0), count)
}
