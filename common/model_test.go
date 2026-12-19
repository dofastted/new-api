package common

import (
	"testing"

	"github.com/QuantumNous/new-api/constant"

	"github.com/stretchr/testify/assert"
)

func TestIsImageGenerationModelCoversGptImageFamily(t *testing.T) {
	cases := []struct {
		model    string
		expected bool
	}{
		{"gpt-image-1", true},
		{"gpt-image-1-mini", true},
		{"gpt-image-2", true},
		{"gpt-image-2-4K", true},
		{"gpt-image-2.5-flare", true},
		{"gpt-image-2.6-sunburst", true},
		{"dall-e-3", true},
		{"imagen-3.0-generate-002", true},
		{"gpt-image", false},
		{"gpt-6.3-astra", false},
		{"gpt-4o", false},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.expected, IsImageGenerationModel(tc.model), tc.model)
	}
}

func TestGetEndpointTypesByChannelTypePrefersImageGeneration(t *testing.T) {
	assert.Equal(t,
		[]constant.EndpointType{constant.EndpointTypeImageGeneration, constant.EndpointTypeOpenAI},
		GetEndpointTypesByChannelType(constant.ChannelTypeOpenAI, "gpt-image-2.6-sunburst"),
	)
	assert.Equal(t,
		[]constant.EndpointType{constant.EndpointTypeOpenAI},
		GetEndpointTypesByChannelType(constant.ChannelTypeOpenAI, "gpt-6.3-astra"),
	)
}
