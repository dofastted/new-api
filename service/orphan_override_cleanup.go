package service

import (
	"errors"
	"sort"

	"github.com/QuantumNous/new-api/model"
)

// OrphanOverrideCandidate is a manual override not tied to catalog/registry/ability.
type OrphanOverrideCandidate struct {
	ModelName string `json:"model_name"`
	Origin    string `json:"origin"`
}

// OrphanOverrideCleanupReport is the dry-run/apply result for Phase 6 cleanup.
type OrphanOverrideCleanupReport struct {
	DryRun          bool                      `json:"dry_run"`
	TotalOverrides  int                       `json:"total_overrides"`
	CandidateCount  int                       `json:"candidate_count"`
	DeletedCount    int                       `json:"deleted_count"`
	Candidates      []OrphanOverrideCandidate `json:"candidates,omitempty"`
	PreservedOrigins map[string]int           `json:"preserved_by_origin,omitempty"`
}

// PlanOrphanOverrideCleanup lists orphan legacy overrides eligible for cleanup.
// A candidate must:
// - have no registry model row
// - have no enabled ability
// - not be present in active official catalog
// - origin is legacy_option (default) unless includeAllOrigins
func PlanOrphanOverrideCleanup(includeAllOrigins bool) (*OrphanOverrideCleanupReport, error) {
	overrides, err := model.GetAllModelPricingOverrides()
	if err != nil {
		return nil, err
	}
	registry, err := model.ListModelNames()
	if err != nil {
		return nil, err
	}
	abilities, err := model.ListEnabledAbilityModelNames()
	if err != nil {
		return nil, err
	}
	officialRows, err := model.GetActiveOfficialPricingRows()
	if err != nil {
		return nil, err
	}

	keep := make(map[string]struct{}, len(registry)+len(abilities)+len(officialRows))
	for _, name := range registry {
		keep[name] = struct{}{}
	}
	for _, name := range abilities {
		keep[name] = struct{}{}
	}
	for _, row := range officialRows {
		keep[row.ModelName] = struct{}{}
	}

	report := &OrphanOverrideCleanupReport{
		DryRun:           true,
		TotalOverrides:   len(overrides),
		PreservedOrigins: map[string]int{},
	}
	for _, item := range overrides {
		if _, ok := keep[item.ModelName]; ok {
			report.PreservedOrigins[item.Origin]++
			continue
		}
		if !includeAllOrigins && item.Origin != model.ModelPricingOverrideOriginLegacyOption {
			report.PreservedOrigins[item.Origin]++
			continue
		}
		report.Candidates = append(report.Candidates, OrphanOverrideCandidate{
			ModelName: item.ModelName,
			Origin:    item.Origin,
		})
	}
	sort.Slice(report.Candidates, func(i, j int) bool {
		return report.Candidates[i].ModelName < report.Candidates[j].ModelName
	})
	report.CandidateCount = len(report.Candidates)
	return report, nil
}

// ErrOrphanOverrideCleanupApplyDisabled is returned by Apply until Phase I
// finishes the full safety contract (backup gates, hash/count checks, audit).
var ErrOrphanOverrideCleanupApplyDisabled = errors.New("orphan override cleanup apply is temporarily disabled until the Phase I safety contract is complete")

// ApplyOrphanOverrideCleanup is intentionally fail-closed. Plan remains
// available for read-only audit; no confirm token or include_all_origins
// combination may delete rows until the maintenance contract lands.
func ApplyOrphanOverrideCleanup(confirmToken string, includeAllOrigins bool) (*OrphanOverrideCleanupReport, error) {
	_ = confirmToken
	_ = includeAllOrigins
	return nil, ErrOrphanOverrideCleanupApplyDisabled
}
