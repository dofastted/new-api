package channel

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

func TestNativeCustomRoutes(t *testing.T) {
	info := &relaycommon.RelayInfo{RelayFormat: types.RelayFormatGemini, RelayMode: relayconstant.RelayModeGemini, RequestURLPath: "/v1beta/models/test:streamGenerateContent?alt=sse", ChannelMeta: &relaycommon.ChannelMeta{ApiType: constant.APITypeAdvancedCustom, ChannelType: constant.ChannelTypeAdvancedCustom}}
	info.ChannelSetting.PassThroughResponseEnabled = true
	route := dto.AdvancedCustomRoute{IncomingPath: "/v1beta/models/{model}:streamGenerateContent", Converter: dto.AdvancedCustomConverterNone}
	info.ChannelOtherSettings.AdvancedCustom = &dto.AdvancedCustomConfig{Routes: []dto.AdvancedCustomRoute{route}}
	assert.True(t, NativeResponseEnabled(info))
	info.ChannelOtherSettings.AdvancedCustom.Routes[0].Converter = dto.AdvancedCustomConverterGeminiGenerateContentToOpenAIChatCompletions
	assert.False(t, NativeResponseEnabled(info))
	info.ApiType = constant.APITypeOpenAI
	assert.False(t, NativeResponseEnabled(info))
}

func TestNativeUsageQueueDoesNotBackpressureWriter(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var observed []string
	side := newUsageObserver(true, func(_ string, b []byte) error {
		if len(observed) == 0 {
			close(started)
			<-release
		}
		observed = append(observed, string(b))
		return nil
	})
	side.offer([]byte("data: first\n\n"))
	<-started
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		for range 64 {
			side.offer([]byte("data: middle\n\n"))
		}
		side.offer([]byte("data: last\n\n"))
	}()
	select {
	case <-sent:
	case <-time.After(2 * time.Second):
		t.Error("accounting stalled the writer")
	}
	close(release)
	<-sent
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	side.close(c)
	assert.Equal(t, observationGap, side.issues)
	assert.Equal(t, "last", observed[len(observed)-1])
}

func TestNativeUsageObservationRecovery(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	var last string
	side := newUsageObserver(true, func(_ string, b []byte) error {
		if string(b) == "invalid" {
			return errors.New("invalid event")
		}
		last = string(b)
		return nil
	})
	side.offer(bytes.Repeat([]byte("x"), maxObservedBytes+1))
	side.offer([]byte("\r\n\r\ndata: invalid\n\ndata: final\n\n"))
	side.close(c)
	assert.Equal(t, observationOversize|observationDecode, side.issues)
	assert.Equal(t, "final", last)
}
