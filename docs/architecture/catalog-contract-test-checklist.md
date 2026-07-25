# Catalog / Pricing Contract Test Checklist

Must stay green while implementing Phases 3–7.

## Offline fixtures

Path: `service/testdata/official-pricing/<provider>/{success,empty}.*`

Providers: `openai`, `claude`, `gemini`, `xai`, `glm`, `deepseek`, `kimi`

## Must-green packages / patterns

```bash
go test ./service -run 'TestCatalogFixtures_|TestMergeOfficialPricingRows|TestMergePreserved|TestOfficialModelMetadata|TestManualPricing|TestSaveModelPricing|TestConvert.*Official' -count=1
go test ./controller -run 'TestSyncUpstream|TestConvertClaudeOfficial|TestCreateModelMeta|TestUpdateModelMeta' -count=1
go test ./model -run 'TestModelResolveAuthorityLevel|Test.*Pricing' -count=1
```

## Existing contracts (do not weaken)

| Contract | Location |
| --- | --- |
| Failed provider carry-forward | `TestMergePreservedOfficialPricingRowsKeepsFailedProviderCatalog` |
| Routable missing → stale; reappear → fresh | `TestMergeOfficialPricingRowsMarksEnabledMissingModelsStaleAndClearsOnReappearance` |
| Non-routable missing → remove | `TestMergeOfficialPricingRowsRemovesNonRoutableMissingModels` |
| Manual survives official refresh | `TestManualPricingSurvivesStaleOfficialRuntimeRefresh` |
| Metadata sync respects `sync_official=0` | `TestOfficialModelMetadataSyncPreservesExistingModelOptedOutOfOfficialSync` |
| One-click offline fallback | `TestSyncUpstreamModelsUsesSeededOfficialPricingRows` |
| Claude Opus 5 parse | fixture + `TestConvertClaudeOfficialPricingToRatioData` |

## Phase 3 reserved (explicit skip OK)

- `TestCatalogSyncModes_Phase3Contracts/full`
- `TestCatalogSyncModes_Phase3Contracts/pricing-only`
- `TestCatalogSyncModes_Phase3Contracts/metadata-only`
- `TestCatalogSyncModes_Phase3Contracts/dry-run`

When implementing SyncService, replace skips with real assertions. Never delete the mode names.
