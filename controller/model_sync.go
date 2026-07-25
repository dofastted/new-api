package controller

import (
	"net/http"

	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
)

// SyncUpstreamModels syncs model metadata from official provider pricing sources.
// Compatibility proxy for the catalog SyncService full mode.
func SyncUpstreamModels(c *gin.Context) {
	setCatalogDeprecationHeaders(c)
	result, err := service.RunCatalogSync(c.Request.Context(), service.CatalogSyncRequest{
		Mode:        service.CatalogSyncModeFull,
		Trigger:     "legacy_models_sync_upstream",
		RequestedBy: catalogRequestedBy(c),
	})
	if err != nil {
		// Compatibility: offline / total source failure still reconciles active snapshot metadata.
		fallback, fallbackErr := service.RunCatalogSync(c.Request.Context(), service.CatalogSyncRequest{
			Mode:        service.CatalogSyncModeMetadataOnly,
			Trigger:     "legacy_models_sync_upstream_fallback",
			RequestedBy: catalogRequestedBy(c),
		})
		if fallbackErr == nil && fallback != nil && fallback.MetadataSync != nil {
			c.JSON(http.StatusOK, gin.H{"success": true, "data": fallback.MetadataSync})
			return
		}
		c.JSON(http.StatusOK, gin.H{"success": false, "message": err.Error(), "data": result})
		return
	}
	// Preserve historical response shape expected by the models wizard.
	if result != nil && result.MetadataSync != nil {
		c.JSON(http.StatusOK, gin.H{"success": true, "data": result.MetadataSync})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": result})
}

// SyncUpstreamPreview exposes the official-source model set to the existing
// sync wizard. Compatibility proxy for catalog dry-run/diff.
func SyncUpstreamPreview(c *gin.Context) {
	setCatalogDeprecationHeaders(c)
	result, err := service.PreviewOfficialModelMetadata(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": result})
}
