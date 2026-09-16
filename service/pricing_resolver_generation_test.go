package service

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/pricingruntime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func resolverTestConfig(t *testing.T, ratio float64) (string, string) {
	t.Helper()
	cfg, err := model.NormalizeCompleteModelPricingConfig(model.ModelPricingConfig{
		Mode:  model.ModelPricingModePerToken,
		Ratio: pricingFloat(ratio),
	})
	require.NoError(t, err)
	payload, err := common.Marshal(cfg)
	require.NoError(t, err)
	hash, err := model.ModelPricingConfigHash(cfg)
	require.NoError(t, err)
	return string(payload), hash
}

func TestPricingResolverProjectsPublishedGenerationAndUnpricedCoreRows(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	require.NoError(t, model.DB.Create(&model.Model{ModelName: "registry-unpriced", Status: 1}).Error)
	require.NoError(t, model.DB.Create(&model.Channel{Id: 9301, Name: "resolver-ability", Type: 1, Status: 1}).Error)
	require.NoError(t, model.DB.Create(&model.Ability{
		Group: "default", Model: "ability-unpriced", ChannelId: 9301, Enabled: true,
	}).Error)

	localJSON, localHash := resolverTestConfig(t, 9)
	officialJSON, officialHash := resolverTestConfig(t, 2)
	gen := &pricingruntime.PricingGeneration{
		Revision:            44,
		OfficialSnapshotID:  "op_resolver_identity",
		BuiltFromInputsHash: "resolver-inputs-44",
		ExactAliases: map[string]string{
			"priced":      "priced",
			"alias-local": "priced",
		},
		PatternAliases: []pricingruntime.AliasBinding{
			{Expression: "priced-*", MatchKind: pricingruntime.MatchPattern, CanonicalModelID: "priced", Precedence: 10},
		},
		Prices: map[string]pricingruntime.ResolvedPrice{
			"priced": {
				CanonicalModelID:   "priced",
				Authority:          pricingruntime.AuthorityLocal,
				ConfigJSON:         localJSON,
				ConfigHash:         localHash,
				LocalOrigin:        model.ModelPricingOverrideOriginAdmin,
				OfficialConfigJSON: officialJSON,
				OfficialConfigHash: officialHash,
				OfficialLifecycle:  model.OfficialPriceLifecycleFresh,
			},
		},
		ModifierPolicies: map[string]pricingruntime.ModifierPolicy{},
	}
	require.NoError(t, pricingruntime.Global.Publish(gen))

	// These legacy/local/official DB rows are deliberately contradictory. The
	// resolver may query only registry/ability visibility, never these authorities.
	require.NoError(t, model.DB.Create(&model.OfficialModelPrice{
		SnapshotID: "other", ModelName: "priced", ModelRatio: 77, CompletionRatio: 2, Active: true,
	}).Error)
	legacyConfig, err := model.NormalizeCompleteModelPricingConfig(model.ModelPricingConfig{
		Mode: model.ModelPricingModePerToken, Ratio: pricingFloat(88),
	})
	require.NoError(t, err)
	require.NoError(t, model.UpsertModelPricingOverrideTx(model.DB, "priced", legacyConfig, model.ModelPricingOverrideOriginLegacyOption))
	require.NoError(t, model.DB.Create(&model.Option{Key: "ModelRatio", Value: `{"legacy-only":99}`}).Error)

	resolver, err := BuildPricingResolver(PricingResolveOptions{IncludeOrphans: true})
	require.NoError(t, err)
	assert.Equal(t, int64(44), resolver.Revision())
	assert.Equal(t, "resolver-inputs-44", resolver.InputsHash())
	assert.Equal(t, "op_resolver_identity", resolver.OfficialSnapshotID())

	priced, ok := resolver.Resolve("alias-local")
	require.True(t, ok)
	assert.Equal(t, model.AuthorityLevelManual, priced.Authority)
	assert.Equal(t, "priced", priced.AuthorityModelName)
	require.NotNil(t, priced.EffectiveConfig.Ratio)
	assert.Equal(t, 9.0, *priced.EffectiveConfig.Ratio)
	require.NotNil(t, priced.OfficialConfig)
	assert.Equal(t, 2.0, *priced.OfficialConfig.Ratio)

	pattern, ok := resolver.Resolve("priced-versioned")
	require.True(t, ok)
	assert.Equal(t, "priced", pattern.AuthorityModelName)
	assert.Equal(t, model.AuthorityLevelManual, pattern.Authority)

	for _, name := range []string{"registry-unpriced", "ability-unpriced"} {
		view, found := resolver.Resolve(name)
		require.True(t, found)
		assert.Equal(t, authorityLevelUnpriced, view.Authority)
		assert.Equal(t, name, view.AuthorityModelName)
	}
	_, legacyFound := resolver.Resolve("legacy-only")
	assert.False(t, legacyFound, "legacy options cannot enter the published projection")

	// Returned configs are caller-owned clones and cannot mutate the resolver.
	*priced.EffectiveConfig.Ratio = 123
	again, ok := resolver.Resolve("alias-local")
	require.True(t, ok)
	assert.Equal(t, 9.0, *again.EffectiveConfig.Ratio)
}

func TestPricingResolverPreservesRetiredVisibilityAndOrphanOptions(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	require.NoError(t, model.DB.Create(&model.Model{ModelName: "retired-model", Status: 0}).Error)

	retiredJSON, retiredHash := resolverTestConfig(t, 5)
	orphanJSON, orphanHash := resolverTestConfig(t, 7)
	gen := &pricingruntime.PricingGeneration{
		Revision:            45,
		OfficialSnapshotID:  "op_retired_visibility",
		BuiltFromInputsHash: "resolver-inputs-45",
		ExactAliases: map[string]string{
			"retired-model": "retired-model",
			"local-orphan":  "local-orphan",
		},
		PatternAliases: []pricingruntime.AliasBinding{},
		Prices: map[string]pricingruntime.ResolvedPrice{
			"retired-model": {
				CanonicalModelID:        "retired-model",
				Authority:               pricingruntime.AuthorityOfficial,
				ConfigJSON:              retiredJSON,
				ConfigHash:              retiredHash,
				OfficialConfigJSON:      retiredJSON,
				OfficialConfigHash:      retiredHash,
				OfficialStale:           true,
				OfficialRetired:         true,
				OfficialLifecycle:       model.OfficialPriceLifecycleRetired,
				OfficialLastConfirmedAt: 55,
			},
			"local-orphan": {
				CanonicalModelID: "local-orphan",
				Authority:        pricingruntime.AuthorityLocal,
				ConfigJSON:       orphanJSON,
				ConfigHash:       orphanHash,
				LocalOrigin:      model.ModelPricingOverrideOriginAdmin,
			},
		},
		ModifierPolicies: map[string]pricingruntime.ModifierPolicy{},
	}
	require.NoError(t, pricingruntime.Global.Publish(gen))

	defaultResolver, err := BuildPricingResolver(PricingResolveOptions{})
	require.NoError(t, err)
	_, retiredVisible := defaultResolver.Resolve("retired-model")
	assert.False(t, retiredVisible)
	_, orphanVisible := defaultResolver.Resolve("local-orphan")
	assert.False(t, orphanVisible)

	auditResolver, err := BuildPricingResolver(PricingResolveOptions{IncludeRetired: true, IncludeOrphans: true})
	require.NoError(t, err)
	retired, retiredVisible := auditResolver.Resolve("retired-model")
	require.True(t, retiredVisible)
	assert.True(t, retired.OfficialStale)
	assert.True(t, retired.OfficialRetired)
	assert.Equal(t, model.OfficialPriceLifecycleRetired, retired.OfficialLifecycle)
	_, orphanVisible = auditResolver.Resolve("local-orphan")
	assert.True(t, orphanVisible)

	// Routability is dynamic: no generation publication or revision change needed.
	require.NoError(t, model.DB.Create(&model.Channel{Id: 9302, Name: "retired-route", Type: 1, Status: 1}).Error)
	require.NoError(t, model.DB.Create(&model.Ability{
		Group: "default", Model: "retired-model", ChannelId: 9302, Enabled: true,
	}).Error)
	routableResolver, err := BuildPricingResolver(PricingResolveOptions{})
	require.NoError(t, err)
	_, retiredVisible = routableResolver.Resolve("retired-model")
	assert.True(t, retiredVisible)
	assert.Equal(t, int64(45), routableResolver.Revision())
}
