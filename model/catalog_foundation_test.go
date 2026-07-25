package model

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func openCatalogFoundationTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:catalog_foundation_%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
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
	t.Cleanup(func() {
		DB = oldDB
		LOG_DB = oldLogDB
		_ = sqlDB.Close()
	})
	return db
}

func migrateHeadFixture(t *testing.T, db *gorm.DB) {
	t.Helper()
	require.NoError(t, db.AutoMigrate(
		&Option{},
		&OfficialPricingSnapshot{},
		&OfficialModelPrice{},
		&ModelPricingOverride{},
	))
}

func TestCatalogFoundation_FreshMigration(t *testing.T) {
	db := openCatalogFoundationTestDB(t)
	migrateHeadFixture(t, db)

	require.NoError(t, EnsureCatalogFoundation())

	states, err := ListCatalogSourceStates()
	require.NoError(t, err)
	require.Len(t, states, len(DefaultCatalogSourceProviders))
	enabled := 0
	providers := map[string]bool{}
	for _, state := range states {
		providers[state.Provider] = true
		if state.Enabled {
			enabled++
		}
	}
	assert.Equal(t, len(DefaultCatalogSourceProviders), enabled)
	for _, provider := range DefaultCatalogSourceProviders {
		assert.True(t, providers[provider], "missing provider %s", provider)
	}
	assert.True(t, providers["kimi"])

	state, err := GetPricingRuntimeState()
	require.NoError(t, err)
	require.NotNil(t, state)
	assert.Equal(t, PricingRuntimeStateSingletonID, state.ID)
	assert.Equal(t, int64(0), state.Revision)
	assert.Empty(t, state.ActiveOfficialSnapshotID)

	// Additive tables exist and accept rows.
	require.NoError(t, db.Create(&CatalogSyncRun{
		RunID:       "cr_test_fresh",
		RequestHash: "hash-a",
		Mode:        "full",
		Status:      CatalogSyncRunStatusPending,
	}).Error)
	require.NoError(t, db.Create(&ModelRegistrySuppression{
		CanonicalModelID: "model-x",
		Actor:            "tester",
	}).Error)
	// Default policy is seeded by EnsureDefaultBillingModifierPolicyTemplate;
	// verify it and insert a non-default key to prove the table accepts rows.
	var seededPolicy BillingModifierPolicy
	require.NoError(t, db.Where("policy_key = ?", BillingModifierPolicyKeyDefault).First(&seededPolicy).Error)
	assert.NotEmpty(t, seededPolicy.PolicyHash)
	assert.Equal(t, "system_migration_template", seededPolicy.Actor)
	require.NoError(t, db.Create(&BillingModifierPolicy{
		PolicyKey:   "operator-scope",
		PolicyJSON:  `{}`,
		PolicyHash:  "empty",
	}).Error)
	// Repeat seed must remain idempotent and not clobber operator-scope or default.
	require.NoError(t, EnsureDefaultBillingModifierPolicyTemplate())
	var defaultCount int64
	require.NoError(t, db.Model(&BillingModifierPolicy{}).Where("policy_key = ?", BillingModifierPolicyKeyDefault).Count(&defaultCount).Error)
	assert.Equal(t, int64(1), defaultCount)
	require.NoError(t, db.Where("policy_key = ?", BillingModifierPolicyKeyDefault).First(&seededPolicy).Error)
	assert.Equal(t, "system_migration_template", seededPolicy.Actor)
	require.NoError(t, db.Create(&ChannelPricingImportCandidate{
		CandidateID:   "cand-1",
		ChannelID:     1,
		Actor:         "tester",
		CandidateHash: "h1",
		PayloadJSON:   `[]`,
		ExpiresAt:     common.GetTimestamp() + 3600,
	}).Error)
}

func TestCatalogFoundation_UpgradeBackfillAndIdempotent(t *testing.T) {
	db := openCatalogFoundationTestDB(t)
	migrateHeadFixture(t, db)

	// Fixture representing current HEAD before B1.
	require.NoError(t, db.Create(&Option{
		Key:   PricingRuntimeRevisionOptionKey,
		Value: "42",
	}).Error)
	require.NoError(t, db.Create(&OfficialPricingSnapshot{
		SnapshotID:   "op_active_fixture",
		Status:       OfficialPricingSnapshotStatusSucceeded,
		Sources:      "openai",
		EntriesCount: 2,
	}).Error)
	require.NoError(t, db.Create(&OfficialModelPrice{
		SnapshotID:      "op_active_fixture",
		Provider:        "openai",
		ModelName:       "gpt-fixture",
		ModelRatio:      1,
		CompletionRatio: 2,
		Active:          true,
	}).Error)
	require.NoError(t, db.Create(&OfficialModelPrice{
		SnapshotID:      "op_active_fixture",
		Provider:        "gemini",
		ModelName:       "gemini-2.5-flash",
		ModelRatio:      0.15,
		CompletionRatio: 8,
		Active:          true,
	}).Error)
	require.NoError(t, db.Create(&OfficialModelPrice{
		SnapshotID:      "op_active_fixture",
		Provider:        "deepseek",
		ModelName:       "deepseek-v4-flash",
		ModelRatio:      0.1,
		CompletionRatio: 1,
		Active:          true,
	}).Error)
	require.NoError(t, db.Create(&ModelPricingOverride{
		ModelName:     "manual-fixture",
		PricingConfig: `{"mode":"per-token","ratio":1.5,"completion_ratio":2}`,
		Origin:        ModelPricingOverrideOriginAdmin,
	}).Error)

	require.NoError(t, EnsureCatalogFoundation())

	state, err := GetPricingRuntimeState()
	require.NoError(t, err)
	assert.Equal(t, "op_active_fixture", state.ActiveOfficialSnapshotID)
	assert.Equal(t, int64(42), state.Revision)

	var override ModelPricingOverride
	require.NoError(t, db.Where("model_name = ?", "manual-fixture").First(&override).Error)
	assert.Equal(t, int64(1), override.Version)
	assert.NotEmpty(t, override.ConfigHash)
	assert.Equal(t, "legacy_backfill", override.Actor)

	var aliases []CatalogModelAlias
	require.NoError(t, db.Where("snapshot_id = ?", "op_active_fixture").Find(&aliases).Error)
	require.NotEmpty(t, aliases)
	hasGeminiPattern := false
	hasDeepSeekExact := false
	hasSelfExact := false
	for _, alias := range aliases {
		if alias.NormalizedExpression == "gemini-2.5-flash-thinking-*" && alias.MatchKind == CatalogAliasMatchPattern {
			hasGeminiPattern = true
			assert.Equal(t, "gemini-2.5-flash", alias.CanonicalModelID)
		}
		if alias.NormalizedExpression == "deepseek-chat" && alias.CanonicalModelID == "deepseek-v4-flash" {
			hasDeepSeekExact = true
		}
		if alias.NormalizedExpression == "gpt-fixture" && alias.MatchKind == CatalogAliasMatchExact {
			hasSelfExact = true
		}
	}
	assert.True(t, hasGeminiPattern, "expected gemini thinking pattern alias")
	assert.True(t, hasDeepSeekExact, "expected deepseek compat alias")
	assert.True(t, hasSelfExact, "expected exact self-canonical alias")

	// Idempotent re-run must not duplicate sources/aliases or change revision floor.
	require.NoError(t, EnsureCatalogFoundation())
	states, err := ListCatalogSourceStates()
	require.NoError(t, err)
	assert.Len(t, states, len(DefaultCatalogSourceProviders))

	var aliasCount int64
	require.NoError(t, db.Model(&CatalogModelAlias{}).Where("snapshot_id = ?", "op_active_fixture").Count(&aliasCount).Error)
	assert.Equal(t, int64(len(aliases)), aliasCount)

	state2, err := GetPricingRuntimeState()
	require.NoError(t, err)
	assert.Equal(t, state.Revision, state2.Revision)
	assert.Equal(t, state.ActiveOfficialSnapshotID, state2.ActiveOfficialSnapshotID)
}

func TestCatalogFoundation_ConcurrentRevisionIncrements(t *testing.T) {
	db := openCatalogFoundationTestDB(t)
	migrateHeadFixture(t, db)
	require.NoError(t, EnsureCatalogFoundation())

	const workers = 16
	const perWorker = 10
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range perWorker {
				err := withSQLiteLockRetry(func() error {
					return db.Transaction(func(tx *gorm.DB) error {
						_, bumpErr := BumpPricingRuntimeRevisionTx(tx)
						return bumpErr
					})
				})
				if err != nil {
					errCh <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}

	revision, err := GetPricingRuntimeRevision()
	require.NoError(t, err)
	assert.Equal(t, int64(workers*perWorker), revision)

	// CAS success then failure path.
	var next int64
	var ok bool
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		var casErr error
		next, ok, casErr = CompareAndSwapPricingRuntimeRevisionTx(tx, revision, "op_cas")
		return casErr
	}))
	assert.True(t, ok)
	assert.Equal(t, revision+1, next)

	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		var casErr error
		_, ok, casErr = CompareAndSwapPricingRuntimeRevisionTx(tx, revision, "op_stale")
		return casErr
	}))
	assert.False(t, ok)

	state, err := GetPricingRuntimeState()
	require.NoError(t, err)
	assert.Equal(t, "op_cas", state.ActiveOfficialSnapshotID)
	assert.Equal(t, revision+1, state.Revision)
}

func TestCatalogFoundation_RevisionNotWallClock(t *testing.T) {
	db := openCatalogFoundationTestDB(t)
	migrateHeadFixture(t, db)
	require.NoError(t, EnsureCatalogFoundation())

	var first, second int64
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		var err error
		first, err = BumpPricingRuntimeRevisionTx(tx)
		return err
	}))
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		var err error
		second, err = BumpPricingRuntimeRevisionTx(tx)
		return err
	}))
	assert.Equal(t, first+1, second)
	// Wall-clock UnixNano is ~1e18; atomic increments from zero stay small.
	assert.Less(t, second, int64(1_000_000))
}

func TestCatalogFoundation_IsolatedDBWithoutMigrationFailsClosed(t *testing.T) {
	// Isolated DB with only pre-B tables must fail closed on revision access.
	// Do not swallow missing-table errors or fall back to legacy Option revision.
	dsn := fmt.Sprintf("file:catalog_foundation_missing_%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)

	oldDB := DB
	oldLogDB := LOG_DB
	DB = db
	LOG_DB = db
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	t.Cleanup(func() {
		DB = oldDB
		LOG_DB = oldLogDB
		_ = sqlDB.Close()
	})

	require.NoError(t, db.AutoMigrate(
		&Option{},
		&OfficialPricingSnapshot{},
		&OfficialModelPrice{},
		&ModelPricingOverride{},
	))

	_, err = GetPricingRuntimeRevision()
	require.Error(t, err)
	assert.Contains(t, strings.ToLower(err.Error()), "no such table")

	// Production-consistent additive migration repairs the isolated DB.
	require.NoError(t, EnsureCatalogFoundation())
	rev, err := GetPricingRuntimeRevision()
	require.NoError(t, err)
	assert.Equal(t, int64(0), rev)

	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		_, bumpErr := BumpPricingRuntimeRevisionTx(tx)
		return bumpErr
	}))
	rev, err = GetPricingRuntimeRevision()
	require.NoError(t, err)
	assert.Equal(t, int64(1), rev)
}
