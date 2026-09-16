package controller

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChannelPricingImportStatusReportsOperatorOption(t *testing.T) {
	setupModelPricingControllerTestDB(t)
	common.OptionMapRWMutex.Lock()
	if common.OptionMap == nil {
		common.OptionMap = make(map[string]string)
	}
	previous := common.OptionMap["ChannelPricingImportEnabled"]
	common.OptionMap["ChannelPricingImportEnabled"] = "true"
	common.OptionMapRWMutex.Unlock()
	t.Cleanup(func() {
		common.OptionMapRWMutex.Lock()
		common.OptionMap["ChannelPricingImportEnabled"] = previous
		common.OptionMapRWMutex.Unlock()
	})

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/api/channel-pricing/status", nil)
	GetChannelPricingImportStatus(ctx)
	var response struct {
		Success bool `json:"success"`
		Data    struct {
			Enabled bool `json:"enabled"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	assert.True(t, response.Success)
	assert.True(t, response.Data.Enabled)
}

func TestPreviewChannelPricingImportRejectsURLAndKeyInjection(t *testing.T) {
	setupModelPricingControllerTestDB(t)
	var before int64
	require.NoError(t, model.DB.Model(&model.ChannelPricingImportCandidate{}).Count(&before).Error)
	body := bytes.NewBufferString(`{"channel_id":1,"url":"http://attacker.invalid/api/pricing","key":"attacker-key","endpoint":"/api/pricing"}`)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/api/channel-pricing/preview", body)
	ctx.Request.Header.Set("Content-Type", "application/json")
	PreviewChannelPricingImport(ctx)
	var response struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	assert.False(t, response.Success)
	assert.Contains(t, response.Message, "channel_id")
	var candidates int64
	require.NoError(t, model.DB.Model(&model.ChannelPricingImportCandidate{}).Count(&candidates).Error)
	assert.Equal(t, before, candidates)
}
