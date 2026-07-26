package service

import (
	"crypto/sha256"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"gorm.io/gorm"
)

const (
	PricingCutoverManifestSchemaV1 = 1

	// Candidate sources (stable strings for deterministic inventory).
	CutoverSourceLocalOverride       = "local_override"
	CutoverSourceModelsPricingConfig = "models.pricing_config"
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

// PricingCutoverCandidate is one inventory row for the cutover manifest.
type PricingCutoverCandidate struct {
	Source                string                    `json:"source"`
	ModelName             string                    `json:"model_name"`
	CanonicalTarget       string                    `json:"canonical_target"`
	CompleteConfig        *model.ModelPricingConfig `json:"complete_config,omitempty"`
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

// PricingCutoverManifest is a pure-read, deterministic cutover inventory.
// Generation never writes primary or LOG_DB rows.
type PricingCutoverManifest struct {
	SchemaVersion         int                       `json:"schema_version"`
	ManifestHash          string                    `json:"manifest_hash"`
	SourceDBFingerprint   string                    `json:"source_db_fingerprint"`
	LogDBFingerprint      string                    `json:"log_db_fingerprint"`
	PricingRevision       int64                     `json:"pricing_revision"`
	OfficialSnapshotID    string                    `json:"official_snapshot_id,omitempty"`
	ModifierPolicyHash    string                    `json:"modifier_policy_hash,omitempty"`
	ModifierPolicyVersion int64                     `json:"modifier_policy_version,omitempty"`
	Counts                PricingCutoverCounts      `json:"counts"`
	UsageUnknown          bool                      `json:"usage_unknown"`
	BlocksDestructive     bool                      `json:"blocks_destructive"`
	Candidates            []PricingCutoverCandidate `json:"candidates"`
	Blockers              []PricingCutoverCandidate `json:"blockers"`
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
	UnfinishedTasks      int `json:"unfinished_tasks"`
}

// PricingCutoverInventoryOptions controls LOG_DB access for tests.
type PricingCutoverInventoryOptions struct {
	// SkipLogDB forces usage_unknown without querying LOG_DB.
	SkipLogDB bool
	// FailLogDB injects LOG_DB failure (tests fail-closed path).
	FailLogDB bool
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

	policyHash, policyVersion, policyMissing, err := loadLiveModifierPolicyAuthority()
	if err != nil {
		return nil, err
	}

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
		canonical, cerr := model.ResolveCanonicalModelID(item.ModelName)
		if cerr != nil {
			return nil, cerr
		}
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
		canonical, cerr := model.ResolveCanonicalModelID(m.ModelName)
		if cerr != nil {
			return nil, cerr
		}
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
		canonical, cerr := model.ResolveCanonicalModelID(name)
		if cerr != nil {
			return nil, cerr
		}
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
		c := PricingCutoverCandidate{
			Source:                CutoverSourceImplicit37_5,
			ModelName:             name,
			CanonicalTarget:       canonical,
			ExpectedOldRevision:   revision,
			ExpectedOldCount:      0,
			TargetPricingRevision: revision,
			Routable:              true,
			HasExactPrice:         false,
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
		canonical, cerr := model.ResolveCanonicalModelID(name)
		if cerr != nil {
			return nil, cerr
		}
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
	legacyCandidates, err := inventoryLegacyOptionCandidates(revision, policyHash, abilitySet, usageUnknown, usageByModel)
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
		canonical, cerr := model.ResolveCanonicalModelID(name)
		if cerr != nil {
			return nil, cerr
		}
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

	// 6) Live ModelPrice map (operator options + defaults), not compile-time defaults only.
	for name, price := range ratio_setting.GetModelPriceCopy() {
		canonical, cerr := model.ResolveCanonicalModelID(name)
		if cerr != nil {
			return nil, cerr
		}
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
	} else {
		candidates = append(candidates, PricingCutoverCandidate{
			Source:                CutoverSourceModifierPolicy,
			ModelName:             model.BillingModifierPolicyKeyDefault,
			CanonicalTarget:       model.BillingModifierPolicyKeyDefault,
			PolicyHash:            policyHash,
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
	unfinished, err := inventoryUnfinishedTasks(revision, policyHash, usageUnknown, usageByModel)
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
		case CutoverSourceUnfinishedTask:
			counts.UnfinishedTasks++
		case CutoverSourceUnclassified:
			counts.UnclassifiedRoutable++
		}
	}
	counts.Routable = len(abilitySet)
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
		ModifierPolicyHash:    policyHash,
		ModifierPolicyVersion: policyVersion,
		Counts:                counts,
		UsageUnknown:          usageUnknown,
		BlocksDestructive:     blocksDestructive,
		Candidates:            candidates,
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

func loadLiveModifierPolicyAuthority() (hash string, version int64, missing bool, err error) {
	if model.DB == nil {
		return "", 0, true, fmt.Errorf("database is not initialized")
	}
	if !model.DB.Migrator().HasTable(&model.BillingModifierPolicy{}) {
		return "", 0, true, nil
	}
	var policy model.BillingModifierPolicy
	err = model.DB.Where("policy_key = ?", model.BillingModifierPolicyKeyDefault).First(&policy).Error
	if err == gorm.ErrRecordNotFound {
		// Proposed template hash for inventory only; never write.
		h, herr := model.BillingModifierPolicyHash(model.BuildBillingModifierMigrationTemplate())
		if herr != nil {
			return "", 0, true, herr
		}
		return h, 0, true, nil
	}
	if err != nil {
		return "", 0, false, err
	}
	hash = strings.TrimSpace(policy.PolicyHash)
	if hash == "" && strings.TrimSpace(policy.PolicyJSON) != "" {
		// Fall back to hashing stored JSON body when hash column empty.
		sum := sha256.Sum256([]byte(policy.PolicyJSON))
		hash = fmt.Sprintf("%x", sum)
	}
	return hash, policy.Version, false, nil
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

func inventoryLegacyOptionCandidates(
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
		canonical, cerr := model.ResolveCanonicalModelID(name)
		if cerr != nil {
			return nil, cerr
		}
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
			canonical, cerr := model.ResolveCanonicalModelID(modelName)
			if cerr != nil {
				// Task may reference unknown free-form names; keep self-canonical.
				canonical = modelName
			}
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

func float64Ptr(v float64) *float64 { return &v }

// fingerprintPrimaryDB builds a credential-free content identity for the source DB.
// It binds dialect + relevant table names/counts + sorted row content hashes + revision.
func fingerprintPrimaryDB(db *gorm.DB, revision int64) (string, error) {
	if db == nil {
		return "nil", nil
	}
	parts := []string{
		"dialect=" + string(common.MainDatabaseType()),
		fmt.Sprintf("pricing_revision=%d", revision),
	}
	type tableSpec struct {
		name  string
		model any
		hash  func() (string, error)
	}
	specs := []tableSpec{
		{name: "model_pricing_overrides", model: &model.ModelPricingOverride{}, hash: func() (string, error) { return hashOverrideRows(db) }},
		{name: "official_model_prices", model: &model.OfficialModelPrice{}, hash: func() (string, error) { return hashOfficialRows(db) }},
		{name: "abilities", model: &model.Ability{}, hash: func() (string, error) { return hashAbilityRows(db) }},
		{name: "models", model: &model.Model{}, hash: func() (string, error) { return hashModelRows(db) }},
		{name: "billing_modifier_policies", model: &model.BillingModifierPolicy{}, hash: func() (string, error) { return hashPolicyRows(db) }},
		{name: "catalog_model_aliases", model: &model.CatalogModelAlias{}, hash: func() (string, error) { return hashAliasRows(db) }},
		{name: "options", model: &model.Option{}, hash: func() (string, error) { return hashPricingOptionRows(db) }},
		{name: "tasks", model: &model.Task{}, hash: func() (string, error) { return hashUnfinishedTaskRows(db) }},
	}
	for _, spec := range specs {
		if !db.Migrator().HasTable(spec.model) {
			parts = append(parts, spec.name+"=missing")
			continue
		}
		var count int64
		if err := db.Model(spec.model).Count(&count).Error; err != nil {
			return "", err
		}
		contentHash, err := spec.hash()
		if err != nil {
			return "", err
		}
		parts = append(parts, fmt.Sprintf("%s count=%d hash=%s", spec.name, count, contentHash))
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return fmt.Sprintf("%x", sum), nil
}

func fingerprintLogDB(db *gorm.DB, opts PricingCutoverInventoryOptions) (string, error) {
	if opts.SkipLogDB || opts.FailLogDB {
		return "logdb=usage_unknown", nil
	}
	if db == nil {
		return "logdb=nil", nil
	}
	parts := []string{"dialect=" + string(common.LogDatabaseType())}
	if !db.Migrator().HasTable(&model.Log{}) {
		parts = append(parts, "logs=missing")
	} else {
		var count int64
		if err := db.Model(&model.Log{}).Count(&count).Error; err != nil {
			// Fail closed: fingerprint still forms but marks unknown.
			parts = append(parts, "logs=error")
		} else {
			type row struct {
				ModelName string
				Cnt       int64
			}
			var rows []row
			if err := db.Table("logs").
				Select("model_name as model_name, count(*) as cnt").
				Group("model_name").
				Order("model_name ASC").
				Scan(&rows).Error; err != nil {
				parts = append(parts, fmt.Sprintf("logs count=%d hash=error", count))
			} else {
				lines := make([]string, 0, len(rows))
				for _, r := range rows {
					lines = append(lines, fmt.Sprintf("%s=%d", strings.TrimSpace(r.ModelName), r.Cnt))
				}
				sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
				parts = append(parts, fmt.Sprintf("logs count=%d hash=%x", count, sum))
			}
		}
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return fmt.Sprintf("%x", sum), nil
}

func hashOverrideRows(db *gorm.DB) (string, error) {
	var rows []model.ModelPricingOverride
	if err := db.Order("model_name ASC, id ASC").Find(&rows).Error; err != nil {
		return "", err
	}
	lines := make([]string, 0, len(rows))
	for _, r := range rows {
		lines = append(lines, fmt.Sprintf("%s|%s|%s|%d", r.ModelName, r.ConfigHash, r.Origin, r.Version))
	}
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return fmt.Sprintf("%x", sum), nil
}

func hashOfficialRows(db *gorm.DB) (string, error) {
	var rows []model.OfficialModelPrice
	if err := db.Where("active = ?", true).Order("model_name ASC, id ASC").Find(&rows).Error; err != nil {
		return "", err
	}
	lines := make([]string, 0, len(rows))
	for _, r := range rows {
		lines = append(lines, fmt.Sprintf("%s|%s|%v|%v|%s|%t", r.ModelName, r.Provider, r.ModelRatio, r.CompletionRatio, r.Lifecycle, r.Stale))
	}
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return fmt.Sprintf("%x", sum), nil
}

func hashAbilityRows(db *gorm.DB) (string, error) {
	var rows []model.Ability
	if err := db.Where("enabled = ?", true).Order("model ASC, `group` ASC, channel_id ASC").Find(&rows).Error; err != nil {
		// SQLite may not like backticks the same way; retry without.
		if err2 := db.Where("enabled = ?", true).Order("model ASC, channel_id ASC").Find(&rows).Error; err2 != nil {
			return "", err2
		}
	}
	lines := make([]string, 0, len(rows))
	for _, r := range rows {
		lines = append(lines, fmt.Sprintf("%s|%s|%d", r.Model, r.Group, r.ChannelId))
	}
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return fmt.Sprintf("%x", sum), nil
}

func hashModelRows(db *gorm.DB) (string, error) {
	var rows []model.Model
	if err := db.Select("model_name, pricing_config, status").Order("model_name ASC").Find(&rows).Error; err != nil {
		return "", err
	}
	lines := make([]string, 0, len(rows))
	for _, r := range rows {
		lines = append(lines, fmt.Sprintf("%s|%s|%d", r.ModelName, strings.TrimSpace(r.PricingConfig), r.Status))
	}
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return fmt.Sprintf("%x", sum), nil
}

func hashPolicyRows(db *gorm.DB) (string, error) {
	var rows []model.BillingModifierPolicy
	if err := db.Order("policy_key ASC").Find(&rows).Error; err != nil {
		return "", err
	}
	lines := make([]string, 0, len(rows))
	for _, r := range rows {
		lines = append(lines, fmt.Sprintf("%s|%s|%d", r.PolicyKey, r.PolicyHash, r.Version))
	}
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return fmt.Sprintf("%x", sum), nil
}

func hashAliasRows(db *gorm.DB) (string, error) {
	var rows []model.CatalogModelAlias
	if err := db.Order("snapshot_id ASC, normalized_expression ASC, id ASC").Find(&rows).Error; err != nil {
		return "", err
	}
	lines := make([]string, 0, len(rows))
	for _, r := range rows {
		lines = append(lines, fmt.Sprintf("%s|%s|%s|%s", r.SnapshotID, r.NormalizedExpression, r.MatchKind, r.CanonicalModelID))
	}
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return fmt.Sprintf("%x", sum), nil
}

func hashPricingOptionRows(db *gorm.DB) (string, error) {
	// Same allowlist as LoadOptionAuthorityReadOnly / legacy pricing loaders.
	// Fingerprint hashes raw option rows for all relevant keys without requiring
	// them to be applied into process globals.
	keys := append([]string(nil), ratio_setting.CutoverPricingOptionKeys...)
	var rows []model.Option
	if err := db.Where("key IN ?", keys).Order("`key` ASC").Find(&rows).Error; err != nil {
		if err2 := db.Where("key IN ?", keys).Find(&rows).Error; err2 != nil {
			return "", err2
		}
		sort.Slice(rows, func(i, j int) bool { return rows[i].Key < rows[j].Key })
	}
	lines := make([]string, 0, len(rows))
	for _, r := range rows {
		// Hash option values without embedding credentials (these are pricing maps only).
		sum := sha256.Sum256([]byte(r.Value))
		lines = append(lines, fmt.Sprintf("%s=%x", r.Key, sum))
	}
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return fmt.Sprintf("%x", sum), nil
}

func hashUnfinishedTaskRows(db *gorm.DB) (string, error) {
	var rows []model.Task
	if err := db.Where("status NOT IN ?", []string{
		string(model.TaskStatusSuccess),
		string(model.TaskStatusFailure),
		string(model.TaskStatusUnknown),
	}).Order("id ASC").Find(&rows).Error; err != nil {
		return "", err
	}
	lines := make([]string, 0, len(rows))
	for _, r := range rows {
		modelName := strings.TrimSpace(r.Properties.OriginModelName)
		if modelName == "" {
			modelName = strings.TrimSpace(r.Properties.UpstreamModelName)
		}
		lines = append(lines, fmt.Sprintf("%d|%s|%s|%s", r.ID, r.Status, r.Platform, modelName))
	}
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return fmt.Sprintf("%x", sum), nil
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
	// json.Marshal is deterministic for our sorted maps/slices when keys are fixed.
	payload, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return payload, nil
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
