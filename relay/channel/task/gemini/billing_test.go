package gemini

import (
	"testing"

	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/pricingruntime"
	"github.com/stretchr/testify/require"
)

func capturedVeoPolicyDecision(t *testing.T, mutate func(*model.BillingModifierPolicyDocument)) pricingruntime.BillingDecision {
	t.Helper()
	document := model.BuildBillingModifierMigrationTemplate()
	if mutate != nil {
		mutate(&document)
	}
	policyJSON, policyHash, err := model.MarshalBillingModifierPolicyDocument(document)
	require.NoError(t, err)
	return pricingruntime.BillingDecision{
		PolicyKey:  model.BillingModifierPolicyKeyDefault,
		PolicyJSON: policyJSON,
		PolicyHash: policyHash,
	}
}

func TestVeoBillingRatiosNumericParity(t *testing.T) {
	decision := capturedVeoPolicyDecision(t, nil)
	tests := []struct {
		name           string
		model          string
		metadata       map[string]any
		duration       int
		seconds        string
		size           string
		wantSeconds    float64
		wantResolution float64
	}{
		{name: "policy defaults", model: "veo-3.1-generate-preview", wantSeconds: 8, wantResolution: 1},
		{name: "standard explicit duration", model: "veo-3.1-generate-preview", duration: 6, size: "1920x1080", wantSeconds: 6, wantResolution: 1},
		{name: "metadata wins", model: "veo-3.1-generate-preview", metadata: map[string]any{"durationSeconds": float64(7), "resolution": "1080P"}, duration: 5, wantSeconds: 7, wantResolution: 1},
		{name: "veo 3.1 4k", model: "veo-3.1-generate-preview", metadata: map[string]any{"resolution": "4K"}, wantSeconds: 8, wantResolution: 1.5},
		{name: "veo 3.1 fast 4k longest prefix", model: "veo-3.1-fast-generate-preview", size: "3840x2160", wantSeconds: 8, wantResolution: 2.333333},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ratios, err := VeoBillingRatios(decision, test.model, test.metadata, test.duration, test.seconds, test.size)
			require.NoError(t, err)
			require.Equal(t, test.wantSeconds, ratios["seconds"])
			require.InDelta(t, test.wantResolution, ratios["resolution"], 1e-12)
		})
	}
}

func TestVeoBillingRatiosUsesPolicyProvidedDefault(t *testing.T) {
	decision := capturedVeoPolicyDecision(t, func(document *model.BillingModifierPolicyDocument) {
		document.TaskRatios["veo"]["default_seconds"] = 11
		document.TaskRatios["veo"]["default_resolution"] = 1.25
	})

	ratios, err := VeoBillingRatios(decision, "veo-3.0-generate-001", nil, 0, "", "")
	require.NoError(t, err)
	require.Equal(t, 11.0, ratios["seconds"])
	require.Equal(t, 1.25, ratios["resolution"])
}

func TestVeoBillingRatiosFailClosedWithoutCapturedPolicy(t *testing.T) {
	_, err := VeoBillingRatios(pricingruntime.BillingDecision{}, "veo-3.1-generate-preview", nil, 0, "", "")
	require.ErrorIs(t, err, pricingruntime.ErrInvalidModifierPolicy)
}

func TestVeoBillingRatiosFailClosedWithoutRequiredRatio(t *testing.T) {
	decision := capturedVeoPolicyDecision(t, func(document *model.BillingModifierPolicyDocument) {
		delete(document.TaskRatios["veo"], "default_seconds")
	})

	_, err := VeoBillingRatios(decision, "veo-3.1-generate-preview", nil, 0, "", "")
	require.ErrorContains(t, err, "default_seconds")
}

func TestResolveVeoDurationAcceptsPolicyDefault(t *testing.T) {
	require.Equal(t, 13, ResolveVeoDuration(nil, 0, "", 13))
	require.Equal(t, 13, ParseVeoDurationSeconds(map[string]any{"durationSeconds": 0}, 13))
}
