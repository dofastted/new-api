package reasoning

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseModelModifiersTrailingChain(t *testing.T) {
	spec := ParseModelModifiers("qwen3-max@thinking:on@effort:high@temperature:0.2")
	assert.Equal(t, "qwen3-max", spec.Base)
	require.Len(t, spec.Modifiers, 3)
	assert.Equal(t, "thinking", spec.Modifiers[0].Key)
	assert.Equal(t, "on", spec.Modifiers[0].Value)
}

func TestParseModelModifiersKeepsInternalAt(t *testing.T) {
	spec := ParseModelModifiers("org@team/model@thinking:off")
	assert.Equal(t, "org@team/model", spec.Base)
	require.True(t, spec.HasModifiers())
	assert.Equal(t, "off", spec.Modifiers[0].Value)
}

func TestCanonicalBillingModelNames(t *testing.T) {
	assert.Equal(t, []string{
		"qwen3-max@effort:high@thinking:on",
		"qwen3-max@thinking:on",
	}, CanonicalBillingModelNames("qwen3-max@temperature:0.2@thinking:on@effort:high"))
	assert.Equal(t, []string{"qwen3-max@thinking:off"}, CanonicalBillingModelNames("qwen3-max@effort:none"))
	assert.Empty(t, CanonicalBillingModelNames("qwen3-max"))
}

func TestBillingNameCandidates(t *testing.T) {
	assert.Equal(t, []string{
		"qwen3-max@thinking:on",
		"qwen3-max",
	}, BillingNameCandidates("qwen3-max@thinking:on"))
}
