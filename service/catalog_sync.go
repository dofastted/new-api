package service

import (
	"context"
	"errors"
	"fmt"
	"sort"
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
}

// CatalogSyncDiff summarizes dry-run / pre-commit catalog changes.
type CatalogSyncDiff struct {
	Added    []string `json:"added,omitempty"`
	Removed  []string `json:"removed,omitempty"`
	Changed  []string `json:"changed,omitempty"`
	Unchanged int     `json:"unchanged"`
}

// CatalogSyncResult is the unified result returned by SyncService and catalog APIs.
type CatalogSyncResult struct {
	Mode                 string                           `json:"mode"`
	Status               string                           `json:"status"`
	Trigger              string                           `json:"trigger,omitempty"`
	RequestedBy          string                           `json:"requested_by,omitempty"`
	RunID                string                           `json:"run_id,omitempty"`
	SnapshotID           string                           `json:"snapshot_id,omitempty"`
	PreviousSnapshotID   string                           `json:"previous_snapshot_id,omitempty"`
	EntriesCount         int                              `json:"entries_count"`
	Sources              []OfficialPricingSource          `json:"sources,omitempty"`
	Counts               map[string]int                   `json:"counts,omitempty"`
	Errors               map[string]string                `json:"errors,omitempty"`
	FreshCount           int                              `json:"fresh_count,omitempty"`
	CarriedCount         int                              `json:"carried_count,omitempty"`
	StaleCount           int                              `json:"stale_count,omitempty"`
	RemovedCount         int                              `json:"removed_count,omitempty"`
	MetadataSync         *OfficialModelMetadataSyncResult `json:"metadata_sync,omitempty"`
	Diff                 *CatalogSyncDiff                 `json:"diff,omitempty"`
	RuntimeRevision      int64                            `json:"runtime_revision,omitempty"`
	Calibrated           bool                             `json:"calibrated,omitempty"`
	LegacyMigrationSkipped bool                           `json:"legacy_migration_skipped"`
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
	previousID, _ := model.GetActiveOfficialPricingSnapshotID()
	result.PreviousSnapshotID = previousID

	entries, pricingResult, err := FetchOfficialPricing(ctx, snapshotID, sources)
	if pricingResult != nil {
		result.Counts = pricingResult.Counts
		result.Errors = cloneStringMap(pricingResult.Errors)
	}
	if err != nil {
		result.Status = CatalogSyncStatusFailed
		_ = model.RecordFailedOfficialPricingSnapshot(snapshotID, officialPricingSourcesText(sources), err)
		return result, err
	}

	rows := officialPricingRowsFromEntries(snapshotID, entries)
	rows, err = mergeOfficialPricingRows(snapshotID, rows, result.Errors, pricingResult)
	if err != nil {
		result.Status = CatalogSyncStatusFailed
		_ = model.RecordFailedOfficialPricingSnapshot(snapshotID, officialPricingSourcesText(sources), err)
		return result, err
	}
	if pricingResult != nil {
		result.FreshCount = pricingResult.FreshCount
		result.CarriedCount = pricingResult.CarriedCount
		result.StaleCount = pricingResult.StaleCount
		result.RemovedCount = pricingResult.RemovedCount
	}
	if len(rows) == 0 {
		err = fmt.Errorf("official pricing sync produced no rows")
		result.Status = CatalogSyncStatusFailed
		_ = model.RecordFailedOfficialPricingSnapshot(snapshotID, officialPricingSourcesText(sources), err)
		return result, err
	}

	result.EntriesCount = len(rows)
	result.Diff = buildCatalogSyncDiff(mustActiveOfficialRows(), rows)

	if err := model.ReplaceActiveOfficialPricing(snapshotID, officialPricingSourcesText(sources), rows); err != nil {
		result.Status = CatalogSyncStatusFailed
		return result, err
	}

	var reconciliationErrors []error
	if reconcileMetadata {
		metadataResult, metadataErr := syncOfficialModelMetadataRows(rows)
		if metadataErr != nil {
			result.Errors["metadata"] = metadataErr.Error()
			reconciliationErrors = append(reconciliationErrors, fmt.Errorf("metadata sync: %w", metadataErr))
		} else {
			result.MetadataSync = metadataResult
		}
	}

	// Legacy option migration is intentionally outside the recurring hot path.
	// Use an explicit maintenance command if still needed.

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
	previousID, _ := model.GetActiveOfficialPricingSnapshotID()
	result.PreviousSnapshotID = previousID

	beforeActive, _ := model.GetActiveOfficialPricingRows()
	beforeOverrides, _ := model.GetAllModelPricingOverrides()
	beforeRevision, _ := model.GetPricingRuntimeRevision()

	entries, pricingResult, err := FetchOfficialPricing(ctx, snapshotID, sources)
	if pricingResult != nil {
		result.Counts = pricingResult.Counts
		result.Errors = cloneStringMap(pricingResult.Errors)
		result.FreshCount = pricingResult.FreshCount
	}
	if err != nil {
		result.Status = CatalogSyncStatusFailed
		return result, err
	}
	// Use a throwaway result bucket for merge counters so dry-run never mutates
	// production state while still computing the candidate set.
	mergeResult := &OfficialPricingSyncResult{Errors: map[string]string{}, Counts: map[string]int{}}
	rows := officialPricingRowsFromEntries(snapshotID, entries)
	rows, err = mergeOfficialPricingRows(snapshotID, rows, result.Errors, mergeResult)
	if err != nil {
		result.Status = CatalogSyncStatusFailed
		return result, err
	}
	result.FreshCount = mergeResult.FreshCount
	result.CarriedCount = mergeResult.CarriedCount
	result.StaleCount = mergeResult.StaleCount
	result.RemovedCount = mergeResult.RemovedCount
	result.EntriesCount = len(rows)
	result.Diff = buildCatalogSyncDiff(beforeActive, rows)

	afterActive, _ := model.GetActiveOfficialPricingRows()
	afterOverrides, _ := model.GetAllModelPricingOverrides()
	afterRevision, _ := model.GetPricingRuntimeRevision()
	if len(beforeActive) != len(afterActive) || len(beforeOverrides) != len(afterOverrides) || beforeRevision != afterRevision {
		result.Status = CatalogSyncStatusFailed
		return result, fmt.Errorf("dry-run mutated pricing SSOT tables")
	}
	result.RuntimeRevision = afterRevision
	return result, nil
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
		if prev.ModelRatio != row.ModelRatio || prev.CompletionRatio != row.CompletionRatio || prev.Stale != row.Stale {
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
