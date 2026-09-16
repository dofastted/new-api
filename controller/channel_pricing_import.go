package controller

import (
	"fmt"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
)

func GetChannelPricingImportStatus(c *gin.Context) {
	common.ApiSuccess(c, service.ChannelPricingImportStatus())
}

func PreviewChannelPricingImport(c *gin.Context) {
	var raw map[string]interface{}
	if err := common.DecodeJson(c.Request.Body, &raw); err != nil {
		common.ApiError(c, err)
		return
	}
	if len(raw) != 1 {
		common.ApiError(c, fmt.Errorf("preview accepts only channel_id"))
		return
	}
	if _, ok := raw["channel_id"]; !ok {
		common.ApiError(c, fmt.Errorf("channel_id is required"))
		return
	}
	payload, err := common.Marshal(raw)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	var request service.ChannelPricingPreviewRequest
	if err := common.Unmarshal(payload, &request); err != nil {
		common.ApiError(c, err)
		return
	}
	result, err := service.ChannelPricingImportPreview(c.Request.Context(), request.ChannelID, catalogRequestedBy(c))
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, result)
}

func ApplyChannelPricingImport(c *gin.Context) {
	var request service.ChannelPricingApplyRequest
	if err := common.DecodeJson(c.Request.Body, &request); err != nil {
		common.ApiError(c, err)
		return
	}
	result, err := service.ChannelPricingImportApply(c.Request.Context(), catalogRequestedBy(c), request)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, result)
}
