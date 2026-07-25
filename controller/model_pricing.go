package controller

import (
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
)

func ListModelPricing(c *gin.Context) {
	opts := service.PricingResolveOptions{IncludeOrphans: false}
	if v := c.Query("include_orphans"); v == "1" || v == "true" {
		opts.IncludeOrphans = true
	}
	if v := c.Query("include_retired"); v == "1" || v == "true" {
		opts.IncludeRetired = true
	}
	pricing, err := service.ListModelPricingWithOptions(c.Request.Context(), opts)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, pricing)
}

func SaveModelPricing(c *gin.Context) {
	var request service.ModelPricingBatchRequest
	if err := common.DecodeJson(c.Request.Body, &request); err != nil {
		common.ApiError(c, err)
		return
	}
	result, err := service.SaveModelPricingBatch(c.Request.Context(), request)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, result)
}

func CalibrateModelPricing(c *gin.Context) {
	setCatalogDeprecationHeaders(c)
	enqueue, err := service.EnqueueCatalogSync(service.CatalogSyncRequest{
		Mode:        service.CatalogSyncModeFull,
		Calibrate:   true,
		Trigger:     "legacy_model_pricing_calibrate",
		RequestedBy: catalogRequestedBy(c),
	})
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, catalogSyncTaskResponse(enqueue.Task))
}
