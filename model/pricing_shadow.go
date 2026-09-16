package model

import (
	"crypto/sha256"
	"fmt"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/pricingruntime"
)

// BuildShadowPricingGeneration constructs the current authoritative immutable
// generation. The legacy name remains to avoid destabilizing C2/E3 callers.
func BuildShadowPricingGeneration() (*pricingruntime.PricingGeneration, error) {
	state, err := GetPricingRuntimeState()
	if err != nil {
		return nil, err
	}
	if state == nil {
		return nil, fmt.Errorf("pricing runtime state is missing")
	}
	return BuildShadowPricingGenerationExact(state.Revision, state.ActiveOfficialSnapshotID)
}

// BuildShadowPricingGenerationExact rebuilds one committed authoritative
// generation identity without consulting active-row compatibility selectors.
func BuildShadowPricingGenerationExact(revision int64, officialSnapshotID string) (*pricingruntime.PricingGeneration, error) {
	if revision < 0 {
		return nil, fmt.Errorf("revision must be non-negative")
	}

	officialSnapshotID = strings.TrimSpace(officialSnapshotID)
	var officialRows []OfficialModelPrice
	var err error
	if officialSnapshotID != "" {
		officialRows, err = listOfficialPricingRowsBySnapshot(officialSnapshotID)
		if err != nil {
			return nil, err
		}
		if len(officialRows) == 0 {
			return nil, fmt.Errorf("official pricing snapshot %q has no rows", officialSnapshotID)
		}
	}

	aliases, err := listCatalogAliasesForSnapshot(officialSnapshotID)
	if err != nil {
		return nil, err
	}
	return BuildProspectiveShadowPricingGeneration(revision, officialSnapshotID, officialRows, aliases)
}

// BuildProspectiveShadowPricingGeneration fully validates a candidate official
// snapshot with generation aliases, current complete local rows, and persisted
// modifier policies before the short DB activation transaction.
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

type officialGenerationCandidate struct {
	sourceModelName string
	price           pricingruntime.ResolvedPrice
}

func officialGenerationCandidateLess(left, right officialGenerationCandidate, canonical string) bool {
	leftCanonical := strings.EqualFold(strings.TrimSpace(left.sourceModelName), strings.TrimSpace(canonical))
	rightCanonical := strings.EqualFold(strings.TrimSpace(right.sourceModelName), strings.TrimSpace(canonical))
	if leftCanonical != rightCanonical {
		return leftCanonical
	}
	leftKey := fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%s\x00%020d\x00%t\x00%t",
		strings.ToLower(strings.TrimSpace(left.sourceModelName)), left.price.Provider,
		left.price.OfficialLifecycle, left.price.OfficialContentHash, left.price.SourceURL,
		left.price.OfficialLastConfirmedAt, left.price.OfficialStale, left.price.OfficialRetired)
	rightKey := fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%s\x00%020d\x00%t\x00%t",
		strings.ToLower(strings.TrimSpace(right.sourceModelName)), right.price.Provider,
		right.price.OfficialLifecycle, right.price.OfficialContentHash, right.price.SourceURL,
		right.price.OfficialLastConfirmedAt, right.price.OfficialStale, right.price.OfficialRetired)
	return leftKey < rightKey
}

type localGenerationCandidate struct {
	sourceModelName string
	price           pricingruntime.ResolvedPrice
}

func localGenerationCandidateLess(left, right localGenerationCandidate, canonical string) bool {
	leftCanonical := strings.EqualFold(strings.TrimSpace(left.sourceModelName), strings.TrimSpace(canonical))
	rightCanonical := strings.EqualFold(strings.TrimSpace(right.sourceModelName), strings.TrimSpace(canonical))
	if leftCanonical != rightCanonical {
		return leftCanonical
	}
	leftKey := fmt.Sprintf("%s\x00%s\x00%s",
		strings.ToLower(strings.TrimSpace(left.sourceModelName)), left.price.LocalOrigin, left.price.ReviewedOfficialHash)
	rightKey := fmt.Sprintf("%s\x00%s\x00%s",
		strings.ToLower(strings.TrimSpace(right.sourceModelName)), right.price.LocalOrigin, right.price.ReviewedOfficialHash)
	return leftKey < rightKey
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
		Revision:           revision,
		OfficialSnapshotID: strings.TrimSpace(officialSnapshotID),
		ExactAliases:       map[string]string{},
		PatternAliases:     make([]pricingruntime.AliasBinding, 0),
		Prices:             map[string]pricingruntime.ResolvedPrice{},
		ModifierPolicies:   map[string]pricingruntime.ModifierPolicy{},
		Shadow:             false,
	}

	for _, alias := range aliases {
		if alias.SnapshotID != "" && alias.SnapshotID != gen.OfficialSnapshotID {
			return nil, fmt.Errorf("alias %q belongs to snapshot %q, expected %q", alias.NormalizedExpression, alias.SnapshotID, gen.OfficialSnapshotID)
		}
		expr := strings.ToLower(strings.TrimSpace(alias.NormalizedExpression))
		canonical := strings.TrimSpace(alias.CanonicalModelID)
		if expr == "" || canonical == "" {
			return nil, fmt.Errorf("catalog alias has empty expression or canonical id")
		}
		switch alias.MatchKind {
		case CatalogAliasMatchExact:
			if err := addGenerationExactAlias(gen, expr, canonical); err != nil {
				return nil, err
			}
		case CatalogAliasMatchPattern:
			gen.PatternAliases = append(gen.PatternAliases, pricingruntime.AliasBinding{
				Expression:       expr,
				MatchKind:        pricingruntime.MatchPattern,
				CanonicalModelID: canonical,
				Provider:         strings.TrimSpace(alias.Provider),
				Source:           strings.TrimSpace(alias.Source),
				Evidence:         strings.TrimSpace(alias.Evidence),
				Lifecycle:        strings.TrimSpace(alias.Lifecycle),
				Precedence:       alias.Precedence,
			})
		default:
			return nil, fmt.Errorf("catalog alias %q has unsupported match kind %q", expr, alias.MatchKind)
		}
	}
	pricingruntime.SortPatternAliases(gen.PatternAliases)
	if err := pricingruntime.ValidatePatternAliasOverlaps(gen.PatternAliases); err != nil {
		return nil, err
	}

	officialByCanonical := make(map[string]officialGenerationCandidate, len(officialRows))
	for _, row := range officialRows {
		if row.SnapshotID != "" && row.SnapshotID != gen.OfficialSnapshotID {
			return nil, fmt.Errorf("official price %q belongs to snapshot %q, expected %q", row.ModelName, row.SnapshotID, gen.OfficialSnapshotID)
		}
		sourceModelName := strings.TrimSpace(row.ModelName)
		if sourceModelName == "" {
			return nil, fmt.Errorf("official price has empty model id")
		}
		canonical := strings.TrimSpace(gen.ResolveCanonicalModelID(sourceModelName))
		if canonical == "" {
			return nil, fmt.Errorf("official price %q resolves to an empty canonical model id", sourceModelName)
		}
		cfg := ModelPricingConfigFromOfficialPrice(row)
		if err := ValidateCompleteModelPricingConfig(cfg); err != nil {
			return nil, fmt.Errorf("official price for %s is incomplete: %w", sourceModelName, err)
		}
		hash, err := ModelPricingConfigHash(cfg)
		if err != nil {
			return nil, err
		}
		payload, err := common.Marshal(normalizeModelPricingConfig(cfg))
		if err != nil {
			return nil, err
		}
		lifecycle := strings.TrimSpace(row.Lifecycle)
		if lifecycle == "" {
			if row.Stale {
				lifecycle = OfficialPriceLifecycleStale
			} else {
				lifecycle = OfficialPriceLifecycleFresh
			}
		}
		configJSON := string(payload)
		candidate := officialGenerationCandidate{
			sourceModelName: sourceModelName,
			price: pricingruntime.ResolvedPrice{
				CanonicalModelID:        canonical,
				Authority:               pricingruntime.AuthorityOfficial,
				Provider:                strings.TrimSpace(row.Provider),
				ConfigJSON:              configJSON,
				ConfigHash:              hash,
				OfficialConfigJSON:      configJSON,
				OfficialConfigHash:      hash,
				OfficialStale:           row.Stale || lifecycle == OfficialPriceLifecycleStale,
				OfficialRetired:         lifecycle == OfficialPriceLifecycleRetired,
				OfficialLifecycle:       lifecycle,
				OfficialLastConfirmedAt: row.LastConfirmedAt,
				OfficialContentHash:     strings.TrimSpace(row.ContentHash),
				SourceURL:               strings.TrimSpace(row.SourceURL),
			},
		}
		if existing, ok := officialByCanonical[canonical]; ok {
			if existing.price.ConfigHash != candidate.price.ConfigHash {
				return nil, fmt.Errorf("official alias variants %q and %q resolve to canonical %q with unequal complete pricing", existing.sourceModelName, sourceModelName, canonical)
			}
			if officialGenerationCandidateLess(candidate, existing, canonical) {
				officialByCanonical[canonical] = candidate
			}
			continue
		}
		officialByCanonical[canonical] = candidate
	}
	for canonical, candidate := range officialByCanonical {
		gen.Prices[canonical] = candidate.price
	}

	localByCanonical := make(map[string]localGenerationCandidate, len(overrides))
	for _, item := range overrides {
		sourceModelName := strings.TrimSpace(item.ModelName)
		if sourceModelName == "" {
			return nil, fmt.Errorf("local price has empty model id")
		}
		canonical := strings.TrimSpace(gen.ResolveCanonicalModelID(sourceModelName))
		if canonical == "" {
			return nil, fmt.Errorf("local price %q resolves to an empty canonical model id", sourceModelName)
		}
		cfg, ok, parseErr := ParseModelPricingConfig(item.PricingConfig)
		if parseErr != nil {
			return nil, fmt.Errorf("parse local price for %s: %w", sourceModelName, parseErr)
		}
		if !ok {
			return nil, fmt.Errorf("local price for %s is empty", sourceModelName)
		}
		persistedConfigHash, err := ModelPricingConfigHash(cfg)
		if err != nil {
			return nil, err
		}
		complete, err := NormalizeCompleteModelPricingConfig(cfg)
		if err != nil {
			return nil, fmt.Errorf("local price for %s cannot normalize complete pricing: %w", sourceModelName, err)
		}
		computedHash, err := ModelPricingConfigHash(complete)
		if err != nil {
			return nil, err
		}
		storedHash := strings.TrimSpace(item.ConfigHash)
		if storedHash != "" && storedHash != persistedConfigHash && storedHash != computedHash {
			return nil, fmt.Errorf("local price for %s config hash mismatch", sourceModelName)
		}
		payload, err := common.Marshal(complete)
		if err != nil {
			return nil, err
		}
		candidate := localGenerationCandidate{
			sourceModelName: sourceModelName,
			price: pricingruntime.ResolvedPrice{
				CanonicalModelID:     canonical,
				Authority:            pricingruntime.AuthorityLocal,
				ConfigJSON:           string(payload),
				ConfigHash:           computedHash,
				LocalOrigin:          strings.TrimSpace(item.Origin),
				ReviewedOfficialHash: strings.TrimSpace(item.ReviewedOfficialHash),
			},
		}
		if existing, exists := localByCanonical[canonical]; exists {
			if existing.price.ConfigHash != candidate.price.ConfigHash {
				return nil, fmt.Errorf("local alias variants %q and %q resolve to canonical %q with unequal complete pricing", existing.sourceModelName, sourceModelName, canonical)
			}
			if localGenerationCandidateLess(candidate, existing, canonical) {
				localByCanonical[canonical] = candidate
			}
			continue
		}
		localByCanonical[canonical] = candidate
	}
	for canonical, candidate := range localByCanonical {
		resolved := candidate.price
		if official, exists := gen.Prices[canonical]; exists {
			resolved.Provider = official.Provider
			resolved.OfficialConfigJSON = official.OfficialConfigJSON
			resolved.OfficialConfigHash = official.OfficialConfigHash
			resolved.OfficialStale = official.OfficialStale
			resolved.OfficialRetired = official.OfficialRetired
			resolved.OfficialLifecycle = official.OfficialLifecycle
			resolved.OfficialLastConfirmedAt = official.OfficialLastConfirmedAt
			resolved.OfficialContentHash = official.OfficialContentHash
			resolved.SourceURL = official.SourceURL
		}
		gen.Prices[canonical] = resolved
	}

	for _, policy := range policies {
		key := strings.TrimSpace(policy.PolicyKey)
		if key == "" {
			return nil, fmt.Errorf("modifier policy has empty key")
		}
		if _, exists := gen.ModifierPolicies[key]; exists {
			return nil, fmt.Errorf("duplicate modifier policy %q", key)
		}
		var document BillingModifierPolicyDocument
		if err := common.UnmarshalJsonStr(policy.PolicyJSON, &document); err != nil {
			return nil, fmt.Errorf("parse modifier policy %s: %w", key, err)
		}
		computedHash, err := BillingModifierPolicyHash(document)
		if err != nil {
			return nil, fmt.Errorf("hash modifier policy %s: %w", key, err)
		}
		if strings.TrimSpace(policy.PolicyHash) != computedHash {
			return nil, fmt.Errorf("modifier policy %s hash mismatch", key)
		}
		if policy.SchemaVersion != document.SchemaVersion {
			return nil, fmt.Errorf("modifier policy %s schema version mismatch", key)
		}
		gen.ModifierPolicies[key] = pricingruntime.ModifierPolicy{
			PolicyKey:     key,
			SchemaVersion: policy.SchemaVersion,
			PolicyJSON:    policy.PolicyJSON,
			PolicyHash:    computedHash,
		}
	}

	pricingruntime.SortPatternAliases(gen.PatternAliases)

	gen.BuiltFromInputsHash = shadowInputsHash(gen)
	if err := gen.Validate(); err != nil {
		return nil, err
	}
	return gen, nil
}

func addGenerationExactAlias(gen *pricingruntime.PricingGeneration, expression, canonical string) error {
	expression = strings.ToLower(strings.TrimSpace(expression))
	canonical = strings.TrimSpace(canonical)
	if existing, ok := gen.ExactAliases[expression]; ok && existing != canonical {
		return fmt.Errorf("exact alias %q resolves to both %q and %q", expression, existing, canonical)
	}
	gen.ExactAliases[expression] = canonical
	return nil
}

// PublishShadowPricingGeneration validates and publishes into the authoritative
// global store. The legacy name remains for C2/E3 caller stability.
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
	identity := gen.Clone()
	identity.BuiltFromInputsHash = ""
	payload, err := common.Marshal(identity)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(payload)
	return fmt.Sprintf("%x", sum)
}
