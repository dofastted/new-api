---
mode: plan
task: 统一模型目录与定价同步架构
created_at: "2026-07-25T22:36:23+08:00"
complexity: complex
---

# Plan: 统一模型目录与定价同步架构

## Goal
- 将官方模型目录、官方价格、手动价格、运行时计费和管理端展示收敛为可解释、可测试、可回滚的一套架构。
- 最后一次成功激活的 Official Catalog Snapshot 成为“自动发现的模型 ID、canonical/alias 关系和官方价格”的唯一事实源（SSOT）；任意第三方 `/api/pricing`、旧 option map、`models.pricing_config` 和 ability 均不得成为自动权威写源。
- `model_pricing_overrides` 成为手动价格唯一持久化事实源；整个迁移保持 `Manual > Official（包含 stale）> Fallback > Unpriced`，不静默改变 provider-group `UsageRatio`、订阅扣费、`AcceptUnsetRatioModel` 或现有结算公式。
- 一键同步、定时任务、手动官方同步、校准和 dry-run/diff 复用同一 `SyncService`；管理端列表、模型 API 投影和运行时计费复用同一 `PricingResolver`。
- 将 `ratio_sync` 降级为真正的端到端只读对比：后端不提供写入语义，前端不再把对比结果转换成 `PUT /api/model-pricing/` 的 manual override。
- 通过可重复 dry-run、带哈希清单的受控 apply 和可回灌备份清理生产孤儿 override；先在 dmit3 灰度，再推广到 hostdzire。

## Scope
- In:
  - `service/official_pricing.go` 的官方源抓取、解析、快照激活、元数据协调、遗留迁移和 runtime refresh 职责拆分。
  - `service/model_pricing.go`、`model/model_pricing_override.go`、`model/official_pricing.go`、`setting/ratio_setting` 与计费调用方的统一解析契约。
  - `controller/model_sync.go`、`controller/model_pricing.go`、`controller/system_task*.go`、`controller/ratio_sync.go` 与 `router/api-router.go` 的 API 收敛和兼容代理。
  - 官方源 adapter、canonical model ID、alias/variant、vendor 映射、部分失败、stale 和异常降量保护。
  - `models` Registry、active ability、近 90 天消费日志和 `model_pricing_overrides` 的生产数据审计/清理工具与执行记录。
  - `web/default` 中模型同步向导、模型定价设置、冲突复核、上游倍率同步和相关 i18n 文案。
  - 契约测试、provider fixture、跨 SQLite/MySQL/PostgreSQL 验证、状态 API、结构化日志、告警阈值和运营手册。
- Out:
  - 不在本计划实施期间修改 provider-group/user-group 倍率、tiered billing expression、订阅或 quota 结算公式。
  - 不删除渠道、密钥、provider group、ability、消费日志或真实 manual override；清理只处理满足精确定义且有备份的候选数据。
  - 不把 models.dev、OpenRouter、渠道 `/api/pricing` 或任意非官方页面提升为官方目录权威；如保留对比，只能输出 diff。
  - 不在本计划中重做整个系统设置 IA、模型管理 IA 或通用任务框架；只改目录/定价相关入口。
  - 不在本计划阶段生成完整 Issue CSV；仅预留与 plan 同 timestamp/slug 的路径，待 plan 评审通过后再按需生成。
  - 本文件只规划，不修改任何业务代码或生产数据。

## Assumptions / Dependencies
- 当前工作树不是干净基线：`controller/model_sync.go`、`controller/model_sync_test.go`、`controller/ratio_sync_test.go`、`service/official_pricing.go` 等已有未提交改动；Phase 1 必须先确认这些改动的 owner、目标 commit 和是否纳入实施基线，后续不得覆盖用户改动。
- 当前官方源 registry 有 7 家：OpenAI、Claude、xAI、Gemini、GLM、DeepSeek、Kimi；旧 `ratio_sync` preset 只暴露 6 家，正是需要消除的重复 registry。
- 当前 `SyncOfficialPricing` 在一次调用中串联快照写入、Registry 元数据更新、legacy override 迁移和运行时刷新；其中快照激活与元数据更新不是同一 DB transaction，必须通过 SyncService 明确 commit boundary。
- 当前模型一键同步直接调用 `SyncOfficialModelMetadataFresh`；定时任务和校准调用 `SyncOfficialPricing`；这些入口语义相近但返回值、同步/异步方式和失败表述不同。
- 当前 `ratio_sync` 后端只有 fetch/diff 路由，但前端 `upstream-ratio-sync.tsx` 会把选择结果转换为 `ModelPricingBatchRequest` 并调用 `saveModelPricing`，因此“只读”必须同时删除 UI apply 链路。
- 当前运行时读取由 `ratio_setting` 多张内存 map 和 `relay/helper/price.go` 等调用方完成；`model.RefreshPricingRuntime` 依次装载 fallback、official、manual，并通过 `PricingRuntimeRevision` 跨进程刷新。
- 当前官方快照部分成功策略为：所有源都失败则不激活；单源失败则携带该 provider 的上一版；成功源中消失但仍可路由的模型保留并标 stale；成功源中消失且不可路由的模型从新快照移除。
- 当前 dmit3 审计基线来自初稿，实施前必须重跑并保存带时间戳报告，不能把下列数字当清理条件：models=180、active official prices=145、overrides=2626、legacy_option=2608、orphan without model=2576、enabled ability models=53、ability 无 meta=13。
- dmit3 生产路径为 `/opt/apps/newapi-local`、compose project 为 `newapi-local`；实际 compose service、DB dialect、日志库是否独立必须通过 `docker compose config` 和环境核查，不从仓库示例 compose 猜测。
- 所有 schema、查询和清理工具必须兼容 SQLite、MySQL、PostgreSQL；消费日志可能位于独立 `LOG_DB` 或 ClickHouse，无法查询日志时一律保守地“不删除”，不能把 unknown 当 unused。
- Phase 严格串行过门禁：Phase 1 的口径冻结和 Phase 2 的契约测试未合并前，不进入写入面重构；Phase 5 完成只读降级后，才允许 Phase 6 清理和 Phase 7 UI 移除旧入口。

## Architecture Contract / SSOT

### 术语和事实源

| 概念 | 唯一事实源 | 允许写入者 | 明确不是事实源 |
| --- | --- | --- | --- |
| Official Catalog Snapshot | `official_pricing_snapshots` + 当前 active 的 `official_model_prices`（并携带 canonical/alias 关系） | `SyncService` 的一次受租约保护的 commit | `models`、ability、option map、第三方 pricing API |
| Manual Pricing | `model_pricing_overrides` | 显式管理员编辑/restore API；生产清理工具只可删除已确认候选 | `models.pricing_config`、ratio_sync 对比结果 |
| Registry Model | 非软删 `models` | 官方 snapshot reconcile 或显式模型 CRUD | 官方价格权威、可路由性权威 |
| Routable Model | enabled ability + enabled channel | 渠道/provider-group 能力同步 | Catalog/Registry/价格权威 |
| Runtime Pricing Snapshot | `PricingResolver` 的不可变内存快照，由 DB SSOT 构建 | `RefreshPricingRuntime`/revision reload | 任一调用方自行拼接 ratio map |
| Fallback | 版本化内置默认值，仅作兼容末级 | 发布版本 | 自动官方目录或手动价格 |

### 冻结的解析顺序
1. 规范化请求模型名并取得 canonical/alias 候选；exact alias 的显式 manual 优先于 canonical manual，避免管理员对单一变体的改价被吞掉。
2. 命中有效 `model_pricing_overrides` 时返回 `authority=manual`，并携带 override origin、matched name 和 conflict/review 信息。
3. 否则命中 active official 行或其 canonical 行，包含 stale 行，返回 `authority=official`、provider、snapshot ID、source URL、last confirmed time 和 stale 状态。
4. 否则按当前兼容规则查询内置 fallback，返回 `authority=fallback`；本计划不顺带启用“官方缺价即拒绝”的新产品语义。
5. 仍未命中则返回 `authority=unpriced/configured=false`；计费路径继续遵循现有 `AcceptUnsetRatioModel` 行为，任何严格拒绝变化必须单独评审。
6. provider-group/user-group ratio 在基础价解析之后应用，不进入 Catalog 或 Manual SSOT。

### 快照激活不变量
- all-source failure、空结果、重复 canonical ID 冲突、非法/负数/NaN 价格、异常降量未获批准时，不创建新的 active snapshot，也不改 Registry、manual override 或 runtime revision。
- partial success 可以激活，但失败 provider 必须从上一 active snapshot carry forward，并在 run result/status 中暴露；不得把失败误报成“该 provider 删除了全部模型”。
- 成功 provider 中消失且仍 routable 的模型保留为 stale；重新出现后清除 stale；消失且不 routable 的模型才可从新 active snapshot移除。
- manual override 既不被 snapshot activation 覆盖，也不在 recurring sync 中创建；`MigrateModelPricingOverridesFromLegacy` 必须退出定时同步热路径。
- DB commit 成功、runtime refresh 失败时，任务结果必须是 `committed_reconciliation_pending`，保留已提交 snapshot ID 和 revision；重试只能重建 runtime，不能再次抓取或重复激活。

### API / UI 收敛点

| 用户意图 | 目标 API | 权限/语义 | 旧入口迁移 |
| --- | --- | --- | --- |
| 触发官方目录全量同步 | `POST /api/catalog/sync` | Root；enqueue `mode=full`，返回 task | `/api/system-task/official-pricing-sync`、`/api/model-pricing/calibrate` 代理到同一 request；`/api/models/sync_upstream` 先兼容后下线 |
| 无写入预览 | `POST /api/catalog/diff` | Admin 可读；`dry_run=true`，不得激活 snapshot | `/api/models/sync_upstream/preview` 与 `/api/ratio_sync/fetch` 兼容代理 |
| 查看状态/源健康 | `GET /api/catalog/status`、`GET /api/catalog/sources` | Admin 可读；显示 last success/failure、active snapshot、每源计数/stale | 取代散落 toast 和 preset registry |
| 查看/编辑有效价格 | `GET/PUT /api/model-pricing/` | Root；GET 经 PricingResolver，PUT 只表达 manual upsert/restore/acknowledge | 保留路径，收紧语义，不接受“官方同步写入” |
| 模型列表/详情 | `/api/models*` | Admin；价格字段是 resolver 投影 | `models.pricing_config` 不再参与价格决策 |
| 官方/本地对比 | Catalog 页面 Compare 区 | 只读；无选择应用、无 `saveModelPricing` 调用 | `ratio_sync` UI 改名并移除 Apply |

## Phases

### Phase 1 — 口径冻结

**Entry / Inputs**
- 本计划、上一版 `plan/2026-07-01_13-19-03-official-model-pricing-sync.md`、当前工作树 diff、当前 DB schema 和 dmit3/hostdzire 的只读审计报告。
- 业务 owner 对 fallback、alias、权限、部分失败和生产保留窗口的确认。

**Work**
1. 建立一份短 ADR/decision record，逐项冻结：Catalog/Registry/Routable 定义、上述解析顺序、stale 生命周期、partial failure、异常降量、manual restore、`sync_official` 仅控制元数据覆盖、90 天日志保留窗口和日志不可查时的保守策略。
2. 冻结 alias 规则：adapter 输出 `canonical_model_name` 与 aliases；持久层能解释每个 alias 来源；exact manual alias 优先；不得继续让 Claude/DeepSeek 的硬编码扩展和 `ratio_setting.PricingAliases` 各自演化。
3. 冻结目标 schema 变更方式：优先给 official price 行补充 `canonical_model_name`/source hash，而不是复制价格含义；迁移必须可向后读取旧行。
4. 冻结权限：目标写同步 Root-only，Admin 可 diff/status；旧 Admin 一键同步在 Phase 7 UI 切换前保留兼容窗口，并记录正式收紧版本。
5. 冻结异常降量门：某 provider fresh count 相比其上一成功 count 下降超过 50% 时标记 `suspect`，默认 carry forward 该 provider 并要求显式批准；阈值在运行两周后可按观测调整。
6. 给相关未提交改动建立基线 commit/patch owner 记录；实现分支从该确认点开始，不 reset、不 checkout 用户改动。

**Outputs**
- `docs/architecture/model-catalog-pricing-ssot.md`（实施时创建）：包含术语、权威矩阵、状态机、权限矩阵、alias 例子和已决/未决项；所有未决项必须有 owner/deadline，不能带入 Phase 3。
- 一份带时间、环境、DB dialect、查询版本和结果哈希的 baseline audit artifact；不含密钥/DSN。
- 一份已确认的 legacy endpoint deprecation 表和目标 release。

**Acceptance commands**
```bash
rg -n "Manual > Official|Fallback|Unpriced|partial|stale|canonical|Root" docs/architecture/model-catalog-pricing-ssot.md
git diff --check
git status --short
```
- 人工门禁：Backend、Billing、Frontend、Operations owner 对 ADR 中无未决 blocking item 签字；生产 audit 的总数和初稿差异有解释。

**Risks**
- 把“目录模型”“可路由模型”混为一谈会造成删除或错误展示；fallback/strict-unpriced 若未冻结会让重构暗改计费行为。
- 当前工作树的 Opus 5/one-click 改动可能被误当成已合并基线。

**Rollback**
- 本阶段不改运行时；若口径不能达成，停止后续 phase，撤回 ADR commit 即可。
- baseline artifact 只读保存；不因数字不一致执行任何清理。

### Phase 2 — 契约测试

**Entry / Inputs**
- Phase 1 已批准 ADR、当前成功 snapshot 的脱敏样本、7 个官方源的固定 fixture、现有 `official_pricing_test.go`/`model_pricing_test.go`/controller 测试。

**Work**
1. 在 `service/testdata/official-pricing/<provider>/` 固化每源至少一个成功 fixture、一个结构漂移/空结果 fixture和 source hash；覆盖 OpenAI 标准/非 batch、Claude Opus/Sonnet + cache 5m/1h、Gemini standard、xAI、GLM、DeepSeek alias、Kimi。
2. 为 snapshot 状态机加表驱动测试：全成功、单源失败 carry、全失败不激活、成功源消失+routable→stale、再次出现→fresh、成功源消失+not routable→remove、异常降量→suspect/no activation。
3. 为权威矩阵加 resolver contract tests：manual/official stale/fallback/unpriced、exact alias manual、canonical manual、restore、official price change conflict acknowledgement、tiered/per-request/per-token。
4. 为 SyncService 的四种 mode 先建立 failing contract：`full`、`pricing-only`、`metadata-only`、`dry-run`；验证 dry-run 零 DB 写、同一 run id 幂等、commit 后 refresh 失败可只重试 reconciliation。
5. 为 API compatibility 建测试：旧 endpoints 映射同一个 request；状态码/response deprecation header 明确；Root/Admin 权限符合冻结矩阵。
6. 为 ratio compare 建反向契约：controller 只返回 diff；前端单测/静态门禁确保 compare 组件不 import/call `saveModelPricing`。
7. 补 runtime parity 测试，在替换读取面前记录 `ratio_setting` 与目标 resolver 对代表模型的完全一致输出。

**Outputs**
- 可离线重放的 7 源 fixture 和契约测试集。
- 一份“必须保持为绿”的测试清单；新架构实现前允许目标 API 测试为显式 skipped/TODO，但不能用空断言伪绿。

**Acceptance commands**
```bash
go test ./service ./controller ./model ./setting/ratio_setting ./relay/helper -run 'Test(Catalog|Official|ModelPricing|PricingResolver|SyncUpstream|RatioCompare)' -count=1
go test ./service -run 'TestCatalogSync_(AllSourcesFailKeepsActiveSnapshot|PartialFailureCarriesProviderRows|MissingEnabledMarksStale|ReappearanceClearsStale|SuspectDropDoesNotActivate)' -count=1
go test ./service ./controller -run 'Test.*(DryRun|Compatibility|Authority|ReadOnly)' -count=1
```
- Fixture 门禁：测试执行期间禁止公网；把 HTTP client 换成 fixture transport 后上述测试仍通过。

**Risks**
- 直接复制实时网页可能把无关或受版权限制内容长期纳入仓库；fixture 应最小化并记录 source hash。
- 只测 ratio 数值而不测 authority/matched name/stale 会掩盖 resolver 行为回归。

**Rollback**
- 测试和 fixture 可独立 revert，不影响生产；若 fixture 不稳定，回退到上一经验证版本并保留失败样本做新 case。
- 不允许为通过新测试而先放宽既有业务断言；契约变化必须回到 Phase 1 修订 ADR。

### Phase 3 — SyncService 写入面统一

**Entry / Inputs**
- Phase 2 契约测试、官方 source registry、system-task lease、现有 snapshot/override/revision 表和兼容 endpoint 表。

**Work**
1. 引入单一编排边界 `SyncService.Run(ctx, CatalogSyncRequest)`：request 至少含 `mode`、`dry_run`、`trigger`、`requested_by`、`run_id`；result 至少含 previous/activated snapshot、每源 fetch/parse/validate 结果、diff、metadata changes、runtime revision、commit/reconciliation 状态。
2. 固定 mode：
   - `full`：fetch→parse→normalize→validate→diff→单 transaction 激活 snapshot + reconcile Registry + bump revision→commit 后 refresh。
   - `pricing-only`：同上但不改 Registry。
   - `metadata-only`：不联网，只从当前 active snapshot reconcile Registry + bump revision。
   - `dry-run`：允许 fresh fetch 和 diff，但不得创建 snapshot、改 Registry/override/option/revision。
3. 把 snapshot activation、Registry reconcile 和 revision bump 放进同一 DB transaction；runtime refresh 明确在 commit 后。用 `run_id`/snapshot ID 保证任务重试不会重复激活。
4. 将 `MigrateModelPricingOverridesFromLegacy` 移出 recurring sync；只允许显式一次性 migration/cleanup command 调用。SyncService 永不新增或更新 manual override。
5. 所有写入口构造同一 request：system task、定时任务、calibrate、模型 one-click、canonical `POST /api/catalog/sync`。canonical endpoint enqueue task；legacy handler 在兼容期可同步等待，但内部不得绕过 SyncService。
6. 实现 `POST /api/catalog/diff`、`GET /api/catalog/status`、`GET /api/catalog/sources`；旧 endpoint 增加 `Deprecation`/`Sunset`/`Link` header 和结构化日志。
7. 用 `CATALOG_SYNC_V2_ENABLED` 做短期发布开关；开关只选择 orchestrator，不允许两条路径同时写 active snapshot。

**Outputs**
- 唯一写入编排器、统一 request/result、canonical catalog API、legacy compatibility adapter。
- transaction/幂等/租约/commit-after-refresh-failure 测试和状态 API 数据。

**Acceptance commands**
```bash
go test ./service ./controller ./model -run 'Test(SyncService|CatalogSync|CatalogAPI|LegacyCatalogEndpoint|OfficialPricingSyncTask)' -count=1
go test ./service -run 'TestSyncService_(DryRunHasNoWrites|FullCommitsAtomically|RetryIsIdempotent|RefreshFailureReportsPending|NeverWritesManualOverride)' -count=1
go test ./controller -run 'TestCatalogRoutes_(Auth|Enqueue|CompatibilityHeaders)' -count=1
rg -n "SyncOfficialPricing|SyncOfficialModelMetadataFresh" controller service | sort
```
- 静态验收：除 SyncService adapter/兼容 wrapper 和测试外，不再有 controller/system-task 直接调用旧写函数；dry-run 前后四张 SSOT 表和 revision 的 row count/hash 相同。

**Risks**
- DB transaction 已提交但内存刷新失败是不可避免的双边界；错误地回滚任务状态会诱发重复 snapshot。
- 把长网络 fetch 放入 DB transaction 会扩大锁时间；必须先 fetch/validate，后开启短 transaction。
- 兼容 handler 同步等待 7 源抓取可能超时；canonical UI 必须尽快迁移为 task polling。

**Rollback**
- 关闭 `CATALOG_SYNC_V2_ENABLED` 切回旧 orchestrator；切换前确认没有 running catalog task，避免双写。
- 若新 snapshot 已激活但结果异常，使用受控命令重新激活 previous successful snapshot、bump revision 并 refresh；不删除新 snapshot，保留审计。
- Schema 只做 additive migration；回滚代码必须仍能忽略新列并读取旧 active 行。

### Phase 4 — PricingResolver 读取面统一

**Entry / Inputs**
- Phase 3 原子写入结果、Phase 2 authority/parity tests、现有 runtime map、全部价格读取调用点清单。

**Work**
1. 引入无 DB/HTTP 依赖、可原子替换的不可变 `PricingResolver` snapshot；`Resolve(modelName)` 返回 canonical/matched name、authority、完整 config、configured、snapshot/provider/source/stale/last-confirmed 和 manual conflict 信息。
2. `RefreshPricingRuntime` 一次性从 fallback + active official + manual override + alias 构建 resolver snapshot；只有完整构建成功才 atomic swap。`PricingRuntimeRevision` 继续承担多实例 reload 信号。
3. 迁移读取者：
   - `service.ListModelPricing` 只调用 resolver，不再自行拼 override/official/fallback/alias map。
   - `model.GetPricing` 和 `/api/models*` 只消费 resolver 投影。
   - `relay/helper/price.go`、quota/task/video 等核心计费路径使用 resolver 或经过一个 parity-tested compatibility facade；不允许业务调用方自行组合 `GetModelRatio/GetCompletionRatio/GetModelPrice`。
4. 默认管理列表名称集合冻结为 `active catalog ∪ non-deleted registry ∪ enabled ability`；manual 只覆盖这些名字，不再因为孤儿 override 自行扩展列表。Root-only `include_orphans=true` 仅供审计。
5. `models.pricing_config` 降为兼容输出投影：官方 reconcile 不再把它当价格存储；模型 CRUD 的 price 编辑继续转换成 explicit manual upsert/restore。任何读取 `models.pricing_config` 决定计费的代码必须删除。
6. alias 解析在 resolver 中只实现一次；列表返回 `canonical_model_name`/`authority_model_name`，避免把 synthetic alias 误报为独立官方定价来源。
7. 发布期提供 `PRICING_RESOLVER_V2_ENABLED` 和 shadow compare：按采样比较新旧 resolution，差异只告警不改账；差异为零达到门槛后再切主读。

**Outputs**
- 单一 resolver、原子 runtime snapshot、统一 list/detail/billing resolution 和 orphan-hidden 管理列表。
- 旧/new resolver parity 报告与逐步切流开关。

**Acceptance commands**
```bash
go test ./service ./model ./setting/ratio_setting ./relay/helper -run 'Test(PricingResolver|ModelPricing|PricingRuntime|ModelPriceHelper|Authority|Alias)' -count=1
go test ./service -run 'TestListModelPricing_(UsesResolver|HidesOrphansByDefault|IncludesAuditOrphans)' -count=1
go test ./relay/helper -run 'TestPricingResolverParity' -count=1
rg -n "PricingConfig" relay service model controller | sort
rg -n "GetModel(Ratio|Price)|GetCompletionRatio" relay service | sort
```
- 静态验收：剩余 legacy getter 调用均有迁移 issue/注释并通过同一 resolver facade；不能存在第二套 authority merge。

**Risks**
- import cycle、热路径分配或锁竞争可能影响请求延迟；resolver 包必须独立且 resolve 为只读内存操作。
- alias exact/canonical 优先级错误会改变单个变体的账单；必须以 Phase 2 matrix 阻断。
- 过早隐藏 orphan 可能让运营误以为数据已删除；audit filter 和 orphan count 必须先上线。

**Rollback**
- 关闭 `PRICING_RESOLVER_V2_ENABLED` 回到旧 facade；resolver snapshot 和 additive schema 不删除。
- runtime swap 失败保持上一完整 snapshot；禁止用部分 map 覆盖。
- 若发现账单差异，立即切回旧读路径，保存 request/model/matched-name/两侧结果的脱敏样本后再修复。

### Phase 5 — 源适配器简化 + ratio_sync 降级只读

**Entry / Inputs**
- Phase 3 SyncService、Phase 4 resolver、7 源 fixture、Phase 1 canonical/alias/vendor contract、旧 ratio_sync UI/API。

**Work**
1. 每个 provider 实现同一 adapter contract：`Descriptor -> Fetch -> Parse -> Normalize`；通用 validator 负责合法数值、唯一 canonical ID、source hash、最小/相对计数门和 alias 冲突。
2. source registry 成为 URL、展示名、provider/vendor、超时、adapter 和健康阈值唯一登记点；SyncService、status API、diff API 和 compare UI 均从 registry 读取，消除 ratio_sync 的 6 源 preset 与 URL detector。
3. adapter 输出统一 `CatalogItem`：provider、canonical model、aliases、输入/输出/cache read/cache write 原始 USD、计费 mode、source URL/hash/updated-at；ratio 是 materializer 的兼容投影，不是 parser 的主输出。
4. 把 Claude `claudeModelIDs`、DeepSeek alias 和 `ratio_setting.PricingAliases` 合并到经测试的 alias registry/materializer；保留历史 routed aliases，但每个 alias 都能追溯 canonical/source。
5. `controller/ratio_sync.go` 只委托 `SyncService.Run(dry-run)`/catalog diff，不再持有 HTTP client、parser、official URL detector 或本地 ratio merge 权威。
6. 将 `/api/ratio_sync/channels`、`/fetch` 标记 deprecated compare-only；response 明示 `comparison_only=true`，不返回可直接提交的 mutation request。Kimi 也由统一 registry 正确出现。
7. 前端先移除 `syncMutate`、`performSync`、Apply/冲突确认以及对 `saveModelPricing` 的 import；保留源健康、当前值/官方值 diff 和跳转到“手动定价”的显式入口，但不自动携带或提交官方值。

**Outputs**
- 7 个薄 adapter + 单一 source/alias registry + 通用 validator/materializer。
- 无重复 parser/URL registry 的 compare-only ratio compatibility 层；前端无自动 apply 能力。

**Acceptance commands**
```bash
go test ./service ./controller -run 'Test(OfficialAdapter|CatalogSourceRegistry|AliasRegistry|RatioCompare|OfficialPricingEndpoint)' -count=1
go test ./service -run 'Test.*AdapterFixture' -count=1
! rg -n "http\.NewRequest|client\.Do|convert.*OfficialPricing" controller/ratio_sync.go
! rg -n "saveModelPricing|syncMutate|performSync|handleApplySync" web/default/src/features/system-settings/models/upstream-ratio-sync.tsx
cd web/default && bun run typecheck && bun run lint && bun run build
```
- API smoke：`POST /api/ratio_sync/fetch` 与 `POST /api/catalog/diff` 对同一 source set 产生相同 diff/source health，调用前后 SSOT 表/revision hash 不变。

**Risks**
- adapter 拆文件时可能误改 parser 语义；必须逐 provider 比较 normalized output，而不只比较条目数。
- UI 去掉 Apply 会改变运营习惯；需要在同一 release 提供清晰的 manual edit 跳转和说明。
- URL/source registry 若允许客户端覆盖，可能重新引入非官方源；canonical sync 只能使用服务端 registry。

**Rollback**
- adapter 可按 provider feature flag 回退到旧 parser wrapper，但所有 wrapper 仍必须经 SyncService，不能恢复第二写入面。
- compare UI 可回退到旧表格展示，但不得恢复 Apply；若确需恢复写入，必须重新走 Phase 1 产品/安全评审。
- source parse 失败按 snapshot carry-forward 规则处理，不回退到第三方价格。

### Phase 6 — 生产数据清理

**Entry / Inputs**
- Phase 4 默认隐藏 orphan 的 resolver、Phase 5 稳定 source/alias registry、dmit3 最新只读 audit、DB/LOG_DB dialect 和经代码评审的 maintenance command。

**Work**
1. 实现默认只读的 `catalog-maintenance` 命令，子命令至少包括 `audit`、`export-overrides`、`cleanup-overrides`、`backfill-registry`、`merge-vendors`、`verify`；`apply` 必须显式提供 audit run ID、candidate hash、expected count 和备份路径。
2. `override` 分类集合：active catalog、non-deleted Registry、enabled ability + enabled channel、近 90 天 `LogTypeConsume` 使用、manual origin、legacy_option origin、alias/canonical 关联。LOG_DB 不可达/ClickHouse 查询失败时 usage=`unknown`，候选不得删除。
3. 自动删除候选的充要条件固定为：`origin=legacy_option` 且不属于 catalog、Registry、routable、90 天 used/unknown，也不是任何保留 canonical/alias；`admin` 和 `model_metadata` origin 永不自动删除。
4. dry-run 输出 NDJSON/CSV manifest：ID、model、origin、config hash、updated_at、分类理由、candidate decision；另导出全部将删行的可回灌备份并计算 SHA-256。报告禁止包含 DB credentials。
5. apply 按备份清单中的 ID + `updated_at`/hash 乐观条件在 transaction 内删除；受影响数不等于 expected count 则回滚；成功后 bump pricing revision 并 refresh/verify。
6. 对 enabled ability 无 Registry 的模型做独立 backfill manifest：在 active catalog 中则沿官方 vendor/canonical 建 `sync_official=1`，不在 catalog 中则创建最小 `sync_official=0` Registry，`pricing_config` 为空；未知 vendor 不臆造映射。
7. vendor merge 独立执行：先更新 FK、验证引用、再处理重复 vendor；Moonshot/Kimi 等只按 Phase 1 canonical vendor mapping 合并，不用模糊字符串批量合并。
8. dmit3 流程为 audit→双人确认→backup hash→apply→resolver refresh→业务 smoke→24 小时观察；满足门禁后在 hostdzire 重新 audit，不能复用 dmit3 candidate list。

**Outputs**
- 跨三种 DB 的可测试 maintenance command、dmit3/hostdzire 各自 audit/backup/apply/verify artifact 和回灌说明。
- orphan legacy override 显著下降，routable model 均有 Registry；真实 manual、active official、ability、logs 不变。

**Acceptance commands**
```bash
go test ./cmd/catalog-maintenance ./model ./service -run 'Test(CatalogMaintenance|OverrideCleanup|RegistryBackfill|VendorMerge)' -count=1
TEST_MYSQL_DSN="$TEST_MYSQL_DSN" go test ./cmd/catalog-maintenance -run 'TestCatalogMaintenanceMySQL' -count=1
TEST_POSTGRES_DSN="$TEST_POSTGRES_DSN" go test ./cmd/catalog-maintenance -run 'TestCatalogMaintenancePostgres' -count=1
go run ./cmd/catalog-maintenance audit --dry-run --usage-window=2160h --output=/tmp/catalog-audit.ndjson
go run ./cmd/catalog-maintenance cleanup-overrides --dry-run --audit=/tmp/catalog-audit.ndjson --output=/tmp/catalog-candidates.ndjson
sha256sum /tmp/catalog-audit.ndjson /tmp/catalog-candidates.ndjson
```
生产执行门禁（先在 dmit3）：
```bash
ssh dmit3 'cd /opt/apps/newapi-local && docker compose -p newapi-local config --services && docker compose -p newapi-local ps'
ssh dmit3 'curl -fsS http://127.0.0.1:3000/api/status'
```
- `apply` 命令必须从运维手册复制实际 container/DB 参数，并在���行���录中保存 exact command、candidate hash、expected/deleted count；不得把示例 DSN 或密码写入 shell history/plan。
- 数据验收：`active official` 行和 manual origin 行逐行 hash 不变；删除数等于 candidate count；enabled+routable 无 Registry 数为 0；API/计费 smoke 通过；24 小时内 unpriced/price-error 无异常增长。

**Risks**
- 初稿中的 2576 条只是历史快照；按旧数字强删会误伤新数据。
- LOG_DB 独立或 ClickHouse 会让 usage join 不可用；unknown 必须保留。
- alias 未展开会把仍在使用的 routed alias 误判 orphan；cleaner 必须复用 alias registry。

**Rollback**
- apply 前保留加密备份和 SHA-256；按 ID/config/origin/review fields 原样回灌，bump revision，refresh resolver，再运行 verify。
- Registry backfill 记录新 row IDs，只回滚本次新增且仍未被后续编辑/引用的行。
- vendor merge 前导出 vendor 和全部 FK；回滚按 manifest 恢复 FK/row。任何 hash/row-count 不匹配立即停止，不继续下一环境。

### Phase 7 — 前端收敛

**Entry / Inputs**
- canonical catalog APIs、PricingResolver DTO、compare-only backend、legacy endpoint sunset 表、Operations 文案。

**Work**
1. 将系统设置中的“模型定价”收敛为“模型目录与定价”区域：Catalog Status/Sync、Pricing Authority、Conflict Review、Compare Only 四块，共用 catalog status 与 model-pricing query。
2. 模型页同步向导删除无效的 locale/source/overwrite/conflict 语义；一键动作明确为“同步官方目录与价格”，调用 `POST /api/catalog/sync`，展示 task progress/result 和每源错误，而不是长请求 toast。
3. price table 展示 `manual/official/stale/fallback/unpriced` badge、canonical/matched model、last confirmed；restore 明确表示删除 manual override 并重新解析，不能写入 official 值副本。
4. Compare Only 只展示 local effective vs official snapshot diff/source health；删除可选单元格、Apply、sync mutation 和“同步上游倍率”误导文案；需要改价时跳转到明确的 manual editor。
5. 切换所有 API hooks/types/query keys 到 `/api/catalog/*` 和 resolver DTO；旧 `/api/models/sync_upstream*`、`ratio_sync*` 调用只留在集中 compatibility module，sunset 后删除。
6. 同步 en/zh/其他受支持 locale；对 Root-only 写按钮做角色门控，Admin 仍能看 status/diff。
7. 增加 loading、partial success、all failure、committed reconciliation pending、stale、无差异和任务重复提交场景测试；移动端不能隐藏 source error 或 rollback link。

**Outputs**
- 单一目录/定价控制台、任务化 one-click、可解释 authority UI、无 apply 的 compare-only UI 和一致 i18n。
- 旧 API/UI 调用清单归零或仅剩有截止日期的 compatibility module。

**Acceptance commands**
```bash
cd web/default && bun run typecheck && bun run lint && bun run format:check && bun run build
! rg -n "locale.*sync|source.*sync|applyUpstreamOverwrite|handleApplySync|Syncing prices" web/default/src/features/models web/default/src/features/system-settings/models
rg -n "/api/catalog/(sync|diff|status|sources)" web/default/src
rg -n "/api/(models/sync_upstream|ratio_sync)" web/default/src
```
- 浏览器 smoke：Root 全量同步→task progress→partial source warning→status 更新；Admin 仅 status/diff；manual edit/ack/restore；compare 页面没有写按钮；桌面和移动端均通过。
- API network 面板验收：compare 操作期间无 PUT/POST model-pricing mutation；one-click 不再调用 legacy sync endpoint。

**Risks**
- 一次移动多个入口可能破坏运营路径和权限预期；必须用 redirect/banner 提前说明 sunset。
- i18n 文案若仍使用“校准/上游倍率同步”，会让用户误解权威来源。

**Rollback**
- 前端可回滚到上一 bundle，canonical API/compatibility proxy 继续工作；不得回滚出 ratio Apply。
- 新页面按 feature flag 发布；发现任务轮询/权限问题时可暂时恢复旧 one-click 入口，但仍委托 SyncService。

### Phase 8 — 观测手册

**Entry / Inputs**
- SyncService result/status、resolver authority、maintenance verify、前端任务 UI 和两个环境的灰度数据。

**Work**
1. 统一结构化事件：`catalog_sync_started/source_finished/validation_suspect/snapshot_activated/reconciliation_pending/runtime_reloaded`，字段至少含 run/task/snapshot/provider/trigger/mode/counts/duration/stale/carried/removed/revision；禁止记录凭据和完整官方页面。
2. `GET /api/catalog/status` 暴露 active/previous snapshot、last success/failure、各源 fresh/carried/stale/error/age、routable-unpriced、orphan override、runtime revision/reconciliation 状态；多实例需能看出 revision 未加载节点。
3. 告警基线：连续 2 次单源失败 warning；all-source failure 立即 critical；provider count 降幅 >50% suspect/block；active total 降幅 >30% critical；official stale >7 天 warning、>30 天 critical；routable-unpriced >0 critical；orphan legacy 数新增 warning；reconciliation pending >5 分钟 critical。
4. 编写 `docs/operations/model-catalog-pricing-sync.md`：正常同步、partial/all failure、suspect approval、manual/restore/conflict、runtime reconciliation、compare-only、cleanup dry-run/apply/rollback、previous snapshot re-activate、dmit3→hostdzire 发布顺序。
5. 手册每个操作提供 read-only diagnosis、变更命令、预期输出、停止条件、验证和回滚；敏感参数全部使用环境变量/secret manager，不写字面值。
6. 做一次桌面演练：fixture 制造单源失败和 runtime refresh failure，验证告警、状态 API、previous snapshot/旧 resolver 保持以及恢复步骤；保留演练时间线和改进项。
7. 观察 dmit3 24 小时、hostdzire 48 小时后，才删除兼容 endpoint/feature flag；删除前确认调用日志 7 天为零。

**Outputs**
- 可查询状态、结构化日志/告警、完整运营 runbook、一次演练记录和 compatibility removal checklist。

**Acceptance commands**
```bash
go test ./service ./controller ./model -run 'Test(CatalogStatus|CatalogObservability|CatalogReconciliation|CatalogAlert)' -count=1
rg -n "partial|all-source|suspect|stale|reconciliation|rollback|dry-run|restore" docs/operations/model-catalog-pricing-sync.md
curl -fsS -H "Authorization: Bearer $ADMIN_TOKEN" "$BASE_URL/api/catalog/status" | jq -e '.success == true and .data.active_snapshot_id != null'
rg -n "catalog_sync_(started|source_finished)|snapshot_activated|reconciliation_pending" logs/
```
- 演练验收：单源失败不丢 provider rows；all-source failure 不切 snapshot；refresh failure 保持 DB commit 且可只重建 runtime；回滚到 previous snapshot 后 API/计费 smoke 通过。

**Risks**
- 高基数 model/provider 标签会放大指标成本；详细 model diff 留在 task result/artifact，指标只按 provider/authority 聚合。
- status API 暴露 source URL/error 可能泄漏内部信息；只对 Admin/Root 开放并清洗错误。
- 没有演练的 runbook 容易在生产故障时失效。

**Rollback**
- 观测代码可独立关闭 exporter/告警规则，但保留 task result 和结构化日志；禁用有噪声告警前先记录原因和替代监控。
- 兼容 endpoint 只在调用为零并完成演练后删除；若删除后发现客户端，按 compatibility commit 恢复代理，不恢复旧业务实现。

## Tests & Verification

### 分层测试矩阵

| Requirement | Verification |
| --- | --- |
| SSOT/authority | Resolver 表驱动测试覆盖 manual、official fresh/stale、fallback、unpriced、alias exact/canonical、restore/conflict |
| Snapshot safety | fixture-only 测试覆盖 all fail、partial carry、suspect drop、routable stale、remove/reappear、previous activation |
| Sync write isolation | dry-run 前后表/revision hash；recurring sync 前后 manual override hash；transaction failure 零部分写 |
| Runtime consistency | atomic snapshot、revision reload、多实例 stale revision、commit 后 refresh retry；new/old shadow parity |
| API convergence | canonical route auth/task/result；每个 legacy route 的 request mapping/deprecation/sunset 测试 |
| Ratio read-only | controller 零写测试 + 前端静态 negative check + 浏览器 network 无 mutation |
| Registry projection | `models.pricing_config` 不参与 resolve；API detail/list 与 resolver authority/config 一致 |
| Production cleanup | SQLite/MySQL/PostgreSQL fixture；unknown usage 不删；hash/count mismatch 回滚；backup round-trip |
| Frontend | typecheck/lint/format/build；Root/Admin、partial/all fail、manual restore、compare-only desktop/mobile smoke |
| Operations | status/log fields、告警阈值、failure drill、previous snapshot 和 backup restore 演练 |

### 阶段性命令
```bash
# 快速后端门禁
go test ./service ./controller ./model ./setting/ratio_setting ./relay/helper -run 'Test(Catalog|Official|ModelPricing|PricingResolver|SyncUpstream|RatioCompare)' -count=1

# 完整后端回归（各 phase 合并前至少一次）
go test ./... -count=1

# 前端门禁
cd web/default && bun run typecheck && bun run lint && bun run format:check && bun run build

# 代码卫生
git diff --check
git status --short
```
- MySQL/PostgreSQL 测试必须使用专用临时库；测试名和 cleanup command 落地后纳入 CI，不能把未设置 DSN 导致的 skip 当跨库通过。
- 外网 parser smoke 只作为定时 canary，不作为 PR 必需测试；PR 契约必须完全离线。
- 生产 smoke 至少包含 `/api/status`、catalog status、一次 dry-run diff、代表性的 manual/official/stale/fallback resolve 和只读账单预估；禁止用真实用户发起有成本的模型请求作为唯一验收。

## Issue CSV
- Reserved path: `issues/2026-07-25_22-36-23-unify-model-catalog-pricing-sync.csv`
- 必须与本 plan 共用 timestamp/slug；本轮按用户要求不生成。
- 若评审后生成，建议严格对应 8 个 phase，每条 issue 包含本 phase 的 Inputs/Outputs/Acceptance/Risks/Rollback，不再把“生产 apply”与“清理工具实现”混在同一不可回滚 issue。

## Tools / MCP
- 本地 `read`/`rg`/`git diff`：确认真实调用链、已有用户改动和收敛后的静态负面条件。
- `go test`：service/controller/model/ratio_setting/relay 契约、transaction、resolver parity 和跨库测试。
- `bun`：前端 typecheck、lint、format check、build；浏览器/network smoke 验证 compare 无 mutation。
- SSH 运维工具：仅用于已授权的 dmit3/hostdzire read-only audit、受控 apply 和 rollback；先确认 host/path/compose service，命令输出脱敏。
- `curl` + `jq`：catalog status、task result 和 API smoke；token 只通过环境变量提供。
- `catalog-maintenance`（Phase 6 新增）：默认 dry-run、manifest/hash/expected-count/apply/restore/verify。
- 不依赖 MCP server；若实施环境启用 MCP，先按仓库工具文档确认准确 `server:tool` 名称再写入 Issue CSV。

## Acceptance Checklist
- [ ] 8 个 phase 均按 Entry/Inputs、Work、Outputs、Acceptance commands、Risks、Rollback 执行并留下 artifact。
- [ ] 最后一次成功激活的 Official Catalog Snapshot 是自动模型 ID/canonical-alias/官方价格唯一 SSOT。
- [ ] `model_pricing_overrides` 是 manual 唯一持久化 SSOT，recurring sync 不新增、不修改、不删除 manual。
- [ ] `models` 只承担 Registry；`models.pricing_config` 不参与运行时或管理端价格权威决策。
- [ ] ability 只表达 routable，不被当作 Catalog 或价格权威。
- [ ] 权威顺序在 API/UI/runtime 完全一致：Manual > Official（含 stale）> Fallback > Unpriced。
- [ ] 一键同步、系统任务、定时任务、校准和 canonical API 复用同一 SyncService request/result/transaction 语义。
- [ ] List/detail/billing 复用同一 PricingResolver，shadow parity 达标后才切主读。
- [ ] 全失败不切 snapshot；partial carry、stale、suspect drop、reappear 和 reconciliation pending 均有离线契约测试。
- [ ] ratio_sync 后端无独立 parser/write authority，前端 compare 流程无 `saveModelPricing`/Apply mutation。
- [ ] 默认定价列表不再由孤儿 override 扩展；Root audit 仍可解释并导出 orphan。
- [ ] dmit3 和 hostdzire 各自完成 fresh audit、备份 hash、双人确认、apply/verify（如有候选）和观察期；不能复用候选清单。
- [ ] 清理后 active official/manual hashes 不变，routable 无 Registry=0，unpriced/计费错误无异常增长。
- [ ] 前端只展示官方目录同步、明确 manual/official/stale/fallback/unpriced，compare-only 不误导为同步。
- [ ] 状态 API、结构化日志、阈值告警和运营手册完成一次失败/回滚演练。
- [ ] 兼容 endpoint/feature flag 仅在调用 7 天为零、观察期和演练通过后删除。
- [ ] `go test ./...` 和前端 typecheck/lint/format/build 通过；MySQL/PostgreSQL 专用测试实际执行而非 skip。

## Risks / Blockers
- 当前相关业务文件存在未提交改动；未确认 owner/基线就实施可能覆盖 Opus 5 和 one-click 修复。
- 官方网页结构随时变化，且当前解析与 alias 硬编码集中在大文件；没有最小 fixture、source hash 和异常降量门会错误激活空/残缺 snapshot。
- 写入 transaction 与 runtime memory 无法原子提交；必须把 reconciliation pending 作为一等状态，而不是笼统失败后重跑全同步。
- 迁移 PricingResolver 涉及热计费路径；import cycle、锁竞争、alias precedence 或 config mode 丢失都可能形成账单差异。
- `models.pricing_config` 同时被旧 API/UI 当编辑字段；降级前必须先证明 CRUD 已转换为 override，避免“保存成功但价格未变”。
- production override 历史量大且日志可能独立存储；无日志不能证明 unused，自动删除必须保守。
- Root/Admin 权限收紧会影响当前能一键同步模型的 Admin；需要兼容窗口、前端门控和明确 release note。
- 直接删除 ratio Apply 会改变运营流程；manual editor 和 compare explanation 必须同时可用。
- dmit3 热修镜像与仓库 main 可能分叉；生产 apply 前必须记录 image digest、schema version 和代码 commit。

## Rollback / Recovery
- 总原则：每个 phase 单独可回滚；schema additive-first；任何删除前有可验证备份；旧/new 读写路径不允许同时 active。
- 代码：`CATALOG_SYNC_V2_ENABLED`、`PRICING_RESOLVER_V2_ENABLED` 分离控制写/读；回滚前停止 catalog task，确认 DB active snapshot 和 runtime revision，再切开关。
- Snapshot：保留 previous successful snapshot，受控 re-activate 后 bump revision/refresh；失败/suspect snapshot 保留审计，不物理删除。
- Runtime：新 snapshot 构建或 swap 失败时继续服务上一完整 resolver；commit 后失败只执行 reconciliation retry。
- Manual：官方同步从不改 manual；生产清理按备份回灌 override 全字段，校验 hash 后 bump revision。
- Registry/vendor：backfill/merge 使用 manifest 记录 ID/FK/updated_at，只回滚本次且未被后续修改的数据。
- API/UI：legacy compatibility proxy 保留至观察期结束；前端可回滚上一 bundle，但 ratio Apply 不作为默认恢复项。
- 发布顺序：本地/CI → dmit3 canary → 24h → hostdzire → 48h → compatibility removal；任一阶段发现账单差异、unpriced 增长或 source count 异常即停止推进。

## Checkpoints
- Commit after: Phase 1 ADR、baseline audit 和工作树基线确认。
- Commit after: Phase 2 fixture + 契约测试；此 commit 不含生产行为切换。
- Commit after: Phase 3 SyncService/canonical API/compatibility adapters，写路径开关默认关闭。
- Commit after: Phase 4 PricingResolver + shadow parity，读路径开关默认关闭。
- Commit after: Phase 5 adapters/source registry/ratio compare-only，独立于生产清理。
- Commit after: Phase 6 maintenance tool/tests；生产 audit/apply artifact 不与代码 commit 混写，且不提交敏感数据。
- Commit after: Phase 7 前端/i18n/API hook 收敛。
- Commit after: Phase 8 status/log/alerts/runbook/drill 和 compatibility removal（removal 单独 commit）。

## References
- `service/official_pricing.go:125`：7 个官方源 registry；当前 ratio_sync registry 未包含 Kimi。
- `service/official_pricing.go:137`：`SyncOfficialPricing` 当前同时做 fetch、snapshot、metadata、legacy migration、runtime refresh。
- `service/official_pricing.go:261`：当前部分成功允许、全源失败阻断语义。
- `service/official_pricing.go:292`：failed provider carry、routable missing stale、non-routable removal。
- `service/official_pricing.go:447`：official rows 写 `models` Registry 和 `pricing_config` 的当前路径。
- `service/official_pricing.go:754`：当前 normalize/dedupe；`service/official_pricing.go:1117`：Claude alias switch。
- `service/model_pricing.go:84`：管理列表当前自行合并全部 override/official/fallback，孤儿 override 会扩展名字集合。
- `service/model_pricing.go:162`：manual batch transaction/restore/revision/refresh。
- `model/model_pricing_override.go:29`：manual pricing SSOT 声明；`model/model_pricing_override.go:161`：runtime 装载顺序和 revision。
- `model/official_pricing.go:18`：snapshot；`model/official_pricing.go:32`：official price；`model/official_pricing.go:87`：active snapshot replacement。
- `model/model_meta.go:32`：Registry 的 `pricing_config`/`sync_official` 和非持久化 authority 字段。
- `model/pricing.go:65`：管理/公开 pricing cache；`model/pricing.go:313`：runtime map 读取与 official authoritative filter。
- `setting/ratio_setting/model_ratio.go:387`：fixed price manual/official/fallback 门控；`setting/ratio_setting/model_ratio.go:430`：ratio precedence。
- `relay/helper/price.go:76`：核心请求计费读取分叉；`relay/helper/price.go:236`：billing config 探测。
- `controller/model_sync.go:15`：one-click 当前直接 fresh sync；`controller/model_pricing.go:34`：calibrate enqueue。
- `controller/system_task_handlers.go:156`：定时 official sync 与 calibrate payload。
- `controller/ratio_sync.go:155`：独立 fetch/parser/diff；`controller/ratio_sync.go:645`：重复 official preset registry。
- `router/api-router.go:200`、`:229`、`:333`、`:410`：当前 model-pricing、ratio_sync、system-task、models 路由。
- `controller/model_meta.go:100`：`models.pricing_config` 已开始转换为 manual upsert/restore 的 CRUD 路径。
- `web/default/src/features/models/api.ts:188`：旧 sync params 仍暴露 locale/source/overwrite。
- `web/default/src/features/models/components/dialogs/sync-wizard-dialog.tsx:79`：旧 preview/conflict/sync 向导。
- `web/default/src/features/system-settings/api.ts:47`：model-pricing/manual API；`:108`：ratio_sync API。
- `web/default/src/features/system-settings/models/upstream-ratio-sync.tsx:269`、`:436`：compare 结果当前转成 manual upsert 的写链。
- `plan/2026-07-01_13-19-03-official-model-pricing-sync.md`：上一轮官方定价计划。
- `plan/2026-07-25_22-36-23-unify-model-catalog-pricing-sync.md`：本强化计划；初稿中的生产数字仅作待复核历史基线。
