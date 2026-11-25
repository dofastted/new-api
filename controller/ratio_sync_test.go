package controller

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestConvertOpenAIOfficialPricingToRatioData(t *testing.T) {
	body := `
<div data-content-switcher-pane data-value="standard">
<TextTokenPricingTables
  client:load
  tier="standard"
  rows={[
  ["gpt-5.5 (<272K context length)", 5, 0.5, "-", 30],
  ["gpt-5.4-mini", 0.75, 0.075, "-", 4.5],
  ["gpt-5.6-sol", 5, 0.5, 6.25, 30],
  ["gpt-5.6-terra", 2.5, 0.25, 3.125, 15],
  ["gpt-5.6-luna", 1, 0.1, 1.25, 6],
  ["gpt-5-pro", 15, null, 120],
]} />
</div>
<div data-content-switcher-pane data-value="batch" hidden>
<TextTokenPricingTables rows={[
  ["gpt-5.5 (<272K context length)", 2.5, 0.25, "-", 15],
]} />
</div>`

	converted, err := convertOfficialPricingByProvider(service.OfficialPricingProviderOpenAI, strings.NewReader(body))
	require.NoError(t, err)
	modelRatio := converted["model_ratio"].(map[string]any)
	completionRatio := converted["completion_ratio"].(map[string]any)
	cacheRatio := converted["cache_ratio"].(map[string]any)
	require.Equal(t, 2.5, modelRatio["gpt-5.5"])
	require.Equal(t, 0.375, modelRatio["gpt-5.4-mini"])
	require.Equal(t, 2.5, modelRatio["gpt-5.6-sol"])
	require.Equal(t, 1.25, modelRatio["gpt-5.6-terra"])
	require.Equal(t, 0.5, modelRatio["gpt-5.6-luna"])
	require.Equal(t, 7.5, modelRatio["gpt-5-pro"])
	require.Equal(t, 6.0, completionRatio["gpt-5.5"])
	require.Equal(t, 6.0, completionRatio["gpt-5.6-sol"])
	require.Equal(t, 6.0, completionRatio["gpt-5.6-terra"])
	require.Equal(t, 6.0, completionRatio["gpt-5.6-luna"])
	require.Equal(t, 0.1, cacheRatio["gpt-5.5"])
	require.Equal(t, 0.1, cacheRatio["gpt-5.6-sol"])
	require.NotContains(t, modelRatio, "gpt-5.5 (<272K context length)")
}

func TestConvertClaudeOfficialPricingToRatioData(t *testing.T) {
	body := `
| Model             | Base Input Tokens | 5m Cache Writes | 1h Cache Writes | Cache Hits & Refreshes | Output Tokens |
|-------------------|-------------------|-----------------|-----------------|----------------------|---------------|
| Claude Fable 5      | $10 / MTok        | $12.50 / MTok   | $20 / MTok      | $1 / MTok | $50 / MTok    |
| Claude Opus 5       | $5 / MTok         | $6.25 / MTok    | $10 / MTok      | $0.50 / MTok | $25 / MTok    |
| Claude Opus 4.8     | $5 / MTok         | $6.25 / MTok    | $10 / MTok      | $0.50 / MTok | $25 / MTok    |
| Claude Sonnet 4.6   | $3 / MTok         | $3.75 / MTok    | $6 / MTok       | $0.30 / MTok | $15 / MTok    |
| Claude Haiku 4.5  | $1 / MTok         | $1.25 / MTok    | $2 / MTok       | $0.10 / MTok | $5 / MTok     |
| Claude Haiku 5.5 (for prompts up to 100,000 tokens) | $0.10 / MTok | $0.125 / MTok | $0.20 / MTok | $0.01 / MTok | $0.50 / MTok |
| Claude Haiku 5.5 (for prompts over 100,000 tokens) | $0.50 / MTok | $0.625 / MTok | $1 / MTok | $0.05 / MTok | $2.50 / MTok |
`

	converted, err := convertOfficialPricingByProvider(service.OfficialPricingProviderClaude, strings.NewReader(body))

	require.NoError(t, err)
	modelRatio := converted["model_ratio"].(map[string]any)
	completionRatio := converted["completion_ratio"].(map[string]any)
	cacheRatio := converted["cache_ratio"].(map[string]any)
	createCacheRatio := converted["create_cache_ratio"].(map[string]any)
	require.Equal(t, 5.0, modelRatio["claude-fable-5"])
	require.Equal(t, 2.5, modelRatio["claude-opus-5"])
	require.Equal(t, 2.5, modelRatio["claude-opus-5-xhigh"])
	require.Equal(t, 2.5, modelRatio["claude-opus-4-8"])
	require.Equal(t, 1.5, modelRatio["claude-sonnet-4-6"])
	require.Equal(t, 0.5, modelRatio["claude-haiku-4-5"])
	require.Equal(t, 0.05, modelRatio["claude-haiku-5-5"])
	require.Equal(t, 0.05, modelRatio["claude-haiku-5.5"])
	require.Equal(t, 5.0, completionRatio["claude-haiku-5-5"])
	require.Equal(t, 0.1, cacheRatio["claude-haiku-5-5"])
	require.Equal(t, 1.25, createCacheRatio["claude-haiku-5-5"])
	require.Equal(t, 5.0, completionRatio["claude-opus-4-8"])
	require.Equal(t, 0.1, cacheRatio["claude-opus-4-8"])
	require.Equal(t, 1.25, createCacheRatio["claude-opus-4-8"])
	require.Equal(t, 2.5, modelRatio["claude-opus-4-8-xhigh"])
}

func TestOfficialPricingEndpointDetection(t *testing.T) {
	_, ok := matchOfficialPricingDescriptor("https://developers.openai.com/api/docs/pricing.md")
	require.True(t, ok)
	_, ok = matchOfficialPricingDescriptor("https://developers.openai.com/api/docs/pricing")
	require.True(t, ok)
	_, ok = matchOfficialPricingDescriptor("https://openai.com/api/pricing/")
	require.False(t, ok)
	_, ok = matchOfficialPricingDescriptor("https://platform.claude.com/docs/en/about-claude/pricing.md")
	require.True(t, ok)
	_, ok = matchOfficialPricingDescriptor("https://docs.x.ai/developers/models.md")
	require.True(t, ok)
	_, ok = matchOfficialPricingDescriptor("https://api-docs.deepseek.com/quick_start/pricing")
	require.True(t, ok)
	_, ok = matchOfficialPricingDescriptor(service.OfficialPricingKimiURL)
	require.True(t, ok)
}

func TestGetSyncableChannelsOnlyOfficialPricingSources(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)

	GetSyncableChannels(c)

	require.Equal(t, http.StatusOK, recorder.Code)
	var body struct {
		Success bool `json:"success"`
		Data    []struct {
			ID       int    `json:"id"`
			Name     string `json:"name"`
			BaseURL  string `json:"base_url"`
			Endpoint string `json:"endpoint"`
			Provider string `json:"provider"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &body))
	require.True(t, body.Success)
	require.Len(t, body.Data, 7)
	names := make([]string, 0, len(body.Data))
	providers := make([]string, 0, len(body.Data))
	for _, item := range body.Data {
		names = append(names, item.Name)
		providers = append(providers, item.Provider)
		require.Less(t, item.ID, 0)
		require.NotEmpty(t, item.BaseURL)
		require.NotEmpty(t, item.Endpoint)
		require.NotEmpty(t, item.Provider)
	}
	require.ElementsMatch(t, []string{
		"OpenAI 官方价格",
		"Claude 官方价格",
		"xAI 官方价格",
		"Gemini 官方价格",
		"GLM 官方价格",
		"DeepSeek 官方价格",
		"Kimi 官方价格",
	}, names)
	require.Contains(t, providers, "kimi")
	require.NotContains(t, names, "官方倍率预设")
	require.NotContains(t, names, "models.dev 价格预设")
}
