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

// CatalogActivationPublishResult covers DB commit + optional shadow publish.
type CatalogActivationPublishResult struct {
	Activation       *model.CatalogActivationResult `json:"activation"`
	Published        bool                           `json:"published"`
	PublishPending   bool                           `json:"publish_pending"`
	ShadowRevision   int64                          `json:"shadow_revision,omitempty"`
	PublishError     string                         `json:"publish_error,omitempty"`
}

// ActivateAndPublishCatalogGeneration commits the candidate in one primary DB
// transaction, then builds/publishes the B4 immutable generation from the exact
// committed identity. Publish failure leaves DB at committed_publish_pending and
// keeps the previous memory pointer intact.
func ActivateAndPublishCatalogGeneration(manifest *CatalogCandidateManifest, req CatalogSyncRequest, sources []OfficialPricingSource) (*CatalogActivationPublishResult, error) {
	if manifest == nil {
		return nil, fmt.Errorf("candidate manifest is required")
	}
	input := catalogActivationInputFromManifest(manifest, req, sources)
	activation, err := model.ActivateCatalogGeneration(input)
	if err != nil {
		return nil, err
	}

	out := &CatalogActivationPublishResult{
		Activation:     activation,
		PublishPending: true,
	}
	if err := publishCommittedCatalogGeneration(activation.CommittedRevision, activation.SnapshotID, activation.RunID); err != nil {
		out.PublishError = err.Error()
		common.SysLog(fmt.Sprintf("catalog generation %s committed revision=%d but shadow publish failed: %v", activation.SnapshotID, activation.CommittedRevision, err))
		// Old memory pointer remains; recovery will retry publish-only.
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
			Provider:   p.Provider,
			Count:      p.NormalizedCount,
			ContentHash: p.ContentHash,
			LastError:  p.Error,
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

// publishCommittedCatalogGeneration rebuilds the exact committed generation and
// publishes it. On success, marks the run succeeded and advances loaded revision.
func publishCommittedCatalogGeneration(revision int64, snapshotID string, runID string) error {
	gen, err := model.BuildShadowPricingGenerationExact(revision, snapshotID)
	if err != nil {
		return err
	}
	if err := model.PublishOnlyShadowPricingGeneration(gen); err != nil {
		return err
	}
	// Advance legacy loaded revision only after successful publish.
	if err := model.MarkPricingRuntimeLoadedRevision(revision); err != nil {
		// Non-fatal for shadow; log and continue marking run.
		common.SysLog(fmt.Sprintf("mark loaded revision %d after publish: %v", revision, err))
	}
	if strings.TrimSpace(runID) != "" {
		if err := model.MarkCatalogSyncRunSucceeded(runID, revision); err != nil {
			return err
		}
	}
	return nil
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
		// Skip if shadow already at this revision.
		if pricingruntime.Global.LoadedRevision() == run.CommittedPricingRevision {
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
