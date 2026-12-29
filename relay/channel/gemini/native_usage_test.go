package gemini

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNativeUsageGeminiRecoversAfterMalformedEvent(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1beta/models/test:streamGenerateContent", nil)
	info := &relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "gemini-test"},
		RelayFormat: types.RelayFormatGemini,
		RelayMode:   relayconstant.RelayModeGemini,
		IsStream:    true,
		DisablePing: true,
	}
	body := `data: {"usageMetadata":{"promptTokenCount":8,"candidatesTokenCount":1,"totalTokenCount":9}}` + "\n\n" +
		"data: {\n\n" +
		`data: {"usageMetadata":{"promptTokenCount":8,"toolUsePromptTokenCount":3,"cachedContentTokenCount":4,"candidatesTokenCount":2,"thoughtsTokenCount":1,"totalTokenCount":14}}` + "\n\n"
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}

	info.ApiType = constant.APITypeGemini
	info.ChannelType = constant.ChannelTypeGemini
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
	assert.Equal(t, 1, usage.CompletionTokenDetails.ReasoningTokens)
	assert.Equal(t, 14, usage.TotalTokens)
	assert.Equal(t, body, recorder.Body.String())
}

func TestNativeUsageGeminiJSONBlock(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "gemini-test"}}
	observe, finish := NewNativeUsage(c, info)
	require.Error(t, observe("", []byte("{")))
	require.NoError(t, observe("", []byte(`{"promptFeedback":{"blockReason":"SAFETY"},"usageMetadata":{"promptTokenCount":11,"totalTokenCount":11,"cachedContentTokenCount":4}}`)))
	usage := finish()
	assert.Equal(t, "gemini_block_reason=SAFETY", common.GetContextKeyString(c, constant.ContextKeyAdminRejectReason))
	assert.Equal(t, 11, usage.PromptTokens)
	assert.Equal(t, 4, usage.PromptTokensDetails.CachedTokens)
	assert.Zero(t, usage.CompletionTokens)
	assert.False(t, c.Writer.Written())
}

func TestNativeUsageGeminiInterruptedText(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	info := &relaycommon.RelayInfo{
		ChannelMeta:  &relaycommon.ChannelMeta{UpstreamModelName: "gemini-test"},
		IsStream:     true,
		StreamStatus: relaycommon.NewStreamStatus(),
	}
	info.SetEstimatePromptTokens(7)
	observe, finish := NewNativeUsage(c, info)
	prefix := strings.Repeat("text ", 14000)
	require.NoError(t, observe("", []byte(`{"candidates":[{"content":{"parts":[{"text":"`+prefix+`"}]}}]}`)))
	require.Error(t, observe("", []byte("{")))
	require.NoError(t, observe("", []byte(`{"candidates":[{"content":{"parts":[{"text":"tail fragment"}]}}]}`)))
	require.NoError(t, observe("", []byte(`{"error":{"code":429,"message":"limited"}}`)))
	usage := finish()
	assert.True(t, info.StreamStatus.HasErrors())
	assert.Equal(t, 7, usage.PromptTokens)
	assert.Equal(t, service.EstimateTokenByModel(info.UpstreamModelName, prefix)+service.EstimateTokenByModel(info.UpstreamModelName, "tail fragment"), usage.CompletionTokens)
	assert.Equal(t, 7+usage.CompletionTokens, usage.TotalTokens)
	assert.False(t, c.Writer.Written())
}

func TestNativeUsageGeminiImageFallback(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	info := &relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "gemini-test"},
		IsStream:    true,
	}
	observe, finish := NewNativeUsage(c, info)
	require.NoError(t, observe("", []byte(`{"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"image/png","data":"YQ=="}}]}}]}`)))
	assert.Equal(t, 1400, finish().CompletionTokens)
	assert.False(t, c.Writer.Written())
}

func TestNativeUsageGeminiBeforeAndAfterGeneration(t *testing.T) {
	for _, tc := range []struct {
		data          string
		prompt, cache int
	}{
		{`{}`, 0, 0},
		{`{"usageMetadata":{"promptTokenCount":9,"cachedContentTokenCount":4,"totalTokenCount":9}}`, 9, 4},
		{`{"usageMetadata":{"promptTokenCount":9,"cachedContentTokenCount":4}}`, 9, 4},
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		info := &relaycommon.RelayInfo{IsStream: true, ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "gemini-test"}}
		info.SetEstimatePromptTokens(123456)
		observe, finish := NewNativeUsage(c, info)
		require.NoError(t, observe("", []byte(tc.data)))
		require.NoError(t, observe("error", []byte(`{"error":{"code":504}}`)))
		usage := finish()
		assert.True(t, info.StreamStatus.HasErrors())
		assert.Equal(t, tc.prompt, usage.PromptTokens)
		assert.Equal(t, tc.prompt, usage.TotalTokens)
		assert.Equal(t, tc.cache, usage.PromptTokensDetails.CachedTokens)
	}
}
