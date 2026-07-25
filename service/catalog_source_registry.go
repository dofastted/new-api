package service

import (
	"fmt"
	"io"
	"net/url"
	"sort"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
)

// CatalogSourceDescriptor is the single official source registry entry.
// Fetch, status, diff, and frontend source lists all consume this registry.
type CatalogSourceDescriptor struct {
	Provider    string `json:"provider"`
	Name        string `json:"name"`
	URL         string `json:"url"`
	BaseURL     string `json:"base_url"`
	CompareID   int    `json:"compare_id"` // stable negative ID for compare-only ratio_sync UI
	DisplayOrder int   `json:"display_order"`
}

// CatalogSourceView is a descriptor plus persisted operator/health state.
type CatalogSourceView struct {
	CatalogSourceDescriptor
	Enabled                 bool   `json:"enabled"`
	Version                 int64  `json:"version"`
	LastAttemptedAt         int64  `json:"last_attempted_at,omitempty"`
	LastSucceededAt         int64  `json:"last_succeeded_at,omitempty"`
	LastResult              string `json:"last_result,omitempty"`
	LastError               string `json:"last_error,omitempty"`
	LastSuccessCount        int    `json:"last_success_count,omitempty"`
	LastSuccessContentHash  string `json:"last_success_content_hash,omitempty"`
	UpdatedAt               int64  `json:"updated_at,omitempty"`
	UpdatedBy               string `json:"updated_by,omitempty"`
}

// CatalogSourceParseFunc parses one official pricing document body.
type CatalogSourceParseFunc func(reader io.Reader, sourceURL string) ([]OfficialTokenPricing, error)

var catalogSourceRegistry = []CatalogSourceDescriptor{
	{
		Provider:     OfficialPricingProviderOpenAI,
		Name:         "OpenAI 官方价格",
		URL:          OfficialPricingOpenAIURL,
		BaseURL:      "https://developers.openai.com",
		CompareID:    -102,
		DisplayOrder: 10,
	},
	{
		Provider:     OfficialPricingProviderClaude,
		Name:         "Claude 官方价格",
		URL:          OfficialPricingClaudeURL,
		BaseURL:      "https://platform.claude.com",
		CompareID:    -103,
		DisplayOrder: 20,
	},
	{
		Provider:     OfficialPricingProviderXAI,
		Name:         "xAI 官方价格",
		URL:          OfficialPricingXAIURL,
		BaseURL:      "https://docs.x.ai",
		CompareID:    -106,
		DisplayOrder: 30,
	},
	{
		Provider:     OfficialPricingProviderGemini,
		Name:         "Gemini 官方价格",
		URL:          OfficialPricingGeminiURL,
		BaseURL:      "https://ai.google.dev",
		CompareID:    -104,
		DisplayOrder: 40,
	},
	{
		Provider:     OfficialPricingProviderGLM,
		Name:         "GLM 官方价格",
		URL:          OfficialPricingGLMURL,
		BaseURL:      "https://docs.bigmodel.cn",
		CompareID:    -105,
		DisplayOrder: 50,
	},
	{
		Provider:     OfficialPricingProviderDeepSeek,
		Name:         "DeepSeek 官方价格",
		URL:          OfficialPricingDeepSeekURL,
		BaseURL:      "https://api-docs.deepseek.com",
		CompareID:    -107,
		DisplayOrder: 60,
	},
	{
		Provider:     OfficialPricingProviderKimi,
		Name:         "Kimi 官方价格",
		URL:          OfficialPricingKimiURL,
		BaseURL:      "https://platform.kimi.ai",
		CompareID:    -108,
		DisplayOrder: 70,
	},
}

// CatalogSourceDescriptors returns a defensive copy of the unique registry.
func CatalogSourceDescriptors() []CatalogSourceDescriptor {
	out := make([]CatalogSourceDescriptor, len(catalogSourceRegistry))
	copy(out, catalogSourceRegistry)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].DisplayOrder == out[j].DisplayOrder {
			return out[i].Provider < out[j].Provider
		}
		return out[i].DisplayOrder < out[j].DisplayOrder
	})
	return out
}

// CatalogSourceDescriptorByProvider returns one registry entry.
func CatalogSourceDescriptorByProvider(provider string) (CatalogSourceDescriptor, bool) {
	provider = strings.TrimSpace(strings.ToLower(provider))
	for _, item := range catalogSourceRegistry {
		if item.Provider == provider {
			return item, true
		}
	}
	return CatalogSourceDescriptor{}, false
}

// DefaultOfficialPricingSources remains the compatibility projection used by
// existing sync callers. It always reflects the single registry.
func DefaultOfficialPricingSources() []OfficialPricingSource {
	descriptors := CatalogSourceDescriptors()
	out := make([]OfficialPricingSource, 0, len(descriptors))
	for _, item := range descriptors {
		out = append(out, OfficialPricingSource{
			Provider: item.Provider,
			Name:     item.Name,
			URL:      item.URL,
		})
	}
	return out
}

// EnabledOfficialPricingSources returns only operator-enabled providers.
// Disabled is neither success nor failure; callers carry prior rows stale later.
func EnabledOfficialPricingSources() ([]OfficialPricingSource, error) {
	views, err := ListCatalogSourceViews()
	if err != nil {
		return nil, err
	}
	out := make([]OfficialPricingSource, 0, len(views))
	for _, view := range views {
		if !view.Enabled {
			continue
		}
		out = append(out, OfficialPricingSource{
			Provider: view.Provider,
			Name:     view.Name,
			URL:      view.URL,
		})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no enabled catalog sources")
	}
	return out, nil
}

// DisabledOfficialPricingProviders returns providers currently operator-disabled.
// Used by merge carry so disabled sources never look like empty success.
func DisabledOfficialPricingProviders() (map[string]struct{}, error) {
	views, err := ListCatalogSourceViews()
	if err != nil {
		return nil, err
	}
	out := make(map[string]struct{}, len(views))
	for _, view := range views {
		if view.Enabled {
			continue
		}
		out[view.Provider] = struct{}{}
	}
	return out, nil
}

// ListCatalogSourceViews overlays persisted state onto the unique registry.
// Disabled providers project last_result as source_disabled without mutating
// persisted success baselines (counts/hashes stay intact for re-enable).
func ListCatalogSourceViews() ([]CatalogSourceView, error) {
	states, err := model.ListCatalogSourceStates()
	if err != nil {
		return nil, err
	}
	stateByProvider := make(map[string]model.CatalogSourceState, len(states))
	for _, state := range states {
		stateByProvider[state.Provider] = state
	}
	descriptors := CatalogSourceDescriptors()
	out := make([]CatalogSourceView, 0, len(descriptors))
	for _, desc := range descriptors {
		view := CatalogSourceView{
			CatalogSourceDescriptor: desc,
			Enabled:                 true,
			Version:                 1,
			LastResult:              model.CatalogSourceResultUnknown,
		}
		if state, ok := stateByProvider[desc.Provider]; ok {
			view.Enabled = state.Enabled
			view.Version = state.Version
			view.LastAttemptedAt = state.LastAttemptedAt
			view.LastSucceededAt = state.LastSucceededAt
			view.LastResult = state.LastResult
			view.LastError = state.LastError
			view.LastSuccessCount = state.LastSuccessCount
			view.LastSuccessContentHash = state.LastSuccessContentHash
			view.UpdatedAt = state.UpdatedAt
			view.UpdatedBy = state.UpdatedBy
		}
		if !view.Enabled {
			// Projection only: disabled is not success/failure/retirement.
			view.LastResult = model.CatalogSourceResultSourceDisabled
		}
		out = append(out, view)
	}
	return out, nil
}

// SetCatalogSourceEnabled updates one provider with optimistic version control.
// At least one provider must remain enabled.
func SetCatalogSourceEnabled(provider string, enabled bool, expectedVersion int64, actor string) (*CatalogSourceView, error) {
	provider = strings.TrimSpace(strings.ToLower(provider))
	if _, ok := CatalogSourceDescriptorByProvider(provider); !ok {
		return nil, fmt.Errorf("unknown catalog source provider: %s", provider)
	}
	actor = strings.TrimSpace(actor)
	if actor == "" {
		actor = "unknown"
	}
	if err := model.SetCatalogSourceEnabled(provider, enabled, expectedVersion, actor); err != nil {
		return nil, err
	}
	views, err := ListCatalogSourceViews()
	if err != nil {
		return nil, err
	}
	for i := range views {
		if views[i].Provider == provider {
			return &views[i], nil
		}
	}
	return nil, fmt.Errorf("catalog source %s missing after update", provider)
}

// ParseCatalogSourceBody dispatches the unique registry parser for a provider.
func ParseCatalogSourceBody(provider string, reader io.Reader, sourceURL string) ([]OfficialTokenPricing, error) {
	switch strings.TrimSpace(strings.ToLower(provider)) {
	case OfficialPricingProviderOpenAI:
		return ParseOpenAIOfficialTokenPricing(reader, sourceURL)
	case OfficialPricingProviderClaude:
		return ParseClaudeOfficialTokenPricing(reader, sourceURL)
	case OfficialPricingProviderXAI:
		return ParseXAIOfficialTokenPricing(reader, sourceURL)
	case OfficialPricingProviderGemini:
		return ParseGeminiOfficialTokenPricing(reader, sourceURL)
	case OfficialPricingProviderGLM:
		return ParseGLMOfficialTokenPricing(reader, sourceURL)
	case OfficialPricingProviderDeepSeek:
		return ParseDeepSeekOfficialTokenPricing(reader, sourceURL)
	case OfficialPricingProviderKimi:
		return ParseKimiOfficialTokenPricing(reader, sourceURL)
	default:
		return nil, fmt.Errorf("unsupported official pricing provider: %s", provider)
	}
}

// MatchCatalogSourceByURL resolves an official compare endpoint to a registry entry.
func MatchCatalogSourceByURL(rawURL string) (CatalogSourceDescriptor, bool) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Host == "" {
		return CatalogSourceDescriptor{}, false
	}
	host := strings.ToLower(parsed.Hostname())
	path := strings.TrimSuffix(parsed.Path, "/")
	for _, item := range CatalogSourceDescriptors() {
		itemURL, err := url.Parse(item.URL)
		if err != nil {
			continue
		}
		if strings.ToLower(itemURL.Hostname()) != host {
			continue
		}
		itemPath := strings.TrimSuffix(itemURL.Path, "/")
		if path == itemPath || path == itemPath+".md" || itemPath == path+".md" {
			return item, true
		}
		// Accept base-path matches for compare UI absolute endpoints.
		if itemPath != "" && (strings.HasPrefix(path, itemPath) || strings.HasPrefix(itemPath, path)) {
			return item, true
		}
	}
	return CatalogSourceDescriptor{}, false
}

// ValidateCatalogSourceRegistryInvariants is used by focused tests.
func ValidateCatalogSourceRegistryInvariants() error {
	descriptors := CatalogSourceDescriptors()
	if len(descriptors) != 7 {
		return fmt.Errorf("expected 7 catalog sources, got %d", len(descriptors))
	}
	seenProvider := map[string]struct{}{}
	seenCompareID := map[int]struct{}{}
	hasKimi := false
	for _, item := range descriptors {
		if item.Provider == "" || item.URL == "" || item.Name == "" {
			return fmt.Errorf("incomplete catalog source descriptor: %+v", item)
		}
		if _, ok := seenProvider[item.Provider]; ok {
			return fmt.Errorf("duplicate catalog provider %s", item.Provider)
		}
		seenProvider[item.Provider] = struct{}{}
		if _, ok := seenCompareID[item.CompareID]; ok {
			return fmt.Errorf("duplicate compare id %d", item.CompareID)
		}
		seenCompareID[item.CompareID] = struct{}{}
		if item.Provider == OfficialPricingProviderKimi {
			hasKimi = true
		}
	}
	if !hasKimi {
		return fmt.Errorf("kimi source missing from registry")
	}
	// Keep model seed list aligned.
	if len(model.DefaultCatalogSourceProviders) != len(descriptors) {
		return fmt.Errorf("model provider seed count mismatch")
	}
	_ = common.GetTimestamp()
	return nil
}
