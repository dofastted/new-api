package ratio_setting

import (
	"strings"
	"sync/atomic"

	"github.com/QuantumNous/new-api/types"
)

type OfficialPricingValues struct {
	ModelRatio       float64
	CompletionRatio  float64
	CacheRatio       *float64
	CreateCacheRatio *float64
}

var (
	officialPricingAuthoritative atomic.Bool
	officialModelRatioMap        = types.NewRWMap[string, float64]()
	officialCompletionRatioMap   = types.NewRWMap[string, float64]()
	officialCacheRatioMap        = types.NewRWMap[string, float64]()
	officialCreateCacheRatioMap  = types.NewRWMap[string, float64]()
)

func ReplaceOfficialPricing(entries map[string]OfficialPricingValues, authoritative bool) {
	officialModelRatioMap.Clear()
	officialCompletionRatioMap.Clear()
	officialCacheRatioMap.Clear()
	officialCreateCacheRatioMap.Clear()
	for model, values := range entries {
		for _, alias := range PricingAliases(model) {
			setOfficialPricingValues(alias, values)
		}
	}
	for model, values := range entries {
		setOfficialPricingValues(model, values)
	}
	officialPricingAuthoritative.Store(authoritative)
	InvalidateExposedDataCache()
}

func setOfficialPricingValues(model string, values OfficialPricingValues) {
	officialModelRatioMap.Set(model, values.ModelRatio)
	officialCompletionRatioMap.Set(model, values.CompletionRatio)
	if values.CacheRatio != nil {
		officialCacheRatioMap.Set(model, *values.CacheRatio)
	}
	if values.CreateCacheRatio != nil {
		officialCreateCacheRatioMap.Set(model, *values.CreateCacheRatio)
	}
}

func PricingAliases(model string) []string {
	switch strings.ToLower(strings.TrimSpace(model)) {
	case "gemini-4-neon":
		return []string{
			"gemini-4-neon-low",
			"gemini-4-neon-medium",
			"gemini-4-neon-high",
			"gemini-4-neon-xhigh",
			"gemini-pro-orchestrator-neon",
			"gemini-pro-orchestrator",
		}
	case "gemini-4-carbon":
		return []string{
			"gemini-4-carbon-low",
			"gemini-4-carbon-medium",
			"gemini-4-carbon-high",
			"gemini-4-carbon-xhigh",
		}
	case "gemini-4-argon":
		return []string{
			"gemini-4-argon-low",
			"gemini-4-argon-medium",
			"gemini-4-argon-high",
			"gemini-4-argon-xhigh",
			"gemini-pro-orchestrator-argon",
		}
	case "gemini-4-hydrogen":
		return []string{
			"gemini-4-hydrogen-low",
			"gemini-4-hydrogen-medium",
			"gemini-4-hydrogen-high",
			"gemini-4-hydrogen-xhigh",
		}
	case "gemini-3.8-flash":
		return []string{
			"gemini-3.8-flash-low",
			"gemini-3.8-flash-medium",
			"gemini-3.8-flash-high",
			"gemini-3.8-flash-xhigh",
		}
	}
	switch {
	case strings.HasPrefix(model, "gemini-2.5-flash-lite"):
		return []string{"gemini-2.5-flash-lite-thinking-*"}
	case strings.HasPrefix(model, "gemini-2.5-flash"):
		return []string{"gemini-2.5-flash-thinking-*"}
	case strings.HasPrefix(model, "gemini-2.5-pro"):
		return []string{"gemini-2.5-pro-thinking-*"}
	default:
		return nil
	}
}

func PricingLookupNames(name string) []string {
	return officialPricingNames(name)
}

func OfficialPricingAuthoritative() bool {
	return officialPricingAuthoritative.Load()
}

func officialPricingNames(name string) []string {
	formatted := FormatMatchingModelName(name)
	names := []string{formatted}
	if strings.HasSuffix(formatted, CompactModelSuffix) {
		names = append(names, strings.TrimSuffix(formatted, CompactModelSuffix))
	}
	return names
}

func HasOfficialPricing(name string) bool {
	for _, candidate := range officialPricingNames(name) {
		if _, ok := officialModelRatioMap.Get(candidate); ok {
			return true
		}
	}
	return false
}

func GetOfficialModelRatio(name string) (float64, bool) {
	for _, candidate := range officialPricingNames(name) {
		if ratio, ok := officialModelRatioMap.Get(candidate); ok {
			return ratio, true
		}
	}
	return 0, false
}

func GetOfficialCompletionRatio(name string) (float64, bool) {
	for _, candidate := range officialPricingNames(name) {
		if ratio, ok := officialCompletionRatioMap.Get(candidate); ok {
			return ratio, true
		}
	}
	return 0, false
}

func GetOfficialCacheRatio(name string) (float64, bool) {
	for _, candidate := range officialPricingNames(name) {
		if ratio, ok := officialCacheRatioMap.Get(candidate); ok {
			return ratio, true
		}
	}
	return 0, false
}

func GetOfficialCreateCacheRatio(name string) (float64, bool) {
	for _, candidate := range officialPricingNames(name) {
		if ratio, ok := officialCreateCacheRatioMap.Get(candidate); ok {
			return ratio, true
		}
	}
	return 0, false
}

func GetOfficialModelRatioCopy() map[string]float64 {
	return officialModelRatioMap.ReadAll()
}

func GetOfficialCompletionRatioCopy() map[string]float64 {
	return officialCompletionRatioMap.ReadAll()
}

func GetOfficialCacheRatioCopy() map[string]float64 {
	return officialCacheRatioMap.ReadAll()
}

func GetOfficialCreateCacheRatioCopy() map[string]float64 {
	return officialCreateCacheRatioMap.ReadAll()
}
