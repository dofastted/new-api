package service

import (
	"fmt"
	"sort"
	"strings"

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

// ApplyOrphanOverrideCleanup deletes planned candidates. Pass confirmToken == "DELETE_ORPHAN_OVERRIDES".
func ApplyOrphanOverrideCleanup(confirmToken string, includeAllOrigins bool) (*OrphanOverrideCleanupReport, error) {
	if strings.TrimSpace(confirmToken) != "DELETE_ORPHAN_OVERRIDES" {
		return nil, fmt.Errorf("refusing apply without confirm token DELETE_ORPHAN_OVERRIDES")
	}
	report, err := PlanOrphanOverrideCleanup(includeAllOrigins)
	if err != nil {
		return nil, err
	}
	report.DryRun = false
	if report.CandidateCount == 0 {
		return report, nil
	}
	names := make([]string, 0, len(report.Candidates))
	for _, c := range report.Candidates {
		names = append(names, c.ModelName)
	}
	deleted, err := model.DeleteModelPricingOverridesByNames(names)
	if err != nil {
		return report, err
	}
	report.DeletedCount = int(deleted)
	if err := model.RefreshPricingRuntime(); err != nil {
		return report, fmt.Errorf("deleted %d overrides but runtime refresh failed: %w", deleted, err)
	}
	return report, nil
}
