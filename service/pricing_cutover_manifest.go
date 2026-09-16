package service

import (
	"crypto/sha256"
	"encoding/csv"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/pricingruntime"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	PricingCutoverManifestSchemaV2 = 2
	// PricingCutoverManifestSchemaV1 is retained as a source-compatibility alias.
	// Serialized schema_version=1 artifacts are rejected; new artifacts use v2.
	PricingCutoverManifestSchemaV1 = PricingCutoverManifestSchemaV2

	// Candidate sources (stable strings for deterministic inventory).
	CutoverSourceLocalOverride       = "local_override"
	CutoverSourceModelsPricingConfig = "models.pricing_config"
	CutoverSourceChannelImport       = "channel_import_candidate"
	CutoverSourceLegacyOption        = "legacy_option"
	CutoverSourceFallbackOnly        = "fallback_only_routable"
	CutoverSourceImplicit37_5        = "implicit_37_5"
	CutoverSourceTaskPricePatch      = "task_price_patch"
	CutoverSourceTaskPerCall         = "task_per_call"
	CutoverSourceAliasConflict       = "alias_conflict"
	CutoverSourceOfficialFresh       = "official_fresh"
	CutoverSourceOfficialStale       = "official_stale"
	CutoverSourceModifierPolicy      = "billing_modifier_policy"
	CutoverSourceModifierFormula     = "billing_modifier_formula"
	CutoverSourceUnfinishedTask      = "unfinished_task_settlement"
	CutoverSourceInvalidConfig       = "invalid_config"
	CutoverSourceUnclassified        = "unclassified_routable"

	CutoverActionMaterializeLocal = "materialize_local_complete"
	CutoverActionCollapseAlias    = "collapse_alias_to_canonical"
	CutoverActionResolveConflict  = "resolve_conflict"
	CutoverActionDrainTask        = "drain_or_backfill_task"
	CutoverActionBlock            = "block"
	CutoverActionKeepOfficial     = "keep_official"
	CutoverActionReview           = "review"
	CutoverActionSeedPolicy       = "seed_policy_template"

	// unfinishedTaskPageSize streams unfinished tasks without silent truncation.
	unfinishedTaskPageSize = 500
)

// pricingCutoverAfterCanonicalizerCaptureTestHook mutates live state only in
// focused tests, after the manifest resolver has frozen its snapshot inputs.
var pricingCutoverAfterCanonicalizerCaptureTestHook func()

// PricingCutoverCandidate is one inventory row for the cutover manifest.
type PricingCutoverCandidate struct {
	Source                string                    `json:"source"`
	ModelName             string                    `json:"model_name"`
	CanonicalTarget       string                    `json:"canonical_target"`
	CompleteConfig        *model.ModelPricingConfig `json:"complete_config,omitempty"`
	SourceRecordID        string                    `json:"source_record_id,omitempty"`
	ConfigHash            string                    `json:"config_hash,omitempty"`
	PolicyHash            string                    `json:"policy_hash,omitempty"`
	Reason                string                    `json:"reason"`
	ExpectedOldRevision   int64                     `json:"expected_old_revision"`
	ExpectedOldCount      int                       `json:"expected_old_count"`
	TargetPricingRevision int64                     `json:"target_pricing_revision,omitempty"`
	Conflict              bool                      `json:"conflict"`
	Blocker               bool                      `json:"blocker"`
	ProposedAction        string                    `json:"proposed_action"`
	OfficialStale         bool                      `json:"official_stale,omitempty"`
	Routable              bool                      `json:"routable"`
	HasExactPrice         bool                      `json:"has_exact_price"`
	UsageCount            *int64                    `json:"usage_count,omitempty"`
	UsageUnknown          bool                      `json:"usage_unknown,omitempty"`
	BlocksDestructive     bool                      `json:"blocks_destructive,omitempty"`
}

// PricingCutoverAuthorityProvenance freezes every complete source observed for
// one canonical family. CandidateID binds it back to the reviewed manifest row.
type PricingCutoverAuthorityProvenance struct {
	CandidateID    string `json:"candidate_id"`
	Source         string `json:"source"`
	ModelName      string `json:"model_name"`
	ConfigHash     string `json:"config_hash"`
	SourceRecordID string `json:"source_record_id,omitempty"`
}

// PricingCutoverCanonicalAuthority is the deterministic authority decision for
// one canonical family. WinnerCandidateID is empty only when E3 must explicitly
// resolve different complete source configs.
type PricingCutoverCanonicalAuthority struct {
	CanonicalTarget              string                              `json:"canonical_target"`
	AuthorityHash                string                              `json:"authority_hash"`
	WinnerCandidateID            string                              `json:"winner_candidate_id,omitempty"`
	WinnerSource                 string                              `json:"winner_source,omitempty"`
	WinnerConfigHash             string                              `json:"winner_config_hash,omitempty"`
	Provenance                   []PricingCutoverAuthorityProvenance `json:"provenance"`
	RequiresExplicitSourceWinner bool                                `json:"requires_explicit_source_winner"`
	Conflict                     bool                                `json:"conflict"`
}

// PricingCutoverChannelImportPayload is the versioned server-side payload
// accepted from ChannelPricingImportCandidate. Client requests only select the
// stored candidate ID; they never supply pricing content.
type PricingCutoverChannelImportPayload struct {
	SchemaVersion int                                `json:"schema_version"`
	Models        []PricingCutoverChannelImportModel `json:"models"`
}

type PricingCutoverChannelImportModel struct {
	ModelName     string                   `json:"model_name"`
	PricingConfig model.ModelPricingConfig `json:"pricing_config"`
}

// PricingCutoverManifest is a pure-read, deterministic cutover inventory.
// Generation never writes primary or LOG_DB rows.
type PricingCutoverManifest struct {
	SchemaVersion         int                                `json:"schema_version"`
	ManifestHash          string                             `json:"manifest_hash"`
	SourceDBFingerprint   string                             `json:"source_db_fingerprint"`
	LogDBFingerprint      string                             `json:"log_db_fingerprint"`
	PricingRevision       int64                              `json:"pricing_revision"`
	OfficialSnapshotID    string                             `json:"official_snapshot_id,omitempty"`
	ModifierPolicyHash    string                             `json:"modifier_policy_hash,omitempty"`
	ModifierPolicyVersion int64                              `json:"modifier_policy_version,omitempty"`
	Counts                PricingCutoverCounts               `json:"counts"`
	UsageUnknown          bool                               `json:"usage_unknown"`
	BlocksDestructive     bool                               `json:"blocks_destructive"`
	Candidates            []PricingCutoverCandidate          `json:"candidates"`
	Blockers              []PricingCutoverCandidate          `json:"blockers"`
	Authorities           []PricingCutoverCanonicalAuthority `json:"authorities"`
}

// PricingCutoverCounts summarizes inventory classes.
type PricingCutoverCounts struct {
	Candidates           int `json:"candidates"`
	Blockers             int `json:"blockers"`
	Routable             int `json:"routable"`
	RoutableClassified   int `json:"routable_classified"`
	UnclassifiedRoutable int `json:"unclassified_routable"`
	ExactUnpriced        int `json:"exact_unpriced"`
	LocalOverrides       int `json:"local_overrides"`
	AliasConflicts       int `json:"alias_conflicts"`
	OfficialFresh        int `json:"official_fresh"`
	OfficialStale        int `json:"official_stale"`
	FallbackOnlyRoutable int `json:"fallback_only_routable"`
	Implicit37_5         int `json:"implicit_37_5"`
	TaskPricePatch       int `json:"task_price_patch"`
	TaskPerCall          int `json:"task_per_call"`
	LegacyOption         int `json:"legacy_option"`
	ModelsPricingConfig  int `json:"models_pricing_config"`
	SourceConflicts      int `json:"source_conflicts"`
	ChannelImport        int `json:"channel_import"`
	UnfinishedTasks      int `json:"unfinished_tasks"`
}

// PricingCutoverInventoryOptions controls LOG_DB access for tests.
type PricingCutoverInventoryOptions struct {
	// SkipLogDB forces usage_unknown without querying LOG_DB.
	SkipLogDB bool
	// FailLogDB injects LOG_DB failure (tests fail-closed path).
	FailLogDB bool
}

type pricingCutoverCanonicalizer struct {
	declarations map[string]string
	patterns     []pricingruntime.AliasBinding
}

func loadPricingCutoverCanonicalizer(snapshotID string) (*pricingCutoverCanonicalizer, error) {
	resolver := &pricingCutoverCanonicalizer{declarations: map[string]string{}, patterns: []pricingruntime.AliasBinding{}}
	snapshotID = strings.TrimSpace(snapshotID)
	if snapshotID == "" {
		return resolver, nil
	}
	var aliases []model.CatalogModelAlias
	if err := model.DB.Where("snapshot_id = ?", snapshotID).Find(&aliases).Error; err != nil {
		return nil, err
	}
	for _, alias := range aliases {
		if id := strings.TrimSpace(alias.SnapshotID); id != "" && id != snapshotID {
			return nil, fmt.Errorf("catalog alias %q belongs to snapshot %q, expected %q", alias.NormalizedExpression, id, snapshotID)
		}
		expression := strings.ToLower(strings.TrimSpace(alias.NormalizedExpression))
		canonical := strings.TrimSpace(alias.CanonicalModelID)
		if expression == "" || canonical == "" {
			return nil, fmt.Errorf("catalog alias has empty expression or canonical id")
		}
		if existing, ok := resolver.declarations[expression]; ok && existing != canonical {
			return nil, fmt.Errorf("catalog alias declaration %q resolves to both %q and %q", expression, existing, canonical)
		}
		resolver.declarations[expression] = canonical
		switch strings.TrimSpace(alias.MatchKind) {
		case model.CatalogAliasMatchExact:
		case model.CatalogAliasMatchPattern:
			if !strings.ContainsAny(expression, "*?") {
				return nil, fmt.Errorf("pattern alias %q has no wildcard", expression)
			}
			resolver.patterns = append(resolver.patterns, pricingruntime.AliasBinding{
				Expression: expression, MatchKind: pricingruntime.MatchPattern,
				CanonicalModelID: canonical, Provider: strings.TrimSpace(alias.Provider),
				Source: strings.TrimSpace(alias.Source), Evidence: strings.TrimSpace(alias.Evidence),
				Lifecycle: strings.TrimSpace(alias.Lifecycle), Precedence: alias.Precedence,
			})
		default:
			return nil, fmt.Errorf("catalog alias %q has unsupported match kind %q", expression, alias.MatchKind)
		}
	}
	pricingruntime.SortPatternAliases(resolver.patterns)
	if err := pricingruntime.ValidatePatternAliasOverlaps(resolver.patterns); err != nil {
		return nil, err
	}
	return resolver, nil
}

func (resolver *pricingCutoverCanonicalizer) Resolve(name string) string {
	requested := strings.TrimSpace(name)
	if resolver == nil || requested == "" {
		return requested
	}
	normalized := strings.ToLower(requested)
	if canonical, ok := resolver.declarations[normalized]; ok {
		return canonical
	}
	if strings.ContainsAny(normalized, "*?") {
		return requested
	}
	for _, alias := range resolver.patterns {
		if pricingruntime.MatchPatternAlias(alias.Expression, normalized) {
			return alias.CanonicalModelID
		}
	}
	return requested
}

// GeneratePricingCutoverManifest inventories migration inputs and returns a
// deterministic manifest. It performs zero writes and never seeds foundation/policy.
func GeneratePricingCutoverManifest(opts PricingCutoverInventoryOptions) (*PricingCutoverManifest, error) {
	if err := model.RequireCatalogFoundationSchema(); err != nil {
		return nil, err
	}

	state, err := readPricingCutoverRuntimeStateReadOnly()
	if err != nil {
		return nil, err
	}
	revision := state.Revision
	snapshotID := strings.TrimSpace(state.ActiveOfficialSnapshotID)
	canonicalizer, err := loadPricingCutoverCanonicalizer(snapshotID)
	if err != nil {
		return nil, err
	}
	if pricingCutoverAfterCanonicalizerCaptureTestHook != nil {
		pricingCutoverAfterCanonicalizerCaptureTestHook()
	}

	overrides, err := model.GetAllModelPricingOverrides()
	if err != nil {
		return nil, err
	}
	officialRows, err := loadActiveOfficialPricingRowsReadOnly(snapshotID)
	if err != nil {
		return nil, err
	}
	abilityNames, err := model.ListEnabledAbilityModelNames()
	if err != nil {
		return nil, err
	}
	fallbackConfigs, err := model.GetLegacyModelPricingConfigs()
	if err != nil {
		return nil, err
	}

	officialByName := make(map[string]model.OfficialModelPrice, len(officialRows))
	for _, row := range officialRows {
		officialByName[row.ModelName] = row
	}
	overrideByName := make(map[string]model.ModelPricingOverride, len(overrides))
	for _, item := range overrides {
		overrideByName[item.ModelName] = item
	}
	abilitySet := make(map[string]struct{}, len(abilityNames))
	for _, name := range abilityNames {
		abilitySet[name] = struct{}{}
	}

	// Routable = enabled ability names (sorted for determinism).
	routable := append([]string(nil), abilityNames...)
	sort.Strings(routable)

	policyAuthority, err := loadLiveModifierPolicyAuthority()
	if err != nil {
		return nil, err
	}
	policyHash := policyAuthority.TargetHash
	policyVersion := policyAuthority.Version
	policyMissing := policyAuthority.Missing

	usageByModel, usageUnknown, err := inventoryLogUsageByModel(opts)
	if err != nil {
		return nil, err
	}
	blocksDestructive := usageUnknown

	candidates := make([]PricingCutoverCandidate, 0, 256)
	classifiedRoutable := make(map[string]struct{}, len(routable))

	markRoutableClassified := func(name string) {
		if abilitySetContains(abilitySet, name) {
			classifiedRoutable[name] = struct{}{}
		}
	}

	attachUsage := func(c *PricingCutoverCandidate, name string) {
		if usageUnknown {
			c.UsageUnknown = true
			c.BlocksDestructive = true
			return
		}
		if n, ok := usageByModel[name]; ok {
			c.UsageCount = &n
		}
	}

	// 1) Current local overrides (including historical alias-specific keys).
	for _, item := range overrides {
		canonical := canonicalizer.Resolve(item.ModelName)
		cfg, valid, perr := model.ParseModelPricingConfig(item.PricingConfig)
		c := PricingCutoverCandidate{
			Source:                CutoverSourceLocalOverride,
			ModelName:             item.ModelName,
			CanonicalTarget:       canonical,
			ExpectedOldRevision:   revision,
			ExpectedOldCount:      1,
			TargetPricingRevision: revision,
			Routable:              abilitySetContains(abilitySet, item.ModelName) || abilitySetContains(abilitySet, canonical),
			ProposedAction:        CutoverActionMaterializeLocal,
			Reason:                fmt.Sprintf("origin=%s", item.Origin),
			PolicyHash:            policyHash,
		}
		attachUsage(&c, item.ModelName)
		if perr != nil || !valid {
			c.Blocker = true
			c.Conflict = true
			c.Source = CutoverSourceInvalidConfig
			c.ProposedAction = CutoverActionBlock
			c.Reason = "invalid_or_unparsed_local_pricing_config"
			if perr != nil {
				c.Reason += ": " + perr.Error()
			}
		} else {
			complete, nerr := model.NormalizeCompleteModelPricingConfig(cfg)
			if nerr != nil {
				c.Blocker = true
				c.Conflict = true
				c.ProposedAction = CutoverActionBlock
				c.Reason = "cannot_normalize_complete: " + nerr.Error()
			} else {
				hash, herr := model.ModelPricingConfigHash(complete)
				if herr != nil {
					return nil, herr
				}
				c.CompleteConfig = &complete
				c.ConfigHash = hash
				c.HasExactPrice = true
			}
			if item.ModelName != canonical {
				c.Source = CutoverSourceAliasConflict
				c.Conflict = true
				if other, ok := overrideByName[canonical]; ok {
					otherCfg, otherValid, _ := model.ParseModelPricingConfig(other.PricingConfig)
					if otherValid && valid {
						if !model.ModelPricingConfigsEqual(cfg, otherCfg) {
							c.Blocker = true
							c.ProposedAction = CutoverActionResolveConflict
							c.Reason = "alias_and_canonical_local_prices_differ"
						} else {
							c.ProposedAction = CutoverActionCollapseAlias
							c.Reason = "alias_local_price_equals_canonical"
						}
					}
				} else {
					c.ProposedAction = CutoverActionCollapseAlias
					c.Reason = "alias_specific_local_row_without_canonical"
				}
			}
		}
		if c.Routable {
			markRoutableClassified(item.ModelName)
			if abilitySetContains(abilitySet, canonical) {
				markRoutableClassified(canonical)
			}
		}
		candidates = append(candidates, c)
	}

	// 2) models.pricing_config still present on registry rows.
	var models []model.Model
	if err := model.DB.Select("model_name, pricing_config").Find(&models).Error; err != nil {
		return nil, err
	}
	for _, m := range models {
		raw := strings.TrimSpace(m.PricingConfig)
		if raw == "" || raw == "{}" {
			continue
		}
		canonical := canonicalizer.Resolve(m.ModelName)
		cfg, valid, perr := model.ParseModelPricingConfig(raw)
		c := PricingCutoverCandidate{
			Source:                CutoverSourceModelsPricingConfig,
			ModelName:             m.ModelName,
			CanonicalTarget:       canonical,
			ExpectedOldRevision:   revision,
			ExpectedOldCount:      1,
			TargetPricingRevision: revision,
			Routable:              abilitySetContains(abilitySet, m.ModelName),
			ProposedAction:        CutoverActionMaterializeLocal,
			Reason:                "registry_pricing_config_projection_not_authority",
			PolicyHash:            policyHash,
		}
		if perr != nil || !valid {
			c.Blocker = true
			c.Conflict = true
			c.ProposedAction = CutoverActionBlock
			c.Reason = "invalid_models_pricing_config"
		} else if complete, nerr := model.NormalizeCompleteModelPricingConfig(cfg); nerr != nil {
			c.Blocker = true
			c.ProposedAction = CutoverActionBlock
			c.Reason = nerr.Error()
		} else {
			hash, herr := model.ModelPricingConfigHash(complete)
			if herr != nil {
				return nil, herr
			}
			c.CompleteConfig = &complete
			c.ConfigHash = hash
			c.HasExactPrice = true
		}
		attachUsage(&c, m.ModelName)
		if c.Routable {
			markRoutableClassified(m.ModelName)
		}
		candidates = append(candidates, c)
	}

	// 3) Explicit classification for every routable model name.
	for _, name := range routable {
		canonical := canonicalizer.Resolve(name)
		_, hasLocal := overrideByName[name]
		if !hasLocal {
			_, hasLocal = overrideByName[canonical]
		}
		officialRow, hasOfficial := officialByName[name]
		if !hasOfficial {
			officialRow, hasOfficial = officialByName[canonical]
		}

		if hasLocal {
			// Local candidates already classify this family; ensure name is marked.
			markRoutableClassified(name)
			continue
		}

		if hasOfficial {
			complete := model.ModelPricingConfigFromOfficialPrice(officialRow)
			complete, nerr := model.NormalizeCompleteModelPricingConfig(complete)
			source := CutoverSourceOfficialFresh
			reason := "official_fresh_authoritative"
			action := CutoverActionKeepOfficial
			stale := officialRow.Stale || officialRow.Lifecycle == model.OfficialPriceLifecycleStale
			if stale {
				source = CutoverSourceOfficialStale
				reason = "official_stale_still_authoritative_until_cutover"
			}
			c := PricingCutoverCandidate{
				Source:                source,
				ModelName:             name,
				CanonicalTarget:       canonical,
				ExpectedOldRevision:   revision,
				ExpectedOldCount:      1,
				TargetPricingRevision: revision,
				Routable:              true,
				HasExactPrice:         true,
				OfficialStale:         stale,
				ProposedAction:        action,
				Reason:                reason,
				PolicyHash:            policyHash,
			}
			if nerr != nil {
				c.Blocker = true
				c.ProposedAction = CutoverActionBlock
				c.Reason = "official_incomplete: " + nerr.Error()
				c.HasExactPrice = false
			} else {
				hash, herr := model.ModelPricingConfigHash(complete)
				if herr != nil {
					return nil, herr
				}
				c.CompleteConfig = &complete
				c.ConfigHash = hash
			}
			attachUsage(&c, name)
			markRoutableClassified(name)
			candidates = append(candidates, c)
			continue
		}

		if cfg, ok := fallbackConfigs[name]; ok {
			complete, nerr := model.NormalizeCompleteModelPricingConfig(cfg)
			c := PricingCutoverCandidate{
				Source:                CutoverSourceFallbackOnly,
				ModelName:             name,
				CanonicalTarget:       canonical,
				ExpectedOldRevision:   revision,
				ExpectedOldCount:      1,
				TargetPricingRevision: revision,
				Routable:              true,
				ProposedAction:        CutoverActionMaterializeLocal,
				Reason:                "fallback_only_routable",
				PolicyHash:            policyHash,
			}
			if nerr != nil {
				c.Blocker = true
				c.ProposedAction = CutoverActionBlock
				c.Reason = "fallback_incomplete: " + nerr.Error()
			} else {
				hash, herr := model.ModelPricingConfigHash(complete)
				if herr != nil {
					return nil, herr
				}
				c.CompleteConfig = &complete
				c.ConfigHash = hash
				c.HasExactPrice = true
			}
			attachUsage(&c, name)
			markRoutableClassified(name)
			candidates = append(candidates, c)
			continue
		}

		// Implicit 37.5 / unset path for token models with no configured price.
		complete, configHash, ierr := deriveImplicit37_5CompleteTarget(name)
		if ierr != nil {
			return nil, ierr
		}
		c := PricingCutoverCandidate{
			Source:                CutoverSourceImplicit37_5,
			ModelName:             name,
			CanonicalTarget:       canonical,
			CompleteConfig:        &complete,
			ConfigHash:            configHash,
			ExpectedOldRevision:   revision,
			ExpectedOldCount:      0,
			TargetPricingRevision: revision,
			Routable:              true,
			HasExactPrice:         true,
			ProposedAction:        CutoverActionMaterializeLocal,
			Reason:                "no_exact_official_local_or_fallback;_would_hit_implicit_or_unpriced",
			PolicyHash:            policyHash,
			Conflict:              true,
		}
		attachUsage(&c, name)
		markRoutableClassified(name)
		candidates = append(candidates, c)
	}

	// Any routable name still missing classification is a hard blocker.
	for _, name := range routable {
		if _, ok := classifiedRoutable[name]; ok {
			continue
		}
		canonical := canonicalizer.Resolve(name)
		c := PricingCutoverCandidate{
			Source:                CutoverSourceUnclassified,
			ModelName:             name,
			CanonicalTarget:       canonical,
			ExpectedOldRevision:   revision,
			TargetPricingRevision: revision,
			Routable:              true,
			Blocker:               true,
			Conflict:              true,
			ProposedAction:        CutoverActionBlock,
			Reason:                "routable_model_lacks_explicit_classification",
			PolicyHash:            policyHash,
			BlocksDestructive:     true,
		}
		attachUsage(&c, name)
		candidates = append(candidates, c)
	}

	// 4) Explicit legacy option inventory (all keys, including non-routable / dual-source).
	legacyCandidates, err := inventoryLegacyOptionCandidates(canonicalizer, revision, policyHash, abilitySet, usageUnknown, usageByModel)
	if err != nil {
		return nil, err
	}
	candidates = append(candidates, legacyCandidates...)

	// 5) TASK_PRICE_PATCH with mode-specific complete targets.
	for _, name := range constant.TaskPricePatches {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		canonical := canonicalizer.Resolve(name)
		c := PricingCutoverCandidate{
			Source:                CutoverSourceTaskPricePatch,
			ModelName:             name,
			CanonicalTarget:       canonical,
			ExpectedOldRevision:   revision,
			ExpectedOldCount:      1,
			TargetPricingRevision: revision,
			Routable:              abilitySetContains(abilitySet, name),
			ProposedAction:        CutoverActionMaterializeLocal,
			Reason:                "TASK_PRICE_PATCH",
			PolicyHash:            policyHash,
		}
		attachUsage(&c, name)
		if complete, hash, ok := derivePerCallCompleteTarget(name); ok {
			c.CompleteConfig = &complete
			c.ConfigHash = hash
			c.HasExactPrice = true
		} else {
			c.Blocker = true
			c.Conflict = true
			c.ProposedAction = CutoverActionBlock
			c.Reason = "TASK_PRICE_PATCH_cannot_derive_complete_target"
		}
		candidates = append(candidates, c)
	}

	// Approved server-side channel import candidates are inventory only until
	// the E3 request explicitly selects their source provenance.
	channelImportCandidates, err := inventoryChannelImportCandidates(canonicalizer, revision, policyHash, abilitySet, usageUnknown, usageByModel)
	if err != nil {
		return nil, err
	}
	candidates = append(candidates, channelImportCandidates...)

	// 6) Live ModelPrice map (operator options + defaults), not compile-time defaults only.
	for name, price := range ratio_setting.GetModelPriceCopy() {
		canonical := canonicalizer.Resolve(name)
		complete, nerr := model.NormalizeCompleteModelPricingConfig(model.ModelPricingConfig{
			Mode:  model.ModelPricingModePerRequest,
			Price: float64Ptr(price),
		})
		c := PricingCutoverCandidate{
			Source:                CutoverSourceTaskPerCall,
			ModelName:             name,
			CanonicalTarget:       canonical,
			ExpectedOldRevision:   revision,
			ExpectedOldCount:      1,
			TargetPricingRevision: revision,
			Routable:              abilitySetContains(abilitySet, name),
			ProposedAction:        CutoverActionReview,
			Reason:                "live_model_price_map",
			PolicyHash:            policyHash,
		}
		if nerr != nil {
			c.Blocker = true
			c.ProposedAction = CutoverActionBlock
			c.Reason = "live_model_price_incomplete: " + nerr.Error()
		} else {
			hash, herr := model.ModelPricingConfigHash(complete)
			if herr != nil {
				return nil, herr
			}
			c.CompleteConfig = &complete
			c.ConfigHash = hash
			c.HasExactPrice = true
		}
		attachUsage(&c, name)
		candidates = append(candidates, c)
	}

	// 7) Live billing_modifier_policies authority (or proposed template if missing).
	if policyMissing {
		templateHash, terr := model.BillingModifierPolicyHash(model.BuildBillingModifierMigrationTemplate())
		if terr != nil {
			return nil, terr
		}
		candidates = append(candidates, PricingCutoverCandidate{
			Source:                CutoverSourceModifierPolicy,
			ModelName:             model.BillingModifierPolicyKeyDefault,
			CanonicalTarget:       model.BillingModifierPolicyKeyDefault,
			PolicyHash:            templateHash,
			ExpectedOldRevision:   revision,
			ExpectedOldCount:      0,
			TargetPricingRevision: revision,
			ProposedAction:        CutoverActionSeedPolicy,
			Reason:                "live_billing_modifier_policy_missing;_proposed_migration_template",
			Blocker:               true,
			Conflict:              true,
		})
	} else if policyAuthority.HashMismatch {
		candidates = append(candidates, PricingCutoverCandidate{
			Source:                CutoverSourceModifierPolicy,
			ModelName:             model.BillingModifierPolicyKeyDefault,
			CanonicalTarget:       model.BillingModifierPolicyKeyDefault,
			PolicyHash:            policyAuthority.TargetHash,
			ExpectedOldRevision:   revision,
			ExpectedOldCount:      1,
			TargetPricingRevision: revision,
			ProposedAction:        CutoverActionBlock,
			Reason:                "live_billing_modifier_policy_hash_mismatch",
			Conflict:              true,
			Blocker:               true,
		})
	} else if policyAuthority.NeedsUpgrade {
		candidates = append(candidates, PricingCutoverCandidate{
			Source:                CutoverSourceModifierPolicy,
			ModelName:             model.BillingModifierPolicyKeyDefault,
			CanonicalTarget:       model.BillingModifierPolicyKeyDefault,
			PolicyHash:            policyAuthority.TargetHash,
			ExpectedOldRevision:   revision,
			ExpectedOldCount:      1,
			TargetPricingRevision: revision,
			ProposedAction:        CutoverActionSeedPolicy,
			Reason:                "live_billing_modifier_policy_requires_task_ratio_upgrade",
		})
	} else {
		candidates = append(candidates, PricingCutoverCandidate{
			Source:                CutoverSourceModifierPolicy,
			ModelName:             model.BillingModifierPolicyKeyDefault,
			CanonicalTarget:       model.BillingModifierPolicyKeyDefault,
			PolicyHash:            policyAuthority.CurrentHash,
			ExpectedOldRevision:   revision,
			ExpectedOldCount:      1,
			TargetPricingRevision: revision,
			ProposedAction:        CutoverActionReview,
			Reason:                fmt.Sprintf("live_billing_modifier_policy version=%d", policyVersion),
		})
	}

	// Hidden modifier/formula sources (tool/image/audio/task formulas) as explicit rows.
	formulaCandidates, err := inventoryModifierFormulaCandidates(revision, policyHash)
	if err != nil {
		return nil, err
	}
	candidates = append(candidates, formulaCandidates...)

	// 8) Unfinished task/video settlement rows — full stream, no silent Limit cap.
	unfinished, err := inventoryUnfinishedTasks(canonicalizer, revision, policyHash, usageUnknown, usageByModel)
	if err != nil {
		return nil, err
	}
	candidates = append(candidates, unfinished...)

	// Deterministic sort: source, model_name, canonical_target, reason.
	sort.SliceStable(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if a.Source != b.Source {
			return a.Source < b.Source
		}
		if a.ModelName != b.ModelName {
			return a.ModelName < b.ModelName
		}
		if a.CanonicalTarget != b.CanonicalTarget {
			return a.CanonicalTarget < b.CanonicalTarget
		}
		return a.Reason < b.Reason
	})
	authorities, err := buildPricingCutoverCanonicalAuthorities(candidates)
	if err != nil {
		return nil, err
	}

	counts := PricingCutoverCounts{Candidates: len(candidates)}
	blockers := make([]PricingCutoverCandidate, 0)
	exactUnpricedSeen := make(map[string]struct{})
	for _, c := range candidates {
		if c.Blocker {
			counts.Blockers++
			blockers = append(blockers, c)
		}
		if c.Routable && c.Source == CutoverSourceImplicit37_5 {
			exactUnpricedSeen[c.ModelName] = struct{}{}
		}
		switch c.Source {
		case CutoverSourceLocalOverride:
			counts.LocalOverrides++
		case CutoverSourceAliasConflict:
			counts.AliasConflicts++
		case CutoverSourceOfficialFresh:
			counts.OfficialFresh++
		case CutoverSourceOfficialStale:
			counts.OfficialStale++
		case CutoverSourceFallbackOnly:
			counts.FallbackOnlyRoutable++
		case CutoverSourceImplicit37_5:
			counts.Implicit37_5++
		case CutoverSourceTaskPricePatch:
			counts.TaskPricePatch++
		case CutoverSourceTaskPerCall:
			counts.TaskPerCall++
		case CutoverSourceLegacyOption:
			counts.LegacyOption++
		case CutoverSourceModelsPricingConfig:
			counts.ModelsPricingConfig++
		case CutoverSourceChannelImport:
			counts.ChannelImport++
		case CutoverSourceUnfinishedTask:
			counts.UnfinishedTasks++
		case CutoverSourceUnclassified:
			counts.UnclassifiedRoutable++
		}
	}
	counts.Routable = len(abilitySet)
	for _, authority := range authorities {
		if authority.RequiresExplicitSourceWinner {
			counts.SourceConflicts++
		}
	}
	counts.RoutableClassified = len(classifiedRoutable)
	counts.ExactUnpriced = len(exactUnpricedSeen)
	// Unclassified = ability set minus classified names (candidate rows may still list blockers).
	if counts.UnclassifiedRoutable == 0 {
		for _, name := range routable {
			if _, ok := classifiedRoutable[name]; !ok {
				counts.UnclassifiedRoutable++
			}
		}
	}

	sourceFP, err := fingerprintPrimaryDB(model.DB, revision)
	if err != nil {
		return nil, err
	}
	logFP, err := fingerprintLogDB(model.LOG_DB, opts)
	if err != nil {
		return nil, err
	}

	manifest := &PricingCutoverManifest{
		SchemaVersion:         PricingCutoverManifestSchemaV1,
		SourceDBFingerprint:   sourceFP,
		LogDBFingerprint:      logFP,
		PricingRevision:       revision,
		OfficialSnapshotID:    snapshotID,
		ModifierPolicyHash:    policyAuthority.CurrentHash,
		ModifierPolicyVersion: policyVersion,
		Counts:                counts,
		UsageUnknown:          usageUnknown,
		BlocksDestructive:     blocksDestructive,
		Candidates:            candidates,
		Authorities:           authorities,
		Blockers:              blockers,
	}
	hash, err := hashPricingCutoverManifest(manifest)
	if err != nil {
		return nil, err
	}
	manifest.ManifestHash = hash
	return manifest, nil
}

// WritePricingCutoverManifestArtifacts writes deterministic JSON + CSV to outputDir.
// It never touches the database.
func WritePricingCutoverManifestArtifacts(manifest *PricingCutoverManifest, outputDir string) (jsonPath string, csvPath string, err error) {
	if manifest == nil {
		return "", "", fmt.Errorf("manifest is nil")
	}
	if strings.TrimSpace(outputDir) == "" {
		return "", "", fmt.Errorf("output dir is required")
	}
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		return "", "", err
	}
	jsonPath = filepath.Join(outputDir, "pricing-cutover-manifest.json")
	csvPath = filepath.Join(outputDir, "pricing-cutover-manifest.csv")

	payload, err := marshalStableJSON(manifest)
	if err != nil {
		return "", "", err
	}
	if err := os.WriteFile(jsonPath, payload, 0o644); err != nil {
		return "", "", err
	}
	if err := writePricingCutoverCSV(csvPath, manifest); err != nil {
		return "", "", err
	}
	return jsonPath, csvPath, nil
}

type liveModifierPolicyAuthority struct {
	CurrentHash  string
	TargetHash   string
	Version      int64
	Missing      bool
	NeedsUpgrade bool
	HashMismatch bool
}

func loadLiveModifierPolicyAuthority() (liveModifierPolicyAuthority, error) {
	if model.DB == nil {
		return liveModifierPolicyAuthority{}, fmt.Errorf("database is not initialized")
	}
	template := model.BuildBillingModifierMigrationTemplate()
	_, templateHash, err := model.MarshalBillingModifierPolicyDocument(template)
	if err != nil {
		return liveModifierPolicyAuthority{}, err
	}
	if !model.DB.Migrator().HasTable(&model.BillingModifierPolicy{}) {
		return liveModifierPolicyAuthority{CurrentHash: templateHash, TargetHash: templateHash, Missing: true}, nil
	}

	var policy model.BillingModifierPolicy
	err = model.DB.Where("policy_key = ?", model.BillingModifierPolicyKeyDefault).First(&policy).Error
	if err == gorm.ErrRecordNotFound {
		return liveModifierPolicyAuthority{CurrentHash: templateHash, TargetHash: templateHash, Missing: true}, nil
	}
	if err != nil {
		return liveModifierPolicyAuthority{}, err
	}

	var current model.BillingModifierPolicyDocument
	if err := common.UnmarshalJsonStr(policy.PolicyJSON, &current); err != nil {
		return liveModifierPolicyAuthority{}, fmt.Errorf("decode live billing modifier policy: %w", err)
	}
	_, currentHash, err := model.MarshalBillingModifierPolicyDocument(current)
	if err != nil {
		return liveModifierPolicyAuthority{}, err
	}
	storedHash := strings.TrimSpace(policy.PolicyHash)
	hashMismatch := storedHash != "" && storedHash != currentHash
	if storedHash == "" {
		storedHash = currentHash
	}

	upgraded, changed, err := model.UpgradeBillingModifierPolicyTaskRatios(current)
	if err != nil {
		return liveModifierPolicyAuthority{}, err
	}
	_, targetHash, err := model.MarshalBillingModifierPolicyDocument(upgraded)
	if err != nil {
		return liveModifierPolicyAuthority{}, err
	}
	return liveModifierPolicyAuthority{
		CurrentHash:  storedHash,
		TargetHash:   targetHash,
		Version:      policy.Version,
		NeedsUpgrade: changed,
		HashMismatch: hashMismatch,
	}, nil
}

func derivePerCallCompleteTarget(name string) (model.ModelPricingConfig, string, bool) {
	if price, ok := ratio_setting.GetModelPrice(name, false); ok {
		complete, err := model.NormalizeCompleteModelPricingConfig(model.ModelPricingConfig{
			Mode:  model.ModelPricingModePerRequest,
			Price: float64Ptr(price),
		})
		if err != nil {
			return model.ModelPricingConfig{}, "", false
		}
		hash, err := model.ModelPricingConfigHash(complete)
		if err != nil {
			return model.ModelPricingConfig{}, "", false
		}
		return complete, hash, true
	}
	// Some task patches may still be token-priced via ratio maps.
	if cfg, ok := lookupLegacyComplete(name); ok {
		hash, err := model.ModelPricingConfigHash(cfg)
		if err != nil {
			return model.ModelPricingConfig{}, "", false
		}
		return cfg, hash, true
	}
	return model.ModelPricingConfig{}, "", false
}

func lookupLegacyComplete(name string) (model.ModelPricingConfig, bool) {
	configs, err := model.GetLegacyModelPricingConfigs()
	if err != nil {
		return model.ModelPricingConfig{}, false
	}
	cfg, ok := configs[name]
	if !ok {
		return model.ModelPricingConfig{}, false
	}
	complete, err := model.NormalizeCompleteModelPricingConfig(cfg)
	if err != nil {
		return model.ModelPricingConfig{}, false
	}
	return complete, true
}

func inventoryChannelImportCandidates(
	canonicalizer *pricingCutoverCanonicalizer,
	revision int64,
	policyHash string,
	abilitySet map[string]struct{},
	usageUnknown bool,
	usageByModel map[string]int64,
) ([]PricingCutoverCandidate, error) {
	if model.DB == nil || !model.DB.Migrator().HasTable(&model.ChannelPricingImportCandidate{}) {
		return nil, nil
	}
	var stored []model.ChannelPricingImportCandidate
	if err := model.DB.Where("expires_at = 0 OR expires_at > ?", common.GetTimestamp()).Order("candidate_id ASC, id ASC").Find(&stored).Error; err != nil {
		return nil, err
	}
	out := make([]PricingCutoverCandidate, 0)
	for _, row := range stored {
		entries, err := decodePricingCutoverChannelImportPayload(row.PayloadJSON)
		if err != nil || len(entries) == 0 {
			out = append(out, PricingCutoverCandidate{
				Source: CutoverSourceChannelImport, SourceRecordID: row.CandidateID,
				ModelName: "channel-import:" + row.CandidateID, CanonicalTarget: "channel-import:" + row.CandidateID,
				ExpectedOldRevision: revision, TargetPricingRevision: revision,
				ProposedAction: CutoverActionBlock, Reason: "invalid_channel_import_payload",
				PolicyHash: policyHash, Conflict: true, Blocker: true,
			})
			continue
		}
		for _, entry := range entries {
			name := strings.TrimSpace(entry.ModelName)
			canonical := canonicalizer.Resolve(name)
			complete, normalizeErr := model.NormalizeCompleteModelPricingConfig(entry.PricingConfig)
			c := PricingCutoverCandidate{
				Source: CutoverSourceChannelImport, SourceRecordID: row.CandidateID,
				ModelName: name, CanonicalTarget: canonical,
				ExpectedOldRevision: revision, ExpectedOldCount: 1, TargetPricingRevision: revision,
				Routable:       abilitySetContains(abilitySet, name) || abilitySetContains(abilitySet, canonical),
				ProposedAction: CutoverActionMaterializeLocal,
				Reason:         fmt.Sprintf("channel_import_candidate=%s channel_id=%d candidate_hash=%s", row.CandidateID, row.ChannelID, row.CandidateHash),
				PolicyHash:     policyHash,
			}
			if name == "" || normalizeErr != nil {
				c.Blocker, c.Conflict, c.ProposedAction = true, true, CutoverActionBlock
				c.Reason = "invalid_channel_import_complete_config"
			} else {
				hash, hashErr := model.ModelPricingConfigHash(complete)
				if hashErr != nil {
					return nil, hashErr
				}
				c.CompleteConfig, c.ConfigHash, c.HasExactPrice = &complete, hash, true
			}
			if usageUnknown {
				c.UsageUnknown, c.BlocksDestructive = true, true
			} else if n, ok := usageByModel[name]; ok {
				c.UsageCount = &n
			}
			out = append(out, c)
		}
	}
	return out, nil
}

func decodePricingCutoverChannelImportPayload(raw string) ([]PricingCutoverChannelImportModel, error) {
	var envelope PricingCutoverChannelImportPayload
	if err := common.Unmarshal([]byte(raw), &envelope); err == nil && len(envelope.Models) > 0 {
		if envelope.SchemaVersion != 1 {
			return nil, fmt.Errorf("unsupported channel import payload schema")
		}
		return envelope.Models, nil
	}
	// Compatibility for server-side candidates created before the envelope was
	// versioned. The apply request remains schema-v2 and never supplies this body.
	var entries []PricingCutoverChannelImportModel
	if err := common.Unmarshal([]byte(raw), &entries); err == nil && len(entries) > 0 {
		return entries, nil
	}
	var single PricingCutoverChannelImportModel
	if err := common.Unmarshal([]byte(raw), &single); err == nil && strings.TrimSpace(single.ModelName) != "" {
		return []PricingCutoverChannelImportModel{single}, nil
	}
	return nil, fmt.Errorf("invalid channel import payload")
}

func buildPricingCutoverCanonicalAuthorities(candidates []PricingCutoverCandidate) ([]PricingCutoverCanonicalAuthority, error) {
	groups := make(map[string][]PricingCutoverAuthorityProvenance)
	for _, candidate := range candidates {
		if candidate.CompleteConfig == nil || !isPricingCutoverAuthoritySource(candidate.Source) {
			continue
		}
		id, err := PricingCutoverCandidateID(candidate)
		if err != nil {
			return nil, err
		}
		groups[candidate.CanonicalTarget] = append(groups[candidate.CanonicalTarget], PricingCutoverAuthorityProvenance{
			CandidateID: id, Source: candidate.Source, ModelName: candidate.ModelName,
			ConfigHash: candidate.ConfigHash, SourceRecordID: candidate.SourceRecordID,
		})
	}
	canonicals := make([]string, 0, len(groups))
	for canonical := range groups {
		canonicals = append(canonicals, canonical)
	}
	sort.Strings(canonicals)
	out := make([]PricingCutoverCanonicalAuthority, 0, len(canonicals))
	for _, canonical := range canonicals {
		provenance := groups[canonical]
		sort.Slice(provenance, func(i, j int) bool {
			a, b := provenance[i], provenance[j]
			if pricingCutoverAuthorityPriority(a.Source) != pricingCutoverAuthorityPriority(b.Source) {
				return pricingCutoverAuthorityPriority(a.Source) < pricingCutoverAuthorityPriority(b.Source)
			}
			if a.Source != b.Source {
				return a.Source < b.Source
			}
			if a.ModelName != b.ModelName {
				return a.ModelName < b.ModelName
			}
			if a.ConfigHash != b.ConfigHash {
				return a.ConfigHash < b.ConfigHash
			}
			return a.CandidateID < b.CandidateID
		})
		authority := PricingCutoverCanonicalAuthority{CanonicalTarget: canonical, Provenance: provenance}
		materializable := make([]PricingCutoverAuthorityProvenance, 0, len(provenance))
		locals := make([]PricingCutoverAuthorityProvenance, 0)
		officials := make([]PricingCutoverAuthorityProvenance, 0)
		legacyProjections := make([]PricingCutoverAuthorityProvenance, 0)
		for _, item := range provenance {
			if isPricingCutoverOfficialSource(item.Source) {
				officials = append(officials, item)
				continue
			}
			materializable = append(materializable, item)
			if item.Source == CutoverSourceLocalOverride || item.Source == CutoverSourceAliasConflict {
				locals = append(locals, item)
			}
			if isPricingCutoverUnprovenLegacySource(item.Source) {
				legacyProjections = append(legacyProjections, item)
			}
		}
		pool := materializable
		if len(locals) > 0 {
			// Existing complete local authority always beats every projection
			// or import source. Canonical local beats historical alias-local rows.
			pool = locals
			for _, item := range locals {
				if item.ModelName == canonical {
					pool = []PricingCutoverAuthorityProvenance{item}
					break
				}
			}
		} else if len(officials) > 0 && len(legacyProjections) > 0 {
			// Legacy option/metadata rows have no proof of an intentional
			// manual save. Official pricing therefore wins both conflicts and
			// equal-value collapses; legacy rows remain provenance only.
			pool = officials
		}
		if len(pool) == 0 {
			pool = provenance // official-only family: keep official, never materialize.
		}
		configSet := make(map[string]struct{})
		for _, item := range pool {
			configSet[item.ConfigHash] = struct{}{}
		}
		if len(configSet) > 1 && len(locals) == 0 && !(len(officials) > 0 && len(legacyProjections) > 0) {
			authority.Conflict = true
			authority.RequiresExplicitSourceWinner = true
		} else if len(configSet) > 1 {
			authority.Conflict = true
		} else {
			winner := pool[0]
			authority.WinnerCandidateID = winner.CandidateID
			authority.WinnerSource = winner.Source
			authority.WinnerConfigHash = winner.ConfigHash
		}
		payload, err := common.Marshal(struct {
			CanonicalTarget              string                              `json:"canonical_target"`
			WinnerCandidateID            string                              `json:"winner_candidate_id,omitempty"`
			WinnerSource                 string                              `json:"winner_source,omitempty"`
			WinnerConfigHash             string                              `json:"winner_config_hash,omitempty"`
			Provenance                   []PricingCutoverAuthorityProvenance `json:"provenance"`
			RequiresExplicitSourceWinner bool                                `json:"requires_explicit_source_winner"`
			Conflict                     bool                                `json:"conflict"`
		}{authority.CanonicalTarget, authority.WinnerCandidateID, authority.WinnerSource, authority.WinnerConfigHash,
			authority.Provenance, authority.RequiresExplicitSourceWinner, authority.Conflict})
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(payload)
		authority.AuthorityHash = fmt.Sprintf("%x", sum)
		out = append(out, authority)
	}
	return out, nil
}

func isPricingCutoverAuthoritySource(source string) bool {
	switch source {
	case CutoverSourceLocalOverride, CutoverSourceAliasConflict, CutoverSourceTaskPricePatch,
		CutoverSourceChannelImport, CutoverSourceModelsPricingConfig, CutoverSourceLegacyOption,
		CutoverSourceTaskPerCall, CutoverSourceFallbackOnly, CutoverSourceImplicit37_5,
		CutoverSourceOfficialFresh, CutoverSourceOfficialStale:
		return true
	default:
		return false
	}
}

func isPricingCutoverUnprovenLegacySource(source string) bool {
	switch source {
	case CutoverSourceModelsPricingConfig, CutoverSourceLegacyOption:
		return true
	default:
		return false
	}
}

func isPricingCutoverOfficialSource(source string) bool {
	return source == CutoverSourceOfficialFresh || source == CutoverSourceOfficialStale
}

func pricingCutoverAuthorityPriority(source string) int {
	switch source {
	case CutoverSourceLocalOverride, CutoverSourceAliasConflict:
		return 0
	case CutoverSourceTaskPricePatch:
		return 10
	case CutoverSourceChannelImport:
		return 11
	case CutoverSourceModelsPricingConfig:
		return 20
	case CutoverSourceLegacyOption:
		return 30
	case CutoverSourceTaskPerCall:
		return 31
	case CutoverSourceFallbackOnly:
		return 40
	case CutoverSourceImplicit37_5:
		return 50
	case CutoverSourceOfficialFresh, CutoverSourceOfficialStale:
		return 90
	default:
		return 100
	}
}

func inventoryLegacyOptionCandidates(
	canonicalizer *pricingCutoverCanonicalizer,
	revision int64,
	policyHash string,
	abilitySet map[string]struct{},
	usageUnknown bool,
	usageByModel map[string]int64,
) ([]PricingCutoverCandidate, error) {
	configs, err := model.GetLegacyModelPricingConfigs()
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(configs))
	for name := range configs {
		names = append(names, name)
	}
	sort.Strings(names)

	out := make([]PricingCutoverCandidate, 0, len(names))
	for _, name := range names {
		cfg := configs[name]
		canonical := canonicalizer.Resolve(name)
		complete, nerr := model.NormalizeCompleteModelPricingConfig(cfg)
		c := PricingCutoverCandidate{
			Source:                CutoverSourceLegacyOption,
			ModelName:             name,
			CanonicalTarget:       canonical,
			ExpectedOldRevision:   revision,
			ExpectedOldCount:      1,
			TargetPricingRevision: revision,
			Routable:              abilitySetContains(abilitySet, name) || abilitySetContains(abilitySet, canonical),
			ProposedAction:        CutoverActionMaterializeLocal,
			Reason:                "legacy_option_map",
			PolicyHash:            policyHash,
		}
		if nerr != nil {
			c.Blocker = true
			c.ProposedAction = CutoverActionBlock
			c.Reason = "legacy_option_incomplete: " + nerr.Error()
		} else {
			hash, herr := model.ModelPricingConfigHash(complete)
			if herr != nil {
				return nil, herr
			}
			c.CompleteConfig = &complete
			c.ConfigHash = hash
			c.HasExactPrice = true
		}
		if usageUnknown {
			c.UsageUnknown = true
			c.BlocksDestructive = true
		} else if n, ok := usageByModel[name]; ok {
			c.UsageCount = &n
		}
		out = append(out, c)
	}
	return out, nil
}

func inventoryModifierFormulaCandidates(revision int64, policyHash string) ([]PricingCutoverCandidate, error) {
	doc := model.BuildBillingModifierMigrationTemplate()
	// Overlay live tool prices for inventory labels.
	toolPrices := make(map[string]float64, len(doc.ToolPrices))
	for k, v := range doc.ToolPrices {
		toolPrices[k] = v
	}
	for k, v := range operation_setting.GetToolPriceSettingPricesCopy() {
		toolPrices[k] = v
	}

	type formulaRow struct {
		name   string
		reason string
	}
	rows := make([]formulaRow, 0, 64)
	for name := range toolPrices {
		rows = append(rows, formulaRow{name: name, reason: "tool_price"})
	}
	for quality, sizes := range doc.ImageQuality {
		for size := range sizes {
			rows = append(rows, formulaRow{
				name:   fmt.Sprintf("image_quality:%s:%s", quality, size),
				reason: "image_quality_size",
			})
		}
	}
	for name := range doc.GeminiAudio {
		rows = append(rows, formulaRow{name: name, reason: "gemini_audio"})
	}
	for _, formula := range doc.TaskFormulas {
		rows = append(rows, formulaRow{
			name:   formula.Adaptor,
			reason: fmt.Sprintf("task_formula:%s", formula.Source),
		})
	}
	// Explicit hidden sources required by E2 inventory.
	for _, name := range []string{
		"OtherRatios",
		"EstimateBilling",
		"AdjustBillingOnSubmit",
		"GeminiVertex4K",
		"DoubaoVideoInput",
		"SoraLandscape",
	} {
		rows = append(rows, formulaRow{name: name, reason: "hidden_modifier_source"})
	}

	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].reason != rows[j].reason {
			return rows[i].reason < rows[j].reason
		}
		return rows[i].name < rows[j].name
	})

	out := make([]PricingCutoverCandidate, 0, len(rows))
	for _, row := range rows {
		out = append(out, PricingCutoverCandidate{
			Source:                CutoverSourceModifierFormula,
			ModelName:             row.name,
			CanonicalTarget:       row.name,
			PolicyHash:            policyHash,
			ExpectedOldRevision:   revision,
			ExpectedOldCount:      1,
			TargetPricingRevision: revision,
			ProposedAction:        CutoverActionReview,
			Reason:                row.reason,
		})
	}
	return out, nil
}

func inventoryLogUsageByModel(opts PricingCutoverInventoryOptions) (map[string]int64, bool, error) {
	if opts.SkipLogDB || opts.FailLogDB {
		return nil, true, nil
	}
	if model.LOG_DB == nil {
		return nil, true, nil
	}
	if !model.LOG_DB.Migrator().HasTable(&model.Log{}) {
		return nil, true, nil
	}
	type row struct {
		ModelName string
		Cnt       int64
	}
	var rows []row
	// Fail closed on any LOG_DB error: usage unknown, block destructive proposals.
	err := model.LOG_DB.Table("logs").
		Select("model_name as model_name, count(*) as cnt").
		Where("model_name <> ''").
		Group("model_name").
		Scan(&rows).Error
	if err != nil {
		return nil, true, nil
	}
	out := make(map[string]int64, len(rows))
	for _, r := range rows {
		out[strings.TrimSpace(r.ModelName)] = r.Cnt
	}
	return out, false, nil
}

func inventoryUnfinishedTasks(
	canonicalizer *pricingCutoverCanonicalizer,
	revision int64,
	policyHash string,
	usageUnknown bool,
	usageByModel map[string]int64,
) ([]PricingCutoverCandidate, error) {
	if model.DB == nil {
		return nil, nil
	}
	if !model.DB.Migrator().HasTable(&model.Task{}) {
		return nil, nil
	}

	out := make([]PricingCutoverCandidate, 0, 64)
	var lastID int64
	for {
		var tasks []model.Task
		q := model.DB.Where("status NOT IN ?", []string{
			string(model.TaskStatusSuccess),
			string(model.TaskStatusFailure),
			string(model.TaskStatusUnknown),
		}).Order("id ASC").Limit(unfinishedTaskPageSize)
		if lastID > 0 {
			q = q.Where("id > ?", lastID)
		}
		err := q.Find(&tasks).Error
		if err != nil {
			msg := strings.ToLower(err.Error())
			if strings.Contains(msg, "no such table") || strings.Contains(msg, "doesn't exist") {
				return out, nil
			}
			return nil, err
		}
		if len(tasks) == 0 {
			break
		}
		for _, task := range tasks {
			if task.ID > lastID {
				lastID = task.ID
			}
			modelName := strings.TrimSpace(task.Properties.OriginModelName)
			if modelName == "" {
				modelName = strings.TrimSpace(task.Properties.UpstreamModelName)
			}
			if modelName == "" && task.PrivateData.BillingContext != nil {
				modelName = strings.TrimSpace(task.PrivateData.BillingContext.OriginModelName)
			}
			if modelName == "" {
				modelName = fmt.Sprintf("task:%d", task.ID)
			}
			canonical := canonicalizer.Resolve(modelName)
			c := PricingCutoverCandidate{
				Source:                CutoverSourceUnfinishedTask,
				ModelName:             modelName,
				CanonicalTarget:       canonical,
				ExpectedOldRevision:   revision,
				ExpectedOldCount:      1,
				TargetPricingRevision: revision,
				ProposedAction:        CutoverActionDrainTask,
				Reason:                fmt.Sprintf("task_id=%d status=%s platform=%s", task.ID, task.Status, task.Platform),
				PolicyHash:            policyHash,
				Conflict:              true,
			}
			if usageUnknown {
				c.UsageUnknown = true
				c.BlocksDestructive = true
			} else if n, ok := usageByModel[modelName]; ok {
				c.UsageCount = &n
			}

			// Prefer frozen billing context snapshot when present.
			if bc := task.PrivateData.BillingContext; bc != nil {
				if bc.PerCallBilling || bc.ModelPrice > 0 {
					complete, nerr := model.NormalizeCompleteModelPricingConfig(model.ModelPricingConfig{
						Mode:  model.ModelPricingModePerRequest,
						Price: float64Ptr(bc.ModelPrice),
					})
					if nerr != nil {
						c.Blocker = true
						c.ProposedAction = CutoverActionBlock
						c.Reason += ";cannot_normalize_billing_context_price"
					} else {
						hash, herr := model.ModelPricingConfigHash(complete)
						if herr != nil {
							return nil, herr
						}
						c.CompleteConfig = &complete
						c.ConfigHash = hash
						c.HasExactPrice = true
					}
				} else if bc.ModelRatio > 0 {
					complete, nerr := model.NormalizeCompleteModelPricingConfig(model.ModelPricingConfig{
						Mode:  model.ModelPricingModePerToken,
						Ratio: float64Ptr(bc.ModelRatio),
					})
					if nerr != nil {
						c.Blocker = true
						c.ProposedAction = CutoverActionBlock
						c.Reason += ";cannot_normalize_billing_context_ratio"
					} else {
						hash, herr := model.ModelPricingConfigHash(complete)
						if herr != nil {
							return nil, herr
						}
						c.CompleteConfig = &complete
						c.ConfigHash = hash
						c.HasExactPrice = true
					}
				}
			}
			if c.CompleteConfig == nil {
				if complete, hash, ok := derivePerCallCompleteTarget(modelName); ok {
					c.CompleteConfig = &complete
					c.ConfigHash = hash
					c.HasExactPrice = true
				} else if complete, ok := lookupLegacyComplete(modelName); ok {
					hash, herr := model.ModelPricingConfigHash(complete)
					if herr != nil {
						return nil, herr
					}
					c.CompleteConfig = &complete
					c.ConfigHash = hash
					c.HasExactPrice = true
				} else {
					c.Blocker = true
					c.ProposedAction = CutoverActionBlock
					c.Reason += ";cannot_derive_settlement_target"
				}
			}
			out = append(out, c)
		}
		if len(tasks) < unfinishedTaskPageSize {
			break
		}
	}
	return out, nil
}

func abilitySetContains(set map[string]struct{}, name string) bool {
	_, ok := set[name]
	return ok
}

// deriveImplicit37_5CompleteTarget freezes the values used by ModelPriceHelper
// when an unconfigured token model is accepted through the unset-ratio path.
func deriveImplicit37_5CompleteTarget(name string) (model.ModelPricingConfig, string, error) {
	modelRatio, _, _ := ratio_setting.GetModelRatio(name)
	completionRatio := ratio_setting.GetCompletionRatio(name)
	cacheRatio, _ := ratio_setting.GetCacheRatio(name)
	createCacheRatio, _ := ratio_setting.GetCreateCacheRatio(name)
	imageRatio, _ := ratio_setting.GetImageRatio(name)
	audioRatio := ratio_setting.GetAudioRatio(name)
	audioCompletionRatio := ratio_setting.GetAudioCompletionRatio(name)

	complete, err := model.NormalizeCompleteModelPricingConfig(model.ModelPricingConfig{
		Mode:                 model.ModelPricingModePerToken,
		Ratio:                float64Ptr(modelRatio),
		CompletionRatio:      float64Ptr(completionRatio),
		CacheRatio:           float64Ptr(cacheRatio),
		CreateCacheRatio:     float64Ptr(createCacheRatio),
		CreateCache5mRatio:   float64Ptr(createCacheRatio),
		CreateCache1hRatio:   float64Ptr(createCacheRatio * (6.0 / 3.75)),
		ImageRatio:           float64Ptr(imageRatio),
		AudioRatio:           float64Ptr(audioRatio),
		AudioCompletionRatio: float64Ptr(audioCompletionRatio),
	})
	if err != nil {
		return model.ModelPricingConfig{}, "", err
	}
	hash, err := model.ModelPricingConfigHash(complete)
	if err != nil {
		return model.ModelPricingConfig{}, "", err
	}
	return complete, hash, nil
}

func float64Ptr(v float64) *float64 { return &v }

// fingerprintPrimaryDB builds a canonical, credential-free content identity for
// every primary row that can influence cutover authority or routability. Each
// section is sorted before common.Marshal; read/marshal errors fail closed.
func fingerprintPrimaryDB(db *gorm.DB, revision int64) (string, error) {
	if db == nil {
		return "", fmt.Errorf("primary database is not initialized")
	}
	type section struct {
		Name        string `json:"name"`
		Count       int64  `json:"count"`
		ContentHash string `json:"content_hash"`
	}
	type tableSpec struct {
		name string
		row  any
		hash func() (string, error)
	}
	specs := []tableSpec{
		{"model_pricing_overrides", &model.ModelPricingOverride{}, func() (string, error) { return hashOverrideRows(db) }},
		{"official_pricing_snapshots", &model.OfficialPricingSnapshot{}, func() (string, error) { return hashOfficialSnapshotRows(db) }},
		{"official_model_prices", &model.OfficialModelPrice{}, func() (string, error) { return hashOfficialRows(db) }},
		{"abilities", &model.Ability{}, func() (string, error) { return hashAbilityRows(db) }},
		{"models", &model.Model{}, func() (string, error) { return hashModelRows(db) }},
		{"billing_modifier_policies", &model.BillingModifierPolicy{}, func() (string, error) { return hashPolicyRows(db) }},
		{"catalog_model_aliases", &model.CatalogModelAlias{}, func() (string, error) { return hashAliasRows(db) }},
		{"options", &model.Option{}, func() (string, error) { return hashPricingOptionRows(db) }},
		{"tasks", &model.Task{}, func() (string, error) { return hashUnfinishedTaskRows(db) }},
		{"channel_pricing_import_candidates", &model.ChannelPricingImportCandidate{}, func() (string, error) { return hashChannelImportRows(db) }},
	}
	sections := make([]section, 0, len(specs))
	for _, spec := range specs {
		if !db.Migrator().HasTable(spec.row) {
			sections = append(sections, section{Name: spec.name, Count: -1, ContentHash: "missing"})
			continue
		}
		var count int64
		if err := db.Model(spec.row).Count(&count).Error; err != nil {
			return "", fmt.Errorf("fingerprint %s count: %w", spec.name, err)
		}
		contentHash, err := spec.hash()
		if err != nil {
			return "", fmt.Errorf("fingerprint %s content: %w", spec.name, err)
		}
		sections = append(sections, section{Name: spec.name, Count: count, ContentHash: contentHash})
	}
	return hashPricingCutoverContent(struct {
		Dialect         string    `json:"dialect"`
		PricingRevision int64     `json:"pricing_revision"`
		Sections        []section `json:"sections"`
	}{string(common.MainDatabaseType()), revision, sections})
}

func fingerprintLogDB(db *gorm.DB, opts PricingCutoverInventoryOptions) (string, error) {
	if opts.SkipLogDB || opts.FailLogDB {
		return "logdb=usage_unknown", nil
	}
	if db == nil || !db.Migrator().HasTable(&model.Log{}) {
		return "", fmt.Errorf("LOG_DB schema is unavailable")
	}
	type row struct {
		ModelName string `json:"model_name"`
		Count     int64  `json:"count"`
	}
	var rows []row
	if err := db.Table("logs").Select("model_name as model_name, count(*) as count").Group("model_name").Order("model_name ASC").Scan(&rows).Error; err != nil {
		return "", err
	}
	return hashPricingCutoverContent(struct {
		Dialect string `json:"dialect"`
		Rows    []row  `json:"rows"`
	}{string(common.LogDatabaseType()), rows})
}

// fingerprintLogUsageIndex is the dedicated usage-by-model index hash used by
// fenced LOG evidence. It intentionally carries a distinct kind tag so it is
// never a blind copy of the overall LOG fingerprint, even when both scan the
// same model_name counts under one consistent snapshot.
func fingerprintLogUsageIndex(db *gorm.DB) (string, error) {
	if db == nil || !db.Migrator().HasTable(&model.Log{}) {
		return "", fmt.Errorf("LOG_DB schema is unavailable")
	}
	type row struct {
		ModelName string `json:"model_name"`
		Count     int64  `json:"count"`
	}
	var rows []row
	if err := db.Table("logs").Select("model_name as model_name, count(*) as count").Group("model_name").Order("model_name ASC").Scan(&rows).Error; err != nil {
		return "", err
	}
	return hashPricingCutoverContent(struct {
		Kind    string `json:"kind"`
		Dialect string `json:"dialect"`
		Rows    []row  `json:"rows"`
	}{"log_usage_index_v1", string(common.LogDatabaseType()), rows})
}

func hashPricingCutoverContent(value any) (string, error) {
	payload, err := common.Marshal(value)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(payload)
	return fmt.Sprintf("%x", sum), nil
}

func hashOverrideRows(db *gorm.DB) (string, error) {
	var rows []model.ModelPricingOverride
	if err := db.Order("model_name ASC, id ASC").Find(&rows).Error; err != nil {
		return "", err
	}
	type content struct {
		ModelName            string `json:"model_name"`
		PricingConfig        string `json:"pricing_config"`
		ConfigHash           string `json:"config_hash"`
		Origin               string `json:"origin"`
		Actor                string `json:"actor"`
		ChannelID            *int   `json:"channel_id"`
		CandidateHash        string `json:"candidate_hash"`
		Version              int64  `json:"version"`
		ReviewedOfficialHash string `json:"reviewed_official_hash"`
		ReviewedOfficialAt   int64  `json:"reviewed_official_at"`
	}
	out := make([]content, 0, len(rows))
	for _, r := range rows {
		out = append(out, content{r.ModelName, r.PricingConfig, r.ConfigHash, r.Origin, r.Actor, r.ChannelID, r.CandidateHash, r.Version, r.ReviewedOfficialHash, r.ReviewedOfficialAt})
	}
	return hashPricingCutoverContent(out)
}

func hashOfficialSnapshotRows(db *gorm.DB) (string, error) {
	var rows []model.OfficialPricingSnapshot
	if err := db.Order("snapshot_id ASC, id ASC").Find(&rows).Error; err != nil {
		return "", err
	}
	type content struct {
		SnapshotID     string `json:"snapshot_id"`
		Status         string `json:"status"`
		Sources        string `json:"sources"`
		SourceManifest string `json:"source_manifest"`
		CandidateHash  string `json:"candidate_hash"`
		ContentHash    string `json:"content_hash"`
		Lifecycle      string `json:"lifecycle"`
		RunID          string `json:"run_id"`
		EntriesCount   int    `json:"entries_count"`
	}
	out := make([]content, 0, len(rows))
	for _, r := range rows {
		out = append(out, content{r.SnapshotID, r.Status, r.Sources, r.SourceManifest, r.CandidateHash, r.ContentHash, r.Lifecycle, r.RunID, r.EntriesCount})
	}
	return hashPricingCutoverContent(out)
}

func hashOfficialRows(db *gorm.DB) (string, error) {
	var rows []model.OfficialModelPrice
	if err := db.Where("active = ?", true).Order("snapshot_id ASC, model_name ASC, provider ASC, id ASC").Find(&rows).Error; err != nil {
		return "", err
	}
	type content struct {
		SnapshotID                string   `json:"snapshot_id"`
		Provider                  string   `json:"provider"`
		ModelName                 string   `json:"model_name"`
		SourceURL                 string   `json:"source_url"`
		InputUSDPerMTokens        float64  `json:"input_usd_per_m_tokens"`
		OutputUSDPerMTokens       float64  `json:"output_usd_per_m_tokens"`
		CacheReadUSDPerMTokens    *float64 `json:"cache_read_usd_per_m_tokens"`
		CacheWriteUSDPerMTokens   *float64 `json:"cache_write_usd_per_m_tokens"`
		CacheWrite5mUSDPerMTokens *float64 `json:"cache_write_5m_usd_per_m_tokens"`
		CacheWrite1hUSDPerMTokens *float64 `json:"cache_write_1h_usd_per_m_tokens"`
		ModelRatio                float64  `json:"model_ratio"`
		CompletionRatio           float64  `json:"completion_ratio"`
		CacheRatio                *float64 `json:"cache_ratio"`
		CreateCacheRatio          *float64 `json:"create_cache_ratio"`
		CreateCache5mRatio        *float64 `json:"create_cache_5m_ratio"`
		CreateCache1hRatio        *float64 `json:"create_cache_1h_ratio"`
		ContentHash               string   `json:"content_hash"`
		Lifecycle                 string   `json:"lifecycle"`
		Active                    bool     `json:"active"`
		Stale                     bool     `json:"stale"`
		LastConfirmedAt           int64    `json:"last_confirmed_at"`
	}
	out := make([]content, 0, len(rows))
	for _, r := range rows {
		out = append(out, content{r.SnapshotID, r.Provider, r.ModelName, r.SourceURL, r.InputUSDPerMTokens, r.OutputUSDPerMTokens,
			r.CacheReadUSDPerMTokens, r.CacheWriteUSDPerMTokens, r.CacheWrite5mUSDPerMTokens, r.CacheWrite1hUSDPerMTokens,
			r.ModelRatio, r.CompletionRatio, r.CacheRatio, r.CreateCacheRatio, r.CreateCache5mRatio, r.CreateCache1hRatio,
			r.ContentHash, r.Lifecycle, r.Active, r.Stale, r.LastConfirmedAt})
	}
	return hashPricingCutoverContent(out)
}

func buildAbilityFingerprintQuery(db *gorm.DB) *gorm.DB {
	return db.Table("abilities").
		Clauses(clause.Select{Columns: []clause.Column{
			{Table: "abilities", Name: "group", Alias: "group"},
			{Table: "abilities", Name: "model"},
			{Table: "abilities", Name: "channel_id"},
			{Table: "abilities", Name: "enabled"},
			{Table: "abilities", Name: "priority"},
			{Table: "abilities", Name: "weight"},
			{Table: "abilities", Name: "tag"},
			{Table: "channels", Name: "status", Alias: "channel_status"},
		}}).
		Joins("LEFT JOIN channels ON channels.id = abilities.channel_id").
		Order(clause.OrderByColumn{Column: clause.Column{Table: "abilities", Name: "model"}}).
		Order(clause.OrderByColumn{Column: clause.Column{Table: "abilities", Name: "group"}}).
		Order(clause.OrderByColumn{Column: clause.Column{Table: "abilities", Name: "channel_id"}})
}

func hashAbilityRows(db *gorm.DB) (string, error) {
	type content struct {
		Group         string  `json:"group"`
		Model         string  `json:"model"`
		ChannelID     int     `json:"channel_id"`
		Enabled       bool    `json:"enabled"`
		Priority      *int64  `json:"priority"`
		Weight        uint    `json:"weight"`
		Tag           *string `json:"tag"`
		ChannelStatus int     `json:"channel_status"`
		Routable      bool    `json:"routable"`
	}
	var rows []content
	if err := buildAbilityFingerprintQuery(db).Scan(&rows).Error; err != nil {
		return "", err
	}
	for i := range rows {
		rows[i].Routable = rows[i].Enabled && rows[i].ChannelStatus == common.ChannelStatusEnabled
	}
	return hashPricingCutoverContent(rows)
}

func hashModelRows(db *gorm.DB) (string, error) {
	var rows []model.Model
	if err := db.Order("model_name ASC, id ASC").Find(&rows).Error; err != nil {
		return "", err
	}
	type content struct {
		ModelName     string `json:"model_name"`
		PricingConfig string `json:"pricing_config"`
		Status        int    `json:"status"`
		SyncOfficial  int    `json:"sync_official"`
		VendorID      int    `json:"vendor_id"`
		Endpoints     string `json:"endpoints"`
		Tags          string `json:"tags"`
		NameRule      int    `json:"name_rule"`
	}
	out := make([]content, 0, len(rows))
	for _, r := range rows {
		out = append(out, content{r.ModelName, r.PricingConfig, r.Status, r.SyncOfficial, r.VendorID, r.Endpoints, r.Tags, r.NameRule})
	}
	return hashPricingCutoverContent(out)
}

func hashPolicyRows(db *gorm.DB) (string, error) {
	var rows []model.BillingModifierPolicy
	if err := db.Order("policy_key ASC, id ASC").Find(&rows).Error; err != nil {
		return "", err
	}
	type content struct {
		PolicyKey     string `json:"policy_key"`
		SchemaVersion int    `json:"schema_version"`
		PolicyJSON    string `json:"policy_json"`
		PolicyHash    string `json:"policy_hash"`
		Version       int64  `json:"version"`
	}
	out := make([]content, 0, len(rows))
	for _, r := range rows {
		out = append(out, content{r.PolicyKey, r.SchemaVersion, r.PolicyJSON, r.PolicyHash, r.Version})
	}
	return hashPricingCutoverContent(out)
}

func hashAliasRows(db *gorm.DB) (string, error) {
	var rows []model.CatalogModelAlias
	if err := db.Order("snapshot_id ASC, normalized_expression ASC, match_kind ASC, precedence DESC, id ASC").Find(&rows).Error; err != nil {
		return "", err
	}
	type content struct {
		Generation string `json:"generation"`
		Alias      string `json:"alias"`
		MatchKind  string `json:"match_kind"`
		Canonical  string `json:"canonical"`
		Provider   string `json:"provider"`
		Source     string `json:"source"`
		Evidence   string `json:"evidence"`
		Precedence int    `json:"precedence"`
		Lifecycle  string `json:"lifecycle"`
	}
	out := make([]content, 0, len(rows))
	for _, r := range rows {
		out = append(out, content{r.SnapshotID, r.NormalizedExpression, r.MatchKind, r.CanonicalModelID, r.Provider, r.Source, r.Evidence, r.Precedence, r.Lifecycle})
	}
	return hashPricingCutoverContent(out)
}

func hashPricingOptionRows(db *gorm.DB) (string, error) {
	keys := append([]string(nil), ratio_setting.CutoverPricingOptionKeys...)
	sort.Strings(keys)
	var rows []model.Option
	if err := db.Where("key IN ?", keys).Find(&rows).Error; err != nil {
		return "", err
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Key < rows[j].Key })
	// Value is the exact allowlisted raw content. It is only fed into the outer
	// SHA-256 and is never emitted by the fingerprint API.
	return hashPricingCutoverContent(rows)
}

func hashUnfinishedTaskRows(db *gorm.DB) (string, error) {
	var rows []model.Task
	if err := db.Where("status NOT IN ?", []string{string(model.TaskStatusSuccess), string(model.TaskStatusFailure), string(model.TaskStatusUnknown)}).Order("id ASC").Find(&rows).Error; err != nil {
		return "", err
	}
	type content struct {
		ID          int64                 `json:"id"`
		TaskID      string                `json:"task_id"`
		Platform    constant.TaskPlatform `json:"platform"`
		Status      model.TaskStatus      `json:"status"`
		Properties  model.Properties      `json:"properties"`
		PrivateData model.TaskPrivateData `json:"private_data"`
	}
	out := make([]content, 0, len(rows))
	for _, r := range rows {
		out = append(out, content{r.ID, r.TaskID, r.Platform, r.Status, r.Properties, r.PrivateData})
	}
	return hashPricingCutoverContent(out)
}

func hashChannelImportRows(db *gorm.DB) (string, error) {
	var rows []model.ChannelPricingImportCandidate
	if err := db.Order("candidate_id ASC, id ASC").Find(&rows).Error; err != nil {
		return "", err
	}
	type content struct {
		CandidateID           string `json:"candidate_id"`
		ChannelID             int    `json:"channel_id"`
		CandidateHash         string `json:"candidate_hash"`
		PayloadJSON           string `json:"payload_json"`
		ObservedAuthorityJSON string `json:"observed_authority_json"`
		FetchedAt             int64  `json:"fetched_at"`
		ExpiresAt             int64  `json:"expires_at"`
	}
	out := make([]content, 0, len(rows))
	for _, r := range rows {
		out = append(out, content{r.CandidateID, r.ChannelID, r.CandidateHash, r.PayloadJSON, r.ObservedAuthorityJSON, r.FetchedAt, r.ExpiresAt})
	}
	return hashPricingCutoverContent(out)
}

func hashPricingCutoverManifest(manifest *PricingCutoverManifest) (string, error) {
	// Hash content without ManifestHash itself for stability.
	clone := *manifest
	clone.ManifestHash = ""
	payload, err := marshalStableJSON(&clone)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(payload)
	return fmt.Sprintf("%x", sum), nil
}

func marshalStableJSON(v any) ([]byte, error) {
	return common.Marshal(v)
}

func writePricingCutoverCSV(path string, manifest *PricingCutoverManifest) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	w := csv.NewWriter(f)
	header := []string{
		"source", "model_name", "canonical_target", "config_hash", "policy_hash",
		"reason", "expected_old_revision", "expected_old_count", "target_pricing_revision",
		"conflict", "blocker", "proposed_action", "routable", "has_exact_price",
		"usage_unknown", "blocks_destructive",
	}
	if err := w.Write(header); err != nil {
		return err
	}
	for _, c := range manifest.Candidates {
		row := []string{
			c.Source,
			c.ModelName,
			c.CanonicalTarget,
			c.ConfigHash,
			c.PolicyHash,
			c.Reason,
			fmt.Sprintf("%d", c.ExpectedOldRevision),
			fmt.Sprintf("%d", c.ExpectedOldCount),
			fmt.Sprintf("%d", c.TargetPricingRevision),
			fmt.Sprintf("%t", c.Conflict),
			fmt.Sprintf("%t", c.Blocker),
			c.ProposedAction,
			fmt.Sprintf("%t", c.Routable),
			fmt.Sprintf("%t", c.HasExactPrice),
			fmt.Sprintf("%t", c.UsageUnknown),
			fmt.Sprintf("%t", c.BlocksDestructive),
		}
		if err := w.Write(row); err != nil {
			return err
		}
	}
	w.Flush()
	return w.Error()
}
