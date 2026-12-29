package service

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	dbmodel "github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestOpenAIImageTokenBilling(t *testing.T) {
	const expr = `tier("images",p*5+cr*1.25+img*8+img_cr*2+img_o*30)`
	for _, model := range []string{"gpt-image-2.5-flare", "gpt-image-2.5-sunburst", "gpt-image-2.6-flare", "gpt-image-2.6-sunburst"} {
		for _, test := range []struct {
			name, details string
			cost          int
			incomplete    bool
		}{
			{"generation", `"input_tokens_details":{"text_tokens":100,"image_tokens":0}`, 3250, false},
			{"edit", `"input_tokens_details":{"text_tokens":40,"image_tokens":60}`, 3340, false},
			{"mixed", `"input_tokens_details":{"text_tokens":40,"image_tokens":60},"cached_tokens":40,"cached_tokens_details":{"cached_text_tokens":16,"cached_image_tokens":24}`, 3238, false},
			{"incomplete", `"cached_tokens":40`, 3000, true},
			{"ambiguous", `"input_tokens_details":{"text_tokens":40,"image_tokens":60},"cached_tokens":40`, 3000, true},
		} {
			t.Run(model+"/"+test.name, func(t *testing.T) {
				var usage dto.Usage
				require.NoError(t, common.Unmarshal([]byte(`{"input_tokens":100,"output_tokens":200,`+test.details+`}`), &usage))
				usage.PromptTokens, usage.CompletionTokens, usage.TotalTokens = 100, 200, 300
				want := test.cost
				truncate(t)
				require.NoError(t, dbmodel.DB.Create(&dbmodel.User{Id: 41, Username: "meter_test", AffCode: "meter_fixture", Quota: 10000000, Status: common.UserStatusEnabled}).Error)
				seedChannel(t, 42)
				ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
				ctx.Request = httptest.NewRequest("POST", "/v1/responses", nil)
				info := makeRelayInfo(t, expr, 1, 100, 1)
				info.ChannelMeta = &relaycommon.ChannelMeta{}
				info.UserId, info.ChannelId, info.IsPlayground, info.StartTime = 41, 42, true, time.Now()
				info.OriginModelName = model
				wallet := &WalletFunding{userId: 41}
				require.NoError(t, wallet.PreConsume(info.FinalPreConsumedQuota))
				info.Billing = &BillingSession{relayInfo: info, funding: wallet, preConsumedQuota: info.FinalPreConsumedQuota}
				info.PriceData.AddOtherRatio("n", 4)
				ctx.Set("image_generation_call", true)
				PostTextConsumeQuota(ctx, info, &usage, nil)
				var logs int64
				require.NoError(t, dbmodel.LOG_DB.Model(&dbmodel.Log{}).Where("user_id = ?", 41).Count(&logs).Error)
				require.EqualValues(t, 1, logs)
				log := getLastLog(t)
				require.Equal(t, want, log.Quota)
				require.NoError(t, info.Billing.Settle(want))
				require.Equal(t, log.Quota, 10000000-getUserQuota(t, 41))
				require.Contains(t, log.Other, `"image_usage"`)
				require.Equal(t, test.incomplete, containsImageIncomplete(log.Other))
			})
		}
	}
}
func containsImageIncomplete(other string) bool {
	var o map[string]any
	_ = common.Unmarshal([]byte(other), &o)
	return o["image_usage_incomplete"] != nil
}

func TestResponsesToolUsesOneAggregateAndKeepsBaseCharge(t *testing.T) {
	const expr = `tier("images",p*5+cr*1.25+img*8+img_cr*2+img_o*30)`
	for _, test := range []struct {
		name, details string
		want          int
		missing       bool
	}{
		{"mixed", `,"cached_tokens":40,"cached_tokens_details":{"cached_text_tokens":16,"cached_image_tokens":24}`, 3238, false},
		{"cache unknown", "", 3000, true},
		{"cache mismatch", `,"cached_tokens":39,"cached_tokens_details":{"cached_text_tokens":16,"cached_image_tokens":24}`, 3000, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var r dto.OpenAIResponsesResponse
			require.NoError(t, common.Unmarshal([]byte(`{"output":[{"type":"image_generation_call"},{"type":"image_generation_call"}],"tool_usage":{"image_gen":{"input_tokens":100,"output_tokens":200,"input_tokens_details":{"text_tokens":40,"image_tokens":60}`+test.details+`}}}`), &r))
			ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
			ctx.Request = httptest.NewRequest("POST", "/v1/responses", nil)
			ctx.Set("image_tool_price", imageToolPrice{"gpt-image-2.6-flare", expr})
			ctx.Set("image_generation_call", true)
			ObserveImageResponse(ctx, &r)
			ObserveImageResponse(ctx, &r)
			info := makeRelayInfo(t, `tier("base",p*2+c*10)`, 1, 100, 1)
			info.ChannelMeta = &relaycommon.ChannelMeta{}
			usage := &dto.Usage{PromptTokens: 50, CompletionTokens: 10, TotalTokens: 60}
			s := calculateTextQuotaSummary(ctx, info, usage)
			require.Zero(t, s.ImageGenerationCallPrice)
			require.Equal(t, test.missing, s.imageMeter.Incomplete != "")
			require.Equal(t, test.want+100, composeTieredTextQuota(info, s, 100, nil))
		})
	}
}
