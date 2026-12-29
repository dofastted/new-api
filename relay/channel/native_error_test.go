package channel

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNativeErrorBodyLimits(t *testing.T) {
	info := &relaycommon.RelayInfo{RelayFormat: types.RelayFormatClaude, ChannelMeta: &relaycommon.ChannelMeta{ApiType: constant.APITypeAnthropic}}
	info.ChannelSetting.PassThroughResponseEnabled = true
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	const payload = `{"error":{"message":"provider busy","type":"overloaded_error"}}`
	compressed := func(text string) io.Reader {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		_, err := io.WriteString(gz, text)
		require.NoError(t, err)
		require.NoError(t, gz.Close())
		return &buf
	}
	large := strings.Repeat("x", (1<<20)+32)
	plain := strings.NewReader(large)
	for _, tt := range []struct {
		name, encoding string
		body           io.Reader
	}{
		{"oversize", "identity", plain},
		{"expanded", "gzip", compressed(large)},
		{"incomplete", "", io.MultiReader(strings.NewReader(payload), iotest.ErrReader(io.ErrUnexpectedEOF))},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resp := &http.Response{StatusCode: 502, Header: http.Header{"Content-Encoding": {tt.encoding}}, Body: io.NopCloser(tt.body)}
			err := HandleUpstreamError(c, info, resp)
			require.NotNil(t, err)
			assert.Nil(t, err.UpstreamResponse)
			assert.Equal(t, 502, err.StatusCode)
			assert.False(t, c.Writer.Written())
		})
	}
	assert.Equal(t, 31, plain.Len(), "read at most one byte past the limit")
	resp := &http.Response{StatusCode: 500, Header: http.Header{"Content-Encoding": {"gzip"}}, Body: io.NopCloser(compressed(payload))}
	err := HandleUpstreamError(c, info, resp)
	require.NotNil(t, err.UpstreamResponse)
	assert.Equal(t, "provider busy", err.Error())
	assert.Equal(t, payload, string(err.UpstreamResponse.Body))
	assert.Empty(t, err.UpstreamResponse.Header.Get("Content-Encoding"))
	info.ApiType = constant.APITypeOpenAI
	resp.Body = io.NopCloser(strings.NewReader(payload))
	resp.Header = nil
	assert.Nil(t, HandleUpstreamError(c, info, resp).UpstreamResponse)
	info.ApiType = constant.APITypeAnthropic
	ctx, cancel := context.WithCancel(c.Request.Context())
	c.Request = c.Request.WithContext(ctx)
	cancel()
	resp.Body = http.NoBody
	err = HandleUpstreamError(c, info, resp)
	assert.True(t, types.IsClientCanceledError(err))
	assert.Equal(t, 499, err.StatusCode)
	assert.Nil(t, err.UpstreamResponse)
}
