package service

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/pricingruntime"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	channelPricingImportOptionKey = "ChannelPricingImportEnabled"
	channelPricingImportTTL       = 15 * time.Minute
	channelPricingImportEndpoint  = "/api/pricing"
	channelPricingImportTimeout   = 10 * time.Second
	channelPricingImportMaxBytes  = 10 << 20
)

// ChannelPricingPreviewRequest intentionally contains only a stored channel ID.
type ChannelPricingPreviewRequest struct {
	ChannelID int `json:"channel_id"`
}

type ChannelPricingApplyRow struct {
	CanonicalModelID string `json:"canonical_model_id"`
	ReplaceExisting  bool   `json:"replace_existing"`
	ExpectedOldHash  string `json:"expected_old_hash"`
}

type ChannelPricingApplyRequest struct {
	CandidateID   string                   `json:"candidate_id"`
	CandidateHash string                   `json:"candidate_hash"`
	Rows          []ChannelPricingApplyRow `json:"rows"`
}

type ChannelPricingPreviewResponse struct {
	CandidateID     string                     `json:"candidate_id"`
	CandidateHash   string                     `json:"candidate_hash"`
	Channel         ChannelPricingChannel      `json:"channel"`
	FetchedAt       int64                      `json:"fetched_at"`
	ExpiresAt       int64                      `json:"expires_at"`
	PricingRevision int64                      `json:"pricing_revision"`
	Rows            []ChannelPricingPreviewRow `json:"rows"`
}

type ChannelPricingChannel struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

type ChannelPricingPreviewRow struct {
	CanonicalModelID      string                    `json:"canonical_model_id"`
	Aliases               []string                  `json:"aliases"`
	OldEffectiveConfig    *model.ModelPricingConfig `json:"old_effective_config,omitempty"`
	OldEffectiveAuthority string                    `json:"old_effective_authority"`
	OldLocalConfig        *model.ModelPricingConfig `json:"old_local_config,omitempty"`
	OldLocalHash          string                    `json:"old_local_hash"`
	ProposedConfig        model.ModelPricingConfig  `json:"proposed_config"`
	ProposedHash          string                    `json:"proposed_hash"`
	Origin                string                    `json:"origin"`
	Supported             bool                      `json:"supported"`
	Conflict              bool                      `json:"conflict"`
	Orphan                bool                      `json:"orphan"`
	Selectable            bool                      `json:"selectable"`
	SelectedByDefault     bool                      `json:"selected_by_default"`
}

type channelPricingCandidateRow struct {
	ChannelPricingPreviewRow
	SourceModelIDs  []string `json:"source_model_ids"`
	HadRuntimePrice bool     `json:"had_runtime_price"`
}

type channelPricingCandidateDocument struct {
	Rows []channelPricingCandidateRow `json:"rows"`
}

type channelPricingCandidateHashInput struct {
	CandidateID         string                        `json:"candidate_id"`
	ChannelID           int                           `json:"channel_id"`
	ChannelName         string                        `json:"channel_name"`
	ChannelIdentityHash string                        `json:"channel_identity_hash"`
	Actor               string                        `json:"actor"`
	PricingRevision     int64                         `json:"pricing_revision"`
	FetchedAt           int64                         `json:"fetched_at"`
	ExpiresAt           int64                         `json:"expires_at"`
	PayloadJSON         string                        `json:"payload_json"`
	Observed            []channelPricingObservedEntry `json:"observed"`
}

type channelPricingObservedEntry struct {
	CanonicalModelID string `json:"canonical_model_id"`
	Authority        string `json:"authority"`
	EffectiveHash    string `json:"effective_hash"`
	LocalHash        string `json:"local_hash"`
}

type channelPricingUpstreamEnvelope struct {
	Success bool                        `json:"success"`
	Data    []channelPricingUpstreamRow `json:"data"`
}

type channelPricingUpstreamRow struct {
	CanonicalModelID     string   `json:"canonical_model_id"`
	ModelName            string   `json:"model_name"`
	QuotaType            *int     `json:"quota_type"`
	ModelRatio           *float64 `json:"model_ratio"`
	ModelPrice           *float64 `json:"model_price"`
	CompletionRatio      *float64 `json:"completion_ratio"`
	CacheRatio           *float64 `json:"cache_ratio"`
	CreateCacheRatio     *float64 `json:"create_cache_ratio"`
	CreateCache5mRatio   *float64 `json:"create_cache_5m_ratio"`
	CreateCache1hRatio   *float64 `json:"create_cache_1h_ratio"`
	ImageRatio           *float64 `json:"image_ratio"`
	AudioRatio           *float64 `json:"audio_ratio"`
	AudioCompletionRatio *float64 `json:"audio_completion_ratio"`
	BillingMode          string   `json:"billing_mode"`
	BillingExpr          string   `json:"billing_expr"`
}

func channelPricingImportEnabled() bool {
	common.OptionMapRWMutex.RLock()
	defer common.OptionMapRWMutex.RUnlock()
	return common.OptionMap != nil && common.OptionMap[channelPricingImportOptionKey] == "true"
}

func ChannelPricingImportEnabled() bool {
	return channelPricingImportEnabled()
}

func ChannelPricingImportStatus() map[string]bool {
	return map[string]bool{"enabled": channelPricingImportEnabled()}
}

func channelPricingHashBytes(value []byte) string {
	sum := sha256.Sum256(value)
	return fmt.Sprintf("%x", sum[:])
}

func channelPricingChannelIdentityHash(channel *model.Channel) (string, error) {
	if channel == nil {
		return "", fmt.Errorf("channel is required")
	}
	type identity struct {
		ID             int               `json:"id"`
		Name           string            `json:"name"`
		Type           int               `json:"type"`
		BaseURL        string            `json:"base_url"`
		KeyHash        string            `json:"key_hash"`
		Proxy          string            `json:"proxy"`
		HeaderOverride string            `json:"header_override"`
		ChannelInfo    model.ChannelInfo `json:"channel_info"`
	}
	setting, err := channelPricingSettings(channel)
	if err != nil {
		return "", err
	}
	payload := identity{
		ID:             channel.Id,
		Name:           channel.Name,
		Type:           channel.Type,
		BaseURL:        strings.TrimRight(strings.TrimSpace(channel.GetBaseURL()), "/"),
		KeyHash:        channelPricingHashBytes([]byte(channel.Key)),
		Proxy:          strings.TrimSpace(setting.Proxy),
		HeaderOverride: channelHeaderOverrideRaw(channel),
		ChannelInfo:    channel.ChannelInfo,
	}
	raw, err := common.Marshal(payload)
	if err != nil {
		return "", err
	}
	return channelPricingHashBytes(raw), nil
}

func channelHeaderOverrideRaw(channel *model.Channel) string {
	if channel == nil || channel.HeaderOverride == nil {
		return ""
	}
	return strings.TrimSpace(*channel.HeaderOverride)
}
func channelPricingSettings(channel *model.Channel) (dto.ChannelSettings, error) {
	var setting dto.ChannelSettings
	if channel == nil || channel.Setting == nil || strings.TrimSpace(*channel.Setting) == "" {
		return setting, nil
	}
	if err := common.Unmarshal([]byte(*channel.Setting), &setting); err != nil {
		return dto.ChannelSettings{}, fmt.Errorf("invalid channel setting: %w", err)
	}
	return setting, nil
}

func channelPricingEnabledKey(channel *model.Channel) (string, error) {
	if channel == nil {
		return "", fmt.Errorf("channel is required")
	}
	if !channel.ChannelInfo.IsMultiKey {
		if strings.TrimSpace(channel.Key) == "" {
			return "", fmt.Errorf("channel key is missing")
		}
		return channel.Key, nil
	}
	keys := channel.GetKeys()
	for index, key := range keys {
		if strings.TrimSpace(key) == "" {
			continue
		}
		if channel.ChannelInfo.MultiKeyStatusList != nil {
			if status, exists := channel.ChannelInfo.MultiKeyStatusList[index]; exists && status != common.ChannelStatusEnabled {
				continue
			}
		}
		return key, nil
	}
	return "", fmt.Errorf("channel has no enabled key")
}

func channelPricingHeaderOverrides(channel *model.Channel, apiKey string) (map[string]string, error) {
	headers := map[string]string{"Authorization": "Bearer " + apiKey}
	if channel == nil || channel.HeaderOverride == nil || strings.TrimSpace(*channel.HeaderOverride) == "" {
		return headers, nil
	}
	var source map[string]interface{}
	if err := common.Unmarshal([]byte(*channel.HeaderOverride), &source); err != nil {
		return nil, fmt.Errorf("invalid channel header override: %w", err)
	}
	for key, raw := range source {
		key = strings.TrimSpace(key)
		if key == "" || key == "*" || strings.HasPrefix(strings.ToLower(key), "re:") || strings.HasPrefix(strings.ToLower(key), "regex:") {
			continue
		}
		value, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("channel header override %q must be a string", key)
		}
		value = strings.TrimSpace(value)
		if strings.HasPrefix(value, "{client_header:") {
			continue
		}
		value = strings.ReplaceAll(value, "{api_key}", apiKey)
		if value == "" {
			continue
		}
		headers[key] = value
	}
	return headers, nil
}

func channelPricingFetch(ctx context.Context, channel *model.Channel) ([]channelPricingUpstreamRow, error) {
	if channel == nil || channel.Status != common.ChannelStatusEnabled {
		return nil, fmt.Errorf("channel is missing or disabled")
	}
	baseURL := strings.TrimRight(strings.TrimSpace(channel.GetBaseURL()), "/")
	parsed, err := url.Parse(baseURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, fmt.Errorf("channel base URL must use http or https")
	}
	key, err := channelPricingEnabledKey(channel)
	if err != nil {
		return nil, err
	}
	setting, err := channelPricingSettings(channel)
	if err != nil {
		return nil, err
	}
	client, err := GetHttpClientWithProxy(strings.TrimSpace(setting.Proxy))
	if err != nil {
		return nil, fmt.Errorf("create channel proxy client: %w", err)
	}
	requestContext, cancel := context.WithTimeout(ctx, channelPricingImportTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(requestContext, http.MethodGet, baseURL+channelPricingImportEndpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("create channel pricing request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	headers, err := channelPricingHeaderOverrides(channel, key)
	if err != nil {
		return nil, err
	}
	for name, value := range headers {
		req.Header.Set(name, value)
		if strings.EqualFold(name, "host") {
			req.Host = value
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch channel pricing: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("channel pricing returned %s", resp.Status)
	}
	if resp.ContentLength > channelPricingImportMaxBytes {
		return nil, fmt.Errorf("channel pricing response exceeds 10MiB")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, channelPricingImportMaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read channel pricing response: %w", err)
	}
	if len(body) == 0 {
		return nil, fmt.Errorf("channel pricing response is empty")
	}
	if len(body) > channelPricingImportMaxBytes {
		return nil, fmt.Errorf("channel pricing response exceeds 10MiB")
	}
	var envelope channelPricingUpstreamEnvelope
	if err := common.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("decode channel pricing response: %w", err)
	}
	if !envelope.Success || len(envelope.Data) == 0 {
		return nil, fmt.Errorf("channel pricing response has no data")
	}
	return envelope.Data, nil
}

func channelPricingConfigFromUpstream(row channelPricingUpstreamRow) (model.ModelPricingConfig, error) {
	mode := strings.TrimSpace(row.BillingMode)
	if mode == "per_token" {
		mode = model.ModelPricingModePerToken
	}
	if mode == "" {
		if row.BillingExpr != "" {
			mode = model.ModelPricingModeTieredExpr
		} else if row.QuotaType != nil && *row.QuotaType == 1 {
			mode = model.ModelPricingModePerRequest
		} else {
			mode = model.ModelPricingModePerToken
		}
	}
	cfg := model.ModelPricingConfig{Mode: mode, Price: row.ModelPrice, Ratio: row.ModelRatio, CompletionRatio: row.CompletionRatio, CacheRatio: row.CacheRatio, CreateCacheRatio: row.CreateCacheRatio, CreateCache5mRatio: row.CreateCache5mRatio, CreateCache1hRatio: row.CreateCache1hRatio, ImageRatio: row.ImageRatio, AudioRatio: row.AudioRatio, AudioCompletionRatio: row.AudioCompletionRatio, BillingExpr: row.BillingExpr}
	if mode == model.ModelPricingModePerToken {
		if cfg.CreateCache5mRatio == nil {
			cfg.CreateCache5mRatio = cfg.CreateCacheRatio
		}
		if cfg.Ratio == nil || cfg.CompletionRatio == nil || cfg.CacheRatio == nil || cfg.CreateCache5mRatio == nil || cfg.CreateCache1hRatio == nil || cfg.ImageRatio == nil || cfg.AudioRatio == nil || cfg.AudioCompletionRatio == nil {
			return model.ModelPricingConfig{}, fmt.Errorf("per-token pricing response is incomplete")
		}
	}
	complete, err := model.NormalizeCompleteModelPricingConfig(cfg)
	if err != nil {
		return model.ModelPricingConfig{}, err
	}
	return complete, nil
}

func channelPricingVisibleFamilies(tx *gorm.DB, resolve func(string) (string, error)) (map[string]struct{}, error) {
	families := make(map[string]struct{})
	var abilityNames []string
	if err := tx.Table("abilities").Select("DISTINCT abilities.model").Joins("JOIN channels ON channels.id = abilities.channel_id").Where("abilities.enabled = ? AND channels.status = ?", true, common.ChannelStatusEnabled).Pluck("abilities.model", &abilityNames).Error; err != nil {
		return nil, err
	}
	var registryNames []string
	if err := tx.Model(&model.Model{}).Pluck("model_name", &registryNames).Error; err != nil {
		return nil, err
	}
	for _, name := range append(abilityNames, registryNames...) {
		canonical, err := resolve(name)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(canonical) != "" {
			families[canonical] = struct{}{}
		}
	}
	return families, nil
}

func channelPricingCandidateHash(input channelPricingCandidateHashInput) (string, error) {
	raw, err := common.Marshal(input)
	if err != nil {
		return "", err
	}
	return channelPricingHashBytes(raw), nil
}

func ChannelPricingImportPreview(ctx context.Context, channelID int, actor string) (*ChannelPricingPreviewResponse, error) {
	if !channelPricingImportEnabled() {
		return nil, fmt.Errorf("channel pricing import is disabled")
	}
	if channelID <= 0 {
		return nil, fmt.Errorf("channel_id is required")
	}
	generation := pricingruntime.Global.Load()
	if generation == nil {
		return nil, fmt.Errorf("pricing runtime generation is unavailable")
	}
	channel, err := model.GetChannelById(channelID, true)
	if err != nil {
		return nil, fmt.Errorf("load channel: %w", err)
	}
	if channel.Status != common.ChannelStatusEnabled {
		return nil, fmt.Errorf("channel is missing or disabled")
	}
	identityHash, err := channelPricingChannelIdentityHash(channel)
	if err != nil {
		return nil, err
	}
	upstreamRows, err := channelPricingFetch(ctx, channel)
	if err != nil {
		return nil, err
	}
	groups := make(map[string][]channelPricingUpstreamRow)
	for _, upstream := range upstreamRows {
		name := strings.TrimSpace(upstream.ModelName)
		if name == "" {
			name = strings.TrimSpace(upstream.CanonicalModelID)
		}
		if name == "" {
			continue
		}
		canonical := strings.TrimSpace(generation.ResolveCanonicalModelID(name))
		if canonical == "" {
			continue
		}
		groups[canonical] = append(groups[canonical], upstream)
	}
	if len(groups) == 0 {
		return nil, fmt.Errorf("channel pricing response has no valid model rows")
	}
	visibleFamilies, err := channelPricingVisibleFamilies(model.DB, func(name string) (string, error) {
		return generation.ResolveCanonicalModelID(name), nil
	})
	if err != nil {
		return nil, fmt.Errorf("load visible model families: %w", err)
	}
	canonicalIDs := make([]string, 0, len(groups))
	for canonical := range groups {
		canonicalIDs = append(canonicalIDs, canonical)
	}
	sort.Strings(canonicalIDs)
	rows := make([]channelPricingCandidateRow, 0, len(canonicalIDs))
	observed := make([]channelPricingObservedEntry, 0, len(canonicalIDs))
	for _, canonical := range canonicalIDs {
		variants := groups[canonical]
		aliasesSet := make(map[string]struct{})
		sourceIDs := make([]string, 0, len(variants))
		var proposed model.ModelPricingConfig
		proposedHash := ""
		validCount := 0
		invalid := false
		for _, variant := range variants {
			name := strings.TrimSpace(variant.ModelName)
			if name == "" {
				name = strings.TrimSpace(variant.CanonicalModelID)
			}
			sourceIDs = append(sourceIDs, name)
			if name != "" && name != canonical {
				aliasesSet[name] = struct{}{}
			}
			cfg, configErr := channelPricingConfigFromUpstream(variant)
			if configErr != nil {
				invalid = true
				continue
			}
			configHash, hashErr := model.ModelPricingConfigHash(cfg)
			if hashErr != nil {
				return nil, hashErr
			}
			if validCount == 0 {
				proposed, proposedHash = cfg, configHash
			} else if configHash != proposedHash || !model.ModelPricingConfigsEqual(proposed, cfg) {
				invalid = true
			}
			validCount++
		}
		aliases := make([]string, 0, len(aliasesSet)+4)
		for alias := range aliasesSet {
			aliases = append(aliases, alias)
		}
		for alias, target := range generation.ExactAliases {
			if target == canonical && alias != canonical {
				aliases = append(aliases, alias)
			}
		}
		for _, alias := range generation.PatternAliases {
			if alias.CanonicalModelID == canonical {
				aliases = append(aliases, alias.Expression)
			}
		}
		aliases = uniqueSortedStrings(aliases)
		resolved := generation.Resolve(canonical)
		var oldEffective, oldLocal *model.ModelPricingConfig
		if resolved.ConfigJSON != "" {
			cfg, valid, parseErr := model.ParseModelPricingConfig(resolved.ConfigJSON)
			if parseErr == nil && valid {
				oldEffective = &cfg
				if resolved.Authority == pricingruntime.AuthorityLocal {
					oldLocal = &cfg
				}
			}
		}
		orphan := false
		if _, exists := generation.Prices[canonical]; !exists {
			_, orphan = visibleFamilies[canonical]
			orphan = !orphan
		}
		conflict := invalid
		if resolved.Authority == pricingruntime.AuthorityLocal && resolved.ConfigHash != proposedHash {
			conflict = true
		}
		supported := validCount > 0 && !invalid && proposedHash != ""
		selectable := supported && !orphan
		row := ChannelPricingPreviewRow{CanonicalModelID: canonical, Aliases: aliases, OldEffectiveConfig: oldEffective, OldEffectiveAuthority: string(resolved.Authority), OldLocalConfig: oldLocal, OldLocalHash: "", ProposedConfig: proposed, ProposedHash: proposedHash, Origin: model.ModelPricingOverrideOriginChannelImport, Supported: supported, Conflict: conflict, Orphan: orphan, Selectable: selectable, SelectedByDefault: selectable && !conflict}
		if oldLocal != nil {
			row.OldLocalHash = resolved.ConfigHash
		}
		sourceIDs = uniqueSortedStrings(sourceIDs)
		rows = append(rows, channelPricingCandidateRow{ChannelPricingPreviewRow: row, SourceModelIDs: sourceIDs, HadRuntimePrice: resolved.Authority != pricingruntime.AuthorityUnpriced})
		observed = append(observed, channelPricingObservedEntry{CanonicalModelID: canonical, Authority: string(resolved.Authority), EffectiveHash: resolved.ConfigHash, LocalHash: row.OldLocalHash})
	}
	fetchedAt := common.GetTimestamp()
	expiresAt := time.Unix(fetchedAt, 0).Add(channelPricingImportTTL).Unix()
	candidateID := "cpi_" + common.GetUUID()
	document := channelPricingCandidateDocument{Rows: rows}
	payload, err := common.Marshal(document)
	if err != nil {
		return nil, err
	}
	observedJSON, err := common.Marshal(observed)
	if err != nil {
		return nil, err
	}
	candidateHash, err := channelPricingCandidateHash(channelPricingCandidateHashInput{CandidateID: candidateID, ChannelID: channel.Id, ChannelName: channel.Name, ChannelIdentityHash: identityHash, Actor: actor, PricingRevision: generation.Revision, FetchedAt: fetchedAt, ExpiresAt: expiresAt, PayloadJSON: string(payload), Observed: observed})
	if err != nil {
		return nil, err
	}
	candidate := &model.ChannelPricingImportCandidate{CandidateID: candidateID, ChannelID: channel.Id, ChannelName: channel.Name, ChannelIdentityHash: identityHash, Actor: actor, CandidateHash: candidateHash, PayloadJSON: string(payload), ObservedAuthorityJSON: string(observedJSON), PricingRevision: generation.Revision, FetchedAt: fetchedAt, ExpiresAt: expiresAt}
	if err := model.DB.Create(candidate).Error; err != nil {
		return nil, fmt.Errorf("persist channel pricing candidate: %w", err)
	}
	responseRows := make([]ChannelPricingPreviewRow, 0, len(rows))
	for _, row := range rows {
		responseRows = append(responseRows, row.ChannelPricingPreviewRow)
	}
	return &ChannelPricingPreviewResponse{CandidateID: candidateID, CandidateHash: candidateHash, Channel: ChannelPricingChannel{ID: channel.Id, Name: channel.Name}, FetchedAt: fetchedAt, ExpiresAt: expiresAt, PricingRevision: generation.Revision, Rows: responseRows}, nil
}

func uniqueSortedStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

func normalizedChannelPricingSelection(candidateID, candidateHash string, rows []ChannelPricingApplyRow) ([]ChannelPricingApplyRow, string, error) {
	if strings.TrimSpace(candidateID) == "" || strings.TrimSpace(candidateHash) == "" {
		return nil, "", fmt.Errorf("candidate_id and candidate_hash are required")
	}
	if len(rows) == 0 {
		return nil, "", fmt.Errorf("at least one pricing row must be selected")
	}
	rows = append([]ChannelPricingApplyRow(nil), rows...)
	for i := range rows {
		rows[i].CanonicalModelID = strings.TrimSpace(rows[i].CanonicalModelID)
		rows[i].ExpectedOldHash = strings.TrimSpace(rows[i].ExpectedOldHash)
		if rows[i].CanonicalModelID == "" {
			return nil, "", fmt.Errorf("canonical_model_id is required")
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].CanonicalModelID < rows[j].CanonicalModelID })
	for i := 1; i < len(rows); i++ {
		if rows[i-1].CanonicalModelID == rows[i].CanonicalModelID {
			return nil, "", fmt.Errorf("duplicate selected canonical model: %s", rows[i].CanonicalModelID)
		}
	}
	raw, err := common.Marshal(struct {
		CandidateID string                   `json:"candidate_id"`
		Rows        []ChannelPricingApplyRow `json:"rows"`
	}{CandidateID: candidateID, Rows: rows})
	if err != nil {
		return nil, "", err
	}
	return rows, channelPricingHashBytes(raw), nil
}

func recomputeChannelPricingCandidateHash(candidate *model.ChannelPricingImportCandidate, document channelPricingCandidateDocument, observed []channelPricingObservedEntry) (string, error) {
	return channelPricingCandidateHash(channelPricingCandidateHashInput{CandidateID: candidate.CandidateID, ChannelID: candidate.ChannelID, ChannelName: candidate.ChannelName, ChannelIdentityHash: candidate.ChannelIdentityHash, Actor: candidate.Actor, PricingRevision: candidate.PricingRevision, FetchedAt: candidate.FetchedAt, ExpiresAt: candidate.ExpiresAt, PayloadJSON: candidate.PayloadJSON, Observed: observed})
}

func ChannelPricingImportApply(ctx context.Context, actor string, request ChannelPricingApplyRequest) (*ChannelPricingApplyResult, error) {
	selected, selectionHash, err := normalizedChannelPricingSelection(request.CandidateID, request.CandidateHash, request.Rows)
	if err != nil {
		return nil, err
	}
	if !channelPricingImportEnabled() {
		return nil, fmt.Errorf("channel pricing import is disabled")
	}
	result := &ChannelPricingApplyResult{CandidateID: strings.TrimSpace(request.CandidateID), CandidateHash: strings.TrimSpace(request.CandidateHash)}
	err = model.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := model.LockPricingRuntimeAuthorityTx(tx, "channel-pricing-apply"); err != nil {
			return err
		}
		if err := model.CheckPricingMaintenanceAvailabilityTx(tx, model.PricingMaintenancePurposeChannelImport, "", ""); err != nil {
			return err
		}
		var state model.PricingRuntimeState
		if err := tx.First(&state, model.PricingRuntimeStateSingletonID).Error; err != nil {
			return err
		}
		var candidate model.ChannelPricingImportCandidate
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("candidate_id = ?", request.CandidateID).First(&candidate).Error; err != nil {
			return fmt.Errorf("load channel pricing candidate: %w", err)
		}
		var document channelPricingCandidateDocument
		if err := common.UnmarshalJsonStr(candidate.PayloadJSON, &document); err != nil {
			return fmt.Errorf("decode stored channel pricing candidate: %w", err)
		}
		var observed []channelPricingObservedEntry
		if err := common.UnmarshalJsonStr(candidate.ObservedAuthorityJSON, &observed); err != nil {
			return fmt.Errorf("decode stored pricing authority observation: %w", err)
		}
		storedHash, err := recomputeChannelPricingCandidateHash(&candidate, document, observed)
		if err != nil || storedHash != candidate.CandidateHash || storedHash != request.CandidateHash {
			return fmt.Errorf("channel pricing candidate hash mismatch")
		}
		if strings.TrimSpace(candidate.Actor) != strings.TrimSpace(actor) {
			return fmt.Errorf("channel pricing candidate actor mismatch")
		}
		candidateRows := make(map[string]channelPricingCandidateRow, len(document.Rows))
		for _, row := range document.Rows {
			candidateRows[row.CanonicalModelID] = row
		}
		if candidate.AppliedAt != 0 {
			if candidate.AppliedSelectionHash == selectionHash {
				result.Updated = 0
				result.Revision = candidate.AppliedRevision
				result.AlreadyApplied = true
				return nil
			}
			return fmt.Errorf("channel pricing candidate was already applied with a different selection")
		}
		now := common.GetTimestamp()
		if candidate.ExpiresAt <= now {
			return fmt.Errorf("channel pricing candidate has expired")
		}
		if candidate.PricingRevision != state.Revision {
			return fmt.Errorf("pricing revision changed since preview")
		}
		var channel model.Channel
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&channel, "id = ?", candidate.ChannelID).Error; err != nil {
			return fmt.Errorf("load candidate channel: %w", err)
		}
		if channel.Status != common.ChannelStatusEnabled || channel.Name != candidate.ChannelName {
			return fmt.Errorf("candidate channel is missing, disabled, or changed")
		}
		identityHash, err := channelPricingChannelIdentityHash(&channel)
		if err != nil || identityHash != candidate.ChannelIdentityHash {
			return fmt.Errorf("candidate channel identity changed")
		}
		visibleFamilies, err := channelPricingVisibleFamilies(tx, func(name string) (string, error) {
			return model.ResolveCanonicalModelIDForStateTx(tx, name, state)
		})
		if err != nil {
			return err
		}
		localRows := make(map[string]model.ModelPricingOverride)
		canonicalIDs := make([]string, 0, len(selected))
		for _, selection := range selected {
			canonicalIDs = append(canonicalIDs, selection.CanonicalModelID)
		}
		var locals []model.ModelPricingOverride
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("model_name IN ?", canonicalIDs).Find(&locals).Error; err != nil {
			return err
		}
		for _, local := range locals {
			localRows[local.ModelName] = local
		}
		for _, selection := range selected {
			row, ok := candidateRows[selection.CanonicalModelID]
			if !ok || row.CanonicalModelID != selection.CanonicalModelID || !row.Selectable || !row.Supported || row.Orphan || row.Conflict && !selection.ReplaceExisting {
				return fmt.Errorf("selected channel pricing row is not selectable: %s", selection.CanonicalModelID)
			}
			resolved, resolveErr := model.ResolveCanonicalModelIDForStateTx(tx, selection.CanonicalModelID, state)
			if resolveErr != nil || resolved != selection.CanonicalModelID {
				return fmt.Errorf("canonical pricing mapping changed: %s", selection.CanonicalModelID)
			}
			for _, source := range row.SourceModelIDs {
				resolved, resolveErr := model.ResolveCanonicalModelIDForStateTx(tx, source, state)
				if resolveErr != nil || resolved != selection.CanonicalModelID {
					return fmt.Errorf("candidate alias mapping changed: %s", source)
				}
			}
			if !row.HadRuntimePrice {
				if _, exists := visibleFamilies[selection.CanonicalModelID]; !exists {
					return fmt.Errorf("selected channel pricing row became orphaned: %s", selection.CanonicalModelID)
				}
			}
			proposedHash, hashErr := model.ModelPricingConfigHash(row.ProposedConfig)
			if hashErr != nil || proposedHash != row.ProposedHash {
				return fmt.Errorf("candidate proposed pricing hash mismatch: %s", selection.CanonicalModelID)
			}
			local, hasLocal := localRows[selection.CanonicalModelID]
			currentHash := ""
			if hasLocal {
				currentHash = strings.TrimSpace(local.ConfigHash)
			}
			if currentHash != strings.TrimSpace(row.OldLocalHash) {
				return fmt.Errorf("local pricing changed since preview: %s", selection.CanonicalModelID)
			}
			if row.Conflict {
				if !selection.ReplaceExisting || selection.ExpectedOldHash == "" || selection.ExpectedOldHash != row.OldLocalHash {
					return fmt.Errorf("conflict replacement requires the expected old hash: %s", selection.CanonicalModelID)
				}
			} else if selection.ReplaceExisting {
				return fmt.Errorf("replacement flag is only valid for conflicts: %s", selection.CanonicalModelID)
			} else if selection.ExpectedOldHash != "" {
				return fmt.Errorf("unexpected old hash for non-conflict row: %s", selection.CanonicalModelID)
			}
		}
		targetRevision := state.Revision + 1
		for _, selection := range selected {
			row := candidateRows[selection.CanonicalModelID]
			before := localRows[selection.CanonicalModelID]
			beforeHash := strings.TrimSpace(before.ConfigHash)
			written, writeErr := model.WriteLocalCompletePriceForCutoverTx(tx, model.LocalPriceWriteOptions{CanonicalModelID: selection.CanonicalModelID, Config: row.ProposedConfig, Origin: model.ModelPricingOverrideOriginChannelImport, Actor: actor, ChannelID: &candidate.ChannelID, CandidateHash: candidate.CandidateHash, Reason: model.ModelPricingRevisionReasonChannelImport, ExpectedConfigHash: beforeHash}, targetRevision)
			if writeErr != nil {
				return writeErr
			}
			if written != nil && strings.TrimSpace(written.ConfigHash) != beforeHash {
				result.Updated++
			}
		}
		result.Revision = state.Revision
		if result.Updated > 0 {
			revision, bumpErr := model.BumpPricingRuntimeRevisionTx(tx)
			if bumpErr != nil {
				return bumpErr
			}
			if revision != targetRevision {
				return fmt.Errorf("unexpected pricing revision after channel import: got %d want %d", revision, targetRevision)
			}
			result.Revision = revision
		}
		candidate.AppliedSelectionHash = selectionHash
		candidate.AppliedRevision = result.Revision
		candidate.AppliedAt = now
		if err := tx.Model(&model.ChannelPricingImportCandidate{}).Where("id = ?", candidate.ID).Updates(map[string]interface{}{"applied_selection_hash": candidate.AppliedSelectionHash, "applied_revision": candidate.AppliedRevision, "applied_at": candidate.AppliedAt}).Error; err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := model.ReloadPricingRuntimeIfRevisionChanged(); err != nil {
		return result, fmt.Errorf("channel pricing applied but runtime publication failed: %w", err)
	}
	return result, nil
}

type ChannelPricingApplyResult struct {
	CandidateID    string `json:"candidate_id"`
	CandidateHash  string `json:"candidate_hash"`
	Updated        int    `json:"updated"`
	Revision       int64  `json:"revision"`
	AlreadyApplied bool   `json:"already_applied"`
}
