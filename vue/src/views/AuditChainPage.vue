<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { toast } from 'vue-sonner'
import {
  CheckCircle2,
  ChevronDown,
  ChevronLeft,
  ChevronRight,
  ChevronUp,
  Fingerprint,
  RefreshCw,
  ShieldAlert,
  ShieldCheck,
} from 'lucide-vue-next'
import SpectrumLayout from '@/components/spectrum/SpectrumLayout.vue'
import SpectrumPageHeader from '@/components/spectrum/SpectrumPageHeader.vue'
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import {
  aiApi,
  type AuditChainEntry,
  type AuditVerifyReport,
  type PlatformHealthResponse,
} from '@/lib/api/ai'

const loading = ref(false)
const verifying = ref(false)
const entries = ref<AuditChainEntry[]>([])
const total = ref(0)
const verifyReport = ref<AuditVerifyReport | null>(null)
const platformHealth = ref<PlatformHealthResponse | null>(null)
const expandedId = ref<string>('')

const pageSize = 25
const currentPage = ref(1)
const filterResourceType = ref('all')
const filterAction = ref('')
const filterActor = ref('')

const totalPages = computed(() => Math.max(1, Math.ceil(total.value / pageSize)))
const canPrevPage = computed(() => currentPage.value > 1)
const canNextPage = computed(() => currentPage.value < totalPages.value)

function formatTime(ts?: string) {
  if (!ts) return '—'
  const d = new Date(ts)
  if (Number.isNaN(d.getTime())) return ts
  return d.toLocaleString('zh-CN', { hour12: false })
}

function toggleExpand(id: string) {
  expandedId.value = expandedId.value === id ? '' : id
}

function applyFilters() {
  currentPage.value = 1
  void loadAudit()
}

function goPrevPage() {
  if (!canPrevPage.value) return
  currentPage.value -= 1
  void loadAudit()
}

function goNextPage() {
  if (!canNextPage.value) return
  currentPage.value += 1
  void loadAudit()
}

async function loadAudit() {
  loading.value = true
  try {
    const [list, report, health] = await Promise.all([
      aiApi.auditList({
        resource_type: filterResourceType.value === 'all' ? undefined : filterResourceType.value,
        action: filterAction.value.trim() || undefined,
        actor: filterActor.value.trim() || undefined,
        limit: pageSize,
        offset: (currentPage.value - 1) * pageSize,
      }),
      aiApi.auditVerify(),
      aiApi.auditHealth(),
    ])
    entries.value = list.items || []
    total.value = list.total || 0
    if (currentPage.value > totalPages.value) {
      currentPage.value = totalPages.value
    }
    verifyReport.value = report
    platformHealth.value = health
  } catch (err) {
    toast.error(err instanceof Error ? err.message : '加载审计账本失败')
  } finally {
    loading.value = false
  }
}

async function runVerify() {
  verifying.value = true
  try {
    const report = await aiApi.auditVerify()
    verifyReport.value = report
    if (report.valid) {
      toast.success(`哈希链校验通过（共核验 ${report.total} 条记录，无篡改）`)
    } else {
      toast.error(`检测到审计链在 Seq ${report.first_broken_seq} 处断裂：${report.reason || '内容被修改'}`)
    }
  } catch (err) {
    toast.error(err instanceof Error ? err.message : '校验失败')
  } finally {
    verifying.value = false
  }
}

onMounted(() => {
  void loadAudit()
})
</script>

<template>
  <SpectrumLayout>
    <div class="spectrum-operations space-y-6">
      <SpectrumPageHeader
        eyebrow="OEKIT/AUDITCHAIN + OAGENTKIT/OBS"
        title="防篡改审计账本"
        description="覆盖配置变更、发布切换与 AI 审批动作的 SHA-256 哈希链审计留痕，敏感凭据自动脱敏。"
      >
        <div class="flex items-center gap-2">
          <Button variant="outline" size="sm" :loading="verifying" @click="runVerify">
            <Fingerprint :size="14" class="mr-1.5" />校验哈希链
          </Button>
          <Button size="sm" :loading="loading" @click="loadAudit">
            <RefreshCw :size="14" class="mr-1.5" />刷新
          </Button>
        </div>
      </SpectrumPageHeader>

      <!-- Cryptographic verification banner -->
      <Alert
        v-if="verifyReport"
        :class="verifyReport.valid ? 'border-emerald-500/40 bg-emerald-500/5' : 'border-red-500/40 bg-red-500/5'"
      >
        <component :is="verifyReport.valid ? ShieldCheck : ShieldAlert" :size="16" :class="verifyReport.valid ? 'text-emerald-600' : 'text-red-600'" />
        <AlertTitle>
          {{ verifyReport.valid ? '审计哈希链完整可信' : '检测到审计链完整性异常' }}
        </AlertTitle>
        <AlertDescription>
          <span v-if="verifyReport.valid">
            共验证 <strong>{{ verifyReport.total }}</strong> 条记录，当前校验时间：{{ formatTime(verifyReport.verified_at) }}。
          </span>
          <span v-else>
            首个异常序号 Seq <strong>{{ verifyReport.first_broken_seq }}</strong>（ID: <code>{{ verifyReport.broken_id }}</code>），原因：{{ verifyReport.reason }}。
          </span>
        </AlertDescription>
      </Alert>

      <!-- Platform foundation health summary -->
      <section v-if="platformHealth" class="spectrum-panel">
        <div class="spectrum-panel-content flex flex-wrap items-center gap-3 py-4 text-xs">
          <Badge variant="outline" class="gap-1">
            <CheckCircle2 :size="12" class="text-emerald-600" />
            服务：{{ platformHealth.service }}
          </Badge>
          <Badge variant="secondary">
            AI 编排引擎：{{ platformHealth.ai_enabled ? '已启用' : '未启用' }}
          </Badge>
          <Badge variant="secondary">
            Prometheus 指标：{{ platformHealth.metrics_enabled ? '已开启' : '默认关闭' }}
          </Badge>
          <Badge variant="secondary">
            OpenTelemetry 追踪：{{ platformHealth.tracing_enabled ? '已开启' : '默认关闭' }}
          </Badge>
          <Badge v-if="platformHealth.ai?.event_bus_mode" variant="outline">
            SSE 广播：{{ platformHealth.ai.event_bus_mode }}
          </Badge>
          <Badge
            v-if="platformHealth.ai?.queue_backend && platformHealth.ai.queue_backend !== 'disabled'"
            :variant="(platformHealth.ai.queue_dead_letter || 0) > 0 ? 'destructive' : 'outline'"
          >
            队列：待领 {{ platformHealth.ai.queue_pending || 0 }} · 运行 {{ platformHealth.ai.queue_running || 0 }}
            <template v-if="(platformHealth.ai.queue_dead_letter || 0) > 0"> · 死信 {{ platformHealth.ai.queue_dead_letter }}</template>
          </Badge>
          <Badge
            v-if="platformHealth.ai?.breaker_state"
            :variant="platformHealth.ai.breaker_state === 'closed' ? 'outline' : 'secondary'"
            :class="platformHealth.ai.breaker_state === 'closed' ? '' : 'border-amber-500/40 bg-amber-500/10 text-amber-800 dark:text-amber-200'"
          >
            LLM 熔断：{{ platformHealth.ai.breaker_state }}
            <template v-if="(platformHealth.ai.breaker_fallbacks || 0) > 0">（降级 {{ platformHealth.ai.breaker_fallbacks }} 次）</template>
          </Badge>
          <Badge v-if="platformHealth.ai?.replica_id" variant="outline">
            副本：<code>{{ platformHealth.ai.replica_id }}</code>
          </Badge>
          <span class="text-muted-foreground">BasePath：<code>{{ platformHealth.base_path || '/' }}</code></span>
        </div>
      </section>

      <!-- Filters & Ledger Table -->
      <section class="spectrum-panel">
        <div class="spectrum-panel-header flex flex-wrap items-end justify-between gap-4">
          <div>
            <h2 class="text-base font-semibold">审计事件流</h2>
            <p class="text-xs text-muted-foreground">当前共 {{ total }} 条防篡改记录</p>
          </div>
          <div class="flex flex-wrap items-end gap-3">
            <div class="space-y-1">
              <Label for="audit-res" class="text-xs">资源类型</Label>
              <Select v-model="filterResourceType" @update:model-value="applyFilters">
                <SelectTrigger id="audit-res" class="w-36"><SelectValue /></SelectTrigger>
                <SelectContent class="workspace-select">
                  <SelectItem value="all">全部类型</SelectItem>
                  <SelectItem value="config">配置 (config)</SelectItem>
                  <SelectItem value="release">版本 (release)</SelectItem>
                  <SelectItem value="workflow">编排工作流</SelectItem>
                  <SelectItem value="agent_session">Agent 会话</SelectItem>
                </SelectContent>
              </Select>
            </div>
            <div class="space-y-1">
              <Label for="audit-action" class="text-xs">动作</Label>
              <Input
                id="audit-action"
                v-model="filterAction"
                placeholder="如 release.activate"
                class="w-40"
                @keyup.enter="applyFilters"
              />
            </div>
            <div class="space-y-1">
              <Label for="audit-actor" class="text-xs">操作人</Label>
              <Input
                id="audit-actor"
                v-model="filterActor"
                placeholder="按操作人筛选"
                class="w-36"
                @keyup.enter="applyFilters"
              />
            </div>
          </div>
        </div>

        <div class="spectrum-panel-content">
          <div v-if="entries.length === 0" class="py-10 text-center text-sm text-muted-foreground">
            暂无匹配的审计记录
          </div>
          <div v-else class="spectrum-table">
            <table class="w-full text-left text-sm">
              <thead>
                <tr>
                  <th class="py-2 pr-3">Seq</th>
                  <th class="py-2 pr-3">时间</th>
                  <th class="py-2 pr-3">操作人</th>
                  <th class="py-2 pr-3">动作</th>
                  <th class="py-2 pr-3">范围 / 对象</th>
                  <th class="py-2 pr-3">摘要</th>
                  <th class="py-2 text-right">哈希证明</th>
                </tr>
              </thead>
              <tbody>
                <template v-for="item in entries" :key="item.id">
                  <tr class="border-t border-border/60 hover:bg-accent/30">
                    <td class="py-2.5 pr-3 font-mono text-xs">#{{ item.seq }}</td>
                    <td class="py-2.5 pr-3 text-xs text-muted-foreground">{{ formatTime(item.occurred_at) }}</td>
                    <td class="py-2.5 pr-3 font-medium">{{ item.actor }}</td>
                    <td class="py-2.5 pr-3">
                      <Badge variant="outline" class="font-mono text-[11px]">{{ item.action }}</Badge>
                    </td>
                    <td class="py-2.5 pr-3 text-xs">
                      <div>{{ item.scope || '—' }}</div>
                      <div class="font-mono text-[11px] text-muted-foreground">{{ item.resource_id }}</div>
                    </td>
                    <td class="py-2.5 pr-3 text-xs">{{ item.summary }}</td>
                    <td class="py-2.5 text-right">
                      <Button variant="ghost" size="sm" @click="toggleExpand(item.id)">
                        <code class="text-[11px]">{{ item.entry_hash.slice(0, 10) }}…</code>
                        <ChevronUp v-if="expandedId === item.id" :size="14" class="ml-1" />
                        <ChevronDown v-else :size="14" class="ml-1" />
                      </Button>
                    </td>
                  </tr>
                  <tr v-if="expandedId === item.id" class="bg-muted/30">
                    <td colspan="7" class="px-4 py-3 text-xs">
                      <div class="grid gap-2 sm:grid-cols-2">
                        <div>
                          <span class="text-muted-foreground">PrevHash：</span>
                          <code class="break-all">{{ item.prev_hash }}</code>
                        </div>
                        <div>
                          <span class="text-muted-foreground">EntryHash：</span>
                          <code class="break-all">{{ item.entry_hash }}</code>
                        </div>
                        <div>
                          <span class="text-muted-foreground">Audit ID：</span>
                          <code>{{ item.id }}</code>
                        </div>
                        <div>
                          <span class="text-muted-foreground">Request ID：</span>
                          <code>{{ item.request_id || '—' }}</code>
                        </div>
                      </div>
                      <div v-if="item.detail_json" class="mt-2">
                        <span class="text-muted-foreground">脱敏详情：</span>
                        <pre class="mt-1 overflow-x-auto rounded bg-background p-2 font-mono text-[11px]">{{ item.detail_json }}</pre>
                      </div>
                    </td>
                  </tr>
                </template>
              </tbody>
            </table>
            <div class="flex items-center justify-between border-t border-border/60 pt-3 text-xs text-muted-foreground">
              <span>第 {{ currentPage }} / {{ totalPages }} 页 · 共 {{ total }} 条</span>
              <div class="flex items-center gap-2">
                <Button variant="outline" size="sm" :disabled="!canPrevPage || loading" @click="goPrevPage">
                  <ChevronLeft :size="14" class="mr-1" />上一页
                </Button>
                <Button variant="outline" size="sm" :disabled="!canNextPage || loading" @click="goNextPage">
                  下一页<ChevronRight :size="14" class="ml-1" />
                </Button>
              </div>
            </div>
          </div>
        </div>
      </section>
    </div>
  </SpectrumLayout>
</template>
