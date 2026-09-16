package pricingruntime

import (
	"crypto/sha256"
	"fmt"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func modifierPolicyDecisionForTest(t *testing.T, document ModifierPolicyDocument) BillingDecision {
	t.Helper()
	payload, err := marshalNormalizedModifierPolicyDocument(document)
	require.NoError(t, err)
	sum := sha256.Sum256(payload)
	return BillingDecision{
		PolicyKey:  "default",
		PolicyJSON: string(payload),
		PolicyHash: fmt.Sprintf("%x", sum),
	}
}

func TestParseModifierPolicyValidatesCapturedIdentityAndContent(t *testing.T) {
	valid := modifierPolicyDecisionForTest(t, ModifierPolicyDocument{
		SchemaVersion: ModifierPolicySchemaV1,
		ToolPrices:    map[string]float64{"web_search": 10},
	})

	evaluator, err := ParseModifierPolicy(valid)
	require.NoError(t, err)
	assert.Equal(t, "default", evaluator.PolicyKey())
	assert.Equal(t, valid.PolicyHash, evaluator.PolicyHash())

	tests := map[string]BillingDecision{
		"missing key": func() BillingDecision {
			decision := valid
			decision.PolicyKey = ""
			return decision
		}(),
		"non-canonical key": func() BillingDecision {
			decision := valid
			decision.PolicyKey = " default "
			return decision
		}(),
		"missing JSON": func() BillingDecision {
			decision := valid
			decision.PolicyJSON = ""
			return decision
		}(),
		"malformed JSON": func() BillingDecision {
			decision := valid
			decision.PolicyJSON = `{"schema_version":`
			return decision
		}(),
		"missing hash": func() BillingDecision {
			decision := valid
			decision.PolicyHash = ""
			return decision
		}(),
		"malformed hash": func() BillingDecision {
			decision := valid
			decision.PolicyHash = "not-sha256"
			return decision
		}(),
		"content hash mismatch": func() BillingDecision {
			decision := valid
			decision.PolicyJSON = `{"schema_version":1,"tool_prices":{"web_search":11}}`
			return decision
		}(),
		"unsupported schema": modifierPolicyDecisionForTest(t, ModifierPolicyDocument{SchemaVersion: 2}),
		"negative value": modifierPolicyDecisionForTest(t, ModifierPolicyDocument{
			SchemaVersion: ModifierPolicySchemaV1,
			ToolPrices:    map[string]float64{"web_search": -1},
		}),
	}

	for name, decision := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := ParseModifierPolicy(decision)
			require.Error(t, err)
			assert.ErrorIs(t, err, ErrInvalidModifierPolicy)
		})
	}
}

func TestModifierPolicyEvaluatorPrefixLookupIsDeterministic(t *testing.T) {
	decision := modifierPolicyDecisionForTest(t, ModifierPolicyDocument{
		SchemaVersion: ModifierPolicySchemaV1,
		ToolPrices: map[string]float64{
			"web_search_preview":               10,
			"web_search_preview:gpt-*":         20,
			"web_search_preview:gpt-4*":        25,
			"web_search_preview:gpt-4.1-mini*": 30,
			"web_search_preview:gpt-4.1-mini":  31,
		},
		GeminiAudio: map[string]float64{
			"gemini-*":          1,
			"gemini-2.5-*":      2,
			"gemini-2.5-flash*": 3,
		},
	})
	evaluator, err := ParseModifierPolicy(decision)
	require.NoError(t, err)

	price, found := evaluator.ToolPrice("web_search_preview", "gpt-4.1-mini-2025")
	require.True(t, found)
	// Equal prefixes from keys with and without '*' resolve by lexical key.
	assert.Equal(t, 31.0, price)

	price, found = evaluator.ToolPrice("web_search_preview", "o1")
	require.True(t, found)
	assert.Equal(t, 10.0, price)

	price, found = evaluator.GeminiAudioPrice("gemini-2.5-flash-preview")
	require.True(t, found)
	assert.Equal(t, 3.0, price)

	_, found = evaluator.ToolPrice("missing", "gpt-4.1")
	assert.False(t, found)
}

func TestModifierPolicyEvaluatorTaskRatioUsesVeoLongestPrefixOnly(t *testing.T) {
	documents := []ModifierPolicyDocument{
		{
			SchemaVersion: ModifierPolicySchemaV1,
			TaskRatios: map[string]map[string]float64{
				"veo": {
					"4k:veo-3.1":               1.5,
					"4k:veo-3.1-generate":      1.75,
					"4k:veo-3.1-fast-generate": 2.333333,
				},
				"doubao": {"video_input:model": 0.5},
			},
		},
		{
			SchemaVersion: ModifierPolicySchemaV1,
			TaskRatios: map[string]map[string]float64{
				"veo": {
					"4k:veo-3.1-fast-generate": 2.333333,
					"4k:veo-3.1-generate":      1.75,
					"4k:veo-3.1":               1.5,
				},
				"doubao": {"video_input:model": 0.5},
			},
		},
	}

	for _, document := range documents {
		evaluator, err := ParseModifierPolicy(modifierPolicyDecisionForTest(t, document))
		require.NoError(t, err)

		ratio, found := evaluator.TaskRatio("veo", "4k:veo-3.1-fast-generate-preview")
		require.True(t, found)
		assert.Equal(t, 2.333333, ratio)
		ratio, found = evaluator.TaskRatio("veo", "4k:veo-3.1-generate-preview")
		require.True(t, found)
		assert.Equal(t, 1.75, ratio)

		_, found = evaluator.TaskRatio("doubao", "video_input:model-v2")
		assert.False(t, found, "non-Veo scopes must remain exact-only")
	}
}

func TestModifierPolicyEvaluatorPreservesExplicitZero(t *testing.T) {
	decision := modifierPolicyDecisionForTest(t, ModifierPolicyDocument{
		SchemaVersion: ModifierPolicySchemaV1,
		ToolPrices: map[string]float64{
			"web_search":             9,
			"web_search:free-model*": 0,
		},
		ImageQuality: map[string]map[string]float64{
			"low": {"1024x1024": 0},
		},
		GeminiAudio: map[string]float64{"gemini-free*": 0},
		TaskRatios:  map[string]map[string]float64{"sora": {"default_size": 0}},
	})
	evaluator, err := ParseModifierPolicy(decision)
	require.NoError(t, err)

	price, found := evaluator.ToolPrice("web_search", "free-model-v1")
	assert.True(t, found)
	assert.Zero(t, price)
	price, found = evaluator.ImageGenerationPrice("low", "1024x1024")
	assert.True(t, found)
	assert.Zero(t, price)
	price, found = evaluator.GeminiAudioPrice("gemini-free-v1")
	assert.True(t, found)
	assert.Zero(t, price)
	ratio, found := evaluator.TaskRatio("sora", "default_size")
	assert.True(t, found)
	assert.Zero(t, ratio)
}

func TestModifierPolicyNormalizationHashIgnoresAuditSliceOrder(t *testing.T) {
	document := ModifierPolicyDocument{
		SchemaVersion: ModifierPolicySchemaV1,
		TaskFormulas: []ModifierPolicyTaskFormula{
			{Adaptor: "z", Source: "source-z", Rules: []string{"b", "a"}},
			{Adaptor: "a", Source: "source-a"},
		},
		Notes: []string{"z", "a"},
	}
	decision := modifierPolicyDecisionForTest(t, document)

	var decoded ModifierPolicyDocument
	require.NoError(t, common.UnmarshalJsonStr(decision.PolicyJSON, &decoded))
	require.Equal(t, "a", decoded.TaskFormulas[0].Adaptor)
	require.Equal(t, []string{"a", "b"}, decoded.TaskFormulas[1].Rules)
	require.Equal(t, []string{"a", "z"}, decoded.Notes)
	_, err := ParseModifierPolicy(decision)
	require.NoError(t, err)
}
