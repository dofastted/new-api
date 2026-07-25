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
	RunID     string `json:"run_id"`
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

// catalogSyncTaskResponse safely projects an optional system task for enqueue
// responses. Terminal runs may return without a task row.
func catalogSyncTaskResponse(task *model.SystemTask) any {
	if task == nil {
		return nil
	}
	return task.ToResponse()
}

// CreateCatalogSync enqueues the unified catalog sync write path.
// Preview/dry-run remains synchronous and read-only. Non-preview writes always
// enqueue catalog_sync and never run async=false direct writes.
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
	if runID := strings.TrimSpace(c.Query("run_id")); runID != "" && req.RunID == "" {
		req.RunID = runID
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
			RunID:       req.RunID,
		})
		if err != nil {
			c.JSON(http.StatusOK, gin.H{"success": false, "message": err.Error(), "data": result})
			return
		}
		common.ApiSuccess(c, result)
		return
	}

	if req.Async != nil && !*req.Async {
		common.ApiError(c, service.ErrCatalogSyncAsyncRequired)
		return
	}

	enqueue, err := service.EnqueueCatalogSync(service.CatalogSyncRequest{
		Mode:        mode,
		Calibrate:   req.Calibrate,
		Trigger:     "api_catalog_sync",
		RequestedBy: catalogRequestedBy(c),
		RunID:       req.RunID,
	})
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, gin.H{
		"task":    catalogSyncTaskResponse(enqueue.Task),
		"run":     enqueue.Run,
		"mode":    mode,
		"created": enqueue.Created,
		"resumed": enqueue.Resumed,
	})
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

// ListCatalogSuppressions returns registry suppression rows for audit UI
// (active + restored history). These are intentionally excluded from the
// ordinary active model list.
func ListCatalogSuppressions(c *gin.Context) {
	items, err := model.ListModelRegistrySuppressions()
	if err != nil {
		common.ApiError(c, err)
		return
	}
	if items == nil {
		items = []model.ModelRegistrySuppression{}
	}
	common.ApiSuccess(c, items)
}

type catalogRestoreRequest struct {
	CanonicalModelID string `json:"canonical_model_id"`
	ModelName        string `json:"model_name"`
}

// RestoreCatalogSuppression marks a suppression restored (retaining delete
// evidence) and creates a fresh status=0 draft only. Root-only route. Does not
// restore old metadata/status/ability/routing or mutate official price generations.
func RestoreCatalogSuppression(c *gin.Context) {
	var req catalogRestoreRequest
	if c.Request.ContentLength > 0 {
		if err := common.DecodeJson(c.Request.Body, &req); err != nil {
			common.ApiError(c, err)
			return
		}
	}
	key := strings.TrimSpace(req.CanonicalModelID)
	if key == "" {
		key = strings.TrimSpace(req.ModelName)
	}
	if key == "" {
		key = strings.TrimSpace(c.Param("canonical"))
	}
	if key == "" {
		common.ApiErrorMsg(c, "canonical_model_id is required")
		return
	}
	canonical, err := model.ResolveCanonicalModelID(key)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	actor := catalogRequestedBy(c)
	draft, err := model.RestoreModelRegistryDraft(canonical, actor)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, gin.H{
		"draft":               draft,
		"canonical_model_id":  canonical,
		"suppression_cleared": true, // compat: active tombstone no longer blocks sync
		"suppression_status":  model.ModelRegistrySuppressionStatusRestored,
		"restored_by":         actor,
	})
}

