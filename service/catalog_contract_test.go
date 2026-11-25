package service

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func officialPricingFixture(t *testing.T, provider string, name string) []byte {
	t.Helper()
	path := filepath.Join("testdata", "official-pricing", provider, name)
	body, err := os.ReadFile(path)
	require.NoError(t, err, "fixture %s", path)
	require.NotEmpty(t, body, "fixture %s is empty", path)
	return body
}

func TestCatalogFixtures_ParseSuccessOffline(t *testing.T) {
	t.Run("claude", func(t *testing.T) {
		entries, err := ParseClaudeOfficialTokenPricing(
			bytes.NewReader(officialPricingFixture(t, "claude", "success.md")),
			OfficialPricingClaudeURL,
		)
		require.NoError(t, err)
		byModel := map[string]OfficialTokenPricing{}
		for _, entry := range entries {
			byModel[entry.Model] = entry
		}
		require.Contains(t, byModel, "claude-opus-5")
		require.Contains(t, byModel, "claude-opus-5-xhigh")
		require.Contains(t, byModel, "claude-sonnet-5")
		require.Contains(t, byModel, "claude-haiku-5-5")
		assert.Equal(t, 5.0, byModel["claude-opus-5"].InputUSDPerMTok)
		assert.Equal(t, 25.0, byModel["claude-opus-5"].OutputUSDPerMTok)
		assert.Equal(t, 0.10, byModel["claude-haiku-5-5"].InputUSDPerMTok)
		assert.Equal(t, 0.50, byModel["claude-haiku-5-5"].OutputUSDPerMTok)
	})

	t.Run("openai", func(t *testing.T) {
		entries, err := ParseOpenAIOfficialTokenPricing(
			bytes.NewReader(officialPricingFixture(t, "openai", "success.html")),
			OfficialPricingOpenAIURL,
		)
		require.NoError(t, err)
		require.NotEmpty(t, entries)
		names := map[string]struct{}{}
		for _, entry := range entries {
			names[entry.Model] = struct{}{}
		}
		_, hasCodex := names["gpt-5-codex"]
		assert.True(t, hasCodex)
	})

	t.Run("gemini", func(t *testing.T) {
		entries, err := ParseGeminiOfficialTokenPricing(
			bytes.NewReader(officialPricingFixture(t, "gemini", "success.md")),
			OfficialPricingGeminiURL,
		)
		require.NoError(t, err)
		require.NotEmpty(t, entries)
	})

	t.Run("xai", func(t *testing.T) {
		entries, err := ParseXAIOfficialTokenPricing(
			bytes.NewReader(officialPricingFixture(t, "xai", "success.md")),
			OfficialPricingXAIURL,
		)
		require.NoError(t, err)
		require.NotEmpty(t, entries)
	})

	t.Run("glm", func(t *testing.T) {
		entries, err := ParseGLMOfficialTokenPricing(
			bytes.NewReader(officialPricingFixture(t, "glm", "success.md")),
			OfficialPricingGLMURL,
		)
		require.NoError(t, err)
		require.NotEmpty(t, entries)
	})

	t.Run("deepseek", func(t *testing.T) {
		entries, err := ParseDeepSeekOfficialTokenPricing(
			bytes.NewReader(officialPricingFixture(t, "deepseek", "success.md")),
			OfficialPricingDeepSeekURL,
		)
		require.NoError(t, err)
		require.NotEmpty(t, entries)
	})

	t.Run("kimi", func(t *testing.T) {
		entries, err := ParseKimiOfficialTokenPricing(
			bytes.NewReader(officialPricingFixture(t, "kimi", "success.html")),
			OfficialPricingKimiURL,
		)
		require.NoError(t, err)
		require.Len(t, entries, 1)
		assert.Equal(t, "kimi-k3", entries[0].Model)
	})
}

func TestCatalogFixtures_EmptyResultsFailClosed(t *testing.T) {
	cases := []struct {
		provider string
		file     string
		parse    func([]byte) error
	}{
		{
			provider: "claude",
			file:     "empty.md",
			parse: func(body []byte) error {
				_, err := ParseClaudeOfficialTokenPricing(bytes.NewReader(body), OfficialPricingClaudeURL)
				return err
			},
		},
		{
			provider: "openai",
			file:     "empty.html",
			parse: func(body []byte) error {
				_, err := ParseOpenAIOfficialTokenPricing(bytes.NewReader(body), OfficialPricingOpenAIURL)
				return err
			},
		},
		{
			provider: "gemini",
			file:     "empty.md",
			parse: func(body []byte) error {
				_, err := ParseGeminiOfficialTokenPricing(bytes.NewReader(body), OfficialPricingGeminiURL)
				return err
			},
		},
		{
			provider: "xai",
			file:     "empty.md",
			parse: func(body []byte) error {
				_, err := ParseXAIOfficialTokenPricing(bytes.NewReader(body), OfficialPricingXAIURL)
				return err
			},
		},
		{
			provider: "glm",
			file:     "empty.md",
			parse: func(body []byte) error {
				_, err := ParseGLMOfficialTokenPricing(bytes.NewReader(body), OfficialPricingGLMURL)
				return err
			},
		},
		{
			provider: "deepseek",
			file:     "empty.md",
			parse: func(body []byte) error {
				_, err := ParseDeepSeekOfficialTokenPricing(bytes.NewReader(body), OfficialPricingDeepSeekURL)
				return err
			},
		},
		{
			provider: "kimi",
			file:     "empty.html",
			parse: func(body []byte) error {
				_, err := ParseKimiOfficialTokenPricing(bytes.NewReader(body), OfficialPricingKimiURL)
				return err
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.provider, func(t *testing.T) {
			err := tc.parse(officialPricingFixture(t, tc.provider, tc.file))
			require.Error(t, err)
		})
	}
}

func TestMergeOfficialPricingRowsRemovesNonRoutableMissingModels(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)

	require.NoError(t, model.DB.Create(&model.OfficialModelPrice{
		Provider:        OfficialPricingProviderOpenAI,
		ModelName:       "gpt-orphaned-catalog-only",
		SourceURL:       OfficialPricingOpenAIURL,
		ModelRatio:      1,
		CompletionRatio: 2,
		Active:          true,
	}).Error)

	result := &OfficialPricingSyncResult{}
	merged, err := mergeOfficialPricingRows("op_remove_non_routable", []model.OfficialModelPrice{{
		Provider:        OfficialPricingProviderClaude,
		ModelName:       "claude-fresh",
		SourceURL:       OfficialPricingClaudeURL,
		ModelRatio:      2.5,
		CompletionRatio: 5,
	}}, nil, result)
	require.NoError(t, err)

	names := map[string]struct{}{}
	for _, row := range merged {
		names[row.ModelName] = struct{}{}
	}
	_, kept := names["gpt-orphaned-catalog-only"]
	assert.False(t, kept, "non-routable missing official model must be removable")
	assert.Equal(t, 1, result.RemovedCount)
	assert.Contains(t, names, "claude-fresh")
}

func TestMergeOfficialPricingRowsCarriesDisabledProviderIncludingNonRoutable(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)

	const lastConfirmedAt = int64(4242)
	// Non-routable (no ability) + routable models on OpenAI must both survive disable.
	require.NoError(t, model.DB.Create(&model.Channel{
		Id:     9101,
		Key:    "disabled-carry-key",
		Name:   "disabled-carry-channel",
		Status: common.ChannelStatusEnabled,
	}).Error)
	require.NoError(t, model.DB.Create(&model.Ability{
		Group:     "default",
		Model:     "gpt-disabled-routable",
		ChannelId: 9101,
		Enabled:   true,
	}).Error)
	require.NoError(t, model.DB.Create(&model.OfficialModelPrice{
		Provider:        OfficialPricingProviderOpenAI,
		ModelName:       "gpt-disabled-routable",
		SourceURL:       OfficialPricingOpenAIURL,
		ModelRatio:      1.25,
		CompletionRatio: 4,
		Active:          true,
		LastConfirmedAt: lastConfirmedAt,
	}).Error)
	require.NoError(t, model.DB.Create(&model.OfficialModelPrice{
		Provider:        OfficialPricingProviderOpenAI,
		ModelName:       "gpt-disabled-orphaned",
		SourceURL:       OfficialPricingOpenAIURL,
		ModelRatio:      0.5,
		CompletionRatio: 2,
		Active:          true,
		LastConfirmedAt: lastConfirmedAt,
	}).Error)
	require.NoError(t, model.DB.Create(&model.OfficialModelPrice{
		Provider:        OfficialPricingProviderClaude,
		ModelName:       "claude-keep-fresh-path",
		SourceURL:       OfficialPricingClaudeURL,
		ModelRatio:      2,
		CompletionRatio: 5,
		Active:          true,
	}).Error)

	// Disable OpenAI only; leave Claude enabled for the next fetch/merge.
	views, err := ListCatalogSourceViews()
	require.NoError(t, err)
	var openaiView CatalogSourceView
	for _, view := range views {
		if view.Provider == OfficialPricingProviderOpenAI {
			openaiView = view
			break
		}
	}
	require.NotEmpty(t, openaiView.Provider)
	// Seed a prior success baseline that disable must not wipe.
	require.NoError(t, model.DB.Model(&model.CatalogSourceState{}).
		Where("provider = ?", OfficialPricingProviderOpenAI).
		Updates(map[string]any{
			"last_result":               "succeeded",
			"last_success_count":        12,
			"last_success_content_hash": "hash-before-disable",
			"last_succeeded_at":         lastConfirmedAt,
		}).Error)
	updated, err := SetCatalogSourceEnabled(OfficialPricingProviderOpenAI, false, openaiView.Version, "tester")
	require.NoError(t, err)
	require.False(t, updated.Enabled)
	assert.Equal(t, model.CatalogSourceResultSourceDisabled, updated.LastResult)

	// Persisted baseline remains; projection only shows source_disabled.
	var state model.CatalogSourceState
	require.NoError(t, model.DB.Where("provider = ?", OfficialPricingProviderOpenAI).First(&state).Error)
	assert.False(t, state.Enabled)
	assert.Equal(t, "succeeded", state.LastResult)
	assert.Equal(t, 12, state.LastSuccessCount)
	assert.Equal(t, "hash-before-disable", state.LastSuccessContentHash)

	result := &OfficialPricingSyncResult{}
	// Next merge/fetch omits OpenAI (disabled) and only has Claude fresh rows.
	merged, err := mergeOfficialPricingRows("op_disabled_carry", []model.OfficialModelPrice{{
		Provider:        OfficialPricingProviderClaude,
		ModelName:       "claude-fresh-after-disable",
		SourceURL:       OfficialPricingClaudeURL,
		ModelRatio:      3,
		CompletionRatio: 5,
	}}, nil, result)
	require.NoError(t, err)

	byName := map[string]model.OfficialModelPrice{}
	for _, row := range merged {
		byName[row.ModelName] = row
	}
	require.Contains(t, byName, "claude-fresh-after-disable")
	require.Contains(t, byName, "gpt-disabled-routable")
	require.Contains(t, byName, "gpt-disabled-orphaned", "non-routable disabled-provider rows must be preserved")
	require.NotContains(t, byName, "claude-keep-fresh-path")

	routable := byName["gpt-disabled-routable"]
	assert.True(t, routable.Stale)
	assert.True(t, routable.Active)
	assert.Equal(t, "op_disabled_carry", routable.SnapshotID)
	assert.Equal(t, lastConfirmedAt, routable.LastConfirmedAt)
	assert.Equal(t, 1.25, routable.ModelRatio)

	orphaned := byName["gpt-disabled-orphaned"]
	assert.True(t, orphaned.Stale)
	assert.True(t, orphaned.Active)
	assert.Equal(t, lastConfirmedAt, orphaned.LastConfirmedAt)

	assert.Equal(t, 1, result.FreshCount)
	assert.Equal(t, 2, result.CarriedCount)
	assert.Equal(t, 2, result.StaleCount)
	assert.Equal(t, 1, result.RemovedCount, "enabled-provider non-routable missing row may still be removed")
	require.Contains(t, result.DisabledProviders, OfficialPricingProviderOpenAI)
	assert.Equal(t, model.CatalogSourceResultSourceDisabled, result.DisabledProviders[OfficialPricingProviderOpenAI])

	// Re-enable and fetch OpenAI again: fresh rows clear stale for that provider.
	views, err = ListCatalogSourceViews()
	require.NoError(t, err)
	for _, view := range views {
		if view.Provider == OfficialPricingProviderOpenAI {
			openaiView = view
			break
		}
	}
	_, err = SetCatalogSourceEnabled(OfficialPricingProviderOpenAI, true, openaiView.Version, "tester")
	require.NoError(t, err)

	require.NoError(t, model.ReplaceActiveOfficialPricing("op_disabled_carry", "test", merged))
	freshResult := &OfficialPricingSyncResult{}
	freshRows, err := mergeOfficialPricingRows("op_reenabled", []model.OfficialModelPrice{{
		Provider:        OfficialPricingProviderOpenAI,
		ModelName:       "gpt-disabled-routable",
		SourceURL:       OfficialPricingOpenAIURL,
		ModelRatio:      2.5,
		CompletionRatio: 4,
		LastConfirmedAt: 9999,
	}, {
		Provider:        OfficialPricingProviderClaude,
		ModelName:       "claude-fresh-after-disable",
		SourceURL:       OfficialPricingClaudeURL,
		ModelRatio:      3,
		CompletionRatio: 5,
	}}, nil, freshResult)
	require.NoError(t, err)
	freshByName := map[string]model.OfficialModelPrice{}
	for _, row := range freshRows {
		freshByName[row.ModelName] = row
	}
	require.Contains(t, freshByName, "gpt-disabled-routable")
	assert.False(t, freshByName["gpt-disabled-routable"].Stale)
	assert.Equal(t, 2.5, freshByName["gpt-disabled-routable"].ModelRatio)
	// Orphan no longer listed by re-enabled provider and is non-routable → removable.
	_, keptOrphan := freshByName["gpt-disabled-orphaned"]
	assert.False(t, keptOrphan)
}

func TestCatalogAuthorityMatrix_MustStayGreen(t *testing.T) {
	require.Len(t, DefaultOfficialPricingSources(), 7)
	assert.Equal(t, model.AuthorityLevelLocal, (&model.Model{SyncOfficial: 0}).ResolveAuthorityLevel())
	assert.Equal(t, model.AuthorityLevelLocal, (&model.Model{SyncOfficial: 1}).ResolveAuthorityLevel())
}
