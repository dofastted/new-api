package service

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
)

const (
	CatalogSyncModeFull         = "full"
	CatalogSyncModePricingOnly  = "pricing-only"  // deprecated: normalized to full
	CatalogSyncModeMetadataOnly = "metadata-only" // deprecated: normalized to full
	CatalogSyncModeDryRun       = "dry-run"

	CatalogSyncStatusSucceeded                   = "succeeded"
	CatalogSyncStatusDryRun                      = "dry_run"
	CatalogSyncStatusCommittedReconciliationPend = "committed_reconciliation_pending"
	CatalogSyncStatusFailed                      = "failed"
)

// CatalogSyncRequest is the unified write-path request for official catalog sync.
type CatalogSyncRequest struct {
	Mode        string `json:"mode"`
	DryRun      bool   `json:"dry_run,omitempty"`
	Calibrate   bool   `json:"calibrate,omitempty"`
	Trigger     string `json:"trigger,omitempty"`
	RequestedBy string `json:"requested_by,omitempty"`
	RunID       string `json:"run_id,omitempty"`
	// SuspectApprovals binds exact one-use approvals for suspect provider drops.
	// Keyed by provider. Empty means only persisted source-state approvals apply.
	SuspectApprovals map[string]CatalogSuspectApproval `json:"-"`
}

// CatalogSyncDiff summarizes dry-run / pre-commit catalog changes.
type CatalogSyncDiff struct {
	Added     []string `json:"added,omitempty"`
	Removed   []string `json:"removed,omitempty"`
	Changed   []string `json:"changed,omitempty"`
	Unchanged int      `json:"unchanged"`
}

// CatalogSyncResult is the unified result returned by SyncService and catalog APIs.
type CatalogSyncResult struct {
	Mode                   string                           `json:"mode"`
	Status                 string                           `json:"status"`
	Trigger                string                           `json:"trigger,omitempty"`
	RequestedBy            string                           `json:"requested_by,omitempty"`
	RunID                  string                           `json:"run_id,omitempty"`
	SnapshotID             string                           `json:"snapshot_id,omitempty"`
	PreviousSnapshotID     string                           `json:"previous_snapshot_id,omitempty"`
	CandidateHash          string                           `json:"candidate_hash,omitempty"`
	SourceManifest         string                           `json:"source_manifest,omitempty"`
	EntriesCount           int                              `json:"entries_count"`
	Sources                []OfficialPricingSource          `json:"sources,omitempty"`
	Counts                 map[string]int                   `json:"counts,omitempty"`
	Errors                 map[string]string                `json:"errors,omitempty"`
	DisabledProviders      map[string]string                `json:"disabled_providers,omitempty"`
	SuspectProviders       []string                         `json:"suspect_providers,omitempty"`
	FreshCount             int                              `json:"fresh_count,omitempty"`
	CarriedCount           int                              `json:"carried_count,omitempty"`
	StaleCount             int                              `json:"stale_count,omitempty"`
	RetiredCount           int                              `json:"retired_count,omitempty"`
	RemovedCount           int                              `json:"removed_count,omitempty"`
	MetadataSync           *OfficialModelMetadataSyncResult `json:"metadata_sync,omitempty"`
	Diff                   *CatalogSyncDiff                 `json:"diff,omitempty"`
	RuntimeRevision        int64                            `json:"runtime_revision,omitempty"`
	ExpectedRevision       int64                            `json:"expected_revision,omitempty"`
	Calibrated             bool                             `json:"calibrated,omitempty"`
	LegacyMigrationSkipped bool                             `json:"legacy_migration_skipped"`
}

// CatalogSyncStatus is the read model for GET /api/catalog/status.
// Canonical coordinator is always catalog_sync (no dual-track switch).
type CatalogSyncStatus struct {
	Coordinator          string                         `json:"coordinator"`
	ActiveSnapshotID     string                         `json:"active_snapshot_id,omitempty"`
	ActiveEntriesCount   int                            `json:"active_entries_count"`
	LatestSucceeded      *model.OfficialPricingSnapshot `json:"latest_succeeded,omitempty"`
	LatestFailed         *model.OfficialPricingSnapshot `json:"latest_failed,omitempty"`
	LatestTask           any                            `json:"latest_task,omitempty"`
	RuntimeRevision      int64                          `json:"runtime_revision"`
	ProviderCounts       map[string]int                 `json:"provider_counts,omitempty"`
	Sources              []OfficialPricingSource        `json:"sources"`
}

func normalizeCatalogSyncMode(mode string, dryRun bool) (string, error) {
	mode = strings.TrimSpace(strings.ToLower(mode))
	if dryRun || mode == CatalogSyncModeDryRun {
		return CatalogSyncModeDryRun, nil
	}
	switch mode {
	case "", CatalogSyncModeFull:
		return CatalogSyncModeFull, nil
	case CatalogSyncModePricingOnly, CatalogSyncModeMetadataOnly:
		// Deprecated split modes collapse into the single full Candidate Catalog activation.
		return CatalogSyncModeFull, nil
	default:
		return "", fmt.Errorf("unsupported catalog sync mode: %s", mode)
	}
}

// RunCatalogSync is the single write orchestrator for official catalog sync.
// Preview (dry-run) shares fetch/normalize/validate/diff and never commits.
func RunCatalogSync(ctx context.Context, req CatalogSyncRequest) (*CatalogSyncResult, error) {
	mode, err := normalizeCatalogSyncMode(req.Mode, req.DryRun)
	if err != nil {
		return nil, err
	}
	req.Mode = mode
	// Calibrate is ignored: no double-refresh / ResetFallback side path.
	req.Calibrate = false
	if req.RunID == "" {
		req.RunID = model.NewOfficialPricingSnapshotID()
	}

	if mode == CatalogSyncModeDryRun {
		return runCatalogSyncDryRun(ctx, req)
	}
	return runCatalogSyncFull(ctx, req)
}

func runCatalogSyncFull(ctx context.Context, req CatalogSyncRequest) (*CatalogSyncResult, error) {
	sources, err := EnabledOfficialPricingSources()
	if err != nil {
		return nil, err
	}
	snapshotID := req.RunID
	if !strings.HasPrefix(snapshotID, "op_") {
		snapshotID = model.NewOfficialPricingSnapshotID()
	}

	result := &CatalogSyncResult{
		Mode:                   CatalogSyncModeFull,
		Trigger:                req.Trigger,
		RequestedBy:            req.RequestedBy,
		RunID:                  req.RunID,
		SnapshotID:             snapshotID,
		Sources:                sources,
		Errors:                 map[string]string{},
		LegacyMigrationSkipped: true,
	}

	manifest, err := BuildCatalogCandidateManifest(ctx, snapshotID, CatalogCandidateBuildOptions{
		RunID:     req.RunID,
		Sources:   sources,
		Approvals: req.SuspectApprovals,
	})
	applyCandidateManifestToResult(result, manifest)
	if err != nil {
		result.Status = CatalogSyncStatusFailed
		_ = model.RecordFailedOfficialPricingSnapshot(snapshotID, officialPricingSourcesText(sources), err)
		return result, err
	}
	if manifest == nil || len(manifest.Rows) == 0 {
		err = fmt.Errorf("official pricing sync produced no rows")
		result.Status = CatalogSyncStatusFailed
		_ = model.RecordFailedOfficialPricingSnapshot(snapshotID, officialPricingSourcesText(sources), err)
		return result, err
	}

	// Atomic activation: prospective validate → CAS pointer/revision +
	// prices/aliases/baselines/drafts/run → publish prepared generation.
	// No second metadata overwrite writer (Phase D owns local metadata).
	// Legacy official maps advance only inside successful publish, never while
	// shadow remains on the previous complete generation.
	publishResult, actErr := ActivateAndPublishCatalogGeneration(manifest, req, sources)
	if actErr != nil {
		result.Status = CatalogSyncStatusFailed
		if errors.Is(actErr, model.ErrCatalogActivationCASConflict) {
			result.Errors["cas"] = actErr.Error()
		}
		return result, actErr
	}
	if publishResult != nil && publishResult.Activation != nil {
		result.SnapshotID = publishResult.Activation.SnapshotID
		result.PreviousSnapshotID = publishResult.Activation.PreviousSnapshotID
		result.RuntimeRevision = publishResult.Activation.CommittedRevision
		result.EntriesCount = len(manifest.Rows)
		result.Diff = manifest.Diff
		// Draft-only metadata projection: activation never overwrites local rows.
		result.MetadataSync = &OfficialModelMetadataSyncResult{
			CreatedModels:  publishResult.Activation.DraftsCreated,
			UpdatedModels:  0,
			CreatedVendors: 0,
			SkippedModels:  []string{},
			CreatedList:    []string{},
			UpdatedList:    []string{},
			Source:         officialMetadataSource(len(manifest.Rows)),
		}
	}

	if publishResult != nil && publishResult.PublishPending {
		result.Status = CatalogSyncStatusCommittedReconciliationPend
		if publishResult.PublishError != "" {
			result.Errors["publish"] = publishResult.PublishError
		}
		// Typed pending: outer handlers must not rewrite the catalog run to failed.
		return result, fmt.Errorf("%w: snapshot=%s revision=%d", ErrCatalogPublishPending, result.SnapshotID, result.RuntimeRevision)
	}

	if _, recErr := RecoverCommittedCatalogPublications(ctx); recErr != nil {
		common.SysLog(fmt.Sprintf("catalog publish recovery after sync: %v", recErr))
	}

	result.Status = CatalogSyncStatusSucceeded
	return result, nil
}

func runCatalogSyncDryRun(ctx context.Context, req CatalogSyncRequest) (*CatalogSyncResult, error) {
	sources, err := EnabledOfficialPricingSources()
	if err != nil {
		return nil, err
	}
	snapshotID := model.NewOfficialPricingSnapshotID()
	result := &CatalogSyncResult{
		Mode:                   CatalogSyncModeDryRun,
		Status:                 CatalogSyncStatusDryRun,
		Trigger:                req.Trigger,
		RequestedBy:            req.RequestedBy,
		RunID:                  req.RunID,
		SnapshotID:             snapshotID,
		Sources:                sources,
		Errors:                 map[string]string{},
		LegacyMigrationSkipped: true,
	}

	beforeActive, _ := model.GetActiveOfficialPricingRows()
	beforeOverrides, _ := model.GetAllModelPricingOverrides()
	beforeRevision, _ := model.GetPricingRuntimeRevision()
	beforeSourceStates, _ := model.ListCatalogSourceStates()

	manifest, err := BuildCatalogCandidateManifest(ctx, snapshotID, CatalogCandidateBuildOptions{
		RunID:     req.RunID,
		Sources:   sources,
		Approvals: req.SuspectApprovals,
	})
	applyCandidateManifestToResult(result, manifest)
	if err != nil {
		result.Status = CatalogSyncStatusFailed
		// Preview must still fail closed without mutating active state.
		afterActive, _ := model.GetActiveOfficialPricingRows()
		afterOverrides, _ := model.GetAllModelPricingOverrides()
		afterRevision, _ := model.GetPricingRuntimeRevision()
		if len(beforeActive) != len(afterActive) || len(beforeOverrides) != len(afterOverrides) || beforeRevision != afterRevision {
			return result, fmt.Errorf("dry-run mutated pricing SSOT tables: %w", err)
		}
		return result, err
	}
	if manifest != nil {
		result.EntriesCount = len(manifest.Rows)
		result.Diff = manifest.Diff
	}

	afterActive, _ := model.GetActiveOfficialPricingRows()
	afterOverrides, _ := model.GetAllModelPricingOverrides()
	afterRevision, _ := model.GetPricingRuntimeRevision()
	afterSourceStates, _ := model.ListCatalogSourceStates()
	if len(beforeActive) != len(afterActive) ||
		len(beforeOverrides) != len(afterOverrides) ||
		beforeRevision != afterRevision ||
		!catalogSourceStatesUnchanged(beforeSourceStates, afterSourceStates) {
		result.Status = CatalogSyncStatusFailed
		return result, fmt.Errorf("dry-run mutated pricing SSOT tables")
	}
	result.RuntimeRevision = afterRevision
	result.Status = CatalogSyncStatusDryRun
	return result, nil
}

func applyCandidateManifestToResult(result *CatalogSyncResult, manifest *CatalogCandidateManifest) {
	if result == nil || manifest == nil {
		return
	}
	result.SnapshotID = manifest.SnapshotID
	result.PreviousSnapshotID = manifest.PreviousSnapshotID
	result.CandidateHash = manifest.CandidateHash
	result.SourceManifest = manifest.SourceManifestJSON
	result.ExpectedRevision = manifest.ExpectedRevision
	result.Counts = cloneStringIntMap(manifest.Counts)
	result.Errors = cloneStringMap(manifest.Errors)
	result.DisabledProviders = cloneStringMap(manifest.DisabledProviders)
	result.SuspectProviders = append([]string(nil), manifest.SuspectProviders...)
	result.FreshCount = manifest.FreshCount
	result.CarriedCount = manifest.CarriedCount
	result.StaleCount = manifest.StaleCount
	result.RetiredCount = manifest.RetiredCount
}

func catalogSourceStatesUnchanged(before, after []model.CatalogSourceState) bool {
	if len(before) != len(after) {
		return false
	}
	byProvider := make(map[string]model.CatalogSourceState, len(before))
	for _, state := range before {
		byProvider[state.Provider] = state
	}
	for _, state := range after {
		prev, ok := byProvider[state.Provider]
		if !ok {
			return false
		}
		if prev.Enabled != state.Enabled ||
			prev.Version != state.Version ||
			prev.LastSuccessCount != state.LastSuccessCount ||
			prev.LastSuccessContentHash != state.LastSuccessContentHash ||
			prev.ApprovedSuspectHash != state.ApprovedSuspectHash ||
			prev.LastResult != state.LastResult {
			return false
		}
	}
	return true
}

func cloneStringIntMap(in map[string]int) map[string]int {
	if len(in) == 0 {
		return map[string]int{}
	}
	out := make(map[string]int, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func (r *CatalogSyncResult) ProviderCountsFill(rows []model.OfficialModelPrice) {
	if r.Counts == nil {
		r.Counts = map[string]int{}
	}
	for _, row := range rows {
		r.Counts[row.Provider]++
	}
}

func mustActiveOfficialRows() []model.OfficialModelPrice {
	rows, err := model.GetActiveOfficialPricingRows()
	if err != nil {
		return nil
	}
	return rows
}

func buildCatalogSyncDiff(previous, next []model.OfficialModelPrice) *CatalogSyncDiff {
	return buildExpandedCatalogSyncDiff(previous, next)
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return map[string]string{}
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// GetCatalogSyncStatus assembles status for admin/root catalog health views.
func GetCatalogSyncStatus(ctx context.Context) (*CatalogSyncStatus, error) {
	_ = ctx
	status := &CatalogSyncStatus{
		Coordinator: model.SystemTaskTypeCatalogSync,
		Sources:     DefaultOfficialPricingSources(),
	}
	rows, err := model.GetActiveOfficialPricingRows()
	if err != nil {
		return nil, err
	}
	status.ActiveEntriesCount = len(rows)
	status.ProviderCounts = map[string]int{}
	for _, row := range rows {
		if status.ActiveSnapshotID == "" {
			status.ActiveSnapshotID = row.SnapshotID
		}
		status.ProviderCounts[row.Provider]++
	}
	if snap, err := model.GetLatestOfficialPricingSnapshotByStatus(model.OfficialPricingSnapshotStatusSucceeded); err == nil {
		status.LatestSucceeded = snap
	}
	if snap, err := model.GetLatestOfficialPricingSnapshotByStatus(model.OfficialPricingSnapshotStatusFailed); err == nil {
		status.LatestFailed = snap
	}
	if task, err := model.GetLatestSystemTask(model.SystemTaskTypeCatalogSync); err == nil && task != nil {
		status.LatestTask = task.ToResponse()
	} else if task, err := model.GetLatestSystemTask(model.SystemTaskTypeOfficialPricingSync); err == nil && task != nil {
		// History-only fallback for pre-cutover rows.
		status.LatestTask = task.ToResponse()
	}
	if rev, err := model.GetPricingRuntimeRevision(); err == nil {
		status.RuntimeRevision = rev
	}
	return status, nil
}

// PreviewCatalogDiff is the dry-run entry used by catalog diff APIs.
func PreviewCatalogDiff(ctx context.Context, requestedBy string) (*CatalogSyncResult, error) {
	return RunCatalogSync(ctx, CatalogSyncRequest{
		Mode:        CatalogSyncModeDryRun,
		Trigger:     "catalog_diff",
		RequestedBy: requestedBy,
	})
}
