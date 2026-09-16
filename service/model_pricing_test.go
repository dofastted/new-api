package service

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/pricingruntime"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func pricingFloat(value float64) *float64 {
	return &value
}

func completePricingConfigForTest(t *testing.T, cfg model.ModelPricingConfig) model.ModelPricingConfig {
	t.Helper()
	complete, err := model.NormalizeCompleteModelPricingConfig(cfg)
	require.NoError(t, err)
	return complete
}

func replacePublishedOfficialPricingForTest(
	t *testing.T,
	snapshotID string,
	sources string,
	rows []model.OfficialModelPrice,
	aliases ...model.CatalogModelAlias,
) error {
	t.Helper()
	if err := model.ReplaceActiveOfficialPricing(snapshotID, sources, rows); err != nil {
		return err
	}
	for i := range aliases {
		aliases[i].SnapshotID = snapshotID
	}
	if len(aliases) > 0 {
		if err := model.DB.Create(&aliases).Error; err != nil {
			return err
		}
	}
	if err := model.DB.Model(&model.PricingRuntimeState{}).
		Where("id = ?", model.PricingRuntimeStateSingletonID).
		Update("active_official_snapshot_id", snapshotID).Error; err != nil {
		return err
	}
	return model.RefreshPricingRuntime()
}

func TestSaveModelPricingBatchReplacesManualSnapshotAndRestoreResolvesAuthority(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)

	officialCacheRatio := 0.2
	require.NoError(t, replacePublishedOfficialPricingForTest(t, "manual-snapshot-official", "test", []model.OfficialModelPrice{{
		Provider:        OfficialPricingProviderOpenAI,
		ModelName:       "gpt-manual-snapshot",
		ModelRatio:      1.25,
		CompletionRatio: 6,
		CacheRatio:      &officialCacheRatio,
	}}))

	_, err := SaveModelPricingBatch(context.Background(), ModelPricingBatchRequest{Upserts: []ModelPricingMutation{{
		ModelName: "gpt-manual-snapshot",
		Config: model.ModelPricingConfig{
			Mode:            model.ModelPricingModePerToken,
			Ratio:           pricingFloat(4),
			CompletionRatio: pricingFloat(8),
			CacheRatio:      pricingFloat(0.5),
		},
	}}})
	require.NoError(t, err)

	views, err := ListModelPricing(context.Background())
	require.NoError(t, err)
	require.Len(t, views, 1)
	assert.Equal(t, model.AuthorityLevelManual, views[0].Authority)
	require.NotNil(t, views[0].ManualConfig)
	require.NotNil(t, views[0].ManualConfig.CacheRatio)
	assert.Equal(t, 0.5, *views[0].ManualConfig.CacheRatio)

	_, err = SaveModelPricingBatch(context.Background(), ModelPricingBatchRequest{Upserts: []ModelPricingMutation{{
		ModelName: "gpt-manual-snapshot",
		Config: model.ModelPricingConfig{
			Mode:  model.ModelPricingModePerToken,
			Ratio: pricingFloat(7),
		},
	}}})
	require.NoError(t, err)

	views, err = ListModelPricing(context.Background())
	require.NoError(t, err)
	require.Len(t, views, 1)
	assert.Equal(t, model.AuthorityLevelManual, views[0].Authority)
	require.NotNil(t, views[0].ManualConfig)
	require.NotNil(t, views[0].ManualConfig.Ratio)
	assert.Equal(t, 7.0, *views[0].ManualConfig.Ratio)
	// E1 complete edit merges from current effective then materializes all
	// runtime-required fields (zeros explicit). Prior completion/cache survive.
	require.NotNil(t, views[0].ManualConfig.CompletionRatio)
	assert.Equal(t, 8.0, *views[0].ManualConfig.CompletionRatio)
	require.NotNil(t, views[0].ManualConfig.CacheRatio)
	assert.Equal(t, 0.5, *views[0].ManualConfig.CacheRatio)
	require.NotNil(t, views[0].ManualConfig.CreateCache5mRatio)
	require.NotNil(t, views[0].ManualConfig.CreateCache1hRatio)

	_, err = SaveModelPricingBatch(context.Background(), ModelPricingBatchRequest{Restore: []string{"gpt-manual-snapshot"}})
	require.NoError(t, err)

	views, err = ListModelPricing(context.Background())
	require.NoError(t, err)
	require.Len(t, views, 1)
	assert.Equal(t, model.AuthorityLevelOfficial, views[0].Authority)
	assert.Nil(t, views[0].ManualConfig)
	require.NotNil(t, views[0].OfficialConfig)
	require.NotNil(t, views[0].OfficialConfig.Ratio)
	assert.Equal(t, 1.25, *views[0].OfficialConfig.Ratio)
	require.NotNil(t, views[0].OfficialConfig.CacheRatio)
	assert.Equal(t, officialCacheRatio, *views[0].OfficialConfig.CacheRatio)
}

func TestSaveModelPricingBatchRestoreWithoutOfficialIsExplicitlyUnpriced(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	previousModelRatio := ratio_setting.ModelRatio2JSONString()
	t.Cleanup(func() {
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(previousModelRatio))
	})

	require.NoError(t, model.DB.Create(&model.Option{
		Key:   "ModelRatio",
		Value: `{"fallback-after-restore":3}`,
	}).Error)
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"fallback-after-restore":3}`))
	require.NoError(t, model.DB.Create([]model.Model{
		{ModelName: "fallback-after-restore", Status: 1},
		{ModelName: "unconfigured-after-restore", Status: 1},
	}).Error)
	_, err := SaveModelPricingBatch(context.Background(), ModelPricingBatchRequest{Upserts: []ModelPricingMutation{
		{
			ModelName: "fallback-after-restore",
			Config: model.ModelPricingConfig{
				Mode:  model.ModelPricingModePerToken,
				Ratio: pricingFloat(8),
			},
		},
		{
			ModelName: "unconfigured-after-restore",
			Config: model.ModelPricingConfig{
				Mode:  model.ModelPricingModePerToken,
				Ratio: pricingFloat(9),
			},
		},
	}})
	require.NoError(t, err)

	_, err = SaveModelPricingBatch(context.Background(), ModelPricingBatchRequest{Restore: []string{
		"fallback-after-restore",
		"unconfigured-after-restore",
	}})
	require.NoError(t, err)

	views, err := ListModelPricingWithOptions(context.Background(), PricingResolveOptions{IncludeOrphans: true})
	require.NoError(t, err)
	require.Len(t, views, 2)
	for _, view := range views {
		assert.Equal(t, authorityLevelUnpriced, view.Authority)
		assert.Nil(t, view.EffectiveConfig.Ratio, "legacy ratio maps must not become a pricing generation")
	}
}

func TestManualPricingSurvivesStaleOfficialRuntimeRefresh(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)

	require.NoError(t, replacePublishedOfficialPricingForTest(t, "official-before-manual", "test", []model.OfficialModelPrice{{
		Provider:        OfficialPricingProviderOpenAI,
		ModelName:       "gpt-refresh-manual",
		ModelRatio:      1,
		CompletionRatio: 2,
	}}))
	_, err := SaveModelPricingBatch(context.Background(), ModelPricingBatchRequest{Upserts: []ModelPricingMutation{{
		ModelName: "gpt-refresh-manual",
		Config: model.ModelPricingConfig{
			Mode:  model.ModelPricingModePerToken,
			Ratio: pricingFloat(7),
		},
	}}})
	require.NoError(t, err)

	require.NoError(t, replacePublishedOfficialPricingForTest(t, "official-after-manual", "test", []model.OfficialModelPrice{{
		Provider:        OfficialPricingProviderOpenAI,
		ModelName:       "gpt-refresh-manual",
		ModelRatio:      9,
		CompletionRatio: 2,
		Stale:           true,
	}}))
	require.NoError(t, RefreshModelPricingRuntime())

	views, err := ListModelPricing(context.Background())
	require.NoError(t, err)
	require.Len(t, views, 1)
	assert.Equal(t, model.AuthorityLevelManual, views[0].Authority)
	require.NotNil(t, views[0].EffectiveConfig.Ratio)
	assert.Equal(t, 7.0, *views[0].EffectiveConfig.Ratio)
}

func TestResetFallbackModelPricingPreservesManualOverride(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	previousModelRatio := ratio_setting.ModelRatio2JSONString()
	common.OptionMapRWMutex.Lock()
	previousOptionMap := common.OptionMap
	common.OptionMap = make(map[string]string)
	common.OptionMapRWMutex.Unlock()
	t.Cleanup(func() {
		common.OptionMapRWMutex.Lock()
		common.OptionMap = previousOptionMap
		common.OptionMapRWMutex.Unlock()
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(previousModelRatio))
	})

	_, err := SaveModelPricingBatch(context.Background(), ModelPricingBatchRequest{Upserts: []ModelPricingMutation{{
		ModelName: "gpt-reset-manual",
		Config: model.ModelPricingConfig{
			Mode:  model.ModelPricingModePerToken,
			Ratio: pricingFloat(6),
		},
	}}})
	require.NoError(t, err)
	require.NoError(t, ResetFallbackModelPricing())

	views, err := ListModelPricingWithOptions(context.Background(), PricingResolveOptions{IncludeOrphans: true})
	require.NoError(t, err)
	var manualView *ModelPricingView
	for i := range views {
		if views[i].ModelName == "gpt-reset-manual" {
			manualView = &views[i]
			break
		}
	}
	require.NotNil(t, manualView)
	assert.Equal(t, model.AuthorityLevelManual, manualView.Authority)
}

func TestReloadPricingRuntimeIfRevisionChangedLoadsManualOverride(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)

	require.NoError(t, replacePublishedOfficialPricingForTest(t, "revision-before", "test", []model.OfficialModelPrice{{
		Provider:        OfficialPricingProviderOpenAI,
		ModelName:       "gpt-revision-reload",
		ModelRatio:      1,
		CompletionRatio: 2,
	}}))
	require.NoError(t, model.RefreshPricingRuntime())

	before, err := ListModelPricing(context.Background())
	require.NoError(t, err)
	require.Len(t, before, 1)
	assert.Equal(t, model.AuthorityLevelOfficial, before[0].Authority)
	require.NotNil(t, before[0].EffectiveConfig.Ratio)
	assert.Equal(t, 1.0, *before[0].EffectiveConfig.Ratio)

	require.NoError(t, model.DB.Transaction(func(tx *gorm.DB) error {
		if err := model.UpsertModelPricingOverrideTx(tx, "gpt-revision-reload", completePricingConfigForTest(t, model.ModelPricingConfig{
			Mode:  model.ModelPricingModePerToken,
			Ratio: pricingFloat(5),
		}), model.ModelPricingOverrideOriginAdmin); err != nil {
			return err
		}
		_, err := model.BumpPricingRuntimeRevisionTx(tx)
		return err
	}))
	require.NoError(t, model.ReloadPricingRuntimeIfRevisionChanged())

	after, err := ListModelPricing(context.Background())
	require.NoError(t, err)
	require.Len(t, after, 1)
	assert.Equal(t, model.AuthorityLevelManual, after[0].Authority)
	require.NotNil(t, after[0].EffectiveConfig.Ratio)
	assert.Equal(t, 5.0, *after[0].EffectiveConfig.Ratio)
	assert.Equal(t, "gpt-revision-reload", after[0].ModelName)
}

func TestResetFallbackModelPricingResetsCompletedLegacyFallbackWithoutPersistingOptions(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)

	previousFallbackStates := []struct {
		value   string
		restore func(string) error
	}{
		{ratio_setting.ModelPrice2JSONString(), ratio_setting.UpdateModelPriceByJSONString},
		{ratio_setting.ModelRatio2JSONString(), ratio_setting.UpdateModelRatioByJSONString},
		{ratio_setting.CompletionRatio2JSONString(), ratio_setting.UpdateCompletionRatioByJSONString},
		{ratio_setting.CacheRatio2JSONString(), ratio_setting.UpdateCacheRatioByJSONString},
		{ratio_setting.CreateCacheRatio2JSONString(), ratio_setting.UpdateCreateCacheRatioByJSONString},
		{ratio_setting.ImageRatio2JSONString(), ratio_setting.UpdateImageRatioByJSONString},
		{ratio_setting.AudioRatio2JSONString(), ratio_setting.UpdateAudioRatioByJSONString},
		{ratio_setting.AudioCompletionRatio2JSONString(), ratio_setting.UpdateAudioCompletionRatioByJSONString},
	}
	t.Cleanup(func() {
		for _, state := range previousFallbackStates {
			require.NoError(t, state.restore(state.value))
		}
	})

	legacyOptions := []model.Option{
		{Key: "ModelPrice", Value: `{"legacy-reset-price":11}`},
		{Key: "ModelRatio", Value: `{"gpt-4":777,"legacy-reset-ratio":12}`},
		{Key: "CompletionRatio", Value: `{"legacy-reset-completion":13}`},
		{Key: "CacheRatio", Value: `{"legacy-reset-cache":14}`},
		{Key: "CreateCacheRatio", Value: `{"legacy-reset-create-cache":15}`},
		{Key: "ImageRatio", Value: `{"legacy-reset-image":16}`},
		{Key: "AudioRatio", Value: `{"legacy-reset-audio":17}`},
		{Key: "AudioCompletionRatio", Value: `{"legacy-reset-audio-completion":18}`},
	}
	require.NoError(t, model.DB.Create(&legacyOptions).Error)
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(legacyOptions[0].Value))
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(legacyOptions[1].Value))
	require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(legacyOptions[2].Value))
	require.NoError(t, ratio_setting.UpdateCacheRatioByJSONString(legacyOptions[3].Value))
	require.NoError(t, ratio_setting.UpdateCreateCacheRatioByJSONString(legacyOptions[4].Value))
	require.NoError(t, ratio_setting.UpdateImageRatioByJSONString(legacyOptions[5].Value))
	require.NoError(t, ratio_setting.UpdateAudioRatioByJSONString(legacyOptions[6].Value))
	require.NoError(t, ratio_setting.UpdateAudioCompletionRatioByJSONString(legacyOptions[7].Value))

	require.NoError(t, model.DB.Create(&model.Model{ModelName: "gpt-4", Status: 1}).Error)
	require.NoError(t, model.DB.Transaction(func(tx *gorm.DB) error {
		return model.UpsertModelPricingOverrideTx(tx, "manual-reset-priority", completePricingConfigForTest(t, model.ModelPricingConfig{
			Mode:  model.ModelPricingModePerToken,
			Ratio: pricingFloat(6),
		}), model.ModelPricingOverrideOriginAdmin)
	}))
	require.NoError(t, model.DB.Create(&model.Option{Key: "ModelPricingOverrideMigrationVersion", Value: "1"}).Error)

	require.NoError(t, ResetFallbackModelPricing())

	views, err := ListModelPricingWithOptions(context.Background(), PricingResolveOptions{IncludeOrphans: true})
	require.NoError(t, err)
	viewsByName := make(map[string]ModelPricingView, len(views))
	for _, view := range views {
		viewsByName[view.ModelName] = view
	}
	fallbackView, exists := viewsByName["gpt-4"]
	require.True(t, exists)
	assert.Equal(t, authorityLevelUnpriced, fallbackView.Authority)
	assert.Nil(t, fallbackView.EffectiveConfig.Ratio, "legacy defaults are not part of the published generation")
	manualView, exists := viewsByName["manual-reset-priority"]
	require.True(t, exists)
	assert.Equal(t, model.AuthorityLevelManual, manualView.Authority)
	require.NotNil(t, manualView.EffectiveConfig.Ratio)
	assert.Equal(t, 6.0, *manualView.EffectiveConfig.Ratio)

	for _, expected := range legacyOptions {
		var persisted model.Option
		require.NoError(t, model.DB.Where("key = ?", expected.Key).First(&persisted).Error)
		assert.Equal(t, expected.Value, persisted.Value)
	}
}

func TestSaveModelPricingBatchRestoreMissingOverrideDoesNotAdvanceRevision(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)

	previousRevision, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)
	result, err := SaveModelPricingBatch(context.Background(), ModelPricingBatchRequest{
		Restore: []string{"missing-manual-pricing-override"},
	})
	require.NoError(t, err)
	assert.Zero(t, result.Restored)
	assert.Equal(t, previousRevision, result.Revision)

	currentRevision, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)
	assert.Equal(t, previousRevision, currentRevision)
}

func TestListModelPricingAliasesMatchRuntimeAuthorityAndEffectiveConfig(t *testing.T) {
	testCases := []struct {
		name              string
		setup             func(*testing.T)
		viewModelName     string
		wantAuthority     model.AuthorityLevel
		wantEffectiveRate float64
	}{
		{
			name: "official Gemini base covers thinking alias",
			setup: func(t *testing.T) {
				require.NoError(t, replacePublishedOfficialPricingForTest(t, "gemini-thinking-official", "test", []model.OfficialModelPrice{{
					Provider:        OfficialPricingProviderGemini,
					ModelName:       "gemini-2.5-flash",
					ModelRatio:      1.25,
					CompletionRatio: 2,
				}}, model.CatalogModelAlias{
					NormalizedExpression: "gemini-2.5-flash-thinking-*", MatchKind: model.CatalogAliasMatchPattern,
					CanonicalModelID: "gemini-2.5-flash", Precedence: 10,
				}))
				require.NoError(t, RefreshModelPricingRuntime())
			},
			viewModelName:     "gemini-2.5-flash-thinking-*",
			wantAuthority:     model.AuthorityLevelOfficial,
			wantEffectiveRate: 1.25,
		},
		{
			name: "base manual Gemini override covers thinking alias",
			setup: func(t *testing.T) {
				require.NoError(t, replacePublishedOfficialPricingForTest(t, "gemini-thinking-manual", "test", []model.OfficialModelPrice{{
					Provider:        OfficialPricingProviderGemini,
					ModelName:       "gemini-2.5-flash",
					ModelRatio:      1.25,
					CompletionRatio: 2,
				}}, model.CatalogModelAlias{
					NormalizedExpression: "gemini-2.5-flash-thinking-*", MatchKind: model.CatalogAliasMatchPattern,
					CanonicalModelID: "gemini-2.5-flash", Precedence: 10,
				}))
				_, err := SaveModelPricingBatch(context.Background(), ModelPricingBatchRequest{Upserts: []ModelPricingMutation{{
					ModelName: "gemini-2.5-flash",
					Config: model.ModelPricingConfig{
						Mode:  model.ModelPricingModePerToken,
						Ratio: pricingFloat(4),
					},
				}}})
				require.NoError(t, err)
			},
			viewModelName:     "gemini-2.5-flash-thinking-*",
			wantAuthority:     model.AuthorityLevelManual,
			wantEffectiveRate: 4,
		},
		{
			name: "pattern alias mutation updates the canonical manual price",
			setup: func(t *testing.T) {
				require.NoError(t, replacePublishedOfficialPricingForTest(t, "gemini-thinking-exact-manual", "test", []model.OfficialModelPrice{{
					Provider:        OfficialPricingProviderGemini,
					ModelName:       "gemini-2.5-flash",
					ModelRatio:      1.25,
					CompletionRatio: 2,
				}}, model.CatalogModelAlias{
					NormalizedExpression: "gemini-2.5-flash-thinking-*", MatchKind: model.CatalogAliasMatchPattern,
					CanonicalModelID: "gemini-2.5-flash", Precedence: 10,
				}))
				_, err := SaveModelPricingBatch(context.Background(), ModelPricingBatchRequest{Upserts: []ModelPricingMutation{
					{
						ModelName: "gemini-2.5-flash",
						Config: model.ModelPricingConfig{
							Mode:  model.ModelPricingModePerToken,
							Ratio: pricingFloat(4),
						},
					},
					{
						ModelName: "gemini-2.5-flash-thinking-*",
						Config: model.ModelPricingConfig{
							Mode:  model.ModelPricingModePerToken,
							Ratio: pricingFloat(5),
						},
					},
				}})
				require.NoError(t, err)
			},
			viewModelName:     "gemini-2.5-flash-thinking-*",
			wantAuthority:     model.AuthorityLevelManual,
			wantEffectiveRate: 5,
		},
		{
			name: "explicit exact alias resolves compact model",
			setup: func(t *testing.T) {
				require.NoError(t, replacePublishedOfficialPricingForTest(t, "compact-official", "test", []model.OfficialModelPrice{{
					Provider:        OfficialPricingProviderOpenAI,
					ModelName:       "compact-official-base",
					ModelRatio:      1.5,
					CompletionRatio: 2,
				}}, model.CatalogModelAlias{
					NormalizedExpression: "compact-official-base-openai-compact", MatchKind: model.CatalogAliasMatchExact,
					CanonicalModelID: "compact-official-base", Precedence: 10,
				}))
				require.NoError(t, RefreshModelPricingRuntime())
			},
			viewModelName:     "compact-official-base-openai-compact",
			wantAuthority:     model.AuthorityLevelOfficial,
			wantEffectiveRate: 1.5,
		},
		{
			name: "explicit exact alias resolves compact manual model",
			setup: func(t *testing.T) {
				require.NoError(t, replacePublishedOfficialPricingForTest(t, "compact-manual", "test", []model.OfficialModelPrice{{
					Provider:        OfficialPricingProviderOpenAI,
					ModelName:       "compact-manual-base",
					ModelRatio:      1.5,
					CompletionRatio: 2,
				}}, model.CatalogModelAlias{
					NormalizedExpression: "compact-manual-base-openai-compact", MatchKind: model.CatalogAliasMatchExact,
					CanonicalModelID: "compact-manual-base", Precedence: 10,
				}))
				_, err := SaveModelPricingBatch(context.Background(), ModelPricingBatchRequest{Upserts: []ModelPricingMutation{{
					ModelName: "compact-manual-base",
					Config: model.ModelPricingConfig{
						Mode:  model.ModelPricingModePerToken,
						Ratio: pricingFloat(6),
					},
				}}})
				require.NoError(t, err)
			},
			viewModelName:     "compact-manual-base-openai-compact",
			wantAuthority:     model.AuthorityLevelManual,
			wantEffectiveRate: 6,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(func() {
				require.NoError(t, model.RefreshPricingRuntime())
			})
			setupOfficialMetadataServiceTestDB(t)
			tc.setup(t)

			views, err := ListModelPricingWithOptions(context.Background(), PricingResolveOptions{IncludeOrphans: true})
			require.NoError(t, err)
			var view *ModelPricingView
			for i := range views {
				if views[i].ModelName == tc.viewModelName {
					view = &views[i]
					break
				}
			}
			require.NotNil(t, view)
			assert.Equal(t, tc.wantAuthority, view.Authority)
			require.NotNil(t, view.EffectiveConfig.Ratio)
			assert.Equal(t, tc.wantEffectiveRate, *view.EffectiveConfig.Ratio)

		})
	}
}

func TestSaveModelPricingBatchReportsCommittedOverrideWhenRuntimeRefreshFails(t *testing.T) {
	t.Cleanup(func() {
		require.NoError(t, model.RefreshPricingRuntime())
	})
	setupOfficialMetadataServiceTestDB(t)

	revisionBefore, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)
	require.NoError(t, model.DB.Create(&model.ModelPricingOverride{
		ModelName:     "invalid-pricing-runtime-entry",
		PricingConfig: `{"mode":"per-token","ratio":`,
		Origin:        model.ModelPricingOverrideOriginAdmin,
	}).Error)
	committedConfig := model.ModelPricingConfig{
		Mode:                 model.ModelPricingModePerToken,
		Ratio:                pricingFloat(3),
		CompletionRatio:      pricingFloat(6),
		CacheRatio:           pricingFloat(0.5),
		CreateCacheRatio:     pricingFloat(1),
		ImageRatio:           pricingFloat(2),
		AudioRatio:           pricingFloat(4),
		AudioCompletionRatio: pricingFloat(8),
	}
	expectedComplete, err := model.NormalizeCompleteModelPricingConfig(committedConfig)
	require.NoError(t, err)

	result, err := SaveModelPricingBatch(context.Background(), ModelPricingBatchRequest{Upserts: []ModelPricingMutation{{
		ModelName: "valid-pricing-despite-refresh-failure",
		Config:    committedConfig,
	}}})
	require.Error(t, err)
	assert.ErrorContains(t, err, "model pricing was committed, but runtime refresh failed; automatic retry is pending")
	require.NotNil(t, result)
	assert.Equal(t, 1, result.Updated)
	assert.NotEqual(t, revisionBefore, result.Revision)

	currentRevision, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)
	assert.Equal(t, result.Revision, currentRevision)

	var committed model.ModelPricingOverride
	require.NoError(t, model.DB.Where("model_name = ?", "valid-pricing-despite-refresh-failure").First(&committed).Error)
	savedConfig, valid, err := model.ParseModelPricingConfig(committed.PricingConfig)
	require.NoError(t, err)
	require.True(t, valid)
	assert.True(t, model.ModelPricingConfigsEqual(expectedComplete, savedConfig))
}

func TestModelPricingConflictAcknowledgementFlow(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	modelName := "gpt-pricing-conflict"

	replaceOfficial := func(snapshotID string, ratio float64) {
		t.Helper()
		require.NoError(t, replacePublishedOfficialPricingForTest(t, snapshotID, "test", []model.OfficialModelPrice{{
			Provider:        OfficialPricingProviderOpenAI,
			ModelName:       modelName,
			ModelRatio:      ratio,
			CompletionRatio: 2,
		}}))
	}
	findView := func() ModelPricingView {
		t.Helper()
		views, err := ListModelPricing(context.Background())
		require.NoError(t, err)
		for _, view := range views {
			if view.ModelName == modelName {
				return view
			}
		}
		require.FailNow(t, "pricing view not found")
		return ModelPricingView{}
	}

	replaceOfficial("pricing-conflict-initial", 1)
	_, err := SaveModelPricingBatch(context.Background(), ModelPricingBatchRequest{Upserts: []ModelPricingMutation{{
		ModelName: modelName,
		Config: model.ModelPricingConfig{
			Mode:            model.ModelPricingModePerToken,
			Ratio:           pricingFloat(4),
			CompletionRatio: pricingFloat(8),
		},
	}}})
	require.NoError(t, err)

	view := findView()
	assert.Equal(t, model.AuthorityLevelManual, view.Authority)
	assert.False(t, view.PricingConflict, "saving manual pricing acknowledges the current official config")
	require.NotEmpty(t, view.OfficialConfigHash)

	replaceOfficial("pricing-conflict-same-price", 1)
	view = findView()
	assert.False(t, view.PricingConflict, "a new snapshot with the same price must not prompt again")

	replaceOfficial("pricing-conflict-changed", 3)
	view = findView()
	assert.True(t, view.PricingConflict)
	require.NotNil(t, view.EffectiveConfig.Ratio)
	assert.Equal(t, 4.0, *view.EffectiveConfig.Ratio, "manual pricing remains effective during conflict")
	changedOfficialHash := view.OfficialConfigHash

	_, err = SaveModelPricingBatch(context.Background(), ModelPricingBatchRequest{Acknowledge: []ModelPricingAcknowledgement{{
		ModelName:          modelName,
		OfficialConfigHash: "stale-official-hash",
	}}})
	require.Error(t, err)
	assert.ErrorContains(t, err, "official pricing changed")
	assert.True(t, findView().PricingConflict, "stale acknowledgement must not update review state")

	acknowledged, err := SaveModelPricingBatch(context.Background(), ModelPricingBatchRequest{Acknowledge: []ModelPricingAcknowledgement{{
		ModelName:          modelName,
		OfficialConfigHash: changedOfficialHash,
	}}})
	require.NoError(t, err)
	assert.Equal(t, 1, acknowledged.Acknowledged)
	assert.False(t, findView().PricingConflict)

	replaceOfficial("pricing-conflict-changed-again", 5)
	assert.True(t, findView().PricingConflict, "a later official price change must prompt again")

	_, err = SaveModelPricingBatch(context.Background(), ModelPricingBatchRequest{Restore: []string{modelName}})
	require.NoError(t, err)
	view = findView()
	assert.Equal(t, model.AuthorityLevelOfficial, view.Authority)
	assert.False(t, view.PricingConflict)
	require.NotNil(t, view.EffectiveConfig.Ratio)
	assert.Equal(t, 5.0, *view.EffectiveConfig.Ratio)
}

func TestSaveModelPricingBatchLocksPointerAcrossCanonicalResolutionAndOfficialBase(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	require.NoError(t, replacePublishedOfficialPricingForTest(t, "batch-lock-old", "test", []model.OfficialModelPrice{{
		Provider: OfficialPricingProviderOpenAI, ModelName: "batch-family-old",
		ModelRatio: 1, CompletionRatio: 2,
	}}, model.CatalogModelAlias{
		NormalizedExpression: "batch-family-alias", MatchKind: model.CatalogAliasMatchExact,
		CanonicalModelID: "batch-family-old",
	}))
	state, err := model.GetPricingRuntimeState()
	require.NoError(t, err)
	require.NoError(t, model.DB.Create(&model.OfficialPricingSnapshot{
		SnapshotID: "batch-lock-new", Status: model.OfficialPricingSnapshotStatusSucceeded,
	}).Error)
	require.NoError(t, model.DB.Create(&model.OfficialModelPrice{
		SnapshotID: "batch-lock-new", Provider: OfficialPricingProviderOpenAI,
		ModelName: "batch-family-new", ModelRatio: 9, CompletionRatio: 9,
	}).Error)
	require.NoError(t, model.DB.Create(&model.CatalogModelAlias{
		SnapshotID: "batch-lock-new", NormalizedExpression: "batch-family-alias",
		MatchKind: model.CatalogAliasMatchExact, CanonicalModelID: "batch-family-new",
	}).Error)

	resolved := make(chan struct{})
	releaseBatch := make(chan struct{})
	saveModelPricingBatchAfterCanonicalResolutionTestHook = func() {
		close(resolved)
		<-releaseBatch
	}
	t.Cleanup(func() { saveModelPricingBatchAfterCanonicalResolutionTestHook = nil })

	batchDone := make(chan error, 1)
	go func() {
		batchDone <- model.DB.Transaction(func(tx *gorm.DB) error {
			_, err := SaveModelPricingBatchTx(tx, ModelPricingBatchRequest{Upserts: []ModelPricingMutation{{
				ModelName: "batch-family-alias",
				Config: model.ModelPricingConfig{
					Mode: model.ModelPricingModePerToken, Ratio: pricingFloat(4),
				},
			}}})
			return err
		})
	}()
	<-resolved

	activationDone := make(chan error, 1)
	activationWon := false
	go func() {
		activationDone <- model.DB.Transaction(func(tx *gorm.DB) error {
			_, ok, err := model.CompareAndSwapPricingRuntimeRevisionTx(tx, state.Revision, "batch-lock-new")
			activationWon = ok
			return err
		})
	}()
	select {
	case err := <-activationDone:
		require.FailNow(t, "activation crossed batch authority fence", "%v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(releaseBatch)
	require.NoError(t, <-batchDone)
	require.NoError(t, <-activationDone)
	assert.False(t, activationWon, "activation CAS captured before the batch must lose after the batch revision bump")

	var override model.ModelPricingOverride
	require.NoError(t, model.DB.Where("model_name = ?", "batch-family-old").First(&override).Error)
	cfg, valid, err := model.ParseModelPricingConfig(override.PricingConfig)
	require.NoError(t, err)
	require.True(t, valid)
	require.NotNil(t, cfg.CompletionRatio)
	assert.Equal(t, 2.0, *cfg.CompletionRatio, "official edit base must come from the same pointer generation as canonical resolution")
	var newFamilyCount int64
	require.NoError(t, model.DB.Model(&model.ModelPricingOverride{}).Where("model_name = ?", "batch-family-new").Count(&newFamilyCount).Error)
	assert.Zero(t, newFamilyCount)
}

func TestSaveModelPricingBatchCanonicalizesOfficialAliasVariantsAsEditBase(t *testing.T) {
	tests := []struct {
		name             string
		includeCanonical bool
	}{
		{name: "alias-only official row"},
		{name: "equal canonical and alias rows collapse", includeCanonical: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setupOfficialMetadataServiceTestDB(t)
			const canonical = "batch-alias-base-family"
			const variant = "batch-alias-base-variant"
			snapshotID := "batch-alias-base-" + strings.ReplaceAll(tt.name, " ", "-")
			rows := []model.OfficialModelPrice{{
				Provider: OfficialPricingProviderOpenAI, ModelName: variant,
				ModelRatio: 1, CompletionRatio: 7,
			}}
			if tt.includeCanonical {
				rows = append(rows, model.OfficialModelPrice{
					Provider: OfficialPricingProviderOpenAI, ModelName: canonical,
					ModelRatio: 1, CompletionRatio: 7,
				})
			}
			require.NoError(t, replacePublishedOfficialPricingForTest(t, snapshotID, "test", rows, model.CatalogModelAlias{
				NormalizedExpression: variant, MatchKind: model.CatalogAliasMatchExact,
				CanonicalModelID: canonical,
			}))

			_, err := SaveModelPricingBatch(context.Background(), ModelPricingBatchRequest{Upserts: []ModelPricingMutation{{
				ModelName: canonical,
				Config: model.ModelPricingConfig{
					Mode: model.ModelPricingModePerToken, Ratio: pricingFloat(4),
				},
			}}})
			require.NoError(t, err)

			var override model.ModelPricingOverride
			require.NoError(t, model.DB.Where("model_name = ?", canonical).First(&override).Error)
			cfg, valid, err := model.ParseModelPricingConfig(override.PricingConfig)
			require.NoError(t, err)
			require.True(t, valid)
			require.NotNil(t, cfg.CompletionRatio)
			assert.Equal(t, 7.0, *cfg.CompletionRatio)
		})
	}
}

func TestSaveModelPricingBatchRejectsUnequalOfficialAliasVariants(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	const snapshotID = "batch-alias-unequal"
	const canonical = "batch-alias-unequal-family"
	const variant = "batch-alias-unequal-variant"
	require.NoError(t, model.DB.Create(&model.OfficialPricingSnapshot{
		SnapshotID: snapshotID, Status: model.OfficialPricingSnapshotStatusSucceeded,
	}).Error)
	require.NoError(t, model.DB.Create([]model.OfficialModelPrice{
		{SnapshotID: snapshotID, Provider: OfficialPricingProviderOpenAI, ModelName: canonical, ModelRatio: 1, CompletionRatio: 2},
		{SnapshotID: snapshotID, Provider: OfficialPricingProviderOpenAI, ModelName: variant, ModelRatio: 9, CompletionRatio: 2},
	}).Error)
	require.NoError(t, model.DB.Create(&model.CatalogModelAlias{
		SnapshotID: snapshotID, NormalizedExpression: variant,
		MatchKind: model.CatalogAliasMatchExact, CanonicalModelID: canonical,
	}).Error)
	require.NoError(t, model.DB.Model(&model.PricingRuntimeState{}).
		Where("id = ?", model.PricingRuntimeStateSingletonID).
		Update("active_official_snapshot_id", snapshotID).Error)

	_, err := SaveModelPricingBatch(context.Background(), ModelPricingBatchRequest{Upserts: []ModelPricingMutation{{
		ModelName: canonical,
		Config: model.ModelPricingConfig{
			Mode: model.ModelPricingModePerToken, Ratio: pricingFloat(4),
		},
	}}})
	require.Error(t, err)
	assert.ErrorContains(t, err, "unequal complete pricing")
	var count int64
	require.NoError(t, model.DB.Model(&model.ModelPricingOverride{}).Where("model_name = ?", canonical).Count(&count).Error)
	assert.Zero(t, count)
}

func TestSaveModelPricingBatchAcknowledgementRevisionAndRefresh(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	const modelName = "gpt-ack-only-revision"

	replaceOfficial := func(snapshotID string, ratio float64) {
		t.Helper()
		require.NoError(t, replacePublishedOfficialPricingForTest(t, snapshotID, "test", []model.OfficialModelPrice{{
			Provider: OfficialPricingProviderOpenAI, ModelName: modelName,
			ModelRatio: ratio, CompletionRatio: 2,
		}}))
	}
	loadView := func() ModelPricingView {
		t.Helper()
		views, err := ListModelPricing(context.Background())
		require.NoError(t, err)
		for _, view := range views {
			if view.ModelName == modelName {
				return view
			}
		}
		require.FailNow(t, "pricing view not found")
		return ModelPricingView{}
	}

	replaceOfficial("ack-only-initial", 1)
	_, err := SaveModelPricingBatch(context.Background(), ModelPricingBatchRequest{Upserts: []ModelPricingMutation{{
		ModelName: modelName,
		Config: model.ModelPricingConfig{
			Mode: model.ModelPricingModePerToken, Ratio: pricingFloat(4), CompletionRatio: pricingFloat(8),
		},
	}}})
	require.NoError(t, err)
	replaceOfficial("ack-only-changed", 3)
	changedHash := loadView().OfficialConfigHash
	require.NotEmpty(t, changedHash)

	revisionBefore, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)
	staleGeneration := pricingruntime.Global.Load()
	_, err = SaveModelPricingBatch(context.Background(), ModelPricingBatchRequest{Acknowledge: []ModelPricingAcknowledgement{{
		ModelName: modelName, OfficialConfigHash: "stale-hash",
	}}})
	require.Error(t, err)
	revisionAfterStale, revErr := model.GetPricingRuntimeRevision()
	require.NoError(t, revErr)
	assert.Equal(t, revisionBefore, revisionAfterStale)
	assert.Equal(t, staleGeneration, pricingruntime.Global.Load())

	result, err := SaveModelPricingBatch(context.Background(), ModelPricingBatchRequest{Acknowledge: []ModelPricingAcknowledgement{{
		ModelName: modelName, OfficialConfigHash: changedHash,
	}}})
	require.NoError(t, err)
	assert.Equal(t, 1, result.Acknowledged)
	assert.Equal(t, revisionBefore+1, result.Revision)
	assert.Equal(t, result.Revision, pricingruntime.Global.LoadedRevision())
	loaded := pricingruntime.Global.Load()
	require.NotNil(t, loaded)
	assert.Equal(t, changedHash, loaded.Prices[modelName].ReviewedOfficialHash)
	assert.False(t, loadView().PricingConflict, "acknowledgement must be visible in the published generation")

	replaceOfficial("ack-mixed-changed", 5)
	mixedHash := loadView().OfficialConfigHash
	revisionBeforeMixed, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)
	mixed, err := SaveModelPricingBatch(context.Background(), ModelPricingBatchRequest{
		Acknowledge: []ModelPricingAcknowledgement{{ModelName: modelName, OfficialConfigHash: mixedHash}},
		Upserts: []ModelPricingMutation{{
			ModelName: "ack-mixed-local",
			Config:    model.ModelPricingConfig{Mode: model.ModelPricingModePerToken, Ratio: pricingFloat(7)},
		}},
	})
	require.NoError(t, err)
	assert.Equal(t, 1, mixed.Acknowledged)
	assert.Equal(t, 1, mixed.Updated)
	assert.Equal(t, revisionBeforeMixed+1, mixed.Revision, "acknowledgement must not add a second mixed-batch bump")

	require.NoError(t, model.DB.Create(&model.ModelPricingOverride{
		ModelName: "invalid-refresh-sentinel", PricingConfig: `{"mode":"per-token","ratio":`,
		Origin: model.ModelPricingOverrideOriginAdmin,
	}).Error)
	revisionBeforeNoop, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)
	generationBeforeNoop := pricingruntime.Global.Load()
	noop, err := SaveModelPricingBatch(context.Background(), ModelPricingBatchRequest{Acknowledge: []ModelPricingAcknowledgement{{
		ModelName: modelName, OfficialConfigHash: mixedHash,
	}}})
	require.NoError(t, err, "no-op acknowledgement must not attempt a runtime refresh")
	assert.Zero(t, noop.Acknowledged)
	revisionAfterNoop, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)
	assert.Equal(t, revisionBeforeNoop, revisionAfterNoop)
	assert.Equal(t, generationBeforeNoop, pricingruntime.Global.Load())
}

func TestModelPricingConflictDoesNotRepeatForExpandedAliases(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)
	modelName := "gemini-2.5-flash"
	require.NoError(t, replacePublishedOfficialPricingForTest(t, "pricing-conflict-alias-initial", "test", []model.OfficialModelPrice{{
		Provider:        OfficialPricingProviderGemini,
		ModelName:       modelName,
		ModelRatio:      1,
		CompletionRatio: 2,
	}}))
	_, err := SaveModelPricingBatch(context.Background(), ModelPricingBatchRequest{Upserts: []ModelPricingMutation{{
		ModelName: modelName,
		Config: model.ModelPricingConfig{
			Mode:  model.ModelPricingModePerToken,
			Ratio: pricingFloat(4),
		},
	}}})
	require.NoError(t, err)
	require.NoError(t, replacePublishedOfficialPricingForTest(t, "pricing-conflict-alias-changed", "test", []model.OfficialModelPrice{{
		Provider:        OfficialPricingProviderGemini,
		ModelName:       modelName,
		ModelRatio:      2,
		CompletionRatio: 2,
	}}))

	views, err := ListModelPricing(context.Background())
	require.NoError(t, err)
	conflicts := make([]string, 0)
	for _, view := range views {
		if view.PricingConflict {
			conflicts = append(conflicts, view.ModelName)
		}
	}
	assert.Equal(t, []string{modelName}, conflicts)
}
