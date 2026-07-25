package controller

import (
	"fmt"
	"testing"

	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCatalogSyncHandlerScheduledContract(t *testing.T) {
	t.Parallel()

	// Runtime mirror of the compile-time assertions in system_task_handlers.go.
	var asRunnable service.SystemTaskHandler = catalogSyncHandler{}
	var asScheduled service.ScheduledSystemTaskHandler = catalogSyncHandler{}
	require.NotNil(t, asRunnable)
	require.NotNil(t, asScheduled)

	handler := catalogSyncHandler{}
	assert.Equal(t, model.SystemTaskTypeCatalogSync, handler.Type())
	assert.Equal(t, float64(24*60), handler.Interval().Minutes())

	payloadAny := handler.NewPayload()
	require.NotNil(t, payloadAny)
	payload, ok := payloadAny.(service.CatalogSyncTaskPayload)
	require.True(t, ok, "NewPayload must return CatalogSyncTaskPayload")
	assert.Equal(t, service.CatalogSyncModeFull, payload.Mode)
	assert.Equal(t, "scheduled", payload.Trigger)
	assert.Equal(t, "system", payload.RequestedBy)
	assert.Equal(t, service.CatalogSyncRequestHash(service.CatalogSyncModeFull, false), payload.RequestHash)
	assert.False(t, payload.Calibrate)
}

func TestLegacyOfficialPricingSyncHandlerIsNotScheduled(t *testing.T) {
	t.Parallel()
	var asRunnable service.SystemTaskHandler = legacyOfficialPricingSyncDrainHandler{}
	require.NotNil(t, asRunnable)
	_, isScheduled := any(legacyOfficialPricingSyncDrainHandler{}).(service.ScheduledSystemTaskHandler)
	assert.False(t, isScheduled)
}

func TestCatalogSyncHandler_PreservesPublishPendingRun(t *testing.T) {
	// Pure contract: typed pending must not be rewritten to failed by status helper path.
	// Full Run path is covered in service tests; here we lock the detection helper.
	err := fmt.Errorf("%w: snapshot=op_x revision=3", service.ErrCatalogPublishPending)
	assert.True(t, service.IsCatalogPublishPending(err))
	assert.False(t, service.IsCatalogPublishPending(fmt.Errorf("other failure")))
	assert.False(t, service.IsCatalogPublishPending(nil))
}
