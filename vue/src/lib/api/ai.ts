import { apiClient } from './client'

export interface AiEngineStatus {
  enabled: boolean
  llm_configured: boolean
  model: string
  replica_id?: string
  shared_storage?: boolean
  event_bus_mode?: string
  control_backend?: string
  workflow_backend: string
  agent_backend: string
  queue_workers: number
  queue_backend?: string
  queue_pending?: number
  queue_running?: number
  queue_dead_letter?: number
  breaker_state?: 'closed' | 'open' | 'half-open' | string
  breaker_fallbacks?: number
  ssrf_guard_enabled?: boolean
  allow_draft_apply: boolean
  workflows: string[]
  tools: string[]
  kernel_version: string
  active_runs: number
}

export interface AsyncWorkflowResponse {
  task_id: string
  run_id: string
  workflow_type: string
  status: string
  replica_id?: string
}

export interface ConfigDraftPatch {
  alias: string
  name?: string
  type: string
  content: string
  remark?: string
}

export interface ReviewFinding {
  severity: 'critical' | 'warning' | 'info' | string
  category: string
  alias: string
  message: string
  suggestion?: string
}

export interface ReviewReport {
  mode: string
  summary: string
  risk_level: 'low' | 'medium' | 'high' | 'critical' | string
  recommended_action: string
  findings: ReviewFinding[]
  injection_neutralized?: number
}

export interface WorkflowStepInfo {
  node_id?: string
  id?: string
  label?: string
  status: string
  attempts?: number
  error?: string
}

export interface WorkflowRunResponse {
  run_id: string
  workflow_type: string
  status: string
  risk_level?: string
  summary?: string
  report?: ReviewReport
  pending_node?: string
  pending_token?: string
  pending_prompt?: string
  steps?: WorkflowStepInfo[]
  applied_result?: string
}

export interface WorkflowRunMeta {
  run_id: string
  workflow_type: string
  environment_key: string
  pipeline_key: string
  scope: string
  actor: string
  status: string
  pending_node?: string
  pending_prompt?: string
  risk_level: string
  summary: string
  created_at: string
  updated_at: string
}

export interface WorkflowRunDetail {
  run_id: string
  meta: WorkflowRunMeta
  snapshot?: {
    run_id: string
    seq: number
    status: string
    done?: string[]
    fields?: Record<string, string>
  }
  plan?: {
    run: string[]
    skip: string[]
    waves: string[][]
    blocked: boolean
  }
  usage?: Record<string, unknown>
  has_trace?: boolean
  outputs?: Record<string, Record<string, unknown>>
}

export interface AgentSessionResponse {
  session_id: string
  status: string
  final: string
  rounds: number
  tool_calls: number
  paused: boolean
  pending_call_id?: string
  usage?: Record<string, unknown>
}

export interface AuditChainEntry {
  id: string
  seq: number
  occurred_at: string
  actor: string
  action: string
  resource_type: string
  resource_id: string
  scope: string
  request_id?: string
  status: string
  summary: string
  detail_json?: string
  prev_hash: string
  entry_hash: string
}

export interface AuditVerifyReport {
  valid: boolean
  total: number
  checked: number
  first_broken_seq?: number
  broken_id?: string
  reason?: string
  verified_at: string
}

export interface PlatformHealthResponse {
  service: string
  base_path: string
  ai_enabled: boolean
  metrics_enabled: boolean
  tracing_enabled: boolean
  audit_chain: AuditVerifyReport
  ai?: AiEngineStatus
}

export interface AuditListResponse {
  items: AuditChainEntry[]
  total: number
  next_after_seq?: number
}

export const aiApi = {
  async status(): Promise<AiEngineStatus> {
    const res = await apiClient.get<AiEngineStatus>('/api/v1/ai/status')
    return res.data!
  },

  async startReview(payload: {
    environment_key: string
    pipeline_key: string
    base_version?: string
    target_version?: string
    apply_on_approve?: boolean
    patches?: ConfigDraftPatch[]
  }): Promise<WorkflowRunResponse> {
    const res = await apiClient.post<WorkflowRunResponse>('/api/v1/ai/workflows/review', payload)
    return res.data!
  },

  async startAsyncWorkflow(payload: {
    workflow_type: 'release_review' | 'drift_diagnosis'
    environment_key: string
    pipeline_key: string
    base_environment_key?: string
    base_pipeline_key?: string
    base_version?: string
    target_version?: string
    apply_on_approve?: boolean
    patches?: ConfigDraftPatch[]
  }): Promise<AsyncWorkflowResponse> {
    const res = await apiClient.post<AsyncWorkflowResponse>('/api/v1/ai/workflows/async', payload)
    return res.data!
  },

  async startDiagnosis(payload: {
    environment_key: string
    pipeline_key: string
    base_environment_key?: string
    base_pipeline_key?: string
    target_version?: string
  }): Promise<WorkflowRunResponse> {
    const res = await apiClient.post<WorkflowRunResponse>('/api/v1/ai/workflows/diagnose', payload)
    return res.data!
  },

  async listWorkflows(limit = 30): Promise<{ items: WorkflowRunMeta[] }> {
    const res = await apiClient.get<{ items: WorkflowRunMeta[] }>(`/api/v1/ai/workflows?limit=${limit}`)
    return res.data || { items: [] }
  },

  async getWorkflow(runId: string): Promise<WorkflowRunDetail> {
    const res = await apiClient.get<WorkflowRunDetail>(`/api/v1/ai/workflows/${encodeURIComponent(runId)}`)
    return res.data!
  },

  async approveWorkflow(runId: string, payload: { token: string; approved: boolean; note?: string }): Promise<WorkflowRunResponse> {
    const res = await apiClient.post<WorkflowRunResponse>(`/api/v1/ai/workflows/${encodeURIComponent(runId)}/approve`, payload)
    return res.data!
  },

  async rerunWorkflow(runId: string, nodeIds?: string[]): Promise<WorkflowRunResponse> {
    const res = await apiClient.post<WorkflowRunResponse>(`/api/v1/ai/workflows/${encodeURIComponent(runId)}/rerun`, {
      node_ids: nodeIds && nodeIds.length > 0 ? nodeIds : undefined,
    })
    return res.data!
  },

  async cancelWorkflow(runId: string, reason = '') {
    const res = await apiClient.post(`/api/v1/ai/workflows/${encodeURIComponent(runId)}/cancel`, { reason })
    return res.data
  },

  async runAgentSession(payload: { session_id?: string; message: string }): Promise<AgentSessionResponse> {
    const res = await apiClient.post<AgentSessionResponse>('/api/v1/ai/sessions', payload)
    return res.data!
  },

  async getAgentSession(sessionId: string): Promise<Record<string, unknown>> {
    const res = await apiClient.get<Record<string, unknown>>(`/api/v1/ai/sessions/${encodeURIComponent(sessionId)}`)
    return res.data || {}
  },

  async controlAgentSession(sessionId: string, commandType: 'pause' | 'resume' | 'cancel', basis: string) {
    const res = await apiClient.post(`/api/v1/ai/sessions/${encodeURIComponent(sessionId)}/control`, {
      command: {
        type: commandType,
        basis,
      },
    })
    return res.data
  },

  async auditList(params: {
    resource_type?: string
    action?: string
    actor?: string
    scope?: string
    limit?: number
    offset?: number
  } = {}): Promise<AuditListResponse> {
    const search = new URLSearchParams()
    if (params.resource_type) search.set('resource_type', params.resource_type)
    if (params.action) search.set('action', params.action)
    if (params.actor) search.set('actor', params.actor)
    if (params.scope) search.set('scope', params.scope)
    if (params.limit !== undefined) search.set('limit', String(params.limit))
    if (params.offset !== undefined) search.set('offset', String(params.offset))
    const qs = search.toString()
    const res = await apiClient.get<AuditListResponse>(`/api/v1/audit/list${qs ? `?${qs}` : ''}`)
    return res.data || { items: [], total: 0 }
  },

  async auditVerify(): Promise<AuditVerifyReport> {
    const res = await apiClient.get<AuditVerifyReport>('/api/v1/audit/verify')
    return res.data!
  },

  async auditHealth(): Promise<PlatformHealthResponse> {
    const res = await apiClient.get<PlatformHealthResponse>('/api/v1/audit/health')
    return res.data!
  },
}
