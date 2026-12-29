package service

import (
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/pkg/pricingruntime"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
)

// Explicit opt-in. Keep per-call policies, other models and existing generic
// expressions on their original billing paths until the operator switches.
func supportsImageMeter(name string) bool {
	switch name {
	case "gpt-image-2.5-flare", "gpt-image-2.5-sunburst", "gpt-image-2.6-flare", "gpt-image-2.6-sunburst":
		return true
	}
	return false
}

func MeteredImageRequest(info *relaycommon.RelayInfo) bool {
	expr, ok := frozenTieredBillingExpr(info)
	return ok && supportsImageMeter(info.OriginModelName) && billingexpr.UsedVars(expr)["img_cr"]
}

type imageToolPrice struct{ Model, Expr string }

// A channel retry or a key rotation reuses the same Gin context. Clear the
// previous attempt's observations before a new upstream can produce usage.
func ResetImageAttempt(c *gin.Context) {
	for _, key := range []string{"image_tool_usage", "image_response_usage", "image_partial", "image_tool_price", "image_generation_call", "image_generation_call_quality", "image_generation_call_size"} {
		if _, present := c.Get(key); present {
			c.Set(key, nil)
		}
	}
}

// Capture the selected tool's own tariff before contacting the upstream. The
// aggregate does not identify individual calls, so never multiply by n.
func CaptureImageToolPrice(c *gin.Context, tools []byte) {
	var defs []struct {
		Type  string `json:"type"`
		Model string `json:"model"`
	}
	if len(tools) == 0 || common.Unmarshal(tools, &defs) != nil {
		return
	}
	var name string
	for _, def := range defs {
		if def.Type != "image_generation" && def.Type != "image_gen" {
			continue
		}
		if !supportsImageMeter(def.Model) || (name != "" && name != def.Model) {
			return
		}
		name = def.Model
	}
	if name == "" {
		return
	}
	decision, err := pricingruntime.CaptureBilling(name, model.BillingModifierPolicyKeyDefault)
	if err == nil && decision.Config.Mode == pricingruntime.PricingModeTieredExpr && billingexpr.UsedVars(decision.Config.BillingExpr)["img_cr"] {
		c.Set("image_tool_price", imageToolPrice{name, decision.Config.BillingExpr})
	}
}

// Keep the image usage separate from the Responses text-model counters.
func ObserveImageResponse(c *gin.Context, r *dto.OpenAIResponsesResponse) {
	if r == nil {
		return
	}
	if r.ToolUsage != nil && r.ToolUsage.ImageGen != nil {
		c.Set("image_tool_usage", r.ToolUsage.ImageGen)
	}
	if r.Usage != nil && r.Usage.InputTokensDetails != nil {
		c.Set("image_response_usage", r.Usage)
	}
	for _, o := range r.Output {
		if o.Type == dto.ResponsesOutputTypeImageGenerationCall && (o.Status == "failed" || o.Status == "incomplete") {
			c.Set("image_partial", true)
		}
	}
}

type imageMeter struct {
	Model       string          `json:"model"`
	Text        int             `json:"text_input"`
	CachedText  int             `json:"text_cached"`
	Image       int             `json:"image_input"`
	CachedImage int             `json:"image_cached"`
	Output      int             `json:"image_output"`
	Incomplete  string          `json:"incomplete,omitempty"`
	Tool        bool            `json:"tool"`
	ToolQuota   decimal.Decimal `json:"tool_quota,omitempty"`
}

func (m *imageMeter) params() billingexpr.TokenParams {
	return billingexpr.TokenParams{P: float64(m.Text), CR: float64(m.CachedText), Img: float64(m.Image), ImgCR: float64(m.CachedImage), ImgO: float64(m.Output), Len: float64(m.Text + m.CachedText + m.Image + m.CachedImage)}
}

func (m *imageMeter) measure(u *dto.Usage) {
	if u == nil {
		m.Incomplete = "missing_usage"
		return
	}
	input, out := u.InputTokens, u.OutputTokens
	d := u.InputTokensDetails
	if d == nil && u.PromptTokensDetails.TextTokens+u.PromptTokensDetails.ImageTokens > 0 {
		d = &u.PromptTokensDetails
		input, out = u.PromptTokens, u.CompletionTokens
	}
	if out > 0 {
		m.Output = out
	} else {
		m.Incomplete = "missing_output"
	}
	if od := u.OutputTokensDetails; od != nil {
		if od.ImageTokens < 0 || od.ImageTokens > out || od.TextTokens != out-od.ImageTokens {
			m.Output = 0
			m.Incomplete = "invalid_output_split"
		} else {
			m.Output = od.ImageTokens
			if od.TextTokens > 0 {
				m.Incomplete = "unpriced_text_output"
			}
		}
	}
	// Ambiguous input must never discard an independently observed output.
	if d == nil || input < 0 || d.TextTokens < 0 || d.ImageTokens < 0 || d.TextTokens > input || d.ImageTokens != input-d.TextTokens {
		m.Incomplete = "missing_input_split"
		return
	}
	cached := d.CachedTokens
	if u.ImageCachedTokens != nil {
		cached = *u.ImageCachedTokens
	} else if input > 0 && cached == 0 && !d.CachedTokensReported && u.ImageCacheSplit == nil && m.Incomplete == "" {
		// Preserve the legacy full input charge without claiming a measured zero.
		m.Incomplete = "unknown_cache"
	}
	if cached < 0 || cached > input {
		m.Incomplete = "invalid_cache"
		return
	}
	var ct, ci int
	if parts := u.ImageCacheSplit; parts != nil {
		if parts.Text == nil || parts.Image == nil {
			m.Incomplete = "missing_cache_split"
			return
		}
		ct, ci = *parts.Text, *parts.Image
		if ct < 0 || ci < 0 || ct > d.TextTokens || ci > d.ImageTokens || ((u.ImageCachedTokens != nil || cached != 0) && ct+ci != cached) {
			m.Incomplete = "invalid_cache_split"
			return
		}
	} else if cached > 0 {
		switch {
		case d.ImageTokens == 0:
			ct = cached
		case d.TextTokens == 0:
			ci = cached
		case cached == input:
			ct, ci = d.TextTokens, d.ImageTokens
		default:
			m.Incomplete = "missing_cache_split"
			return
		}
	}
	m.Text, m.Image, m.CachedText, m.CachedImage = d.TextTokens-ct, d.ImageTokens-ci, ct, ci
}

func measureImage(c *gin.Context, info *relaycommon.RelayInfo, usage *dto.Usage) *imageMeter {
	if MeteredImageRequest(info) {
		m := &imageMeter{Model: info.OriginModelName}
		if v, _ := c.Get("image_response_usage"); v != nil {
			if observed, ok := v.(*dto.Usage); ok && observed != nil {
				usage = observed
			}
		}
		m.measure(usage)
		return m
	}
	v, _ := c.Get("image_tool_price")
	price, ok := v.(imageToolPrice)
	if !ok {
		return nil
	}
	raw, _ := c.Get("image_tool_usage")
	tool, _ := raw.(*dto.Usage)
	if tool == nil && !c.GetBool("image_generation_call") {
		return nil
	}
	m := &imageMeter{Model: price.Model, Tool: true}
	m.measure(tool)
	if c.GetBool("image_partial") && m.Incomplete == "" {
		m.Incomplete = "partial_tool_results"
	}
	amount, _, err := billingexpr.RunExpr(price.Expr, m.params())
	if err != nil || amount < 0 {
		m.Incomplete = "unpriced_tool"
		return m
	}
	m.ToolQuota = decimal.NewFromFloat(amount).Div(decimal.NewFromInt(1000000)).Mul(decimal.NewFromFloat(common.QuotaPerUnit)).Mul(decimal.NewFromFloat(info.PriceData.GroupRatioInfo.GroupRatio))
	return m
}
