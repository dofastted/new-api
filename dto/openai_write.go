package dto

// OpenAI reports cumulative counts. The inclusive input contains the write
// total once, regardless of how many lifetimes appear in the breakdown.
type OpenAIWriteDetails struct {
	TTL30m *int `json:"ttl_30m_tokens,omitempty"`
	TTL12h *int `json:"ttl_12h_tokens,omitempty"`
}

func (d *InputTokenDetails) CopyOpenAICache(src *InputTokenDetails) {
	d.CachedTokens = src.CachedTokens
	d.CacheWriteTokens = src.CacheWriteTokens
	d.CacheWriteDetails = src.CacheWriteDetails
}

// OpenAIWrites leaves the unclassified remainder in ordinary input, just as
// prior Responses billing did. Reject contradictory totals rather than adding
// both a legacy creation count and an OpenAI breakdown.
func (u *Usage) OpenAIWrites() (short, long, unsplit int) {
	if u == nil || u.UsageSemantic == "anthropic" {
		return
	}
	d := u.PromptTokensDetails
	if d.CachedCreationTokens != 0 {
		return
	}
	if parts := d.CacheWriteDetails; parts != nil {
		if parts.TTL30m != nil {
			short = *parts.TTL30m
		}
		if parts.TTL12h != nil {
			long = *parts.TTL12h
		}
	}
	available := u.PromptTokens - max(0, d.CachedTokens)
	if d.CacheWriteTokens != nil {
		unsplit = max(0, *d.CacheWriteTokens)
	}
	if short < 0 || long < 0 || short > available || long > available-short {
		return 0, 0, unsplit
	}
	if d.CacheWriteTokens == nil {
		return short, long, 0
	}
	if unsplit > available || short+long > unsplit {
		return 0, 0, unsplit
	}
	return short, long, unsplit - short - long
}
