# 智能编排、AI 审阅与防篡改审计 API

Rainbow Bridge `v5.5.0` 起基于 `goagent-kernel`、`goagent-runtime`、`oagentkit` 与 `oekit` 新增了确定性配置审阅工作流、跨环境漂移诊断、受管运维助手会话、SSE 实时事件流以及 SHA-256 防篡改审计账本接口。

所有 `/api/v1/ai/*` 与 `/api/v1/audit/*` 接口均属于**管理接口**：需要有效登录会话 Cookie；除 `GET` 外的写操作（`POST`）必须携带 `X-CSRF-Token` 请求头。

---

## 基础可观测性接口（公开）

### 健康检查

```http
GET /healthz
```

返回 HTTP 200（健康）或 HTTP 503（存在异常依赖），包含数据库、可选 Redis 检查结果与 `trace_id`。

**响应示例**：

```json
{
  "code": 0,
  "message": "success",
  "trace_id": "b49c8a728ba0",
  "data": {
    "status": "ok",
    "checks": [
      { "name": "database", "status": "ok" }
    ]
  }
}
```

### Prometheus 指标抓取

```http
GET /metrics
```

默认关闭；在 `config.yaml` 配置 `observability.metrics.enabled: true` 或环境变量 `RAINBOW_METRICS_ENABLED=true` 后启用，返回 Prometheus 文本格式指标（命名空间 `rainbow_bridge`），包含以下低基数领域指标族：

- `rainbow_bridge_ai_workflow_runs_total` / `rainbow_bridge_ai_workflow_duration_seconds`（按 `workflow_type`、`status` 维度）
- `rainbow_bridge_ai_workflow_reruns_total`（管理员通过 `/api/v1/ai/workflows/:run_id/rerun` 触发的恢复重跑计数）
- `rainbow_bridge_ai_approvals_total`（人工审批决策计数）
- `rainbow_bridge_ai_async_queue_enqueued_total`（持久化异步队列入队计数）
- `rainbow_bridge_ai_reconcile_recovered_total`（孤儿运行收敛计数，按 `boot`/`interrupted` 维度）
- `rainbow_bridge_ai_llm_breaker_fallbacks_total` / `rainbow_bridge_ai_llm_breaker_state`（LLM 熔断降级计数与三态状态仪表）
- `rainbow_bridge_audit_entries_total` / `rainbow_bridge_audit_verify_valid` / `rainbow_bridge_audit_lock_retries_total`（防篡改审计链写入计数、最近校验结果与分布式锁争抢重试计数）
- `rainbow_bridge_sse_events_published_total` / `rainbow_bridge_sse_reconnects_total`（按 `local`/`remote` 维度的 SSE 扇出计数与 Redis 自动重连计数）
- `rainbow_bridge_cache_twolevel_hits_total` / `rainbow_bridge_cache_twolevel_misses_total` / `rainbow_bridge_cache_twolevel_evictions_total`（两级缓存 L1/L2 命中、未命中与驱逐计数）
- `rainbow_bridge_runtime_http_304_not_modified_total` / `rainbow_bridge_runtime_snapshot_cache_hits_total` / `rainbow_bridge_runtime_zip_export_304_not_modified_total` / `rainbow_bridge_runtime_zip_export_cache_hits_total`（运行时配置与静态包 ZIP 导出的 `If-None-Match` 304 命中与热点缓存命中计数）
- `rainbow_bridge_writelock_acquire_duration_seconds` / `rainbow_bridge_writelock_timeouts_total` / `rainbow_bridge_writelock_release_errors_total`（分布式写锁获取耗时直方图、超时计数与释放异常计数）
- `rainbow_bridge_storage_minio_breaker_rejections_total` / `rainbow_bridge_auth_lockouts_total`（MinIO 熔断拒绝计数与管理员登录防暴破锁定触发计数）

---

## 智能编排与审阅接口（`/api/v1/ai/*`）

### 获取引擎状态

```http
GET /api/v1/ai/status
```

**响应 `data` 字段**：

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `enabled` | bool | 是否启用 AI 编排引擎（`ai.enabled`） |
| `llm_configured` | bool | 是否配置了外部 OpenAI 兼容模型；为 `false` 时自动降级为离线确定性规则审阅 |
| `model` | string | 当前生效的模型标识或 `deterministic-rules` |
| `replica_id` | string | 当前实例副本唯一标识（用于跨副本所有权租约、SSE 去重与队列归属） |
| `shared_storage` | bool | 是否启用 GORM 跨副本共享检查点、副作用与任务板存储 |
| `event_bus_mode` | string | 跨副本 SSE 事件广播模式（`redis-pubsub`、`pg-listen-notify`、`in-memory-cluster` 或 `local-only`） |
| `control_backend` | string | 控制面存储后端（`gorm-cas` 或 `memory`） |
| `workflow_backend` | string | 工作流后端状态摘要 |
| `agent_backend` | string | Agent 会话运行时后端 |
| `queue_workers` | int | 队列工作协程数 |
| `queue_backend` | string | 持久化异步队列后端（`sqlqueue-worker-pool` 或 `disabled`） |
| `queue_pending` / `queue_running` / `queue_dead_letter` | int64 | 异步队列当前待领取 / 执行中 / 死信任务数 |
| `breaker_state` | string | LLM 三态熔断器状态（`closed` / `open` / `half-open`） |
| `breaker_fallbacks` | uint64 | 因熔断打开触发规则引擎兜底的累计次数 |
| `ssrf_guard_enabled` | bool | 是否已启用 `oekit/pkg/urlguard` 出站 SSRF 防护拨号器 |
| `allow_draft_apply` | bool | 是否允许审批通过后写入编辑区草稿（`ai.allow_draft_apply`） |
| `workflows` | string[] | 已注册工作流列表（`release_review`、`drift_diagnosis`） |
| `tools` | string[] | 已注册受管工具列表 |
| `kernel_version` | string | 编排内核版本 |
| `active_runs` | int | 当前在途或待审批运行数 |

### 启动发布前审阅工作流

```http
POST /api/v1/ai/workflows/review
Content-Type: application/json
X-CSRF-Token: <csrf_token>
```

执行 5 节点确定性工作流：`collect_diff` → `static_lint` → `ai_review` → `human_approval` → `apply_draft`。到达 `human_approval` 节点后自动落库检查点并暂停，返回 `status: "waiting_approval"` 与 `pending_token`；审批通过后从检查点续跑，通过 `sideeffect` 幂等闸写入编辑区草稿（不自动切换当前生效版本），并将全链路操作写入防篡改审计链。

**请求体**：

```json
{
  "environment_key": "prod",
  "pipeline_key": "web",
  "base_version": "v1",
  "target_version": "v2",
  "apply_on_approve": true,
  "patches": [
    {
      "alias": "hero.banner",
      "name": "首页横幅",
      "type": "text",
      "content": "Welcome to Rainbow Bridge",
      "remark": "v5.5 更新"
    }
  ]
}
```

- `environment_key`、`pipeline_key` 必填；`base_version`、`target_version`、`patches` 可选。
- 未传 `patches` 时，自动对比同范围内基准与目标版本（或当前生效版本与最新候选版本）的差异项。
- 所有待审阅内容在送入 LLM 前均经 `oagentkit/guardx/fence` 隔离防提示注入，并经 `logredact` 脱敏。

### 异步入队执行工作流（跨副本持久化队列）

```http
POST /api/v1/ai/workflows/async
Content-Type: application/json
X-CSRF-Token: <csrf_token>
```

将 `release_review` 或 `drift_diagnosis` 工作流持久化入队（`oagentkit/queue/sqlqueue` + `worker.Pool`），立即返回 HTTP `202 Accepted`；任意存活副本的工作协程均可原子领取执行，若执行节点失联则经数据库时钟心跳超时自动复位重领（超过重试上限转入 `dead_letter`）。

**请求体**：

```json
{
  "workflow_type": "release_review",
  "environment_key": "prod",
  "pipeline_key": "web",
  "apply_on_approve": false,
  "patches": []
}
```

**响应示例（HTTP 202）**：

```json
{
  "code": 202,
  "msg": "OK",
  "data": {
    "task_id": "task-1797754903-8da97ff263b4",
    "run_id": "rev-1797754903-64321b7f7433",
    "workflow_type": "release_review",
    "status": "queued",
    "replica_id": "pod-a-1a2b3c4d"
  }
}
```

### 启动跨环境/跨版本漂移诊断工作流

```http
POST /api/v1/ai/workflows/diagnose
Content-Type: application/json
X-CSRF-Token: <csrf_token>
```

**请求体**：

```json
{
  "environment_key": "prod",
  "pipeline_key": "web",
  "base_environment_key": "staging",
  "base_pipeline_key": "web",
  "target_version": ""
}
```

### 查询工作流运行列表与详情

```http
GET /api/v1/ai/workflows?limit=30
GET /api/v1/ai/workflows/:run_id
```

详情响应返回数据库元数据 `meta`、当前检查点 `snapshot`（含单调递增 `seq` 与已完成节点 `done`）、确定性续跑计划 `plan`（不重复执行已完成节点）、各节点输出 `outputs` 及轨迹与用量摘要 `trace` / `usage`。

### 提交人工审批决策（续跑检查点）

```http
POST /api/v1/ai/workflows/:run_id/approve
Content-Type: application/json
X-CSRF-Token: <csrf_token>
```

**请求体**：

```json
{
  "token": "human_approval#1",
  "approved": true,
  "note": "已核对变更内容，批准写入编辑区草稿"
}
```

- `token` 可省略：省略时服务端自动读取该运行挂起的 `pending_token`。
- `approved: true` 时恢复工作流并继续 `apply_draft` 节点（经共享数据库 `sideeffect` 幂等闸去重）；`approved: false` 时不修改任何配置并正常收口。
- 若另一副本正在持有该 `run_id` 的独占执行租约，返回 HTTP `409 Conflict`（`error_type: "RUN_TAKEN"`）且不污染原运行状态。
- 对已处于终态的工作流重复审批返回错误，避免二次触发副作用。

### 治理工作流重跑恢复（续跑或指定节点重算）

```http
POST /api/v1/ai/workflows/:run_id/rerun
Content-Type: application/json
X-CSRF-Token: <csrf_token>
```

用于从 `failed` / `interrupted` / `cancelled` 状态续跑，或按需指定失效节点及其下游重新计算。服务端在执行前统一获取与 `WorkflowApp.Run` 相同的跨副本 `BoardRunGate` 独占租约（若其他副本正持有租约返回 HTTP `409 Conflict`、`error_type: "RUN_TAKEN"`），并将 `ai.workflow.rerun` 动作写入防篡改审计链。

**请求体**：

```json
{
  "node_ids": []
}
```

- `node_ids` 可选：省略或空数组表示基于既有检查点继续执行剩余节点；传入节点 ID 数组时将按依赖拓扑级联重算对应节点及下游。
- 历史 SSE 事件表 `ai_workflow_event` 由后台维护循环按 30 天窗口分批裁剪，防止长期运行表膨胀。

### 取消工作流

```http
POST /api/v1/ai/workflows/:run_id/cancel
Content-Type: application/json
X-CSRF-Token: <csrf_token>
```

**请求体**：`{"reason": "手动取消"}`。

### 运维助手会话与控制面

```http
POST /api/v1/ai/sessions
GET  /api/v1/ai/sessions/:session_id
POST /api/v1/ai/sessions/:session_id/control
```

- `POST /api/v1/ai/sessions` 请求体：`{"session_id": "可选，省略自动生成", "message": "检查 prod/web 配置风险"}`。
- 工具调用经过 `goagent-runtime/pipeline` 副作用闸、`oagentkit/toolgate/policy` 审批门及 `oagentkit/guardx/toolfail` 失败分类。
- `POST /api/v1/ai/sessions/:session_id/control` 支持 `pause` / `resume` / `cancel` / `steer` 指令（遵循 `goagent-kernel/controlplane` 乐观代次校验与留痕依据要求）。

### SSE 实时事件流

```http
GET /api/v1/ai/events
Last-Event-ID: <可选上次收到的事件 ID>
```

基于 `oekit/hertz/sse` + `oekit/pkg/sse` 提供事件推送与断线游标回放（支持 Redis Pub/Sub 自动重连与跨副本扇出）。事件内容均已通过 `logredact` 脱敏。

---

## 运行时配置条件拉取与缓存优化

- `GET /api/v1/runtime/config` 与 `GET /api/v1/runtime/release` 均返回确定性强 `ETag`（覆盖 `selection_mode`、`snapshot_id`、`payload_sha256` 与 `content_format`）以及 `X-Rainbow-Snapshot-Id`、`X-Rainbow-Version` 响应头。
- 客户端轮询时可携带 `If-None-Match`（支持强/弱实体标签、逗号分隔列表与 `*`）：命中当前生效快照时返回 `304 Not Modified`（空响应体，仍保留 `ETag` 与快照头），显著降低 SDK 轮询带宽与重复校验开销。
- 服务端对通过完整性校验的不可变版本快照维护 256 条上限 / 30 秒校验 TTL 的进程内热点缓存，每次读取仍实时核对数据库 `active_snapshot_id`、范围代次与删除标记，且版本删除时立即驱逐缓存项。

---

## 防篡改审计账本接口（`/api/v1/audit/*`）

### 查询审计事件列表

```http
GET /api/v1/audit/list?resource_type=config&action=config.create&actor=admin&scope=prod/web&after_seq=0&limit=50&offset=0
```

默认按 `seq DESC` 返回脱敏后的审计记录及总数，每条记录包含 `seq`、`actor`、`action`、`resource_type`、`resource_id`、`scope`、`summary`、`detail_json`、`prev_hash` 与 `entry_hash`。当传入 `after_seq > 0` 时切换为按 `seq ASC` 的增量游标分页（返回 `next_after_seq` 供下游 SIEM/脚本续拉）。

### 校验哈希链完整性

```http
GET /api/v1/audit/verify
```

基于 `oekit/pkg/auditchain` 以 1000 行分批流式扫描（O(1) 内存占用）从创世哈希起逐条核验 SHA-256 链；`/api/v1/audit/health` 采用按链头 `MAX(seq)` 感知的 10 秒缓存校验，追加新审计记录时自动失效重算。

```json
{
  "code": 200,
  "msg": "OK",
  "data": {
    "valid": true,
    "total": 6,
    "checked": 6,
    "verified_at": "2026-12-20T05:31:53Z"
  }
}
```

若数据库记录被篡改或删除，`valid` 返回 `false`，并精确给出 `first_broken_seq`、`broken_id` 与 `reason`。

### 平台健康摘要

```http
GET /api/v1/audit/health
```

汇总服务标识、BasePath、AI 编排状态、Prometheus 指标与 OpenTelemetry 追踪开关以及审计链实时校验结果。

---

## 相关配置与环境变量

| 配置路径 | 环境变量 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `observability.metrics.enabled` | `RAINBOW_METRICS_ENABLED` | `false` | 是否暴露 Prometheus `/metrics` |
| `observability.metrics.path` | `RAINBOW_METRICS_PATH` | `/metrics` | Prometheus 抓取路径 |
| `observability.tracing.enabled` | `OTEL_SDK_ENABLED` | `false` | 是否启用 OpenTelemetry OTLP 追踪 |
| `observability.tracing.endpoint` | `OTEL_EXPORTER_OTLP_ENDPOINT` | `""` | OTLP Collector 地址 |
| `observability.tracing.protocol` | `OTEL_EXPORTER_OTLP_PROTOCOL` | `grpc` | 导出协议（`grpc` 或 `http`） |
| `database.pool.max_open_conns` | — | `100`（SQLite `1`） | SQL 最大打开连接数 |
| `database.pool.max_idle_conns` | — | `20`（SQLite `1`） | SQL 最大空闲连接数 |
| `ai.enabled` | `RAINBOW_AI_ENABLED` | `false` | 是否启用 AI 编排与工作流引擎 |
| `ai.db_path` | `RAINBOW_AI_DB_PATH` | `data/agent_runtime.db` | Agent/工作流检查点 SQLite 路径 |
| `ai.allow_draft_apply` | `RAINBOW_AI_ALLOW_DRAFT_APPLY` | `false` | 审批通过后是否允许写入编辑区草稿 |
| `ai.allow_private_llm` | `RAINBOW_AI_ALLOW_PRIVATE_LLM` | `false` | 是否允许 `ai.llm.base_url` 指向私网/回环地址（默认受 `urlguard` SSRF 防护拦截） |
| `ai.breaker_consecutive_failures` | `RAINBOW_AI_BREAKER_CONSECUTIVE_FAILURES` | `3` | LLM 熔断器触发打开所需连续失败次数 |
| `ai.breaker_cooldown` | `RAINBOW_AI_BREAKER_COOLDOWN` | `30s` | LLM 熔断器冷却期，冷却期满后放行半开探测 |
| `ai.llm.base_url` | `RAINBOW_AI_LLM_BASE_URL` | `""` | OpenAI 兼容 API Base URL |
| `ai.llm.api_key` | `RAINBOW_AI_LLM_API_KEY` | `""` | API 密钥（日志与响应自动脱敏） |
| `ai.llm.model` | `RAINBOW_AI_LLM_MODEL` | `gpt-4o-mini` | 模型名称 |
