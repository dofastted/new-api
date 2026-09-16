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
	previousLoadedRevision := loadedPricingRuntimeRevision.Load()
	previousCompatibilityReady := pricingRuntimeCompatibilityReady.Load()
	loadedPricingRuntimeRevision.Store(0)
	pricingRuntimeCompatibilityReady.Store(false)
	pricingruntime.Global.ClearForTest()
	t.Cleanup(func() {
		DB = oldDB
		LOG_DB = oldLogDB
		pricingruntime.Global.RestoreForTest(prevStore)
		loadedPricingRuntimeRevision.Store(previousLoadedRevision)
		pricingRuntimeCompatibilityReady.Store(previousCompatibilityReady)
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
	localConfig, err := NormalizeCompleteModelPricingConfig(ModelPricingConfig{
		Mode:  ModelPricingModePerToken,
		Ratio: floatPtr(9),
	})
	require.NoError(t, err)
	require.NoError(t, UpsertModelPricingOverrideTx(DB, "gpt-shadow", localConfig, ModelPricingOverrideOriginAdmin))

	gen, err := BuildShadowPricingGenerationExact(3, "op_shadow")
	require.NoError(t, err)
	require.NotNil(t, gen)
	price, ok := gen.Prices["gpt-shadow"]
	require.True(t, ok)
	assert.Equal(t, pricingruntime.AuthorityLocal, price.Authority)
	assert.Equal(t, int64(3), gen.Revision)
	assert.False(t, gen.Shadow)
	assert.NotEmpty(t, price.OfficialConfigHash, "local decision retains official evidence")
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
	require.Len(t, prepared.ExactAliases, 1)
	assert.NotContains(t, prepared.ExactAliases, "gpt-exact", "official price rows must not synthesize self aliases")

	// Publish-only recovery path for C2.
	pricingruntime.Global.ClearForTest()
	require.NoError(t, PublishOnlyShadowPricingGeneration(prepared))
	assert.Equal(t, int64(11), pricingruntime.Global.LoadedRevision())
	loaded := pricingruntime.Global.Load()
	require.NotNil(t, loaded)
	assert.Equal(t, "op_exact", loaded.OfficialSnapshotID)
	assert.Equal(t, pricingruntime.AuthorityOfficial, loaded.Prices["gpt-exact"].Authority)
}

func TestRefreshPricingRuntime_PublishesAuthoritativeGeneration(t *testing.T) {
	setupPricingShadowTestDB(t)
	require.NoError(t, RefreshPricingRuntime())
	rev, err := GetPricingRuntimeRevision()
	require.NoError(t, err)
	assert.Equal(t, rev, loadedPricingRuntimeRevision.Load())
	assert.Equal(t, rev, pricingruntime.Global.LoadedRevision())
}

func TestPricingGenerationExact_DoesNotFallbackToActiveRows(t *testing.T) {
	setupPricingShadowTestDB(t)
	require.NoError(t, DB.Create(&OfficialModelPrice{
		SnapshotID:      "legacy-active",
		Provider:        "openai",
		ModelName:       "must-not-leak",
		ModelRatio:      1,
		CompletionRatio: 2,
		Active:          true,
	}).Error)

	gen, err := BuildShadowPricingGenerationExact(8, "missing-exact-snapshot")
	require.Error(t, err)
	assert.Nil(t, gen)
	assert.Nil(t, pricingruntime.Global.Load())
}

func TestPricingGeneration_PreservesStaleRetiredOfficialEvidence(t *testing.T) {
	setupPricingShadowTestDB(t)
	require.NoError(t, DB.Create(&OfficialModelPrice{
		SnapshotID:      "op_lifecycle",
		Provider:        "openai",
		ModelName:       "gpt-retired-priced",
		SourceURL:       "https://example.test/pricing",
		ContentHash:     "official-content-hash",
		ModelRatio:      4,
		CompletionRatio: 2,
		Stale:           true,
		Lifecycle:       OfficialPriceLifecycleRetired,
		LastConfirmedAt: 1234,
	}).Error)

	gen, err := BuildShadowPricingGenerationExact(9, "op_lifecycle")
	require.NoError(t, err)
	price := gen.Resolve("gpt-retired-priced")
	assert.Equal(t, pricingruntime.AuthorityOfficial, price.Authority)
	assert.True(t, price.OfficialStale)
	assert.True(t, price.OfficialRetired)
	assert.Equal(t, OfficialPriceLifecycleRetired, price.OfficialLifecycle)
	assert.Equal(t, int64(1234), price.OfficialLastConfirmedAt)
	assert.Equal(t, "official-content-hash", price.OfficialContentHash)
}

func TestPricingGeneration_UsesOnlyPersistedCatalogAliases(t *testing.T) {
	setupPricingShadowTestDB(t)
	require.NoError(t, DB.Create(&OfficialModelPrice{
		SnapshotID:      "op_no_legacy_alias",
		Provider:        "gemini",
		ModelName:       "gemini-2.5-flash",
		ModelRatio:      1,
		CompletionRatio: 2,
	}).Error)
	require.NoError(t, DB.Create(&Option{Key: "ModelRatio", Value: `{"legacy-option-only":99}`}).Error)

	gen, err := BuildShadowPricingGenerationExact(10, "op_no_legacy_alias")
	require.NoError(t, err)
	assert.Equal(t, pricingruntime.AuthorityUnpriced, gen.Resolve("gemini-2.5-flash-thinking-8192").Authority)
	assert.Equal(t, pricingruntime.AuthorityUnpriced, gen.Resolve("legacy-option-only").Authority)
}

func TestShadowPricingGeneration_UndeclaredCaseDistinctPricesRemainDistinct(t *testing.T) {
	upperLocalConfig := ModelPricingConfig{Mode: ModelPricingModePerToken, Ratio: floatPtr(3)}
	upperLocalPayload, err := common.Marshal(upperLocalConfig)
	require.NoError(t, err)
	lowerLocalConfig := ModelPricingConfig{Mode: ModelPricingModePerToken, Ratio: floatPtr(4)}
	lowerLocalPayload, err := common.Marshal(lowerLocalConfig)
	require.NoError(t, err)

	tests := []struct {
		name              string
		officialRows      []OfficialModelPrice
		overrides         []ModelPricingOverride
		expectedAuthority pricingruntime.Authority
	}{
		{
			name: "official",
			officialRows: []OfficialModelPrice{
				{SnapshotID: "op_case_distinct", Provider: "upper", ModelName: "Case-Price", ModelRatio: 1, CompletionRatio: 2},
				{SnapshotID: "op_case_distinct", Provider: "lower", ModelName: "case-price", ModelRatio: 2, CompletionRatio: 2},
			},
			expectedAuthority: pricingruntime.AuthorityOfficial,
		},
		{
			name: "local",
			overrides: []ModelPricingOverride{
				{ModelName: "Case-Price", PricingConfig: string(upperLocalPayload), Origin: ModelPricingOverrideOriginAdmin},
				{ModelName: "case-price", PricingConfig: string(lowerLocalPayload), Origin: ModelPricingOverrideOriginAdmin},
			},
			expectedAuthority: pricingruntime.AuthorityLocal,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gen, err := buildShadowPricingGenerationFromInputs(1, "op_case_distinct", tt.officialRows, nil, tt.overrides, nil)
			require.NoError(t, err)
			require.Len(t, gen.Prices, 2)
			assert.Empty(t, gen.ExactAliases, "price rows must not synthesize normalized self aliases")

			upper := gen.Resolve("Case-Price")
			lower := gen.Resolve("case-price")
			assert.Equal(t, "Case-Price", upper.CanonicalModelID)
			assert.Equal(t, "case-price", lower.CanonicalModelID)
			assert.Equal(t, tt.expectedAuthority, upper.Authority)
			assert.Equal(t, tt.expectedAuthority, lower.Authority)
			assert.NotEqual(t, upper.ConfigHash, lower.ConfigHash)

			unpriced := gen.Resolve("CASE-PRICE")
			assert.Equal(t, "CASE-PRICE", unpriced.CanonicalModelID)
			assert.Equal(t, pricingruntime.AuthorityUnpriced, unpriced.Authority)
		})
	}
}

func TestShadowPricingGeneration_ExplicitLowercaseExactAliasResolvesAnyCasing(t *testing.T) {
	aliases := []CatalogModelAlias{{
		SnapshotID: "op_case_alias", NormalizedExpression: "case-price",
		MatchKind: CatalogAliasMatchExact, CanonicalModelID: "Case-Price", Precedence: 20,
	}}
	rows := []OfficialModelPrice{{
		SnapshotID: "op_case_alias", Provider: "declared", ModelName: "Case-Price",
		ModelRatio: 1, CompletionRatio: 2,
	}}

	gen, err := buildShadowPricingGenerationFromInputs(1, "op_case_alias", rows, aliases, nil, nil)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"case-price": "Case-Price"}, gen.ExactAliases)

	for _, input := range []string{"case-price", "Case-Price", "CASE-PRICE", "cAsE-pRiCe"} {
		assert.Equal(t, "Case-Price", gen.ResolveCanonicalModelID(input))
		resolved := gen.Resolve(input)
		assert.Equal(t, "Case-Price", resolved.CanonicalModelID)
		assert.Equal(t, pricingruntime.AuthorityOfficial, resolved.Authority)
	}
}

func TestShadowPricingGeneration_RejectsOverlappingEqualPrecedencePatterns(t *testing.T) {
	setupPricingShadowTestDB(t)
	rows := []OfficialModelPrice{
		{SnapshotID: "op_overlap", Provider: "one", ModelName: "foo-family", ModelRatio: 1, CompletionRatio: 2},
		{SnapshotID: "op_overlap", Provider: "two", ModelName: "bar-family", ModelRatio: 1, CompletionRatio: 2},
	}
	aliases := []CatalogModelAlias{
		{SnapshotID: "op_overlap", NormalizedExpression: "foo-*", MatchKind: CatalogAliasMatchPattern, CanonicalModelID: "foo-family", Precedence: 10},
		{SnapshotID: "op_overlap", NormalizedExpression: "*-bar", MatchKind: CatalogAliasMatchPattern, CanonicalModelID: "bar-family", Precedence: 10},
	}
	gen, err := buildShadowPricingGenerationFromInputs(1, "op_overlap", rows, aliases, nil, nil)
	require.Error(t, err)
	assert.Nil(t, gen)
	assert.ErrorContains(t, err, "overlap")

	aliases[1].CanonicalModelID = "foo-family"
	gen, err = buildShadowPricingGenerationFromInputs(1, "op_overlap", rows[:1], aliases, nil, nil)
	require.NoError(t, err)
	require.NotNil(t, gen)
}

func TestShadowPricingGeneration_OfficialAliasVariantsCollapseOnlyWhenEqual(t *testing.T) {
	aliases := []CatalogModelAlias{{
		SnapshotID: "op_variant", NormalizedExpression: "claude-3-5-haiku-20241022",
		MatchKind: CatalogAliasMatchExact, CanonicalModelID: "claude-3-5-haiku", Precedence: 20,
	}}
	canonical := OfficialModelPrice{
		SnapshotID: "op_variant", Provider: "canonical-provider", ModelName: "claude-3-5-haiku",
		ModelRatio: 1, CompletionRatio: 2, Lifecycle: OfficialPriceLifecycleFresh,
		ContentHash: "canonical-evidence",
	}
	variant := canonical
	variant.Provider = "variant-provider"
	variant.ModelName = "claude-3-5-haiku-20241022"
	variant.ContentHash = "variant-evidence"

	gen, err := buildShadowPricingGenerationFromInputs(1, "op_variant", []OfficialModelPrice{variant, canonical}, aliases, nil, nil)
	require.NoError(t, err)
	require.Len(t, gen.Prices, 1)
	price := gen.Prices["claude-3-5-haiku"]
	assert.Equal(t, "canonical-provider", price.Provider, "canonical-name row wins deterministic evidence selection")
	assert.Equal(t, "canonical-evidence", price.OfficialContentHash)
	assert.Equal(t, "claude-3-5-haiku", gen.ResolveCanonicalModelID("claude-3-5-haiku-20241022"))
	assert.Equal(t, "claude-3-5-haiku", gen.ExactAliases["claude-3-5-haiku-20241022"], "declared catalog exact alias remains authoritative")
	assert.NotContains(t, gen.ExactAliases, "claude-3-5-haiku", "official canonical prices must not synthesize self aliases")

	variant.ModelRatio = 3
	gen, err = buildShadowPricingGenerationFromInputs(1, "op_variant", []OfficialModelPrice{canonical, variant}, aliases, nil, nil)
	require.Error(t, err)
	assert.Nil(t, gen)
	assert.ErrorContains(t, err, "unequal complete pricing")
}

func TestShadowPricingGeneration_LocalAliasVariantsCollapseOnlyWhenEqual(t *testing.T) {
	tests := []struct {
		name         string
		matchKind    string
		expression   string
		resolveInput string
	}{
		{name: "exact", matchKind: CatalogAliasMatchExact, expression: "official-variant", resolveInput: "official-variant"},
		{name: "pattern", matchKind: CatalogAliasMatchPattern, expression: "official-*", resolveInput: "official-concrete"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			aliases := []CatalogModelAlias{{
				SnapshotID: "op_local_alias", NormalizedExpression: tt.expression,
				MatchKind: tt.matchKind, CanonicalModelID: "official-family", Precedence: 10,
			}}
			legacyCfg := ModelPricingConfig{Mode: ModelPricingModePerToken, Ratio: floatPtr(4)}
			legacyHash, err := ModelPricingConfigHash(legacyCfg)
			require.NoError(t, err)
			payload, err := common.Marshal(legacyCfg)
			require.NoError(t, err)
			canonical := ModelPricingOverride{
				ModelName: "official-family", PricingConfig: string(payload), ConfigHash: legacyHash,
				Origin: ModelPricingOverrideOriginAdmin, ReviewedOfficialHash: "canonical-reviewed-hash",
			}
			variant := ModelPricingOverride{
				ModelName: "official-variant", PricingConfig: string(payload), ConfigHash: legacyHash,
				Origin: ModelPricingOverrideOriginLegacyOption, ReviewedOfficialHash: "variant-reviewed-hash",
			}

			gen, err := buildShadowPricingGenerationFromInputs(1, "op_local_alias", nil, aliases, []ModelPricingOverride{variant, canonical}, nil)
			require.NoError(t, err)
			require.Len(t, gen.Prices, 1)
			price := gen.Prices["official-family"]
			assert.Equal(t, pricingruntime.AuthorityLocal, price.Authority)
			assert.Equal(t, ModelPricingOverrideOriginAdmin, price.LocalOrigin, "canonical-name row wins deterministic local evidence selection")
			assert.Equal(t, "canonical-reviewed-hash", price.ReviewedOfficialHash)
			assert.Equal(t, "official-family", gen.ResolveCanonicalModelID(tt.resolveInput))
			assert.Equal(t, price, gen.Resolve(tt.resolveInput), "aliases must resolve the one canonical local price")
			assert.NotContains(t, gen.ExactAliases, "official-family", "local canonical prices must not synthesize self aliases")
			complete, valid, err := ParseModelPricingConfig(price.ConfigJSON)
			require.NoError(t, err)
			require.True(t, valid)
			require.NoError(t, ValidateCompleteModelPricingConfig(complete))
			assert.Equal(t, ModelPricingConfigSchemaV1, complete.SchemaVersion)

			unequalCfg := ModelPricingConfig{Mode: ModelPricingModePerToken, Ratio: floatPtr(5)}
			unequalPayload, err := common.Marshal(unequalCfg)
			require.NoError(t, err)
			variant.PricingConfig = string(unequalPayload)
			variant.ConfigHash, err = ModelPricingConfigHash(unequalCfg)
			require.NoError(t, err)
			gen, err = buildShadowPricingGenerationFromInputs(1, "op_local_alias", nil, aliases, []ModelPricingOverride{canonical, variant}, nil)
			require.Error(t, err)
			assert.Nil(t, gen)
			assert.ErrorContains(t, err, "unequal complete pricing")
			assert.ErrorContains(t, err, "official-family")
		})
	}
}

func TestRefreshPricingRuntimePublishesOfficialGeneration(t *testing.T) {
	setupPricingShadowTestDB(t)
	require.NoError(t, DB.Create(&OfficialModelPrice{
		SnapshotID: "op_refresh_retry", Provider: "openai", ModelName: "gpt-refresh-retry",
		ModelRatio: 1, CompletionRatio: 2,
	}).Error)
	require.NoError(t, DB.Model(&PricingRuntimeState{}).
		Where("id = ?", PricingRuntimeStateSingletonID).
		Updates(map[string]any{"active_official_snapshot_id": "op_refresh_retry", "revision": int64(5)}).Error)

	require.NoError(t, RefreshPricingRuntime())
	assert.Equal(t, int64(5), pricingruntime.Global.LoadedRevision())
	assert.Equal(t, int64(5), loadedPricingRuntimeRevision.Load())
	assert.True(t, pricingRuntimeCompatibilityReady.Load())
	loaded := pricingruntime.Global.Load()
	require.NotNil(t, loaded)
	_, found := loaded.Prices["gpt-refresh-retry"]
	assert.True(t, found)
}

func TestReloadPricingRuntimeIfRevisionChanged_PublishesEmptyRevisionZero(t *testing.T) {
	setupPricingShadowTestDB(t)
	pricingruntime.Global.ClearForTest()
	loadedPricingRuntimeRevision.Store(0)

	require.NoError(t, ReloadPricingRuntimeIfRevisionChanged())
	loaded := pricingruntime.Global.Load()
	require.NotNil(t, loaded)
	assert.Equal(t, int64(0), loaded.Revision)
	assert.NotEmpty(t, loaded.BuiltFromInputsHash)
}

// floatPtr is defined in model_pricing_config.go for package-wide use.
