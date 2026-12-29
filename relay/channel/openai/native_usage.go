package openai

import (
	"bytes"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

// NewNativeUsage observes complete SSE payloads or a single JSON entity.
// The relay owns the writer and joins the observer before calling finish.
func NewNativeUsage(c *gin.Context, info *relaycommon.RelayInfo) (observe func(event string, data []byte) error, finish func() *dto.Usage) {
	if info.IsStream && info.StreamStatus == nil {
		info.StreamStatus = relaycommon.NewStreamStatus()
	}
	state := &nativeUsage{c: c, info: info}
	if info.RelayMode == relayconstant.RelayModeResponses {
		return state.responses, state.finishResponses
	}
	return state.chat, state.finishChat
}

type nativeUsage struct {
	c       *gin.Context
	info    *relaycommon.RelayInfo
	usage   dto.Usage
	text    strings.Builder
	counted int
	tools   int
}

// Keep only a bounded tail between events. Split at event boundaries so a
// long interrupted stream still gets charged for text preceding the tail.
func (s *nativeUsage) foldText() {
	if s.text.Len() < 64<<10 {
		return
	}
	if s.info.RelayMode == relayconstant.RelayModeResponses {
		s.counted += service.CountTextToken(s.text.String(), s.info.UpstreamModelName)
	} else {
		s.counted += service.EstimateTokenByModel(s.info.UpstreamModelName, s.text.String())
	}
	s.text.Reset()
}

func (s *nativeUsage) responses(event string, data []byte) error {
	if !s.info.IsStream {
		var response dto.OpenAIResponsesResponse
		if err := common.Unmarshal(data, &response); err != nil {
			return err
		}
		s.captureResponse(&response)
		if s.info.ResponsesUsageInfo != nil {
			for _, tool := range response.Tools {
				if entry := s.info.BuiltInTools[common.Interface2String(tool["type"])]; entry != nil {
					entry.CallCount++
				}
			}
		}
		return nil
	}

	if bytes.Equal(bytes.TrimSpace(data), []byte("[DONE]")) {
		return nil
	}
	var chunk struct {
		dto.ResponsesStreamResponse
		Error any `json:"error"`
	}
	if err := common.Unmarshal(data, &chunk); err != nil {
		return err
	}
	if chunk.Type == "" {
		chunk.Type = event
	}
	if chunk.Error != nil && (chunk.Type == "" || chunk.Type == "message") {
		chunk.Type = "error"
	}
	switch chunk.Type {
	case "response.failed", "response.error", "error":
		s.info.StreamStatus.RecordError(responsesStreamFailure(chunk.ResponsesStreamResponse, string(data)).Error())
		fallthrough
	case "response.completed", "response.incomplete", "response.in_progress":
		if chunk.Response != nil {
			s.captureResponse(chunk.Response)
		}
	case "response.output_text.delta", "response.function_call_arguments.delta", "response.reasoning_summary_text.delta":
		s.text.WriteString(chunk.Delta)
		s.foldText()
	case dto.ResponsesOutputTypeItemDone:
		if chunk.Item != nil && chunk.Item.Type == dto.BuildInCallWebSearchCall && s.info.ResponsesUsageInfo != nil {
			if tool := s.info.BuiltInTools[dto.BuildInToolWebSearchPreview]; tool != nil {
				tool.CallCount++
			}
		}
	}
	return nil
}

func (s *nativeUsage) captureResponse(response *dto.OpenAIResponsesResponse) {
	service.ObserveImageResponse(s.c, response)
	if response.HasImageGenerationCall() {
		s.c.Set("image_generation_call", true)
		s.c.Set("image_generation_call_quality", response.GetQuality())
		s.c.Set("image_generation_call_size", response.GetSize())
	}
	if u := response.Usage; u != nil {
		s.usage.PromptTokens = u.InputTokens
		s.usage.CompletionTokens = u.OutputTokens
		s.usage.TotalTokens = u.TotalTokens
		if u.InputTokensDetails != nil {
			s.usage.PromptTokensDetails.CopyOpenAICache(u.InputTokensDetails)
		}
	}
}

func (s *nativeUsage) finishResponses() *dto.Usage {
	if s.info.IsStream {
		if s.usage.CompletionTokens == 0 {
			s.usage.CompletionTokens = s.counted + service.CountTextToken(s.text.String(), s.info.UpstreamModelName)
		}
		if s.usage.PromptTokens == 0 && s.usage.CompletionTokens != 0 {
			s.usage.PromptTokens = s.info.GetEstimatePromptTokens()
		}
		s.usage.TotalTokens = s.usage.PromptTokens + s.usage.CompletionTokens
	}
	return &s.usage
}

func (s *nativeUsage) chat(event string, data []byte) error {
	if !s.info.IsStream {
		var response dto.OpenAITextResponse
		if err := common.Unmarshal(data, &response); err != nil {
			return err
		}
		s.usage = response.Usage
		estimate := s.usage.PromptTokens == 0 && s.usage.CompletionTokens == 0
		for _, choice := range response.Choices {
			if choice.FinishReason == constant.FinishReasonContentFilter {
				common.SetContextKey(s.c, constant.ContextKeyAdminRejectReason, "openai_finish_reason=content_filter")
			}
			if estimate {
				s.usage.CompletionTokens += service.CountTextToken(choice.Message.StringContent()+choice.Message.GetReasoningContent(), s.info.UpstreamModelName)
			}
		}
		if s.usage.PromptTokens == 0 {
			s.usage.PromptTokens = s.info.GetEstimatePromptTokens()
			s.usage.TotalTokens = s.usage.PromptTokens + s.usage.CompletionTokens
		}
		applyUsagePostProcessing(s.info, &s.usage, data)
		return nil
	}

	if bytes.Equal(bytes.TrimSpace(data), []byte("[DONE]")) {
		return nil
	}
	var chunk struct {
		dto.ChatCompletionsStreamResponse
		Error any    `json:"error"`
		Type  string `json:"type"`
	}
	if err := common.Unmarshal(data, &chunk); err != nil {
		return err
	}
	if event == "error" || chunk.Type == "error" || chunk.Error != nil {
		s.info.StreamStatus.RecordError(responsesStreamFailure(dto.ResponsesStreamResponse{Type: "error"}, string(data)).Error())
	}
	for _, choice := range chunk.Choices {
		if choice.FinishReason != nil && *choice.FinishReason == constant.FinishReasonContentFilter {
			common.SetContextKey(s.c, constant.ContextKeyAdminRejectReason, "openai_finish_reason=content_filter")
		}
	}
	if service.ValidUsage(chunk.Usage) {
		s.usage = *chunk.Usage
		applyUsagePostProcessing(s.info, &s.usage, data)
	}
	if err := ProcessStreamResponse(chunk.ChatCompletionsStreamResponse, &s.text, &s.tools); err != nil {
		return err
	}
	s.foldText()
	return nil
}

func (s *nativeUsage) finishChat() *dto.Usage {
	if !s.info.IsStream || service.ValidUsage(&s.usage) {
		return &s.usage
	}
	if s.text.Len() == 0 && s.counted == 0 && s.tools == 0 {
		return &s.usage
	}
	usage := service.ResponseText2Usage(s.c, s.text.String(), s.info.UpstreamModelName, s.info.GetEstimatePromptTokens())
	usage.CompletionTokens += s.counted
	usage.TotalTokens += s.counted
	// Match OaiStreamHandler's per-tool completion surcharge.
	usage.CompletionTokens += s.tools * 7
	return usage
}
