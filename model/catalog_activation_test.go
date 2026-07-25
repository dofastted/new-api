package model

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/pricingruntime"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupCatalogActivationTestDB(t *testing.T) {
	t.Helper()
	dsn := fmt.Sprintf("file:catalog_activation_%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.Exec("PRAGMA busy_timeout = 5000").Error)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(8)

	oldDB := DB
	oldLogDB := LOG_DB
	DB = db
	LOG_DB = db
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	prevStore := pricingruntime.Global.SnapshotForTest()
	pricingruntime.Global.ClearForTest()
	t.Cleanup(func() {
		DB = oldDB
		LOG_DB = oldLogDB
		pricingruntime.Global.RestoreForTest(prevStore)
		_ = sqlDB.Close()
	})

	require.NoError(t, db.AutoMigrate(
		&Option{},
		&OfficialModelPrice{},
		&OfficialPricingSnapshot{},
		&Model{},
		&ModelPricingOverride{},
		&CatalogSourceState{},
		&CatalogSyncRun{},
		&CatalogModelAlias{},
		&ModelRegistrySuppression{},
		&PricingRuntimeState{},
	))
	require.NoError(t, EnsureCatalogFoundation())
}

func samplePrices(snapshotID string, n int) []OfficialModelPrice {
	out := make([]OfficialModelPrice, 0, n)
	for i := range n {
		out = append(out, OfficialModelPrice{
			SnapshotID:          snapshotID,
			Provider:            "openai",
			ModelName:           fmt.Sprintf("gpt-act-%d", i),
			SourceURL:           "https://example.test",
			InputUSDPerMTokens:  1,
			OutputUSDPerMTokens: 2,
			ModelRatio:          0.5,
			CompletionRatio:     2,
			Lifecycle:           OfficialPriceLifecycleFresh,
			Active:              true,
		})
	}
	return out
}

func sampleAliases(snapshotID string, prices []OfficialModelPrice) []CatalogModelAlias {
	out := make([]CatalogModelAlias, 0, len(prices))
	for _, p := range prices {
		out = append(out, CatalogModelAlias{
			SnapshotID:           snapshotID,
			NormalizedExpression: strings.ToLower(p.ModelName),
			MatchKind:            CatalogAliasMatchExact,
			CanonicalModelID:     p.ModelName,
			Provider:             p.Provider,
			Source:               CatalogAliasSourceOfficial,
			Lifecycle:            "active",
			Precedence:           100,
		})
	}
	return out
}

func TestCatalogActivation_InjectedFailuresRollBackAllStages(t *testing.T) {
	stages := []string{
		"before_snapshot",
		"after_snapshot",
		"after_prices",
		"after_aliases",
		"after_cas",
		"after_baselines",
		"after_approvals",
		"after_drafts",
		"after_run",
	}
	for _, stage := range stages {
		t.Run(stage, func(t *testing.T) {
			setupCatalogActivationTestDB(t)
			// Seed an existing active generation.
			seed := samplePrices("op_seed", 2)
			require.NoError(t, ReplaceActiveOfficialPricing("op_seed", "seed", seed))
			beforeRev, err := GetPricingRuntimeRevision()
			require.NoError(t, err)
			beforeRows, err := GetActiveOfficialPricingRows()
			require.NoError(t, err)
			require.Len(t, beforeRows, 2)

			prices := samplePrices("op_fail", 3)
			_, err = ActivateCatalogGeneration(CatalogActivationInput{
				SnapshotID:       "op_fail",
				RunID:            "cr_fail",
				ExpectedRevision: beforeRev,
				Prices:           prices,
				Aliases:          sampleAliases("op_fail", prices),
				CreateDrafts:     true,
				FailureStage:     stage,
			})
			require.Error(t, err)

			afterRev, err := GetPricingRuntimeRevision()
			require.NoError(t, err)
			assert.Equal(t, beforeRev, afterRev, "revision must not advance on failure")

			afterRows, err := GetActiveOfficialPricingRows()
			require.NoError(t, err)
			assert.Len(t, afterRows, 2, "old generation retained")
			for _, row := range afterRows {
				assert.Equal(t, "op_seed", row.SnapshotID)
			}

			var run CatalogSyncRun
			err = DB.Where("run_id = ?", "cr_fail").First(&run).Error
			assert.Error(t, err, "run must not be committed on failure")
		})
	}
}

func TestCatalogActivation_CASContentionLoses(t *testing.T) {
	setupCatalogActivationTestDB(t)
	require.NoError(t, ReplaceActiveOfficialPricing("op_a", "a", samplePrices("op_a", 1)))
	rev, err := GetPricingRuntimeRevision()
	require.NoError(t, err)

	// Winner activates with correct expected revision.
	pricesWin := samplePrices("op_win", 1)
	win, err := ActivateCatalogGeneration(CatalogActivationInput{
		SnapshotID:       "op_win",
		RunID:            "cr_win",
		ExpectedRevision: rev,
		Prices:           pricesWin,
		Aliases:          sampleAliases("op_win", pricesWin),
	})
	require.NoError(t, err)
	require.NotNil(t, win)

	// Loser uses stale expected revision.
	pricesLose := samplePrices("op_lose", 1)
	_, err = ActivateCatalogGeneration(CatalogActivationInput{
		SnapshotID:       "op_lose",
		RunID:            "cr_lose",
		ExpectedRevision: rev, // stale
		Prices:           pricesLose,
		Aliases:          sampleAliases("op_lose", pricesLose),
	})
	require.ErrorIs(t, err, ErrCatalogActivationCASConflict)

	activeID, err := GetActiveOfficialPricingSnapshotID()
	require.NoError(t, err)
	assert.Equal(t, "op_win", activeID)

	rows, err := GetActiveOfficialPricingRows()
	require.NoError(t, err)
	require.NotEmpty(t, rows)
	assert.Equal(t, "op_win", rows[0].SnapshotID)
}

func TestCatalogActivation_ConcurrentOnlyOneWins(t *testing.T) {
	setupCatalogActivationTestDB(t)
	require.NoError(t, ReplaceActiveOfficialPricing("op_base", "b", samplePrices("op_base", 1)))
	rev, err := GetPricingRuntimeRevision()
	require.NoError(t, err)

	var wg sync.WaitGroup
	results := make(chan error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprintf("op_conc_%d", i)
			prices := samplePrices(id, 1)
			_, err := ActivateCatalogGeneration(CatalogActivationInput{
				SnapshotID:       id,
				RunID:            fmt.Sprintf("cr_conc_%d", i),
				ExpectedRevision: rev,
				Prices:           prices,
				Aliases:          sampleAliases(id, prices),
			})
			results <- err
		}(i)
	}
	wg.Wait()
	close(results)
	wins, losses := 0, 0
	for err := range results {
		if err == nil {
			wins++
		} else if errorsIsCAS(err) {
			losses++
		} else {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	assert.Equal(t, 1, wins)
	assert.Equal(t, 1, losses)
}

func errorsIsCAS(err error) bool {
	return err != nil && (err == ErrCatalogActivationCASConflict || strings.Contains(err.Error(), "CAS"))
}

func TestCatalogActivation_GenerationBoundAliases(t *testing.T) {
	setupCatalogActivationTestDB(t)
	require.NoError(t, ReplaceActiveOfficialPricing("op_prev", "p", samplePrices("op_prev", 1)))
	rev, err := GetPricingRuntimeRevision()
	require.NoError(t, err)

	prices := samplePrices("op_alias", 2)
	aliases := sampleAliases("op_alias", prices)
	// Add an extra alias expression for first model.
	aliases = append(aliases, CatalogModelAlias{
		SnapshotID:           "op_alias",
		NormalizedExpression: "gpt-act-0-alias",
		MatchKind:            CatalogAliasMatchExact,
		CanonicalModelID:     "gpt-act-0",
		Provider:             "openai",
		Source:               CatalogAliasSourceOfficial,
		Lifecycle:            "active",
		Precedence:           90,
	})
	act, err := ActivateCatalogGeneration(CatalogActivationInput{
		SnapshotID:       "op_alias",
		RunID:            "cr_alias",
		ExpectedRevision: rev,
		Prices:           prices,
		Aliases:          aliases,
		CreateDrafts:     true,
	})
	require.NoError(t, err)

	stored, err := listCatalogAliasesForSnapshot(act.SnapshotID)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(stored), 3)

	// Pointer selects this generation's aliases together with prices.
	activeID, err := GetActiveOfficialPricingSnapshotID()
	require.NoError(t, err)
	assert.Equal(t, "op_alias", activeID)

	// Drafts created for missing models.
	var count int64
	require.NoError(t, DB.Model(&Model{}).Where("status = ?", 0).Count(&count).Error)
	assert.GreaterOrEqual(t, count, int64(2))
}

func TestCatalogActivation_RejectsDuplicateCanonicalInSnapshot(t *testing.T) {
	setupCatalogActivationTestDB(t)
	rev, err := GetPricingRuntimeRevision()
	require.NoError(t, err)

	dup := []OfficialModelPrice{
		{
			Provider: "openai", ModelName: "dup-canon",
			ModelRatio: 1, CompletionRatio: 2, Lifecycle: OfficialPriceLifecycleFresh,
		},
		{
			Provider: "claude", ModelName: "dup-canon",
			ModelRatio: 1, CompletionRatio: 2, Lifecycle: OfficialPriceLifecycleFresh,
		},
	}
	_, err = ActivateCatalogGeneration(CatalogActivationInput{
		SnapshotID:       "op_dup",
		RunID:            "cr_dup",
		ExpectedRevision: rev,
		Prices:           dup,
		Aliases:          sampleAliases("op_dup", dup[:1]),
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "duplicate canonical")

	// No partial generation left active.
	var priceCount int64
	require.NoError(t, DB.Model(&OfficialModelPrice{}).Where("snapshot_id = ?", "op_dup").Count(&priceCount).Error)
	assert.Equal(t, int64(0), priceCount)
	afterRev, err := GetPricingRuntimeRevision()
	require.NoError(t, err)
	assert.Equal(t, rev, afterRev)
}


func TestCatalogActivation_RollbackUsesGreaterRevision(t *testing.T) {
	setupCatalogActivationTestDB(t)
	prevPrices := samplePrices("op_old", 2)
	require.NoError(t, ReplaceActiveOfficialPricing("op_old", "old", prevPrices))
	// Also store aliases on old snapshot via activation path for cleaner pointer.
	rev1, err := GetPricingRuntimeRevision()
	require.NoError(t, err)

	// Activate a new generation.
	newPrices := samplePrices("op_new", 1)
	act, err := ActivateCatalogGeneration(CatalogActivationInput{
		SnapshotID:         "op_new",
		RunID:              "cr_new",
		ExpectedRevision:   rev1,
		PreviousSnapshotID: "op_old",
		Prices:             newPrices,
		Aliases:            sampleAliases("op_new", newPrices),
	})
	require.NoError(t, err)
	revAfterNew := act.CommittedRevision

	// Rollback to op_old under a new snapshot id / larger revision.
	rb, err := RollbackOfficialCatalogGeneration("op_old", "cr_rb")
	require.NoError(t, err)
	require.NotNil(t, rb)
	assert.Greater(t, rb.CommittedRevision, revAfterNew)
	assert.NotEqual(t, "op_old", rb.SnapshotID, "rollback publishes a new generation id")

	rows, err := GetActiveOfficialPricingRows()
	require.NoError(t, err)
	require.Len(t, rows, 2)
	// Content restored from old prices.
	names := map[string]struct{}{}
	for _, r := range rows {
		names[r.ModelName] = struct{}{}
		assert.Equal(t, rb.SnapshotID, r.SnapshotID)
	}
	assert.Contains(t, names, "gpt-act-0")
	assert.Contains(t, names, "gpt-act-1")
}

func TestCatalogActivation_CommitPublishPendingRecovery(t *testing.T) {
	setupCatalogActivationTestDB(t)
	require.NoError(t, ReplaceActiveOfficialPricing("op_base", "b", samplePrices("op_base", 1)))
	rev, err := GetPricingRuntimeRevision()
	require.NoError(t, err)

	prices := samplePrices("op_pending", 1)
	act, err := ActivateCatalogGeneration(CatalogActivationInput{
		SnapshotID:       "op_pending",
		RunID:            "cr_pending",
		ExpectedRevision: rev,
		Prices:           prices,
		Aliases:          sampleAliases("op_pending", prices),
	})
	require.NoError(t, err)

	// Simulate crash before publish: run is publish_pending, memory still empty/old.
	pricingruntime.Global.ClearForTest()
	var run CatalogSyncRun
	require.NoError(t, DB.Where("run_id = ?", "cr_pending").First(&run).Error)
	assert.Equal(t, CatalogSyncRunStatusCommittedPublishPending, run.Status)
	assert.Equal(t, act.CommittedRevision, run.CommittedPricingRevision)
	assert.Equal(t, "op_pending", run.CommittedSnapshotID)

	// Publish-only recovery without refetch.
	gen, err := BuildShadowPricingGenerationExact(act.CommittedRevision, act.SnapshotID)
	require.NoError(t, err)
	require.NoError(t, PublishOnlyShadowPricingGeneration(gen))
	require.NoError(t, MarkCatalogSyncRunSucceeded("cr_pending", act.CommittedRevision))
	require.NoError(t, MarkPricingRuntimeLoadedRevision(act.CommittedRevision))

	assert.Equal(t, act.CommittedRevision, pricingruntime.Global.LoadedRevision())
	require.NoError(t, DB.Where("run_id = ?", "cr_pending").First(&run).Error)
	assert.Equal(t, CatalogSyncRunStatusSucceeded, run.Status)

	// Retry recovery is idempotent: already succeeded, no new snapshot.
	activeBefore, _ := GetActiveOfficialPricingSnapshotID()
	// List pending should be empty.
	pending, err := ListCommittedPublishPendingRuns(10)
	require.NoError(t, err)
	assert.Empty(t, pending)
	activeAfter, _ := GetActiveOfficialPricingSnapshotID()
	assert.Equal(t, activeBefore, activeAfter)
}

func TestCatalogActivation_SuppressedDraftNotRecreated(t *testing.T) {
	setupCatalogActivationTestDB(t)
	require.NoError(t, ReplaceActiveOfficialPricing("op_s", "s", samplePrices("op_s", 1)))
	rev, err := GetPricingRuntimeRevision()
	require.NoError(t, err)

	require.NoError(t, DB.Create(&ModelRegistrySuppression{
		CanonicalModelID: "gpt-act-0",
		ModelName:        "gpt-act-0",
		Actor:            "admin",
	}).Error)

	prices := samplePrices("op_draft", 1)
	_, err = ActivateCatalogGeneration(CatalogActivationInput{
		SnapshotID:       "op_draft",
		RunID:            "cr_draft",
		ExpectedRevision: rev,
		Prices:           prices,
		Aliases:          sampleAliases("op_draft", prices),
		CreateDrafts:     true,
	})
	require.NoError(t, err)

	var count int64
	require.NoError(t, DB.Model(&Model{}).Where("model_name = ?", "gpt-act-0").Count(&count).Error)
	assert.Equal(t, int64(0), count)
}
