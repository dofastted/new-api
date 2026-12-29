package openai

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNativeUsageResponsesMultilineCompletion(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	body := "event: response.completed\r\n" +
		`data: {"type":"response.completed",` + "\r\n" +
		`data: "response":{"status":"completed","usage":{"input_tokens":11,"input_tokens_details":{"cached_tokens":4},"output_tokens":3,"total_tokens":14}}}` + "\r\n\r\n"
	c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
	info.RelayMode = relayconstant.RelayModeResponses
	info.RelayFormat = types.RelayFormatOpenAIResponses

	info.ApiType = constant.APITypeOpenAI
	info.ChannelType = constant.ChannelTypeOpenAI
	info.RequestURLPath = "/v1/responses"
	c.Request.URL.Path = info.RequestURLPath
	info.ChannelSetting.PassThroughResponseEnabled = true
	result, apiErr := new(Adaptor).DoResponse(c, resp, info)
	require.Nil(t, apiErr)
	require.IsType(t, &dto.Usage{}, result)
	usage := result.(*dto.Usage)
	require.NotNil(t, usage)
	assert.Equal(t, 11, usage.PromptTokens)
	assert.Equal(t, 4, usage.PromptTokensDetails.CachedTokens)
	assert.Equal(t, 3, usage.CompletionTokens)
	assert.Equal(t, 14, usage.TotalTokens)
	assert.Equal(t, body, recorder.Body.String())
}

func TestNativeUsageResponsesFailureAndDisconnect(t *testing.T) {
	c, recorder, _, info := newResponsesChatTestContext(t, "", true)
	info.RelayMode = relayconstant.RelayModeResponses
	info.UpstreamModelName = "test-model"
	info.StreamStatus = relaycommon.NewStreamStatus()
	info.SetEstimatePromptTokens(9)
	tool := &relaycommon.BuildInToolInfo{}
	info.ResponsesUsageInfo = &relaycommon.ResponsesUsageInfo{
		BuiltInTools: map[string]*relaycommon.BuildInToolInfo{dto.BuildInToolWebSearchPreview: tool},
	}
	observe, finish := NewNativeUsage(c, info)
	require.Error(t, observe("", []byte("{")))
	require.NoError(t, observe("response.output_text.delta", []byte(`{"delta":"partial output"}`)))
	require.NoError(t, observe("", []byte(`{"type":"response.output_item.done","item":{"type":"web_search_call"}}`)))
	require.NoError(t, observe("", []byte(`{"type":"response.failed","response":{"error":{"code":"bad_input","message":"failed"}}}`)))
	require.NoError(t, observe("error", []byte(`{"message":"stream ended"}`)))
	usage := finish()
	require.Len(t, info.StreamStatus.Errors, 2)
	assert.Equal(t, "response.failed: bad_input: failed", info.StreamStatus.Errors[0].Message)
	assert.Equal(t, "error: stream ended", info.StreamStatus.Errors[1].Message)
	assert.Equal(t, 1, tool.CallCount)
	assert.Equal(t, 9, usage.PromptTokens)
	assert.Equal(t, service.CountTextToken("partial output", info.UpstreamModelName), usage.CompletionTokens)
	assert.Equal(t, 9+usage.CompletionTokens, usage.TotalTokens)
	assert.False(t, c.Writer.Written())
	assert.Empty(t, recorder.Body.String())
}

func TestNativeUsageResponsesJSON(t *testing.T) {
	c, _, _, info := newResponsesChatTestContext(t, "", false)
	info.RelayMode = relayconstant.RelayModeResponses
	tool := &relaycommon.BuildInToolInfo{}
	info.ResponsesUsageInfo = &relaycommon.ResponsesUsageInfo{
		BuiltInTools: map[string]*relaycommon.BuildInToolInfo{"file_search": tool},
	}
	observe, finish := NewNativeUsage(c, info)
	require.NoError(t, observe("", []byte(`{"tools":[{"type":"file_search"}],"output":[{"type":"image_generation_call","quality":"high","size":"1024x1024"}],"usage":{"input_tokens":8,"input_tokens_details":{"cached_tokens":5},"output_tokens":2,"total_tokens":10}}`)))
	usage := finish()
	assert.Equal(t, 10, usage.TotalTokens)
	assert.Equal(t, 5, usage.PromptTokensDetails.CachedTokens)
	assert.Equal(t, 1, tool.CallCount)
	assert.True(t, c.GetBool("image_generation_call"))
	assert.Equal(t, "high", c.GetString("image_generation_call_quality"))
	assert.Equal(t, "1024x1024", c.GetString("image_generation_call_size"))
	assert.False(t, c.Writer.Written())
}

func TestNativeUsageChatInterruptedTool(t *testing.T) {
	c, _, _, info := newResponsesChatTestContext(t, "", true)
	info.RelayMode = relayconstant.RelayModeChatCompletions
	info.SetEstimatePromptTokens(6)
	info.StreamStatus = relaycommon.NewStreamStatus()
	observe, finish := NewNativeUsage(c, info)
	require.Error(t, observe("", []byte("{")))
	require.NoError(t, observe("", []byte(`{"choices":[{"delta":{"content":"part","reasoning_content":"reason","tool_calls":[{"function":{"name":"lookup","arguments":"{}"}}]},"finish_reason":"content_filter"}]}`)))
	require.NoError(t, observe("", []byte(`{"error":{"message":"stopped"}}`)))
	require.NoError(t, observe("", []byte("[DONE]")))
	usage := finish()
	assert.True(t, info.StreamStatus.HasErrors())
	assert.Equal(t, 6, usage.PromptTokens)
	assert.Equal(t, service.EstimateTokenByModel(info.UpstreamModelName, "partreasonlookup{}")+7, usage.CompletionTokens)
	assert.Equal(t, "openai_finish_reason=content_filter", common.GetContextKeyString(c, constant.ContextKeyAdminRejectReason))
	assert.False(t, c.Writer.Written())
}

func TestNativeUsageChatJSON(t *testing.T) {
	c, _, _, info := newResponsesChatTestContext(t, "", false)
	info.RelayMode = relayconstant.RelayModeChatCompletions
	info.ChannelType = constant.ChannelTypeOpenAI
	observe, finish := NewNativeUsage(c, info)
	require.NoError(t, observe("", []byte(`{"choices":[{"finish_reason":"content_filter"}],"timings":{"cache_n":3},"usage":{"prompt_tokens":7,"completion_tokens":2,"total_tokens":9}}`)))
	usage := finish()
	assert.Equal(t, 9, usage.TotalTokens)
	assert.Equal(t, 3, usage.PromptTokensDetails.CachedTokens)
	assert.Equal(t, "openai_finish_reason=content_filter", common.GetContextKeyString(c, constant.ContextKeyAdminRejectReason))
	assert.False(t, c.Writer.Written())
}

func TestNativeUsageBeforeAndAfterGeneration(t *testing.T) {
	for _, mode := range []int{relayconstant.RelayModeChatCompletions, relayconstant.RelayModeResponses} {
		c, _, _, info := newResponsesChatTestContext(t, "", true)
		info.RelayMode = mode
		info.SetEstimatePromptTokens(123456)
		observe, finish := NewNativeUsage(c, info)
		require.NoError(t, observe("ping", []byte(`{}`)))
		require.NoError(t, observe("error", []byte(`{"error":{"message":"timeout"}}`)))
		assert.Zero(t, finish().TotalTokens)
		assert.True(t, info.StreamStatus.HasErrors())
	}
	for _, event := range []string{"response.failed", "response.incomplete"} {
		c, _, _, info := newResponsesChatTestContext(t, "", true)
		info.RelayMode = relayconstant.RelayModeResponses
		info.SetEstimatePromptTokens(123456)
		observe, finish := NewNativeUsage(c, info)
		require.NoError(t, observe(event, []byte(`{"response":{"usage":{"input_tokens":11,"output_tokens":2,"input_tokens_details":{"cached_tokens":7}}}}`)))
		usage := finish()
		assert.Equal(t, 13, usage.TotalTokens)
		assert.Equal(t, 7, usage.PromptTokensDetails.CachedTokens)
	}
}

func TestNativeUsageChatKeepsUsageBeforeUnknownEvent(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	body := `data: {"choices":[],"usage":{"prompt_tokens":11,"prompt_tokens_details":{"cached_tokens":4},"completion_tokens":3,"total_tokens":14}}` + "\n\n" +
		`data: {"type":"extension"}` + "\n\ndata: [DONE]\n\n"
	c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
	info.RelayMode = relayconstant.RelayModeChatCompletions

	info.ApiType = constant.APITypeOpenAI
	info.ChannelType = constant.ChannelTypeOpenAI
	info.RequestURLPath = c.Request.URL.Path
	info.ChannelSetting.PassThroughResponseEnabled = true
	result, apiErr := new(Adaptor).DoResponse(c, resp, info)
	require.Nil(t, apiErr)
	require.IsType(t, &dto.Usage{}, result)
	usage := result.(*dto.Usage)
	require.NotNil(t, usage)
	assert.Equal(t, 11, usage.PromptTokens)
	assert.Equal(t, 4, usage.PromptTokensDetails.CachedTokens)
	assert.Equal(t, 3, usage.CompletionTokens)
	assert.Equal(t, 14, usage.TotalTokens)
	assert.Equal(t, body, recorder.Body.String())
}
