package service

import (
	"strings"

	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/pkg/pricingruntime"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
)

// TieredResultWrapper wraps billingexpr.TieredResult for use at the service layer.
type TieredResultWrapper = billingexpr.TieredResult

// BuildTieredTokenParams constructs billingexpr.TokenParams from a dto.Usage,
// normalizing P and C so they mean "tokens not separately priced by the
// expression". Sub-categories (cache, image, audio) are only subtracted
// when the expression references them via their own variable.
//
// GPT-format APIs report prompt_tokens / completion_tokens as totals that
// include all sub-categories (cache, image, audio). Claude-format APIs
// report them as text-only. This function normalizes to text-only when
// sub-categories are separately priced.
func BuildTieredTokenParams(usage *dto.Usage, isClaudeUsageSemantic bool, usedVars map[string]bool) billingexpr.TokenParams {
	p := float64(usage.PromptTokens)
	c := float64(usage.CompletionTokens)
	cr := float64(usage.PromptTokensDetails.CachedTokens)
	cc5m := float64(usage.PromptTokensDetails.CachedCreationTokens)
	cc1h := float64(0)

	if usage.UsageSemantic == "anthropic" {
		cc1h = float64(usage.ClaudeCacheCreation1hTokens)
		cc5m = float64(usage.ClaudeCacheCreation5mTokens)
	}

	img := float64(usage.PromptTokensDetails.ImageTokens)
	ai := float64(usage.PromptTokensDetails.AudioTokens)
	imgO := float64(usage.CompletionTokenDetails.ImageTokens)
	ao := float64(usage.CompletionTokenDetails.AudioTokens)

	// len = total input context length for tier condition evaluation.
	// Non-Claude: prompt_tokens already includes everything.
	// Claude: input_tokens is text-only, so add cache read + cache creation.
	inputLen := p
	if isClaudeUsageSemantic {
		inputLen = p + cr + cc5m + cc1h
	}

	if !isClaudeUsageSemantic {
		if usedVars["cr"] {
			p -= cr
		}
		if usedVars["cc"] {
			p -= cc5m
		}
		short, long, _ := usage.OpenAIWrites()
		if usedVars["cc"] {
			// Existing GPT expressions price cc at the band's 1.25x rate. Only
			// the expression receives equivalent units. len and logs stay raw.
			p -= float64(short + long)
			cc5m += float64(short) + 2*float64(long)
		} else {
			// A prompt-only expression has already included both writes once.
			p += 0.25*float64(short) + 1.5*float64(long)
		}
		if usedVars["cc1h"] {
			p -= cc1h
		}
		if usedVars["img"] {
			p -= img
		}
		if usedVars["ai"] {
			p -= ai
		}
		if usedVars["img_o"] {
			c -= imgO
		}
		if usedVars["ao"] {
			c -= ao
		}
	}

	if p < 0 {
		p = 0
	}
	if c < 0 {
		c = 0
	}

	return billingexpr.TokenParams{
		P:    p,
		C:    c,
		Len:  inputLen,
		CR:   cr,
		CC:   cc5m,
		CC1h: cc1h,
		Img:  img,
		ImgO: imgO,
		AI:   ai,
		AO:   ao,
	}
}

func frozenTieredBillingExpr(relayInfo *relaycommon.RelayInfo) (string, bool) {
	if relayInfo == nil || relayInfo.PriceData.BillingDecision.Config.Mode != pricingruntime.PricingModeTieredExpr {
		return "", false
	}
	expr := relayInfo.PriceData.BillingDecision.Config.BillingExpr
	return expr, strings.TrimSpace(expr) != ""
}

// TryTieredSettle computes actual quota from the expression and request input
// frozen on RelayInfo at request start. The legacy BillingSnapshot contributes
// only request-start numeric estimates and trace metadata; its expression is
// never an authority during settlement.
func TryTieredSettle(relayInfo *relaycommon.RelayInfo, params billingexpr.TokenParams) (ok bool, quota int, result *billingexpr.TieredResult) {
	expr, ok := frozenTieredBillingExpr(relayInfo)
	if !ok || relayInfo.TieredBillingSnapshot == nil {
		return false, 0, nil
	}

	snapshot := *relayInfo.TieredBillingSnapshot
	snapshot.BillingMode = pricingruntime.PricingModeTieredExpr
	snapshot.ExprString = expr
	snapshot.ExprHash = billingexpr.ExprHashString(expr)
	snapshot.GroupRatio = relayInfo.PriceData.GroupRatioInfo.GroupRatio

	requestInput := billingexpr.RequestInput{}
	if relayInfo.BillingRequestInput != nil {
		requestInput = *relayInfo.BillingRequestInput
	}

	tr, err := billingexpr.ComputeTieredQuotaWithRequest(&snapshot, params, requestInput)
	if err != nil {
		quota = relayInfo.FinalPreConsumedQuota
		if quota <= 0 {
			quota = relayInfo.PriceData.QuotaToPreConsume
		}
		if quota <= 0 {
			quota = snapshot.EstimatedQuotaAfterGroup
		}
		return true, quota, nil
	}

	return true, tr.ActualQuotaAfterGroup, &tr
}
