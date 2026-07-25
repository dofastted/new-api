package controller

import (
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
)

const (
	catalogAPIDeprecationSunset = "Phase-7-catalog-console"
	catalogAPIReplacementDocs   = "</api/catalog/sync>; rel=\"successor-version\""
)

type catalogSyncHTTPRequest struct {
	Mode      string `json:"mode"`
	DryRun    bool   `json:"dry_run"`
	Calibrate bool   `json:"calibrate"`
	Async     *bool  `json:"async"`
}

func setCatalogDeprecationHeaders(c *gin.Context) {
	c.Header("Deprecation", "true")
	c.Header("Sunset", catalogAPIDeprecationSunset)
	c.Header("Link", catalogAPIReplacementDocs)
}

func catalogRequestedBy(c *gin.Context) string {
	if username := c.GetString("username"); username != "" {
		return username
	}
	return "unknown"
}

// CreateCatalogSync enqueues or runs the unified catalog sync.
// Canonical write entry for official pricing + model registry reconcile.
func CreateCatalogSync(c *gin.Context) {
	var req catalogSyncHTTPRequest
	if c.Request.ContentLength > 0 {
		if err := common.DecodeJson(c.Request.Body, &req); err != nil {
			common.ApiError(c, err)
			return
		}
	}
	if mode := strings.TrimSpace(c.Query("mode")); mode != "" && req.Mode == "" {
		req.Mode = mode
	}
	if c.Query("dry_run") == "1" || c.Query("dry_run") == "true" {
		req.DryRun = true
	}
	if c.Query("calibrate") == "1" || c.Query("calibrate") == "true" {
		req.Calibrate = true
	}

	mode := req.Mode
	if req.DryRun {
		mode = service.CatalogSyncModeDryRun
	}
	if mode == "" {
		mode = service.CatalogSyncModeFull
	}

	// Dry-run is always synchronous; no snapshot write.
	if mode == service.CatalogSyncModeDryRun {
		result, err := service.RunCatalogSync(c.Request.Context(), service.CatalogSyncRequest{
			Mode:        service.CatalogSyncModeDryRun,
			Trigger:     "api_catalog_sync",
			RequestedBy: catalogRequestedBy(c),
		})
		if err != nil {
			c.JSON(http.StatusOK, gin.H{"success": false, "message": err.Error(), "data": result})
			return
		}
		common.ApiSuccess(c, result)
		return
	}

	async := true
	if req.Async != nil {
		async = *req.Async
	}

	payload := officialPricingSyncTaskPayload{
		Calibrate: req.Calibrate,
		Mode:      mode,
		Trigger:   "api_catalog_sync",
	}
	if async {
		task, _, err := service.EnqueueSystemTask(model.SystemTaskTypeOfficialPricingSync, payload)
		if err != nil {
			common.ApiError(c, err)
			return
		}
		common.ApiSuccess(c, gin.H{
			"task": task.ToResponse(),
			"mode": mode,
		})
		return
	}

	result, err := service.RunCatalogSync(c.Request.Context(), service.CatalogSyncRequest{
		Mode:        mode,
		Calibrate:   req.Calibrate,
		Trigger:     "api_catalog_sync_sync",
		RequestedBy: catalogRequestedBy(c),
	})
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": err.Error(), "data": result})
		return
	}
	common.ApiSuccess(c, result)
}

// GetCatalogDiff runs a dry-run catalog sync and returns the candidate diff.
func GetCatalogDiff(c *gin.Context) {
	result, err := service.PreviewCatalogDiff(c.Request.Context(), catalogRequestedBy(c))
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": err.Error(), "data": result})
		return
	}
	common.ApiSuccess(c, result)
}

// GetCatalogStatus returns active snapshot / source health.
func GetCatalogStatus(c *gin.Context) {
	status, err := service.GetCatalogSyncStatus(c.Request.Context())
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, status)
}

// GetCatalogSources lists configured official pricing sources with state overlay.
func GetCatalogSources(c *gin.Context) {
	views, err := service.ListCatalogSourceViews()
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, views)
}

type catalogSourcePatchRequest struct {
	Enabled *bool  `json:"enabled"`
	Version int64  `json:"version"`
}

// PatchCatalogSource enables/disables one official source (root only).
func PatchCatalogSource(c *gin.Context) {
	provider := strings.TrimSpace(c.Param("provider"))
	var req catalogSourcePatchRequest
	if err := common.DecodeJson(c.Request.Body, &req); err != nil {
		common.ApiError(c, err)
		return
	}
	if req.Enabled == nil {
		common.ApiErrorMsg(c, "enabled is required")
		return
	}
	view, err := service.SetCatalogSourceEnabled(provider, *req.Enabled, req.Version, catalogRequestedBy(c))
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, view)
}

type orphanCleanupHTTPRequest struct {
	ConfirmToken      string `json:"confirm_token"`
	IncludeAllOrigins bool   `json:"include_all_origins"`
	Apply             bool   `json:"apply"`
}

// PlanOrphanOverrideCleanup dry-runs orphan manual override cleanup.
func PlanOrphanOverrideCleanup(c *gin.Context) {
	report, err := service.PlanOrphanOverrideCleanup(c.Query("include_all_origins") == "true")
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, report)
}

// ApplyOrphanOverrideCleanup refuses destructive apply until Phase I completes
// the full safety contract. apply=false still returns the read-only plan.
func ApplyOrphanOverrideCleanup(c *gin.Context) {
	var req orphanCleanupHTTPRequest
	if err := common.DecodeJson(c.Request.Body, &req); err != nil {
		common.ApiError(c, err)
		return
	}
	if !req.Apply {
		report, err := service.PlanOrphanOverrideCleanup(req.IncludeAllOrigins)
		if err != nil {
			common.ApiError(c, err)
			return
		}
		common.ApiSuccess(c, report)
		return
	}
	// Fail closed before any service-side planning for apply requests so token
	// and include_all_origins cannot reach deletion.
	report, err := service.ApplyOrphanOverrideCleanup(req.ConfirmToken, req.IncludeAllOrigins)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": err.Error(), "data": report})
		return
	}
	// Unreachable while apply remains disabled; kept for future Phase I cutover.
	common.ApiSuccess(c, report)
}

