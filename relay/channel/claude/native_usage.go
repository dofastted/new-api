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
	var finalOutput *int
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
		observeClaudeStreamSearch(c, &r)
		if r.Type == "message_start" && r.Message != nil && r.Message.Model != "" {
			info.UpstreamModelName = r.Message.Model
		}
		// Output is used only to estimate missing counters on an interrupted turn.
		if state.ResponseText.Len() >= 64<<10 {
			counted += service.EstimateTokenByModel(info.UpstreamModelName, state.ResponseText.String())
			state.ResponseText.Reset()
		}
		// A cancelled tool turn may never emit a text delta or final usage.
		if block := r.ContentBlock; r.Type == "content_block_start" && block != nil {
			state.ResponseText.WriteString(block.GetText())
			if block.Thinking != nil {
				state.ResponseText.WriteString(*block.Thinking)
			}
			if block.Type == "tool_use" {
				state.ResponseText.WriteString(block.Name)
			}
		}
		if r.Type == "content_block_delta" && r.Delta != nil && r.Delta.PartialJson != nil {
			state.ResponseText.WriteString(*r.Delta.PartialJson)
		}
		FormatClaudeResponseInfo(&r, nil, state)
		if r.Type == "message_delta" && r.Usage != nil {
			// A refusal can replace a provisional message_start count with zero.
			// The shared DTO also decodes missing and null counters as zero.
			var delta struct {
				Usage struct {
					Output *int `json:"output_tokens"`
				} `json:"usage"`
			}
			if err := common.Unmarshal(data, &delta); err != nil {
				return err
			}
			if delta.Usage.Output != nil && *delta.Usage.Output >= 0 {
				finalOutput = delta.Usage.Output
				c.Set("native_claude_final_output", true)
			}
		}
		return nil
	}
	finish := func() *dto.Usage {
		if info.IsStream {
			// A keepalive can commit HTTP 200 before the upstream accepts a
			// turn. With neither reported usage nor generated text, an input
			// estimate would charge the entire prompt even on a rejection.
			u := state.Usage
			if finalOutput != nil {
				u.CompletionTokens = *finalOutput
			}
			hasCache := u.PromptTokensDetails.CachedTokens > 0 || u.PromptTokensDetails.CachedCreationTokens > 0 ||
				u.ClaudeCacheCreation5mTokens > 0 || u.ClaudeCacheCreation1hTokens > 0
			if finalOutput != nil || (counted == 0 && state.ResponseText.Len() == 0) {
				u.TotalTokens = u.PromptTokens + u.CompletionTokens
				u.UsageSemantic = "anthropic"
				if u.TotalTokens == 0 && !hasCache && info.StreamStatus.IsNormalEnd() && !info.StreamStatus.HasErrors() {
					info.StreamStatus.RecordError("anthropic stream ended without usage or output")
				}
				return u
			}
			// An entirely cached prompt has no uncached input to estimate.
			prompt := info.GetEstimatePromptTokens()
			if hasCache {
				prompt = 0
			}
			finalizeClaudeUsage(c, info, state, counted, prompt)
		}
		return state.Usage
	}
	return observe, finish
}
