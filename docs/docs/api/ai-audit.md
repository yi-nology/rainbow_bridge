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

默认关闭；在 `config.yaml` 配置 `observability.metrics.enabled: true` 或环境变量 `RAINBOW_METRICS_ENABLED=true` 后启用，返回 Prometheus 文本格式指标（命名空间 `rainbow_bridge`）。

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
| `workflow_backend` | string | 工作流后端状态摘要 |
| `agent_backend` | string | Agent 会话运行时后端 |
| `queue_workers` | int | 队列工作协程数 |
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
- `approved: true` 时恢复工作流并继续 `apply_draft` 节点（经 `sideeffect` 幂等去重）；`approved: false` 时不修改任何配置并正常收口。
- 对已处于终态的工作流重复审批返回错误，避免二次触发副作用。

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

基于 `oekit/hertz/sse` + `oekit/pkg/sse` 提供事件推送与断线游标回放。事件内容均已通过 `logredact` 脱敏。

---

## 防篡改审计账本接口（`/api/v1/audit/*`）

### 查询审计事件列表

```http
GET /api/v1/audit/list?resource_type=config&action=config.create&actor=admin&scope=prod/web&limit=50&offset=0
```

按 `seq DESC` 返回脱敏后的审计记录及总数，每条记录包含 `seq`、`actor`、`action`、`resource_type`、`resource_id`、`scope`、`summary`、`detail_json`、`prev_hash` 与 `entry_hash`。

### 校验哈希链完整性

```http
GET /api/v1/audit/verify
```

基于 `oekit/pkg/auditchain` 从创世哈希起逐条核验 SHA-256 链：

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
| `ai.llm.base_url` | `RAINBOW_AI_LLM_BASE_URL` | `""` | OpenAI 兼容 API Base URL |
| `ai.llm.api_key` | `RAINBOW_AI_LLM_API_KEY` | `""` | API 密钥（日志与响应自动脱敏） |
| `ai.llm.model` | `RAINBOW_AI_LLM_MODEL` | `gpt-4o-mini` | 模型名称 |
