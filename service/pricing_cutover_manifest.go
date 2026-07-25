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

	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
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
	CutoverSourceOfficialStale       = "official_stale"
	CutoverSourceModifierPolicy      = "billing_modifier_policy"
	CutoverSourceUnfinishedTask      = "unfinished_task_settlement"
	CutoverSourceInvalidConfig       = "invalid_config"

	CutoverActionMaterializeLocal = "materialize_local_complete"
	CutoverActionCollapseAlias    = "collapse_alias_to_canonical"
	CutoverActionResolveConflict  = "resolve_conflict"
	CutoverActionDrainTask        = "drain_or_backfill_task"
	CutoverActionBlock            = "block"
	CutoverActionKeepOfficial     = "keep_official"
	CutoverActionReview           = "review"
)

// PricingCutoverCandidate is one inventory row for the cutover manifest.
type PricingCutoverCandidate struct {
	Source               string                   `json:"source"`
	ModelName            string                   `json:"model_name"`
	CanonicalTarget      string                   `json:"canonical_target"`
	CompleteConfig       *model.ModelPricingConfig `json:"complete_config,omitempty"`
	ConfigHash           string                   `json:"config_hash,omitempty"`
	PolicyHash           string                   `json:"policy_hash,omitempty"`
	Reason               string                   `json:"reason"`
	ExpectedOldRevision  int64                    `json:"expected_old_revision"`
	ExpectedOldCount     int                      `json:"expected_old_count"`
	Conflict             bool                     `json:"conflict"`
	Blocker              bool                     `json:"blocker"`
	ProposedAction       string                   `json:"proposed_action"`
	OfficialStale        bool                     `json:"official_stale,omitempty"`
	Routable             bool                     `json:"routable"`
	HasExactPrice        bool                     `json:"has_exact_price"`
	UsageCount           *int64                   `json:"usage_count,omitempty"`
	UsageUnknown         bool                     `json:"usage_unknown,omitempty"`
	BlocksDestructive    bool                     `json:"blocks_destructive,omitempty"`
}

// PricingCutoverManifest is a pure-read, deterministic cutover inventory.
// Generation never writes primary or LOG_DB rows.
type PricingCutoverManifest struct {
	SchemaVersion        int                       `json:"schema_version"`
	ManifestHash         string                    `json:"manifest_hash"`
	SourceDBFingerprint  string                    `json:"source_db_fingerprint"`
	LogDBFingerprint     string                    `json:"log_db_fingerprint"`
	PricingRevision      int64                     `json:"pricing_revision"`
	OfficialSnapshotID   string                    `json:"official_snapshot_id,omitempty"`
	ModifierPolicyHash   string                    `json:"modifier_policy_hash,omitempty"`
	Counts               PricingCutoverCounts      `json:"counts"`
	UsageUnknown         bool                      `json:"usage_unknown"`
	BlocksDestructive    bool                      `json:"blocks_destructive"`
	Candidates           []PricingCutoverCandidate `json:"candidates"`
	Blockers             []PricingCutoverCandidate `json:"blockers"`
}

// PricingCutoverCounts summarizes inventory classes.
type PricingCutoverCounts struct {
	Candidates           int `json:"candidates"`
	Blockers             int `json:"blockers"`
	Routable             int `json:"routable"`
	ExactUnpriced        int `json:"exact_unpriced"`
	LocalOverrides       int `json:"local_overrides"`
	AliasConflicts       int `json:"alias_conflicts"`
	FallbackOnlyRoutable int `json:"fallback_only_routable"`
	Implicit37_5         int `json:"implicit_37_5"`
	TaskPricePatch       int `json:"task_price_patch"`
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
// deterministic manifest. It performs zero writes.
func GeneratePricingCutoverManifest(opts PricingCutoverInventoryOptions) (*PricingCutoverManifest, error) {
	revision, err := model.GetPricingRuntimeRevision()
	if err != nil {
		return nil, err
	}
	snapshotID, err := model.GetActiveOfficialPricingSnapshotID()
	if err != nil {
		return nil, err
	}

	overrides, err := model.GetAllModelPricingOverrides()
	if err != nil {
		return nil, err
	}
	officialRows, err := model.GetActiveOfficialPricingRows()
	if err != nil {
		return nil, err
	}
	registryNames, err := model.ListModelNames()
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
	registrySet := make(map[string]struct{}, len(registryNames))
	for _, name := range registryNames {
		registrySet[name] = struct{}{}
	}

	// Routable = enabled ability (channel membership may be richer later).
	routable := make([]string, 0, len(abilityNames))
	for _, name := range abilityNames {
		routable = append(routable, name)
	}
	sort.Strings(routable)

	policyDoc := model.BuildBillingModifierMigrationTemplate()
	policyHash, err := model.BillingModifierPolicyHash(policyDoc)
	if err != nil {
		return nil, err
	}

	usageByModel, usageUnknown, err := inventoryLogUsageByModel(opts)
	if err != nil {
		return nil, err
	}
	blocksDestructive := usageUnknown

	candidates := make([]PricingCutoverCandidate, 0, 128)

	// 1) Current local overrides (including alias-specific keys).
	for _, item := range overrides {
		canonical, cerr := model.ResolveCanonicalModelID(item.ModelName)
		if cerr != nil {
			return nil, cerr
		}
		cfg, valid, perr := model.ParseModelPricingConfig(item.PricingConfig)
		c := PricingCutoverCandidate{
			Source:              CutoverSourceLocalOverride,
			ModelName:           item.ModelName,
			CanonicalTarget:     canonical,
			ExpectedOldRevision: revision,
			ExpectedOldCount:    1,
			Routable:            abilitySetContains(abilitySet, item.ModelName) || abilitySetContains(abilitySet, canonical),
			ProposedAction:      CutoverActionMaterializeLocal,
			Reason:              fmt.Sprintf("origin=%s", item.Origin),
			PolicyHash:          policyHash,
		}
		if usageUnknown {
			c.UsageUnknown = true
			c.BlocksDestructive = true
		} else if n, ok := usageByModel[item.ModelName]; ok {
			c.UsageCount = &n
		}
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
				// Equal alias collapse vs unequal is resolved later against family.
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
			Source:              CutoverSourceModelsPricingConfig,
			ModelName:           m.ModelName,
			CanonicalTarget:     canonical,
			ExpectedOldRevision: revision,
			ExpectedOldCount:    1,
			Routable:            abilitySetContains(abilitySet, m.ModelName),
			ProposedAction:      CutoverActionMaterializeLocal,
			Reason:              "registry_pricing_config_projection_not_authority",
			PolicyHash:          policyHash,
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
		if usageUnknown {
			c.UsageUnknown = true
			c.BlocksDestructive = true
		}
		candidates = append(candidates, c)
	}

	// 3) Legacy option / fallback maps for routable models without exact local/official.
	for _, name := range routable {
		canonical, cerr := model.ResolveCanonicalModelID(name)
		if cerr != nil {
			return nil, cerr
		}
		_, hasLocal := overrideByName[name]
		if !hasLocal {
			_, hasLocal = overrideByName[canonical]
		}
		_, hasOfficial := officialByName[name]
		if !hasOfficial {
			_, hasOfficial = officialByName[canonical]
		}
		if hasLocal || hasOfficial {
			// Still record official stale for visibility.
			if row, ok := officialByName[canonical]; ok && row.Stale {
				candidates = append(candidates, PricingCutoverCandidate{
					Source:              CutoverSourceOfficialStale,
					ModelName:           name,
					CanonicalTarget:     canonical,
					ExpectedOldRevision: revision,
					ExpectedOldCount:    1,
					Routable:            true,
					HasExactPrice:       true,
					OfficialStale:       true,
					ProposedAction:      CutoverActionKeepOfficial,
					Reason:              "official_stale_still_authoritative_until_cutover",
					PolicyHash:          policyHash,
				})
			}
			continue
		}

		if cfg, ok := fallbackConfigs[name]; ok {
			complete, nerr := model.NormalizeCompleteModelPricingConfig(cfg)
			c := PricingCutoverCandidate{
				Source:              CutoverSourceFallbackOnly,
				ModelName:           name,
				CanonicalTarget:     canonical,
				ExpectedOldRevision: revision,
				ExpectedOldCount:    1,
				Routable:            true,
				ProposedAction:      CutoverActionMaterializeLocal,
				Reason:              "fallback_only_routable",
				PolicyHash:          policyHash,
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
			if usageUnknown {
				c.UsageUnknown = true
				c.BlocksDestructive = true
			}
			candidates = append(candidates, c)
			continue
		}

		// Implicit 37.5 / unset path for token models with no configured price.
		// SelfUseMode + AcceptUnsetRatioModel remain product flags; inventory them.
		c := PricingCutoverCandidate{
			Source:              CutoverSourceImplicit37_5,
			ModelName:           name,
			CanonicalTarget:     canonical,
			ExpectedOldRevision: revision,
			ExpectedOldCount:    0,
			Routable:            true,
			HasExactPrice:       false,
			ProposedAction:      CutoverActionMaterializeLocal,
			Reason:              "no_exact_official_local_or_fallback;_would_hit_implicit_or_unpriced",
			PolicyHash:          policyHash,
			Conflict:            true,
		}
		if usageUnknown {
			c.UsageUnknown = true
			c.BlocksDestructive = true
		}
		candidates = append(candidates, c)
	}

	// 4) TASK_PRICE_PATCH and default per-call/task prices.
	for _, name := range constant.TaskPricePatches {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		canonical, cerr := model.ResolveCanonicalModelID(name)
		if cerr != nil {
			return nil, cerr
		}
		candidates = append(candidates, PricingCutoverCandidate{
			Source:              CutoverSourceTaskPricePatch,
			ModelName:           name,
			CanonicalTarget:     canonical,
			ExpectedOldRevision: revision,
			ExpectedOldCount:    1,
			Routable:            abilitySetContains(abilitySet, name),
			ProposedAction:      CutoverActionMaterializeLocal,
			Reason:              "TASK_PRICE_PATCH",
			PolicyHash:          policyHash,
			BlocksDestructive:   usageUnknown,
			UsageUnknown:        usageUnknown,
		})
	}
	for name, price := range ratio_setting.GetDefaultModelPriceMap() {
		canonical, cerr := model.ResolveCanonicalModelID(name)
		if cerr != nil {
			return nil, cerr
		}
		complete, nerr := model.NormalizeCompleteModelPricingConfig(model.ModelPricingConfig{
			Mode:  model.ModelPricingModePerRequest,
			Price: float64Ptr(price),
		})
		c := PricingCutoverCandidate{
			Source:              CutoverSourceTaskPerCall,
			ModelName:           name,
			CanonicalTarget:     canonical,
			ExpectedOldRevision: revision,
			ExpectedOldCount:    1,
			Routable:            abilitySetContains(abilitySet, name),
			ProposedAction:      CutoverActionReview,
			Reason:              "default_model_price_map",
			PolicyHash:          policyHash,
		}
		if nerr == nil {
			hash, _ := model.ModelPricingConfigHash(complete)
			c.CompleteConfig = &complete
			c.ConfigHash = hash
			c.HasExactPrice = true
		}
		candidates = append(candidates, c)
	}

	// 5) Modifier policy inventory (single document).
	candidates = append(candidates, PricingCutoverCandidate{
		Source:              CutoverSourceModifierPolicy,
		ModelName:           model.BillingModifierPolicyKeyDefault,
		CanonicalTarget:     model.BillingModifierPolicyKeyDefault,
		PolicyHash:          policyHash,
		ExpectedOldRevision: revision,
		ExpectedOldCount:    1,
		ProposedAction:      CutoverActionMaterializeLocal,
		Reason:              "tool_image_audio_task_formula_migration_template",
	})

	// 6) Unfinished task/video settlement rows (primary DB only; no write).
	unfinished, err := inventoryUnfinishedTasks()
	if err != nil {
		return nil, err
	}
	for _, task := range unfinished {
		candidates = append(candidates, task)
	}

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

	// Count classes.
	counts := PricingCutoverCounts{Candidates: len(candidates)}
	blockers := make([]PricingCutoverCandidate, 0)
	routableSeen := make(map[string]struct{})
	exactUnpricedSeen := make(map[string]struct{})
	for _, c := range candidates {
		if c.Blocker {
			counts.Blockers++
			blockers = append(blockers, c)
		}
		if c.Routable {
			routableSeen[c.ModelName] = struct{}{}
			if !c.HasExactPrice && (c.Source == CutoverSourceImplicit37_5 || c.Source == CutoverSourceFallbackOnly) {
				// exact-unpriced: routable without exact official/manual price
				if c.Source == CutoverSourceImplicit37_5 {
					exactUnpricedSeen[c.ModelName] = struct{}{}
				}
			}
			if c.Source == CutoverSourceImplicit37_5 {
				exactUnpricedSeen[c.ModelName] = struct{}{}
			}
		}
		switch c.Source {
		case CutoverSourceLocalOverride:
			counts.LocalOverrides++
		case CutoverSourceAliasConflict:
			counts.AliasConflicts++
		case CutoverSourceFallbackOnly:
			counts.FallbackOnlyRoutable++
		case CutoverSourceImplicit37_5:
			counts.Implicit37_5++
		case CutoverSourceTaskPricePatch:
			counts.TaskPricePatch++
		case CutoverSourceModelsPricingConfig:
			counts.ModelsPricingConfig++
		case CutoverSourceUnfinishedTask:
			counts.UnfinishedTasks++
		}
	}
	// Prefer ability-based routable count for fixture acceptance.
	counts.Routable = len(abilitySet)
	counts.ExactUnpriced = len(exactUnpricedSeen)
	// If ability set empty, fall back to candidate-derived.
	if counts.Routable == 0 {
		counts.Routable = len(routableSeen)
	}

	manifest := &PricingCutoverManifest{
		SchemaVersion:       PricingCutoverManifestSchemaV1,
		SourceDBFingerprint: fingerprintDB(model.DB),
		LogDBFingerprint:    fingerprintDB(model.LOG_DB),
		PricingRevision:     revision,
		OfficialSnapshotID:  snapshotID,
		ModifierPolicyHash:  policyHash,
		Counts:              counts,
		UsageUnknown:        usageUnknown,
		BlocksDestructive:   blocksDestructive,
		Candidates:          candidates,
		Blockers:            blockers,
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

func inventoryLogUsageByModel(opts PricingCutoverInventoryOptions) (map[string]int64, bool, error) {
	if opts.SkipLogDB || opts.FailLogDB {
		return nil, true, nil
	}
	if model.LOG_DB == nil {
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

func inventoryUnfinishedTasks() ([]PricingCutoverCandidate, error) {
	if model.DB == nil {
		return nil, nil
	}
	var tasks []model.Task
	err := model.DB.Where("status NOT IN ?", []string{
		string(model.TaskStatusSuccess),
		string(model.TaskStatusFailure),
		string(model.TaskStatusUnknown),
	}).Limit(5000).Find(&tasks).Error
	if err != nil {
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "no such table") || strings.Contains(msg, "doesn't exist") {
			return nil, nil
		}
		return nil, err
	}
	out := make([]PricingCutoverCandidate, 0, len(tasks))
	for _, task := range tasks {
		modelName := strings.TrimSpace(task.Properties.OriginModelName)
		if modelName == "" {
			modelName = strings.TrimSpace(task.Properties.UpstreamModelName)
		}
		if modelName == "" {
			continue
		}
		canonical, cerr := model.ResolveCanonicalModelID(modelName)
		if cerr != nil {
			return nil, cerr
		}
		out = append(out, PricingCutoverCandidate{
			Source:           CutoverSourceUnfinishedTask,
			ModelName:        modelName,
			CanonicalTarget:  canonical,
			ProposedAction:   CutoverActionDrainTask,
			Reason:           fmt.Sprintf("task_status=%s platform=%s", task.Status, task.Platform),
			ExpectedOldCount: 1,
			Conflict:         true,
		})
	}
	return out, nil
}

func abilitySetContains(set map[string]struct{}, name string) bool {
	_, ok := set[name]
	return ok
}

func float64Ptr(v float64) *float64 { return &v }

func fingerprintDB(db any) string {
	if db == nil {
		return "nil"
	}
	return fmt.Sprintf("%T", db)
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
	// Re-indent for readable artifacts; hash uses same marshal of struct so keep compact for hash.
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
		"reason", "expected_old_revision", "expected_old_count", "conflict", "blocker",
		"proposed_action", "routable", "has_exact_price", "usage_unknown", "blocks_destructive",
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
