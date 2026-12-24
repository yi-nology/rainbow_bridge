<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from 'vue'
import { toast } from 'vue-sonner'
import {
  Activity,
  AlertTriangle,
  Bot,
  CheckCircle2,
  GitCompareArrows,
  Play,
  Plus,
  RefreshCw,
  ShieldCheck,
  Trash2,
  Wifi,
  XCircle,
} from 'lucide-vue-next'
import SpectrumLayout from '@/components/spectrum/SpectrumLayout.vue'
import SpectrumPageHeader from '@/components/spectrum/SpectrumPageHeader.vue'
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { Textarea } from '@/components/ui/textarea'
import {
  aiApi,
  type AgentSessionResponse,
  type AiEngineStatus,
  type ConfigDraftPatch,
  type WorkflowRunDetail,
  type WorkflowRunMeta,
  type WorkflowRunResponse,
} from '@/lib/api/ai'
import { useEnvironmentStore } from '@/stores/environment'
import { apiURL } from '@/lib/api/url'

interface LiveSseItem {
  id: string
  type: string
  runId: string
  at: string
}

const activeTab = ref<'review' | 'diagnose' | 'agent'>('review')
const loading = ref(false)
const submitting = ref(false)
const approving = ref(false)
const rerunning = ref(false)
const sseConnected = ref(false)
const sseReconnects = ref(0)

const engineStatus = ref<AiEngineStatus | null>(null)
const envStore = useEnvironmentStore()
const environments = computed(() => envStore.environments)
const pipelines = computed(() => envStore.pipelines)
const runs = ref<WorkflowRunMeta[]>([])
const selectedRunId = ref<string>('')
const selectedDetail = ref<WorkflowRunDetail | null>(null)
const latestResult = ref<WorkflowRunResponse | null>(null)
const liveEvents = ref<LiveSseItem[]>([])

// Review workflow form
const reviewEnv = ref('default')
const reviewPipeline = ref('default')
const reviewApplyOnApprove = ref(true)
const reviewAsyncQueue = ref(false)
const reviewBaseVersion = ref('')
const reviewTargetVersion = ref('')
const patches = ref<ConfigDraftPatch[]>([
  { alias: 'hero.notice', name: '首页公告', type: 'text', content: '' },
])

// Approval gate form
const approvalNote = ref('')

// Drift diagnosis form
const diagEnv = ref('prod')
const diagPipeline = ref('default')
const diagBaseEnv = ref('dev')
const diagBasePipeline = ref('default')

// Governed agent session form
const agentSessionId = ref('')
const agentPrompt = ref('检查 default/default 配置风险')
const agentHistory = ref<Array<{ role: 'user' | 'assistant'; text: string; meta?: AgentSessionResponse }>>([])

let eventSource: EventSource | null = null
let sseReconnectTimer: ReturnType<typeof setTimeout> | null = null
let sseLastEventId = ''
let sseBackoffMs = 1000
let sseClosedByUnmount = false
let runPollTimer: ReturnType<typeof setInterval> | null = null
let runPollDeadline = 0
const runPolling = ref(false)

const TERMINAL_OR_PAUSED_STATUSES = new Set([
  'waiting_approval',
  'succeeded',
  'failed',
  'cancelled',
  'interrupted',
])

function isInFlightStatus(status?: string) {
  return status === 'queued' || status === 'running'
}

function stopRunPolling() {
  if (runPollTimer !== null) {
    clearInterval(runPollTimer)
    runPollTimer = null
  }
  runPollDeadline = 0
  runPolling.value = false
}

function startRunPolling(runId: string) {
  stopRunPolling()
  runPolling.value = true
  runPollDeadline = Date.now() + 30_000
  runPollTimer = setInterval(async () => {
    if (selectedRunId.value !== runId || Date.now() > runPollDeadline) {
      stopRunPolling()
      return
    }
    try {
      const [wfList, detail] = await Promise.all([
        aiApi.listWorkflows(30).catch(() => ({ items: [] as WorkflowRunMeta[] })),
        aiApi.getWorkflow(runId),
      ])
      runs.value = wfList.items || []
      selectedDetail.value = detail
      const idx = runs.value.findIndex(r => r.run_id === runId)
      if (idx >= 0) {
        runs.value[idx] = { ...runs.value[idx], ...detail.meta }
      } else if (detail.meta?.run_id) {
        runs.value = [detail.meta, ...runs.value]
      }
      const currentStatus = detail.meta?.status || detail.snapshot?.status
      if (!isInFlightStatus(currentStatus)) {
        stopRunPolling()
        if (currentStatus === 'waiting_approval') {
          const aiNode = detail.outputs?.ai_review || detail.outputs?.diagnose
          const report = aiNode?.report as WorkflowRunResponse['report'] | undefined
          latestResult.value = {
            run_id: runId,
            workflow_type: detail.meta.workflow_type,
            status: currentStatus,
            risk_level: detail.meta.risk_level,
            summary: detail.meta.summary,
            report,
            pending_node: detail.meta.pending_node,
            pending_prompt: detail.meta.pending_prompt,
          }
          toast.info(`异步工作流 ${runId} 已完成审阅，等待人工审批`)
        } else if (currentStatus === 'succeeded') {
          toast.success(`异步工作流 ${runId} 已执行完成`)
        } else if (currentStatus === 'failed') {
          toast.error(`异步工作流 ${runId} 执行失败`)
        }
      }
    } catch {
      // Transient network hiccup during polling; next tick or deadline handles it.
    }
  }, 1500)
}

const availablePipelines = computed(() => {
  const envObj = environments.value.find(e => e.key === reviewEnv.value)
  if (envObj && envObj.pipelines && envObj.pipelines.length > 0) {
    return envObj.pipelines
  }
  return pipelines.value
})

function formatTime(ts?: string) {
  if (!ts) return '—'
  const date = new Date(ts)
  if (Number.isNaN(date.getTime())) return ts
  return date.toLocaleString('zh-CN', { hour12: false })
}

function riskBadgeClass(risk?: string) {
  switch ((risk || '').toLowerCase()) {
    case 'critical':
    case 'high':
      return 'border-red-500/40 bg-red-500/10 text-red-700 dark:text-red-300'
    case 'medium':
      return 'border-amber-500/40 bg-amber-500/10 text-amber-800 dark:text-amber-200'
    default:
      return 'border-emerald-500/40 bg-emerald-500/10 text-emerald-700 dark:text-emerald-300'
  }
}

function statusLabel(status?: string) {
  switch (status) {
    case 'queued':
      return '队列待执行'
    case 'waiting_approval':
      return '待人工审批'
    case 'running':
      return '执行中'
    case 'succeeded':
      return '已完成'
    case 'failed':
      return '失败'
    case 'cancelled':
      return '已取消'
    case 'interrupted':
      return '已中断'
    default:
      return status || '未知'
  }
}

async function loadWorkspace() {
  loading.value = true
  try {
    const [status, wfList] = await Promise.all([
      aiApi.status().catch(() => null),
      aiApi.listWorkflows(30).catch(() => ({ items: [] as WorkflowRunMeta[] })),
      envStore.fetchOverview().catch(() => undefined),
    ])
    engineStatus.value = status
    runs.value = wfList.items || []

    if (environments.value.length > 0) {
      if (!environments.value.some(e => e.key === reviewEnv.value)) {
        reviewEnv.value = environments.value[0].key
      }
      if (!environments.value.some(e => e.key === diagEnv.value)) {
        diagEnv.value = environments.value[environments.value.length - 1].key
      }
      if (!environments.value.some(e => e.key === diagBaseEnv.value)) {
        diagBaseEnv.value = environments.value[0].key
      }
    }
    if (pipelines.value.length > 0) {
      if (!availablePipelines.value.some(p => p.key === reviewPipeline.value)) {
        reviewPipeline.value = availablePipelines.value[0]?.key || pipelines.value[0].key
      }
      if (!pipelines.value.some(p => p.key === diagPipeline.value)) {
        diagPipeline.value = pipelines.value[0].key
      }
      if (!pipelines.value.some(p => p.key === diagBasePipeline.value)) {
        diagBasePipeline.value = pipelines.value[0].key
      }
    }
    if (runs.value.length > 0 && !selectedRunId.value) {
      await selectRun(runs.value[0].run_id)
    }
  } catch (err) {
    toast.error(err instanceof Error ? err.message : '加载智能审阅工作台失败')
  } finally {
    loading.value = false
  }
}

async function selectRun(runId: string) {
  selectedRunId.value = runId
  try {
    selectedDetail.value = await aiApi.getWorkflow(runId)
    const aiNode = selectedDetail.value.outputs?.ai_review || selectedDetail.value.outputs?.diagnose
    const report = aiNode?.report as WorkflowRunResponse['report'] | undefined
    const status = selectedDetail.value.meta.status
    if (status === 'waiting_approval') {
      latestResult.value = {
        run_id: runId,
        workflow_type: selectedDetail.value.meta.workflow_type,
        status,
        risk_level: selectedDetail.value.meta.risk_level,
        summary: selectedDetail.value.meta.summary,
        report,
        pending_node: selectedDetail.value.meta.pending_node,
        pending_prompt: selectedDetail.value.meta.pending_prompt,
      }
    } else if (report || isInFlightStatus(status) || TERMINAL_OR_PAUSED_STATUSES.has(status)) {
      latestResult.value = {
        run_id: runId,
        workflow_type: selectedDetail.value.meta.workflow_type,
        status,
        risk_level: selectedDetail.value.meta.risk_level,
        summary: selectedDetail.value.meta.summary,
        report,
      }
    }
    if (isInFlightStatus(status)) {
      startRunPolling(runId)
    } else {
      stopRunPolling()
    }
  } catch (err) {
    toast.error(err instanceof Error ? err.message : '加载工作流详情失败')
  }
}

function addPatchRow() {
  patches.value.push({ alias: '', name: '', type: 'text', content: '' })
}

function removePatchRow(index: number) {
  patches.value.splice(index, 1)
}

async function submitReview() {
  submitting.value = true
  try {
    const validPatches = patches.value
      .filter(p => p.alias.trim() !== '')
      .map(p => ({
        alias: p.alias.trim(),
        name: p.name?.trim() || p.alias.trim(),
        type: p.type || 'text',
        content: p.content,
        remark: p.remark || '',
      }))

    const payload = {
      environment_key: reviewEnv.value,
      pipeline_key: reviewPipeline.value,
      base_version: reviewBaseVersion.value.trim() || undefined,
      target_version: reviewTargetVersion.value.trim() || undefined,
      apply_on_approve: reviewApplyOnApprove.value && validPatches.length > 0,
      patches: validPatches,
    }

    if (reviewAsyncQueue.value && engineStatus.value?.queue_backend === 'sqlqueue-worker-pool') {
      const enq = await aiApi.startAsyncWorkflow({
        workflow_type: 'release_review',
        ...payload,
      })
      selectedRunId.value = enq.run_id
      await loadWorkspace()
      startRunPolling(enq.run_id)
      toast.success(`已异步入队工作流 ${enq.run_id}（任务 ${enq.task_id}），正在自动跟踪进度`)
      return
    }

    const res = await aiApi.startReview(payload)
    latestResult.value = res
    selectedRunId.value = res.run_id
    approvalNote.value = ''
    toast.success(res.status === 'waiting_approval' ? '质检与 AI 审阅完成，等待人工审批' : '发布审阅已完成')
    await refreshRunsAndSelect(res.run_id)
  } catch (err) {
    toast.error(err instanceof Error ? err.message : '启动发布审阅失败')
  } finally {
    submitting.value = false
  }
}

async function submitApproval(approved: boolean) {
  if (!latestResult.value?.run_id) return
  approving.value = true
  try {
    const token = latestResult.value.pending_token || selectedDetail.value?.meta?.pending_node ? (latestResult.value.pending_token || '') : ''
    const res = await aiApi.approveWorkflow(latestResult.value.run_id, {
      token,
      approved,
      note: approvalNote.value.trim(),
    })
    latestResult.value = res
    toast.success(approved ? '已批准并从检查点续跑完成' : '已驳回该草稿变更')
    await refreshRunsAndSelect(res.run_id)
  } catch (err) {
    toast.error(err instanceof Error ? err.message : '提交审批决策失败')
  } finally {
    approving.value = false
  }
}

async function submitDiagnosis() {
  submitting.value = true
  try {
    const res = await aiApi.startDiagnosis({
      environment_key: diagEnv.value,
      pipeline_key: diagPipeline.value,
      base_environment_key: diagBaseEnv.value,
      base_pipeline_key: diagBasePipeline.value,
    })
    latestResult.value = res
    selectedRunId.value = res.run_id
    toast.success('配置漂移诊断完成')
    await refreshRunsAndSelect(res.run_id)
  } catch (err) {
    toast.error(err instanceof Error ? err.message : '启动配置漂移诊断失败')
  } finally {
    submitting.value = false
  }
}

async function sendAgentMessage() {
  const text = agentPrompt.value.trim()
  if (!text) return
  submitting.value = true
  agentHistory.value.push({ role: 'user', text })
  try {
    const res = await aiApi.runAgentSession({
      session_id: agentSessionId.value || undefined,
      message: text,
    })
    agentSessionId.value = res.session_id
    agentHistory.value.push({
      role: 'assistant' as const,
      text: res.final || '(无文本输出)',
      meta: res,
    })
  } catch (err) {
    toast.error(err instanceof Error ? err.message : '执行运维助手回合失败')
  } finally {
    submitting.value = false
  }
}

async function cancelAgentSession() {
  if (!agentSessionId.value) return
  try {
    await aiApi.controlAgentSession(agentSessionId.value, 'cancel', '管理员在工作台手动取消')
    toast.success('已提交取消控制指令')
  } catch (err) {
    toast.error(err instanceof Error ? err.message : '取消会话失败')
  }
}

async function submitRerun(runId: string) {
  if (!runId) return
  rerunning.value = true
  try {
    const res = await aiApi.rerunWorkflow(runId)
    latestResult.value = res
    toast.success(`工作流 ${runId} 已重跑收敛（${statusLabel(res.status)}）`)
    await refreshRunsAndSelect(runId)
  } catch (err) {
    toast.error(err instanceof Error ? err.message : '重跑工作流失败')
  } finally {
    rerunning.value = false
  }
}

async function refreshRunsAndSelect(runId: string) {
  const wfList = await aiApi.listWorkflows(30).catch(() => ({ items: [] as WorkflowRunMeta[] }))
  runs.value = wfList.items || []
  await selectRun(runId)
}

function clearSSEReconnectTimer() {
  if (sseReconnectTimer !== null) {
    clearTimeout(sseReconnectTimer)
    sseReconnectTimer = null
  }
}

function connectSSE() {
  clearSSEReconnectTimer()
  eventSource?.close()
  eventSource = null
  try {
    const url = apiURL('/api/v1/ai/events')
    if (sseLastEventId) {
      url.searchParams.set('last_event_id', sseLastEventId)
    }
    eventSource = new EventSource(url.toString(), { withCredentials: true })
    eventSource.onopen = () => {
      sseConnected.value = true
      sseBackoffMs = 1000
    }
    eventSource.onerror = () => {
      sseConnected.value = false
      eventSource?.close()
      eventSource = null
      if (!sseClosedByUnmount) {
        clearSSEReconnectTimer()
        const delay = sseBackoffMs
        sseBackoffMs = Math.min(sseBackoffMs * 2, 10_000)
        sseReconnects.value += 1
        sseReconnectTimer = setTimeout(() => {
          if (!sseClosedByUnmount) {
            connectSSE()
          }
        }, delay)
      }
    }
    eventSource.onmessage = ev => {
      if (ev.lastEventId) {
        sseLastEventId = ev.lastEventId
      }
      try {
        const parsed = JSON.parse(ev.data) as { run_id?: string; type?: string; at?: string }
        liveEvents.value = [
          {
            id: ev.lastEventId || String(Date.now()),
            type: parsed.type || 'event',
            runId: parsed.run_id || '',
            at: parsed.at || new Date().toISOString(),
          },
          ...liveEvents.value.slice(0, 19),
        ]
        if (parsed.run_id && parsed.type === 'workflow_run_finished') {
          void aiApi.listWorkflows(30).then(res => {
            runs.value = res.items || []
          })
          if (parsed.run_id === selectedRunId.value) {
            void selectRun(parsed.run_id)
          }
        }
      } catch {
        // ignore malformed frames
      }
    }
  } catch {
    sseConnected.value = false
  }
}

onMounted(() => {
  sseClosedByUnmount = false
  void loadWorkspace()
  connectSSE()
})

onBeforeUnmount(() => {
  sseClosedByUnmount = true
  stopRunPolling()
  clearSSEReconnectTimer()
  eventSource?.close()
  eventSource = null
})
</script>

<template>
  <SpectrumLayout>
    <div class="spectrum-operations space-y-6">
      <SpectrumPageHeader
        eyebrow="GOAGENT-KERNEL / GOAGENT-RUNTIME"
        title="智能审阅与编排工作台"
        description="确定性编排质检、AI 风险审阅、检查点人工审批闸与实时事件流。"
      >
        <div class="flex items-center gap-2">
          <span class="spectrum-state-pill" :class="sseConnected ? 'is-active' : 'is-idle'">
            <Wifi :size="14" class="mr-1 inline" />
            {{ sseConnected ? '事件流已连接' : '事件流重连中' }}
            <template v-if="sseReconnects > 0">（重连 {{ sseReconnects }} 次）</template>
          </span>
          <Button variant="outline" size="sm" :loading="loading" @click="loadWorkspace">
            <RefreshCw :size="14" class="mr-1.5" />刷新
          </Button>
        </div>
      </SpectrumPageHeader>

      <!-- Engine capability strip -->
      <section v-if="engineStatus" class="spectrum-panel">
        <div class="spectrum-panel-content flex flex-wrap items-center justify-between gap-4 py-4">
          <div class="flex flex-wrap items-center gap-3">
            <Badge variant="outline" class="gap-1.5">
              <ShieldCheck :size="13" />
              {{ engineStatus.kernel_version || 'goagent-kernel' }}
            </Badge>
            <Badge variant="secondary" class="gap-1.5">
              <Bot :size="13" />
              {{ engineStatus.llm_configured ? `LLM: ${engineStatus.model}` : '离线确定性规则引擎' }}
            </Badge>
            <Badge
              v-if="engineStatus.breaker_state && engineStatus.breaker_state !== 'closed'"
              variant="outline"
              class="border-amber-500/40 bg-amber-500/10 text-amber-800 dark:text-amber-200"
            >
              熔断器: {{ engineStatus.breaker_state }}
            </Badge>
            <span v-if="engineStatus.replica_id" class="text-xs text-muted-foreground">
              副本：<code>{{ engineStatus.replica_id }}</code>
              <template v-if="engineStatus.event_bus_mode"> · 广播：{{ engineStatus.event_bus_mode }}</template>
            </span>
            <span class="text-xs text-muted-foreground">
              工作流引擎：<code>{{ engineStatus.workflow_backend }}</code>
            </span>
            <span v-if="engineStatus.queue_backend && engineStatus.queue_backend !== 'disabled'" class="text-xs text-muted-foreground">
              持久化队列：{{ engineStatus.queue_workers }} Worker（待领 {{ engineStatus.queue_pending || 0 }}）
            </span>
            <span class="text-xs text-muted-foreground">
              托管工具：{{ engineStatus.tools?.length || 0 }} 项
            </span>
          </div>
          <div class="text-xs text-muted-foreground">
            在途运行：<strong>{{ engineStatus.active_runs }}</strong>
          </div>
        </div>
      </section>

      <div class="grid gap-6 lg:grid-cols-12">
        <!-- Main interactive workspace -->
        <div class="space-y-6 lg:col-span-8">
          <section class="spectrum-panel">
            <div class="spectrum-panel-content pt-4">
              <Tabs v-model="activeTab">
                <TabsList class="spectrum-transfer-tabs">
                  <TabsTrigger value="review">发布前审阅与审批</TabsTrigger>
                  <TabsTrigger value="diagnose">跨环境漂移诊断</TabsTrigger>
                  <TabsTrigger value="agent">运维助手会话</TabsTrigger>
                </TabsList>

                <!-- Tab 1: Release Review -->
                <TabsContent value="review" class="mt-5 space-y-5">
                  <div class="grid gap-4 sm:grid-cols-2 lg:grid-cols-4">
                    <div class="space-y-1.5">
                      <Label for="rev-env">环境</Label>
                      <Select v-model="reviewEnv">
                        <SelectTrigger id="rev-env"><SelectValue /></SelectTrigger>
                        <SelectContent class="workspace-select">
                          <SelectItem v-for="env in environments" :key="env.key" :value="env.key">
                            {{ env.name || env.key }} ({{ env.key }})
                          </SelectItem>
                          <SelectItem v-if="environments.length === 0" value="default">default</SelectItem>
                        </SelectContent>
                      </Select>
                    </div>
                    <div class="space-y-1.5">
                      <Label for="rev-pipe">渠道</Label>
                      <Select v-model="reviewPipeline">
                        <SelectTrigger id="rev-pipe"><SelectValue /></SelectTrigger>
                        <SelectContent class="workspace-select">
                          <SelectItem v-for="p in availablePipelines" :key="p.key" :value="p.key">
                            {{ p.name || p.key }} ({{ p.key }})
                          </SelectItem>
                          <SelectItem v-if="availablePipelines.length === 0" value="default">default</SelectItem>
                        </SelectContent>
                      </Select>
                    </div>
                    <div class="space-y-1.5">
                      <Label for="rev-base">基准版本（可选）</Label>
                      <Input id="rev-base" v-model="reviewBaseVersion" placeholder="如 v1" />
                    </div>
                    <div class="space-y-1.5">
                      <Label for="rev-target">目标版本（可选）</Label>
                      <Input id="rev-target" v-model="reviewTargetVersion" placeholder="如 v2" />
                    </div>
                  </div>

                  <div class="space-y-3">
                    <div class="flex items-center justify-between">
                      <Label>待审阅草稿变更（可选，审批通过后经副作用闸幂等写入编辑区）</Label>
                      <Button variant="ghost" size="sm" type="button" @click="addPatchRow">
                        <Plus :size="14" class="mr-1" />新增变更项
                      </Button>
                    </div>
                    <div v-for="(patch, idx) in patches" :key="idx" class="grid gap-2 rounded-xl border border-border/70 bg-card/50 p-3 sm:grid-cols-12">
                      <div class="sm:col-span-3">
                        <Input v-model="patch.alias" placeholder="配置 alias（如 banner.title）" />
                      </div>
                      <div class="sm:col-span-2">
                        <Select v-model="patch.type">
                          <SelectTrigger><SelectValue /></SelectTrigger>
                          <SelectContent class="workspace-select">
                            <SelectItem value="text">text</SelectItem>
                            <SelectItem value="json">json</SelectItem>
                            <SelectItem value="color">color</SelectItem>
                            <SelectItem value="integer">integer</SelectItem>
                            <SelectItem value="web_link">web_link</SelectItem>
                            <SelectItem value="image">image</SelectItem>
                          </SelectContent>
                        </Select>
                      </div>
                      <div class="sm:col-span-6">
                        <Input v-model="patch.content" placeholder="目标值内容" />
                      </div>
                      <div class="flex justify-end sm:col-span-1">
                        <Button variant="ghost" size="icon" type="button" aria-label="删除行" @click="removePatchRow(idx)">
                          <Trash2 :size="14" />
                        </Button>
                      </div>
                    </div>
                  </div>

                  <div class="flex flex-wrap items-center justify-between gap-3 pt-1">
                    <div class="flex flex-wrap items-center gap-4">
                      <label class="flex cursor-pointer items-center gap-2 text-sm text-muted-foreground">
                        <input v-model="reviewApplyOnApprove" type="checkbox" class="rounded border-input" />
                        审批通过后自动写入编辑区草稿（需人工审批闸放行）
                      </label>
                      <label
                        v-if="engineStatus?.queue_backend === 'sqlqueue-worker-pool'"
                        class="flex cursor-pointer items-center gap-2 text-sm text-muted-foreground"
                      >
                        <input v-model="reviewAsyncQueue" type="checkbox" class="rounded border-input" />
                        跨副本异步队列执行
                      </label>
                    </div>
                    <Button :loading="submitting" @click="submitReview">
                      <Play :size="15" class="mr-1.5" />{{ reviewAsyncQueue ? '异步入队审阅工作流' : '启动确定性审阅工作流' }}
                    </Button>
                  </div>
                </TabsContent>

                <!-- Tab 2: Drift Diagnosis -->
                <TabsContent value="diagnose" class="mt-5 space-y-5">
                  <div class="grid gap-4 sm:grid-cols-2 lg:grid-cols-4">
                    <div class="space-y-1.5">
                      <Label for="diag-base-env">基准环境</Label>
                      <Select v-model="diagBaseEnv">
                        <SelectTrigger id="diag-base-env"><SelectValue /></SelectTrigger>
                        <SelectContent class="workspace-select">
                          <SelectItem v-for="env in environments" :key="env.key" :value="env.key">
                            {{ env.name || env.key }}
                          </SelectItem>
                          <SelectItem v-if="environments.length === 0" value="dev">dev</SelectItem>
                        </SelectContent>
                      </Select>
                    </div>
                    <div class="space-y-1.5">
                      <Label for="diag-base-pipe">基准渠道</Label>
                      <Select v-model="diagBasePipeline">
                        <SelectTrigger id="diag-base-pipe"><SelectValue /></SelectTrigger>
                        <SelectContent class="workspace-select">
                          <SelectItem v-for="p in pipelines" :key="p.key" :value="p.key">
                            {{ p.name || p.key }}
                          </SelectItem>
                          <SelectItem v-if="pipelines.length === 0" value="default">default</SelectItem>
                        </SelectContent>
                      </Select>
                    </div>
                    <div class="space-y-1.5">
                      <Label for="diag-env">目标环境</Label>
                      <Select v-model="diagEnv">
                        <SelectTrigger id="diag-env"><SelectValue /></SelectTrigger>
                        <SelectContent class="workspace-select">
                          <SelectItem v-for="env in environments" :key="env.key" :value="env.key">
                            {{ env.name || env.key }}
                          </SelectItem>
                          <SelectItem v-if="environments.length === 0" value="prod">prod</SelectItem>
                        </SelectContent>
                      </Select>
                    </div>
                    <div class="space-y-1.5">
                      <Label for="diag-pipe">目标渠道</Label>
                      <Select v-model="diagPipeline">
                        <SelectTrigger id="diag-pipe"><SelectValue /></SelectTrigger>
                        <SelectContent class="workspace-select">
                          <SelectItem v-for="p in pipelines" :key="p.key" :value="p.key">
                            {{ p.name || p.key }}
                          </SelectItem>
                          <SelectItem v-if="pipelines.length === 0" value="default">default</SelectItem>
                        </SelectContent>
                      </Select>
                    </div>
                  </div>
                  <div class="flex justify-end">
                    <Button :loading="submitting" @click="submitDiagnosis">
                      <GitCompareArrows :size="15" class="mr-1.5" />执行跨环境漂移诊断
                    </Button>
                  </div>
                </TabsContent>

                <!-- Tab 3: Governed Ops Agent -->
                <TabsContent value="agent" class="mt-5 space-y-4">
                  <div class="space-y-3 rounded-xl border border-border/70 bg-card/40 p-4">
                    <div v-if="agentHistory.length === 0" class="text-sm text-muted-foreground">
                      向配置运维助手提问（支持读取环境列表、查看范围配置与静态风险质检；所有工具调用经副作用闸与审计链留痕）。示例：<code>检查 default/default 配置风险</code> 或 <code>查看环境列表</code>。
                    </div>
                    <div v-for="(turn, idx) in agentHistory" :key="idx" class="space-y-1.5">
                      <div class="flex items-center gap-2 text-xs font-medium text-muted-foreground">
                        <span>{{ turn.role === 'user' ? '管理员' : '运维助手' }}</span>
                        <span v-if="turn.meta">
                          · 状态 {{ turn.meta.status }} · {{ turn.meta.rounds }} 回合 · {{ turn.meta.tool_calls }} 次工具调用
                        </span>
                      </div>
                      <div class="whitespace-pre-wrap rounded-lg border border-border/60 bg-background px-3 py-2 text-sm">
                        {{ turn.text }}
                      </div>
                    </div>
                  </div>

                  <div class="space-y-2">
                    <Label for="agent-msg">指令输入</Label>
                    <Textarea id="agent-msg" v-model="agentPrompt" :rows="2" placeholder="输入运维指令，如：检查 default/default 配置风险" />
                  </div>
                  <div class="flex items-center justify-between gap-2">
                    <div class="text-xs text-muted-foreground">
                      当前会话 ID：<code>{{ agentSessionId || '首次发送自动创建' }}</code>
                    </div>
                    <div class="flex gap-2">
                      <Button v-if="agentSessionId" variant="outline" size="sm" @click="cancelAgentSession">
                        <XCircle :size="14" class="mr-1" />取消会话
                      </Button>
                      <Button size="sm" :loading="submitting" @click="sendAgentMessage">
                        <Bot :size="14" class="mr-1.5" />发送指令
                      </Button>
                    </div>
                  </div>
                </TabsContent>
              </Tabs>
            </div>
          </section>

          <!-- Latest report & approval gate -->
          <section v-if="latestResult" class="spectrum-panel">
            <div class="spectrum-panel-header flex items-center justify-between gap-3">
              <div>
                <h2 class="text-base font-semibold">审阅结论与审批闸门</h2>
                <p class="text-xs text-muted-foreground">
                  运行 ID：<code>{{ latestResult.run_id }}</code> · {{ statusLabel(latestResult.status) }}
                </p>
              </div>
              <span class="inline-flex items-center rounded-full border px-2.5 py-0.5 text-xs font-medium" :class="riskBadgeClass(latestResult.risk_level)">
                风险等级：{{ latestResult.risk_level || 'low' }}
              </span>
            </div>
            <div class="spectrum-panel-content space-y-4">
              <Alert v-if="latestResult.status === 'waiting_approval'" class="border-amber-500/40 bg-amber-500/5">
                <AlertTriangle :size="16" class="text-amber-600" />
                <AlertTitle>工作流已挂起等待人工审批</AlertTitle>
                <AlertDescription class="space-y-3">
                  <p>{{ latestResult.pending_prompt || latestResult.summary }}</p>
                  <div class="flex flex-col gap-2 sm:flex-row sm:items-center">
                    <Input v-model="approvalNote" placeholder="填写审批意见（可选，将写入防篡改审计链）" class="bg-background" />
                    <div class="flex shrink-0 gap-2">
                      <Button size="sm" :loading="approving" @click="submitApproval(true)">
                        <CheckCircle2 :size="14" class="mr-1" />批准并续跑
                      </Button>
                      <Button variant="destructive" size="sm" :loading="approving" @click="submitApproval(false)">
                        <XCircle :size="14" class="mr-1" />驳回
                      </Button>
                    </div>
                  </div>
                </AlertDescription>
              </Alert>

              <Alert v-if="latestResult.status === 'queued' || latestResult.status === 'running'" class="border-sky-500/40 bg-sky-500/5">
                <Activity :size="16" class="text-sky-600" />
                <AlertTitle>{{ latestResult.status === 'queued' ? '工作流已进入持久化队列' : '工作流正在跨副本执行' }}</AlertTitle>
                <AlertDescription>
                  {{ runPolling ? '每 1.5 秒自动同步检查点与执行进度，收敛后自动刷新。' : '点击刷新可获取最新执行状态。' }}
                </AlertDescription>
              </Alert>

              <p class="text-sm">{{ latestResult.summary }}</p>

              <div v-if="latestResult.applied_result" class="rounded-lg border border-emerald-500/30 bg-emerald-500/5 px-3 py-2 text-sm text-emerald-800 dark:text-emerald-200">
                审批后执行结果：<code>{{ latestResult.applied_result }}</code>
              </div>

              <div v-if="latestResult.report?.findings?.length" class="space-y-2">
                <h3 class="text-sm font-medium">检出的风险与建议（{{ latestResult.report.findings.length }}）</h3>
                <div class="spectrum-table">
                  <table class="w-full text-left text-sm">
                    <thead>
                      <tr>
                        <th class="py-2 pr-3">级别</th>
                        <th class="py-2 pr-3">配置项</th>
                        <th class="py-2 pr-3">说明</th>
                        <th class="py-2">建议处置</th>
                      </tr>
                    </thead>
                    <tbody>
                      <tr v-for="(f, i) in latestResult.report.findings" :key="i" class="border-t border-border/60">
                        <td class="py-2 pr-3">
                          <span class="inline-flex rounded-full border px-2 py-0.5 text-xs" :class="riskBadgeClass(f.severity)">
                            {{ f.severity }}
                          </span>
                        </td>
                        <td class="py-2 pr-3 font-mono text-xs">{{ f.alias }}</td>
                        <td class="py-2 pr-3">{{ f.message }}</td>
                        <td class="py-2 text-xs text-muted-foreground">{{ f.suggestion || '—' }}</td>
                      </tr>
                    </tbody>
                  </table>
                </div>
              </div>
            </div>
          </section>
        </div>

        <!-- Right sidebar: Run History, Checkpoint Plan & SSE Stream -->
        <div class="space-y-6 lg:col-span-4">
          <section class="spectrum-panel">
            <div class="spectrum-panel-header flex items-center justify-between">
              <h2 class="text-sm font-semibold">编排运行记录</h2>
              <span class="text-xs text-muted-foreground">{{ runs.length }} 条</span>
            </div>
            <div class="spectrum-panel-content space-y-2 max-h-80 overflow-y-auto">
              <div v-if="runs.length === 0" class="py-6 text-center text-sm text-muted-foreground">
                暂无运行记录，可点击左侧发起审阅或诊断
              </div>
              <button
                v-for="run in runs"
                :key="run.run_id"
                type="button"
                class="w-full rounded-xl border px-3 py-2.5 text-left transition hover:bg-accent/50"
                :class="selectedRunId === run.run_id ? 'border-primary bg-accent/40' : 'border-border/70 bg-card/40'"
                @click="selectRun(run.run_id)"
              >
                <div class="flex items-center justify-between gap-2">
                  <span class="text-xs font-medium">
                    {{ run.workflow_type === 'release_review' ? '发布审阅' : '漂移诊断' }} · {{ run.scope }}
                  </span>
                  <span class="text-xs" :class="run.status === 'waiting_approval' ? 'font-semibold text-amber-700' : 'text-muted-foreground'">
                    {{ statusLabel(run.status) }}
                  </span>
                </div>
                <p class="mt-1 truncate text-xs text-muted-foreground">{{ run.summary || run.run_id }}</p>
                <p class="mt-1 text-[11px] text-muted-foreground">{{ formatTime(run.created_at) }}</p>
              </button>
            </div>
          </section>

          <section v-if="selectedDetail" class="spectrum-panel">
            <div class="spectrum-panel-header flex items-center justify-between gap-2">
              <h2 class="text-sm font-semibold">检查点与续跑计划</h2>
              <Button
                v-if="selectedDetail.meta.status === 'failed' || selectedDetail.meta.status === 'interrupted' || selectedDetail.meta.status === 'cancelled'"
                variant="outline"
                size="sm"
                :loading="rerunning"
                @click="submitRerun(selectedDetail.run_id)"
              >
                <RefreshCw :size="13" class="mr-1" />重跑恢复
              </Button>
            </div>
            <div class="spectrum-panel-content space-y-3 text-xs">
              <div class="flex items-center justify-between">
                <span class="text-muted-foreground">已落库序号 Seq</span>
                <code>{{ selectedDetail.snapshot?.seq ?? 0 }}</code>
              </div>
              <div>
                <span class="text-muted-foreground">已完成节点</span>
                <div class="mt-1.5 flex flex-wrap gap-1.5">
                  <Badge v-for="node in selectedDetail.snapshot?.done || []" :key="node" variant="secondary" class="text-[11px]">
                    <CheckCircle2 :size="11" class="mr-1 text-emerald-600" />{{ node }}
                  </Badge>
                  <span v-if="!(selectedDetail.snapshot?.done?.length)" class="text-muted-foreground">尚未完成任何节点</span>
                </div>
              </div>
              <div v-if="selectedDetail.plan">
                <span class="text-muted-foreground">待执行计划（不重放已完成节点）</span>
                <div class="mt-1.5 flex flex-wrap gap-1.5">
                  <Badge v-for="node in selectedDetail.plan.run || []" :key="node" variant="outline" class="text-[11px]">
                    {{ node }}
                  </Badge>
                  <span v-if="!(selectedDetail.plan.run?.length)" class="text-muted-foreground">全部节点已收敛</span>
                </div>
              </div>
            </div>
          </section>

          <section class="spectrum-panel">
            <div class="spectrum-panel-header flex items-center justify-between">
              <h2 class="flex items-center gap-1.5 text-sm font-semibold">
                <Activity :size="14" />实时内核事件流（SSE）
              </h2>
              <span class="text-xs text-muted-foreground">{{ liveEvents.length }} 条</span>
            </div>
            <div class="spectrum-panel-content space-y-1.5 max-h-60 overflow-y-auto text-xs">
              <p v-if="liveEvents.length === 0" class="py-4 text-center text-muted-foreground">
                正在监听工作流与内核事件…
              </p>
              <div v-for="ev in liveEvents" :key="ev.id + ev.type" class="flex items-center justify-between gap-2 rounded-lg border border-border/50 px-2.5 py-1.5">
                <div class="truncate">
                  <code class="font-medium">{{ ev.type }}</code>
                  <span v-if="ev.runId" class="ml-1.5 text-muted-foreground">{{ ev.runId }}</span>
                </div>
                <span class="shrink-0 text-[11px] text-muted-foreground">{{ formatTime(ev.at) }}</span>
              </div>
            </div>
          </section>
        </div>
      </div>
    </div>
  </SpectrumLayout>
</template>
