package claude

import (
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

func newNativeUsage(c *gin.Context, info *relaycommon.RelayInfo) (func(string, []byte) error, func() *dto.Usage) {
	state := &ClaudeResponseInfo{Usage: &dto.Usage{}}
	counted := 0
	observe := func(event string, data []byte) error {
		var r dto.ClaudeResponse
		if err := common.Unmarshal(data, &r); err != nil {
			return err
		}
		if event == "error" || r.Type == "error" || r.Error != nil {
			info.StreamStatus.RecordError("anthropic stream error")
		}
		maybeMarkClaudeRefusal(c, r.StopReason)
		if r.Delta != nil && r.Delta.StopReason != nil {
			maybeMarkClaudeRefusal(c, *r.Delta.StopReason)
		}
		if !info.IsStream {
			if r.Usage != nil && r.Usage.ServerToolUse != nil && r.Usage.ServerToolUse.WebSearchRequests > 0 {
				c.Set("claude_web_search_requests", r.Usage.ServerToolUse.WebSearchRequests)
			}
			setClaudeUsage(state.Usage, r.Usage)
			return nil
		}
		if r.Type == "" {
			r.Type = event
		}
		if r.Type == "message_start" && r.Message != nil && r.Message.Model != "" {
			info.UpstreamModelName = r.Message.Model
		}
		// Output is used only to estimate missing counters on an interrupted turn.
		if state.ResponseText.Len() >= 64<<10 {
			counted += service.EstimateTokenByModel(info.UpstreamModelName, state.ResponseText.String())
			state.ResponseText.Reset()
		}
		FormatClaudeResponseInfo(&r, nil, state)
		return nil
	}
	finish := func() *dto.Usage {
		if info.IsStream {
			// A keepalive can commit HTTP 200 before the upstream accepts a
			// turn. With neither reported usage nor generated text, an input
			// estimate would charge the entire prompt even on a rejection.
			if state.Usage.PromptTokens == 0 && state.Usage.CompletionTokens == 0 &&
				counted == 0 && state.ResponseText.Len() == 0 {
				if info.StreamStatus.IsNormalEnd() && !info.StreamStatus.HasErrors() {
					info.StreamStatus.RecordError("anthropic stream ended without usage or output")
				}
				state.Usage.UsageSemantic = "anthropic"
				return state.Usage
			}
			finalizeClaudeUsage(c, info, state, counted)
		}
		return state.Usage
	}
	return observe, finish
}
