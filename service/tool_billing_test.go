package service

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestComputeToolCallQuotaUsesCapturedDefaultPolicy(t *testing.T) {
	priceData := capturedPerTokenPriceDataForTest(t, "o1", types.PriceData{
		ModelRatio:      1,
		CompletionRatio: 1,
		GroupRatioInfo:  types.GroupRatioInfo{GroupRatio: 1},
	})

	result := ComputeToolCallQuota(ToolCallUsage{
		ModelName:              "o1",
		WebSearchCalls:         1,
		WebSearchToolName:      "web_search_preview",
		FileSearchCalls:        2,
		ImageGenerationCall:    true,
		ImageGenerationQuality: "low",
		ImageGenerationSize:    "1024x1024",
	}, priceData)

	require.Equal(t, 13000, result.TotalQuota)
	require.Equal(t, []ToolCallItem{
		{Name: "web_search_preview", CallCount: 1, PricePer1K: 10, TotalPrice: 0.01, Quota: 5000},
		{Name: "file_search", CallCount: 2, PricePer1K: 2.5, TotalPrice: 0.005, Quota: 2500},
		{Name: "image_generation", CallCount: 1, PricePer1K: 0.011, TotalPrice: 0.011, Quota: 5500},
	}, result.Items)
}

func TestComputeToolCallQuotaUsesCapturedModelPrefixPriceAndGroupRatio(t *testing.T) {
	priceData := capturedPerTokenPriceDataForTest(t, "gpt-4.1-mini", types.PriceData{
		ModelRatio:      1,
		CompletionRatio: 1,
		GroupRatioInfo:  types.GroupRatioInfo{GroupRatio: 1.25},
	})

	result := ComputeToolCallQuota(ToolCallUsage{
		ModelName:         "gpt-4.1-mini",
		WebSearchCalls:    2,
		WebSearchToolName: "web_search_preview",
	}, priceData)

	require.Equal(t, 31250, result.TotalQuota)
	require.Equal(t, []ToolCallItem{
		{Name: "web_search_preview", CallCount: 2, PricePer1K: 25, TotalPrice: 0.05, Quota: 31250},
	}, result.Items)
}

func TestComputeToolCallQuotaMissingOrMalformedCaptureFailsClosed(t *testing.T) {
	usage := ToolCallUsage{
		ModelName:         "o1",
		WebSearchCalls:    1,
		WebSearchToolName: "web_search_preview",
	}
	valid := capturedPerTokenPriceDataForTest(t, "o1", types.PriceData{
		ModelRatio:      1,
		CompletionRatio: 1,
		GroupRatioInfo:  types.GroupRatioInfo{GroupRatio: 1},
	})

	tests := map[string]types.PriceData{
		"missing decision": {GroupRatioInfo: types.GroupRatioInfo{GroupRatio: 1}},
		"missing policy hash": func() types.PriceData {
			fixture := valid
			fixture.BillingDecision.PolicyHash = ""
			return fixture
		}(),
		"malformed policy JSON": func() types.PriceData {
			fixture := valid
			fixture.BillingDecision.PolicyJSON = `{"schema_version":`
			return fixture
		}(),
		"missing policy schema": func() types.PriceData {
			fixture := valid
			fixture.BillingDecision.PolicyJSON = `{"tool_prices":{"web_search_preview":10}}`
			return fixture
		}(),
	}

	for name, priceData := range tests {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, ToolCallResult{}, ComputeToolCallQuota(usage, priceData))
		})
	}
}

func TestCalculateTextQuotaSummaryUsesCapturedGeminiAudioPrice(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	priceData := capturedPerTokenPriceDataForTest(t, "gemini-audio-test", types.PriceData{
		ModelRatio:      1,
		CompletionRatio: 1,
		GroupRatioInfo:  types.GroupRatioInfo{GroupRatio: 1},
	})
	policyJSON, policyHash, err := model.MarshalBillingModifierPolicyDocument(model.BillingModifierPolicyDocument{
		SchemaVersion: model.BillingModifierPolicySchemaV1,
		GeminiAudio: map[string]float64{
			"gemini-audio*": 4,
		},
	})
	require.NoError(t, err)
	priceData.BillingDecision.PolicyJSON = policyJSON
	priceData.BillingDecision.PolicyHash = policyHash

	relayInfo := &relaycommon.RelayInfo{
		OriginModelName: "gemini-audio-test",
		PriceData:       priceData,
		StartTime:       time.Now(),
	}
	usage := &dto.Usage{
		PromptTokens: 1000,
		PromptTokensDetails: dto.InputTokenDetails{
			AudioTokens: 100,
		},
	}

	summary := calculateTextQuotaSummary(ctx, relayInfo, usage)

	require.Equal(t, 4.0, summary.AudioInputPrice)
	require.Equal(t, 1100, summary.Quota)
}
