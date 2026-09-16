package vertex

import (
	"testing"

	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/pricingruntime"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func vertexPolicyDecision(t *testing.T) pricingruntime.BillingDecision {
	t.Helper()
	policyJSON, policyHash, err := model.MarshalBillingModifierPolicyDocument(model.BuildBillingModifierMigrationTemplate())
	require.NoError(t, err)
	return pricingruntime.BillingDecision{PolicyKey: model.BillingModifierPolicyKeyDefault, PolicyJSON: policyJSON, PolicyHash: policyHash}
}

func TestEstimateBillingVeo4KNumericParity(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(nil)
	ctx.Set("task_request", relaycommon.TaskSubmitReq{Duration: 6, Size: "3840x2160"})
	info := &relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "veo-3.1-fast-generate-preview"},
		PriceData:   types.PriceData{BillingDecision: vertexPolicyDecision(t)},
	}

	ratios, err := (&TaskAdaptor{}).EstimateBilling(ctx, info)
	require.NoError(t, err)
	require.Equal(t, 6.0, ratios["seconds"])
	require.InDelta(t, 2.333333, ratios["resolution"], 1e-12)
}

func TestEstimateBillingFailsClosedWithoutPolicy(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(nil)
	ctx.Set("task_request", relaycommon.TaskSubmitReq{})
	info := &relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "veo-3.1-generate-preview"},
	}

	_, err := (&TaskAdaptor{}).EstimateBilling(ctx, info)
	require.ErrorIs(t, err, pricingruntime.ErrInvalidModifierPolicy)
}
