# dmit3 Catalog/Pricing Baseline Audit

- captured_at_utc: `2026-07-25T14:51:45Z`
- environment: dmit3 / SSH alias `vps` / host `www` / `69.63.218.164`
- app_root: `/opt/apps/newapi-local`
- compose_project: `newapi-local`
- db_dialect: PostgreSQL 15 (`new-api`)
- query_version: `catalog-pricing-baseline-v1`
- secrets: none (no DSN/password/token captured)

## Runtime identity

| Field | Value |
| --- | --- |
| Container | `newapi-app` |
| Status/Health | running / healthy |
| Container Config.Image | `newapi-local/new-api:providers-dragfix-20260724` |
| `.env NEW_API_IMAGE` | `newapi-local/new-api:opus5-sync-20260725` |
| Note | Binary hotfix for Opus 5 / fresh one-click sync was applied earlier the same day; Config.Image may lag the committed hotfix tag. Treat runtime behavior + DB as source of truth for this audit. |

## Metric counts

| Metric | Value |
| ---: | ---: |
| models_total | 180 |
| models_sync_official | 154 |
| models_manual_meta | 26 |
| active_official_prices | 145 |
| stale_active_prices | 0 |
| snapshots_total | 47 |
| snapshots_succeeded | 44 |
| snapshots_failed | 3 |
| overrides_total | 2626 |
| overrides_legacy_option | 2608 |
| overrides_model_metadata | 18 |
| overrides_admin | 0 |
| overrides_with_model | 52 |
| overrides_without_model | 2576 |
| enabled_ability_models | 53 |
| ability_without_model_meta | 13 |
| vendors_total | 17 |

### Active official prices by provider

| Provider | Active rows |
| --- | ---: |
| claude | 51 |
| openai | 45 |
| gemini | 27 |
| xai | 12 |
| glm | 5 |
| deepseek | 4 |
| kimi | 1 |
| **sum** | **145** |

### Latest sync pointers

| Field | Value |
| --- | --- |
| latest_snapshot | `op_1784986687106870792\|succeeded\|145` |
| latest_official_pricing_task | succeeded around snapshot activation time |

## Interpretation vs plan draft

| Observation | Interpretation |
| --- | --- |
| 145 active official prices | Catalog SSOT is populated and healthy after Opus 5 fix |
| 2626 overrides / 2576 orphan | Pricing list pollution; cleanup is Phase 6 only after dry-run |
| 52 overrides with models | Real manual-price candidates to preserve |
| 13 routable models without registry meta | Registry gap, not automatic delete signal |
| 0 admin-origin overrides | Current manuals mostly legacy_option / model_metadata |
| 3 historical failed snapshots | Early Gemini parser failures; latest path is succeeded |

## Local worktree baseline (same session)

| Field | Value |
| --- | --- |
| git_head | `65f200cb61b4c477972d3f1e6aefbd72b6c089d5` |
| status_short_sha256 | `1d5e86badf8c3c782e1ab2efe2785f657d7e153f447c6870d6944e49b6d2045a` |

Owned dirty files for this initiative (include):

- `service/official_pricing.go`
- `controller/model_sync.go`
- `controller/model_sync_test.go`
- `controller/ratio_sync_test.go`
- `service/http_client.go`
- `relay/channel/claude/constants.go`
- `relay/channel/claude/relay-claude.go`
- `relay/claude_handler.go`
- `setting/ratio_setting/model_ratio.go`
- `setting/ratio_setting/cache_ratio.go`

Excluded unrelated dirty file:

- `web/default/src/features/channels/provider-groups.tsx`

## Safety

- This artifact is read-only evidence.
- Do **not** delete overrides, models, abilities, or snapshots based on this file alone.
- Phase 6 cleanup requires a separate dry-run candidate list with hashes and backup.
