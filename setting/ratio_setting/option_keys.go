package ratio_setting

// CutoverPricingOptionKeys is the explicit allowlist of live `options` keys that
// pricing-cutover inventory / read-only authority loading consume.
//
// Keep this list aligned with:
//   - model.LoadOptionAuthorityReadOnly
//   - service fingerprint hashPricingOptionRows
//   - legacy model pricing option loaders
//
// GroupRatio / GroupGroupRatio and other non-model pricing options are intentionally
// excluded. Membership is allowlist-based, never "all options minus exclusions".
var CutoverPricingOptionKeys = []string{
	"ModelPrice",
	"ModelRatio",
	"CompletionRatio",
	"CacheRatio",
	"CreateCacheRatio",
	"ImageRatio",
	"AudioRatio",
	"AudioCompletionRatio",
}

// IsCutoverPricingOptionKey reports whether key is in CutoverPricingOptionKeys.
func IsCutoverPricingOptionKey(key string) bool {
	for _, pricingKey := range CutoverPricingOptionKeys {
		if key == pricingKey {
			return true
		}
	}
	return false
}

// CutoverPricingOptionKeySet returns a set copy for O(1) membership checks.
func CutoverPricingOptionKeySet() map[string]struct{} {
	set := make(map[string]struct{}, len(CutoverPricingOptionKeys))
	for _, key := range CutoverPricingOptionKeys {
		set[key] = struct{}{}
	}
	return set
}
