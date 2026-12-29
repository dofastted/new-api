package claude

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func nativeClaude(t *testing.T) (*gin.Context, *httptest.ResponseRecorder, *relaycommon.RelayInfo) {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader("{}"))
	var settings dto.ChannelSettings
	require.NoError(t, common.UnmarshalJsonStr(`{"pass_through_response_enabled":true,"pass_through_body_enabled":true}`, &settings))
	info := &relaycommon.RelayInfo{IsStream: true, RelayFormat: types.RelayFormatClaude, ChannelMeta: &relaycommon.ChannelMeta{ChannelType: constant.ChannelTypeAnthropic, ApiType: constant.APITypeAnthropic, ChannelSetting: settings, ApiKey: "channel"}}
	return c, w, info
}

func TestNativeClaudeResponse(t *testing.T) {
	old := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = old })
	c, w, info := nativeClaude(t)
	body := ": hello\r\nid: 42\r\nretry: 30\r\nevent: custom\r\ndata:{\"type\":\"ping\"}\r\n\r\ndata: broken\n\n" +
		`data: {"type":"message_start","message":{"model":"claude","usage":{"input_tokens":12,"cache_read_input_tokens":4}}}` + "\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\ndata: \"delta\":{\"stop_reason\":\"refusal\"},\"usage\":{\"output_tokens\":7}}\n\n: 尾"
	resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream; charset=utf-8"}, "Connection": {"X-Private"}, "X-Private": {"hidden"}, "Request-Id": {"fixture"}}, Body: io.NopCloser(strings.NewReader(body))}
	usage, apiErr := new(Adaptor).DoResponse(c, resp, info)
	assert.Equal(t, body, w.Body.String())
	require.Nil(t, apiErr)
	assert.Equal(t, 19, usage.(*dto.Usage).TotalTokens)
	assert.True(t, c.GetBool("native_claude_final_output"))
	assert.Equal(t, 4, usage.(*dto.Usage).PromptTokensDetails.CachedTokens)
	assert.Equal(t, "claude_stop_reason=refusal", common.GetContextKeyString(c, constant.ContextKeyAdminRejectReason))
	assert.Equal(t, resp.Header.Get("Content-Type"), w.Header().Get("Content-Type"))
	assert.Equal(t, "fixture", w.Header().Get("Request-Id"))
	assert.Empty(t, w.Header().Get("X-Private"))
}

func TestClaudeStreamSearchUsage(t *testing.T) {
	const start = `{"type":"message_start","message":{"usage":{"input_tokens":17,"server_tool_use":{"web_search_requests":1}}}}`
	const delta = `{"type":"message_delta","usage":{"output_tokens":4,"server_tool_use":{"web_search_requests":3}}}`
	const missing = `{"type":"message_delta","usage":{"output_tokens":5}}`
	const unrelated = `{"type":"ping","usage":{"server_tool_use":{"web_search_requests":7}}}`
	for _, mode := range []string{"native", "converted"} {
		t.Run(mode, func(t *testing.T) {
			c, w, info := nativeClaude(t)
			frames := []string{start, delta, delta, missing, unrelated}
			if mode == "native" {
				body := "data: " + strings.Join(frames, "\n\ndata: ") + "\n\n"
				resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
				result, err := new(Adaptor).DoResponse(c, resp, info)
				require.Nil(t, err)
				assert.Equal(t, body, w.Body.String())
				assert.Equal(t, 5, result.(*dto.Usage).CompletionTokens)
			} else {
				info.ChannelSetting.PassThroughResponseEnabled = false
				state := &ClaudeResponseInfo{Usage: &dto.Usage{}}
				for _, frame := range frames {
					require.Nil(t, HandleStreamResponseData(c, info, state, frame))
				}
			}
			assert.Equal(t, 3, c.GetInt("claude_web_search_requests"))
		})
	}
}

func TestNativeClaudeRequest(t *testing.T) {
	c, _, info := nativeClaude(t)
	c.Request.Header = http.Header{"User-Agent": {"client"}, "X-App": {"cli"}, "X-Stainless-Os": {"example"}, "Connection": {"X-Stainless-Os"}, "X-Api-Key": {"client"}, "Authorization": {"private"}, "Cookie": {"private"}, "X-Forwarded-For": {"private"}, "X-Stainless-Secret": {"private"}}
	h := http.Header{}
	require.NoError(t, new(Adaptor).SetupRequestHeader(c, &h, info))
	assert.Equal(t, "client", h.Get("User-Agent"))
	assert.Equal(t, "cli", h.Get("X-App"))
	assert.Equal(t, "channel", h.Get("X-Api-Key"))
	for _, k := range []string{"X-Stainless-Os", "Authorization", "Cookie", "X-Forwarded-For", "X-Stainless-Secret"} {
		assert.Empty(t, h.Get(k), k)
	}
	info.RequestURLPath = "/v1/messages/count_tokens"
	path, err := new(Adaptor).GetRequestURL(info)
	require.NoError(t, err)
	assert.Equal(t, info.RequestURLPath, path)
}

func TestNativeClaudeCancelBeforeHeaders(t *testing.T) {
	c, _, info := nativeClaude(t)
	prev := service.GetHttpClient()
	service.SetHttpClientForTest(http.DefaultClient)
	t.Cleanup(func() { service.SetHttpClientForTest(prev) })
	info.ChannelBaseUrl = "https://example.invalid"
	ctx, cancel := context.WithCancel(c.Request.Context())
	cancel()
	c.Request = c.Request.WithContext(ctx)
	_, err := new(Adaptor).DoRequest(c, info, strings.NewReader("{}"))
	var apiErr *types.NewAPIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, 499, apiErr.StatusCode)
	assert.True(t, types.IsSkipRetryError(apiErr))
	assert.False(t, types.IsRecordErrorLog(apiErr))
}

func TestNativeClaudeShapeAndFallback(t *testing.T) {
	old := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = old })
	const start = `{"type":"message_start","message":{"model":"claude","id":"fixture","container":null,"stop_details":null,"diagnostics":{},"usage":{"input_tokens":12,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"inference_geo":"fixture","speed":"standard","output_tokens":1}}}`
	const delta = `{"type":"message_delta","usage":{"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens_details":{},"output_tokens":7}}`
	body := "event: message_start\ndata: " + start + "\n\nevent: message_delta\ndata: " + delta + "\n\n"
	for _, tc := range []struct {
		name     string
		settings dto.ChannelSettings
		native   bool
	}{
		{"default", dto.ChannelSettings{}, false},
		{"body only", dto.ChannelSettings{PassThroughBodyEnabled: true}, false},
		{"response only", dto.ChannelSettings{PassThroughResponseEnabled: true}, true},
		{"thinking", dto.ChannelSettings{PassThroughResponseEnabled: true, ThinkingToContent: true}, false},
		{"format", dto.ChannelSettings{PassThroughResponseEnabled: true, ForceFormat: true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, w, info := nativeClaude(t)
			info.ChannelSetting = tc.settings
			result, apiErr := new(Adaptor).DoResponse(c, &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, info)
			require.Nil(t, apiErr)
			assert.Equal(t, 19, result.(*dto.Usage).TotalTokens)
			if tc.native {
				assert.Equal(t, body, w.Body.String())
				return
			}
			assert.Contains(t, w.Body.String(), "\n\n\n")
		})
	}
}

func TestNativeClaudeTransport(t *testing.T) {
	const terminal = "event: message_delta\r\ndata: {\"type\":\"message_delta\",\"usage\":{\"input_tokens\":10,\"output_tokens\":6}}\r\n\r\n"
	body := []byte(": 🌊\r\n\r\ndata: " + strings.Repeat("x", (1<<20)+1) + "\r\n\r\n" + terminal + "event: unfinished\r\ndata: {")
	for _, coding := range []string{"identity", "gzip", "transport decompressed"} {
		t.Run(coding, func(t *testing.T) {
			c, w, info := nativeClaude(t)
			var b bytes.Buffer
			h := http.Header{"Content-Length": {"1"}, "Transfer-Encoding": {"chunked"}, "Set-Cookie": {"private"}, "Content-Type": {"text/event-stream"}}
			if coding != "identity" {
				h.Set("Content-Encoding", "gzip")
			}
			if coding == "gzip" {
				z := gzip.NewWriter(&b)
				_, err := z.Write(body)
				require.NoError(t, err)
				require.NoError(t, z.Close())
			} else {
				b.Write(body)
			}
			resp := &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(io.MultiReader(bytes.NewReader(b.Next(3)), &b)), Uncompressed: coding == "transport decompressed"}
			result, err := new(Adaptor).DoResponse(c, resp, info)
			require.Nil(t, err)
			assert.True(t, w.Flushed)
			assert.Equal(t, sha256.Sum256(body), sha256.Sum256(w.Body.Bytes()))
			for _, k := range []string{"Content-Encoding", "Content-Length", "Transfer-Encoding", "Set-Cookie"} {
				assert.Empty(t, w.Header().Get(k))
			}
			assert.Equal(t, 16, result.(*dto.Usage).TotalTokens)
		})
	}
}

func TestNativeClaudeReadFailure(t *testing.T) {
	for _, prefix := range []string{"", "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":11,\"output_tokens\":1}}}\n\n: partial"} {
		c, w, info := nativeClaude(t)
		resp := &http.Response{StatusCode: 200, Header: http.Header{"Request-Id": {"test"}}, Body: io.NopCloser(io.MultiReader(strings.NewReader(prefix), iotest.ErrReader(io.ErrUnexpectedEOF)))}
		usage, apiErr := new(Adaptor).DoResponse(c, resp, info)
		if prefix == "" {
			require.NotNil(t, apiErr)
			assert.False(t, c.Writer.Written())
			assert.Empty(t, w.Header().Get("Request-Id"))
			continue
		}
		require.Nil(t, apiErr)
		assert.Equal(t, prefix, w.Body.String())
		assert.Equal(t, 12, usage.(*dto.Usage).TotalTokens)
		assert.False(t, info.StreamStatus.IsNormalEnd())
	}
}

func TestNativeClaudeNoEstimatedPromptForUnstartedTurn(t *testing.T) {
	const ping = ": waiting\r\n\r\nevent: ping\ndata: {\"type\":\"ping\"}\n\n"
	const failed = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\"}}\n\n"
	const start = "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":17,\"output_tokens\":1,\"cache_read_input_tokens\":9}}}\n\n"
	for _, tc := range []struct {
		name, body            string
		broken                bool
		prompt, output, cache int
	}{
		{"error before start", ping + failed, false, 0, 0, 0},
		{"only keepalives", ping, false, 0, 0, 0},
		{"cut before start", ping, true, 0, 0, 0},
		{"error after usage", start + failed, false, 17, 1, 9},
		{"cut after usage", start, true, 17, 1, 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, w, info := nativeClaude(t)
			info.SetEstimatePromptTokens(123456)
			var body io.Reader = strings.NewReader(tc.body)
			if tc.broken {
				body = io.MultiReader(body, iotest.ErrReader(io.ErrUnexpectedEOF))
			}
			resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(body)}
			result, err := new(Adaptor).DoResponse(c, resp, info)
			require.Nil(t, err)
			assert.Equal(t, tc.body, w.Body.String())
			usage := result.(*dto.Usage)
			assert.Equal(t, tc.prompt, usage.PromptTokens)
			assert.Equal(t, tc.output, usage.CompletionTokens)
			assert.Equal(t, tc.prompt+tc.output, usage.TotalTokens)
			assert.Equal(t, tc.cache, usage.PromptTokensDetails.CachedTokens)
			assert.True(t, info.StreamStatus.HasErrors() || !info.StreamStatus.IsNormalEnd())
		})
	}
}

func TestNativeClaudeFinalOutputCounter(t *testing.T) {
	const start = `data: {"type":"message_start","message":{"usage":{"input_tokens":20,"cache_read_input_tokens":12,"output_tokens":1}}}` + "\r\n\r\n"
	const text = `data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"Synthetic text for estimation"}}` + "\n\n"
	for _, tc := range []struct {
		name, content, usage string
		want                 int
	}{
		{"explicit zero", "", `{"output_tokens":0}`, 0},
		{"zero suppresses fallback", text, `{"output_tokens":0}`, 0},
		{"missing counter", "", `{"input_tokens":20}`, 1},
		{"null counter", "", `{"output_tokens":null}`, 1},
		{"nonzero counter", text, `{"output_tokens":6}`, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, w, info := nativeClaude(t)
			body := start + tc.content + `event: message_delta` + "\n" +
				`data: {"type":"message_delta","delta":{"stop_reason":"refusal"},"usage":` + tc.usage + "}\n\n"
			resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
			result, err := new(Adaptor).DoResponse(c, resp, info)
			require.Nil(t, err)
			assert.Equal(t, body, w.Body.String())
			usage := result.(*dto.Usage)
			assert.Equal(t, 20, usage.PromptTokens)
			assert.Equal(t, 12, usage.PromptTokensDetails.CachedTokens)
			assert.Equal(t, tc.want, usage.CompletionTokens)
			assert.Equal(t, 20+tc.want, usage.TotalTokens)
			assert.False(t, common.GetContextKeyBool(c, constant.ContextKeyLocalCountTokens))
			assert.Equal(t, "claude_stop_reason=refusal", common.GetContextKeyString(c, constant.ContextKeyAdminRejectReason))
		})
	}
}

func TestNativeClaudeCancelledTurn(t *testing.T) {
	for _, tc := range []struct {
		name, event   string
		input, output int
	}{
		{"keepalive", `{"type":"ping"}`, 0, 0},
		{"reported", `{"type":"message_start","message":{"usage":{"input_tokens":13,"output_tokens":2}}}`, 13, 2},
		{"text", `{"type":"content_block_delta","delta":{"text":"partial text"}}`, 31, -1},
		{"thinking", `{"type":"content_block_delta","delta":{"thinking":"partial thought"}}`, 31, -1},
		{"tool input", `{"type":"content_block_delta","delta":{"type":"input_json_delta","partial_json":"{\"value\":42"}}`, 31, -1},
		{"initial content", `{"type":"content_block_start","content_block":{"type":"text","text":"initial text"}}`, 31, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, w, info := nativeClaude(t)
			info.SetEstimatePromptTokens(31)
			ctx, cancel := context.WithCancel(c.Request.Context())
			defer cancel()
			c.Request = c.Request.WithContext(ctx)
			r, writer := io.Pipe()
			body := "data: " + tc.event + "\n\n"
			go func() {
				_, _ = io.WriteString(writer, body)
				cancel()
				_ = writer.CloseWithError(context.Canceled)
			}()
			resp := &http.Response{StatusCode: 200, Header: make(http.Header), Body: r}
			result, err := new(Adaptor).DoResponse(c, resp, info)
			require.Nil(t, err)
			assert.Equal(t, body, w.Body.String())
			assert.Equal(t, relaycommon.StreamEndReasonClientGone, info.StreamStatus.EndReason)
			usage := result.(*dto.Usage)
			assert.Equal(t, tc.input, usage.PromptTokens)
			if tc.output < 0 {
				assert.Positive(t, usage.CompletionTokens)
			} else {
				assert.Equal(t, tc.output, usage.CompletionTokens)
			}
			assert.Equal(t, usage.PromptTokens+usage.CompletionTokens, usage.TotalTokens)
		})
	}
}

func TestNativeClaudePreservesCacheOnlyUsage(t *testing.T) {
	c, _, info := nativeClaude(t)
	info.SetEstimatePromptTokens(123456)
	body := "data: " + `{"type":"message_start","message":{"usage":{"cache_read_input_tokens":10,"input_tokens":0}}}` + "\n\ndata: {\"type\":\"error\"}\n\n"
	result, err := new(Adaptor).DoResponse(c, &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, info)
	require.Nil(t, err)
	usage := result.(*dto.Usage)
	assert.Zero(t, usage.PromptTokens)
	assert.Equal(t, 10, usage.PromptTokensDetails.CachedTokens)
	assert.True(t, info.StreamStatus.HasErrors())
	c, _, info = nativeClaude(t)
	info.SetEstimatePromptTokens(123456)
	partial := strings.Replace(body, `data: {"type":"error"}`, `data: {"type":"content_block_delta","delta":{"text":"partial result"}}`, 1)
	result, err = new(Adaptor).DoResponse(c, &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(partial))}, info)
	require.Nil(t, err)
	usage = result.(*dto.Usage)
	assert.Zero(t, usage.PromptTokens)
	assert.Equal(t, 10, usage.PromptTokensDetails.CachedTokens)
	assert.Positive(t, usage.CompletionTokens)
}
