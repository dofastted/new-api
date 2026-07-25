package model

import (
	"crypto/sha256"
	"fmt"
	"sort"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/pricingruntime"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
)

// BuildShadowPricingGeneration constructs a complete immutable generation from
// current official/local/compat inputs and generation-bound aliases.
// This is shadow-only: it must not change billing readers.
func BuildShadowPricingGeneration() (*pricingruntime.PricingGeneration, error) {
	revision, err := GetPricingRuntimeRevision()
	if err != nil {
		return nil, err
	}
	snapshotID, err := GetActiveOfficialPricingSnapshotID()
	if err != nil {
		return nil, err
	}
	return BuildShadowPricingGenerationExact(revision, snapshotID)
}

// BuildShadowPricingGenerationExact rebuilds one committed generation identity.
// Used by C2 recovery: rebuild exact revision/snapshot without sequential map mutation.
func BuildShadowPricingGenerationExact(revision int64, officialSnapshotID string) (*pricingruntime.PricingGeneration, error) {
	if revision < 0 {
		return nil, fmt.Errorf("revision must be non-negative")
	}

	var officialRows []OfficialModelPrice
	var err error
	if strings.TrimSpace(officialSnapshotID) != "" {
		officialRows, err = listOfficialPricingRowsBySnapshot(officialSnapshotID)
		if err != nil {
			return nil, err
		}
		// Fall back to active rows if snapshot has no rows yet (pre-C cutover).
		if len(officialRows) == 0 {
			officialRows, err = GetActiveOfficialPricingRows()
			if err != nil {
				return nil, err
			}
		}
	} else {
		officialRows, err = GetActiveOfficialPricingRows()
		if err != nil {
			return nil, err
		}
	}

	aliases, err := listCatalogAliasesForSnapshot(officialSnapshotID)
	if err != nil {
		return nil, err
	}
	return BuildProspectiveShadowPricingGeneration(revision, officialSnapshotID, officialRows, aliases)
}

// BuildProspectiveShadowPricingGeneration builds and fully validates an immutable
// generation from candidate official rows + generation aliases + current local
// complete prices/policies. Used before the short DB activation transaction so a
// bad local complete price cannot leave a permanently stuck DB generation.
//
// Recovery still uses BuildShadowPricingGenerationExact against the committed
// snapshot; both paths share buildShadowPricingGenerationFromInputs so results
// are deterministically equivalent for the same official/local inputs.
func BuildProspectiveShadowPricingGeneration(
	revision int64,
	officialSnapshotID string,
	officialRows []OfficialModelPrice,
	aliases []CatalogModelAlias,
) (*pricingruntime.PricingGeneration, error) {
	if revision < 0 {
		return nil, fmt.Errorf("revision must be non-negative")
	}
	overrides, err := GetAllModelPricingOverrides()
	if err != nil {
		return nil, err
	}
	policies, err := listBillingModifierPolicies()
	if err != nil {
		return nil, err
	}
	return buildShadowPricingGenerationFromInputs(revision, officialSnapshotID, officialRows, aliases, overrides, policies)
}

// BindShadowPricingGenerationRevision stamps the CAS-committed revision onto a
// prevalidated prospective generation and recomputes the inputs hash so publish
// and exact recovery remain deterministic.
func BindShadowPricingGenerationRevision(gen *pricingruntime.PricingGeneration, revision int64) error {
	if gen == nil {
		return fmt.Errorf("pricing generation is nil")
	}
	if revision < 0 {
		return fmt.Errorf("revision must be non-negative")
	}
	gen.Revision = revision
	gen.BuiltFromInputsHash = shadowInputsHash(gen)
	return gen.Validate()
}

func buildShadowPricingGenerationFromInputs(
	revision int64,
	officialSnapshotID string,
	officialRows []OfficialModelPrice,
	aliases []CatalogModelAlias,
	overrides []ModelPricingOverride,
	policies []BillingModifierPolicy,
) (*pricingruntime.PricingGeneration, error) {
	gen := &pricingruntime.PricingGeneration{
		Revision:         revision,
		OfficialSnapshotID: officialSnapshotID,
		ExactAliases:     map[string]string{},
		PatternAliases:   make([]pricingruntime.AliasBinding, 0),
		Prices:           map[string]pricingruntime.ResolvedPrice{},
		ModifierPolicies: map[string]pricingruntime.ModifierPolicy{},
		Shadow:           true,
	}

	for _, alias := range aliases {
		expr := strings.ToLower(strings.TrimSpace(alias.NormalizedExpression))
		canonical := strings.TrimSpace(alias.CanonicalModelID)
		if expr == "" || canonical == "" {
			continue
		}
		switch alias.MatchKind {
		case CatalogAliasMatchPattern:
			gen.PatternAliases = append(gen.PatternAliases, pricingruntime.AliasBinding{
				Expression:       expr,
				MatchKind:        pricingruntime.MatchPattern,
				CanonicalModelID: canonical,
				Provider:         alias.Provider,
				Source:           alias.Source,
				Precedence:       alias.Precedence,
			})
		default:
			gen.ExactAliases[expr] = canonical
		}
	}

	for _, row := range officialRows {
		canonical := strings.TrimSpace(row.ModelName)
		if canonical == "" {
			continue
		}
		self := strings.ToLower(canonical)
		if _, ok := gen.ExactAliases[self]; !ok {
			gen.ExactAliases[self] = canonical
		}
		for _, alias := range ratio_setting.PricingAliases(canonical) {
			alias = strings.ToLower(strings.TrimSpace(alias))
			if alias == "" {
				continue
			}
			if strings.Contains(alias, "*") {
				gen.PatternAliases = append(gen.PatternAliases, pricingruntime.AliasBinding{
					Expression:       alias,
					MatchKind:        pricingruntime.MatchPattern,
					CanonicalModelID: canonical,
					Provider:         row.Provider,
					Source:           CatalogAliasSourceLegacyGemini,
					Precedence:       50,
				})
				continue
			}
			if _, ok := gen.ExactAliases[alias]; !ok {
				gen.ExactAliases[alias] = canonical
			}
		}
	}

	for _, item := range overrides {
		canonical := strings.TrimSpace(item.ModelName)
		if canonical == "" {
			continue
		}
		cfg, ok, parseErr := ParseModelPricingConfig(item.PricingConfig)
		if parseErr != nil {
			return nil, fmt.Errorf("parse local price for %s: %w", canonical, parseErr)
		}
		if !ok {
			continue
		}
		hash := strings.TrimSpace(item.ConfigHash)
		if hash == "" {
			var err error
			hash, err = ModelPricingConfigHash(cfg)
			if err != nil {
				return nil, err
			}
		}
		payload, err := common.Marshal(normalizeModelPricingConfig(cfg))
		if err != nil {
			return nil, err
		}
		gen.Prices[canonical] = pricingruntime.ResolvedPrice{
			CanonicalModelID: canonical,
			Authority:        pricingruntime.AuthorityLocal,
			ConfigJSON:       string(payload),
			ConfigHash:       hash,
		}
		self := strings.ToLower(canonical)
		if _, ok := gen.ExactAliases[self]; !ok {
			gen.ExactAliases[self] = canonical
		}
	}

	for _, row := range officialRows {
		canonical := strings.TrimSpace(row.ModelName)
		if canonical == "" {
			continue
		}
		if _, exists := gen.Prices[canonical]; exists {
			continue
		}
		cfg := ModelPricingConfigFromOfficialPrice(row)
		hash, err := ModelPricingConfigHash(cfg)
		if err != nil {
			return nil, err
		}
		payload, err := common.Marshal(normalizeModelPricingConfig(cfg))
		if err != nil {
			return nil, err
		}
		gen.Prices[canonical] = pricingruntime.ResolvedPrice{
			CanonicalModelID: canonical,
			Authority:        pricingruntime.AuthorityOfficial,
			Provider:         row.Provider,
			ConfigJSON:       string(payload),
			ConfigHash:       hash,
			OfficialStale:    row.Stale,
			SourceURL:        row.SourceURL,
		}
	}

	for _, policy := range policies {
		gen.ModifierPolicies[policy.PolicyKey] = pricingruntime.ModifierPolicy{
			PolicyKey:     policy.PolicyKey,
			SchemaVersion: policy.SchemaVersion,
			PolicyJSON:    policy.PolicyJSON,
			PolicyHash:    policy.PolicyHash,
		}
	}

	gen.BuiltFromInputsHash = shadowInputsHash(gen)
	if err := gen.Validate(); err != nil {
		return nil, err
	}
	return gen, nil
}

// PublishShadowPricingGeneration validates and publishes into the global shadow store.
// Failure preserves the previous pointer and loaded revision.
func PublishShadowPricingGeneration(gen *pricingruntime.PricingGeneration) error {
	return pricingruntime.Global.Publish(gen)
}

// RebuildAndPublishShadowPricingGeneration builds from current SSOT and publishes.
func RebuildAndPublishShadowPricingGeneration() (*pricingruntime.PricingGeneration, error) {
	gen, err := BuildShadowPricingGeneration()
	if err != nil {
		return nil, err
	}
	if err := PublishShadowPricingGeneration(gen); err != nil {
		return nil, err
	}
	return gen, nil
}

// PublishOnlyShadowPricingGeneration recovers a prepared generation without rebuild.
func PublishOnlyShadowPricingGeneration(gen *pricingruntime.PricingGeneration) error {
	return pricingruntime.Global.PublishOnly(gen)
}

func listOfficialPricingRowsBySnapshot(snapshotID string) ([]OfficialModelPrice, error) {
	snapshotID = strings.TrimSpace(snapshotID)
	if snapshotID == "" {
		return nil, nil
	}
	var rows []OfficialModelPrice
	err := DB.Where("snapshot_id = ?", snapshotID).Find(&rows).Error
	return rows, err
}

func listCatalogAliasesForSnapshot(snapshotID string) ([]CatalogModelAlias, error) {
	snapshotID = strings.TrimSpace(snapshotID)
	if snapshotID == "" {
		var state PricingRuntimeState
		if err := DB.First(&state, PricingRuntimeStateSingletonID).Error; err == nil {
			snapshotID = state.ActiveOfficialSnapshotID
		}
	}
	if strings.TrimSpace(snapshotID) == "" {
		return nil, nil
	}
	var aliases []CatalogModelAlias
	err := DB.Where("snapshot_id = ?", snapshotID).Order("precedence DESC, id ASC").Find(&aliases).Error
	return aliases, err
}

func listBillingModifierPolicies() ([]BillingModifierPolicy, error) {
	var policies []BillingModifierPolicy
	err := DB.Order("policy_key ASC").Find(&policies).Error
	return policies, err
}

func shadowInputsHash(gen *pricingruntime.PricingGeneration) string {
	if gen == nil {
		return ""
	}
	parts := make([]string, 0, len(gen.Prices)+len(gen.ExactAliases)+8)
	parts = append(parts, fmt.Sprintf("rev=%d", gen.Revision), "snap="+gen.OfficialSnapshotID)
	priceKeys := make([]string, 0, len(gen.Prices))
	for k := range gen.Prices {
		priceKeys = append(priceKeys, k)
	}
	sort.Strings(priceKeys)
	for _, k := range priceKeys {
		p := gen.Prices[k]
		parts = append(parts, k+"|"+string(p.Authority)+"|"+p.ConfigHash)
	}
	aliasKeys := make([]string, 0, len(gen.ExactAliases))
	for k := range gen.ExactAliases {
		aliasKeys = append(aliasKeys, k)
	}
	sort.Strings(aliasKeys)
	for _, k := range aliasKeys {
		parts = append(parts, "a:"+k+"=>"+gen.ExactAliases[k])
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return fmt.Sprintf("%x", sum)
}
