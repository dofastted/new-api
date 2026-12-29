package channel

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
)

// This predicate is shared by the pre-header pinger and the response adaptors.
// Check both ends: chat-via-Responses temporarily changes RelayMode.
func NativeResponseEnabled(info *relaycommon.RelayInfo) bool {
	if info == nil || info.ChannelMeta == nil || !info.ChannelSetting.PassThroughResponseEnabled || info.ChannelSetting.ThinkingToContent || info.ChannelSetting.ForceFormat {
		return false
	}
	if info.GetFinalRequestRelayFormat() != info.RelayFormat {
		return false
	}
	path, _, _ := strings.Cut(info.RequestURLPath, "?")
	custom := false
	if info.ApiType == constant.APITypeAdvancedCustom {
		route, ok := info.ChannelOtherSettings.AdvancedCustom.MatchPath(path)
		custom = ok && route.SupportsPassThroughBody()
	}
	switch info.RelayFormat {
	case types.RelayFormatClaude:
		return (custom || info.ApiType == constant.APITypeAnthropic) && info.RelayMode != relayconstant.RelayModeResponses
	case types.RelayFormatOpenAIResponses:
		return info.RelayMode == relayconstant.RelayModeResponses && (custom || info.ApiType == constant.APITypeOpenAI || info.ApiType == constant.APITypeCodex)
	case types.RelayFormatOpenAI:
		return info.RelayMode == relayconstant.RelayModeChatCompletions && (custom || info.ApiType == constant.APITypeOpenAI)
	case types.RelayFormatGemini:
		return (custom || info.ApiType == constant.APITypeGemini) && info.RelayMode == relayconstant.RelayModeGemini && (strings.HasSuffix(path, ":streamGenerateContent") || strings.HasSuffix(path, ":generateContent"))
	}
	return false
}

func clientCancelled() *types.NewAPIError {
	return types.NewErrorWithStatusCode(context.Canceled, "client_cancelled", 499, types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
}

type usageFactory func(*gin.Context, *relaycommon.RelayInfo) (func(string, []byte) error, func() *dto.Usage)

type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelOnClose) Close() error {
	b.cancel()
	return b.ReadCloser.Close()
}

// The response body outlives Do. Stop the header timer when headers arrive,
// but keep the request context alive until its body is closed.
func awaitNativeHeaders(client *http.Client, req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancel(req.Context())
	timer := time.AfterFunc(time.Duration(constant.StreamingTimeout)*time.Second, cancel)
	resp, err := client.Do(req.WithContext(ctx))
	if !timer.Stop() {
		cancel()
		if resp != nil {
			resp.Body.Close()
		}
		return nil, context.DeadlineExceeded
	}
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = &cancelOnClose{resp.Body, cancel}
	return resp, nil
}

// ForwardNativeResponse has a single writer. No parsing result is ever a
// reason to change the bytes, retry a committed request, or append an error.
func ForwardNativeResponse(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo, newUsage usageFactory) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		return nil, types.NewError(errors.New("missing upstream body"), types.ErrorCodeBadResponse)
	}
	defer resp.Body.Close()
	info.StreamStatus = relaycommon.NewStreamStatus()
	info.IsStream = info.IsStream || strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream")
	timeout := time.Duration(constant.StreamingTimeout) * time.Second
	var expired atomic.Bool
	var timer *time.Timer
	if info.IsStream && timeout > 0 {
		timer = time.AfterFunc(timeout, func() { expired.Store(true); resp.Body.Close() })
		defer timer.Stop()
	}
	var reader io.Reader = resp.Body
	if !resp.Uncompressed {
		switch strings.ToLower(strings.TrimSpace(strings.Join(resp.Header.Values("Content-Encoding"), ","))) {
		case "", "identity":
		case "gzip":
			gz, err := gzip.NewReader(reader)
			if err != nil {
				if c.Request.Context().Err() != nil {
					return nil, clientCancelled()
				}
				return nil, types.NewError(err, types.ErrorCodeReadResponseBodyFailed)
			}
			defer gz.Close()
			reader = gz
		default:
			return nil, types.NewError(errors.New("unsupported upstream response encoding"), types.ErrorCodeBadResponse)
		}
	}
	observe, finish := newUsage(c, info)
	side := newUsageObserver(info.IsStream, observe)
	defer side.close(c)
	buf := make([]byte, 16<<10)
	committed := false
	for {
		n, err := reader.Read(buf)
		if n > 0 {
			if timer != nil {
				timer.Reset(timeout)
			}
			if !committed {
				c.Set("native_response_committed", true)
				setNativeHeaders(c.Writer.Header(), resp.Header, info.IsStream)
				info.SetFirstResponseTime()
				c.Status(resp.StatusCode)
				committed = true
			}
			helper.ExtendWriteDeadline(c)
			written, writeErr := c.Writer.Write(buf[:n])
			if writeErr == nil && info.IsStream {
				writeErr = helper.FlushWriter(c)
			}
			side.offer(buf[:n])
			if writeErr != nil || written != n {
				info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonClientGone, context.Canceled)
				break
			}
		}
		if c.Request.Context().Err() != nil {
			if !committed {
				return nil, clientCancelled()
			}
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonClientGone, context.Canceled)
			break
		}
		if expired.Load() {
			err = context.DeadlineExceeded
		}
		if err == nil {
			continue
		}
		if !committed {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return nil, types.NewError(err, types.ErrorCodeReadResponseBodyFailed)
		}
		switch {
		case err == io.EOF:
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonEOF, nil)
		case errors.Is(err, context.DeadlineExceeded):
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonTimeout, context.DeadlineExceeded)
		default:
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonScannerErr, io.ErrUnexpectedEOF)
		}
		break
	}
	if timer != nil {
		timer.Stop()
	}
	side.close(c)
	return finish(), nil
}

// Keep the newest buffers under pressure so terminal usage can still be
// observed. A sequence gap invalidates the partial event, never the wire.
type usageChunk struct {
	seq  uint64
	data []byte
}

type usageObserver struct {
	queue   chan usageChunk
	done    chan struct{}
	seq     uint64
	issues  observationIssues
	entity  []byte
	observe func(string, []byte) error
}

func newUsageObserver(stream bool, observe func(string, []byte) error) *usageObserver {
	if !stream {
		// JSON has a single boundary. Decode after forwarding, without dropping
		// the beginning of a large entity if the SSE queue would have filled.
		return &usageObserver{observe: observe}
	}
	o := &usageObserver{queue: make(chan usageChunk, 32), done: make(chan struct{})}
	go func() {
		defer close(o.done)
		defer func() {
			if recover() != nil {
				o.issues |= observationPanic
			}
		}()
		var seq uint64
		var parser eventParser
		for chunk := range o.queue {
			if chunk.seq != seq {
				o.issues |= observationGap
				parser = eventParser{skip: true, hasLine: true}
			}
			seq = chunk.seq + 1
			o.issues |= parser.feed(chunk.data, observe)
		}
		o.issues |= parser.feed([]byte("\n\n"), observe)
	}()
	return o
}

func (o *usageObserver) offer(data []byte) {
	if o.observe != nil {
		if len(o.entity)+len(data) > 8<<20 {
			o.issues |= observationOversize
			o.entity = nil
		} else if o.issues == 0 {
			o.entity = append(o.entity, data...)
		}
		return
	}
	chunk := usageChunk{o.seq, bytes.Clone(data)}
	o.seq++
	select {
	case o.queue <- chunk:
		return
	default:
	}
	select {
	case <-o.queue:
	default:
	}
	o.queue <- chunk // single producer, at least one free slot
}

func (o *usageObserver) close(c *gin.Context) {
	if o.observe != nil {
		observe := o.observe
		o.observe = nil
		if len(o.entity) > 0 && observe("", o.entity) != nil {
			o.issues |= observationDecode
		}
	} else if o.queue != nil {
		close(o.queue)
		<-o.done
		o.queue = nil
	} else {
		return
	}
	if o.issues != 0 {
		// Parser errors and event payloads may contain sensitive data.
		logger.LogWarn(c, fmt.Sprintf("native response usage observation incomplete: queue_gap=%t oversize=%t decode=%t panic=%t claude_final_output=%t",
			o.issues&observationGap != 0, o.issues&observationOversize != 0,
			o.issues&observationDecode != 0, o.issues&observationPanic != 0, c.GetBool("native_claude_final_output")))
	}
}
