package channel

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
)

const maxNativeErrorBody = 1 << 20

// HandleUpstreamError never commits a response. Retry, circuit breaking and
// accounting still see the parsed error, including the channel's status mapping.
func HandleUpstreamError(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) *types.NewAPIError {
	ctx := c.Request.Context()
	if resp.StatusCode < 400 || !NativeResponseEnabled(info) {
		return service.RelayErrorHandler(ctx, resp, false)
	}
	defer service.CloseResponseBodyGracefully(resp)
	body, err := readNativeErrorBody(resp)
	if ctx.Err() == context.Canceled {
		return clientCancelled()
	}
	copyResp := *resp
	if err != nil || len(body) > maxNativeErrorBody {
		// Never expose a partial document or feed it to classification as valid JSON.
		logger.LogWarn(c, "incomplete or oversized upstream error, using gateway error format")
		copyResp.Body = http.NoBody
		return service.RelayErrorHandler(ctx, &copyResp, false)
	}
	copyResp.Body = io.NopCloser(bytes.NewReader(body))
	parsed := service.RelayErrorHandler(ctx, &copyResp, false)
	header := make(http.Header)
	hop := connectionFields(resp.Header)
	for _, name := range []string{"Content-Type", "Retry-After", "Request-Id", "X-Request-Id", "X-Goog-Request-Id", "Openai-Processing-Ms", "Openai-Version"} {
		if values := resp.Header.Values(name); !hop[name] && len(values) > 0 {
			header[name] = append([]string(nil), values...)
		}
	}
	parsed.UpstreamResponse = &types.UpstreamErrorResponse{Status: resp.StatusCode, Header: header, Body: body}
	return parsed
}

func readNativeErrorBody(resp *http.Response) ([]byte, error) {
	reader := io.LimitReader(resp.Body, maxNativeErrorBody+1)
	if !resp.Uncompressed {
		switch strings.ToLower(strings.TrimSpace(strings.Join(resp.Header.Values("Content-Encoding"), ","))) {
		case "", "identity":
		case "gzip":
			gz, err := gzip.NewReader(reader)
			if err != nil {
				return nil, err
			}
			defer gz.Close()
			reader = io.LimitReader(gz, maxNativeErrorBody+1)
		default:
			return nil, http.ErrNotSupported
		}
	}
	return io.ReadAll(reader)
}
