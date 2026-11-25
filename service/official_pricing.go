package service

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"gorm.io/gorm"
)

const (
	OfficialPricingProviderOpenAI   = "openai"
	OfficialPricingProviderClaude   = "claude"
	OfficialPricingProviderXAI      = "xai"
	OfficialPricingProviderGemini   = "gemini"
	OfficialPricingProviderGLM      = "glm"
	OfficialPricingProviderDeepSeek = "deepseek"
	OfficialPricingProviderKimi     = "kimi"

	OfficialPricingOpenAIURL   = "https://developers.openai.com/api/docs/pricing.md"
	OfficialPricingClaudeURL   = "https://platform.claude.com/docs/en/about-claude/pricing.md"
	OfficialPricingXAIURL      = "https://docs.x.ai/developers/models.md"
	OfficialPricingGeminiURL   = "https://ai.google.dev/gemini-api/docs/pricing"
	OfficialPricingGLMURL      = "https://docs.bigmodel.cn/cn/guide/models/text/glm-4.5"
	OfficialPricingDeepSeekURL = "https://api-docs.deepseek.com/quick_start/pricing"
	OfficialPricingKimiURL     = "https://platform.kimi.ai/docs/pricing/chat-k3.md"
	maxOfficialPricingBytes    = 10 << 20
)

type OfficialPricingSource struct {
	Provider string `json:"provider"`
	Name     string `json:"name"`
	URL      string `json:"url"`
}

type OfficialPricingSyncResult struct {
	SnapshotID        string                           `json:"snapshot_id"`
	EntriesCount      int                              `json:"entries_count"`
	Sources           []OfficialPricingSource          `json:"sources"`
	Counts            map[string]int                   `json:"counts"`
	Errors            map[string]string                `json:"errors,omitempty"`
	DisabledProviders map[string]string                `json:"disabled_providers,omitempty"`
	MetadataSync      *OfficialModelMetadataSyncResult `json:"metadata_sync,omitempty"`
	FreshCount        int                              `json:"fresh_count"`
	CarriedCount      int                              `json:"carried_count"`
	StaleCount        int                              `json:"stale_count"`
	RemovedCount      int                              `json:"removed_count"`
}

type OfficialModelMetadataSyncResult struct {
	CreatedModels  int                    `json:"created_models"`
	UpdatedModels  int                    `json:"updated_models"`
	CreatedVendors int                    `json:"created_vendors"`
	SkippedModels  []string               `json:"skipped_models"`
	CreatedList    []string               `json:"created_list"`
	UpdatedList    []string               `json:"updated_list"`
	Source         OfficialMetadataSource `json:"source"`
}

type OfficialModelMetadataPreview struct {
	Missing   []OfficialModelMetadataItem `json:"missing"`
	Conflicts []OfficialMetadataConflict  `json:"conflicts"`
	Source    OfficialMetadataSource      `json:"source"`
}

type OfficialModelMetadataItem struct {
	ModelName     string `json:"model_name"`
	Vendor        string `json:"vendor"`
	PricingConfig string `json:"pricing_config,omitempty"`
}

type OfficialMetadataConflict struct {
	ModelName string                  `json:"model_name"`
	Fields    []OfficialConflictField `json:"fields"`
}

type OfficialConflictField struct {
	Field    string `json:"field"`
	Local    any    `json:"local"`
	Upstream any    `json:"upstream"`
}

type OfficialMetadataSource struct {
	Name       string                  `json:"name"`
	Providers  []OfficialPricingSource `json:"providers"`
	ModelCount int                     `json:"model_count"`
}

type officialVendorMetadata struct {
	Name string
	Icon string
}

type officialModelMetadataEntry struct {
	ModelName     string
	VendorName    string
	VendorIcon    string
	PricingConfig string
}

type OfficialTokenPricing struct {
	Provider               string
	Model                  string
	SourceURL              string
	InputUSDPerMTok        float64
	OutputUSDPerMTok       float64
	CacheReadUSDPerMTok    *float64
	CacheWriteUSDPerMTok   *float64 // compatibility: 5m default when split present
	CacheWrite5mUSDPerMTok *float64
	CacheWrite1hUSDPerMTok *float64
	CacheReadRatio         *float64
	CacheWriteRatio        *float64 // compatibility: 5m default
	CacheWrite5mRatio      *float64
	CacheWrite1hRatio      *float64
}

func SyncOfficialPricing(ctx context.Context) (*OfficialPricingSyncResult, error) {
	catalogResult, err := RunCatalogSync(ctx, CatalogSyncRequest{
		Mode:    CatalogSyncModeFull,
		Trigger: "sync_official_pricing",
	})
	return catalogResultToOfficialPricingResult(catalogResult), err
}

func catalogResultToOfficialPricingResult(catalogResult *CatalogSyncResult) *OfficialPricingSyncResult {
	if catalogResult == nil {
		return nil
	}
	return &OfficialPricingSyncResult{
		SnapshotID:   catalogResult.SnapshotID,
		EntriesCount: catalogResult.EntriesCount,
		Sources:      catalogResult.Sources,
		Counts:       catalogResult.Counts,
		Errors:       catalogResult.Errors,
		MetadataSync: catalogResult.MetadataSync,
		FreshCount:   catalogResult.FreshCount,
		CarriedCount: catalogResult.CarriedCount,
		StaleCount:   catalogResult.StaleCount,
		RemovedCount: catalogResult.RemovedCount,
	}
}

func SyncOfficialModelMetadata(ctx context.Context) (*OfficialModelMetadataSyncResult, error) {
	return syncOfficialModelMetadata(ctx, false)
}

// SyncOfficialModelMetadataFresh re-fetches via the single catalog_sync full path.
func SyncOfficialModelMetadataFresh(ctx context.Context) (*OfficialModelMetadataSyncResult, error) {
	return syncOfficialModelMetadata(ctx, true)
}

func syncOfficialModelMetadata(ctx context.Context, forcePricingRefresh bool) (*OfficialModelMetadataSyncResult, error) {
	if forcePricingRefresh {
		catalogResult, err := RunCatalogSync(ctx, CatalogSyncRequest{
			Mode:    CatalogSyncModeFull,
			Trigger: "sync_official_metadata_fresh",
		})
		if err == nil && catalogResult != nil {
			if catalogResult.MetadataSync != nil {
				return catalogResult.MetadataSync, nil
			}
			// Full activation already created drafts; report empty overwrite stats.
			return &OfficialModelMetadataSyncResult{
				SkippedModels: []string{},
				CreatedList:   []string{},
				UpdatedList:   []string{},
				Source:        officialMetadataSource(catalogResult.EntriesCount),
			}, nil
		}
		// Fall through to active snapshot drafts when live fetch/activation fails.
	}

	rows, err := model.GetActiveOfficialPricingRows()
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		pricingResult, err := SyncOfficialPricing(ctx)
		if err != nil {
			return nil, err
		}
		if pricingResult != nil && pricingResult.MetadataSync != nil {
			return pricingResult.MetadataSync, nil
		}
		rows, err = model.GetActiveOfficialPricingRows()
		if err != nil {
			return nil, err
		}
	}
	// Phase D1: local registry metadata is fully local-owned. Official sync may
	// only create missing minimal drafts; never overwrite existing rows.
	return createMissingLocalRegistryDrafts(rows)
}

// createMissingLocalRegistryDrafts creates only missing non-suppressed drafts.
// It never updates existing models, vendors, status, or pricing_config.
func createMissingLocalRegistryDrafts(rows []model.OfficialModelPrice) (*OfficialModelMetadataSyncResult, error) {
	if len(rows) == 0 {
		return &OfficialModelMetadataSyncResult{
			SkippedModels: []string{},
			CreatedList:   []string{},
			UpdatedList:   []string{},
			Source:        officialMetadataSource(0),
		}, nil
	}
	created, createdList, err := model.CreateMissingRegistryDrafts(rows)
	if err != nil {
		return nil, err
	}
	if createdList == nil {
		createdList = []string{}
	}
	return &OfficialModelMetadataSyncResult{
		CreatedModels:  created,
		UpdatedModels:  0,
		CreatedVendors: 0,
		SkippedModels:  []string{},
		CreatedList:    createdList,
		UpdatedList:    []string{},
		Source:         officialMetadataSource(len(rows)),
	}, nil
}

func PreviewOfficialModelMetadata(ctx context.Context) (*OfficialModelMetadataPreview, error) {
	// Prefer a live official pricing fetch so the sync wizard can surface newly
	// published models even when an older active snapshot still exists.
	sources, sourceErr := EnabledOfficialPricingSources()
	if sourceErr != nil {
		sources = DefaultOfficialPricingSources()
	}
	entries, _, fetchErr := FetchOfficialPricing(ctx, model.NewOfficialPricingSnapshotID(), sources)
	var rows []model.OfficialModelPrice
	if fetchErr == nil && len(entries) > 0 {
		rows = officialPricingRowsFromEntries("", entries)
	} else {
		var err error
		rows, err = model.GetActiveOfficialPricingRows()
		if err != nil {
			return nil, err
		}
		if len(rows) == 0 {
			if fetchErr != nil {
				return nil, fetchErr
			}
			return nil, fmt.Errorf("official pricing preview has no model entries")
		}
	}
	metadataEntries, err := officialModelMetadataEntries(rows)
	if err != nil {
		return nil, err
	}
	preview, err := previewOfficialModelMetadataEntries(metadataEntries)
	if err != nil {
		return nil, err
	}
	return preview, nil
}

func FetchOfficialPricing(ctx context.Context, snapshotID string, sources []OfficialPricingSource) ([]OfficialTokenPricing, *OfficialPricingSyncResult, error) {
	result := &OfficialPricingSyncResult{
		SnapshotID: snapshotID,
		Sources:    sources,
		Counts:     map[string]int{},
		Errors:     map[string]string{},
	}
	allEntries := make([]OfficialTokenPricing, 0)
	client := GetHttpClient()
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	for _, source := range sources {
		entries, err := fetchOfficialPricingSource(ctx, client, source)
		if err != nil {
			result.Errors[source.Provider] = err.Error()
			continue
		}
		result.Counts[source.Provider] = len(entries)
		allEntries = append(allEntries, entries...)
	}
	// Partial success is allowed: one broken official page should not block the
	// rest of the directory refresh. Only fail hard when every source fails.
	if len(allEntries) == 0 {
		return nil, result, fmt.Errorf("official pricing source failures: %v", result.Errors)
	}
	allEntries = dedupeOfficialPricing(allEntries)
	result.EntriesCount = len(allEntries)
	return allEntries, result, nil
}

// mergeOfficialPricingRows preserves previous active rows for failed and
// disabled providers. Disabled is neither empty success nor failure: every
// prior row for a disabled provider is carried as stale/source_disabled and
// never removed, including non-routable models. Failed providers keep prior
// rows as-is (no new stale mark). Enabled providers only keep missing rows
// that remain locally routable; non-routable missing models may be removed.
func mergeOfficialPricingRows(snapshotID string, rows []model.OfficialModelPrice, failedProviders map[string]string, result *OfficialPricingSyncResult) ([]model.OfficialModelPrice, error) {
	if result == nil {
		result = &OfficialPricingSyncResult{}
	}
	if result.DisabledProviders == nil {
		result.DisabledProviders = map[string]string{}
	}
	previous, err := model.GetActiveOfficialPricingRows()
	if err != nil {
		return nil, err
	}
	disabledProviders, err := DisabledOfficialPricingProviders()
	if err != nil {
		return nil, err
	}
	for provider := range disabledProviders {
		if _, ok := result.DisabledProviders[provider]; !ok {
			result.DisabledProviders[provider] = model.CatalogSourceResultSourceDisabled
		}
	}
	result.FreshCount = len(rows)
	if len(previous) == 0 {
		return rows, nil
	}

	seen := make(map[string]struct{}, len(rows))
	for _, row := range rows {
		seen[row.Provider+"\x00"+row.ModelName] = struct{}{}
	}
	// Ability lookup only for enabled+non-failed missing models. Disabled and
	// failed providers always carry, so they skip the routability gate.
	missingNames := make([]string, 0)
	for _, row := range previous {
		if _, disabled := disabledProviders[row.Provider]; disabled {
			continue
		}
		if _, failed := failedProviders[row.Provider]; failed {
			continue
		}
		if _, exists := seen[row.Provider+"\x00"+row.ModelName]; !exists {
			missingNames = append(missingNames, row.ModelName)
		}
	}
	enabledNames, err := model.GetEnabledAbilityModelNames(missingNames)
	if err != nil {
		return nil, err
	}

	merged := append([]model.OfficialModelPrice(nil), rows...)
	for _, row := range previous {
		key := row.Provider + "\x00" + row.ModelName
		if _, exists := seen[key]; exists {
			continue
		}
		_, providerDisabled := disabledProviders[row.Provider]
		_, providerFailed := failedProviders[row.Provider]
		_, locallyEnabled := enabledNames[row.ModelName]
		if !providerDisabled && !providerFailed && !locallyEnabled {
			result.RemovedCount++
			continue
		}
		preserved := row
		preserved.ID = 0
		preserved.SnapshotID = snapshotID
		preserved.Active = true
		if providerDisabled {
			// source_disabled carry: always mark stale; keep last confirmed.
			preserved.Stale = true
			if preserved.LastConfirmedAt == 0 {
				preserved.LastConfirmedAt = preserved.UpdatedAt
			}
			result.DisabledProviders[row.Provider] = model.CatalogSourceResultSourceDisabled
		} else if !providerFailed {
			// Enabled provider, missing but still routable: soft-stale carry.
			preserved.Stale = true
			if preserved.LastConfirmedAt == 0 {
				preserved.LastConfirmedAt = preserved.UpdatedAt
			}
		}
		// Failed provider: carry as-is without newly staling.
		merged = append(merged, preserved)
		seen[key] = struct{}{}
		result.CarriedCount++
	}
	result.StaleCount = 0
	for _, row := range merged {
		if row.Stale {
			result.StaleCount++
		}
	}
	return merged, nil
}

func fetchOfficialPricingSource(ctx context.Context, client *http.Client, source OfficialPricingSource) ([]OfficialTokenPricing, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, source.URL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("%s returned %s", source.Name, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxOfficialPricingBytes))
	if err != nil {
		return nil, err
	}
	return ParseCatalogSourceBody(source.Provider, bytes.NewReader(body), source.URL)
}

func officialPricingSourcesText(sources []OfficialPricingSource) string {
	parts := make([]string, 0, len(sources))
	for _, source := range sources {
		parts = append(parts, source.Provider+"="+source.URL)
	}
	return strings.Join(parts, "\n")
}

func officialTokenPricingToRow(snapshotID string, entry OfficialTokenPricing) model.OfficialModelPrice {
	modelRatio := entry.InputUSDPerMTok * float64(ratio_setting.USD) / 1000
	completionRatio := 0.0
	if entry.InputUSDPerMTok > 0 {
		completionRatio = entry.OutputUSDPerMTok / entry.InputUSDPerMTok
	}
	cacheRatio := entry.CacheReadRatio
	if cacheRatio == nil && entry.CacheReadUSDPerMTok != nil && entry.InputUSDPerMTok > 0 {
		ratio := *entry.CacheReadUSDPerMTok / entry.InputUSDPerMTok
		cacheRatio = &ratio
	}
	// Prefer explicit 5m/1h write prices; fall back to single cache-write field.
	cacheWrite5m := entry.CacheWrite5mUSDPerMTok
	cacheWrite1h := entry.CacheWrite1hUSDPerMTok
	if cacheWrite5m == nil {
		cacheWrite5m = entry.CacheWriteUSDPerMTok
	}
	createCache5mRatio := entry.CacheWrite5mRatio
	if createCache5mRatio == nil {
		createCache5mRatio = entry.CacheWriteRatio
	}
	if createCache5mRatio == nil && cacheWrite5m != nil && entry.InputUSDPerMTok > 0 {
		ratio := *cacheWrite5m / entry.InputUSDPerMTok
		createCache5mRatio = &ratio
	}
	createCache1hRatio := entry.CacheWrite1hRatio
	if createCache1hRatio == nil && cacheWrite1h != nil && entry.InputUSDPerMTok > 0 {
		ratio := *cacheWrite1h / entry.InputUSDPerMTok
		createCache1hRatio = &ratio
	}
	// Compatibility: CreateCacheRatio / CacheWriteUSD track the 5m write path.
	createCacheRatio := createCache5mRatio
	cacheWriteCompat := cacheWrite5m
	if cacheWriteCompat == nil {
		cacheWriteCompat = entry.CacheWriteUSDPerMTok
	}
	return model.OfficialModelPrice{
		SnapshotID:                snapshotID,
		Provider:                  entry.Provider,
		ModelName:                 strings.TrimSpace(entry.Model),
		SourceURL:                 entry.SourceURL,
		InputUSDPerMTokens:        entry.InputUSDPerMTok,
		OutputUSDPerMTokens:       entry.OutputUSDPerMTok,
		CacheReadUSDPerMTokens:    entry.CacheReadUSDPerMTok,
		CacheWriteUSDPerMTokens:   cacheWriteCompat,
		CacheWrite5mUSDPerMTokens: cacheWrite5m,
		CacheWrite1hUSDPerMTokens: cacheWrite1h,
		ModelRatio:                roundOfficialRatioValue(modelRatio),
		CompletionRatio:           roundOfficialRatioValue(completionRatio),
		CacheRatio:                roundOfficialRatioPointer(cacheRatio),
		CreateCacheRatio:          roundOfficialRatioPointer(createCacheRatio),
		CreateCache5mRatio:        roundOfficialRatioPointer(createCache5mRatio),
		CreateCache1hRatio:        roundOfficialRatioPointer(createCache1hRatio),
		Lifecycle:                 model.OfficialPriceLifecycleFresh,
		Stale:                     false,
		LastConfirmedAt:           common.GetTimestamp(),
	}
}

func officialPricingRowsFromEntries(snapshotID string, entries []OfficialTokenPricing) []model.OfficialModelPrice {
	rows := make([]model.OfficialModelPrice, 0, len(entries))
	for _, entry := range entries {
		row := officialTokenPricingToRow(snapshotID, entry)
		if row.ModelName == "" {
			continue
		}
		rows = append(rows, row)
	}
	return rows
}

// syncOfficialModelMetadataRows is the draft-only local registry path. Existing
// local metadata is never updated; official vendor/display/price fields are never
// copied into models.
func syncOfficialModelMetadataRows(rows []model.OfficialModelPrice) (*OfficialModelMetadataSyncResult, error) {
	return createMissingLocalRegistryDrafts(rows)
}

func previewOfficialModelMetadataEntries(entries []officialModelMetadataEntry) (*OfficialModelMetadataPreview, error) {
	if len(entries) == 0 {
		return nil, fmt.Errorf("official model metadata preview has no model entries")
	}
	existing, err := loadOfficialMetadataModels(model.DB, entries)
	if err != nil {
		return nil, err
	}
	missing := make([]OfficialModelMetadataItem, 0)
	for _, entry := range entries {
		if _, ok := existing[entry.ModelName]; ok {
			continue
		}
		// Preview lists missing names for the wizard only. Do not recommend
		// writing official pricing_config into local models.pricing_config.
		missing = append(missing, OfficialModelMetadataItem{
			ModelName: entry.ModelName,
			Vendor:    entry.VendorName,
		})
	}
	return &OfficialModelMetadataPreview{
		Missing:   missing,
		Conflicts: []OfficialMetadataConflict{},
		Source:    officialMetadataSource(len(entries)),
	}, nil
}

func officialModelMetadataEntries(rows []model.OfficialModelPrice) ([]officialModelMetadataEntry, error) {
	entries := make([]officialModelMetadataEntry, 0, len(rows))
	seen := make(map[string]struct{}, len(rows))
	for _, row := range rows {
		modelName := strings.TrimSpace(row.ModelName)
		if modelName == "" {
			continue
		}
		if _, ok := seen[modelName]; ok {
			continue
		}
		vendor, ok := officialPricingProviderVendor(row.Provider)
		if !ok {
			// Still surface the model as missing without vendor decoration.
			vendor = officialVendorMetadata{}
		}
		seen[modelName] = struct{}{}
		entries = append(entries, officialModelMetadataEntry{
			ModelName:  modelName,
			VendorName: vendor.Name,
			VendorIcon: vendor.Icon,
		})
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].ModelName < entries[j].ModelName
	})
	return entries, nil
}

func officialPricingProviderVendor(provider string) (officialVendorMetadata, bool) {
	switch provider {
	case OfficialPricingProviderOpenAI:
		return officialVendorMetadata{Name: "OpenAI", Icon: "OpenAI"}, true
	case OfficialPricingProviderClaude:
		return officialVendorMetadata{Name: "Anthropic", Icon: "Claude.Color"}, true
	case OfficialPricingProviderXAI:
		return officialVendorMetadata{Name: "xAI", Icon: "XAI"}, true
	case OfficialPricingProviderGemini:
		return officialVendorMetadata{Name: "Google", Icon: "Gemini.Color"}, true
	case OfficialPricingProviderGLM:
		return officialVendorMetadata{Name: "智谱", Icon: "Zhipu.Color"}, true
	case OfficialPricingProviderDeepSeek:
		return officialVendorMetadata{Name: "DeepSeek", Icon: "DeepSeek.Color"}, true
	case OfficialPricingProviderKimi:
		return officialVendorMetadata{Name: "Moonshot", Icon: "Moonshot"}, true
	default:
		return officialVendorMetadata{}, false
	}
}

func officialMetadataSource(modelCount int) OfficialMetadataSource {
	return OfficialMetadataSource{
		Name:       "official-pricing",
		Providers:  DefaultOfficialPricingSources(),
		ModelCount: modelCount,
	}
}

func loadOfficialMetadataModels(tx *gorm.DB, entries []officialModelMetadataEntry) (map[string]model.Model, error) {
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.ModelName)
	}
	var models []model.Model
	if err := tx.Where("model_name IN ?", names).Find(&models).Error; err != nil {
		return nil, err
	}
	byName := make(map[string]model.Model, len(models))
	for _, item := range models {
		byName[item.ModelName] = item
	}
	return byName, nil
}

func dedupeOfficialPricing(entries []OfficialTokenPricing) []OfficialTokenPricing {
	byKey := make(map[string]OfficialTokenPricing, len(entries))
	for _, entry := range entries {
		modelName := strings.TrimSpace(entry.Model)
		if modelName == "" || !isValidOfficialCost(entry.InputUSDPerMTok) || !isValidOfficialCost(entry.OutputUSDPerMTok) {
			continue
		}
		if entry.InputUSDPerMTok == 0 && entry.OutputUSDPerMTok > 0 {
			continue
		}
		entry.Model = modelName
		byKey[entry.Provider+"/"+modelName] = entry
	}
	keys := make([]string, 0, len(byKey))
	for key := range byKey {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]OfficialTokenPricing, 0, len(keys))
	for _, key := range keys {
		out = append(out, byKey[key])
	}
	return out
}

func ConvertOfficialTokenPricingToRatioData(entries []OfficialTokenPricing) (map[string]any, error) {
	modelRatioMap := make(map[string]any)
	completionRatioMap := make(map[string]any)
	cacheRatioMap := make(map[string]any)
	createCacheRatioMap := make(map[string]any)
	for _, entry := range dedupeOfficialPricing(entries) {
		row := officialTokenPricingToRow("", entry)
		if row.InputUSDPerMTokens == 0 {
			modelRatioMap[row.ModelName] = 0.0
			continue
		}
		modelRatioMap[row.ModelName] = row.ModelRatio
		completionRatioMap[row.ModelName] = row.CompletionRatio
		if row.CacheRatio != nil {
			cacheRatioMap[row.ModelName] = *row.CacheRatio
		}
		if row.CreateCacheRatio != nil {
			createCacheRatioMap[row.ModelName] = *row.CreateCacheRatio
		}
	}
	if len(modelRatioMap) == 0 {
		return nil, fmt.Errorf("no valid official pricing entries found")
	}
	converted := make(map[string]any)
	converted["model_ratio"] = modelRatioMap
	if len(completionRatioMap) > 0 {
		converted["completion_ratio"] = completionRatioMap
	}
	if len(cacheRatioMap) > 0 {
		converted["cache_ratio"] = cacheRatioMap
	}
	if len(createCacheRatioMap) > 0 {
		converted["create_cache_ratio"] = createCacheRatioMap
	}
	return converted, nil
}

func ConvertOpenAIOfficialPricingToRatioData(reader io.Reader) (map[string]any, error) {
	entries, err := ParseOpenAIOfficialTokenPricing(reader, OfficialPricingOpenAIURL)
	if err != nil {
		return nil, err
	}
	return ConvertOfficialTokenPricingToRatioData(entries)
}

func ConvertClaudeOfficialPricingToRatioData(reader io.Reader) (map[string]any, error) {
	entries, err := ParseClaudeOfficialTokenPricing(reader, OfficialPricingClaudeURL)
	if err != nil {
		return nil, err
	}
	return ConvertOfficialTokenPricingToRatioData(entries)
}

func ConvertGeminiOfficialPricingToRatioData(reader io.Reader) (map[string]any, error) {
	entries, err := ParseGeminiOfficialTokenPricing(reader, OfficialPricingGeminiURL)
	if err != nil {
		return nil, err
	}
	return ConvertOfficialTokenPricingToRatioData(entries)
}

func ConvertGLMOfficialPricingToRatioData(reader io.Reader) (map[string]any, error) {
	entries, err := ParseGLMOfficialTokenPricing(reader, OfficialPricingGLMURL)
	if err != nil {
		return nil, err
	}
	return ConvertOfficialTokenPricingToRatioData(entries)
}

func ConvertXAIOfficialPricingToRatioData(reader io.Reader) (map[string]any, error) {
	entries, err := ParseXAIOfficialTokenPricing(reader, OfficialPricingXAIURL)
	if err != nil {
		return nil, err
	}
	return ConvertOfficialTokenPricingToRatioData(entries)
}

func ConvertDeepSeekOfficialPricingToRatioData(reader io.Reader) (map[string]any, error) {
	entries, err := ParseDeepSeekOfficialTokenPricing(reader, OfficialPricingDeepSeekURL)
	if err != nil {
		return nil, err
	}
	return ConvertOfficialTokenPricingToRatioData(entries)
}

func ConvertKimiOfficialPricingToRatioData(reader io.Reader) (map[string]any, error) {
	entries, err := ParseKimiOfficialTokenPricing(reader, OfficialPricingKimiURL)
	if err != nil {
		return nil, err
	}
	return ConvertOfficialTokenPricingToRatioData(entries)
}

var (
	kimiPricingRowPattern   = regexp.MustCompile(`(?s)\[\s*"(kimi-[^"]+)"\s*,\s*"1M tokens"\s*,(.*?)\]`)
	kimiPricingPricePattern = regexp.MustCompile(`(?:\{\s*"\$"\s*\}|\$)\s*([0-9]+(?:\.[0-9]+)?)`)
)

func ParseKimiOfficialTokenPricing(reader io.Reader, sourceURL string) ([]OfficialTokenPricing, error) {
	bodyBytes, err := io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("failed to read Kimi pricing response: %w", err)
	}
	rows := kimiPricingRowPattern.FindAllStringSubmatch(string(bodyBytes), -1)
	entries := make([]OfficialTokenPricing, 0, len(rows))
	for _, row := range rows {
		prices := kimiPricingPricePattern.FindAllStringSubmatch(row[2], -1)
		if len(prices) < 3 {
			continue
		}
		cacheRead, cacheOK := parseOptionalOfficialPriceToken(prices[0][1])
		input, inputOK := parseOptionalOfficialPriceToken(prices[1][1])
		output, outputOK := parseOptionalOfficialPriceToken(prices[2][1])
		if !cacheOK || !inputOK || !outputOK || input == 0 {
			continue
		}
		cacheRatio := cacheRead / input
		entries = append(entries, OfficialTokenPricing{
			Provider:            OfficialPricingProviderKimi,
			Model:               strings.TrimSpace(row[1]),
			SourceURL:           sourceURL,
			InputUSDPerMTok:     input,
			OutputUSDPerMTok:    output,
			CacheReadUSDPerMTok: &cacheRead,
			CacheReadRatio:      &cacheRatio,
		})
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("no valid Kimi pricing entries found")
	}
	return entries, nil
}

// OpenAI pricing rows are either:
//
//  1. legacy JS arrays inside TextTokenPricingTables:
//     legacy 3-price: [model, input, cached_input, output]
//     current 4-price: [model, input, cached_input, flex_or_cache_write, output]
//  2. markdown tables under "### Standard pricing data":
//     | Model | Short context input | Short context cached input | Short context cache writes | Short context output | ... |
//
// The final numeric token is always output for JS rows; the optional middle flex/cache-write column is ignored for JS compatibility.
// Markdown rows use the short-context columns only.
var openAIPricingRowPattern = regexp.MustCompile(`\["([^"]+)",\s*([^\]]+)\]`)

func ParseOpenAIOfficialTokenPricing(reader io.Reader, sourceURL string) ([]OfficialTokenPricing, error) {
	bodyBytes, err := io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("failed to read OpenAI pricing response: %w", err)
	}
	content := string(bodyBytes)
	section := openAIStandardPricingSection(content)
	matches := openAIPricingRowPattern.FindAllStringSubmatch(section, -1)
	if len(matches) == 0 {
		entries, mdErr := parseOpenAIMarkdownTokenPricing(content, sourceURL)
		if mdErr != nil {
			return nil, fmt.Errorf("no OpenAI pricing rows found")
		}
		return entries, nil
	}
	entries := make([]OfficialTokenPricing, 0, len(matches))
	for _, match := range matches {
		input, cachedInput, hasCachedInput, output, ok := resolveOpenAIOfficialPriceTokens(match[2])
		if !ok {
			continue
		}
		var cacheReadRatio *float64
		var cacheReadPrice *float64
		if hasCachedInput && input > 0 {
			ratio := cachedInput / input
			cacheReadRatio = &ratio
			cacheReadPrice = &cachedInput
		}
		entries = append(entries, OfficialTokenPricing{
			Provider:            OfficialPricingProviderOpenAI,
			Model:               normalizeOpenAIModelName(match[1]),
			SourceURL:           sourceURL,
			InputUSDPerMTok:     input,
			OutputUSDPerMTok:    output,
			CacheReadUSDPerMTok: cacheReadPrice,
			CacheReadRatio:      cacheReadRatio,
		})
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("no valid OpenAI pricing entries found")
	}
	return entries, nil
}

func parseOpenAIMarkdownTokenPricing(content, sourceURL string) ([]OfficialTokenPricing, error) {
	section := openAIMarkdownStandardSection(content)
	if section == "" {
		return nil, fmt.Errorf("no OpenAI markdown standard pricing section found")
	}
	entries := make([]OfficialTokenPricing, 0, 64)
	for _, line := range strings.Split(section, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "|") || !strings.Contains(trimmed, "$") {
			continue
		}
		cells := splitMarkdownTableCells(trimmed)
		if len(cells) < 5 {
			continue
		}
		modelName := normalizeOpenAIModelName(cells[0])
		if modelName == "" || strings.EqualFold(modelName, "Model") {
			continue
		}
		input, inputOK := parseUSDPerMTok(cells[1])
		output, outputOK := parseUSDPerMTok(cells[4])
		if !inputOK || !outputOK || input == 0 {
			continue
		}
		var cacheReadRatio *float64
		var cacheReadPrice *float64
		if cacheRead, cacheOK := parseUSDPerMTok(cells[2]); cacheOK && input > 0 {
			ratio := cacheRead / input
			cacheReadRatio = &ratio
			cacheReadPrice = &cacheRead
		}
		var cacheWriteRatio *float64
		var cacheWritePrice *float64
		if cacheWrite, writeOK := parseUSDPerMTok(cells[3]); writeOK && input > 0 {
			ratio := cacheWrite / input
			cacheWriteRatio = &ratio
			cacheWritePrice = &cacheWrite
		}
		entries = append(entries, OfficialTokenPricing{
			Provider:             OfficialPricingProviderOpenAI,
			Model:                modelName,
			SourceURL:            sourceURL,
			InputUSDPerMTok:      input,
			OutputUSDPerMTok:     output,
			CacheReadUSDPerMTok:  cacheReadPrice,
			CacheWriteUSDPerMTok: cacheWritePrice,
			CacheReadRatio:       cacheReadRatio,
			CacheWriteRatio:      cacheWriteRatio,
		})
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("no valid OpenAI markdown pricing entries found")
	}
	return entries, nil
}

func splitMarkdownTableCells(line string) []string {
	raw := strings.Trim(strings.TrimSpace(line), "|")
	parts := strings.Split(raw, "|")
	cells := make([]string, 0, len(parts))
	for _, part := range parts {
		cells = append(cells, strings.TrimSpace(part))
	}
	return cells
}

func resolveOpenAIOfficialPriceTokens(rawValues string) (input float64, cachedInput float64, hasCachedInput bool, output float64, ok bool) {
	tokens := splitOpenAIOfficialPriceTokens(rawValues)
	switch len(tokens) {
	case 2:
		// [input, output]
		input, ok = parseOptionalOfficialPriceToken(tokens[0])
		if !ok {
			return 0, 0, false, 0, false
		}
		output, ok = parseOptionalOfficialPriceToken(tokens[1])
		return input, 0, false, output, ok
	case 3:
		// [input, cached_input, output]
		input, ok = parseOptionalOfficialPriceToken(tokens[0])
		if !ok {
			return 0, 0, false, 0, false
		}
		cachedInput, hasCachedInput = parseOptionalOfficialPriceToken(tokens[1])
		output, ok = parseOptionalOfficialPriceToken(tokens[2])
		return input, cachedInput, hasCachedInput, output, ok
	case 4:
		// [input, cached_input, flex_or_placeholder, output]
		input, ok = parseOptionalOfficialPriceToken(tokens[0])
		if !ok {
			return 0, 0, false, 0, false
		}
		cachedInput, hasCachedInput = parseOptionalOfficialPriceToken(tokens[1])
		output, ok = parseOptionalOfficialPriceToken(tokens[3])
		return input, cachedInput, hasCachedInput, output, ok
	default:
		return 0, 0, false, 0, false
	}
}

func splitOpenAIOfficialPriceTokens(rawValues string) []string {
	parts := strings.Split(rawValues, ",")
	tokens := make([]string, 0, len(parts))
	for _, part := range parts {
		token := strings.TrimSpace(part)
		if token == "" {
			continue
		}
		tokens = append(tokens, token)
	}
	return tokens
}

func parseOptionalOfficialPriceToken(token string) (float64, bool) {
	trimmed := strings.TrimSpace(token)
	trimmed = strings.Trim(trimmed, `"`)
	if trimmed == "" || trimmed == "-" || trimmed == "null" {
		return 0, false
	}
	value, err := strconv.ParseFloat(trimmed, 64)
	return value, err == nil && isValidOfficialCost(value)
}

func normalizeOpenAIModelName(raw string) string {
	modelName := strings.TrimSpace(raw)
	if idx := strings.Index(modelName, " ("); idx >= 0 {
		modelName = modelName[:idx]
	}
	return strings.TrimSpace(modelName)
}

func openAIStandardPricingSection(content string) string {
	start := strings.Index(content, `tier="standard"`)
	if start < 0 {
		return content
	}
	section := content[start:]
	if end := strings.Index(section, `data-value="batch"`); end >= 0 {
		return section[:end]
	}
	return section
}

func openAIMarkdownStandardSection(content string) string {
	markers := []string{
		"### Standard pricing data",
		"## Standard pricing data",
		"### Standard",
	}
	start := -1
	for _, marker := range markers {
		if idx := strings.Index(content, marker); idx >= 0 {
			start = idx
			break
		}
	}
	if start < 0 {
		// Fallback: first markdown table that contains gpt model rows before Batch.
		if idx := strings.Index(content, "| Model |"); idx >= 0 {
			start = idx
		} else {
			return ""
		}
	}
	section := content[start:]
	for _, endMarker := range []string{
		"### Batch pricing data",
		"## Batch pricing data",
		"\nBatch\n",
		"### Batch",
		"### Flex",
		"### Priority",
		"### Fast",
	} {
		if end := strings.Index(section[1:], endMarker); end >= 0 {
			return section[:end+1]
		}
	}
	return section
}

func ParseClaudeOfficialTokenPricing(reader io.Reader, sourceURL string) ([]OfficialTokenPricing, error) {
	bodyBytes, err := io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("failed to read Claude pricing response: %w", err)
	}
	lines := strings.Split(string(bodyBytes), "\n")
	entries := make([]OfficialTokenPricing, 0)
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "| Claude ") {
			continue
		}
		cells := strings.Split(trimmed, "|")
		// | Model | Input | 5m Cache Writes | 1h Cache Writes | Cache Hits | Output |
		if len(cells) < 7 {
			continue
		}
		if claudeOfficialRowIsLongContextSurcharge(cells[1]) {
			continue
		}
		modelIDs := claudeModelIDs(cells[1])
		if len(modelIDs) == 0 {
			continue
		}
		input, inputOK := parseUSDPerMTok(cells[2])
		cacheWrite5m, cacheWrite5mOK := parseUSDPerMTok(cells[3])
		cacheWrite1h, cacheWrite1hOK := parseUSDPerMTok(cells[4])
		cacheRead, cacheReadOK := parseUSDPerMTok(cells[5])
		output, outputOK := parseUSDPerMTok(cells[6])
		if !inputOK || !outputOK {
			continue
		}
		var cacheReadRatio *float64
		var cacheReadPrice *float64
		if cacheReadOK && input > 0 {
			ratio := cacheRead / input
			cacheReadRatio = &ratio
			cacheReadPrice = &cacheRead
		}
		var cacheWrite5mRatio *float64
		var cacheWrite5mPrice *float64
		if cacheWrite5mOK && input > 0 {
			ratio := cacheWrite5m / input
			cacheWrite5mRatio = &ratio
			cacheWrite5mPrice = &cacheWrite5m
		}
		var cacheWrite1hRatio *float64
		var cacheWrite1hPrice *float64
		if cacheWrite1hOK && input > 0 {
			ratio := cacheWrite1h / input
			cacheWrite1hRatio = &ratio
			cacheWrite1hPrice = &cacheWrite1h
		}
		for _, modelID := range modelIDs {
			entries = append(entries, OfficialTokenPricing{
				Provider:               OfficialPricingProviderClaude,
				Model:                  modelID,
				SourceURL:              sourceURL,
				InputUSDPerMTok:        input,
				OutputUSDPerMTok:       output,
				CacheReadUSDPerMTok:    cacheReadPrice,
				CacheWriteUSDPerMTok:   cacheWrite5mPrice, // compat: 5m default
				CacheWrite5mUSDPerMTok: cacheWrite5mPrice,
				CacheWrite1hUSDPerMTok: cacheWrite1hPrice,
				CacheReadRatio:         cacheReadRatio,
				CacheWriteRatio:        cacheWrite5mRatio,
				CacheWrite5mRatio:      cacheWrite5mRatio,
				CacheWrite1hRatio:      cacheWrite1hRatio,
			})
		}
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("no valid Claude pricing entries found")
	}
	return entries, nil
}

func parseUSDPerMTok(cell string) (float64, bool) {
	cleaned := strings.TrimSpace(cell)
	if cleaned == "" || cleaned == "-" {
		return 0, false
	}
	idx := strings.Index(cleaned, "$ ")
	if idx >= 0 {
		cleaned = cleaned[idx+1:]
	} else if idx = strings.Index(cleaned, "$"); idx >= 0 {
		cleaned = cleaned[idx+1:]
	}
	cleaned = strings.TrimSpace(cleaned)
	parts := strings.Fields(cleaned)
	if len(parts) == 0 {
		return 0, false
	}
	value, err := strconv.ParseFloat(strings.TrimPrefix(parts[0], "$"), 64)
	return value, err == nil && isValidOfficialCost(value)
}

func claudeModelIDs(label string) []string {
	switch strings.ToLower(cleanClaudeModelLabel(label)) {
	case "claude fable 5":
		return []string{"claude-fable-5"}
	case "claude mythos 5", "claude mythos preview":
		return []string{"claude-mythos-5"}
	case "claude opus 5":
		return expandClaudeOpusVariantIDs("claude-opus-5")
	case "claude opus 4.8":
		return expandClaudeOpusVariantIDs("claude-opus-4-8")
	case "claude opus 4.7":
		return expandClaudeOpusVariantIDs("claude-opus-4-7")
	case "claude opus 4.6":
		return expandClaudeOpusVariantIDs("claude-opus-4-6")
	case "claude opus 4.5":
		return []string{"claude-opus-4-5", "claude-opus-4-5-20251101", "claude-opus-4-5-20251101-thinking"}
	case "claude opus 4.1":
		return []string{"claude-opus-4-1", "claude-opus-4-1-20250805", "claude-opus-4-1-20250805-thinking"}
	case "claude opus 4":
		return []string{"claude-opus-4", "claude-opus-4-20250514", "claude-opus-4-20250514-thinking"}
	case "claude sonnet 5":
		return []string{"claude-sonnet-5"}
	case "claude sonnet 5 starting september 1, 2026":
		return nil
	case "claude sonnet 4.6":
		return []string{"claude-sonnet-4-6", "claude-sonnet-4-6-thinking"}
	case "claude sonnet 4.5":
		return []string{"claude-sonnet-4-5", "claude-sonnet-4-5-20250929", "claude-sonnet-4-5-20250929-thinking"}
	case "claude sonnet 4":
		return []string{"claude-sonnet-4", "claude-sonnet-4-20250514", "claude-sonnet-4-20250514-thinking"}
	case "claude haiku 5.5":
		return []string{"claude-haiku-5-5", "claude-haiku-5.5"}
	case "claude haiku 4.5":
		return []string{"claude-haiku-4-5", "claude-haiku-4-5-20251001"}
	case "claude haiku 3.5":
		return []string{"claude-3-5-haiku", "claude-3-5-haiku-20241022"}
	default:
		return nil
	}
}

func claudeOfficialRowIsLongContextSurcharge(label string) bool {
	normalized := strings.ToLower(strings.ReplaceAll(label, ",", ""))
	return strings.Contains(normalized, "over 100000")
}

func cleanClaudeModelLabel(raw string) string {
	modelName := strings.TrimSpace(raw)
	if idx := strings.Index(modelName, "("); idx >= 0 {
		modelName = strings.TrimSpace(modelName[:idx])
	}
	if idx := strings.Index(modelName, "["); idx >= 0 {
		modelName = strings.TrimSpace(modelName[:idx])
	}
	return strings.TrimSpace(modelName)
}

func expandClaudeOpusVariantIDs(base string) []string {
	variants := []string{base, base + "-thinking", base + "-max", base + "-high", base + "-medium", base + "-low"}
	if strings.HasPrefix(base, "claude-opus-4-7") || strings.HasPrefix(base, "claude-opus-4-8") || strings.HasPrefix(base, "claude-opus-5") {
		variants = append(variants, base+"-xhigh")
	}
	return variants
}

func ParseGeminiOfficialTokenPricing(reader io.Reader, sourceURL string) ([]OfficialTokenPricing, error) {
	bodyBytes, err := io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("failed to read Gemini pricing response: %w", err)
	}
	content := stripHTML(string(bodyBytes))
	entries := parseGeminiMarkdownPricing(content, sourceURL)
	if len(entries) == 0 {
		entries = parseGeminiMarkdocPricing(content, sourceURL)
	}
	if len(entries) == 0 {
		entries = parseGeminiNormalizedPricing(content, sourceURL)
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("no valid Gemini pricing entries found")
	}
	return entries, nil
}

var (
	geminiMarkdocSectionPattern    = regexp.MustCompile(`(?m)^##\s+`)
	geminiMarkdocLeftColPattern    = regexp.MustCompile(`(?is)\{%\s*left-column\b[^%]*%\}(.*?)\{%\s*/left-column\s*%\}`)
	geminiMarkdocTabsOrTable       = regexp.MustCompile(`(?i)\{%\s*(?:tabs|table|callout)\b`)
	geminiMarkdocStandardTab       = regexp.MustCompile(`(?is)\{%\s*tab\s+title="Standard"\s*%\}(.*?)\{%\s*/tab\s*%\}`)
	geminiMarkdocTablePattern      = regexp.MustCompile(`(?is)\{%\s*table\s*%\}(.*?)\{%\s*/table\s*%\}`)
	geminiMarkdocRowSplitPattern   = regexp.MustCompile(`(?m)^\s*---\s*$`)
	geminiMarkdocNonTokenUnitAfter = regexp.MustCompile(`(?i)^\s*(?:per\s+(?:image|second|1,000|minute)|/\s*1,000,000\s+tokens\s+per\s+hour)`)
)

func markdocFirstUSDHasNonTokenUnit(cell string) bool {
	loc := usdAmountPattern.FindStringIndex(cell)
	if loc == nil {
		return false
	}
	return geminiMarkdocNonTokenUnitAfter.MatchString(cell[loc[1]:])
}

func parseGeminiMarkdocPricing(content string, sourceURL string) []OfficialTokenPricing {
	if !strings.Contains(content, "{% table") {
		return nil
	}
	indices := geminiMarkdocSectionPattern.FindAllStringIndex(content, -1)
	if len(indices) == 0 {
		return nil
	}
	entries := make([]OfficialTokenPricing, 0)
	for i, idx := range indices {
		end := len(content)
		if i+1 < len(indices) {
			end = indices[i+1][0]
		}
		section := content[idx[0]:end]
		modelIDs := geminiMarkdocSectionModelIDs(section)
		if len(modelIDs) == 0 {
			continue
		}
		joinedIDs := strings.Join(modelIDs, ",")
		if strings.Contains(joinedIDs, "imagen-") || strings.Contains(joinedIDs, "veo-") {
			continue
		}

		tableScope := section
		if strings.Contains(strings.ToLower(section), "{% tabs") {
			tabMatch := geminiMarkdocStandardTab.FindStringSubmatch(section)
			if len(tabMatch) < 2 {
				continue
			}
			tableScope = tabMatch[1]
		}
		tableMatch := geminiMarkdocTablePattern.FindStringSubmatch(tableScope)
		if len(tableMatch) < 2 {
			continue
		}

		var input, output, cacheRead float64
		var inputOK, outputOK, cacheOK bool
		for _, rowBlock := range geminiMarkdocRowSplitPattern.Split(tableMatch[1], -1) {
			cells := parseMarkdocTableCells(rowBlock)
			if len(cells) < 2 {
				continue
			}
			feature := strings.ToLower(cells[0])
			paidCell := cells[len(cells)-1]
			paidLower := strings.ToLower(paidCell)
			switch {
			case (strings.HasPrefix(feature, "input price") || strings.HasPrefix(feature, "text input price")) && !inputOK:
				if val, ok := parseFirstUSDFromPricingLine(paidCell); ok {
					input, inputOK = val, true
				}
			case strings.HasPrefix(feature, "output price") && !outputOK:
				if strings.Contains(paidLower, "not applicable") || markdocFirstUSDHasNonTokenUnit(paidCell) {
					continue
				}
				if val, ok := parseFirstUSDFromPricingLine(paidCell); ok {
					output, outputOK = val, true
				}
			case strings.HasPrefix(feature, "context caching price") && !cacheOK:
				if markdocFirstUSDHasNonTokenUnit(paidCell) {
					continue
				}
				if val, ok := parseFirstUSDFromPricingLine(paidCell); ok {
					cacheRead, cacheOK = val, true
				}
			}
		}
		if !inputOK || !outputOK {
			continue
		}
		var cacheReadRatio *float64
		var cacheReadPrice *float64
		if cacheOK && input > 0 {
			ratio := cacheRead / input
			cacheReadRatio = &ratio
			cacheReadPrice = &cacheRead
		}
		for _, modelID := range modelIDs {
			entries = append(entries, OfficialTokenPricing{
				Provider:            OfficialPricingProviderGemini,
				Model:               modelID,
				SourceURL:           sourceURL,
				InputUSDPerMTok:     input,
				OutputUSDPerMTok:    output,
				CacheReadUSDPerMTok: cacheReadPrice,
				CacheReadRatio:      cacheReadRatio,
			})
		}
	}
	return entries
}

func geminiMarkdocSectionModelIDs(section string) []string {
	headerScope := section
	if leftMatch := geminiMarkdocLeftColPattern.FindStringSubmatch(section); len(leftMatch) >= 2 {
		headerScope = leftMatch[1]
	} else if loc := geminiMarkdocTabsOrTable.FindStringIndex(section); loc != nil {
		headerScope = section[:loc[0]]
	}
	seen := make(map[string]struct{})
	ids := make([]string, 0)
	for _, line := range strings.Split(headerScope, "\n") {
		for _, id := range geminiModelIDsFromLine(line) {
			if !isGeminiPricingModelID(id) {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
	}
	return ids
}

func parseMarkdocTableCells(block string) []string {
	cells := make([]string, 0, 3)
	var current strings.Builder
	inCell := false
	for _, rawLine := range strings.Split(block, "\n") {
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "* ") {
			if inCell {
				cells = append(cells, strings.TrimSpace(current.String()))
				current.Reset()
			}
			current.WriteString(strings.TrimSpace(strings.TrimPrefix(trimmed, "* ")))
			inCell = true
			continue
		}
		if inCell {
			current.WriteString(" ")
			current.WriteString(trimmed)
		}
	}
	if inCell {
		cells = append(cells, strings.TrimSpace(current.String()))
	}
	return cells
}

func parseGeminiMarkdownPricing(content string, sourceURL string) []OfficialTokenPricing {
	lines := strings.Split(content, "\n")
	entries := make([]OfficialTokenPricing, 0)
	modelIDs := make([]string, 0)
	inStandard := false
	standardSeen := false
	var input, output, cacheRead float64
	var inputOK, outputOK, cacheOK bool
	flush := func() {
		if len(modelIDs) == 0 || !inputOK || !outputOK || strings.Contains(strings.Join(modelIDs, ","), "imagen-") || strings.Contains(strings.Join(modelIDs, ","), "veo-") {
			return
		}
		var cacheReadRatio *float64
		var cacheReadPrice *float64
		if cacheOK && input > 0 {
			ratio := cacheRead / input
			cacheReadRatio = &ratio
			cacheReadPrice = &cacheRead
		}
		for _, modelID := range modelIDs {
			entries = append(entries, OfficialTokenPricing{
				Provider:            OfficialPricingProviderGemini,
				Model:               modelID,
				SourceURL:           sourceURL,
				InputUSDPerMTok:     input,
				OutputUSDPerMTok:    output,
				CacheReadUSDPerMTok: cacheReadPrice,
				CacheReadRatio:      cacheReadRatio,
			})
		}
	}
	resetPrices := func() {
		inStandard = false
		input, output, cacheRead = 0, 0, 0
		inputOK, outputOK, cacheOK = false, false, false
	}
	for _, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "## ") {
			flush()
			modelIDs = nil
			resetPrices()
			standardSeen = false
			continue
		}
		ids := geminiModelIDsFromLine(line)
		if len(ids) > 0 {
			modelIDs = ids
			resetPrices()
			standardSeen = false
			continue
		}
		if strings.HasPrefix(line, "### ") {
			sectionName := strings.TrimSpace(strings.TrimPrefix(line, "### "))
			if inStandard {
				flush()
			}
			resetPrices()
			inStandard = strings.EqualFold(sectionName, "Standard")
			if inStandard {
				standardSeen = true
			}
			continue
		}
		if len(modelIDs) == 0 {
			continue
		}
		allowDirectTable := !standardSeen
		if strings.HasPrefix(line, "| Input price") && (inStandard || (allowDirectTable && !inputOK)) {
			input, inputOK = parseFirstUSDFromPricingLine(line)
			continue
		}
		if strings.HasPrefix(line, "| Output price") && (inStandard || (allowDirectTable && !outputOK)) && !strings.Contains(strings.ToLower(line), "per image") && !strings.Contains(strings.ToLower(line), "per second") {
			output, outputOK = parseFirstUSDFromPricingLine(line)
			continue
		}
		if strings.HasPrefix(line, "| Context caching price") && (inStandard || (allowDirectTable && !cacheOK)) {
			cacheRead, cacheOK = parseFirstUSDFromPricingLine(line)
		}
	}
	flush()
	return entries
}

func parseGeminiNormalizedPricing(content string, sourceURL string) []OfficialTokenPricing {
	normalized := strings.Join(strings.Fields(content), " ")
	modelMatches := geminiModelIDPattern.FindAllStringIndex(normalized, -1)
	entries := make([]OfficialTokenPricing, 0)
	seen := make(map[string]struct{}, len(modelMatches))
	for _, match := range modelMatches {
		modelID := normalized[match[0]:match[1]]
		if !isGeminiPricingModelID(modelID) {
			continue
		}
		if _, ok := seen[modelID]; ok {
			continue
		}
		end := match[0] + 5000
		if end > len(normalized) {
			end = len(normalized)
		}
		input, output, cacheRead, cacheOK, ok := parseGeminiStandardPrices(normalized[match[0]:end])
		if !ok {
			continue
		}
		var cacheReadRatio *float64
		var cacheReadPrice *float64
		if cacheOK && input > 0 {
			ratio := cacheRead / input
			cacheReadRatio = &ratio
			cacheReadPrice = &cacheRead
		}
		seen[modelID] = struct{}{}
		entries = append(entries, OfficialTokenPricing{
			Provider:            OfficialPricingProviderGemini,
			Model:               modelID,
			SourceURL:           sourceURL,
			InputUSDPerMTok:     input,
			OutputUSDPerMTok:    output,
			CacheReadUSDPerMTok: cacheReadPrice,
			CacheReadRatio:      cacheReadRatio,
		})
	}
	return entries
}

func isGeminiPricingModelID(modelID string) bool {
	return strings.HasPrefix(modelID, "gemini-") &&
		!strings.HasPrefix(modelID, "gemini-api") &&
		!strings.Contains(modelID, "/")
}

var geminiModelIDPattern = regexp.MustCompile(`gemini-[a-z0-9][a-z0-9.-]*`)
var geminiStandardPricePattern = regexp.MustCompile(`(?i)Standard\s+.*?Input price\s+[^$]*\$\s*([0-9]+(?:\.[0-9]+)?).*?Output price[^$]*\$\s*([0-9]+(?:\.[0-9]+)?)`)
var geminiCacheReadPricePattern = regexp.MustCompile(`(?i)Context caching price\s+[^$]*\$\s*([0-9]+(?:\.[0-9]+)?)`)

func parseGeminiStandardPrices(content string) (input float64, output float64, cacheRead float64, cacheOK bool, ok bool) {
	match := geminiStandardPricePattern.FindStringSubmatch(content)
	if len(match) < 3 {
		return 0, 0, 0, false, false
	}
	input, err := strconv.ParseFloat(match[1], 64)
	if err != nil || !isValidOfficialCost(input) {
		return 0, 0, 0, false, false
	}
	output, err = strconv.ParseFloat(match[2], 64)
	if err != nil || !isValidOfficialCost(output) {
		return 0, 0, 0, false, false
	}
	cacheMatch := geminiCacheReadPricePattern.FindStringSubmatch(content)
	if len(cacheMatch) >= 2 {
		cacheRead, err = strconv.ParseFloat(cacheMatch[1], 64)
		cacheOK = err == nil && isValidOfficialCost(cacheRead)
	}
	return input, output, cacheRead, cacheOK, true
}

var codeModelPattern = regexp.MustCompile("`([^`]+)`")

func geminiModelIDsFromLine(line string) []string {
	if !strings.Contains(line, "gemini-") {
		return nil
	}
	matches := codeModelPattern.FindAllStringSubmatch(line, -1)
	ids := make([]string, 0, len(matches))
	for _, match := range matches {
		for _, part := range strings.Split(match[1], ",") {
			modelID := strings.TrimSpace(part)
			if strings.HasPrefix(modelID, "gemini-") {
				ids = append(ids, modelID)
			}
		}
	}
	return ids
}

var usdAmountPattern = regexp.MustCompile(`\$\s*([0-9]+(?:\.[0-9]+)?)`)

func parseFirstUSDFromPricingLine(line string) (float64, bool) {
	matches := usdAmountPattern.FindStringSubmatch(line)
	if len(matches) < 2 {
		return 0, false
	}
	value, err := strconv.ParseFloat(matches[1], 64)
	return value, err == nil && isValidOfficialCost(value)
}

func ParseGLMOfficialTokenPricing(reader io.Reader, sourceURL string) ([]OfficialTokenPricing, error) {
	bodyBytes, err := io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("failed to read GLM pricing response: %w", err)
	}
	content := stripHTML(string(bodyBytes))
	inputCNY, outputCNY, ok := parseGLMSeriesCNYPricing(content)
	if !ok {
		return nil, fmt.Errorf("no GLM token pricing rows found")
	}
	modelIDs := glmModelIDsFromContent(content)
	if len(modelIDs) == 0 {
		return nil, fmt.Errorf("no GLM model ids found")
	}
	inputUSD := inputCNY / ratio_setting.USD2RMB
	outputUSD := outputCNY / ratio_setting.USD2RMB
	entries := make([]OfficialTokenPricing, 0, len(modelIDs))
	for _, modelID := range modelIDs {
		entries = append(entries, OfficialTokenPricing{
			Provider:         OfficialPricingProviderGLM,
			Model:            modelID,
			SourceURL:        sourceURL,
			InputUSDPerMTok:  inputUSD,
			OutputUSDPerMTok: outputUSD,
		})
	}
	return entries, nil
}

var glmPricePattern = regexp.MustCompile(`输入\s*([0-9]+(?:\.[0-9]+)?)\s*元/百万\s*tokens[，,]\s*输出\s*([0-9]+(?:\.[0-9]+)?)\s*元/百万\s*tokens`)

func parseGLMSeriesCNYPricing(content string) (float64, float64, bool) {
	matches := glmPricePattern.FindStringSubmatch(content)
	if len(matches) < 3 {
		return 0, 0, false
	}
	input, inputErr := strconv.ParseFloat(matches[1], 64)
	output, outputErr := strconv.ParseFloat(matches[2], 64)
	return input, output, inputErr == nil && outputErr == nil && isValidOfficialCost(input) && isValidOfficialCost(output)
}

var glmNamePattern = regexp.MustCompile(`GLM-[0-9]+(?:\.[0-9]+)*(?:-[A-Za-z0-9]+)?`)

func glmModelIDsFromContent(content string) []string {
	matches := glmNamePattern.FindAllString(content, -1)
	seen := map[string]bool{}
	out := make([]string, 0, len(matches))
	for _, match := range matches {
		modelID := strings.ToLower(strings.TrimSpace(match))
		if modelID == "" || seen[modelID] || !strings.HasPrefix(modelID, "glm-4.5") || strings.Contains(modelID, "4.5v") {
			continue
		}
		seen[modelID] = true
		out = append(out, modelID)
	}
	sort.Strings(out)
	return out
}

var xAIPricingRowPattern = regexp.MustCompile(`(?m)^\|\s*(grok-[^|]+?)\s*\|\s*[^|]+\|\s*\$?\s*([0-9]+(?:\.[0-9]+)?)\s*\|\s*\$?\s*([0-9]+(?:\.[0-9]+)?)\s*\|`)

func ParseXAIOfficialTokenPricing(reader io.Reader, sourceURL string) ([]OfficialTokenPricing, error) {
	bodyBytes, err := io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("failed to read xAI pricing response: %w", err)
	}
	matches := xAIPricingRowPattern.FindAllStringSubmatch(string(bodyBytes), -1)
	entries := make([]OfficialTokenPricing, 0, len(matches))
	for _, match := range matches {
		input, inputErr := strconv.ParseFloat(match[2], 64)
		output, outputErr := strconv.ParseFloat(match[3], 64)
		if inputErr != nil || outputErr != nil || !isValidOfficialCost(input) || !isValidOfficialCost(output) {
			continue
		}
		entries = append(entries, OfficialTokenPricing{
			Provider:         OfficialPricingProviderXAI,
			Model:            strings.TrimSpace(match[1]),
			SourceURL:        sourceURL,
			InputUSDPerMTok:  input,
			OutputUSDPerMTok: output,
		})
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("no valid xAI pricing entries found")
	}
	return entries, nil
}

func ParseDeepSeekOfficialTokenPricing(reader io.Reader, sourceURL string) ([]OfficialTokenPricing, error) {
	bodyBytes, err := io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("failed to read DeepSeek pricing response: %w", err)
	}
	content := stripHTML(string(bodyBytes))
	modelIDs := deepSeekPrimaryModelIDs(content)
	cacheHitPrices, cacheHitOK := parseDeepSeekPriceRow(content, "INPUT TOKENS (CACHE HIT)")
	cacheMissPrices, cacheMissOK := parseDeepSeekPriceRow(content, "INPUT TOKENS (CACHE MISS)")
	outputPrices, outputOK := parseDeepSeekPriceRow(content, "OUTPUT TOKENS")
	if len(modelIDs) == 0 || !cacheHitOK || !cacheMissOK || !outputOK || len(cacheMissPrices) < len(modelIDs) || len(outputPrices) < len(modelIDs) || len(cacheHitPrices) < len(modelIDs) {
		return nil, fmt.Errorf("no valid DeepSeek pricing rows found")
	}
	entries := make([]OfficialTokenPricing, 0, len(modelIDs)+2)
	for idx, modelID := range modelIDs {
		input := cacheMissPrices[idx]
		output := outputPrices[idx]
		cacheRead := cacheHitPrices[idx]
		if !isValidOfficialCost(input) || !isValidOfficialCost(output) || !isValidOfficialCost(cacheRead) {
			continue
		}
		var cacheReadRatio *float64
		var cacheReadPrice *float64
		if input > 0 {
			ratio := cacheRead / input
			cacheReadRatio = &ratio
			cacheReadPrice = &cacheRead
		}
		for _, name := range append([]string{modelID}, deepSeekModelAliases(modelID)...) {
			entries = append(entries, OfficialTokenPricing{
				Provider:            OfficialPricingProviderDeepSeek,
				Model:               name,
				SourceURL:           sourceURL,
				InputUSDPerMTok:     input,
				OutputUSDPerMTok:    output,
				CacheReadUSDPerMTok: cacheReadPrice,
				CacheReadRatio:      cacheReadRatio,
			})
		}
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("no valid DeepSeek pricing entries found")
	}
	return entries, nil
}

var deepSeekNamePattern = regexp.MustCompile(`deepseek-[a-z0-9]+(?:-[a-z0-9]+)*`)

func deepSeekPrimaryModelIDs(content string) []string {
	normalized := strings.Join(strings.Fields(content), " ")
	upper := strings.ToUpper(normalized)
	start := strings.Index(upper, "MODEL ")
	end := strings.Index(upper, " BASE URL")
	if start >= 0 && end > start {
		return uniqueDeepSeekModelIDs(normalized[start:end])
	}
	return uniqueDeepSeekModelIDs(normalized)
}

func uniqueDeepSeekModelIDs(content string) []string {
	matches := deepSeekNamePattern.FindAllString(strings.ToLower(content), -1)
	seen := map[string]bool{}
	out := make([]string, 0, len(matches))
	for _, match := range matches {
		if seen[match] || match == "deepseek-chat" || match == "deepseek-reasoner" {
			continue
		}
		seen[match] = true
		out = append(out, match)
	}
	return out
}

func parseDeepSeekPriceRow(content string, label string) ([]float64, bool) {
	normalized := strings.Join(strings.Fields(content), " ")
	pattern := regexp.MustCompile(`(?i)(?:1M\s+)?` + regexp.QuoteMeta(label) + `\s+\$?([0-9]+(?:\.[0-9]+)?)\s+\$?([0-9]+(?:\.[0-9]+)?)`)
	match := pattern.FindStringSubmatch(normalized)
	if len(match) < 3 {
		return nil, false
	}
	values := make([]float64, 0, 2)
	for _, raw := range match[1:] {
		value, err := strconv.ParseFloat(raw, 64)
		if err != nil || !isValidOfficialCost(value) {
			return nil, false
		}
		values = append(values, value)
	}
	return values, true
}

func deepSeekModelAliases(modelID string) []string {
	if modelID == "deepseek-v4-flash" {
		return []string{"deepseek-chat", "deepseek-reasoner"}
	}
	return nil
}

var htmlTagPattern = regexp.MustCompile(`<[^>]+>`)

func stripHTML(content string) string {
	withoutTags := htmlTagPattern.ReplaceAllString(content, " ")
	withoutTags = strings.ReplaceAll(withoutTags, "&nbsp;", " ")
	withoutTags = strings.ReplaceAll(withoutTags, "&amp;", "&")
	return withoutTags
}

func isValidOfficialCost(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0) && value >= 0
}

func roundOfficialRatioPointer(value *float64) *float64 {
	if value == nil {
		return nil
	}
	rounded := roundOfficialRatioValue(*value)
	return &rounded
}

func roundOfficialRatioValue(value float64) float64 {
	if value == 0 {
		return 0
	}
	rounded, err := strconv.ParseFloat(strconv.FormatFloat(value, 'f', 8, 64), 64)
	if err != nil {
		return value
	}
	return rounded
}
