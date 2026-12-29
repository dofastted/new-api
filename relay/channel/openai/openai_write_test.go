package openai

import (
	"net/http/httptest"
	"testing"

	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestNativeOpenAIWriteSnapshots(t *testing.T) {
	const response = `{"usage":{"input_tokens":12000,"input_tokens_details":{"cached_tokens":4000,"cache_write_tokens":7000,"cache_write_tokens_details":{"ttl_30m_tokens":3000,"ttl_12h_tokens":4000}},"output_tokens":5,"total_tokens":12005}}`
	for _, event := range []string{"", "response.completed", "response.incomplete", "response.failed", "response.in_progress"} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		info := &relaycommon.RelayInfo{IsStream: event != "", RelayMode: relayconstant.RelayModeResponses}
		observe, finish := NewNativeUsage(c, info)
		data := response
		if event != "" {
			data = `{"type":"` + event + `","response":` + response + `}`
		}
		require.NoError(t, observe(event, []byte(data)))
		if event == "response.in_progress" {
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonClientGone, nil)
		}
		usage := finish()
		a, b, u := usage.OpenAIWrites()
		require.Equal(t, []int{12000, 4000, 3000, 4000, 0}, []int{usage.PromptTokens, usage.PromptTokensDetails.CachedTokens, a, b, u})
	}
}
