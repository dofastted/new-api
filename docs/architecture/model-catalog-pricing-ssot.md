# Model Catalog & Pricing SSOT

Status: Accepted for implementation baseline  
Plan: `plan/2026-07-25_22-36-23-unify-model-catalog-pricing-sync.md`  
Created: 2026-07-25  
Owner (draft): engineering session implementing Phase 1  

This document freezes terminology, authority order, snapshot rules, permissions, alias policy, and endpoint deprecation for the catalog/pricing unification work. Runtime behavior must not change until later phases land behind these contracts.

## 1. Terms

| Term | Definition | Source of truth | Not source of truth |
| --- | --- | --- | --- |
| Catalog Model | Model ID discovered from official provider pricing sources | Active `official_model_prices` under the active `official_pricing_snapshots` row | `models`, abilities, option maps, third-party `/api/pricing` |
| Registry Model | Business metadata row shown/managed in admin model UI | Non-deleted `models` | Price authority, routability |
| Routable Model | Model that can be selected by a live channel | Enabled `abilities` + enabled channel / provider-group membership | Catalog/Registry/price authority |
| Manual Price | Admin-owned price that must beat official | `model_pricing_overrides` | `models.pricing_config`, ratio compare UI result |
| Official Price | Provider-published price currently active in catalog | Active official price row (including `stale=true`) | Fallback hardcodes |
| Fallback Price | Versioned built-in compatibility default | `setting/ratio_setting` defaults | Automatic catalog or manual price |
| Runtime Pricing Snapshot | Immutable in-memory view used by billing/UI helpers | Built only by `RefreshPricingRuntime` / revision reload from DB SSOT | Ad-hoc map merges in callers |

### 1.1 Canonical vs alias

- Adapters emit one `canonical_model_name` plus zero or more aliases.
- Catalog rows and manual overrides must remain explainable for every alias hit.
- Exact-name manual override on an alias beats a manual override only on the canonical name.
- Claude/DeepSeek hard-coded expansions and `ratio_setting.PricingAliases` must converge into one alias registry; they must not keep evolving independently after Phase 5.

## 2. Authority matrix

Frozen resolve order for a request model name:

1. Normalize name and expand canonical/alias candidates.
2. If a valid `model_pricing_overrides` row matches (exact alias manual preferred over canonical manual) → `authority=manual`.
3. Else if an active official row matches (including stale) → `authority=official`.
4. Else if built-in fallback exists → `authority=fallback`.
5. Else → `authority=unpriced` / not configured.

Additional rules:

- **Manual > Official (including stale) > Fallback > Unpriced**.
- `sync_official` controls **metadata overwrite only**, never price authority.
- Provider-group / user-group ratios apply **after** base price resolution and are not catalog/manual SSOT.
- This plan does **not** switch token models to “missing official price => hard reject”. Existing `AcceptUnsetRatioModel` behavior remains until a separate product decision.

### 2.1 Intentional non-goals for Phase 1

| Topic | Decision | Notes |
| --- | --- | --- |
| Strict unpriced reject for token models | Deferred | Product decision; not part of SyncService refactor |
| Delete channels/abilities during cleanup | Forbidden | Cleanup only targets confirmed orphan overrides / docs noise |
| Third-party price as catalog authority | Forbidden | Compare-only after Phase 5/7 |

## 3. Snapshot state machine

A sync run may fetch/parse many sources, but only one commit may activate a new active snapshot.

Must **not** activate a new snapshot when:

- all sources fail
- total usable rows are empty
- duplicate canonical ID conflicts remain unresolved
- illegal / negative / NaN prices are present
- provider fresh-count drop is marked `suspect` and not explicitly approved

Partial success:

- may activate
- failed providers must **carry forward** previous active rows for that provider
- run result must expose per-provider errors; never report “provider deleted all models” for a fetch failure

Removal / stale:

- model disappears from a successful provider and is still routable → keep as `stale`
- model reappears → clear stale
- model disappears and is not routable → may be removed from the new active snapshot

Manual overrides:

- never overwritten by snapshot activation
- never created by recurring official sync
- `MigrateModelPricingOverridesFromLegacy` must leave the hot path (Phase 3+)

Commit / runtime boundary:

- DB commit success + runtime refresh failure ⇒ task status `committed_reconciliation_pending`
- retry may only rebuild runtime; it must not re-fetch or re-activate

### 3.1 Suspect drop gate

If a provider’s fresh row count drops by **more than 50%** versus that provider’s previous successful count:

- mark provider result `suspect`
- default action: carry forward previous provider rows
- require explicit approval to accept the drop
- threshold may be retuned after two weeks of production observation

## 4. Permissions

| Action | Target | Permission now | Target steady state |
| --- | --- | --- | --- |
| Trigger full catalog sync | write | Root (and current Admin-compatible endpoints during migration window) | Root only |
| Dry-run / diff | read | Admin+ | Admin+ |
| Status / source health | read | Admin+ | Admin+ |
| Edit/restore/ack manual price | write | Root | Root |
| Compare third-party / upstream ratios | read | Root/Admin as today | Admin+ read-only, no apply |

Compatibility window:

- Old Admin one-click model sync remains until Phase 7 UI cutover.
- Formal permission tightening release is recorded in the deprecation table below.

## 5. Schema evolution rules

Prefer additive, backward-compatible changes:

1. Add fields to official price rows / snapshot metadata when needed:
   - `canonical_model_name` (if not already derivable)
   - source hash / provider result metadata
2. Do not duplicate price meaning across tables.
3. Old rows without new columns must remain readable.
4. `models.pricing_config` becomes a projection only; price decisions use resolver SSOT.

## 6. Legacy endpoint deprecation table

| Current endpoint / UI | Current role | Target role | Replacement | Earliest remove |
| --- | --- | --- | --- | --- |
| `POST /api/models/sync_upstream` | One-click model metadata sync (now fresh official) | Compatibility proxy → catalog full sync | `POST /api/catalog/sync?mode=full` | After Phase 7 UI cutover + 1 release |
| `GET /api/models/sync_upstream/preview` | Preview missing/conflicts | Compatibility proxy → catalog dry-run/diff | `POST /api/catalog/diff` | After Phase 7 |
| `POST /api/system_tasks/official-pricing-sync` | Enqueue official pricing task | Compatibility proxy | `POST /api/catalog/sync` | After Phase 7 |
| `POST /api/model-pricing/calibrate` | Official sync + fallback reset | Keep semantics; implement via SyncService calibrate mode | `POST /api/catalog/sync` + calibrate flag | Keep path; internals only |
| `GET /api/model-pricing/` | List effective prices | Keep; must use PricingResolver | same | Keep |
| `PUT /api/model-pricing/` | Manual upsert/restore/ack | Keep; never official write | same | Keep |
| `GET /api/ratio_sync/channels` | List compare sources incl. official presets | Compare source registry only | `GET /api/catalog/sources` + compare config | After Phase 7 |
| `POST /api/ratio_sync/fetch` | Fetch upstream ratios / official pages for apply UI | Read-only compare | `POST /api/catalog/diff` or compare API | Apply path removed in Phase 5/7 |
| Models Sync Wizard locale/source third-party UX | Misleading multi-source wizard | Official catalog sync UX | Catalog console | Phase 7 |
| Upstream Ratio Sync “Apply” | Can write manual/effective prices from compare | Removed | Compare Only panel | Phase 5 backend + Phase 7 UI |
| `POST /api/option/rest_model_ratio` | Legacy reset entry | Proxy/alias to calibrate | calibrate / catalog sync | After Phase 7 |

Deprecation headers (Phase 3+):

- `Deprecation: true`
- `Sunset: <target release or date>`
- `Link: <replacement docs/api>`

## 7. Worktree baseline ownership (2026-07-25)

Git HEAD at Phase 1 start: `65f200cb61b4c477972d3f1e6aefbd72b6c089d5`

| Path | Owner decision | Include in catalog baseline? |
| --- | --- | --- |
| `service/official_pricing.go` | Opus 5 mapping + metadata fresh sync | **Yes** — required production fix |
| `controller/model_sync.go` / `model_sync_test.go` | One-click uses fresh official sync | **Yes** |
| `service/http_client.go` | Test HTTP client setter for offline contracts | **Yes** |
| `controller/ratio_sync_test.go` | Claude Opus 5 fixture coverage | **Yes** |
| `relay/channel/claude/*`, `relay/claude_handler.go` | Opus 5 effort/variants support | **Yes** (routing support, not pricing SSOT) |
| `setting/ratio_setting/model_ratio.go`, `cache_ratio.go` | Opus 5 fallback ratios | **Yes** (fallback layer only) |
| `web/default/src/features/channels/provider-groups.tsx` | Unrelated UI dirty file | **No** — do not touch in this initiative |
| `plan/2026-07-25_22-36-23-unify-model-catalog-pricing-sync.md` | Plan artifact | Docs only |

Implementation branches must start from this confirmed baseline and must not reset/checkout away these owner decisions.

## 8. Production baseline pointer

Read-only audit artifact:

- `docs/architecture/audits/2026-07-25_dmit3-catalog-pricing-baseline.md`

Summary at capture time:

- models=180
- active official prices=145
- overrides=2626 (orphan without model=2576)
- enabled ability models=53 (13 missing registry meta)

No cleanup may run from Phase 1 numbers alone.

## 9. Open items

| Item | Status | Owner | Deadline | Blocking Phase 3? |
| --- | --- | --- | --- | --- |
| Strict unpriced reject for token models | Deferred / non-blocking | Product + Billing | After Phase 7 or separate ADR | No |
| Suspect drop threshold 50% retune | Accepted default | Operations | +14 days after Phase 3 prod | No |
| Formal Root-only cutover release ID | Accepted direction; exact tag TBD | Backend | Phase 7 release notes | No |
| Multi-owner ADR signatures | Pending human review | Backend / Billing / Frontend / Ops | Before Phase 3 merge | **Yes** for production cutover; not for writing Phase 2 tests |

## 10. Acceptance for Phase 1

- This file exists and freezes Manual > Official > Fallback > Unpriced.
- Alias, partial failure, stale, suspect drop, and permission rules are explicit.
- Endpoint deprecation table is complete enough for Phase 3 compatibility proxies.
- Worktree ownership recorded; unrelated dirty files excluded.
- Production baseline artifact captured without secrets.
