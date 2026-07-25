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
// marks the run succeeded. Used by the post-commit hot path.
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
	// Advance legacy loaded revision only after successful shadow publish.
	if err := model.MarkPricingRuntimeLoadedRevision(gen.Revision); err != nil {
		common.SysLog(fmt.Sprintf("mark loaded revision %d after publish: %v", gen.Revision, err))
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
		// Skip rebuild if shadow already at this revision; still finish run + maps.
		if pricingruntime.Global.LoadedRevision() == run.CommittedPricingRevision {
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
		if err := publishCommittedCatalogGeneration(run.CommittedPricingRevision, run.CommittedSnapshotID, run.RunID); err != nil {
			errs = append(errs, fmt.Errorf("run %s: %w", run.RunID, err))
			continue
		}
		recovered++
	}
	return recovered, errors.Join(errs...)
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
