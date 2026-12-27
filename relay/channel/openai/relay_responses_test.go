package openai

import (
	"net/http"
	"testing"

	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The upstream answers HTTP 200 and then reports the failure inside the stream.
// The client must still get the event, and the stream must not count as a clean end.
func TestOaiResponsesStreamHandlerRecordsUpstreamFailure(t *testing.T) {
	oldMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(oldMode) })

	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	tests := []struct {
		name       string
		event      string
		wantErrors []string
	}{
		{
			name:       "response.failed without error type",
			event:      `{"type":"response.failed","response":{"id":"resp_1","status":"failed","error":{"code":"unsupported_persisted_item_context","message":"cannot replay"}}}`,
			wantErrors: []string{"response.failed: unsupported_persisted_item_context: cannot replay"},
		},
		{
			name:       "response.failed without details",
			event:      `{"type":"response.failed","response":{"id":"resp_1","status":"failed"}}`,
			wantErrors: []string{"response.failed"},
		},
		{
			name:       "error event with top-level fields",
			event:      `{"type":"error","code":"server_error","message":"upstream broke"}`,
			wantErrors: []string{"error: server_error: upstream broke"},
		},
		{
			name:       "error event with nested error",
			event:      `{"type":"error","status":400,"error":{"code":"invalid_value","message":"bad input"}}`,
			wantErrors: []string{"error: invalid_value: bad input"},
		},
		{
			name:  "response.completed",
			event: `{"type":"response.completed","response":{"id":"resp_1","status":"completed","usage":{"input_tokens":2,"output_tokens":3,"total_tokens":5}}}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, recorder, resp, info := newResponsesChatTestContext(t, "data: "+tt.event+"\n\n", true)

			_, apiErr := OaiResponsesStreamHandler(c, info, resp)

			// Bytes are already on the wire, so a returned error would start a second attempt.
			require.Nil(t, apiErr)
			assert.Equal(t, http.StatusOK, recorder.Code)
			assert.Contains(t, recorder.Body.String(), "data: "+tt.event)

			require.NotNil(t, info.StreamStatus)
			assert.Equal(t, relaycommon.StreamEndReasonEOF, info.StreamStatus.EndReason)
			var got []string
			for _, entry := range info.StreamStatus.Errors {
				got = append(got, entry.Message)
			}
			assert.Equal(t, tt.wantErrors, got)
		})
	}
}
