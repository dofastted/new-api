package controller

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/pricingruntime"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type modelPricingControllerResponse struct {
	Success bool              `json:"success"`
	Message string            `json:"message"`
	Data    ModelMetaResponse `json:"data"`
}

type modelMetaListControllerResponse struct {
	Success bool `json:"success"`
	Data    struct {
		Items []ModelMetaResponse `json:"items"`
	} `json:"data"`
}

type modelPricingOptionResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
}

func setupModelPricingControllerTestDB(t *testing.T) *gorm.DB {
	t.Helper()

	previousStore := pricingruntime.Global.SnapshotForTest()
	pricingruntime.Global.ClearForTest()
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(
		&model.ModelPricingOverride{},
		&model.OfficialPricingSnapshot{},
		&model.OfficialModelPrice{},
		&model.Option{},
		&model.SystemTask{},
		&model.SystemTaskLock{},
	))
	require.NoError(t, model.EnsureCatalogFoundation())
	t.Cleanup(func() {
		ratio_setting.ReplaceModelMetadataPricing(nil)
		ratio_setting.ReplaceOfficialPricing(nil, false)
		model.InvalidatePricingCache()
		pricingruntime.Global.RestoreForTest(previousStore)
	})
	return db
}

func modelPricingControllerBody(t *testing.T, item model.Model) *bytes.Reader {
	t.Helper()
	payload, err := common.Marshal(item)
	require.NoError(t, err)
	return bytes.NewReader(payload)
}

func invokeModelPricingController(t *testing.T, method string, target string, body *bytes.Reader, params gin.Params, handler gin.HandlerFunc) *httptest.ResponseRecorder {
	t.Helper()

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	if body == nil {
		ctx.Request = httptest.NewRequest(method, target, nil)
	} else {
		ctx.Request = httptest.NewRequest(method, target, body)
	}
	ctx.Request.Header.Set("Content-Type", "application/json")
	ctx.Params = params
	handler(ctx)
	return recorder
}

func parseModelPricingControllerResponse(t *testing.T, recorder *httptest.ResponseRecorder) modelPricingControllerResponse {
	t.Helper()
	var response modelPricingControllerResponse
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	return response
}

func seedModelPricingControllerOfficialPrice(t *testing.T, modelName string, ratio float64, completionRatio float64) {
	t.Helper()
	state, err := model.GetPricingRuntimeState()
	require.NoError(t, err)
	require.NotNil(t, state)
	revision := state.Revision + 1
	snapshotID := model.NewOfficialPricingSnapshotID()
	require.NoError(t, model.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(&model.OfficialPricingSnapshot{
			SnapshotID:   snapshotID,
			Status:       model.OfficialPricingSnapshotStatusSucceeded,
			Sources:      "controller-test",
			EntriesCount: 1,
		}).Error; err != nil {
			return err
		}
		if err := tx.Create(&model.OfficialModelPrice{
			SnapshotID:      snapshotID,
			Provider:        "test",
			ModelName:       modelName,
			ModelRatio:      ratio,
			CompletionRatio: completionRatio,
			Lifecycle:       model.OfficialPriceLifecycleFresh,
		}).Error; err != nil {
			return err
		}
		return tx.Model(&model.PricingRuntimeState{}).
			Where("id = ?", model.PricingRuntimeStateSingletonID).
			Updates(map[string]any{
				"active_official_snapshot_id": snapshotID,
				"revision":                    revision,
			}).Error
	}))
	gen, err := model.BuildShadowPricingGenerationExact(revision, snapshotID)
	require.NoError(t, err)
	require.NoError(t, model.PublishShadowPricingGeneration(gen))
}

func publishModelPricingControllerEmptyGeneration(t *testing.T) {
	t.Helper()
	state, err := model.GetPricingRuntimeState()
	require.NoError(t, err)
	require.NotNil(t, state)
	revision := state.Revision + 1
	require.NoError(t, model.DB.Model(&model.PricingRuntimeState{}).
		Where("id = ?", model.PricingRuntimeStateSingletonID).
		Updates(map[string]any{
			"active_official_snapshot_id": "",
			"revision":                    revision,
		}).Error)
	gen, err := model.BuildShadowPricingGenerationExact(revision, "")
	require.NoError(t, err)
	require.NoError(t, model.PublishShadowPricingGeneration(gen))
}

func completeModelPricingControllerConfig(t *testing.T, cfg model.ModelPricingConfig) model.ModelPricingConfig {
	t.Helper()
	complete, err := model.NormalizeCompleteModelPricingConfig(cfg)
	require.NoError(t, err)
	return complete
}

func TestCreateModelMetaCreatesManualPricingOverride(t *testing.T) {
	setupModelPricingControllerTestDB(t)
	pricingConfig := `{"mode":"per-token","ratio":3,"completion_ratio":5}`

	recorder := invokeModelPricingController(t, http.MethodPost, "/api/model-meta", modelPricingControllerBody(t, model.Model{
		ModelName:     "controller-create-manual-price",
		Description:   "manual price created with model",
		PricingConfig: pricingConfig,
		Status:        1,
		SyncOfficial:  1,
	}), nil, CreateModelMeta)

	require.Equal(t, http.StatusOK, recorder.Code)
	response := parseModelPricingControllerResponse(t, recorder)
	assert.True(t, response.Success)
	assert.Empty(t, response.Message)
	assert.NotContains(t, recorder.Body.String(), `"sync_official"`, "legacy ownership flag must not be exposed by the API")

	var persisted model.Model
	require.NoError(t, model.DB.Where("model_name = ?", "controller-create-manual-price").First(&persisted).Error)
	assert.Empty(t, persisted.PricingConfig, "model metadata must not retain a manual pricing source")
	assert.Zero(t, persisted.SyncOfficial, "new model metadata must be stored as local-owned")

	var override model.ModelPricingOverride
	require.NoError(t, model.DB.Where("model_name = ?", persisted.ModelName).First(&override).Error)
	assert.Equal(t, model.ModelPricingOverrideOriginAdmin, override.Origin)
	config, valid, err := model.ParseModelPricingConfig(override.PricingConfig)
	require.NoError(t, err)
	require.True(t, valid)
	require.NotNil(t, config.Ratio)
	assert.Equal(t, 3.0, *config.Ratio)
	require.NotNil(t, config.CompletionRatio)
	assert.Equal(t, 5.0, *config.CompletionRatio)
}

func TestUpdateModelMetaOnlyOfficialAuthoritySuppressesUnchangedOverride(t *testing.T) {
	tests := []struct {
		name              string
		modelName         string
		pricingConfig     string
		wantOverrideCount int64
		seed              func(t *testing.T, db *gorm.DB, modelName string)
	}{
		{
			name:              "official price preserves official authority",
			modelName:         "controller-official-unchanged-price",
			pricingConfig:     `{"mode":"per-token","ratio":2,"completion_ratio":4}`,
			wantOverrideCount: 0,
			seed: func(t *testing.T, _ *gorm.DB, modelName string) {
				seedModelPricingControllerOfficialPrice(t, modelName, 2, 4)
			},
		},
		{
			name:              "legacy fallback is not authority",
			modelName:         "controller-fallback-becomes-local",
			pricingConfig:     `{"mode":"per-token","ratio":2}`,
			wantOverrideCount: 1,
			seed: func(t *testing.T, db *gorm.DB, modelName string) {
				previousModelRatio := ratio_setting.ModelRatio2JSONString()
				t.Cleanup(func() {
					require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(previousModelRatio))
				})
				fallbackRatio := `{"` + modelName + `":2}`
				require.NoError(t, db.Create(&model.Option{Key: "ModelRatio", Value: fallbackRatio}).Error)
				require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(fallbackRatio))
				publishModelPricingControllerEmptyGeneration(t)
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			db := setupModelPricingControllerTestDB(t)
			existing := model.Model{
				ModelName:    test.modelName,
				Description:  "before metadata edit",
				Status:       1,
				SyncOfficial: 1,
			}
			require.NoError(t, existing.Insert())
			test.seed(t, db, existing.ModelName)

			recorder := invokeModelPricingController(t, http.MethodPut, "/api/model-meta", modelPricingControllerBody(t, model.Model{
				Id:            existing.Id,
				ModelName:     existing.ModelName,
				Description:   "metadata changed without changing submitted price",
				PricingConfig: test.pricingConfig,
				Status:        1,
				SyncOfficial:  1,
			}), nil, UpdateModelMeta)

			require.Equal(t, http.StatusOK, recorder.Code)
			response := parseModelPricingControllerResponse(t, recorder)
			assert.True(t, response.Success)
			assert.Empty(t, response.Message)

			var overrides []model.ModelPricingOverride
			require.NoError(t, db.Where("model_name = ?", existing.ModelName).Find(&overrides).Error)
			require.Len(t, overrides, int(test.wantOverrideCount))
			if test.wantOverrideCount > 0 {
				cfg, valid, err := model.ParseModelPricingConfig(overrides[0].PricingConfig)
				require.NoError(t, err)
				require.True(t, valid)
				require.NoError(t, model.ValidateCompleteModelPricingConfig(cfg))
				assert.Equal(t, model.ModelPricingOverrideOriginAdmin, overrides[0].Origin)
			}

			var persisted model.Model
			require.NoError(t, db.First(&persisted, existing.Id).Error)
			assert.Equal(t, "metadata changed without changing submitted price", persisted.Description)
			assert.Empty(t, persisted.PricingConfig)
		})
	}
}

func TestUpdateModelMetaChangesPriceAndDetailReportsManualAuthority(t *testing.T) {
	setupModelPricingControllerTestDB(t)
	existing := model.Model{
		ModelName:    "controller-update-manual-price",
		Description:  "before edit",
		Status:       1,
		SyncOfficial: 1,
	}
	require.NoError(t, existing.Insert())
	seedModelPricingControllerOfficialPrice(t, existing.ModelName, 2, 4)
	pricingConfig := `{"mode":"per-token","ratio":7,"completion_ratio":9}`

	updateRecorder := invokeModelPricingController(t, http.MethodPut, "/api/model-meta", modelPricingControllerBody(t, model.Model{
		Id:            existing.Id,
		ModelName:     existing.ModelName,
		Description:   "metadata and price changed together",
		PricingConfig: pricingConfig,
		Status:        1,
		SyncOfficial:  1,
	}), nil, UpdateModelMeta)

	require.Equal(t, http.StatusOK, updateRecorder.Code)
	updateResponse := parseModelPricingControllerResponse(t, updateRecorder)
	assert.True(t, updateResponse.Success)
	assert.Empty(t, updateResponse.Message)

	var persisted model.Model
	require.NoError(t, model.DB.First(&persisted, existing.Id).Error)
	assert.Equal(t, "metadata and price changed together", persisted.Description)
	assert.Empty(t, persisted.PricingConfig)
	assert.Zero(t, persisted.SyncOfficial, "metadata updates must ignore the legacy ownership flag")
	var override model.ModelPricingOverride
	require.NoError(t, model.DB.Where("model_name = ?", existing.ModelName).First(&override).Error)

	detailRecorder := invokeModelPricingController(t, http.MethodGet, "/api/model-meta/1", nil, gin.Params{{Key: "id", Value: "1"}}, GetModelMeta)
	require.Equal(t, http.StatusOK, detailRecorder.Code)
	detailResponse := parseModelPricingControllerResponse(t, detailRecorder)
	assert.True(t, detailResponse.Success)
	assert.Empty(t, detailResponse.Message)
	assert.Equal(t, model.AuthorityLevelLocal, detailResponse.Data.AuthorityLevel)
	assert.NotContains(t, detailRecorder.Body.String(), `"sync_official"`, "legacy ownership flag must not be exposed by the API")
	assert.Equal(t, model.AuthorityLevelManual, detailResponse.Data.PricingAuthority)

	effective, valid, err := model.ParseModelPricingConfig(detailResponse.Data.PricingConfig)
	require.NoError(t, err)
	require.True(t, valid)
	require.NotNil(t, effective.Ratio)
	assert.Equal(t, 7.0, *effective.Ratio)
	require.NotNil(t, effective.CompletionRatio)
	assert.Equal(t, 9.0, *effective.CompletionRatio)
}

func TestUpdateModelMetaClearingManualPriceRestoresOfficialAuthority(t *testing.T) {
	setupModelPricingControllerTestDB(t)
	existing := model.Model{
		ModelName:    "controller-restore-official-price",
		Description:  "manual override exists",
		Status:       1,
		SyncOfficial: 1,
	}
	require.NoError(t, existing.Insert())
	seedModelPricingControllerOfficialPrice(t, existing.ModelName, 2, 4)

	manualRatio := 7.0
	manualCompletion := 9.0
	manualConfig := completeModelPricingControllerConfig(t, model.ModelPricingConfig{
		Mode:            model.ModelPricingModePerToken,
		Ratio:           &manualRatio,
		CompletionRatio: &manualCompletion,
	})
	require.NoError(t, model.DB.Transaction(func(tx *gorm.DB) error {
		return model.UpsertModelPricingOverrideTx(tx, existing.ModelName, manualConfig, model.ModelPricingOverrideOriginAdmin)
	}))
	require.NoError(t, model.RefreshPricingRuntime())

	updateRecorder := invokeModelPricingController(t, http.MethodPut, "/api/model-meta", modelPricingControllerBody(t, model.Model{
		Id:           existing.Id,
		ModelName:    existing.ModelName,
		Description:  "manual override cleared",
		Status:       1,
		SyncOfficial: 1,
	}), nil, UpdateModelMeta)

	require.Equal(t, http.StatusOK, updateRecorder.Code)
	updateResponse := parseModelPricingControllerResponse(t, updateRecorder)
	assert.True(t, updateResponse.Success)
	assert.Empty(t, updateResponse.Message)

	var overrideCount int64
	require.NoError(t, model.DB.Model(&model.ModelPricingOverride{}).Where("model_name = ?", existing.ModelName).Count(&overrideCount).Error)
	assert.Zero(t, overrideCount)

	detailRecorder := invokeModelPricingController(t, http.MethodGet, "/api/model-meta/1", nil, gin.Params{{Key: "id", Value: "1"}}, GetModelMeta)
	require.Equal(t, http.StatusOK, detailRecorder.Code)
	detailResponse := parseModelPricingControllerResponse(t, detailRecorder)
	assert.True(t, detailResponse.Success)
	assert.Equal(t, model.AuthorityLevelOfficial, detailResponse.Data.PricingAuthority)
	effective, valid, err := model.ParseModelPricingConfig(detailResponse.Data.PricingConfig)
	require.NoError(t, err)
	require.True(t, valid)
	require.NotNil(t, effective.Ratio)
	assert.Equal(t, 2.0, *effective.Ratio)
}

func TestUpdateOptionRejectsLegacyModelPricingKeysWithoutPersisting(t *testing.T) {
	pricingKeys := []string{
		"ModelPrice",
		"ModelRatio",
		"CompletionRatio",
		"CacheRatio",
		"CreateCacheRatio",
		"ImageRatio",
		"AudioRatio",
		"AudioCompletionRatio",
	}

	for _, key := range pricingKeys {
		t.Run(key, func(t *testing.T) {
			db := setupModelPricingControllerTestDB(t)
			payload, err := common.Marshal(OptionUpdateRequest{Key: key, Value: `{"controller-option-rejected":7}`})
			require.NoError(t, err)

			recorder := invokeModelPricingController(t, http.MethodPut, "/api/option", bytes.NewReader(payload), nil, UpdateOption)
			require.Equal(t, http.StatusOK, recorder.Code)
			var response modelPricingOptionResponse
			require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
			assert.False(t, response.Success)
			assert.Contains(t, response.Message, "模型价格配置已迁移")

			var count int64
			require.NoError(t, db.Model(&model.Option{}).Where("key = ?", key).Count(&count).Error)
			assert.Zero(t, count, "rejected pricing options must not become a second persisted authority")
		})
	}
}

func TestDeleteModelMetaRemovesManualOverrideBeforeSameNameRecreation(t *testing.T) {
	setupModelPricingControllerTestDB(t)
	existing := model.Model{
		ModelName:    "controller-delete-manual-override",
		Description:  "model to remove",
		Status:       1,
		SyncOfficial: 1,
	}
	require.NoError(t, existing.Insert())
	manualRatio := 7.0
	manualConfig := completeModelPricingControllerConfig(t, model.ModelPricingConfig{
		Mode:  model.ModelPricingModePerToken,
		Ratio: &manualRatio,
	})
	require.NoError(t, model.DB.Transaction(func(tx *gorm.DB) error {
		return model.UpsertModelPricingOverrideTx(tx, existing.ModelName, manualConfig, model.ModelPricingOverrideOriginAdmin)
	}))

	deleteRecorder := invokeModelPricingController(t, http.MethodDelete, "/api/model-meta/"+strconv.Itoa(existing.Id), nil, gin.Params{{Key: "id", Value: strconv.Itoa(existing.Id)}}, DeleteModelMeta)
	require.Equal(t, http.StatusOK, deleteRecorder.Code)
	deleteResponse := parseModelPricingControllerResponse(t, deleteRecorder)
	assert.True(t, deleteResponse.Success)

	var overrideCount int64
	require.NoError(t, model.DB.Model(&model.ModelPricingOverride{}).Where("model_name = ?", existing.ModelName).Count(&overrideCount).Error)
	assert.Zero(t, overrideCount)

	recreateRecorder := invokeModelPricingController(t, http.MethodPost, "/api/model-meta", modelPricingControllerBody(t, model.Model{
		ModelName:    existing.ModelName,
		Description:  "same name, no manual price",
		Status:       1,
		SyncOfficial: 1,
	}), nil, CreateModelMeta)
	require.Equal(t, http.StatusOK, recreateRecorder.Code)
	recreateResponse := parseModelPricingControllerResponse(t, recreateRecorder)
	assert.True(t, recreateResponse.Success)

	var recreated model.Model
	require.NoError(t, model.DB.Where("model_name = ?", existing.ModelName).First(&recreated).Error)
	require.NoError(t, model.DB.Model(&model.ModelPricingOverride{}).Where("model_name = ?", existing.ModelName).Count(&overrideCount).Error)
	assert.Zero(t, overrideCount)

	detailRecorder := invokeModelPricingController(t, http.MethodGet, "/api/model-meta/"+strconv.Itoa(recreated.Id), nil, gin.Params{{Key: "id", Value: strconv.Itoa(recreated.Id)}}, GetModelMeta)
	require.Equal(t, http.StatusOK, detailRecorder.Code)
	detailResponse := parseModelPricingControllerResponse(t, detailRecorder)
	assert.True(t, detailResponse.Success)
	assert.NotEqual(t, model.AuthorityLevelManual, detailResponse.Data.PricingAuthority)
}

func TestModelPricingConflictAcknowledgementAPIFlow(t *testing.T) {
	setupModelPricingControllerTestDB(t)
	modelName := "controller-pricing-conflict"
	seedModelPricingControllerOfficialPrice(t, modelName, 1, 2)

	marshalBody := func(value any) *bytes.Reader {
		t.Helper()
		payload, err := common.Marshal(value)
		require.NoError(t, err)
		return bytes.NewReader(payload)
	}
	listPricing := func() []service.ModelPricingView {
		t.Helper()
		recorder := invokeModelPricingController(t, http.MethodGet, "/api/model-pricing", nil, nil, ListModelPricing)
		require.Equal(t, http.StatusOK, recorder.Code)
		var response struct {
			Success bool                       `json:"success"`
			Message string                     `json:"message"`
			Data    []service.ModelPricingView `json:"data"`
		}
		require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
		require.True(t, response.Success, response.Message)
		return response.Data
	}
	findPricing := func(items []service.ModelPricingView) service.ModelPricingView {
		t.Helper()
		for _, item := range items {
			if item.ModelName == modelName {
				return item
			}
		}
		require.FailNow(t, "pricing view not found")
		return service.ModelPricingView{}
	}

	manualRatio := 4.0
	manualCompletionRatio := 8.0
	upsertRecorder := invokeModelPricingController(t, http.MethodPut, "/api/model-pricing", marshalBody(map[string]any{
		"upserts": []service.ModelPricingMutation{{
			ModelName: modelName,
			Config: model.ModelPricingConfig{
				Mode:            model.ModelPricingModePerToken,
				Ratio:           &manualRatio,
				CompletionRatio: &manualCompletionRatio,
			},
		}},
	}), nil, SaveModelPricing)
	require.Equal(t, http.StatusOK, upsertRecorder.Code)

	seedModelPricingControllerOfficialPrice(t, modelName, 3, 2)
	view := findPricing(listPricing())
	require.True(t, view.PricingConflict)
	require.NotEmpty(t, view.OfficialConfigHash)
	require.NotNil(t, view.EffectiveConfig.Ratio)
	assert.Equal(t, manualRatio, *view.EffectiveConfig.Ratio)

	acknowledgeRecorder := invokeModelPricingController(t, http.MethodPut, "/api/model-pricing", marshalBody(map[string]any{
		"acknowledge": []map[string]any{{
			"model_name":           modelName,
			"official_config_hash": view.OfficialConfigHash,
		}},
	}), nil, SaveModelPricing)
	require.Equal(t, http.StatusOK, acknowledgeRecorder.Code)
	var acknowledgeResponse struct {
		Success bool                            `json:"success"`
		Message string                          `json:"message"`
		Data    service.ModelPricingBatchResult `json:"data"`
	}
	require.NoError(t, common.Unmarshal(acknowledgeRecorder.Body.Bytes(), &acknowledgeResponse))
	require.True(t, acknowledgeResponse.Success, acknowledgeResponse.Message)
	assert.Equal(t, 1, acknowledgeResponse.Data.Acknowledged)
	assert.False(t, findPricing(listPricing()).PricingConflict)

	seedModelPricingControllerOfficialPrice(t, modelName, 5, 2)
	assert.True(t, findPricing(listPricing()).PricingConflict)

	restoreRecorder := invokeModelPricingController(t, http.MethodPut, "/api/model-pricing", marshalBody(map[string]any{
		"restore": []string{modelName},
	}), nil, SaveModelPricing)
	require.Equal(t, http.StatusOK, restoreRecorder.Code)
	view = findPricing(listPricing())
	assert.Equal(t, model.AuthorityLevelOfficial, view.Authority)
	assert.False(t, view.PricingConflict)
	require.NotNil(t, view.EffectiveConfig.Ratio)
	assert.Equal(t, 5.0, *view.EffectiveConfig.Ratio)
}

func TestModelMetaDTOContractAndContentHash(t *testing.T) {
	setupModelPricingControllerTestDB(t)
	const modelName = "controller-meta-dto-hash"

	// Extra non-allowlisted fields must be ignored by the mutation DTO.
	createPayload := map[string]any{
		"model_name":        modelName,
		"description":       "dto local metadata",
		"status":            1,
		"name_rule":         0,
		"sync_official":     1,
		"authority_level":   "official",
		"pricing_authority": "manual",
		"pricing_config":    `{"mode":"per-token","ratio":3,"completion_ratio":5}`,
		"bound_channels":    []map[string]any{{"name": "ignored", "type": 1}},
		"created_time":      17,
		"updated_time":      23,
		"matched_models":    []string{"ignored-runtime-model"},
		"matched_count":     1,
	}
	body, err := common.Marshal(createPayload)
	require.NoError(t, err)

	createRecorder := invokeModelPricingController(t, http.MethodPost, "/api/model-meta", bytes.NewReader(body), nil, CreateModelMeta)
	require.Equal(t, http.StatusOK, createRecorder.Code)
	createResponse := parseModelPricingControllerResponse(t, createRecorder)
	require.True(t, createResponse.Success)
	assert.Equal(t, model.MetadataSourceLocal, createResponse.Data.Source)
	assert.Equal(t, model.AuthorityLevelLocal, createResponse.Data.AuthorityLevel)
	assert.Regexp(t, `^[0-9a-f]{64}$`, createResponse.Data.ContentHash)
	assert.NotZero(t, createResponse.Data.UpdatedTime)
	assert.NotEqual(t, int64(17), createResponse.Data.CreatedTime)
	assert.NotEqual(t, int64(23), createResponse.Data.UpdatedTime)
	assert.Empty(t, createResponse.Data.BoundChannels)
	assert.Empty(t, createResponse.Data.MatchedModels)
	assert.Zero(t, createResponse.Data.MatchedCount)
	assert.NotContains(t, createRecorder.Body.String(), `"sync_official"`)
	createHash := createResponse.Data.ContentHash

	var persisted model.Model
	require.NoError(t, model.DB.Where("model_name = ?", modelName).First(&persisted).Error)
	assert.Zero(t, persisted.SyncOfficial)
	assert.Empty(t, persisted.PricingConfig)
	persistedHash, err := persisted.MetadataContentHash()
	require.NoError(t, err)
	assert.Equal(t, persistedHash, createHash)
	assert.NotEqual(t, persisted.Endpoints, createResponse.Data.Endpoints, "runtime endpoint fallback should remain visible in the response")
	runtimeProjection := persisted
	runtimeProjection.Endpoints = createResponse.Data.Endpoints
	runtimeProjectionHash, err := runtimeProjection.MetadataContentHash()
	require.NoError(t, err)
	assert.NotEqual(t, runtimeProjectionHash, createHash, "runtime endpoint fallback must not replace persisted endpoints in content_hash")

	listRecorder := invokeModelPricingController(t, http.MethodGet, "/api/model-meta?page=1&page_size=10", nil, nil, GetAllModelsMeta)
	require.Equal(t, http.StatusOK, listRecorder.Code)
	var listResponse modelMetaListControllerResponse
	require.NoError(t, common.Unmarshal(listRecorder.Body.Bytes(), &listResponse))
	require.True(t, listResponse.Success)
	require.Len(t, listResponse.Data.Items, 1)
	assert.Equal(t, createHash, listResponse.Data.Items[0].ContentHash)
	assert.Equal(t, model.MetadataSourceLocal, listResponse.Data.Items[0].Source)
	assert.NotContains(t, listRecorder.Body.String(), `"sync_official"`)

	searchRecorder := invokeModelPricingController(t, http.MethodGet, "/api/model-meta/search?keyword="+modelName+"&page=1&page_size=10", nil, nil, SearchModelsMeta)
	require.Equal(t, http.StatusOK, searchRecorder.Code)
	var searchResponse modelMetaListControllerResponse
	require.NoError(t, common.Unmarshal(searchRecorder.Body.Bytes(), &searchResponse))
	require.True(t, searchResponse.Success)
	require.Len(t, searchResponse.Data.Items, 1)
	assert.Equal(t, createHash, searchResponse.Data.Items[0].ContentHash)
	assert.Equal(t, model.AuthorityLevelLocal, searchResponse.Data.Items[0].AuthorityLevel)

	// Pricing-only change must keep metadata content_hash stable.
	updatePayload := map[string]any{
		"id":             persisted.Id,
		"model_name":     persisted.ModelName,
		"description":    "dto local metadata",
		"status":         1,
		"name_rule":      0,
		"sync_official":  1,
		"pricing_config": `{"mode":"per-token","ratio":8,"completion_ratio":9}`,
	}
	updateBody, err := common.Marshal(updatePayload)
	require.NoError(t, err)
	updateRecorder := invokeModelPricingController(t, http.MethodPut, "/api/model-meta", bytes.NewReader(updateBody), nil, UpdateModelMeta)
	require.Equal(t, http.StatusOK, updateRecorder.Code)
	updateResponse := parseModelPricingControllerResponse(t, updateRecorder)
	require.True(t, updateResponse.Success)
	assert.Equal(t, createHash, updateResponse.Data.ContentHash)
	assert.Equal(t, model.MetadataSourceLocal, updateResponse.Data.Source)
	assert.Equal(t, model.AuthorityLevelLocal, updateResponse.Data.AuthorityLevel)

	detailRecorder := invokeModelPricingController(t, http.MethodGet, "/api/model-meta/"+strconv.Itoa(persisted.Id), nil, gin.Params{{Key: "id", Value: strconv.Itoa(persisted.Id)}}, GetModelMeta)
	require.Equal(t, http.StatusOK, detailRecorder.Code)
	detailResponse := parseModelPricingControllerResponse(t, detailRecorder)
	require.True(t, detailResponse.Success)
	assert.Equal(t, createHash, detailResponse.Data.ContentHash)
	assert.Equal(t, model.AuthorityLevelManual, detailResponse.Data.PricingAuthority)
	assert.NotContains(t, detailRecorder.Body.String(), `"sync_official"`)
	updatedTimeBeforeStatus := detailResponse.Data.UpdatedTime - 1
	require.NoError(t, model.DB.Model(&model.Model{}).Where("id = ?", persisted.Id).Update("updated_time", updatedTimeBeforeStatus).Error)
	var persistedBeforeStatus model.Model
	require.NoError(t, model.DB.First(&persistedBeforeStatus, persisted.Id).Error)
	require.Equal(t, updatedTimeBeforeStatus, persistedBeforeStatus.UpdatedTime)

	// Status-only success also uses the DTO and changes only local status metadata.
	statusPayload, err := common.Marshal(map[string]any{
		"id":             persisted.Id,
		"status":         0,
		"description":    "must remain unchanged",
		"sync_official":  1,
		"pricing_config": `{"mode":"per-token","ratio":99}`,
	})
	require.NoError(t, err)
	statusRecorder := invokeModelPricingController(t, http.MethodPut, "/api/model-meta?status_only=true", bytes.NewReader(statusPayload), nil, UpdateModelMeta)
	require.Equal(t, http.StatusOK, statusRecorder.Code)
	statusResponse := parseModelPricingControllerResponse(t, statusRecorder)
	require.True(t, statusResponse.Success)
	assert.Equal(t, model.MetadataSourceLocal, statusResponse.Data.Source)
	assert.Equal(t, model.AuthorityLevelLocal, statusResponse.Data.AuthorityLevel)
	assert.Equal(t, "dto local metadata", statusResponse.Data.Description)
	assert.Zero(t, statusResponse.Data.Status)
	assert.NotEqual(t, createHash, statusResponse.Data.ContentHash)
	assert.Equal(t, model.AuthorityLevelManual, statusResponse.Data.PricingAuthority)
	var persistedAfterStatus model.Model
	require.NoError(t, model.DB.First(&persistedAfterStatus, persisted.Id).Error)
	assert.Equal(t, statusResponse.Data.UpdatedTime, persistedAfterStatus.UpdatedTime)
	assert.Greater(t, statusResponse.Data.UpdatedTime, persistedBeforeStatus.UpdatedTime)

	// Local metadata change must rotate content_hash.
	metaPayload := map[string]any{
		"id":             persisted.Id,
		"model_name":     persisted.ModelName,
		"description":    "dto local metadata changed",
		"status":         1,
		"name_rule":      0,
		"pricing_config": `{"mode":"per-token","ratio":8,"completion_ratio":9}`,
	}
	metaBody, err := common.Marshal(metaPayload)
	require.NoError(t, err)
	metaRecorder := invokeModelPricingController(t, http.MethodPut, "/api/model-meta", bytes.NewReader(metaBody), nil, UpdateModelMeta)
	require.Equal(t, http.StatusOK, metaRecorder.Code)
	metaResponse := parseModelPricingControllerResponse(t, metaRecorder)
	require.True(t, metaResponse.Success)
	assert.NotEqual(t, createHash, metaResponse.Data.ContentHash)
	assert.Equal(t, "dto local metadata changed", metaResponse.Data.Description)
}

func TestModelMetadataContentHashFieldContract(t *testing.T) {
	base := model.Model{
		ModelName:   "hash-field-contract",
		Description: "local description",
		Icon:        "local-icon",
		Tags:        "chat,text",
		VendorID:    7,
		Endpoints:   `{"openai":"/v1/chat/completions"}`,
		Status:      1,
		NameRule:    model.NameRuleExact,
	}
	baseHash, err := base.MetadataContentHash()
	require.NoError(t, err)
	assert.Regexp(t, `^[0-9a-f]{64}$`, baseHash)

	nonMetadata := base
	nonMetadata.Id = 99
	nonMetadata.PricingConfig = `{"mode":"per-token","ratio":9}`
	nonMetadata.SyncOfficial = 1
	nonMetadata.CreatedTime = 101
	nonMetadata.UpdatedTime = 202
	nonMetadata.AuthorityLevel = model.AuthorityLevelOfficial
	nonMetadata.PricingAuthority = model.AuthorityLevelManual
	nonMetadata.PricingOfficialStale = true
	nonMetadata.PricingOfficialLastConfirmedAt = 303
	nonMetadata.BoundChannels = []model.BoundChannel{{Name: "runtime", Type: 1}}
	nonMetadata.EnableGroups = []string{"runtime"}
	nonMetadata.QuotaTypes = []int{1}
	nonMetadata.MatchedModels = []string{"runtime-model"}
	nonMetadata.MatchedCount = 1
	nonMetadataHash, err := nonMetadata.MetadataContentHash()
	require.NoError(t, err)
	assert.Equal(t, baseHash, nonMetadataHash)

	localMutations := []struct {
		name   string
		mutate func(*model.Model)
	}{
		{name: "model_name", mutate: func(m *model.Model) { m.ModelName += "-changed" }},
		{name: "description", mutate: func(m *model.Model) { m.Description += " changed" }},
		{name: "icon", mutate: func(m *model.Model) { m.Icon += "-changed" }},
		{name: "tags", mutate: func(m *model.Model) { m.Tags += ",changed" }},
		{name: "vendor_id", mutate: func(m *model.Model) { m.VendorID++ }},
		{name: "endpoints", mutate: func(m *model.Model) { m.Endpoints = `{"anthropic":"/v1/messages"}` }},
		{name: "status", mutate: func(m *model.Model) { m.Status = 0 }},
		{name: "name_rule", mutate: func(m *model.Model) { m.NameRule = model.NameRulePrefix }},
	}
	for _, test := range localMutations {
		t.Run(test.name, func(t *testing.T) {
			changed := base
			test.mutate(&changed)
			changedHash, err := changed.MetadataContentHash()
			require.NoError(t, err)
			assert.NotEqual(t, baseHash, changedHash)
		})
	}
}
