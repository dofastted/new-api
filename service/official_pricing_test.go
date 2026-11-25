package service

import (
	"context"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/pricingruntime"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupOfficialMetadataServiceTestDB(t *testing.T) {
	t.Helper()
	// Global shadow store + publish hooks are process-wide; isolate every catalog/
	// pricing test so package order cannot leave a higher revision for the next case.
	isolateCatalogPricingTestGlobals(t)

	require.NoError(t, model.DB.AutoMigrate(
		&model.Model{},
		&model.Vendor{},
		&model.OfficialModelPrice{},
		&model.OfficialPricingSnapshot{},
		&model.ModelPricingOverride{},
		&model.Option{},
		&model.Ability{},
		&model.Channel{},
		&model.SystemTask{},
		&model.SystemTaskLock{},
	))
	require.NoError(t, model.EnsureCatalogFoundation())
	clear := func() {
		model.DB.Exec("DELETE FROM official_model_prices")
		model.DB.Exec("DELETE FROM official_pricing_snapshots")
		model.DB.Exec("DELETE FROM models")
		model.DB.Exec("DELETE FROM model_pricing_overrides")
		model.DB.Exec("DELETE FROM model_registry_suppressions")
		model.DB.Exec("DELETE FROM vendors")
		model.DB.Exec("DELETE FROM abilities")
		model.DB.Exec("DELETE FROM options")
		model.DB.Exec("DELETE FROM channels")
		model.DB.Exec("DELETE FROM system_task_locks")
		model.DB.Exec("DELETE FROM system_tasks")
		model.DB.Exec("DELETE FROM catalog_sync_runs")
		model.DB.Exec("DELETE FROM catalog_model_aliases")
		model.DB.Exec("DELETE FROM model_pricing_revisions")
		model.DB.Exec("DELETE FROM pricing_runtime_state")
		model.DB.Exec("DELETE FROM catalog_source_states")
		ratio_setting.ReplaceModelMetadataPricing(nil)
		ratio_setting.ReplaceOfficialPricing(nil, false)
		model.InvalidatePricingCache()
		// Re-apply production foundation seed after wipe.
		require.NoError(t, model.EnsureCatalogFoundation())
	}
	clear()
	t.Cleanup(clear)
}

// isolateCatalogPricingTestGlobals saves/resets/restores the process-wide shadow
// store and catalog publish hooks so tests cannot pollute each other.
func isolateCatalogPricingTestGlobals(t *testing.T) {
	t.Helper()
	prevStore := pricingruntime.Global.SnapshotForTest()
	pricingruntime.Global.ClearForTest()
	prevPublishHook := catalogPublishTestHook
	prevRecoveryHook := catalogRecoveryAfterExactBuildTestHook
	catalogPublishTestHook = nil
	catalogRecoveryAfterExactBuildTestHook = nil
	t.Cleanup(func() {
		catalogPublishTestHook = prevPublishHook
		catalogRecoveryAfterExactBuildTestHook = prevRecoveryHook
		pricingruntime.Global.RestoreForTest(prevStore)
	})
}

func TestOfficialModelMetadataSyncLeavesExistingLocalMetadataImmutable(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)

	wrongVendor := model.Vendor{Name: "Wrong Vendor", Icon: "Wrong.Icon", Status: 1}
	require.NoError(t, model.DB.Create(&wrongVendor).Error)
	existing := model.Model{
		ModelName:     "gpt-official-metadata-test",
		Description:   "stale description",
		Icon:          "Bad.Model.Icon",
		Tags:          "stale-tag",
		VendorID:      wrongVendor.Id,
		Endpoints:     `[{"name":"stale"}]`,
		PricingConfig: `{"mode":"per-token","ratio":99,"completion_ratio":99}`,
		Status:        1,
		SyncOfficial:  1,
		NameRule:      model.NameRulePrefix,
	}
	require.NoError(t, model.DB.Create(&existing).Error)

	cacheRatio := 0.2
	createCacheRatio := 0.4
	require.NoError(t, model.DB.Create(&model.OfficialModelPrice{
		Provider:         OfficialPricingProviderOpenAI,
		ModelName:        "gpt-official-metadata-test",
		SourceURL:        OfficialPricingOpenAIURL,
		ModelRatio:       1.25,
		CompletionRatio:  2.75,
		CacheRatio:       &cacheRatio,
		CreateCacheRatio: &createCacheRatio,
		Active:           true,
		Lifecycle:        model.OfficialPriceLifecycleFresh,
	}).Error)

	// Also seed an ability so we can prove ability rows stay untouched.
	require.NoError(t, model.DB.Create(&model.Channel{
		Id:     9101,
		Name:   "meta-ability-ch",
		Type:   1,
		Status: 1,
	}).Error)
	require.NoError(t, model.DB.Create(&model.Ability{
		Group:     "default",
		Model:     "gpt-official-metadata-test",
		ChannelId: 9101,
		Enabled:   true,
	}).Error)

	result, err := SyncOfficialModelMetadata(context.Background())
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, 0, result.CreatedModels)
	assert.Equal(t, 0, result.UpdatedModels)
	assert.Equal(t, 0, result.CreatedVendors)
	assert.Empty(t, result.UpdatedList)

	var preserved model.Model
	require.NoError(t, model.DB.Where("model_name = ?", "gpt-official-metadata-test").First(&preserved).Error)
	assert.Equal(t, wrongVendor.Id, preserved.VendorID)
	assert.Equal(t, "stale description", preserved.Description)
	assert.Equal(t, "Bad.Model.Icon", preserved.Icon)
	assert.Equal(t, "stale-tag", preserved.Tags)
	assert.Equal(t, `[{"name":"stale"}]`, preserved.Endpoints)
	assert.Equal(t, `{"mode":"per-token","ratio":99,"completion_ratio":99}`, preserved.PricingConfig)
	assert.Equal(t, 1, preserved.Status)
	assert.Equal(t, 1, preserved.SyncOfficial)
	assert.Equal(t, model.NameRulePrefix, preserved.NameRule)

	var abilityCount int64
	require.NoError(t, model.DB.Model(&model.Ability{}).Where("model = ?", "gpt-official-metadata-test").Count(&abilityCount).Error)
	assert.Equal(t, int64(1), abilityCount)

	// Official vendor must not be auto-created by metadata sync.
	var openAIVendorCount int64
	require.NoError(t, model.DB.Model(&model.Vendor{}).Where("name = ?", "OpenAI").Count(&openAIVendorCount).Error)
	assert.Equal(t, int64(0), openAIVendorCount)
}

func TestOfficialModelMetadataSyncCreatesMinimalDraftOnly(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)

	require.NoError(t, model.DB.Create(&model.OfficialModelPrice{
		Provider:        OfficialPricingProviderKimi,
		ModelName:       "kimi-k3",
		SourceURL:       OfficialPricingKimiURL,
		ModelRatio:      1.5,
		CompletionRatio: 5,
		Active:          true,
		Lifecycle:       model.OfficialPriceLifecycleFresh,
	}).Error)

	result, err := SyncOfficialModelMetadata(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, result.CreatedModels)
	assert.Equal(t, 0, result.UpdatedModels)
	assert.Equal(t, 0, result.CreatedVendors)
	assert.ElementsMatch(t, []string{"kimi-k3"}, result.CreatedList)

	var draft model.Model
	require.NoError(t, model.DB.Where("model_name = ?", "kimi-k3").First(&draft).Error)
	assert.Equal(t, 0, draft.Status)
	assert.Equal(t, 0, draft.SyncOfficial)
	assert.Equal(t, 0, draft.VendorID)
	assert.Empty(t, draft.Description)
	assert.Empty(t, draft.Icon)
	assert.Empty(t, draft.Tags)
	assert.Empty(t, draft.Endpoints)
	assert.Empty(t, draft.PricingConfig)
	assert.Equal(t, model.NameRuleExact, draft.NameRule)

	// No vendor side-effect and no ability side-effect.
	var vendorCount int64
	require.NoError(t, model.DB.Model(&model.Vendor{}).Where("name = ?", "Moonshot").Count(&vendorCount).Error)
	assert.Equal(t, int64(0), vendorCount)
	var abilityCount int64
	require.NoError(t, model.DB.Model(&model.Ability{}).Where("model = ?", "kimi-k3").Count(&abilityCount).Error)
	assert.Equal(t, int64(0), abilityCount)

	// Second sync is idempotent: no overwrite, no second draft.
	result2, err := SyncOfficialModelMetadata(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 0, result2.CreatedModels)
	assert.Equal(t, 0, result2.UpdatedModels)
	var count int64
	require.NoError(t, model.DB.Model(&model.Model{}).Where("model_name = ?", "kimi-k3").Count(&count).Error)
	assert.Equal(t, int64(1), count)
}

func TestOfficialModelMetadataSyncSkipsSuppressedNames(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)

	require.NoError(t, model.DB.Create(&model.ModelRegistrySuppression{
		CanonicalModelID: "gpt-suppressed-draft",
		ModelName:        "gpt-suppressed-draft",
		Actor:            "admin",
		Reason:           "deleted",
	}).Error)
	require.NoError(t, model.DB.Create(&model.OfficialModelPrice{
		Provider:        OfficialPricingProviderOpenAI,
		ModelName:       "gpt-suppressed-draft",
		SourceURL:       OfficialPricingOpenAIURL,
		ModelRatio:      1,
		CompletionRatio: 2,
		Active:          true,
	}).Error)

	result, err := SyncOfficialModelMetadata(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 0, result.CreatedModels)

	var count int64
	require.NoError(t, model.DB.Model(&model.Model{}).Where("model_name = ?", "gpt-suppressed-draft").Count(&count).Error)
	assert.Equal(t, int64(0), count)
}

func TestPricingResolverHidesRetiredNonRoutableUnlessIncluded(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)

	require.NoError(t, replacePublishedOfficialPricingForTest(t, "retired-visibility", "test", []model.OfficialModelPrice{
		{
			Provider:        OfficialPricingProviderOpenAI,
			ModelName:       "gpt-retired-hidden",
			SourceURL:       OfficialPricingOpenAIURL,
			ModelRatio:      9,
			CompletionRatio: 2,
			Stale:           true,
			Lifecycle:       model.OfficialPriceLifecycleRetired,
			LastConfirmedAt: 55,
		},
		{
			Provider:        OfficialPricingProviderOpenAI,
			ModelName:       "gpt-fresh-visible",
			SourceURL:       OfficialPricingOpenAIURL,
			ModelRatio:      1,
			CompletionRatio: 2,
			Lifecycle:       model.OfficialPriceLifecycleFresh,
		},
	}))
	// Local registry draft for the retired model must not force default visibility.
	require.NoError(t, model.DB.Create(&model.Model{
		ModelName: "gpt-retired-hidden",
		Status:    0,
	}).Error)

	revBefore, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)

	defaultViews, err := ListModelPricingWithOptions(context.Background(), PricingResolveOptions{IncludeOrphans: true})
	require.NoError(t, err)
	defaultNames := map[string]bool{}
	for _, v := range defaultViews {
		defaultNames[v.ModelName] = true
	}
	assert.False(t, defaultNames["gpt-retired-hidden"], "retired non-routable hidden by default")
	assert.True(t, defaultNames["gpt-fresh-visible"])

	auditViews, err := ListModelPricingWithOptions(context.Background(), PricingResolveOptions{
		IncludeOrphans: true,
		IncludeRetired: true,
	})
	require.NoError(t, err)
	auditNames := map[string]bool{}
	for _, v := range auditViews {
		auditNames[v.ModelName] = true
	}
	assert.True(t, auditNames["gpt-retired-hidden"], "audit include_retired shows retired row")

	// Enabling ability makes retired model visible without pricing revision bump.
	require.NoError(t, model.DB.Create(&model.Channel{
		Id:     9201,
		Name:   "retired-ability-ch",
		Type:   1,
		Status: 1,
	}).Error)
	require.NoError(t, model.DB.Create(&model.Ability{
		Group:     "default",
		Model:     "gpt-retired-hidden",
		ChannelId: 9201,
		Enabled:   true,
	}).Error)

	afterAbility, err := ListModelPricingWithOptions(context.Background(), PricingResolveOptions{IncludeOrphans: true})
	require.NoError(t, err)
	visible := false
	for _, v := range afterAbility {
		if v.ModelName == "gpt-retired-hidden" {
			visible = true
			assert.True(t, v.OfficialRetired)
			assert.Equal(t, model.OfficialPriceLifecycleRetired, v.OfficialLifecycle)
			require.NotNil(t, v.OfficialConfig)
			require.NotNil(t, v.OfficialConfig.Ratio)
			assert.Equal(t, 9.0, *v.OfficialConfig.Ratio)
		}
	}
	assert.True(t, visible, "routable retired model becomes visible immediately")

	revAfter, err := model.GetPricingRuntimeRevision()
	require.NoError(t, err)
	assert.Equal(t, revBefore, revAfter, "ability toggle must not bump pricing revision")
}

func TestConvertGeminiOfficialPricingToRatioData(t *testing.T) {
	body := `
## Gemini 2.5 Flash

*` + "`gemini-2.5-flash`" + `*

### Standard

|  | Free Tier | Paid Tier, per 1M tokens in USD |
| --- | --- | --- |
| Input price | Free of charge | $0.30 (text / image / video)   $1.00 (audio) |
| Output price (including thinking tokens) | Free of charge | $2.50 |
| Context caching price | Not available | $0.03 (text / image / video)   $0.1 (audio)   $1.00 / 1,000,000 tokens per hour (storage price) |

### Batch

|  | Free Tier | Paid Tier, per 1M tokens in USD |
| --- | --- | --- |
| Input price | Not available | $0.15 |
| Output price (including thinking tokens) | Not available | $1.25 |

## Gemini 2.5 Flash Image

*` + "`gemini-2.5-flash-image`" + `*

### Standard

|  | Free Tier | Paid Tier, per 1M tokens in USD |
| --- | --- | --- |
| Input price | Not available | $0.30 (text / image) |
| Output price | Not available | $0.039 per image* |
`

	converted, err := ConvertGeminiOfficialPricingToRatioData(strings.NewReader(body))
	require.NoError(t, err)

	modelRatio := converted["model_ratio"].(map[string]any)
	completionRatio := converted["completion_ratio"].(map[string]any)
	cacheRatio := converted["cache_ratio"].(map[string]any)

	assert.Equal(t, 0.15, modelRatio["gemini-2.5-flash"])
	assert.Equal(t, 8.33333333, completionRatio["gemini-2.5-flash"])
	assert.Equal(t, 0.1, cacheRatio["gemini-2.5-flash"])
	assert.NotContains(t, modelRatio, "gemini-2.5-flash-image")
}

func TestParseGeminiOfficialTokenPricingCollapsedOfficialTextUsesStandardPrices(t *testing.T) {
	body := `Gemini 2.5 Flash gemini-2.5-flash Standard Free Tier Paid Tier, per 1M tokens in USD Input price Free of charge $0.30 (text / image / video) $1.00 (audio) Output price (including thinking tokens) Free of charge $2.50 Context caching price Not available $0.03 (text / image / video) Batch Free Tier Paid Tier, per 1M tokens in USD Input price Not available $0.15 Output price (including thinking tokens) Not available $1.25 Context caching price Not available $0.015`

	entries, err := ParseGeminiOfficialTokenPricing(strings.NewReader(body), "https://ai.google.dev/gemini-api/docs/pricing")
	require.NoError(t, err)
	require.Len(t, entries, 1)

	entry := entries[0]
	assert.Equal(t, OfficialPricingProviderGemini, entry.Provider)
	assert.Equal(t, "gemini-2.5-flash", entry.Model)
	assert.Equal(t, "https://ai.google.dev/gemini-api/docs/pricing", entry.SourceURL)
	assert.Equal(t, 0.30, entry.InputUSDPerMTok)
	assert.Equal(t, 2.50, entry.OutputUSDPerMTok)
	require.NotNil(t, entry.CacheReadUSDPerMTok)
	assert.Equal(t, 0.03, *entry.CacheReadUSDPerMTok)
	require.NotNil(t, entry.CacheReadRatio)
	assert.Equal(t, 0.1, *entry.CacheReadRatio)
}

func TestParseGeminiOfficialTokenPricingMarkdocGemini4(t *testing.T) {
	body := `
## Gemini 4 Carbon {% id="gemini-4-carbon" %}
{% two-column-layout %}
  {% left-column class="center-vertically" %}
  *[` + "`gemini-4-carbon`" + `](/docs/models/gemini-4-carbon)*
  {% /left-column %}
{% /two-column-layout %}
{% tabs %}
  {% tab title="Standard" %}
  {% table %}
  * Feature
  * Free Tier
  * Paid Tier, per 1M tokens in USD
  ---
  * Input price
  * Not available
  * $2.00 through November 30, 2026.
  $4.00 starting December 1, 2026.
  ---
  * Output price (including thinking tokens)
  * Not available
  * $10.00 through November 30, 2026.
  $20.00 starting December 1, 2026.
  ---
  * Context caching price
  * Not available
  * $0.10 through November 30, 2026.
  $0.20 starting December 1, 2026.
  {% /table %}
  {% /tab %}
{% /tabs %}

## Gemini 4 Neon {% id="gemini-4-neon" %}
{% two-column-layout %}
  {% left-column class="center-vertically" %}
  *[` + "`gemini-4-neon`" + `](/docs/models/gemini-4-neon)*
  {% /left-column %}
{% /two-column-layout %}
{% tabs %}
  {% tab title="Standard" %}
  {% table %}
  * Feature
  * Free Tier
  * Paid Tier, per 1M tokens in USD
  ---
  * Input price
  * Not available
  * $3.00
  ---
  * Output price (including thinking tokens)
  * Not available
  * $15.00
  ---
  * Context caching price
  * Not available
  * $0.15
  {% /table %}
  {% /tab %}
{% /tabs %}

## Gemini 4 Hydrogen {% id="gemini-4-hydrogen" %}
{% two-column-layout %}
  {% left-column class="center-vertically" %}
  *[` + "`gemini-4-hydrogen`" + `](/docs/models/gemini-4-hydrogen)*
  {% /left-column %}
{% /two-column-layout %}
{% tabs %}
  {% tab title="Standard" %}
  {% table %}
  * Feature
  * Free Tier
  * Paid Tier, per 1M tokens in USD
  ---
  * Input price
  * Free of charge
  * $1.50
  ---
  * Output price (including thinking tokens)
  * Free of charge
  * $7.50
  ---
  * Context caching price
  * Free of charge
  * $0.075
  {% /table %}
  {% /tab %}
{% /tabs %}

## Gemini 3.8 Flash {% id="gemini-3.8-flash" %}
{% two-column-layout %}
  {% left-column class="center-vertically" %}
  *[` + "`gemini-3.8-flash`" + `](/docs/models/gemini-3.8-flash)*
  {% /left-column %}
{% /two-column-layout %}
{% tabs %}
  {% tab title="Standard" %}
  {% table %}
  * Feature
  * Free Tier
  * Paid Tier, per 1M tokens in USD
  ---
  * Input price
  * Free of charge
  * $0.75 through December 31, 2026.
  ---
  * Output price (including thinking tokens)
  * Free of charge
  * $3.75 through December 31, 2026.
  ---
  * Context caching price
  * Free of charge
  * $0.075 through December 31, 2026.
  $0.15 starting January 1, 2027.
  $0.50 / 1,000,000 tokens per hour (storage price) through December 31, 2026.
  {% /table %}
  {% /tab %}
{% /tabs %}

## Gemini 2.5 Pro {% id="gemini-2.5-pro" %}
{% two-column-layout %}
  {% left-column class="center-vertically" %}
  *[` + "`gemini-2.5-pro`" + `](/docs/models/gemini-2.5-pro)*
  {% /left-column %}
{% /two-column-layout %}
{% callout type="warning" %}
requests to ` + "`gemini-2.5-pro`" + ` will automatically route to [Gemini 3.8 Flash (` + "`gemini-3.8-flash`" + `)](/docs/models/gemini-3.8-flash)
{% /callout %}
{% tabs %}
  {% tab title="Standard" %}
  {% table %}
  * Feature
  * Free Tier
  * Paid Tier, per 1M tokens in USD
  ---
  * Input price
  * Not available
  * $1.25, prompts <= 200k tokens
  ---
  * Output price (including thinking tokens)
  * Not available
  * $10.00, prompts <= 200k tokens
  {% /table %}
  {% /tab %}
{% /tabs %}

## Gemini 2.5 Flash Image {% id="gemini-2.5-flash-image" %}
{% two-column-layout %}
  {% left-column class="center-vertically" %}
  *[` + "`gemini-2.5-flash-image`" + `](/docs/models/gemini-2.5-flash-image)*
  {% /left-column %}
{% /two-column-layout %}
{% table %}
* Feature
* Free Tier
* Paid Tier, per 1M tokens in USD
---
* Input price
* Not available
* $0.30 (text / image)
---
* Output price
* Not available
* $0.039 per image{% sup %}*{% /sup %}
{% /table %}
`

	entries, err := ParseGeminiOfficialTokenPricing(strings.NewReader(body), OfficialPricingGeminiURL)
	require.NoError(t, err)

	byModel := map[string]OfficialTokenPricing{}
	for _, entry := range entries {
		byModel[entry.Model] = entry
	}
	require.Contains(t, byModel, "gemini-4-carbon")
	require.Contains(t, byModel, "gemini-4-neon")
	require.Contains(t, byModel, "gemini-4-hydrogen")
	require.Contains(t, byModel, "gemini-3.8-flash")
	require.Contains(t, byModel, "gemini-2.5-pro")
	assert.NotContains(t, byModel, "gemini-2.5-flash-image")

	assert.Equal(t, 2.0, byModel["gemini-4-carbon"].InputUSDPerMTok)
	assert.Equal(t, 10.0, byModel["gemini-4-carbon"].OutputUSDPerMTok)
	require.NotNil(t, byModel["gemini-4-carbon"].CacheReadRatio)
	assert.InDelta(t, 0.05, *byModel["gemini-4-carbon"].CacheReadRatio, 1e-9)

	assert.Equal(t, 3.0, byModel["gemini-4-neon"].InputUSDPerMTok)
	assert.Equal(t, 15.0, byModel["gemini-4-neon"].OutputUSDPerMTok)
	require.NotNil(t, byModel["gemini-4-neon"].CacheReadRatio)
	assert.InDelta(t, 0.05, *byModel["gemini-4-neon"].CacheReadRatio, 1e-9)

	assert.Equal(t, 1.5, byModel["gemini-4-hydrogen"].InputUSDPerMTok)
	assert.Equal(t, 7.5, byModel["gemini-4-hydrogen"].OutputUSDPerMTok)
	require.NotNil(t, byModel["gemini-4-hydrogen"].CacheReadRatio)
	assert.InDelta(t, 0.05, *byModel["gemini-4-hydrogen"].CacheReadRatio, 1e-9)

	// Deprecation callout under gemini-2.5-pro must not overwrite gemini-3.8-flash pricing.
	assert.Equal(t, 0.75, byModel["gemini-3.8-flash"].InputUSDPerMTok)
	assert.Equal(t, 3.75, byModel["gemini-3.8-flash"].OutputUSDPerMTok)
	require.NotNil(t, byModel["gemini-3.8-flash"].CacheReadUSDPerMTok)
	assert.Equal(t, 0.075, *byModel["gemini-3.8-flash"].CacheReadUSDPerMTok)
	require.NotNil(t, byModel["gemini-3.8-flash"].CacheReadRatio)
	assert.InDelta(t, 0.1, *byModel["gemini-3.8-flash"].CacheReadRatio, 1e-9)
}

func TestConvertKimiOfficialPricingToRatioData(t *testing.T) {
	body := `
<DocTable
  rows={[
["kimi-k3", "1M tokens", <>{"$"}0.30</>, <>{"$"}3.00</>, <>{"$"}15.00</>, "1,048,576 tokens"],
]}
/>
`

	entries, err := ParseKimiOfficialTokenPricing(strings.NewReader(body), OfficialPricingKimiURL)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	entry := entries[0]
	assert.Equal(t, OfficialPricingProviderKimi, entry.Provider)
	assert.Equal(t, "kimi-k3", entry.Model)
	assert.Equal(t, OfficialPricingKimiURL, entry.SourceURL)
	assert.Equal(t, 3.0, entry.InputUSDPerMTok)
	assert.Equal(t, 15.0, entry.OutputUSDPerMTok)
	require.NotNil(t, entry.CacheReadUSDPerMTok)
	assert.Equal(t, 0.30, *entry.CacheReadUSDPerMTok)
	require.NotNil(t, entry.CacheReadRatio)
	assert.InDelta(t, 0.1, *entry.CacheReadRatio, 1e-12)

	converted, err := ConvertKimiOfficialPricingToRatioData(strings.NewReader(body))
	require.NoError(t, err)
	assert.Equal(t, 1.5, converted["model_ratio"].(map[string]any)["kimi-k3"])
	assert.Equal(t, 5.0, converted["completion_ratio"].(map[string]any)["kimi-k3"])
	assert.Equal(t, 0.1, converted["cache_ratio"].(map[string]any)["kimi-k3"])
}

func TestConvertGLMOfficialPricingToRatioData(t *testing.T) {
	body := `
# GLM-4.5

<Card><h3>GLM-4.5</h3></Card>
<Card><h3>GLM-4.5-Air</h3></Card>
<Card><h3>GLM-4.7</h3></Card>

API 调用价格低至**输入 0.8 元/百万 tokens，输出 2 元/百万 tokens**
`

	converted, err := ConvertGLMOfficialPricingToRatioData(strings.NewReader(body))
	require.NoError(t, err)

	modelRatio := converted["model_ratio"].(map[string]any)
	completionRatio := converted["completion_ratio"].(map[string]any)

	expectedRatio := 0.8 / ratio_setting.USD2RMB * float64(ratio_setting.USD) / 1000
	assert.Equal(t, roundOfficialRatioValue(expectedRatio), modelRatio["glm-4.5"])
	assert.Equal(t, roundOfficialRatioValue(expectedRatio), modelRatio["glm-4.5-air"])
	assert.Equal(t, 2.5, completionRatio["glm-4.5"])
	assert.NotContains(t, modelRatio, "glm-4.7")
}

func TestConvertOpenAIOfficialPricingIncludesCodex(t *testing.T) {
	body := `
<div data-content-switcher-pane data-value="standard">
<TextTokenPricingTables tier="standard" rows={[
  ["gpt-5-codex", 1.25, 0.125, 10],
]} />
</div>`

	converted, err := ConvertOpenAIOfficialPricingToRatioData(strings.NewReader(body))
	require.NoError(t, err)

	modelRatio := converted["model_ratio"].(map[string]any)
	completionRatio := converted["completion_ratio"].(map[string]any)
	cacheRatio := converted["cache_ratio"].(map[string]any)

	assert.Equal(t, 0.625, modelRatio["gpt-5-codex"])
	assert.Equal(t, 8.0, completionRatio["gpt-5-codex"])
	assert.Equal(t, 0.1, cacheRatio["gpt-5-codex"])
}

func TestParseOpenAIOfficialTokenPricingSupportsFourPriceColumns(t *testing.T) {
	body := `
<div data-content-switcher-pane data-value="standard">
<TextTokenPricingTables
  client:load
  tier="standard"
  rows={[
    ["gpt-5.6-sol", 5, 0.5, 6.25, 30],
    ["gpt-5.6-terra", 2.5, 0.25, 3.125, 15],
    ["gpt-5.6-luna", 1, 0.1, 1.25, 6],
    ["gpt-5.5 (<272K context length)", 5, 0.5, "-", 30],
    ["gpt-5.5-pro (<272K context length)", 30, "-", "-", 180],
    ["gpt-5.4-mini", 0.75, 0.075, "-", 4.5],
    ["gpt-5.2", 1.75, 0.175, 14],
    ["gpt-5-pro", 15, null, 120],
  ]}
/>
</div>
<div data-content-switcher-pane data-value="batch" hidden>
  <TextTokenPricingTables rows={[
    ["gpt-5.5 (<272K context length)", 2.5, 0.25, "-", 15],
  ]} />
</div>`

	entries, err := ParseOpenAIOfficialTokenPricing(strings.NewReader(body), OfficialPricingOpenAIURL)
	require.NoError(t, err)

	byModel := make(map[string]OfficialTokenPricing, len(entries))
	for _, entry := range entries {
		byModel[entry.Model] = entry
	}

	require.Contains(t, byModel, "gpt-5.6-sol")
	assert.Equal(t, 5.0, byModel["gpt-5.6-sol"].InputUSDPerMTok)
	assert.Equal(t, 30.0, byModel["gpt-5.6-sol"].OutputUSDPerMTok)
	require.NotNil(t, byModel["gpt-5.6-sol"].CacheReadUSDPerMTok)
	assert.Equal(t, 0.5, *byModel["gpt-5.6-sol"].CacheReadUSDPerMTok)

	require.Contains(t, byModel, "gpt-5.6-terra")
	assert.Equal(t, 2.5, byModel["gpt-5.6-terra"].InputUSDPerMTok)
	assert.Equal(t, 15.0, byModel["gpt-5.6-terra"].OutputUSDPerMTok)
	require.NotNil(t, byModel["gpt-5.6-terra"].CacheReadUSDPerMTok)
	assert.Equal(t, 0.25, *byModel["gpt-5.6-terra"].CacheReadUSDPerMTok)

	require.Contains(t, byModel, "gpt-5.6-luna")
	assert.Equal(t, 1.0, byModel["gpt-5.6-luna"].InputUSDPerMTok)
	assert.Equal(t, 6.0, byModel["gpt-5.6-luna"].OutputUSDPerMTok)
	require.NotNil(t, byModel["gpt-5.6-luna"].CacheReadUSDPerMTok)
	assert.Equal(t, 0.1, *byModel["gpt-5.6-luna"].CacheReadUSDPerMTok)

	converted, err := ConvertOfficialTokenPricingToRatioData([]OfficialTokenPricing{
		byModel["gpt-5.6-sol"],
		byModel["gpt-5.6-terra"],
		byModel["gpt-5.6-luna"],
	})
	require.NoError(t, err)
	modelRatio := converted["model_ratio"].(map[string]any)
	completionRatio := converted["completion_ratio"].(map[string]any)
	cacheRatio := converted["cache_ratio"].(map[string]any)
	assert.Equal(t, 2.5, modelRatio["gpt-5.6-sol"])
	assert.Equal(t, 1.25, modelRatio["gpt-5.6-terra"])
	assert.Equal(t, 0.5, modelRatio["gpt-5.6-luna"])
	assert.Equal(t, 6.0, completionRatio["gpt-5.6-sol"])
	assert.Equal(t, 6.0, completionRatio["gpt-5.6-terra"])
	assert.Equal(t, 6.0, completionRatio["gpt-5.6-luna"])
	assert.Equal(t, 0.1, cacheRatio["gpt-5.6-sol"])
	assert.Equal(t, 0.1, cacheRatio["gpt-5.6-terra"])
	assert.Equal(t, 0.1, cacheRatio["gpt-5.6-luna"])

	require.Contains(t, byModel, "gpt-5.5")
	assert.Equal(t, 5.0, byModel["gpt-5.5"].InputUSDPerMTok)
	assert.Equal(t, 30.0, byModel["gpt-5.5"].OutputUSDPerMTok)
	require.NotNil(t, byModel["gpt-5.5"].CacheReadUSDPerMTok)
	assert.Equal(t, 0.5, *byModel["gpt-5.5"].CacheReadUSDPerMTok)

	require.Contains(t, byModel, "gpt-5.5-pro")
	assert.Equal(t, 30.0, byModel["gpt-5.5-pro"].InputUSDPerMTok)
	assert.Equal(t, 180.0, byModel["gpt-5.5-pro"].OutputUSDPerMTok)
	assert.Nil(t, byModel["gpt-5.5-pro"].CacheReadUSDPerMTok)

	require.Contains(t, byModel, "gpt-5.4-mini")
	assert.Equal(t, 0.75, byModel["gpt-5.4-mini"].InputUSDPerMTok)
	assert.Equal(t, 4.5, byModel["gpt-5.4-mini"].OutputUSDPerMTok)

	require.Contains(t, byModel, "gpt-5.2")
	assert.Equal(t, 1.75, byModel["gpt-5.2"].InputUSDPerMTok)
	assert.Equal(t, 14.0, byModel["gpt-5.2"].OutputUSDPerMTok)

	require.Contains(t, byModel, "gpt-5-pro")
	assert.Equal(t, 15.0, byModel["gpt-5-pro"].InputUSDPerMTok)
	assert.Equal(t, 120.0, byModel["gpt-5-pro"].OutputUSDPerMTok)
	assert.Nil(t, byModel["gpt-5-pro"].CacheReadUSDPerMTok)
}

func TestParseOpenAIOfficialTokenPricingMarkdownStandardTable(t *testing.T) {
	body := `
# Pricing

### Standard pricing data

| Model | Short context input | Short context cached input | Short context cache writes | Short context output | Long context input | Long context cached input | Long context cache writes | Long context output |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| gpt-5.6-sol | $5.00 | $0.50 | $6.25 | $30.00 | $10.00 | $1.00 | $12.50 | $45.00 |
| gpt-5.6-terra | $2.00 | $0.20 | $2.50 | $12.00 | $4.00 | $0.40 | $5.00 | $18.00 |
| gpt-5.6-luna | $0.20 | $0.02 | $0.25 | $1.20 | $0.40 | $0.04 | $0.50 | $1.80 |
| gpt-5.4-mini | $0.75 | $0.075 | - | $4.50 | - | - | - | - |

### Batch pricing data

| Model | Short context input | Short context cached input | Short context cache writes | Short context output |
| --- | --- | --- | --- | --- |
| gpt-5.6-sol | $2.50 | $0.25 | $3.125 | $15.00 |
`

	entries, err := ParseOpenAIOfficialTokenPricing(strings.NewReader(body), OfficialPricingOpenAIURL)
	require.NoError(t, err)

	byModel := make(map[string]OfficialTokenPricing, len(entries))
	for _, entry := range entries {
		byModel[entry.Model] = entry
	}

	require.Contains(t, byModel, "gpt-5.6-sol")
	assert.Equal(t, 5.0, byModel["gpt-5.6-sol"].InputUSDPerMTok)
	assert.Equal(t, 30.0, byModel["gpt-5.6-sol"].OutputUSDPerMTok)
	require.NotNil(t, byModel["gpt-5.6-sol"].CacheReadUSDPerMTok)
	assert.Equal(t, 0.5, *byModel["gpt-5.6-sol"].CacheReadUSDPerMTok)
	require.NotNil(t, byModel["gpt-5.6-sol"].CacheWriteUSDPerMTok)
	assert.Equal(t, 6.25, *byModel["gpt-5.6-sol"].CacheWriteUSDPerMTok)

	require.Contains(t, byModel, "gpt-5.6-terra")
	assert.Equal(t, 2.0, byModel["gpt-5.6-terra"].InputUSDPerMTok)
	assert.Equal(t, 12.0, byModel["gpt-5.6-terra"].OutputUSDPerMTok)
	require.NotNil(t, byModel["gpt-5.6-terra"].CacheReadUSDPerMTok)
	assert.Equal(t, 0.2, *byModel["gpt-5.6-terra"].CacheReadUSDPerMTok)

	require.Contains(t, byModel, "gpt-5.6-luna")
	assert.Equal(t, 0.2, byModel["gpt-5.6-luna"].InputUSDPerMTok)
	assert.Equal(t, 1.2, byModel["gpt-5.6-luna"].OutputUSDPerMTok)
	require.NotNil(t, byModel["gpt-5.6-luna"].CacheReadUSDPerMTok)
	assert.Equal(t, 0.02, *byModel["gpt-5.6-luna"].CacheReadUSDPerMTok)

	// Batch rows must not override standard.
	assert.Equal(t, 5.0, byModel["gpt-5.6-sol"].InputUSDPerMTok)

	converted, err := ConvertOfficialTokenPricingToRatioData([]OfficialTokenPricing{
		byModel["gpt-5.6-sol"],
		byModel["gpt-5.6-terra"],
		byModel["gpt-5.6-luna"],
	})
	require.NoError(t, err)
	modelRatio := converted["model_ratio"].(map[string]any)
	completionRatio := converted["completion_ratio"].(map[string]any)
	cacheRatio := converted["cache_ratio"].(map[string]any)
	createCacheRatio := converted["create_cache_ratio"].(map[string]any)
	assert.Equal(t, 2.5, modelRatio["gpt-5.6-sol"])
	assert.Equal(t, 1.0, modelRatio["gpt-5.6-terra"])
	assert.Equal(t, 0.1, modelRatio["gpt-5.6-luna"])
	assert.Equal(t, 6.0, completionRatio["gpt-5.6-sol"])
	assert.Equal(t, 6.0, completionRatio["gpt-5.6-terra"])
	assert.Equal(t, 6.0, completionRatio["gpt-5.6-luna"])
	assert.Equal(t, 0.1, cacheRatio["gpt-5.6-sol"])
	assert.Equal(t, 0.1, cacheRatio["gpt-5.6-terra"])
	assert.Equal(t, 0.1, cacheRatio["gpt-5.6-luna"])
	assert.Equal(t, 1.25, createCacheRatio["gpt-5.6-sol"])
	assert.Equal(t, 1.25, createCacheRatio["gpt-5.6-terra"])
	assert.Equal(t, 1.25, createCacheRatio["gpt-5.6-luna"])
}

func TestMergePreservedOfficialPricingRowsKeepsFailedProviderCatalog(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)

	const (
		freshLastConfirmedAt = int64(12345)
		staleLastConfirmedAt = int64(67890)
	)

	require.NoError(t, model.DB.Create(&model.OfficialModelPrice{
		Provider:        OfficialPricingProviderOpenAI,
		ModelName:       "gpt-preserved-failed-provider",
		SourceURL:       OfficialPricingOpenAIURL,
		ModelRatio:      1.25,
		CompletionRatio: 6,
		Active:          true,
		LastConfirmedAt: freshLastConfirmedAt,
	}).Error)
	require.NoError(t, model.DB.Create(&model.OfficialModelPrice{
		Provider:        OfficialPricingProviderOpenAI,
		ModelName:       "gpt-stale-failed-provider",
		SourceURL:       OfficialPricingOpenAIURL,
		ModelRatio:      1.5,
		CompletionRatio: 6,
		Active:          true,
		Stale:           true,
		LastConfirmedAt: staleLastConfirmedAt,
	}).Error)
	require.NoError(t, model.DB.Create(&model.OfficialModelPrice{
		Provider:        OfficialPricingProviderClaude,
		ModelName:       "claude-should-not-preserve",
		SourceURL:       OfficialPricingClaudeURL,
		ModelRatio:      1.5,
		CompletionRatio: 5,
		Active:          true,
	}).Error)

	fresh := []model.OfficialModelPrice{{
		Provider:        OfficialPricingProviderClaude,
		ModelName:       "claude-fresh-ok",
		SourceURL:       OfficialPricingClaudeURL,
		ModelRatio:      2.5,
		CompletionRatio: 5,
	}}
	result := &OfficialPricingSyncResult{}
	merged, err := mergeOfficialPricingRows("op_test_merge", fresh, map[string]string{
		OfficialPricingProviderOpenAI: "openai source unavailable",
	}, result)
	require.NoError(t, err)

	byName := make(map[string]model.OfficialModelPrice, len(merged))
	for _, row := range merged {
		byName[row.ModelName] = row
	}
	require.Contains(t, byName, "claude-fresh-ok")
	require.Contains(t, byName, "gpt-preserved-failed-provider")
	require.Contains(t, byName, "gpt-stale-failed-provider")
	require.NotContains(t, byName, "claude-should-not-preserve")
	freshPreserved := byName["gpt-preserved-failed-provider"]
	assert.Equal(t, "op_test_merge", freshPreserved.SnapshotID)
	assert.Equal(t, int64(0), freshPreserved.ID)
	assert.True(t, freshPreserved.Active)
	assert.False(t, freshPreserved.Stale)
	assert.Equal(t, freshLastConfirmedAt, freshPreserved.LastConfirmedAt)
	stalePreserved := byName["gpt-stale-failed-provider"]
	assert.True(t, stalePreserved.Stale)
	assert.Equal(t, staleLastConfirmedAt, stalePreserved.LastConfirmedAt)
	assert.Equal(t, 2, result.CarriedCount)
	assert.Equal(t, 1, result.StaleCount)
}

func TestMergeOfficialPricingRowsMarksEnabledMissingModelsStaleAndClearsOnReappearance(t *testing.T) {
	setupOfficialMetadataServiceTestDB(t)

	const modelName = "gpt-stale-lifecycle"
	const lastConfirmedAt = int64(12345)
	require.NoError(t, model.DB.Create(&model.Channel{
		Id:     801,
		Key:    "stale-pricing-key",
		Name:   "stale-pricing-channel",
		Status: common.ChannelStatusEnabled,
	}).Error)
	require.NoError(t, model.DB.Create(&model.Ability{
		Group:     "default",
		Model:     modelName,
		ChannelId: 801,
		Enabled:   true,
	}).Error)
	require.NoError(t, model.DB.Create(&model.OfficialModelPrice{
		Provider:        OfficialPricingProviderOpenAI,
		ModelName:       modelName,
		SourceURL:       OfficialPricingOpenAIURL,
		ModelRatio:      1.25,
		CompletionRatio: 6,
		Active:          true,
		LastConfirmedAt: lastConfirmedAt,
	}).Error)

	staleResult := &OfficialPricingSyncResult{}
	staleRows, err := mergeOfficialPricingRows("op_stale", []model.OfficialModelPrice{{
		Provider:        OfficialPricingProviderClaude,
		ModelName:       "claude-fresh",
		SourceURL:       OfficialPricingClaudeURL,
		ModelRatio:      2,
		CompletionRatio: 5,
	}}, nil, staleResult)
	require.NoError(t, err)
	require.Len(t, staleRows, 2)
	assert.Equal(t, 1, staleResult.FreshCount)
	assert.Equal(t, 1, staleResult.CarriedCount)
	assert.Equal(t, 1, staleResult.StaleCount)
	assert.Zero(t, staleResult.RemovedCount)

	var staleRow model.OfficialModelPrice
	for _, row := range staleRows {
		if row.ModelName == modelName {
			staleRow = row
		}
	}
	assert.True(t, staleRow.Stale)
	assert.Equal(t, lastConfirmedAt, staleRow.LastConfirmedAt)
	assert.Equal(t, 1.25, staleRow.ModelRatio)
	require.NoError(t, model.ReplaceActiveOfficialPricing("op_stale", "test", staleRows))

	freshResult := &OfficialPricingSyncResult{}
	freshRows, err := mergeOfficialPricingRows("op_fresh", []model.OfficialModelPrice{{
		Provider:        OfficialPricingProviderOpenAI,
		ModelName:       modelName,
		SourceURL:       OfficialPricingOpenAIURL,
		ModelRatio:      2.5,
		CompletionRatio: 6,
		LastConfirmedAt: 23456,
	}}, nil, freshResult)
	require.NoError(t, err)
	require.Len(t, freshRows, 1)
	assert.False(t, freshRows[0].Stale)
	assert.Equal(t, int64(23456), freshRows[0].LastConfirmedAt)
	assert.Equal(t, 2.5, freshRows[0].ModelRatio)
	assert.Equal(t, 1, freshResult.FreshCount)
	assert.Zero(t, freshResult.CarriedCount)
	assert.Zero(t, freshResult.StaleCount)
	assert.Equal(t, 1, freshResult.RemovedCount)
}

func TestConvertXAIOfficialPricingToRatioData(t *testing.T) {
	body := `
| Model | Context | Input / 1M tokens | Output / 1M tokens |
| --- | --- | --- | --- |
| grok-4.3 | 1M | $1.25 | $2.50 |
| grok-build-0.1 | 256k | $1.00 | $2.00 |
`

	converted, err := ConvertXAIOfficialPricingToRatioData(strings.NewReader(body))
	require.NoError(t, err)

	modelRatio := converted["model_ratio"].(map[string]any)
	completionRatio := converted["completion_ratio"].(map[string]any)

	assert.Equal(t, 0.625, modelRatio["grok-4.3"])
	assert.Equal(t, 2.0, completionRatio["grok-4.3"])
	assert.Equal(t, 0.5, modelRatio["grok-build-0.1"])
}

func TestConvertDeepSeekOfficialPricingToRatioData(t *testing.T) {
	body := `
**- MODEL deepseek-v4-flash(1) deepseek-v4-pro
- BASE URL (OpenAI Format) https://api.deepseek.com
- PRICING 1M INPUT TOKENS (CACHE HIT) $0.0028 $0.003625
- 1M INPUT TOKENS (CACHE MISS) $0.14 $0.435
- 1M OUTPUT TOKENS $0.28 $0.87**

(1) The model names ` + "`deepseek-chat`" + ` and ` + "`deepseek-reasoner`" + ` correspond to deepseek-v4-flash.
`

	converted, err := ConvertDeepSeekOfficialPricingToRatioData(strings.NewReader(body))
	require.NoError(t, err)

	modelRatio := converted["model_ratio"].(map[string]any)
	completionRatio := converted["completion_ratio"].(map[string]any)
	cacheRatio := converted["cache_ratio"].(map[string]any)

	expectedFlashRatio := 0.14 * float64(ratio_setting.USD) / 1000
	expectedProRatio := 0.435 * float64(ratio_setting.USD) / 1000
	assert.Equal(t, roundOfficialRatioValue(expectedFlashRatio), modelRatio["deepseek-v4-flash"])
	assert.Equal(t, roundOfficialRatioValue(expectedFlashRatio), modelRatio["deepseek-chat"])
	assert.Equal(t, roundOfficialRatioValue(expectedFlashRatio), modelRatio["deepseek-reasoner"])
	assert.Equal(t, roundOfficialRatioValue(expectedProRatio), modelRatio["deepseek-v4-pro"])
	assert.Equal(t, 2.0, completionRatio["deepseek-v4-flash"])
	assert.Equal(t, 2.0, completionRatio["deepseek-v4-pro"])
	assert.Equal(t, roundOfficialRatioValue(0.0028/0.14), cacheRatio["deepseek-v4-flash"])
	assert.Equal(t, roundOfficialRatioValue(0.003625/0.435), cacheRatio["deepseek-v4-pro"])
}
