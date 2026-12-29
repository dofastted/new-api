package gemini

import (
	"fmt"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

// NewNativeUsage observes complete Gemini payloads without writing to the client.
// Metadata is cumulative, so a later snapshot replaces the previous one.
func NewNativeUsage(c *gin.Context, info *relaycommon.RelayInfo) (observe func(event string, data []byte) error, finish func() *dto.Usage) {
	if info.IsStream && info.StreamStatus == nil {
		info.StreamStatus = relaycommon.NewStreamStatus()
	}
	var usage dto.Usage
	var text strings.Builder
	var counted, images int

	observe = func(event string, data []byte) error {
		var response struct {
			dto.GeminiChatResponse
			Error any `json:"error"`
		}
		if err := common.Unmarshal(data, &response); err != nil {
			return err
		}
		if info.IsStream && (event == "error" || response.Error != nil) {
			info.StreamStatus.RecordError("gemini stream error")
		}
		if len(response.Candidates) == 0 && response.PromptFeedback != nil && response.PromptFeedback.BlockReason != nil {
			common.SetContextKey(c, constant.ContextKeyAdminRejectReason, fmt.Sprintf("gemini_block_reason=%s", *response.PromptFeedback.BlockReason))
		}
		metadata := response.UsageMetadata
		if !info.IsStream || metadata.TotalTokenCount > 0 || metadata.PromptTokenCount > 0 ||
			metadata.ToolUsePromptTokenCount > 0 || metadata.CandidatesTokenCount > 0 || metadata.ThoughtsTokenCount > 0 {
			usage = buildUsageFromGeminiMetadata(metadata, info.GetEstimatePromptTokens())
			if usage.TotalTokens == 0 {
				usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
			}
		}
		if !info.IsStream {
			return nil
		}
		for _, candidate := range response.Candidates {
			for _, part := range candidate.Content.Parts {
				if part.InlineData != nil && part.InlineData.MimeType != "" {
					images++
				}
				text.WriteString(part.Text)
				if call := part.FunctionCall; call != nil {
					text.WriteString(call.FunctionName)
					if call.Arguments != nil {
						args, err := common.Marshal(call.Arguments)
						if err != nil {
							return err
						}
						text.Write(args)
					}
				}
				// Fold long streams without dropping the prefix on disconnect.
				if text.Len() >= 64<<10 {
					counted += service.EstimateTokenByModel(info.UpstreamModelName, text.String())
					text.Reset()
				}
			}
		}
		return nil
	}

	finish = func() *dto.Usage {
		if !info.IsStream || usage.CompletionTokens > 0 || (images == 0 && text.Len() == 0 && counted == 0) {
			return &usage
		}
		if images > 0 {
			usage.CompletionTokens = images * 1400
			usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
			return &usage
		}
		fallback := service.ResponseText2Usage(c, text.String(), info.UpstreamModelName, info.GetEstimatePromptTokens())
		if usage.PromptTokens == 0 {
			usage.PromptTokens = fallback.PromptTokens
		}
		usage.CompletionTokens = fallback.CompletionTokens + counted
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
		return &usage
	}
	return observe, finish
}
