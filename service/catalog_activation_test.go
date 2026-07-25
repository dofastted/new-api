package service

import (
	"context"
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
