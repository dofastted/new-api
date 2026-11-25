package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/pricingruntime"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
)

// Provider candidate statuses for Catalog Sync validation.
const (
	CatalogProviderStatusSucceeded = "succeeded"
	CatalogProviderStatusFailed    = "failed"
	CatalogProviderStatusEmpty     = "empty"
	CatalogProviderStatusDisabled  = "disabled"
	CatalogProviderStatusSuspect   = "suspect"
)

// CatalogSuspectDropThreshold is the maximum relative drop allowed without approval.
// Fresh count must stay above 50% of the last accepted successful baseline.
const CatalogSuspectDropThreshold = 0.5

// CatalogProviderCandidate is one immutable per-provider fetch/parse outcome.
type CatalogProviderCandidate struct {
	Provider             string                     `json:"provider"`
	Status               string                     `json:"status"`
	SourceURL            string                     `json:"source_url,omitempty"`
	RawCount             int                        `json:"raw_count"`
	NormalizedCount      int                        `json:"normalized_count"`
	ContentHash          string                     `json:"content_hash,omitempty"`
	PreviousSuccessCount int                        `json:"previous_success_count"`
	PreviousSuccessHash  string                     `json:"previous_success_hash,omitempty"`
	BaselineRevision     int64                      `json:"baseline_revision,omitempty"`
	Error                string                     `json:"error,omitempty"`
	Suspect              bool                       `json:"suspect,omitempty"`
	ApprovalMatched      bool                       `json:"approval_matched,omitempty"`
	ApprovalActor        string                     `json:"approval_actor,omitempty"`
	Entries              []OfficialTokenPricing     `json:"-"`
	Rows                 []model.OfficialModelPrice `json:"-"`
}

// CatalogCandidateManifest is the validated, immutable candidate set before activation.
// Preview and write paths share this builder; preview never persists it.
type CatalogCandidateManifest struct {
	SnapshotID         string                     `json:"snapshot_id"`
	RunID              string                     `json:"run_id,omitempty"`
	CandidateHash      string                     `json:"candidate_hash"`
	SourceManifestJSON string                     `json:"source_manifest_json,omitempty"`
	ExpectedRevision   int64                      `json:"expected_revision"`
	PreviousSnapshotID string                     `json:"previous_snapshot_id,omitempty"`
	Providers          []CatalogProviderCandidate `json:"providers"`
	Rows               []model.OfficialModelPrice `json:"-"`
	Aliases            []model.CatalogModelAlias  `json:"-"`
	Diff               *CatalogSyncDiff           `json:"diff,omitempty"`
	FreshCount         int                        `json:"fresh_count"`
	CarriedCount       int                        `json:"carried_count"`
	StaleCount         int                        `json:"stale_count"`
	RetiredCount       int                        `json:"retired_count"`
	SuspectProviders   []string                   `json:"suspect_providers,omitempty"`
	Errors             map[string]string          `json:"errors,omitempty"`
	DisabledProviders  map[string]string          `json:"disabled_providers,omitempty"`
	Counts             map[string]int             `json:"counts,omitempty"`
}

// CatalogSuspectApproval is the exact one-use approval binding for a suspect drop.
type CatalogSuspectApproval struct {
	Provider         string
	CandidateHash    string
	OldCount         int
	NewCount         int
	BaselineRevision int64
	Actor            string
}

// BuildCatalogCandidateManifest fetches, normalizes, carries, and validates the
// Candidate Catalog without writing active state, baselines, or revisions.
func BuildCatalogCandidateManifest(ctx context.Context, snapshotID string, opts CatalogCandidateBuildOptions) (*CatalogCandidateManifest, error) {
	if strings.TrimSpace(snapshotID) == "" {
		snapshotID = model.NewOfficialPricingSnapshotID()
	}
	if opts.Sources == nil {
		sources, err := EnabledOfficialPricingSources()
		if err != nil {
			return nil, err
		}
		opts.Sources = sources
	}

	states, err := model.ListCatalogSourceStates()
	if err != nil {
		return nil, err
	}
	stateByProvider := make(map[string]model.CatalogSourceState, len(states))
	for _, state := range states {
		stateByProvider[state.Provider] = state
	}

	previous, err := model.GetActiveOfficialPricingRows()
	if err != nil {
		return nil, err
	}
	previousSnapshotID, _ := model.GetActiveOfficialPricingSnapshotID()
	expectedRevision, _ := model.GetPricingRuntimeRevision()

	disabledProviders, err := DisabledOfficialPricingProviders()
	if err != nil {
		return nil, err
	}

	client := GetHttpClient()
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}

	// Fetch only enabled sources. Disabled providers never hit the network.
	enabledSet := make(map[string]struct{}, len(opts.Sources))
	providerCandidates := make([]CatalogProviderCandidate, 0, len(DefaultCatalogSourceProviders()))
	errorsByProvider := map[string]string{}
	disabledMap := map[string]string{}
	counts := map[string]int{}

	for _, source := range opts.Sources {
		enabledSet[source.Provider] = struct{}{}
		candidate := fetchProviderCandidate(ctx, client, source, stateByProvider[source.Provider], expectedRevision, opts.Approvals)
		providerCandidates = append(providerCandidates, candidate)
		counts[source.Provider] = candidate.NormalizedCount
		if candidate.Error != "" {
			errorsByProvider[source.Provider] = candidate.Error
		}
	}

	// Explicit disabled providers: no fetch, carry previous as source_disabled/stale.
	allDescriptors := CatalogSourceDescriptors()
	for _, desc := range allDescriptors {
		if _, enabled := enabledSet[desc.Provider]; enabled {
			continue
		}
		if _, disabled := disabledProviders[desc.Provider]; !disabled {
			// Source not enabled and not in disabled map: still treat as disabled for safety.
			disabledProviders[desc.Provider] = struct{}{}
		}
		state := stateByProvider[desc.Provider]
		candidate := CatalogProviderCandidate{
			Provider:             desc.Provider,
			Status:               CatalogProviderStatusDisabled,
			SourceURL:            desc.URL,
			PreviousSuccessCount: state.LastSuccessCount,
			PreviousSuccessHash:  state.LastSuccessContentHash,
			BaselineRevision:     expectedRevision,
		}
		providerCandidates = append(providerCandidates, candidate)
		disabledMap[desc.Provider] = model.CatalogSourceResultSourceDisabled
	}

	// Sort providers for stable manifests/hashes.
	sort.SliceStable(providerCandidates, func(i, j int) bool {
		return providerCandidates[i].Provider < providerCandidates[j].Provider
	})

	rows, aliases, counters, err := assembleCandidateRows(snapshotID, providerCandidates, previous)
	if err != nil {
		return nil, err
	}

	// Fail closed: all enabled providers failed/empty/disabled-with-no-usable-rows.
	if err := validateCandidateUsable(providerCandidates, rows); err != nil {
		manifest := &CatalogCandidateManifest{
			SnapshotID:         snapshotID,
			RunID:              opts.RunID,
			ExpectedRevision:   expectedRevision,
			PreviousSnapshotID: previousSnapshotID,
			Providers:          providerCandidates,
			Rows:               rows,
			Aliases:            aliases,
			FreshCount:         counters.Fresh,
			CarriedCount:       counters.Carried,
			StaleCount:         counters.Stale,
			RetiredCount:       counters.Retired,
			Errors:             errorsByProvider,
			DisabledProviders:  disabledMap,
			Counts:             counts,
			SuspectProviders:   collectSuspectProviders(providerCandidates),
		}
		return manifest, err
	}

	// Cross-provider canonical price conflicts fail closed (no implicit winner).
	if err := validateCanonicalPriceConflicts(rows); err != nil {
		manifest := &CatalogCandidateManifest{
			SnapshotID:         snapshotID,
			RunID:              opts.RunID,
			ExpectedRevision:   expectedRevision,
			PreviousSnapshotID: previousSnapshotID,
			Providers:          providerCandidates,
			Rows:               rows,
			Aliases:            aliases,
			FreshCount:         counters.Fresh,
			CarriedCount:       counters.Carried,
			StaleCount:         counters.Stale,
			RetiredCount:       counters.Retired,
			Errors:             errorsByProvider,
			DisabledProviders:  disabledMap,
			Counts:             counts,
			SuspectProviders:   collectSuspectProviders(providerCandidates),
		}
		return manifest, err
	}

	// Equal-billing cross-provider canonicals collapse to one official row.
	// Multi-source provenance remains in provider manifest + candidate hash.
	var foldedSources map[string][]string
	rows, foldedSources, err = collapseEqualCanonicalOfficialRows(rows)
	if err != nil {
		return nil, err
	}
	// Rebuild generation-bound aliases from the unique canonical set so alias
	// rows cannot reintroduce multi-provider duplicates for the same model.
	aliases = aliases[:0]
	for _, row := range rows {
		aliases = append(aliases, generateOfficialAliases(snapshotID, row)...)
	}
	aliases = dedupeAliases(aliases)

	// Alias conflicts within the generation fail closed.
	if err := validateAliasConflicts(aliases); err != nil {
		return nil, err
	}

	// Unapproved suspect providers keep carried rows but mark run suspect.
	// Activation (C2) still refuses to accept suspect fresh rows without approval;
	// here we only accept approved suspect fresh rows into the candidate set.
	suspectProviders := collectSuspectProviders(providerCandidates)

	diff := buildExpandedCatalogSyncDiff(previous, rows)
	candidateHash := computeCandidateHash(providerCandidates, rows, aliases, foldedSources)
	sourceManifestJSON, _ := json.Marshal(providerCandidatesForManifest(providerCandidates, foldedSources))

	return &CatalogCandidateManifest{
		SnapshotID:         snapshotID,
		RunID:              opts.RunID,
		CandidateHash:      candidateHash,
		SourceManifestJSON: string(sourceManifestJSON),
		ExpectedRevision:   expectedRevision,
		PreviousSnapshotID: previousSnapshotID,
		Providers:          providerCandidates,
		Rows:               rows,
		Aliases:            aliases,
		Diff:               diff,
		FreshCount:         counters.Fresh,
		CarriedCount:       counters.Carried,
		StaleCount:         counters.Stale,
		RetiredCount:       counters.Retired,
		SuspectProviders:   suspectProviders,
		Errors:             errorsByProvider,
		DisabledProviders:  disabledMap,
		Counts:             counts,
	}, nil
}

// CatalogCandidateBuildOptions controls fetch and approval binding for a candidate build.
type CatalogCandidateBuildOptions struct {
	RunID     string
	Sources   []OfficialPricingSource
	Approvals map[string]CatalogSuspectApproval // keyed by provider
}

type candidateCounters struct {
	Fresh   int
	Carried int
	Stale   int
	Retired int
}

func fetchProviderCandidate(
	ctx context.Context,
	client *http.Client,
	source OfficialPricingSource,
	state model.CatalogSourceState,
	expectedRevision int64,
	approvals map[string]CatalogSuspectApproval,
) CatalogProviderCandidate {
	candidate := CatalogProviderCandidate{
		Provider:             source.Provider,
		SourceURL:            source.URL,
		PreviousSuccessCount: state.LastSuccessCount,
		PreviousSuccessHash:  state.LastSuccessContentHash,
		BaselineRevision:     expectedRevision,
	}

	entries, err := fetchOfficialPricingSource(ctx, client, source)
	if err != nil {
		// Successful HTTP with zero parseable rows is empty, not a transport failure.
		if isEmptyParseError(err) {
			candidate.Status = CatalogProviderStatusEmpty
			candidate.Error = err.Error()
			return candidate
		}
		candidate.Status = CatalogProviderStatusFailed
		candidate.Error = err.Error()
		return candidate
	}
	candidate.RawCount = len(entries)
	if len(entries) == 0 {
		candidate.Status = CatalogProviderStatusEmpty
		candidate.Error = "empty parse"
		return candidate
	}

	// Normalize + hash billing/identity fields before drop gate.
	rows := make([]model.OfficialModelPrice, 0, len(entries))
	for _, entry := range entries {
		row := officialTokenPricingToRow("", entry)
		if row.ModelName == "" {
			continue
		}
		row.Lifecycle = model.OfficialPriceLifecycleFresh
		row.Stale = false
		row.ContentHash = officialPriceContentHash(row)
		rows = append(rows, row)
	}
	if len(rows) == 0 {
		candidate.Status = CatalogProviderStatusEmpty
		candidate.Error = "empty normalized parse"
		candidate.RawCount = len(entries)
		return candidate
	}

	candidate.Entries = entries
	candidate.Rows = rows
	candidate.NormalizedCount = len(rows)
	candidate.ContentHash = providerRowsContentHash(rows)

	// First successful fetch (no baseline) skips drop comparison.
	if state.LastSuccessCount > 0 {
		// >50% drop relative to last accepted successful baseline is suspect.
		// Keep when new > 50% of old; suspect when new <= 50% of old.
		if float64(candidate.NormalizedCount) <= float64(state.LastSuccessCount)*CatalogSuspectDropThreshold {
			candidate.Suspect = true
			candidate.Status = CatalogProviderStatusSuspect
			approval, ok := approvals[source.Provider]
			if !ok {
				// Also accept persisted one-use approval on source state.
				if state.ApprovedSuspectHash != "" &&
					state.ApprovedSuspectHash == candidate.ContentHash &&
					state.ApprovedSuspectOldCount == state.LastSuccessCount &&
					state.ApprovedSuspectNewCount == candidate.NormalizedCount &&
					strings.TrimSpace(state.ApprovedSuspectBy) != "" {
					candidate.ApprovalMatched = true
					candidate.ApprovalActor = state.ApprovedSuspectBy
				}
			} else if approvalMatches(approval, candidate, state, expectedRevision) {
				candidate.ApprovalMatched = true
				candidate.ApprovalActor = approval.Actor
			}
			if !candidate.ApprovalMatched {
				candidate.Error = fmt.Sprintf(
					"suspect drop: fresh %d <= 50%% of baseline %d; requires exact approval",
					candidate.NormalizedCount, state.LastSuccessCount,
				)
			}
			return candidate
		}
	}

	candidate.Status = CatalogProviderStatusSucceeded
	return candidate
}

func isEmptyParseError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no valid") ||
		strings.Contains(msg, "empty parse") ||
		strings.Contains(msg, "no model entries") ||
		strings.Contains(msg, "no pricing entries")
}

func approvalMatches(
	approval CatalogSuspectApproval,
	candidate CatalogProviderCandidate,
	state model.CatalogSourceState,
	expectedRevision int64,
) bool {
	if strings.TrimSpace(approval.Provider) != candidate.Provider {
		return false
	}
	if strings.TrimSpace(approval.CandidateHash) != candidate.ContentHash {
		return false
	}
	if approval.OldCount != state.LastSuccessCount {
		return false
	}
	if approval.NewCount != candidate.NormalizedCount {
		return false
	}
	if approval.BaselineRevision != 0 && approval.BaselineRevision != expectedRevision {
		return false
	}
	if strings.TrimSpace(approval.Actor) == "" {
		return false
	}
	return true
}

func assembleCandidateRows(
	snapshotID string,
	providers []CatalogProviderCandidate,
	previous []model.OfficialModelPrice,
) ([]model.OfficialModelPrice, []model.CatalogModelAlias, candidateCounters, error) {
	var counters candidateCounters
	previousByProvider := map[string][]model.OfficialModelPrice{}
	for _, row := range previous {
		previousByProvider[row.Provider] = append(previousByProvider[row.Provider], row)
	}

	merged := make([]model.OfficialModelPrice, 0)
	seenCanonical := map[string][]model.OfficialModelPrice{}
	aliases := make([]model.CatalogModelAlias, 0)

	for i := range providers {
		p := &providers[i]
		switch p.Status {
		case CatalogProviderStatusSucceeded:
			for _, row := range p.Rows {
				out := row
				out.ID = 0
				out.SnapshotID = snapshotID
				out.Active = true
				out.Lifecycle = model.OfficialPriceLifecycleFresh
				out.Stale = false
				if out.ContentHash == "" {
					out.ContentHash = officialPriceContentHash(out)
				}
				merged = append(merged, out)
				seenCanonical[out.ModelName] = append(seenCanonical[out.ModelName], out)
				counters.Fresh++
				aliases = append(aliases, generateOfficialAliases(snapshotID, out)...)
			}
			// Successful missing previous models become retired (not physically deleted).
			seenNames := map[string]struct{}{}
			for _, row := range p.Rows {
				seenNames[row.ModelName] = struct{}{}
			}
			for _, prev := range previousByProvider[p.Provider] {
				if _, ok := seenNames[prev.ModelName]; ok {
					continue
				}
				carried := carryPreviousRow(snapshotID, prev, model.OfficialPriceLifecycleRetired, true)
				merged = append(merged, carried)
				seenCanonical[carried.ModelName] = append(seenCanonical[carried.ModelName], carried)
				counters.Retired++
				counters.Carried++
				if carried.Stale {
					counters.Stale++
				}
				aliases = append(aliases, generateOfficialAliases(snapshotID, carried)...)
			}

		case CatalogProviderStatusSuspect:
			if p.ApprovalMatched {
				// Approved once: accept fresh candidate rows.
				for _, row := range p.Rows {
					out := row
					out.ID = 0
					out.SnapshotID = snapshotID
					out.Active = true
					out.Lifecycle = model.OfficialPriceLifecycleFresh
					out.Stale = false
					if out.ContentHash == "" {
						out.ContentHash = officialPriceContentHash(out)
					}
					merged = append(merged, out)
					seenCanonical[out.ModelName] = append(seenCanonical[out.ModelName], out)
					counters.Fresh++
					aliases = append(aliases, generateOfficialAliases(snapshotID, out)...)
				}
				seenNames := map[string]struct{}{}
				for _, row := range p.Rows {
					seenNames[row.ModelName] = struct{}{}
				}
				for _, prev := range previousByProvider[p.Provider] {
					if _, ok := seenNames[prev.ModelName]; ok {
						continue
					}
					carried := carryPreviousRow(snapshotID, prev, model.OfficialPriceLifecycleRetired, true)
					merged = append(merged, carried)
					seenCanonical[carried.ModelName] = append(seenCanonical[carried.ModelName], carried)
					counters.Retired++
					counters.Carried++
					if carried.Stale {
						counters.Stale++
					}
					aliases = append(aliases, generateOfficialAliases(snapshotID, carried)...)
				}
			} else {
				// Default: carry previous rows as stale/suspect; do not accept drop.
				for _, prev := range previousByProvider[p.Provider] {
					carried := carryPreviousRow(snapshotID, prev, model.OfficialPriceLifecycleStale, true)
					merged = append(merged, carried)
					seenCanonical[carried.ModelName] = append(seenCanonical[carried.ModelName], carried)
					counters.Carried++
					counters.Stale++
					aliases = append(aliases, generateOfficialAliases(snapshotID, carried)...)
				}
			}

		case CatalogProviderStatusFailed, CatalogProviderStatusEmpty, CatalogProviderStatusDisabled:
			lifecycle := model.OfficialPriceLifecycleStale
			for _, prev := range previousByProvider[p.Provider] {
				carried := carryPreviousRow(snapshotID, prev, lifecycle, true)
				merged = append(merged, carried)
				seenCanonical[carried.ModelName] = append(seenCanonical[carried.ModelName], carried)
				counters.Carried++
				counters.Stale++
				aliases = append(aliases, generateOfficialAliases(snapshotID, carried)...)
			}

		default:
			return nil, nil, counters, fmt.Errorf("unknown provider candidate status %q for %s", p.Status, p.Provider)
		}
	}

	// Preserve previous rows for providers not present in this candidate set at all.
	covered := map[string]struct{}{}
	for _, p := range providers {
		covered[p.Provider] = struct{}{}
	}
	for provider, rows := range previousByProvider {
		if _, ok := covered[provider]; ok {
			continue
		}
		for _, prev := range rows {
			carried := carryPreviousRow(snapshotID, prev, model.OfficialPriceLifecycleStale, true)
			merged = append(merged, carried)
			counters.Carried++
			counters.Stale++
			aliases = append(aliases, generateOfficialAliases(snapshotID, carried)...)
		}
	}

	_ = seenCanonical
	return merged, dedupeAliases(aliases), counters, nil
}

func carryPreviousRow(snapshotID string, prev model.OfficialModelPrice, lifecycle string, markStale bool) model.OfficialModelPrice {
	out := prev
	out.ID = 0
	out.SnapshotID = snapshotID
	out.Active = true
	out.Lifecycle = lifecycle
	if markStale {
		out.Stale = true
	}
	if out.LastConfirmedAt == 0 {
		out.LastConfirmedAt = out.UpdatedAt
	}
	if out.ContentHash == "" {
		out.ContentHash = officialPriceContentHash(out)
	}
	return out
}

func validateCandidateUsable(providers []CatalogProviderCandidate, rows []model.OfficialModelPrice) error {
	enabledAttempted := 0
	usableFreshOrCarry := len(rows) > 0
	allFailed := true
	for _, p := range providers {
		switch p.Status {
		case CatalogProviderStatusDisabled:
			continue
		default:
			enabledAttempted++
			if p.Status == CatalogProviderStatusSucceeded || (p.Status == CatalogProviderStatusSuspect && p.ApprovalMatched) {
				allFailed = false
			}
			// Carried previous from failed/empty/suspect still counts as usable data.
			if p.Status == CatalogProviderStatusFailed || p.Status == CatalogProviderStatusEmpty || p.Status == CatalogProviderStatusSuspect {
				// not "succeeded" but may still have carry
			}
		}
	}
	if enabledAttempted == 0 {
		return fmt.Errorf("no enabled catalog sources")
	}
	if !usableFreshOrCarry {
		return fmt.Errorf("catalog candidate has no usable rows after validation")
	}
	// All enabled providers failed/empty with no previous carry already caught by empty rows.
	// If every enabled provider failed and we somehow have no rows, fail; if we have carry, ok.
	if allFailed && len(rows) == 0 {
		return fmt.Errorf("all enabled catalog sources failed")
	}
	return nil
}

func validateCanonicalPriceConflicts(rows []model.OfficialModelPrice) error {
	// Group by canonical model name. Identical complete billing fields across
	// providers are allowed and later collapsed; differing prices fail closed.
	byName := map[string][]model.OfficialModelPrice{}
	for _, row := range rows {
		name := strings.TrimSpace(row.ModelName)
		if name == "" {
			continue
		}
		// Only fresh rows participate in cross-provider conflict detection.
		// Carried stale/retired rows collapse separately when billing matches.
		if row.Lifecycle != "" && row.Lifecycle != model.OfficialPriceLifecycleFresh {
			continue
		}
		if row.Stale {
			continue
		}
		byName[name] = append(byName[name], row)
	}
	for name, group := range byName {
		if len(group) < 2 {
			continue
		}
		for i := 1; i < len(group); i++ {
			if !officialPricesBillingFieldsEqual(group[0], group[i]) {
				return fmt.Errorf(
					"canonical model %q has conflicting official prices across providers %s and %s",
					name, group[0].Provider, group[i].Provider,
				)
			}
		}
	}
	return nil
}

// collapseEqualCanonicalOfficialRows folds same-canonical rows with identical
// complete billing fields into one official row. Display provider/source is
// chosen by stable registry DisplayOrder (then provider key), never input
// last-wins. Different prices fail closed.
func collapseEqualCanonicalOfficialRows(rows []model.OfficialModelPrice) ([]model.OfficialModelPrice, map[string][]string, error) {
	if len(rows) == 0 {
		return rows, nil, nil
	}
	byName := map[string][]model.OfficialModelPrice{}
	order := make([]string, 0, len(rows))
	for _, row := range rows {
		name := strings.TrimSpace(row.ModelName)
		if name == "" {
			continue
		}
		if _, ok := byName[name]; !ok {
			order = append(order, name)
		}
		byName[name] = append(byName[name], row)
	}

	out := make([]model.OfficialModelPrice, 0, len(order))
	folded := map[string][]string{}
	for _, name := range order {
		group := byName[name]
		if len(group) == 1 {
			out = append(out, group[0])
			continue
		}
		for i := 1; i < len(group); i++ {
			if !officialPricesBillingFieldsEqual(group[0], group[i]) {
				return nil, nil, fmt.Errorf(
					"canonical model %q has conflicting official prices across providers %s and %s",
					name, group[0].Provider, group[i].Provider,
				)
			}
		}
		winner := selectStableOfficialRow(group)
		providers := make([]string, 0, len(group))
		seenProv := map[string]struct{}{}
		for _, row := range group {
			p := strings.TrimSpace(row.Provider)
			if p == "" {
				continue
			}
			if _, ok := seenProv[p]; ok {
				continue
			}
			seenProv[p] = struct{}{}
			providers = append(providers, p)
		}
		sort.Strings(providers)
		if len(providers) > 1 {
			folded[name] = providers
		}
		out = append(out, winner)
	}
	return out, folded, nil
}

func selectStableOfficialRow(group []model.OfficialModelPrice) model.OfficialModelPrice {
	winner := group[0]
	for _, row := range group[1:] {
		wRank := catalogProviderDisplayRank(winner.Provider)
		rRank := catalogProviderDisplayRank(row.Provider)
		if rRank < wRank {
			winner = row
			continue
		}
		if rRank == wRank && strings.TrimSpace(row.Provider) < strings.TrimSpace(winner.Provider) {
			winner = row
		}
	}
	return winner
}

func catalogProviderDisplayRank(provider string) int {
	provider = strings.TrimSpace(provider)
	for _, desc := range catalogSourceRegistry {
		if desc.Provider == provider {
			return desc.DisplayOrder
		}
	}
	return 1 << 20
}

// officialPricesBillingFieldsEqual compares complete billing fields only.
// Provider/source identity is ignored so equal multi-source rows can collapse.
func officialPricesBillingFieldsEqual(a, b model.OfficialModelPrice) bool {
	return a.InputUSDPerMTokens == b.InputUSDPerMTokens &&
		a.OutputUSDPerMTokens == b.OutputUSDPerMTokens &&
		equalOptionalFloat(a.CacheReadUSDPerMTokens, b.CacheReadUSDPerMTokens) &&
		equalOptionalFloat(a.CacheWriteUSDPerMTokens, b.CacheWriteUSDPerMTokens) &&
		equalOptionalFloat(a.CacheWrite5mUSDPerMTokens, b.CacheWrite5mUSDPerMTokens) &&
		equalOptionalFloat(a.CacheWrite1hUSDPerMTokens, b.CacheWrite1hUSDPerMTokens) &&
		a.ModelRatio == b.ModelRatio &&
		a.CompletionRatio == b.CompletionRatio &&
		equalOptionalFloat(a.CacheRatio, b.CacheRatio) &&
		equalOptionalFloat(a.CreateCacheRatio, b.CreateCacheRatio) &&
		equalOptionalFloat(a.CreateCache5mRatio, b.CreateCache5mRatio) &&
		equalOptionalFloat(a.CreateCache1hRatio, b.CreateCache1hRatio)
}

// officialPricesBillingEqual retains the historical helper name for tests.
func officialPricesBillingEqual(a, b model.OfficialModelPrice) bool {
	if a.Provider == b.Provider {
		return true
	}
	return officialPricesBillingFieldsEqual(a, b)
}

func equalOptionalFloat(a, b *float64) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func validateAliasConflicts(aliases []model.CatalogModelAlias) error {
	// One expression+kind must map to exactly one canonical within a generation.
	type key struct {
		expr string
		kind string
	}
	seen := map[key]string{}
	patterns := make([]pricingruntime.AliasBinding, 0, len(aliases))
	for _, alias := range aliases {
		k := key{
			expr: strings.ToLower(strings.TrimSpace(alias.NormalizedExpression)),
			kind: strings.TrimSpace(alias.MatchKind),
		}
		if k.expr == "" {
			continue
		}
		canonical := strings.TrimSpace(alias.CanonicalModelID)
		if prev, ok := seen[k]; ok && prev != canonical {
			return fmt.Errorf("alias %q maps to multiple canonicals: %s and %s", k.expr, prev, canonical)
		}
		seen[k] = canonical
		if k.kind == model.CatalogAliasMatchPattern {
			patterns = append(patterns, pricingruntime.AliasBinding{
				Expression:       k.expr,
				MatchKind:        pricingruntime.MatchPattern,
				CanonicalModelID: canonical,
				Precedence:       alias.Precedence,
			})
		}
	}
	return pricingruntime.ValidatePatternAliasOverlaps(patterns)
}

func generateOfficialAliases(snapshotID string, row model.OfficialModelPrice) []model.CatalogModelAlias {
	name := strings.TrimSpace(row.ModelName)
	if name == "" {
		return nil
	}
	now := common.GetTimestamp()
	lifecycle := row.Lifecycle
	if lifecycle == "" {
		if row.Stale {
			lifecycle = model.OfficialPriceLifecycleStale
		} else {
			lifecycle = model.OfficialPriceLifecycleFresh
		}
	}
	out := []model.CatalogModelAlias{{
		SnapshotID:           snapshotID,
		NormalizedExpression: strings.ToLower(name),
		MatchKind:            model.CatalogAliasMatchExact,
		CanonicalModelID:     name,
		Provider:             row.Provider,
		Source:               model.CatalogAliasSourceOfficial,
		Evidence:             row.SourceURL,
		Lifecycle:            lifecycle,
		Precedence:           100,
		CreatedAt:            now,
	}}
	// Expand known compatibility aliases from the single pricing-alias SSOT.
	for _, alias := range officialCompatAliases(name) {
		if strings.EqualFold(alias, name) {
			continue
		}
		matchKind := model.CatalogAliasMatchExact
		precedence := 90
		if strings.Contains(alias, "*") {
			matchKind = model.CatalogAliasMatchPattern
			precedence = 50
		}
		out = append(out, model.CatalogModelAlias{
			SnapshotID:           snapshotID,
			NormalizedExpression: strings.ToLower(strings.TrimSpace(alias)),
			MatchKind:            matchKind,
			CanonicalModelID:     name,
			Provider:             row.Provider,
			Source:               model.CatalogAliasSourceOfficial,
			Evidence:             row.SourceURL,
			Lifecycle:            lifecycle,
			Precedence:           precedence,
			CreatedAt:            now,
		})
	}
	return out
}

func officialCompatAliases(canonical string) []string {
	return ratio_setting.PricingAliases(canonical)
}

func dedupeAliases(aliases []model.CatalogModelAlias) []model.CatalogModelAlias {
	type key struct {
		expr string
		kind string
	}
	seen := map[key]struct{}{}
	out := make([]model.CatalogModelAlias, 0, len(aliases))
	for _, alias := range aliases {
		k := key{
			expr: strings.ToLower(strings.TrimSpace(alias.NormalizedExpression)),
			kind: strings.TrimSpace(alias.MatchKind),
		}
		if k.expr == "" {
			continue
		}
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, alias)
	}
	return out
}

func collectSuspectProviders(providers []CatalogProviderCandidate) []string {
	out := make([]string, 0)
	for _, p := range providers {
		if p.Suspect && !p.ApprovalMatched {
			out = append(out, p.Provider)
		}
	}
	sort.Strings(out)
	return out
}

func providerRowsContentHash(rows []model.OfficialModelPrice) string {
	type rowHash struct {
		Model              string   `json:"model"`
		Provider           string   `json:"provider"`
		Input              float64  `json:"input"`
		Output             float64  `json:"output"`
		CacheRead          *float64 `json:"cache_read,omitempty"`
		CacheWrite         *float64 `json:"cache_write,omitempty"`
		CacheWrite5m       *float64 `json:"cache_write_5m,omitempty"`
		CacheWrite1h       *float64 `json:"cache_write_1h,omitempty"`
		ModelRatio         float64  `json:"model_ratio"`
		CompletionRatio    float64  `json:"completion_ratio"`
		CacheRatio         *float64 `json:"cache_ratio,omitempty"`
		CreateCacheRatio   *float64 `json:"create_cache_ratio,omitempty"`
		CreateCache5mRatio *float64 `json:"create_cache_5m_ratio,omitempty"`
		CreateCache1hRatio *float64 `json:"create_cache_1h_ratio,omitempty"`
		SourceURL          string   `json:"source_url,omitempty"`
	}
	items := make([]rowHash, 0, len(rows))
	for _, row := range rows {
		items = append(items, rowHash{
			Model:              row.ModelName,
			Provider:           row.Provider,
			Input:              row.InputUSDPerMTokens,
			Output:             row.OutputUSDPerMTokens,
			CacheRead:          row.CacheReadUSDPerMTokens,
			CacheWrite:         row.CacheWriteUSDPerMTokens,
			CacheWrite5m:       row.CacheWrite5mUSDPerMTokens,
			CacheWrite1h:       row.CacheWrite1hUSDPerMTokens,
			ModelRatio:         row.ModelRatio,
			CompletionRatio:    row.CompletionRatio,
			CacheRatio:         row.CacheRatio,
			CreateCacheRatio:   row.CreateCacheRatio,
			CreateCache5mRatio: row.CreateCache5mRatio,
			CreateCache1hRatio: row.CreateCache1hRatio,
			SourceURL:          row.SourceURL,
		})
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].Provider != items[j].Provider {
			return items[i].Provider < items[j].Provider
		}
		return items[i].Model < items[j].Model
	})
	raw, _ := json.Marshal(items)
	sum := sha256.Sum256(raw)
	return fmt.Sprintf("%x", sum)
}

func officialPriceContentHash(row model.OfficialModelPrice) string {
	return providerRowsContentHash([]model.OfficialModelPrice{row})
}

func computeCandidateHash(providers []CatalogProviderCandidate, rows []model.OfficialModelPrice, aliases []model.CatalogModelAlias, foldedSources map[string][]string) string {
	type providerPart struct {
		Provider        string `json:"provider"`
		Status          string `json:"status"`
		NormalizedCount int    `json:"normalized_count"`
		ContentHash     string `json:"content_hash,omitempty"`
		Suspect         bool   `json:"suspect,omitempty"`
		ApprovalMatched bool   `json:"approval_matched,omitempty"`
	}
	type aliasPart struct {
		Expr      string `json:"expr"`
		Kind      string `json:"kind"`
		Canonical string `json:"canonical"`
		Provider  string `json:"provider"`
	}
	type foldedPart struct {
		Canonical string   `json:"canonical"`
		Providers []string `json:"providers"`
	}
	parts := struct {
		Providers []providerPart `json:"providers"`
		RowsHash  string         `json:"rows_hash"`
		Aliases   []aliasPart    `json:"aliases"`
		Folded    []foldedPart   `json:"folded_canonical_sources,omitempty"`
	}{
		Providers: make([]providerPart, 0, len(providers)),
		RowsHash:  providerRowsContentHash(rows),
		Aliases:   make([]aliasPart, 0, len(aliases)),
	}
	for _, p := range providers {
		parts.Providers = append(parts.Providers, providerPart{
			Provider:        p.Provider,
			Status:          p.Status,
			NormalizedCount: p.NormalizedCount,
			ContentHash:     p.ContentHash,
			Suspect:         p.Suspect,
			ApprovalMatched: p.ApprovalMatched,
		})
	}
	for _, a := range aliases {
		parts.Aliases = append(parts.Aliases, aliasPart{
			Expr:      a.NormalizedExpression,
			Kind:      a.MatchKind,
			Canonical: a.CanonicalModelID,
			Provider:  a.Provider,
		})
	}
	sort.SliceStable(parts.Aliases, func(i, j int) bool {
		if parts.Aliases[i].Expr != parts.Aliases[j].Expr {
			return parts.Aliases[i].Expr < parts.Aliases[j].Expr
		}
		return parts.Aliases[i].Kind < parts.Aliases[j].Kind
	})
	if len(foldedSources) > 0 {
		keys := make([]string, 0, len(foldedSources))
		for k := range foldedSources {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			provs := append([]string(nil), foldedSources[k]...)
			sort.Strings(provs)
			parts.Folded = append(parts.Folded, foldedPart{Canonical: k, Providers: provs})
		}
	}
	raw, _ := json.Marshal(parts)
	sum := sha256.Sum256(raw)
	return fmt.Sprintf("%x", sum)
}

func providerCandidatesForManifest(providers []CatalogProviderCandidate, foldedSources map[string][]string) []map[string]any {
	out := make([]map[string]any, 0, len(providers)+1)
	for _, p := range providers {
		out = append(out, map[string]any{
			"provider":               p.Provider,
			"status":                 p.Status,
			"source_url":             p.SourceURL,
			"raw_count":              p.RawCount,
			"normalized_count":       p.NormalizedCount,
			"content_hash":           p.ContentHash,
			"previous_success_count": p.PreviousSuccessCount,
			"previous_success_hash":  p.PreviousSuccessHash,
			"suspect":                p.Suspect,
			"approval_matched":       p.ApprovalMatched,
			"error":                  p.Error,
		})
	}
	if len(foldedSources) > 0 {
		keys := make([]string, 0, len(foldedSources))
		for k := range foldedSources {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		folded := make([]map[string]any, 0, len(keys))
		for _, k := range keys {
			provs := append([]string(nil), foldedSources[k]...)
			sort.Strings(provs)
			folded = append(folded, map[string]any{
				"canonical": k,
				"providers": provs,
			})
		}
		out = append(out, map[string]any{
			"folded_canonical_sources": folded,
		})
	}
	return out
}

// buildExpandedCatalogSyncDiff compares identity, provider, raw USD, normalized
// ratios, source, and lifecycle — not only model/completion ratios.
func buildExpandedCatalogSyncDiff(previous, next []model.OfficialModelPrice) *CatalogSyncDiff {
	prevByName := make(map[string]model.OfficialModelPrice, len(previous))
	for _, row := range previous {
		prevByName[row.ModelName] = row
	}
	nextByName := make(map[string]model.OfficialModelPrice, len(next))
	for _, row := range next {
		nextByName[row.ModelName] = row
	}

	diff := &CatalogSyncDiff{}
	for name, row := range nextByName {
		prev, ok := prevByName[name]
		if !ok {
			diff.Added = append(diff.Added, name)
			continue
		}
		if catalogPriceRowChanged(prev, row) {
			diff.Changed = append(diff.Changed, name)
			continue
		}
		diff.Unchanged++
	}
	for name := range prevByName {
		if _, ok := nextByName[name]; !ok {
			diff.Removed = append(diff.Removed, name)
		}
	}
	sort.Strings(diff.Added)
	sort.Strings(diff.Changed)
	sort.Strings(diff.Removed)
	return diff
}

func catalogPriceRowChanged(prev, next model.OfficialModelPrice) bool {
	if prev.Provider != next.Provider {
		return true
	}
	if prev.ModelRatio != next.ModelRatio || prev.CompletionRatio != next.CompletionRatio {
		return true
	}
	if prev.InputUSDPerMTokens != next.InputUSDPerMTokens || prev.OutputUSDPerMTokens != next.OutputUSDPerMTokens {
		return true
	}
	if !equalOptionalFloat(prev.CacheReadUSDPerMTokens, next.CacheReadUSDPerMTokens) ||
		!equalOptionalFloat(prev.CacheWriteUSDPerMTokens, next.CacheWriteUSDPerMTokens) ||
		!equalOptionalFloat(prev.CacheWrite5mUSDPerMTokens, next.CacheWrite5mUSDPerMTokens) ||
		!equalOptionalFloat(prev.CacheWrite1hUSDPerMTokens, next.CacheWrite1hUSDPerMTokens) ||
		!equalOptionalFloat(prev.CacheRatio, next.CacheRatio) ||
		!equalOptionalFloat(prev.CreateCacheRatio, next.CreateCacheRatio) ||
		!equalOptionalFloat(prev.CreateCache5mRatio, next.CreateCache5mRatio) ||
		!equalOptionalFloat(prev.CreateCache1hRatio, next.CreateCache1hRatio) {
		return true
	}
	if prev.SourceURL != next.SourceURL {
		return true
	}
	if prev.Stale != next.Stale {
		return true
	}
	prevLife := prev.Lifecycle
	if prevLife == "" {
		if prev.Stale {
			prevLife = model.OfficialPriceLifecycleStale
		} else {
			prevLife = model.OfficialPriceLifecycleFresh
		}
	}
	nextLife := next.Lifecycle
	if nextLife == "" {
		if next.Stale {
			nextLife = model.OfficialPriceLifecycleStale
		} else {
			nextLife = model.OfficialPriceLifecycleFresh
		}
	}
	return prevLife != nextLife
}

// DefaultCatalogSourceProviders returns the closed official provider key list.
func DefaultCatalogSourceProviders() []string {
	return append([]string(nil), model.DefaultCatalogSourceProviders...)
}
