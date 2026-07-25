# Catalog & Pricing Ops Runbook

## Canonical APIs

| Action | Endpoint | Auth |
| --- | --- | --- |
| Full sync (async task) | `POST /api/catalog/sync` body `{"mode":"full"}` | Root |
| Dry-run diff | `POST /api/catalog/diff` | Admin |
| Status | `GET /api/catalog/status` | Admin |
| Sources | `GET /api/catalog/sources` | Admin |
| Orphan override dry-run | `GET /api/catalog/orphan-overrides` | Root |
| Orphan override apply | `POST /api/catalog/orphan-overrides/cleanup` | Root |

Apply cleanup body:

```json
{
  "apply": true,
  "confirm_token": "DELETE_ORPHAN_OVERRIDES",
  "include_all_origins": false
}
```

## Feature flags

| Env | Default | Meaning |
| --- | --- | --- |
| `CATALOG_SYNC_V2_ENABLED` | `true` | Use `RunCatalogSync` orchestrator |
| `OFFICIAL_PRICING_SYNC_TASK_ENABLED` | `true` | Scheduled official sync task |

## Authority

`Manual > Official (including stale) > Fallback > Unpriced`

`sync_official` only controls metadata overwrite.

## Failure / rollback

1. Sync failed before activation: previous active snapshot remains.
2. Snapshot committed, runtime refresh failed: status `committed_reconciliation_pending`; retry refresh only.
3. Bad snapshot already active: re-run a known good sync or restore previous image; do not delete snapshot history.
4. Orphan cleanup: always dry-run first; require confirm token; keep DB backup.

## Local acceptance before deploy

```bash
go test ./service ./controller ./model -count=1 -run 'Test(SyncService|Catalog|Official|ModelPricing|SyncUpstream|ConvertClaude|Merge|Orphan)'
cd web/default && bun run build
```

## Production checks after deploy

1. `GET /api/status` success
2. `GET /api/catalog/status` shows active snapshot and provider counts
3. `POST /api/catalog/diff` returns dry-run without changing counts
4. Confirm `claude-opus-5` present in active official prices / models when Claude source healthy
