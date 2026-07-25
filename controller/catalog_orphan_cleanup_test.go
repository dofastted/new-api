package controller

import (
	"bytes"
	"encoding/json"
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

type orphanCleanupAPIResponse struct {
	Success bool                                `json:"success"`
	Message string                              `json:"message"`
	Data    *service.OrphanOverrideCleanupReport `json:"data"`
}

func seedOrphanCleanupOverrides(t *testing.T) {
	t.Helper()
	ratio := 2.5
	cfg := model.ModelPricingConfig{Mode: model.ModelPricingModePerToken, Ratio: &ratio}
	require.NoError(t, model.UpsertModelPricingOverrideTx(model.DB, "ctrl-orphan-legacy", cfg, model.ModelPricingOverrideOriginLegacyOption))
	require.NoError(t, model.UpsertModelPricingOverrideTx(model.DB, "ctrl-orphan-admin", cfg, model.ModelPricingOverrideOriginAdmin))
}

func invokeOrphanCleanupHandler(t *testing.T, method, target string, body any, handler gin.HandlerFunc) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)

	var reader *bytes.Reader
	if body != nil {
		payload, err := common.Marshal(body)
		require.NoError(t, err)
		reader = bytes.NewReader(payload)
	}

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	if reader == nil {
		ctx.Request = httptest.NewRequest(method, target, nil)
	} else {
		ctx.Request = httptest.NewRequest(method, target, reader)
		ctx.Request.Header.Set("Content-Type", "application/json")
	}
	handler(ctx)
	return recorder
}

func parseOrphanCleanupResponse(t *testing.T, recorder *httptest.ResponseRecorder) orphanCleanupAPIResponse {
	t.Helper()
	var response orphanCleanupAPIResponse
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	return response
}

func countPricingOverrides(t *testing.T) int64 {
	t.Helper()
	var count int64
	require.NoError(t, model.DB.Model(&model.ModelPricingOverride{}).Count(&count).Error)
	return count
}

func TestPlanOrphanOverrideCleanupControllerReadOnly(t *testing.T) {
	setupModelPricingControllerTestDB(t)
	seedOrphanCleanupOverrides(t)

	before := countPricingOverrides(t)
	recorder := invokeOrphanCleanupHandler(t, http.MethodGet, "/api/catalog/orphan-overrides", nil, PlanOrphanOverrideCleanup)
	require.Equal(t, http.StatusOK, recorder.Code)

	response := parseOrphanCleanupResponse(t, recorder)
	require.True(t, response.Success)
	require.NotNil(t, response.Data)
	assert.True(t, response.Data.DryRun)
	assert.Equal(t, 0, response.Data.DeletedCount)
	assert.GreaterOrEqual(t, response.Data.CandidateCount, 1)
	assert.Equal(t, before, countPricingOverrides(t))
}

func TestApplyOrphanOverrideCleanupControllerFailClosed(t *testing.T) {
	setupModelPricingControllerTestDB(t)
	seedOrphanCleanupOverrides(t)
	before := countPricingOverrides(t)

	cases := []orphanCleanupHTTPRequest{
		{Apply: true, ConfirmToken: "", IncludeAllOrigins: false},
		{Apply: true, ConfirmToken: "DELETE_ORPHAN_OVERRIDES", IncludeAllOrigins: false},
		{Apply: true, ConfirmToken: "DELETE_ORPHAN_OVERRIDES", IncludeAllOrigins: true},
		{Apply: true, ConfirmToken: "anything", IncludeAllOrigins: true},
	}

	for _, req := range cases {
		recorder := invokeOrphanCleanupHandler(t, http.MethodPost, "/api/catalog/orphan-overrides/cleanup", req, ApplyOrphanOverrideCleanup)
		require.Equal(t, http.StatusOK, recorder.Code)
		response := parseOrphanCleanupResponse(t, recorder)
		assert.False(t, response.Success)
		assert.Contains(t, response.Message, "temporarily disabled")
		assert.Nil(t, response.Data)
		assert.Equal(t, before, countPricingOverrides(t), "apply must not delete overrides")
	}

	// apply=false remains a read-only plan path.
	recorder := invokeOrphanCleanupHandler(t, http.MethodPost, "/api/catalog/orphan-overrides/cleanup", orphanCleanupHTTPRequest{
		Apply:             false,
		IncludeAllOrigins: true,
		ConfirmToken:      "DELETE_ORPHAN_OVERRIDES",
	}, ApplyOrphanOverrideCleanup)
	require.Equal(t, http.StatusOK, recorder.Code)
	response := parseOrphanCleanupResponse(t, recorder)
	require.True(t, response.Success)
	require.NotNil(t, response.Data)
	assert.True(t, response.Data.DryRun)
	assert.Equal(t, 0, response.Data.DeletedCount)
	assert.Equal(t, before, countPricingOverrides(t))
}
