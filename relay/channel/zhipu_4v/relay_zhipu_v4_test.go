package zhipu_4v

import (
	"testing"

	"github.com/QuantumNous/new-api/dto"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRequestOpenAI2ZhipuForwardsReasoningEffort(t *testing.T) {
	converted := requestOpenAI2Zhipu(dto.GeneralOpenAIRequest{
		Model:           "glm-4.6",
		ReasoningEffort: "high",
		Messages: []dto.Message{
			{Role: "user", Content: "hello"},
		},
	})
	require.NotNil(t, converted)
	assert.Equal(t, "high", converted.ReasoningEffort)
	assert.Equal(t, "glm-4.6", converted.Model)
}

func TestZhipuResponsesURL(t *testing.T) {
	adaptor := &Adaptor{}
	url, err := adaptor.GetRequestURL(&relaycommon.RelayInfo{
		RelayMode: relayconstant.RelayModeResponses,
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelBaseUrl: "https://open.bigmodel.cn",
		},
	})
	require.NoError(t, err)
	assert.Equal(t, "https://open.bigmodel.cn/api/v1/responses", url)
}
