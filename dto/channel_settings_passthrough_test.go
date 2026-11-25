package dto

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAdvancedCustomPassThroughRequiresNoneConverter(t *testing.T) {
	config := &AdvancedCustomConfig{
		Routes: []AdvancedCustomRoute{
			{
				IncomingPath:           "/v1/chat/completions",
				UpstreamPath:           "/v1/chat/completions",
				Converter:              AdvancedCustomConverterOpenAIChatCompletionsToAnthropicMessages,
				PassThroughBodyEnabled: true,
			},
		},
	}
	err := config.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "pass_through_body_enabled requires converter none")
}

func TestAdvancedCustomPassThroughAllowsNoneConverter(t *testing.T) {
	config := &AdvancedCustomConfig{
		Routes: []AdvancedCustomRoute{
			{
				IncomingPath:           "/v1/chat/completions",
				UpstreamPath:           "/v1/chat/completions",
				Converter:              AdvancedCustomConverterNone,
				PassThroughBodyEnabled: true,
			},
		},
	}
	require.NoError(t, config.Validate())
	assert.True(t, config.Routes[0].SupportsPassThroughBody())
}
