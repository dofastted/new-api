package model

import (
	"fmt"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/pricingruntime"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupPricingShadowTestDB(t *testing.T) {
	t.Helper()
	dsn := fmt.Sprintf("file:pricing_shadow_%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)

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
		&OfficialPricingSnapshot{},
		&OfficialModelPrice{},
		&ModelPricingOverride{},
	))
	require.NoError(t, EnsureCatalogFoundation())
}

func TestShadowPricingGeneration_LocalBeatsOfficial(t *testing.T) {
	setupPricingShadowTestDB(t)

	require.NoError(t, DB.Create(&OfficialModelPrice{
		SnapshotID:      "op_shadow",
		Provider:        "openai",
		ModelName:       "gpt-shadow",
		ModelRatio:      1,
		CompletionRatio: 2,
		Active:          true,
	}).Error)
	require.NoError(t, DB.Model(&PricingRuntimeState{}).Where("id = ?", PricingRuntimeStateSingletonID).Updates(map[string]any{
		"active_official_snapshot_id": "op_shadow",
		"revision":                    3,
	}).Error)
	require.NoError(t, UpsertModelPricingOverrideTx(DB, "gpt-shadow", ModelPricingConfig{
		Mode:  ModelPricingModePerToken,
		Ratio: floatPtr(9),
	}, ModelPricingOverrideOriginAdmin))

	gen, err := BuildShadowPricingGenerationExact(3, "op_shadow")
	require.NoError(t, err)
	require.NotNil(t, gen)
	price, ok := gen.Prices["gpt-shadow"]
	require.True(t, ok)
	assert.Equal(t, pricingruntime.AuthorityLocal, price.Authority)
	assert.Equal(t, int64(3), gen.Revision)
	assert.True(t, gen.Shadow)
}

func TestShadowPricingGeneration_PublishFailureKeepsLoadedRevision(t *testing.T) {
	setupPricingShadowTestDB(t)
	require.NoError(t, DB.Create(&OfficialModelPrice{
		SnapshotID:      "op_shadow2",
		Provider:        "openai",
		ModelName:       "gpt-a",
		ModelRatio:      1,
		CompletionRatio: 1,
		Active:          true,
	}).Error)
	require.NoError(t, DB.Model(&PricingRuntimeState{}).Where("id = ?", PricingRuntimeStateSingletonID).Updates(map[string]any{
		"active_official_snapshot_id": "op_shadow2",
		"revision":                    7,
	}).Error)

	gen, err := RebuildAndPublishShadowPricingGeneration()
	require.NoError(t, err)
	require.Equal(t, int64(7), pricingruntime.Global.LoadedRevision())
	require.Equal(t, gen.Revision, pricingruntime.Global.LoadedRevision())

	// Injected incomplete generation must not advance loaded revision.
	err = PublishShadowPricingGeneration(&pricingruntime.PricingGeneration{Revision: 99})
	require.Error(t, err)
	assert.Equal(t, int64(7), pricingruntime.Global.LoadedRevision())
}

func TestShadowPricingGeneration_ExactRebuildAndPublishOnly(t *testing.T) {
	setupPricingShadowTestDB(t)
	require.NoError(t, DB.Create(&OfficialModelPrice{
		SnapshotID:      "op_exact",
		Provider:        "openai",
		ModelName:       "gpt-exact",
		ModelRatio:      2,
		CompletionRatio: 3,
		Active:          true,
	}).Error)
	require.NoError(t, DB.Create(&CatalogModelAlias{
		SnapshotID:           "op_exact",
		NormalizedExpression: "gpt-exact-alias",
		MatchKind:            CatalogAliasMatchExact,
		CanonicalModelID:     "gpt-exact",
		Source:               CatalogAliasSourceOfficial,
		Precedence:           10,
	}).Error)

	prepared, err := BuildShadowPricingGenerationExact(11, "op_exact")
	require.NoError(t, err)
	require.Equal(t, "gpt-exact", prepared.ExactAliases["gpt-exact-alias"])

	// Publish-only recovery path for C2.
	pricingruntime.Global.ClearForTest()
	require.NoError(t, PublishOnlyShadowPricingGeneration(prepared))
	assert.Equal(t, int64(11), pricingruntime.Global.LoadedRevision())
	loaded := pricingruntime.Global.Load()
	require.NotNil(t, loaded)
	assert.Equal(t, "op_exact", loaded.OfficialSnapshotID)
	assert.Equal(t, pricingruntime.AuthorityOfficial, loaded.Prices["gpt-exact"].Authority)
}

func TestRefreshPricingRuntime_DoesNotRequireShadowForBilling(t *testing.T) {
	setupPricingShadowTestDB(t)
	// Even if shadow publish fails validation path is skipped, legacy refresh still works.
	require.NoError(t, RefreshPricingRuntime())
	// Billing still uses loaded revision from option/state path, not shadow failure.
	rev, err := GetPricingRuntimeRevision()
	require.NoError(t, err)
	assert.Equal(t, rev, loadedPricingRuntimeRevision.Load())
}

// floatPtr is defined in model_pricing_config.go for package-wide use.
