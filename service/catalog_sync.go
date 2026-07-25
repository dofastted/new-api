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
	CatalogSyncModePricingOnly  = "pricing-only"
	CatalogSyncModeMetadataOnly = "metadata-only"
	CatalogSyncModeDryRun       = "dry-run"

	CatalogSyncStatusSucceeded                   = "succeeded"
	CatalogSyncStatusDryRun                      = "dry_run"
	CatalogSyncStatusCommittedReconciliationPend = "committed_reconciliation_pending"
	CatalogSyncStatusFailed                      = "failed"

	catalogSyncV2EnvKey = "CATALOG_SYNC_V2_ENABLED"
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
type CatalogSyncStatus struct {
	V2Enabled            bool                     `json:"v2_enabled"`
	ActiveSnapshotID     string                   `json:"active_snapshot_id,omitempty"`
	ActiveEntriesCount   int                      `json:"active_entries_count"`
	LatestSucceeded      *model.OfficialPricingSnapshot `json:"latest_succeeded,omitempty"`
	LatestFailed         *model.OfficialPricingSnapshot `json:"latest_failed,omitempty"`
	LatestTask           any                      `json:"latest_task,omitempty"`
	RuntimeRevision      int64                    `json:"runtime_revision"`
	ProviderCounts       map[string]int           `json:"provider_counts,omitempty"`
	Sources              []OfficialPricingSource  `json:"sources"`
}

// CatalogSyncV2Enabled selects the unified orchestrator. When false, legacy
// SyncOfficialPricing path is used by wrappers. Only one path may write.
func CatalogSyncV2Enabled() bool {
	return common.GetEnvOrDefaultBool(catalogSyncV2EnvKey, true)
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
		return mode, nil
	default:
		return "", fmt.Errorf("unsupported catalog sync mode: %s", mode)
	}
}

// RunCatalogSync is the single write orchestrator for official catalog sync.
func RunCatalogSync(ctx context.Context, req CatalogSyncRequest) (*CatalogSyncResult, error) {
	mode, err := normalizeCatalogSyncMode(req.Mode, req.DryRun)
	if err != nil {
		return nil, err
	}
	req.Mode = mode
	if req.RunID == "" {
		req.RunID = model.NewOfficialPricingSnapshotID()
	}

	switch mode {
	case CatalogSyncModeDryRun:
		return runCatalogSyncDryRun(ctx, req)
	case CatalogSyncModeMetadataOnly:
		return runCatalogSyncMetadataOnly(ctx, req)
	case CatalogSyncModePricingOnly:
		return runCatalogSyncPricing(ctx, req, false)
	default:
		return runCatalogSyncPricing(ctx, req, true)
	}
}

func runCatalogSyncMetadataOnly(ctx context.Context, req CatalogSyncRequest) (*CatalogSyncResult, error) {
	_ = ctx
	result := &CatalogSyncResult{
		Mode:                   CatalogSyncModeMetadataOnly,
		Trigger:                req.Trigger,
		RequestedBy:            req.RequestedBy,
		RunID:                  req.RunID,
		LegacyMigrationSkipped: true,
		Sources:                DefaultOfficialPricingSources(),
		Errors:                 map[string]string{},
	}

	previousID, _ := model.GetActiveOfficialPricingSnapshotID()
	result.PreviousSnapshotID = previousID
	result.SnapshotID = previousID

	rows, err := model.GetActiveOfficialPricingRows()
	if err != nil {
		result.Status = CatalogSyncStatusFailed
		return result, err
	}
	result.EntriesCount = len(rows)
	result.ProviderCountsFill(rows)

	metadataResult, err := syncOfficialModelMetadataRows(rows)
	if err != nil {
		result.Status = CatalogSyncStatusFailed
		result.Errors["metadata"] = err.Error()
		return result, err
	}
	result.MetadataSync = metadataResult

	if err := model.RefreshPricingRuntime(); err != nil {
		result.Status = CatalogSyncStatusCommittedReconciliationPend
		result.Errors["runtime"] = err.Error()
		revision, _ := model.GetPricingRuntimeRevision()
		result.RuntimeRevision = revision
		return result, fmt.Errorf("catalog metadata reconciled, but runtime refresh failed; automatic retry is pending: %w", err)
	}
	if req.Calibrate {
		if err := ResetFallbackModelPricing(); err != nil {
			result.Status = CatalogSyncStatusCommittedReconciliationPend
			result.Errors["calibrate"] = err.Error()
			return result, err
		}
		result.Calibrated = true
	}
	revision, _ := model.GetPricingRuntimeRevision()
	result.RuntimeRevision = revision
	result.Status = CatalogSyncStatusSucceeded
	return result, nil
}

func runCatalogSyncPricing(ctx context.Context, req CatalogSyncRequest, reconcileMetadata bool) (*CatalogSyncResult, error) {
	sources, err := EnabledOfficialPricingSources()
	if err != nil {
		return nil, err
	}
	snapshotID := req.RunID
	if !strings.HasPrefix(snapshotID, "op_") {
		snapshotID = model.NewOfficialPricingSnapshotID()
	}

	result := &CatalogSyncResult{
		Mode:                   req.Mode,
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

	// Unapproved suspect providers do not block activation of carried state, but
	// surface as suspect status for operators. Fresh suspect rows are only
	// accepted when approval matched (already applied in assemble).
	rows := manifest.Rows
	result.EntriesCount = len(rows)
	result.Diff = manifest.Diff

	if err := model.ReplaceActiveOfficialPricing(snapshotID, officialPricingSourcesText(sources), rows); err != nil {
		result.Status = CatalogSyncStatusFailed
		return result, err
	}

	var reconciliationErrors []error
	if reconcileMetadata {
		// C1 keeps the compatibility metadata path; Phase D stops overwrites.
		// Activation must not leave a second active price writer.
		metadataResult, metadataErr := syncOfficialModelMetadataRows(rows)
		if metadataErr != nil {
			result.Errors["metadata"] = metadataErr.Error()
			reconciliationErrors = append(reconciliationErrors, fmt.Errorf("metadata sync: %w", metadataErr))
		} else {
			result.MetadataSync = metadataResult
		}
	}

	if refreshErr := model.RefreshPricingRuntime(); refreshErr != nil {
		result.Errors["runtime"] = refreshErr.Error()
		reconciliationErrors = append(reconciliationErrors, fmt.Errorf("runtime refresh: %w", refreshErr))
	}
	if req.Calibrate {
		if calibrateErr := ResetFallbackModelPricing(); calibrateErr != nil {
			result.Errors["calibrate"] = calibrateErr.Error()
			reconciliationErrors = append(reconciliationErrors, fmt.Errorf("calibrate: %w", calibrateErr))
		} else {
			result.Calibrated = true
		}
	}

	revision, _ := model.GetPricingRuntimeRevision()
	result.RuntimeRevision = revision

	if len(reconciliationErrors) > 0 {
		result.Status = CatalogSyncStatusCommittedReconciliationPend
		return result, fmt.Errorf("official pricing snapshot %s was committed, but reconciliation failed; automatic retry is pending: %w", snapshotID, errors.Join(reconciliationErrors...))
	}
	if len(result.SuspectProviders) > 0 {
		result.Status = CatalogSyncStatusSucceeded
	} else {
		result.Status = CatalogSyncStatusSucceeded
	}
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
		V2Enabled: CatalogSyncV2Enabled(),
		Sources:   DefaultOfficialPricingSources(),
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
