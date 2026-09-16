package service

import (
	"context"
	"fmt"
	"testing"

	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/pricingruntime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestActivateAndPublish_SuccessPublishesShadow(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	pricingruntime.Global.ClearForTest()
	t.Cleanup(func() { pricingruntime.Global.ClearForTest() })

	disableAllExcept(t, OfficialPricingProviderClaude)
	claudeBody := officialPricingFixture(t, "claude", "success.md")
	withFixtureHTTP(t, map[string][]byte{OfficialPricingClaudeURL: claudeBody})

	result, err := RunCatalogSync(context.Background(), CatalogSyncRequest{
		Mode:    CatalogSyncModeFull,
		Trigger: "test_activate_publish",
		RunID:   "cr_pub_ok",
	})
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, CatalogSyncStatusSucceeded, result.Status)
	assert.NotEmpty(t, result.SnapshotID)
	assert.Greater(t, result.RuntimeRevision, int64(0))
	assert.Equal(t, result.RuntimeRevision, pricingruntime.Global.LoadedRevision())

	// Aliases bound to same snapshot.
	var aliasCount int64
	require.NoError(t, model.DB.Model(&model.CatalogModelAlias{}).
		Where("snapshot_id = ?", result.SnapshotID).Count(&aliasCount).Error)
	assert.Greater(t, aliasCount, int64(0))
}

func TestRecoverCommittedCatalogPublications_PublishOnly(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	pricingruntime.Global.ClearForTest()
	t.Cleanup(func() { pricingruntime.Global.ClearForTest() })

	// Manually commit a generation leaving publish pending.
	prices := []model.OfficialModelPrice{{
		Provider:            OfficialPricingProviderOpenAI,
		ModelName:           "gpt-recover-1",
		SourceURL:           OfficialPricingOpenAIURL,
		InputUSDPerMTokens:  1,
		OutputUSDPerMTokens: 2,
		ModelRatio:          0.5,
		CompletionRatio:     2,
		Lifecycle:           model.OfficialPriceLifecycleFresh,
	}}
	rev, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)
	act, err := model.ActivateCatalogGeneration(model.CatalogActivationInput{
		SnapshotID:       "op_recover",
		RunID:            "cr_recover",
		ExpectedRevision: rev,
		Prices:           prices,
		Aliases: []model.CatalogModelAlias{{
			NormalizedExpression: "gpt-recover-1",
			MatchKind:            model.CatalogAliasMatchExact,
			CanonicalModelID:     "gpt-recover-1",
			Provider:             OfficialPricingProviderOpenAI,
			Source:               model.CatalogAliasSourceOfficial,
		}},
	})
	require.NoError(t, err)
	pricingruntime.Global.ClearForTest()
	assert.Equal(t, int64(0), pricingruntime.Global.LoadedRevision())

	n, err := RecoverCommittedCatalogPublications(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, act.CommittedRevision, pricingruntime.Global.LoadedRevision())

	var run model.CatalogSyncRun
	require.NoError(t, model.DB.Where("run_id = ?", "cr_recover").First(&run).Error)
	assert.Equal(t, model.CatalogSyncRunStatusSucceeded, run.Status)

	// Second recovery is a no-op (no pending).
	n, err = RecoverCommittedCatalogPublications(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 0, n)
}

func TestRollbackCatalogGeneration_GreaterRevisionAndAliasSwitch(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	pricingruntime.Global.ClearForTest()
	t.Cleanup(func() { pricingruntime.Global.ClearForTest() })

	// First generation.
	p1 := []model.OfficialModelPrice{{
		Provider: OfficialPricingProviderOpenAI, ModelName: "gpt-rb-a",
		ModelRatio: 1, CompletionRatio: 2, Lifecycle: model.OfficialPriceLifecycleFresh,
	}}
	rev, _ := model.GetPricingRuntimeRevision()
	a1, err := model.ActivateCatalogGeneration(model.CatalogActivationInput{
		SnapshotID: "op_rb1", RunID: "cr_rb1", ExpectedRevision: rev, Prices: p1,
		Aliases: []model.CatalogModelAlias{{
			NormalizedExpression: "gpt-rb-a", MatchKind: model.CatalogAliasMatchExact,
			CanonicalModelID: "gpt-rb-a", Provider: OfficialPricingProviderOpenAI,
			Source: model.CatalogAliasSourceOfficial,
		}},
	})
	require.NoError(t, err)
	require.NoError(t, publishCommittedCatalogGeneration(a1.CommittedRevision, a1.SnapshotID, a1.RunID))

	// Second generation.
	p2 := []model.OfficialModelPrice{{
		Provider: OfficialPricingProviderOpenAI, ModelName: "gpt-rb-b",
		ModelRatio: 3, CompletionRatio: 4, Lifecycle: model.OfficialPriceLifecycleFresh,
	}}
	rev2, _ := model.GetPricingRuntimeRevision()
	a2, err := model.ActivateCatalogGeneration(model.CatalogActivationInput{
		SnapshotID: "op_rb2", RunID: "cr_rb2", ExpectedRevision: rev2, Prices: p2,
		PreviousSnapshotID: a1.SnapshotID,
		Aliases: []model.CatalogModelAlias{{
			NormalizedExpression: "gpt-rb-b", MatchKind: model.CatalogAliasMatchExact,
			CanonicalModelID: "gpt-rb-b", Provider: OfficialPricingProviderOpenAI,
			Source: model.CatalogAliasSourceOfficial,
		}},
	})
	require.NoError(t, err)
	require.NoError(t, publishCommittedCatalogGeneration(a2.CommittedRevision, a2.SnapshotID, a2.RunID))

	// Rollback to first content under larger revision.
	out, err := RollbackCatalogGeneration(a1.SnapshotID, "cr_rb_back")
	require.NoError(t, err)
	require.NotNil(t, out.Activation)
	assert.Greater(t, out.Activation.CommittedRevision, a2.CommittedRevision)
	assert.True(t, out.Published)

	rows, err := model.GetActiveOfficialPricingRows()
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "gpt-rb-a", rows[0].ModelName)
	assert.Equal(t, out.Activation.SnapshotID, rows[0].SnapshotID)
}

func TestActivateAndPublish_ProspectiveBadLocalZeroDBWrites(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	pricingruntime.Global.ClearForTest()
	t.Cleanup(func() { pricingruntime.Global.ClearForTest() })

	// Seed approval that must remain unconsumed on prebuild failure.
	require.NoError(t, model.DB.Model(&model.CatalogSourceState{}).
		Where("provider = ?", OfficialPricingProviderClaude).
		Updates(map[string]any{
			"approved_suspect_hash":      "keep-me",
			"approved_suspect_old_count": 10,
			"approved_suspect_new_count": 3,
			"approved_suspect_by":        "root",
			"approved_suspect_at":        12345,
		}).Error)

	beforeRev, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)
	var beforeSnapshots int64
	require.NoError(t, model.DB.Model(&model.OfficialPricingSnapshot{}).Count(&beforeSnapshots).Error)
	var beforePrices int64
	require.NoError(t, model.DB.Model(&model.OfficialModelPrice{}).Count(&beforePrices).Error)

	// Unparsable local complete price makes prospective build fail closed.
	require.NoError(t, model.DB.Create(&model.ModelPricingOverride{
		ModelName:     "broken-local",
		PricingConfig: `{"mode":"not-a-real-mode","ratio":1}`,
		Origin:        model.ModelPricingOverrideOriginAdmin,
	}).Error)

	manifest := &CatalogCandidateManifest{
		SnapshotID:       "op_prebuild_bad",
		RunID:            "cr_prebuild_bad",
		ExpectedRevision: beforeRev,
		CandidateHash:    "hash-prebuild-bad",
		Rows: []model.OfficialModelPrice{{
			Provider:            OfficialPricingProviderClaude,
			ModelName:           "claude-prebuild",
			SourceURL:           OfficialPricingClaudeURL,
			InputUSDPerMTokens:  3,
			OutputUSDPerMTokens: 15,
			ModelRatio:          1.5,
			CompletionRatio:     5,
			Lifecycle:           model.OfficialPriceLifecycleFresh,
		}},
		Aliases: []model.CatalogModelAlias{{
			NormalizedExpression: "claude-prebuild",
			MatchKind:            model.CatalogAliasMatchExact,
			CanonicalModelID:     "claude-prebuild",
			Provider:             OfficialPricingProviderClaude,
			Source:               model.CatalogAliasSourceOfficial,
		}},
		Providers: []CatalogProviderCandidate{{
			Provider:        OfficialPricingProviderClaude,
			Status:          CatalogProviderStatusSucceeded,
			NormalizedCount: 1,
			ContentHash:     "c1",
			ApprovalMatched: true,
		}},
	}

	out, err := ActivateAndPublishCatalogGeneration(manifest, CatalogSyncRequest{RunID: "cr_prebuild_bad"}, nil)
	require.Error(t, err)
	assert.Nil(t, out)
	assert.Contains(t, err.Error(), "prospective shadow generation invalid")

	afterRev, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)
	assert.Equal(t, beforeRev, afterRev)

	var afterSnapshots int64
	require.NoError(t, model.DB.Model(&model.OfficialPricingSnapshot{}).Count(&afterSnapshots).Error)
	assert.Equal(t, beforeSnapshots, afterSnapshots)

	var afterPrices int64
	require.NoError(t, model.DB.Model(&model.OfficialModelPrice{}).Count(&afterPrices).Error)
	assert.Equal(t, beforePrices, afterPrices)

	var state model.CatalogSourceState
	require.NoError(t, model.DB.Where("provider = ?", OfficialPricingProviderClaude).First(&state).Error)
	assert.Equal(t, "keep-me", state.ApprovedSuspectHash)
	assert.Equal(t, 10, state.ApprovedSuspectOldCount)
	assert.Equal(t, 3, state.ApprovedSuspectNewCount)
	assert.Equal(t, "root", state.ApprovedSuspectBy)

	var runCount int64
	require.NoError(t, model.DB.Model(&model.CatalogSyncRun{}).Where("run_id = ?", "cr_prebuild_bad").Count(&runCount).Error)
	assert.Equal(t, int64(0), runCount)
	assert.Equal(t, int64(0), pricingruntime.Global.LoadedRevision())
}

func TestActivateAndPublish_PostCommitPublishFailureKeepsPending(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	pricingruntime.Global.ClearForTest()
	t.Cleanup(func() {
		catalogPublishTestHook = nil
		pricingruntime.Global.ClearForTest()
	})

	// Establish complete old generation in shadow + legacy maps.
	oldPrices := []model.OfficialModelPrice{{
		Provider: OfficialPricingProviderOpenAI, ModelName: "gpt-old-keep",
		ModelRatio: 1.0, CompletionRatio: 2.0, Lifecycle: model.OfficialPriceLifecycleFresh,
		SourceURL: OfficialPricingOpenAIURL,
	}}
	oldRev, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)
	oldAct, err := model.ActivateCatalogGeneration(model.CatalogActivationInput{
		SnapshotID: "op_old_keep", RunID: "cr_old_keep", ExpectedRevision: oldRev, Prices: oldPrices,
		Aliases: []model.CatalogModelAlias{{
			NormalizedExpression: "gpt-old-keep", MatchKind: model.CatalogAliasMatchExact,
			CanonicalModelID: "gpt-old-keep", Provider: OfficialPricingProviderOpenAI,
			Source: model.CatalogAliasSourceOfficial,
		}},
	})
	require.NoError(t, err)
	require.NoError(t, publishCommittedCatalogGeneration(oldAct.CommittedRevision, oldAct.SnapshotID, oldAct.RunID))
	assert.Equal(t, oldAct.CommittedRevision, pricingruntime.Global.LoadedRevision())
	_, oldPublished := pricingruntime.Global.Load().Prices["gpt-old-keep"]
	require.True(t, oldPublished)

	catalogPublishTestHook = func(gen *pricingruntime.PricingGeneration) error {
		return fmt.Errorf("injected post-commit publish failure")
	}

	nextRev, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)
	manifest := &CatalogCandidateManifest{
		SnapshotID:         "op_pending_pub",
		RunID:              "cr_pending_pub",
		ExpectedRevision:   nextRev,
		PreviousSnapshotID: oldAct.SnapshotID,
		CandidateHash:      "hash-pending",
		Rows: []model.OfficialModelPrice{{
			Provider: OfficialPricingProviderOpenAI, ModelName: "gpt-new-pending",
			ModelRatio: 9.0, CompletionRatio: 9.0, Lifecycle: model.OfficialPriceLifecycleFresh,
			SourceURL: OfficialPricingOpenAIURL,
		}},
		Aliases: []model.CatalogModelAlias{{
			NormalizedExpression: "gpt-new-pending", MatchKind: model.CatalogAliasMatchExact,
			CanonicalModelID: "gpt-new-pending", Provider: OfficialPricingProviderOpenAI,
			Source: model.CatalogAliasSourceOfficial,
		}},
		Providers: []CatalogProviderCandidate{{
			Provider: OfficialPricingProviderOpenAI, Status: CatalogProviderStatusSucceeded,
			NormalizedCount: 1, ContentHash: "n1",
		}},
	}

	out, err := ActivateAndPublishCatalogGeneration(manifest, CatalogSyncRequest{RunID: "cr_pending_pub"}, nil)
	require.NoError(t, err) // activation returns pending without hard error
	require.NotNil(t, out)
	assert.True(t, out.PublishPending)
	assert.False(t, out.Published)
	assert.Contains(t, out.PublishError, "injected post-commit publish failure")
	require.NotNil(t, out.Activation)
	assert.Greater(t, out.Activation.CommittedRevision, oldAct.CommittedRevision)

	// Memory readers stay on complete old generation.
	assert.Equal(t, oldAct.CommittedRevision, pricingruntime.Global.LoadedRevision())
	loaded := pricingruntime.Global.Load()
	require.NotNil(t, loaded)
	assert.Equal(t, "op_old_keep", loaded.OfficialSnapshotID)
	_, stillOld := loaded.Prices["gpt-old-keep"]
	assert.True(t, stillOld)
	_, newInShadow := loaded.Prices["gpt-new-pending"]
	assert.False(t, newInShadow)

	// Memory remains on the complete old generation while publish is pending.
	_, oldStill := pricingruntime.Global.Load().Prices["gpt-old-keep"]
	assert.True(t, oldStill)
	_, newInMemory := pricingruntime.Global.Load().Prices["gpt-new-pending"]
	assert.False(t, newInMemory)

	var run model.CatalogSyncRun
	require.NoError(t, model.DB.Where("run_id = ?", "cr_pending_pub").First(&run).Error)
	assert.Equal(t, model.CatalogSyncRunStatusCommittedPublishPending, run.Status)
	assert.Equal(t, out.Activation.CommittedRevision, run.CommittedPricingRevision)
	assert.Equal(t, "op_pending_pub", run.CommittedSnapshotID)

	// DB pointer already advanced (committed).
	activeID, err := model.GetActiveOfficialPricingSnapshotID()
	require.NoError(t, err)
	assert.Equal(t, "op_pending_pub", activeID)
}

func TestRunCatalogSync_PublishPendingIsTypedAndRecoverable(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	pricingruntime.Global.ClearForTest()
	t.Cleanup(func() {
		catalogPublishTestHook = nil
		pricingruntime.Global.ClearForTest()
	})

	disableAllExcept(t, OfficialPricingProviderClaude)
	claudeBody := officialPricingFixture(t, "claude", "success.md")
	withFixtureHTTP(t, map[string][]byte{OfficialPricingClaudeURL: claudeBody})

	catalogPublishTestHook = func(gen *pricingruntime.PricingGeneration) error {
		return fmt.Errorf("sync inject publish fail")
	}

	result, err := RunCatalogSync(context.Background(), CatalogSyncRequest{
		Mode:    CatalogSyncModeFull,
		Trigger: "test_pending_typed",
		RunID:   "cr_typed_pending",
	})
	require.Error(t, err)
	assert.True(t, IsCatalogPublishPending(err))
	require.NotNil(t, result)
	assert.Equal(t, CatalogSyncStatusCommittedReconciliationPend, result.Status)
	assert.NotEmpty(t, result.SnapshotID)
	assert.Greater(t, result.RuntimeRevision, int64(0))

	var run model.CatalogSyncRun
	require.NoError(t, model.DB.Where("run_id = ?", "cr_typed_pending").First(&run).Error)
	assert.Equal(t, model.CatalogSyncRunStatusCommittedPublishPending, run.Status)

	// Clear hook and recover without refetch (fixtures still installed but recovery
	// path never calls HTTP — exact rebuild from committed snapshot).
	catalogPublishTestHook = nil
	n, recErr := RecoverCommittedCatalogPublications(context.Background())
	require.NoError(t, recErr)
	assert.Equal(t, 1, n)
	assert.Equal(t, result.RuntimeRevision, pricingruntime.Global.LoadedRevision())

	require.NoError(t, model.DB.Where("run_id = ?", "cr_typed_pending").First(&run).Error)
	assert.Equal(t, model.CatalogSyncRunStatusSucceeded, run.Status)

	loaded := pricingruntime.Global.Load()
	require.NotNil(t, loaded)
	assert.NotEmpty(t, loaded.Prices)
}

func TestActivateAndPublish_ProspectiveEqualsExactRebuild(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	pricingruntime.Global.ClearForTest()
	t.Cleanup(func() { pricingruntime.Global.ClearForTest() })

	rows := []model.OfficialModelPrice{{
		Provider: OfficialPricingProviderOpenAI, ModelName: "gpt-eq",
		ModelRatio: 2.5, CompletionRatio: 4, Lifecycle: model.OfficialPriceLifecycleFresh,
		SourceURL: OfficialPricingOpenAIURL, InputUSDPerMTokens: 5, OutputUSDPerMTokens: 20,
	}}
	aliases := []model.CatalogModelAlias{{
		NormalizedExpression: "gpt-eq", MatchKind: model.CatalogAliasMatchExact,
		CanonicalModelID: "gpt-eq", Provider: OfficialPricingProviderOpenAI,
		Source: model.CatalogAliasSourceOfficial,
	}}
	rev, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)

	prospective, err := model.BuildProspectiveShadowPricingGeneration(rev+1, "op_eq", rows, aliases)
	require.NoError(t, err)

	act, err := model.ActivateCatalogGeneration(model.CatalogActivationInput{
		SnapshotID: "op_eq", RunID: "cr_eq", ExpectedRevision: rev, Prices: rows, Aliases: aliases,
	})
	require.NoError(t, err)
	require.NoError(t, model.BindShadowPricingGenerationRevision(prospective, act.CommittedRevision))

	exact, err := model.BuildShadowPricingGenerationExact(act.CommittedRevision, act.SnapshotID)
	require.NoError(t, err)
	assert.Equal(t, prospective.BuiltFromInputsHash, exact.BuiltFromInputsHash)
	assert.Equal(t, prospective.Revision, exact.Revision)
	assert.Equal(t, prospective.Prices["gpt-eq"].ConfigHash, exact.Prices["gpt-eq"].ConfigHash)
	assert.Equal(t, prospective.ExactAliases, exact.ExactAliases)
}

func TestActivateAndPublish_CASContentionNoPublish(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	pricingruntime.Global.ClearForTest()
	t.Cleanup(func() { pricingruntime.Global.ClearForTest() })

	rev, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)
	// Win first activation so expected revision advances.
	winRows := []model.OfficialModelPrice{{
		Provider: OfficialPricingProviderOpenAI, ModelName: "gpt-cas-win",
		ModelRatio: 1, CompletionRatio: 1, Lifecycle: model.OfficialPriceLifecycleFresh,
	}}
	_, err = model.ActivateCatalogGeneration(model.CatalogActivationInput{
		SnapshotID: "op_cas_win", RunID: "cr_cas_win", ExpectedRevision: rev, Prices: winRows,
		Aliases: []model.CatalogModelAlias{{
			NormalizedExpression: "gpt-cas-win", MatchKind: model.CatalogAliasMatchExact,
			CanonicalModelID: "gpt-cas-win", Provider: OfficialPricingProviderOpenAI,
			Source: model.CatalogAliasSourceOfficial,
		}},
	})
	require.NoError(t, err)

	loseManifest := &CatalogCandidateManifest{
		SnapshotID: "op_cas_lose", RunID: "cr_cas_lose", ExpectedRevision: rev, // stale
		Rows: []model.OfficialModelPrice{{
			Provider: OfficialPricingProviderOpenAI, ModelName: "gpt-cas-lose",
			ModelRatio: 3, CompletionRatio: 3, Lifecycle: model.OfficialPriceLifecycleFresh,
		}},
		Aliases: []model.CatalogModelAlias{{
			NormalizedExpression: "gpt-cas-lose", MatchKind: model.CatalogAliasMatchExact,
			CanonicalModelID: "gpt-cas-lose", Provider: OfficialPricingProviderOpenAI,
			Source: model.CatalogAliasSourceOfficial,
		}},
		Providers: []CatalogProviderCandidate{{
			Provider: OfficialPricingProviderOpenAI, Status: CatalogProviderStatusSucceeded, NormalizedCount: 1,
		}},
	}
	out, err := ActivateAndPublishCatalogGeneration(loseManifest, CatalogSyncRequest{RunID: "cr_cas_lose"}, nil)
	require.ErrorIs(t, err, model.ErrCatalogActivationCASConflict)
	assert.Nil(t, out)
	assert.Equal(t, int64(0), pricingruntime.Global.LoadedRevision())
}

func TestRecoverCommittedCatalogPublications_PreSupersededNoPublish(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	pricingruntime.Global.ClearForTest()
	t.Cleanup(func() { pricingruntime.Global.ClearForTest() })

	// Old pending generation N/A.
	oldPrices := []model.OfficialModelPrice{{
		Provider: OfficialPricingProviderOpenAI, ModelName: "gpt-old-super",
		ModelRatio: 1, CompletionRatio: 1, Lifecycle: model.OfficialPriceLifecycleFresh,
	}}
	rev, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)
	oldAct, err := model.ActivateCatalogGeneration(model.CatalogActivationInput{
		SnapshotID: "op_old_super", RunID: "cr_old_super", ExpectedRevision: rev, Prices: oldPrices,
		Aliases: []model.CatalogModelAlias{{
			NormalizedExpression: "gpt-old-super", MatchKind: model.CatalogAliasMatchExact,
			CanonicalModelID: "gpt-old-super", Provider: OfficialPricingProviderOpenAI,
			Source: model.CatalogAliasSourceOfficial,
		}},
	})
	require.NoError(t, err)

	// Newer active N+1/B already committed and published to memory.
	newPrices := []model.OfficialModelPrice{{
		Provider: OfficialPricingProviderOpenAI, ModelName: "gpt-new-super",
		ModelRatio: 2, CompletionRatio: 2, Lifecycle: model.OfficialPriceLifecycleFresh,
	}}
	rev2, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)
	newAct, err := model.ActivateCatalogGeneration(model.CatalogActivationInput{
		SnapshotID: "op_new_super", RunID: "cr_new_super", ExpectedRevision: rev2,
		PreviousSnapshotID: oldAct.SnapshotID, Prices: newPrices,
		Aliases: []model.CatalogModelAlias{{
			NormalizedExpression: "gpt-new-super", MatchKind: model.CatalogAliasMatchExact,
			CanonicalModelID: "gpt-new-super", Provider: OfficialPricingProviderOpenAI,
			Source: model.CatalogAliasSourceOfficial,
		}},
	})
	require.NoError(t, err)
	require.NoError(t, publishCommittedCatalogGeneration(newAct.CommittedRevision, newAct.SnapshotID, newAct.RunID))
	assert.Equal(t, newAct.CommittedRevision, pricingruntime.Global.LoadedRevision())
	loadedBefore := pricingruntime.Global.Load()
	require.NotNil(t, loadedBefore)
	assert.Equal(t, "op_new_super", loadedBefore.OfficialSnapshotID)

	// Old run still pending.
	var oldRun model.CatalogSyncRun
	require.NoError(t, model.DB.Where("run_id = ?", "cr_old_super").First(&oldRun).Error)
	assert.Equal(t, model.CatalogSyncRunStatusCommittedPublishPending, oldRun.Status)

	n, err := RecoverCommittedCatalogPublications(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 0, n, "superseded run must not count as recovered publish")

	require.NoError(t, model.DB.Where("run_id = ?", "cr_old_super").First(&oldRun).Error)
	assert.Equal(t, model.CatalogSyncRunStatusSuperseded, oldRun.Status)
	assert.Contains(t, oldRun.ErrorDetails, "superseded")
	assert.Contains(t, oldRun.ErrorDetails, "op_new_super")
	assert.Greater(t, oldRun.CompletedAt, int64(0))

	// Memory and active unchanged.
	assert.Equal(t, newAct.CommittedRevision, pricingruntime.Global.LoadedRevision())
	assert.Equal(t, "op_new_super", pricingruntime.Global.Load().OfficialSnapshotID)
	activeID, err := model.GetActiveOfficialPricingSnapshotID()
	require.NoError(t, err)
	assert.Equal(t, "op_new_super", activeID)

	// Second recovery is a no-op (no pending, no infinite retry).
	n, err = RecoverCommittedCatalogPublications(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 0, n)
}

func TestRecoverCommittedCatalogPublications_MidBuildSuperseded(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	pricingruntime.Global.ClearForTest()
	t.Cleanup(func() {
		catalogRecoveryAfterExactBuildTestHook = nil
		pricingruntime.Global.ClearForTest()
	})

	// Establish old complete memory generation.
	oldPrices := []model.OfficialModelPrice{{
		Provider: OfficialPricingProviderOpenAI, ModelName: "gpt-mid-old",
		ModelRatio: 1, CompletionRatio: 1, Lifecycle: model.OfficialPriceLifecycleFresh,
	}}
	rev, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)
	oldAct, err := model.ActivateCatalogGeneration(model.CatalogActivationInput{
		SnapshotID: "op_mid_old", RunID: "cr_mid_old", ExpectedRevision: rev, Prices: oldPrices,
		Aliases: []model.CatalogModelAlias{{
			NormalizedExpression: "gpt-mid-old", MatchKind: model.CatalogAliasMatchExact,
			CanonicalModelID: "gpt-mid-old", Provider: OfficialPricingProviderOpenAI,
			Source: model.CatalogAliasSourceOfficial,
		}},
	})
	require.NoError(t, err)
	require.NoError(t, publishCommittedCatalogGeneration(oldAct.CommittedRevision, oldAct.SnapshotID, oldAct.RunID))

	// Pending generation that will be superseded mid-build.
	pendPrices := []model.OfficialModelPrice{{
		Provider: OfficialPricingProviderOpenAI, ModelName: "gpt-mid-pend",
		ModelRatio: 3, CompletionRatio: 3, Lifecycle: model.OfficialPriceLifecycleFresh,
	}}
	rev2, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)
	pendAct, err := model.ActivateCatalogGeneration(model.CatalogActivationInput{
		SnapshotID: "op_mid_pend", RunID: "cr_mid_pend", ExpectedRevision: rev2,
		PreviousSnapshotID: oldAct.SnapshotID, Prices: pendPrices,
		Aliases: []model.CatalogModelAlias{{
			NormalizedExpression: "gpt-mid-pend", MatchKind: model.CatalogAliasMatchExact,
			CanonicalModelID: "gpt-mid-pend", Provider: OfficialPricingProviderOpenAI,
			Source: model.CatalogAliasSourceOfficial,
		}},
	})
	require.NoError(t, err)

	// Crash before publish: memory remains on complete old generation while DB
	// active already points at the pending snapshot.
	pricingruntime.Global.ClearForTest()
	oldGen, err := model.BuildShadowPricingGenerationExact(oldAct.CommittedRevision, oldAct.SnapshotID)
	require.NoError(t, err)
	require.NoError(t, model.PublishOnlyShadowPricingGeneration(oldGen))
	assert.Equal(t, oldAct.CommittedRevision, pricingruntime.Global.LoadedRevision())

	// During recovery build→publish window, a newer activation becomes active.
	catalogRecoveryAfterExactBuildTestHook = func(run model.CatalogSyncRun) {
		if run.RunID != "cr_mid_pend" {
			return
		}
		newerPrices := []model.OfficialModelPrice{{
			Provider: OfficialPricingProviderOpenAI, ModelName: "gpt-mid-newer",
			ModelRatio: 9, CompletionRatio: 9, Lifecycle: model.OfficialPriceLifecycleFresh,
		}}
		curRev, hookErr := model.GetPricingRuntimeRevision()
		require.NoError(t, hookErr)
		_, hookErr = model.ActivateCatalogGeneration(model.CatalogActivationInput{
			SnapshotID: "op_mid_newer", RunID: "cr_mid_newer", ExpectedRevision: curRev,
			PreviousSnapshotID: pendAct.SnapshotID, Prices: newerPrices,
			Aliases: []model.CatalogModelAlias{{
				NormalizedExpression: "gpt-mid-newer", MatchKind: model.CatalogAliasMatchExact,
				CanonicalModelID: "gpt-mid-newer", Provider: OfficialPricingProviderOpenAI,
				Source: model.CatalogAliasSourceOfficial,
			}},
		})
		require.NoError(t, hookErr)
	}

	n, err := RecoverCommittedCatalogPublications(context.Background())
	require.NoError(t, err)
	// Mid pending must not publish its own payload. Concurrent newer pending may
	// still be recovered in the same pass after align.
	assert.LessOrEqual(t, n, 1)

	var pendRun model.CatalogSyncRun
	require.NoError(t, model.DB.Where("run_id = ?", "cr_mid_pend").First(&pendRun).Error)
	assert.Equal(t, model.CatalogSyncRunStatusSuperseded, pendRun.Status)
	assert.Contains(t, pendRun.ErrorDetails, "superseded")
	assert.Contains(t, pendRun.ErrorDetails, "op_mid_newer")

	// Memory must not be the superseded mid payload.
	loaded := pricingruntime.Global.Load()
	require.NotNil(t, loaded)
	assert.NotEqual(t, "op_mid_pend", loaded.OfficialSnapshotID)
	// Active is newer; memory should align to newer (best effort).
	activeID, err := model.GetActiveOfficialPricingSnapshotID()
	require.NoError(t, err)
	assert.Equal(t, "op_mid_newer", activeID)
	assert.Equal(t, "op_mid_newer", loaded.OfficialSnapshotID)
	assert.Greater(t, loaded.Revision, pendAct.CommittedRevision)
}

func TestRecoverCommittedCatalogPublications_MemoryNewerNoDowngrade(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	pricingruntime.Global.ClearForTest()
	t.Cleanup(func() { pricingruntime.Global.ClearForTest() })

	oldPrices := []model.OfficialModelPrice{{
		Provider: OfficialPricingProviderOpenAI, ModelName: "gpt-mem-old",
		ModelRatio: 1, CompletionRatio: 1, Lifecycle: model.OfficialPriceLifecycleFresh,
	}}
	rev, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)
	oldAct, err := model.ActivateCatalogGeneration(model.CatalogActivationInput{
		SnapshotID: "op_mem_old", RunID: "cr_mem_old", ExpectedRevision: rev, Prices: oldPrices,
		Aliases: []model.CatalogModelAlias{{
			NormalizedExpression: "gpt-mem-old", MatchKind: model.CatalogAliasMatchExact,
			CanonicalModelID: "gpt-mem-old", Provider: OfficialPricingProviderOpenAI,
			Source: model.CatalogAliasSourceOfficial,
		}},
	})
	require.NoError(t, err)

	newPrices := []model.OfficialModelPrice{{
		Provider: OfficialPricingProviderOpenAI, ModelName: "gpt-mem-new",
		ModelRatio: 5, CompletionRatio: 5, Lifecycle: model.OfficialPriceLifecycleFresh,
	}}
	rev2, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)
	newAct, err := model.ActivateCatalogGeneration(model.CatalogActivationInput{
		SnapshotID: "op_mem_new", RunID: "cr_mem_new", ExpectedRevision: rev2,
		PreviousSnapshotID: oldAct.SnapshotID, Prices: newPrices,
		Aliases: []model.CatalogModelAlias{{
			NormalizedExpression: "gpt-mem-new", MatchKind: model.CatalogAliasMatchExact,
			CanonicalModelID: "gpt-mem-new", Provider: OfficialPricingProviderOpenAI,
			Source: model.CatalogAliasSourceOfficial,
		}},
	})
	require.NoError(t, err)
	require.NoError(t, publishCommittedCatalogGeneration(newAct.CommittedRevision, newAct.SnapshotID, newAct.RunID))
	memRev := pricingruntime.Global.LoadedRevision()
	assert.Equal(t, newAct.CommittedRevision, memRev)

	// Old still pending; recovery must supersede without lowering memory.
	n, err := RecoverCommittedCatalogPublications(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 0, n)

	var oldRun model.CatalogSyncRun
	require.NoError(t, model.DB.Where("run_id = ?", "cr_mem_old").First(&oldRun).Error)
	assert.Equal(t, model.CatalogSyncRunStatusSuperseded, oldRun.Status)
	assert.Equal(t, memRev, pricingruntime.Global.LoadedRevision())
	assert.Equal(t, "op_mem_new", pricingruntime.Global.Load().OfficialSnapshotID)
}

func TestRecoverCommittedCatalogPublications_MatchingActiveRecovers(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	pricingruntime.Global.ClearForTest()
	t.Cleanup(func() { pricingruntime.Global.ClearForTest() })

	prices := []model.OfficialModelPrice{{
		Provider: OfficialPricingProviderOpenAI, ModelName: "gpt-match-rec",
		ModelRatio: 1.5, CompletionRatio: 2.5, Lifecycle: model.OfficialPriceLifecycleFresh,
	}}
	rev, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)
	act, err := model.ActivateCatalogGeneration(model.CatalogActivationInput{
		SnapshotID: "op_match_rec", RunID: "cr_match_rec", ExpectedRevision: rev, Prices: prices,
		Aliases: []model.CatalogModelAlias{{
			NormalizedExpression: "gpt-match-rec", MatchKind: model.CatalogAliasMatchExact,
			CanonicalModelID: "gpt-match-rec", Provider: OfficialPricingProviderOpenAI,
			Source: model.CatalogAliasSourceOfficial,
		}},
	})
	require.NoError(t, err)
	pricingruntime.Global.ClearForTest()

	n, err := RecoverCommittedCatalogPublications(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, act.CommittedRevision, pricingruntime.Global.LoadedRevision())
	assert.Equal(t, "op_match_rec", pricingruntime.Global.Load().OfficialSnapshotID)

	var run model.CatalogSyncRun
	require.NoError(t, model.DB.Where("run_id = ?", "cr_match_rec").First(&run).Error)
	assert.Equal(t, model.CatalogSyncRunStatusSucceeded, run.Status)
}

func TestRollbackCatalogGeneration_StillPublishesGreaterRevision(t *testing.T) {
	// Covered by TestRollbackCatalogGeneration_GreaterRevisionAndAliasSwitch;
	// keep an explicit supersession-safe assertion that larger revision wins.
	setupOfficialMetadataServiceTestDB(t)
	pricingruntime.Global.ClearForTest()
	t.Cleanup(func() { pricingruntime.Global.ClearForTest() })

	p1 := []model.OfficialModelPrice{{
		Provider: OfficialPricingProviderOpenAI, ModelName: "gpt-rb2-a",
		ModelRatio: 1, CompletionRatio: 1, Lifecycle: model.OfficialPriceLifecycleFresh,
	}}
	rev, _ := model.GetPricingRuntimeRevision()
	a1, err := model.ActivateCatalogGeneration(model.CatalogActivationInput{
		SnapshotID: "op_rb2_1", RunID: "cr_rb2_1", ExpectedRevision: rev, Prices: p1,
		Aliases: []model.CatalogModelAlias{{
			NormalizedExpression: "gpt-rb2-a", MatchKind: model.CatalogAliasMatchExact,
			CanonicalModelID: "gpt-rb2-a", Provider: OfficialPricingProviderOpenAI,
			Source: model.CatalogAliasSourceOfficial,
		}},
	})
	require.NoError(t, err)
	require.NoError(t, publishCommittedCatalogGeneration(a1.CommittedRevision, a1.SnapshotID, a1.RunID))

	p2 := []model.OfficialModelPrice{{
		Provider: OfficialPricingProviderOpenAI, ModelName: "gpt-rb2-b",
		ModelRatio: 2, CompletionRatio: 2, Lifecycle: model.OfficialPriceLifecycleFresh,
	}}
	rev2, _ := model.GetPricingRuntimeRevision()
	a2, err := model.ActivateCatalogGeneration(model.CatalogActivationInput{
		SnapshotID: "op_rb2_2", RunID: "cr_rb2_2", ExpectedRevision: rev2, Prices: p2,
		PreviousSnapshotID: a1.SnapshotID,
		Aliases: []model.CatalogModelAlias{{
			NormalizedExpression: "gpt-rb2-b", MatchKind: model.CatalogAliasMatchExact,
			CanonicalModelID: "gpt-rb2-b", Provider: OfficialPricingProviderOpenAI,
			Source: model.CatalogAliasSourceOfficial,
		}},
	})
	require.NoError(t, err)
	require.NoError(t, publishCommittedCatalogGeneration(a2.CommittedRevision, a2.SnapshotID, a2.RunID))
	assert.Equal(t, a2.CommittedRevision, pricingruntime.Global.LoadedRevision())

	out, err := RollbackCatalogGeneration(a1.SnapshotID, "cr_rb2_back")
	require.NoError(t, err)
	require.NotNil(t, out.Activation)
	assert.True(t, out.Published)
	assert.Greater(t, out.Activation.CommittedRevision, a2.CommittedRevision)
	assert.Equal(t, out.Activation.CommittedRevision, pricingruntime.Global.LoadedRevision())
	assert.Equal(t, out.Activation.SnapshotID, pricingruntime.Global.Load().OfficialSnapshotID)
}

func TestPublishPreparedCatalogGenerationPublishesOfficialPrices(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)

	revision, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)
	activation, err := model.ActivateCatalogGeneration(model.CatalogActivationInput{
		SnapshotID: "op_compat_retry", RunID: "cr_compat_retry", ExpectedRevision: revision,
		Prices: []model.OfficialModelPrice{{
			Provider: OfficialPricingProviderOpenAI, ModelName: "gpt-compat-retry",
			ModelRatio: 3, CompletionRatio: 4, Lifecycle: model.OfficialPriceLifecycleFresh,
		}},
		Aliases: []model.CatalogModelAlias{{
			NormalizedExpression: "gpt-compat-retry", MatchKind: model.CatalogAliasMatchExact,
			CanonicalModelID: "gpt-compat-retry", Provider: OfficialPricingProviderOpenAI,
		}},
	})
	require.NoError(t, err)

	require.NoError(t, publishCommittedCatalogGeneration(activation.CommittedRevision, activation.SnapshotID, activation.RunID))
	loaded := pricingruntime.Global.Load()
	require.NotNil(t, loaded)
	assert.Equal(t, activation.CommittedRevision, loaded.Revision)
	price, found := loaded.Prices["gpt-compat-retry"]
	require.True(t, found)
	assert.Equal(t, pricingruntime.AuthorityOfficial, price.Authority)
	var run model.CatalogSyncRun
	require.NoError(t, model.DB.Where("run_id = ?", activation.RunID).First(&run).Error)
	assert.Equal(t, model.CatalogSyncRunStatusSucceeded, run.Status)
}
