package controller

import (
	"net/http"

	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
)

// SyncUpstreamModels enqueues catalog full sync (legacy compatibility proxy).
// Direct write execution is removed; only catalog_sync may write.
func SyncUpstreamModels(c *gin.Context) {
	setCatalogDeprecationHeaders(c)
	enqueue, err := service.EnqueueCatalogSync(service.CatalogSyncRequest{
		Mode:        service.CatalogSyncModeFull,
		Trigger:     "legacy_models_sync_upstream",
		RequestedBy: catalogRequestedBy(c),
	})
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data": gin.H{
			"task":    catalogSyncTaskResponse(enqueue.Task),
			"run":     enqueue.Run,
			"created": enqueue.Created,
			"resumed": enqueue.Resumed,
		},
	})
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
