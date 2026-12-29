package service

import (
	"fmt"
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

func TestOpenAIWriteBilling(t *testing.T) {
	const model = "gpt-6.3-astra"
	for _, n := range []int{271999, 272000, 272001} {
		for _, fast := range []bool{false, true} {
			for _, split := range []bool{true, false} {
				t.Run(fmt.Sprintf("input=%d/fast=%t/details=%t", n, fast, split), func(t *testing.T) {
					expr := `len <= 272000 ? tier("standard",p*8+c*40+cr*0.4+cc*10) : tier("long",p*16+c*60+cr*0.8+cc*20)`
					boost := 1
					if fast {
						expr = `len <= 272000 ? tier("fast",p*16+c*80+cr*0.8+cc*20) : tier("fast_long",p*32+c*120+cr*1.6+cc*40)`
						boost = 2
					}
					var usage dto.Usage
					details := `{"cached_tokens":4000,"cache_write_tokens":7000}`
					if split {
						details = `{"cached_tokens":4000,"cache_write_tokens":7000,"cache_write_tokens_details":{"ttl_30m_tokens":3000,"ttl_12h_tokens":4000}}`
					}
					require.NoError(t, common.Unmarshal([]byte(details), &usage.PromptTokensDetails))
					usage.PromptTokens, usage.CompletionTokens, usage.TotalTokens = n, 100, n+100
					input, output, read := 8, 40, 1600
					if n > 272000 {
						input, output, read = 16, 60, 3200
					}
					ordinary := n - 4000
					if split {
						ordinary = ordinary - 7000 + 3000*5/4 + 4000*5/2
					}
					want := (ordinary*input + 100*output + read) * boost / 2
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
					PostTextConsumeQuota(ctx, info, &usage, nil)
					var logs int64
					require.NoError(t, dbmodel.LOG_DB.Model(&dbmodel.Log{}).Where("user_id = ?", 41).Count(&logs).Error)
					require.EqualValues(t, 1, logs)
					log := getLastLog(t)
					require.Equal(t, want, log.Quota)
					require.NoError(t, info.Billing.Settle(want))
					require.Equal(t, log.Quota, 10000000-getUserQuota(t, 41))
					if split {
						require.Contains(t, log.Other, `"ttl_12h_tokens":4000`)
					} else {
						require.Contains(t, log.Other, `"cache_write_unsplit_tokens":7000`)
					}
				})
			}
		}
	}
}

func TestOpenAIWriteIncompleteAndRatio(t *testing.T) {
	for _, tc := range []struct {
		details                    string
		short, long, unknown, want int
	}{
		{`{"cache_write_tokens":70,"cache_write_tokens_details":{"ttl_12h_tokens":40}}`, 0, 40, 30, 220},
		{`{"cache_write_tokens":70,"cache_write_tokens_details":{"ttl_30m_tokens":60,"ttl_12h_tokens":40}}`, 0, 0, 70, 100},
		{`{"cache_write_tokens_details":{"ttl_30m_tokens":20,"ttl_12h_tokens":10}}`, 20, 10, 0, 140},
	} {
		var usage dto.Usage
		require.NoError(t, common.Unmarshal([]byte(tc.details), &usage.PromptTokensDetails))
		usage.PromptTokens = 50 + tc.unknown + tc.short + tc.long
		a, b, c := usage.OpenAIWrites()
		require.Equal(t, []int{tc.short, tc.long, tc.unknown}, []int{a, b, c})
		info := makeRelayInfo(t, `tier("base",p*2)`, 1, 10, 1)
		info.PriceData.ModelRatio = 2
		ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
		// Only known lifetimes get a premium. The remainder stays in the input.
		require.Equal(t, tc.want+tc.unknown*2+(tc.short+tc.long)*2, calculateTextQuotaSummary(ctx, info, &usage).Quota)
	}
}
