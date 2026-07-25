package controller

import (
	"testing"

	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOfficialPricingSyncHandlerScheduledContract(t *testing.T) {
	t.Parallel()

	// Runtime mirror of the compile-time assertions in system_task_handlers.go.
	var asRunnable service.SystemTaskHandler = officialPricingSyncHandler{}
	var asScheduled service.ScheduledSystemTaskHandler = officialPricingSyncHandler{}
	require.NotNil(t, asRunnable)
	require.NotNil(t, asScheduled)

	handler := officialPricingSyncHandler{}
	assert.Equal(t, model.SystemTaskTypeOfficialPricingSync, handler.Type())
	assert.Equal(t, float64(24*60), handler.Interval().Minutes())

	payloadAny := handler.NewPayload()
	require.NotNil(t, payloadAny)
	payload, ok := payloadAny.(officialPricingSyncTaskPayload)
	require.True(t, ok, "NewPayload must return officialPricingSyncTaskPayload")
	assert.Equal(t, service.CatalogSyncModeFull, payload.Mode)
	assert.Equal(t, "scheduled", payload.Trigger)
	assert.False(t, payload.Calibrate)
}
