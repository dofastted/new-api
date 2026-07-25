package service

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/pricingruntime"
)

// ErrCatalogPublishPending is returned when the primary DB activation committed
// successfully but shadow (and legacy map) publication has not finished.
// Callers MUST leave the catalog run at committed_publish_pending so recovery
// can publish-only without refetch/recommit. Outer system tasks may surface a
// retryable failure for the task row without rewriting the catalog run.
var ErrCatalogPublishPending = errors.New("catalog generation committed; shadow publish pending recovery")

// catalogPublishTestHook injects post-commit publish failures in tests only.
// Production code never sets this.
var catalogPublishTestHook func(gen *pricingruntime.PricingGeneration) error

// catalogRecoveryAfterExactBuildTestHook runs after exact rebuild and before the
// pre-publish active recheck. Tests only; simulates concurrent activation.
var catalogRecoveryAfterExactBuildTestHook func(run model.CatalogSyncRun)

// CatalogActivationPublishResult covers DB commit + optional shadow publish.
type CatalogActivationPublishResult struct {
	Activation     *model.CatalogActivationResult `json:"activation"`
	Published      bool                           `json:"published"`
	PublishPending bool                           `json:"publish_pending"`
	ShadowRevision int64                          `json:"shadow_revision,omitempty"`
	PublishError   string                         `json:"publish_error,omitempty"`
}

// ActivateAndPublishCatalogGeneration builds and fully validates the prospective
// immutable generation from candidate rows + aliases + current local inputs
// before the short DB transaction. Only after validation does it CAS-commit
// pointer/prices/aliases/baselines/approval/drafts/revision/run. After commit it
// binds the prevalidated payload to the new revision and atomically publishes.
// Publish failure leaves DB at committed_publish_pending and keeps the previous
// complete memory generation (shadow + legacy maps) intact.
func ActivateAndPublishCatalogGeneration(manifest *CatalogCandidateManifest, req CatalogSyncRequest, sources []OfficialPricingSource) (*CatalogActivationPublishResult, error) {
	if manifest == nil {
		return nil, fmt.Errorf("candidate manifest is required")
	}
	input := catalogActivationInputFromManifest(manifest, req, sources)

	// Prospective revision is the CAS success value for expected N: N+1.
	// Binding after commit replaces this with the exact committed revision.
	provisionalRevision := manifest.ExpectedRevision + 1
	if provisionalRevision < 1 {
		provisionalRevision = 1
	}
	prospective, err := model.BuildProspectiveShadowPricingGeneration(
		provisionalRevision,
		manifest.SnapshotID,
		manifest.Rows,
		manifest.Aliases,
	)
	if err != nil {
		// Zero DB active pointer / baseline / approval / revision / run writes.
		return nil, fmt.Errorf("prospective shadow generation invalid: %w", err)
	}

	activation, err := model.ActivateCatalogGeneration(input)
	if err != nil {
		return nil, err
	}

	if err := model.BindShadowPricingGenerationRevision(prospective, activation.CommittedRevision); err != nil {
		out := &CatalogActivationPublishResult{
			Activation:     activation,
			PublishPending: true,
			PublishError:   err.Error(),
		}
		common.SysLog(fmt.Sprintf("catalog generation %s committed revision=%d but bind failed: %v", activation.SnapshotID, activation.CommittedRevision, err))
		return out, nil
	}

	out := &CatalogActivationPublishResult{
		Activation:     activation,
		PublishPending: true,
	}
	if err := publishPreparedCatalogGeneration(prospective, activation.RunID); err != nil {
		out.PublishError = err.Error()
		common.SysLog(fmt.Sprintf("catalog generation %s committed revision=%d but shadow publish failed: %v", activation.SnapshotID, activation.CommittedRevision, err))
		// Old memory pointer + legacy maps remain; recovery will publish-only.
		return out, nil
	}
	out.Published = true
	out.PublishPending = false
	out.ShadowRevision = activation.CommittedRevision
	return out, nil
}

func catalogActivationInputFromManifest(manifest *CatalogCandidateManifest, req CatalogSyncRequest, sources []OfficialPricingSource) model.CatalogActivationInput {
	baselines := make([]model.CatalogProviderBaselineUpdate, 0, len(manifest.Providers))
	consumeApprovals := make([]string, 0)
	for _, p := range manifest.Providers {
		update := model.CatalogProviderBaselineUpdate{
			Provider:    p.Provider,
			Count:       p.NormalizedCount,
			ContentHash: p.ContentHash,
			LastError:   p.Error,
		}
		switch p.Status {
		case CatalogProviderStatusSucceeded:
			update.Accepted = true
			update.LastResult = model.CatalogSourceResultSucceeded
		case CatalogProviderStatusSuspect:
			if p.ApprovalMatched {
				update.Accepted = true
				update.LastResult = model.CatalogSourceResultSuspect
				consumeApprovals = append(consumeApprovals, p.Provider)
			} else {
				update.Accepted = false
				update.LastResult = model.CatalogSourceResultSuspect
			}
		case CatalogProviderStatusFailed:
			update.LastResult = model.CatalogSourceResultFailed
		case CatalogProviderStatusEmpty:
			update.LastResult = model.CatalogSourceResultEmpty
		case CatalogProviderStatusDisabled:
			update.LastResult = model.CatalogSourceResultSourceDisabled
		}
		baselines = append(baselines, update)
	}

	runID := strings.TrimSpace(req.RunID)
	if runID == "" {
		runID = manifest.RunID
	}

	return model.CatalogActivationInput{
		SnapshotID:                manifest.SnapshotID,
		RunID:                     runID,
		SourcesText:               officialPricingSourcesText(sources),
		SourceManifestJSON:        manifest.SourceManifestJSON,
		CandidateHash:             manifest.CandidateHash,
		ExpectedRevision:          manifest.ExpectedRevision,
		PreviousSnapshotID:        manifest.PreviousSnapshotID,
		Prices:                    manifest.Rows,
		Aliases:                   manifest.Aliases,
		ProviderBaselines:         baselines,
		SuspectApprovalsToConsume: consumeApprovals,
		CreateDrafts:              true,
	}
}

// publishPreparedCatalogGeneration publishes an already-validated generation,
// advances loaded revision + legacy official maps only after shadow success, and
// marks the run succeeded. Used by the post-commit hot path and recovery.
// After a successful publish it rechecks the DB active pointer; if a concurrent
// activation advanced active, it immediately publishes the current active so
// memory never remains stuck on a just-superseded generation.
func publishPreparedCatalogGeneration(gen *pricingruntime.PricingGeneration, runID string) error {
	if gen == nil {
		return fmt.Errorf("prepared pricing generation is nil")
	}
	if catalogPublishTestHook != nil {
		if err := catalogPublishTestHook(gen); err != nil {
			return err
		}
	}
	if err := model.PublishOnlyShadowPricingGeneration(gen); err != nil {
		return err
	}
	// Post-publish active recheck: concurrent activation may have advanced DB.
	if err := alignShadowToActiveAfterPublish(gen); err != nil {
		common.SysLog(fmt.Sprintf("post-publish active align after revision=%d: %v", gen.Revision, err))
		// Memory may still hold gen; surface error so recovery retries active.
		// Do not mark the run succeeded until maps/revision are consistent.
		return fmt.Errorf("post-publish active align: %w", err)
	}
	loadedRev := pricingruntime.Global.LoadedRevision()
	// Advance legacy loaded revision only after successful shadow publish/align.
	if err := model.MarkPricingRuntimeLoadedRevision(loadedRev); err != nil {
		common.SysLog(fmt.Sprintf("mark loaded revision %d after publish: %v", loadedRev, err))
	}
	// Compatibility maps (Phase F still required): only after complete new shadow.
	if err := model.LoadActiveOfficialPricingIntoRuntime(); err != nil {
		return fmt.Errorf("legacy official maps after shadow publish: %w", err)
	}
	if strings.TrimSpace(runID) != "" {
		if err := model.MarkCatalogSyncRunSucceeded(runID, gen.Revision); err != nil {
			return err
		}
	}
	return nil
}

// publishCommittedCatalogGeneration rebuilds the exact committed generation and
// publishes it. Startup/publish-only recovery path — no refetch or recommit.
// Must be deterministically equivalent to the prospective prebuild for the same
// committed official rows + current local inputs at recovery time.
func publishCommittedCatalogGeneration(revision int64, snapshotID string, runID string) error {
	gen, err := model.BuildShadowPricingGenerationExact(revision, snapshotID)
	if err != nil {
		return err
	}
	return publishPreparedCatalogGeneration(gen, runID)
}

// RecoverCommittedCatalogPublications finds committed_publish_pending runs and
// publishes their exact generations without refetch or recommit.
//
// Supersession safety:
//  1. Pre-check: run committed snapshot+revision must exactly match current
//     pricing_runtime_state active pointer+revision.
//  2. After exact build, re-check the same match before publish.
//  3. Store publish is independently monotonic (no revision downgrade).
//  4. Mismatched runs enter terminal status "superseded" with audit detail and
//     never retry; active state is not modified.
//  5. After a successful publish, recheck active and align memory if needed.
func RecoverCommittedCatalogPublications(ctx context.Context) (int, error) {
	_ = ctx
	runs, err := model.ListCommittedPublishPendingRuns(50)
	if err != nil {
		return 0, err
	}
	recovered := 0
	var errs []error
	for _, run := range runs {
		if run.CommittedSnapshotID == "" || run.CommittedPricingRevision <= 0 {
			continue
		}

		match, active, err := catalogActiveMatchesCommitted(run)
		if err != nil {
			errs = append(errs, fmt.Errorf("run %s active precheck: %w", run.RunID, err))
			continue
		}
		if !match {
			if err := markRunSupersededByActive(run, active); err != nil {
				errs = append(errs, fmt.Errorf("run %s supersede: %w", run.RunID, err))
				continue
			}
			// Best-effort: publish current active so memory is not left behind.
			if alignErr := publishActiveGenerationBestEffort(active); alignErr != nil {
				errs = append(errs, fmt.Errorf("run %s active align after supersede: %w", run.RunID, alignErr))
			}
			continue
		}

		// Memory already holds this exact generation: finish run + legacy maps.
		if loaded := pricingruntime.Global.Load(); loaded != nil &&
			loaded.Revision == run.CommittedPricingRevision &&
			strings.TrimSpace(loaded.OfficialSnapshotID) == strings.TrimSpace(run.CommittedSnapshotID) {
			if err := model.LoadActiveOfficialPricingIntoRuntime(); err != nil {
				errs = append(errs, err)
				continue
			}
			if err := model.MarkCatalogSyncRunSucceeded(run.RunID, run.CommittedPricingRevision); err != nil {
				errs = append(errs, err)
				continue
			}
			recovered++
			continue
		}

		// Memory already newer than this still-active pending run: never
		// downgrade. Leave pending for a later pass; store would also reject.
		if pricingruntime.Global.LoadedRevision() > run.CommittedPricingRevision {
			common.SysLog(fmt.Sprintf(
				"catalog run %s refuse memory downgrade: loaded=%d committed=%d active_match=true",
				run.RunID, pricingruntime.Global.LoadedRevision(), run.CommittedPricingRevision,
			))
			continue
		}

		gen, err := model.BuildShadowPricingGenerationExact(run.CommittedPricingRevision, run.CommittedSnapshotID)
		if err != nil {
			errs = append(errs, fmt.Errorf("run %s exact build: %w", run.RunID, err))
			continue
		}
		if catalogRecoveryAfterExactBuildTestHook != nil {
			catalogRecoveryAfterExactBuildTestHook(run)
		}

		// Pre-publish recheck: concurrent activation may have moved active.
		match, active, err = catalogActiveMatchesCommitted(run)
		if err != nil {
			errs = append(errs, fmt.Errorf("run %s active pre-publish check: %w", run.RunID, err))
			continue
		}
		if !match {
			if err := markRunSupersededByActive(run, active); err != nil {
				errs = append(errs, fmt.Errorf("run %s mid-build supersede: %w", run.RunID, err))
				continue
			}
			if alignErr := publishActiveGenerationBestEffort(active); alignErr != nil {
				errs = append(errs, fmt.Errorf("run %s active align after mid-build supersede: %w", run.RunID, alignErr))
			}
			continue
		}

		if err := publishPreparedCatalogGeneration(gen, run.RunID); err != nil {
			// Store may reject downgrade/mismatch if concurrent publish won.
			if errors.Is(err, pricingruntime.ErrGenerationRevisionDowngrade) ||
				errors.Is(err, pricingruntime.ErrGenerationSameRevisionMismatch) {
				// Re-read active; if no longer matching, terminal supersede.
				match, active, checkErr := catalogActiveMatchesCommitted(run)
				if checkErr == nil && !match {
					if supErr := markRunSupersededByActive(run, active); supErr != nil {
						errs = append(errs, fmt.Errorf("run %s store-reject supersede: %w", run.RunID, supErr))
					} else if alignErr := publishActiveGenerationBestEffort(active); alignErr != nil {
						errs = append(errs, fmt.Errorf("run %s active align after store-reject: %w", run.RunID, alignErr))
					}
					continue
				}
			}
			errs = append(errs, fmt.Errorf("run %s: %w", run.RunID, err))
			continue
		}
		recovered++
	}
	return recovered, errors.Join(errs...)
}

func catalogActiveMatchesCommitted(run model.CatalogSyncRun) (bool, *model.PricingRuntimeState, error) {
	state, err := model.GetPricingRuntimeState()
	if err != nil {
		return false, nil, err
	}
	if state == nil {
		return false, nil, fmt.Errorf("pricing runtime state is nil")
	}
	match := strings.TrimSpace(state.ActiveOfficialSnapshotID) == strings.TrimSpace(run.CommittedSnapshotID) &&
		state.Revision == run.CommittedPricingRevision
	return match, state, nil
}

func markRunSupersededByActive(run model.CatalogSyncRun, active *model.PricingRuntimeState) error {
	detail := fmt.Sprintf(
		"superseded: committed revision=%d snapshot=%s; active revision=%d snapshot=%s",
		run.CommittedPricingRevision,
		run.CommittedSnapshotID,
		0,
		"",
	)
	if active != nil {
		detail = fmt.Sprintf(
			"superseded: committed revision=%d snapshot=%s; active revision=%d snapshot=%s",
			run.CommittedPricingRevision,
			run.CommittedSnapshotID,
			active.Revision,
			active.ActiveOfficialSnapshotID,
		)
	}
	common.SysLog(fmt.Sprintf("catalog run %s %s", run.RunID, detail))
	return model.MarkCatalogSyncRunSuperseded(run.RunID, detail)
}

// publishActiveGenerationBestEffort publishes the current active generation into
// memory when revision is strictly greater than loaded. Never downgrades.
func publishActiveGenerationBestEffort(active *model.PricingRuntimeState) error {
	if active == nil {
		return nil
	}
	snapshotID := strings.TrimSpace(active.ActiveOfficialSnapshotID)
	if snapshotID == "" || active.Revision <= 0 {
		return nil
	}
	if pricingruntime.Global.LoadedRevision() > active.Revision {
		return nil
	}
	if loaded := pricingruntime.Global.Load(); loaded != nil &&
		loaded.Revision == active.Revision &&
		strings.TrimSpace(loaded.OfficialSnapshotID) == snapshotID {
		return nil
	}
	gen, err := model.BuildShadowPricingGenerationExact(active.Revision, snapshotID)
	if err != nil {
		return err
	}
	// Do not bind a run id — active may already have its own pending/succeeded run.
	if err := model.PublishOnlyShadowPricingGeneration(gen); err != nil {
		if errors.Is(err, pricingruntime.ErrGenerationRevisionDowngrade) {
			return nil
		}
		return err
	}
	if err := model.MarkPricingRuntimeLoadedRevision(gen.Revision); err != nil {
		common.SysLog(fmt.Sprintf("mark loaded revision %d after active align: %v", gen.Revision, err))
	}
	if err := model.LoadActiveOfficialPricingIntoRuntime(); err != nil {
		return err
	}
	return nil
}

// alignShadowToActiveAfterPublish rechecks DB active after a successful publish.
// If a newer generation became active, publish it immediately so loaded revision
// is never left pointing at a just-superseded generation while active is newer.
func alignShadowToActiveAfterPublish(published *pricingruntime.PricingGeneration) error {
	if published == nil {
		return nil
	}
	state, err := model.GetPricingRuntimeState()
	if err != nil {
		return err
	}
	if state == nil {
		return nil
	}
	if state.Revision == published.Revision &&
		strings.TrimSpace(state.ActiveOfficialSnapshotID) == strings.TrimSpace(published.OfficialSnapshotID) {
		return nil
	}
	// Only align forward to a newer (or equal-identity) active generation.
	if state.Revision < published.Revision {
		return nil
	}
	return publishActiveGenerationBestEffort(state)
}

// RollbackCatalogGeneration activates previous snapshot data under a new larger revision.
func RollbackCatalogGeneration(previousSnapshotID string, runID string) (*CatalogActivationPublishResult, error) {
	// Rollback still commits first (rows already known-good from a prior generation).
	// Prospective rebuild from the previous snapshot content validates before publish.
	activation, err := model.RollbackOfficialCatalogGeneration(previousSnapshotID, runID)
	if err != nil {
		return nil, err
	}
	out := &CatalogActivationPublishResult{Activation: activation, PublishPending: true}
	if err := publishCommittedCatalogGeneration(activation.CommittedRevision, activation.SnapshotID, activation.RunID); err != nil {
		out.PublishError = err.Error()
		return out, nil
	}
	out.Published = true
	out.PublishPending = false
	out.ShadowRevision = activation.CommittedRevision
	return out, nil
}

// IsCatalogPublishPending reports the typed post-commit publish-pending outcome.
func IsCatalogPublishPending(err error) bool {
	return err != nil && errors.Is(err, ErrCatalogPublishPending)
}
