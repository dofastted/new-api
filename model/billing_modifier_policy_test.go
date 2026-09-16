package model

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBillingModifierMigrationTemplateContainsCompleteTaskRatios(t *testing.T) {
	document := BuildBillingModifierMigrationTemplate()

	require.Equal(t, map[string]float64{
		"default_seconds": 4,
		"default_size":    1,
		"landscape_size":  1.666667,
	}, document.TaskRatios["sora"])
	require.Equal(t, map[string]float64{
		"default_seconds":          8,
		"default_resolution":       1,
		"4k:veo-3.1":               1.5,
		"4k:veo-3.1-generate":      1.5,
		"4k:veo-3.1-fast-generate": 2.333333,
	}, document.TaskRatios["veo"])
	require.Equal(t, map[string]float64{
		"video_input:doubao-seedance-2-0-260128":      28.0 / 46.0,
		"video_input:doubao-seedance-2-0-fast-260128": 22.0 / 37.0,
	}, document.TaskRatios["doubao"])
	require.Equal(t, map[string]float64{
		"default_seconds":                     5,
		"resolution:wan2.6-i2v:720P":          1,
		"resolution:wan2.6-i2v:1080P":         1 / 0.6,
		"resolution:wan2.5-t2v-preview:480P":  1,
		"resolution:wan2.5-t2v-preview:720P":  2,
		"resolution:wan2.5-t2v-preview:1080P": 1 / 0.3,
		"resolution:wan2.2-t2v-plus:480P":     1,
		"resolution:wan2.2-t2v-plus:1080P":    0.7 / 0.14,
		"resolution:wan2.5-i2v-preview:480P":  1,
		"resolution:wan2.5-i2v-preview:720P":  2,
		"resolution:wan2.5-i2v-preview:1080P": 1 / 0.3,
		"resolution:wan2.2-i2v-plus:480P":     1,
		"resolution:wan2.2-i2v-plus:1080P":    0.7 / 0.14,
		"resolution:wan2.2-kf2v-flash:480P":   1,
		"resolution:wan2.2-kf2v-flash:720P":   2,
		"resolution:wan2.2-kf2v-flash:1080P":  4.8,
		"resolution:wan2.2-i2v-flash:480P":    1,
		"resolution:wan2.2-i2v-flash:720P":    2,
		"resolution:wan2.2-s2v:480P":          1,
		"resolution:wan2.2-s2v:720P":          0.9 / 0.5,
	}, document.TaskRatios["ali"])
	assert.Len(t, document.TaskRatios, 4)
}

func TestBillingModifierMigrationTemplateTaskRatiosChangeHashDeterministically(t *testing.T) {
	document := BuildBillingModifierMigrationTemplate()
	withTaskRatios, err := BillingModifierPolicyHash(document)
	require.NoError(t, err)
	again, err := BillingModifierPolicyHash(BuildBillingModifierMigrationTemplate())
	require.NoError(t, err)
	assert.Equal(t, withTaskRatios, again)

	withoutTaskRatios := document
	withoutTaskRatios.TaskRatios = nil
	legacyHash, err := BillingModifierPolicyHash(withoutTaskRatios)
	require.NoError(t, err)
	assert.NotEqual(t, legacyHash, withTaskRatios)
}

func TestUpgradeBillingModifierPolicyTaskRatiosPreservesOperatorValuesAndIsIdempotent(t *testing.T) {
	legacy := BuildBillingModifierMigrationTemplate()
	legacy.TaskRatios = map[string]map[string]float64{
		"sora": {
			"default_seconds": 0,
			"custom":          9,
		},
	}
	legacy.ToolPrices["web_search"] = 77

	upgraded, changed, err := UpgradeBillingModifierPolicyTaskRatios(legacy)
	require.NoError(t, err)
	require.True(t, changed)
	assert.Equal(t, float64(0), upgraded.TaskRatios["sora"]["default_seconds"], "explicit zero is an operator value")
	assert.Equal(t, float64(9), upgraded.TaskRatios["sora"]["custom"])
	assert.Equal(t, float64(1), upgraded.TaskRatios["sora"]["default_size"])
	assert.Equal(t, float64(5), upgraded.TaskRatios["ali"]["default_seconds"])
	assert.Equal(t, float64(77), upgraded.ToolPrices["web_search"])

	again, changed, err := UpgradeBillingModifierPolicyTaskRatios(upgraded)
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Equal(t, upgraded, again)
}

func TestUpgradeBillingModifierPolicyTaskRatiosRejectsUnknownSchema(t *testing.T) {
	_, _, err := UpgradeBillingModifierPolicyTaskRatios(BillingModifierPolicyDocument{SchemaVersion: 2})
	require.Error(t, err)
}
