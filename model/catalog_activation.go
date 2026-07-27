package model

import (
	"errors"
	"fmt"
	"strings"

	"github.com/QuantumNous/new-api/common"

	"gorm.io/gorm"
)

var (
	// ErrCatalogActivationCASConflict is returned when expected revision no longer matches.
	ErrCatalogActivationCASConflict = errors.New("catalog activation CAS conflict: expected revision changed")
	// ErrCatalogActivationEmpty rejects empty candidate activation.
	ErrCatalogActivationEmpty = errors.New("catalog activation requires at least one price row")
)

// CatalogActivationInput is the prepared candidate payload for one atomic activation.
type CatalogActivationInput struct {
	SnapshotID         string
	RunID              string
	SourcesText        string
	SourceManifestJSON string
	CandidateHash      string
	ExpectedRevision   int64
	PreviousSnapshotID string
	Prices             []OfficialModelPrice
	Aliases            []CatalogModelAlias
	// ProviderBaselines commits last-success count/hash only for accepted providers.
	ProviderBaselines []CatalogProviderBaselineUpdate
	// SuspectApprovalsToConsume clears one-use approvals after successful accept.
	SuspectApprovalsToConsume []string // provider keys
	// CreateDrafts when true inserts missing non-suppressed local registry drafts.
	CreateDrafts bool
	// FailureStage is a test-only injection point inside the transaction.
	FailureStage string
}

// CatalogProviderBaselineUpdate records one accepted successful provider baseline.
type CatalogProviderBaselineUpdate struct {
	Provider    string
	Count       int
	ContentHash string
	// Only write baseline for succeeded or approved-suspect providers.
	Accepted bool
	// Result status written to last_result (succeeded/suspect/failed/empty/source_disabled).
	LastResult string
	LastError  string
}

// CatalogActivationResult is the committed generation identity after the DB transaction.
type CatalogActivationResult struct {
	SnapshotID         string
	CommittedRevision  int64
	PreviousSnapshotID string
	RunID              string
	DraftsCreated      int
	ApprovalsConsumed  int
}

// ActivateCatalogGeneration commits official rows, generation-bound aliases,
// runtime pointer+revision CAS, source baselines, one-use approval consumption,
// minimal drafts, and run committed_publish_pending in one primary DB transaction.
// LOG_DB is never touched here.
func ActivateCatalogGeneration(input CatalogActivationInput) (*CatalogActivationResult, error) {
	if len(input.Prices) == 0 {
		return nil, ErrCatalogActivationEmpty
	}
	if strings.TrimSpace(input.SnapshotID) == "" {
		return nil, fmt.Errorf("snapshot id is required")
	}

	var result CatalogActivationResult
	err := DB.Transaction(func(tx *gorm.DB) error {
		out, err := ActivateCatalogGenerationTx(tx, input)
		if err != nil {
			return err
		}
		result = *out
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &result, nil
}

// ActivateCatalogGenerationTx is the transactional core used by tests with injected failures.
func ActivateCatalogGenerationTx(tx *gorm.DB, input CatalogActivationInput) (*CatalogActivationResult, error) {
	if tx == nil {
		return nil, fmt.Errorf("transaction is required")
	}
	if len(input.Prices) == 0 {
		return nil, ErrCatalogActivationEmpty
	}
	// Lease check only: do not hold pricing_runtime_state for the entire multi-insert
	// activation. SQLite concurrent activations rely on CAS + rollback; an early
	// authority lock turns writer races into deadlocks. create_drafts still locks.
	if err := CheckPricingMaintenanceAvailabilityTx(tx, PricingMaintenancePurposeCatalogSync, "", ""); err != nil {
		return nil, err
	}
	now := common.GetTimestamp()
	snapshotID := strings.TrimSpace(input.SnapshotID)

	if err := maybeFailStage(input.FailureStage, "before_snapshot"); err != nil {
		return nil, err
	}

	// 1) Insert immutable snapshot record.
	snapshot := OfficialPricingSnapshot{
		SnapshotID:     snapshotID,
		Status:         OfficialPricingSnapshotStatusSucceeded,
		Sources:        input.SourcesText,
		SourceManifest: input.SourceManifestJSON,
		CandidateHash:  input.CandidateHash,
		ContentHash:    input.CandidateHash,
		Lifecycle:      "active",
		RunID:          input.RunID,
		EntriesCount:   len(input.Prices),
		ActivatedAt:    now,
	}
	if err := tx.Create(&snapshot).Error; err != nil {
		return nil, err
	}
	if err := maybeFailStage(input.FailureStage, "after_snapshot"); err != nil {
		return nil, err
	}

	// 2) Deactivate previous active rows (compat flag) then insert new generation rows.
	// Same-snapshot canonical uniqueness is required: duplicate model_name inputs
	// fail closed before any insert (candidate collapse is the normal path).
	if err := tx.Model(&OfficialModelPrice{}).Where("active = ?", true).
		Updates(map[string]any{"active": false, "updated_at": now}).Error; err != nil {
		return nil, err
	}
	prices := make([]OfficialModelPrice, len(input.Prices))
	copy(prices, input.Prices)
	seenCanonical := make(map[string]struct{}, len(prices))
	for i := range prices {
		prices[i].ID = 0
		prices[i].SnapshotID = snapshotID
		prices[i].Active = true
		prices[i].CreatedAt = now
		prices[i].UpdatedAt = now
		if prices[i].Lifecycle == "" {
			if prices[i].Stale {
				prices[i].Lifecycle = OfficialPriceLifecycleStale
			} else {
				prices[i].Lifecycle = OfficialPriceLifecycleFresh
			}
		}
		name := strings.TrimSpace(prices[i].ModelName)
		if name == "" {
			return nil, fmt.Errorf("catalog activation price row missing model name")
		}
		if _, exists := seenCanonical[name]; exists {
			return nil, fmt.Errorf("catalog activation rejects duplicate canonical %q in snapshot %s", name, snapshotID)
		}
		seenCanonical[name] = struct{}{}
	}
	if err := tx.CreateInBatches(prices, 200).Error; err != nil {
		return nil, err
	}
	if err := maybeFailStage(input.FailureStage, "after_prices"); err != nil {
		return nil, err
	}

	// 3) Insert generation-bound aliases for this snapshot.
	aliases := make([]CatalogModelAlias, 0, len(input.Aliases))
	for _, alias := range input.Aliases {
		a := alias
		a.ID = 0
		a.SnapshotID = snapshotID
		if a.CreatedAt == 0 {
			a.CreatedAt = now
		}
		if a.MatchKind == "" {
			a.MatchKind = CatalogAliasMatchExact
		}
		if a.Lifecycle == "" {
			a.Lifecycle = "active"
		}
		aliases = append(aliases, a)
	}
	if len(aliases) > 0 {
		if err := tx.CreateInBatches(aliases, 200).Error; err != nil {
			return nil, err
		}
	}
	if err := maybeFailStage(input.FailureStage, "after_aliases"); err != nil {
		return nil, err
	}

	// 4) CAS runtime pointer + integer revision. Concurrent activation loses here.
	newRevision, ok, err := CompareAndSwapPricingRuntimeRevisionTx(tx, input.ExpectedRevision, snapshotID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrCatalogActivationCASConflict
	}
	if err := maybeFailStage(input.FailureStage, "after_cas"); err != nil {
		return nil, err
	}

	// 5) Commit accepted per-provider success baselines and health (attempt telemetry
	// for failed/disabled may update last_result/error but must not overwrite
	// last_success_* unless Accepted).
	for _, baseline := range input.ProviderBaselines {
		provider := strings.TrimSpace(baseline.Provider)
		if provider == "" {
			continue
		}
		updates := map[string]any{
			"last_attempted_at": now,
			"updated_at":        now,
		}
		if baseline.LastResult != "" {
			updates["last_result"] = baseline.LastResult
		}
		updates["last_error"] = baseline.LastError
		if baseline.Accepted {
			updates["last_succeeded_at"] = now
			updates["last_success_count"] = baseline.Count
			updates["last_success_content_hash"] = baseline.ContentHash
			if baseline.LastResult == "" {
				updates["last_result"] = CatalogSourceResultSucceeded
			}
		}
		if err := tx.Model(&CatalogSourceState{}).Where("provider = ?", provider).Updates(updates).Error; err != nil {
			return nil, err
		}
	}
	if err := maybeFailStage(input.FailureStage, "after_baselines"); err != nil {
		return nil, err
	}

	// 6) Consume one-use suspect approvals bound to this activation.
	approvalsConsumed := 0
	for _, provider := range input.SuspectApprovalsToConsume {
		provider = strings.TrimSpace(provider)
		if provider == "" {
			continue
		}
		res := tx.Model(&CatalogSourceState{}).Where("provider = ?", provider).Updates(map[string]any{
			"approved_suspect_hash":      "",
			"approved_suspect_old_count": 0,
			"approved_suspect_new_count": 0,
			"approved_suspect_by":        "",
			"approved_suspect_at":        0,
			"updated_at":                 now,
		})
		if res.Error != nil {
			return nil, res.Error
		}
		if res.RowsAffected > 0 {
			approvalsConsumed++
		}
	}
	if err := maybeFailStage(input.FailureStage, "after_approvals"); err != nil {
		return nil, err
	}

	// 7) Minimal draft creation only. Never overwrite existing local rows or
	// copy official display/price fields. Local registry metadata is fully
	// local-owned after Phase D1.
	draftsCreated := 0
	if input.CreateDrafts {
		n, err := createMissingRegistryDraftsTx(tx, prices, now)
		if err != nil {
			return nil, err
		}
		draftsCreated = n
	}
	if err := maybeFailStage(input.FailureStage, "after_drafts"); err != nil {
		return nil, err
	}

	// 8) Mark run committed_publish_pending with snapshot + revision. Publish is
	// outside this transaction.
	if strings.TrimSpace(input.RunID) != "" {
		fields := map[string]any{
			"status":                     CatalogSyncRunStatusCommittedPublishPending,
			"candidate_hash":             input.CandidateHash,
			"source_manifest":            input.SourceManifestJSON,
			"entries_count":              len(prices),
			"previous_snapshot_id":       input.PreviousSnapshotID,
			"committed_snapshot_id":      snapshotID,
			"committed_pricing_revision": newRevision,
			"updated_at":                 now,
		}
		if err := tx.Model(&CatalogSyncRun{}).Where("run_id = ?", input.RunID).Updates(fields).Error; err != nil {
			return nil, err
		}
		// If the run row does not exist yet, upsert a minimal committed row.
		var count int64
		if err := tx.Model(&CatalogSyncRun{}).Where("run_id = ?", input.RunID).Count(&count).Error; err != nil {
			return nil, err
		}
		if count == 0 {
			run := &CatalogSyncRun{
				RunID:                    input.RunID,
				Status:                   CatalogSyncRunStatusCommittedPublishPending,
				CandidateHash:            input.CandidateHash,
				SourceManifest:           input.SourceManifestJSON,
				EntriesCount:             len(prices),
				PreviousSnapshotID:       input.PreviousSnapshotID,
				CommittedSnapshotID:      snapshotID,
				CommittedPricingRevision: newRevision,
			}
			if err := tx.Create(run).Error; err != nil {
				return nil, err
			}
		}
	}
	if err := maybeFailStage(input.FailureStage, "after_run"); err != nil {
		return nil, err
	}

	// Mirror revision into legacy option for pre-F readers (same primary DB tx).
	if err := mirrorPricingRuntimeRevisionOptionTx(tx, newRevision); err != nil {
		return nil, err
	}

	return &CatalogActivationResult{
		SnapshotID:         snapshotID,
		CommittedRevision:  newRevision,
		PreviousSnapshotID: input.PreviousSnapshotID,
		RunID:              input.RunID,
		DraftsCreated:      draftsCreated,
		ApprovalsConsumed:  approvalsConsumed,
	}, nil
}

// CreateMissingRegistryDrafts inserts minimal local registry drafts for official
// prices that have no local row and no active suppression. Existing rows are
// never updated. Official display/vendor/price fields are never copied.
func CreateMissingRegistryDrafts(prices []OfficialModelPrice) (int, []string, error) {
	var created int
	var createdList []string
	err := DB.Transaction(func(tx *gorm.DB) error {
		n, names, err := createMissingRegistryDraftsDetailedTx(tx, prices, common.GetTimestamp())
		if err != nil {
			return err
		}
		created = n
		createdList = names
		return nil
	})
	return created, createdList, err
}

func createMissingRegistryDraftsTx(tx *gorm.DB, prices []OfficialModelPrice, now int64) (int, error) {
	n, _, err := createMissingRegistryDraftsDetailedTx(tx, prices, now)
	return n, err
}

func createMissingRegistryDraftsDetailedTx(tx *gorm.DB, prices []OfficialModelPrice, now int64) (int, []string, error) {
	// Serialize against concurrent official delete+suppress / restore using the
	// pricing_runtime_state singleton. Under this lock, active-suppression reads
	// are current across MySQL RR / Postgres / SQLite — plain snapshot Count is
	// not relied upon as a cross-transaction race fence.
	if err := lockModelRegistryAuthorityTx(tx, "create_drafts"); err != nil {
		return 0, nil, err
	}

	names := make([]string, 0)
	seen := map[string]struct{}{}
	for _, row := range prices {
		name := strings.TrimSpace(row.ModelName)
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	if len(names) == 0 {
		return 0, nil, nil
	}

	suppressed := map[string]struct{}{}
	var suppressions []ModelRegistrySuppression
	// Activation only skips active (or legacy-empty) suppressions; restored
	// history rows must not block fresh draft creation after restore.
	if err := tx.Where(
		"(status = ? OR status = '' OR status IS NULL) AND (canonical_model_id IN ? OR model_name IN ?)",
		ModelRegistrySuppressionStatusActive, names, names,
	).Find(&suppressions).Error; err != nil {
		return 0, nil, err
	}
	for _, s := range suppressions {
		if key := strings.TrimSpace(s.CanonicalModelID); key != "" {
			suppressed[key] = struct{}{}
		}
		if key := strings.TrimSpace(s.ModelName); key != "" {
			suppressed[key] = struct{}{}
		}
	}

	var existing []Model
	if err := tx.Select("model_name").Where("model_name IN ?", names).Find(&existing).Error; err != nil {
		return 0, nil, err
	}
	existingSet := map[string]struct{}{}
	for _, m := range existing {
		existingSet[m.ModelName] = struct{}{}
	}

	created := 0
	createdList := make([]string, 0)
	for _, name := range names {
		if _, ok := suppressed[name]; ok {
			continue
		}
		if _, ok := existingSet[name]; ok {
			continue
		}
		// Minimal local draft: exact name + status=0 only. No vendor, icon,
		// description, tags, endpoints, pricing_config, or official ownership.
		draft := Model{
			ModelName:    name,
			Status:       0, // draft
			SyncOfficial: 0, // local-owned; official sync never owns metadata
			NameRule:     NameRuleExact,
			CreatedTime:  now,
			UpdatedTime:  now,
		}
		if err := draft.InsertTx(tx); err != nil {
			return created, createdList, err
		}
		created++
		createdList = append(createdList, name)
	}
	return created, createdList, nil
}

func maybeFailStage(configured, stage string) error {
	if configured == "" {
		return nil
	}
	if configured == stage {
		return fmt.Errorf("injected activation failure at %s", stage)
	}
	return nil
}

// GetOfficialPricingRowsBySnapshot loads all rows for one snapshot generation.
func GetOfficialPricingRowsBySnapshot(snapshotID string) ([]OfficialModelPrice, error) {
	var rows []OfficialModelPrice
	err := DB.Where("snapshot_id = ?", snapshotID).Find(&rows).Error
	return rows, err
}

// ListCommittedPublishPendingRuns returns runs waiting for memory publish recovery.
func ListCommittedPublishPendingRuns(limit int) ([]CatalogSyncRun, error) {
	if limit <= 0 {
		limit = 20
	}
	var runs []CatalogSyncRun
	err := DB.Where("status = ?", CatalogSyncRunStatusCommittedPublishPending).
		Order("id asc").
		Limit(limit).
		Find(&runs).Error
	return runs, err
}

// MarkCatalogSyncRunSucceeded marks a committed run as fully published.
func MarkCatalogSyncRunSucceeded(runID string, revision int64) error {
	now := common.GetTimestamp()
	return DB.Model(&CatalogSyncRun{}).Where("run_id = ?", runID).Updates(map[string]any{
		"status":                     CatalogSyncRunStatusSucceeded,
		"committed_pricing_revision": revision,
		"completed_at":               now,
		"updated_at":                 now,
	}).Error
}

// MarkCatalogSyncRunSuperseded marks a committed_publish_pending run as terminal
// superseded when a newer active generation has already replaced it. Does not
// mutate pricing_runtime_state or memory.
func MarkCatalogSyncRunSuperseded(runID string, detail string) error {
	fields := map[string]any{}
	if strings.TrimSpace(detail) != "" {
		fields["error_details"] = detail
	}
	return UpdateCatalogSyncRunStatus(runID, CatalogSyncRunStatusSuperseded, fields)
}

// RollbackOfficialCatalogGeneration restores previous snapshot rows as a new
// generation with a strictly larger revision. Alias and price switch together.
func RollbackOfficialCatalogGeneration(previousSnapshotID string, runID string) (*CatalogActivationResult, error) {
	previousSnapshotID = strings.TrimSpace(previousSnapshotID)
	if previousSnapshotID == "" {
		return nil, fmt.Errorf("previous snapshot id is required for rollback")
	}
	rows, err := GetOfficialPricingRowsBySnapshot(previousSnapshotID)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("previous snapshot %s has no rows", previousSnapshotID)
	}
	aliases, err := listCatalogAliasesForSnapshot(previousSnapshotID)
	if err != nil {
		return nil, err
	}
	state, err := GetPricingRuntimeState()
	if err != nil {
		return nil, err
	}
	newSnapshotID := NewOfficialPricingSnapshotID()
	return ActivateCatalogGeneration(CatalogActivationInput{
		SnapshotID:         newSnapshotID,
		RunID:              runID,
		SourcesText:        "rollback:" + previousSnapshotID,
		CandidateHash:      "rollback:" + previousSnapshotID,
		ExpectedRevision:   state.Revision,
		PreviousSnapshotID: state.ActiveOfficialSnapshotID,
		Prices:             rows,
		Aliases:            aliases,
		CreateDrafts:       false,
	})
}
