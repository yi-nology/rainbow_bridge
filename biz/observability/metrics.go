package observability

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
)

// DomainMetrics holds Rainbow Bridge's low-cardinality Prometheus metrics covering
// distributed workflows, approvals, LLM circuit breaker fallbacks, two-level cache,
// tamper-evident audit ledger, orphan reconciliation, and cross-replica SSE fan-out.
type DomainMetrics struct {
	WorkflowRunsTotal      *prometheus.CounterVec
	WorkflowDurationSec    *prometheus.HistogramVec
	ApprovalsTotal         *prometheus.CounterVec
	AsyncQueueEnqueued     prometheus.Counter
	ReconcileRecovered     *prometheus.CounterVec
	LLMBreakerFallbacks    prometheus.Counter
	LLMBreakerState        *prometheus.GaugeVec
	WorkflowRerunsTotal    prometheus.Counter
	AuditEntriesTotal      prometheus.Counter
	AuditVerifyValid       prometheus.Gauge
	AuditLockRetries       prometheus.Counter
	SSEEventsPublished     *prometheus.CounterVec
	SSEReconnectsTotal     prometheus.Counter
	CacheTwoLevelHits      *prometheus.CounterVec
	CacheTwoLevelMisses    prometheus.Counter
	CacheTwoLevelEvictions prometheus.Counter
	Runtime304Total        prometheus.Counter
	RuntimeSnapshotHits    prometheus.Counter
	RuntimeZip304Total     prometheus.Counter
	RuntimeZipCacheHits    prometheus.Counter
	WriteLockDuration      prometheus.Histogram
	WriteLockTimeouts      prometheus.Counter
	WriteLockReleaseErrors prometheus.Counter
	MinioBreakerRejects    prometheus.Counter
	AuthLockoutsTotal      prometheus.Counter
}

// NewDomainMetrics constructs and registers all domain metrics onto reg.
// When reg is nil, metrics are registered onto prometheus.DefaultRegisterer so
// oekit/hertz/metrics.MetricsHandler() automatically exposes them at /metrics.
func NewDomainMetrics(reg prometheus.Registerer) *DomainMetrics {
	if reg == nil {
		reg = prometheus.DefaultRegisterer
	}
	m := &DomainMetrics{
		WorkflowRunsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "rainbow_bridge",
			Subsystem: "ai",
			Name:      "workflow_runs_total",
			Help:      "Total AI workflow runs by workflow type and terminal/pause status.",
		}, []string{"workflow_type", "status"}),
		WorkflowDurationSec: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: "rainbow_bridge",
			Subsystem: "ai",
			Name:      "workflow_duration_seconds",
			Help:      "End-to-end AI workflow execution latency in seconds.",
			Buckets:   []float64{0.01, 0.05, 0.1, 0.5, 1, 2.5, 5, 15, 30},
		}, []string{"workflow_type", "status"}),
		ApprovalsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "rainbow_bridge",
			Subsystem: "ai",
			Name:      "approvals_total",
			Help:      "Total human-in-the-loop workflow approval decisions.",
		}, []string{"decision"}),
		AsyncQueueEnqueued: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "rainbow_bridge",
			Subsystem: "ai",
			Name:      "async_queue_enqueued_total",
			Help:      "Total durable async workflow tasks enqueued into sqlqueue.",
		}),
		ReconcileRecovered: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "rainbow_bridge",
			Subsystem: "ai",
			Name:      "reconcile_recovered_total",
			Help:      "Total stalled/orphaned workflows converged by kernel reconciler.",
		}, []string{"path"}),
		LLMBreakerFallbacks: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "rainbow_bridge",
			Subsystem: "ai",
			Name:      "llm_breaker_fallbacks_total",
			Help:      "Total LLM requests short-circuited by the circuit breaker into deterministic rule fallback.",
		}),
		LLMBreakerState: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: "rainbow_bridge",
			Subsystem: "ai",
			Name:      "llm_breaker_state",
			Help:      "Current LLM circuit breaker state (1 for active state, 0 otherwise).",
		}, []string{"state"}),
		WorkflowRerunsTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "rainbow_bridge",
			Subsystem: "ai",
			Name:      "workflow_reruns_total",
			Help:      "Total admin-triggered recovery reruns of workflows via /api/v1/ai/workflows/:run_id/rerun.",
		}),
		AuditEntriesTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "rainbow_bridge",
			Subsystem: "audit",
			Name:      "entries_total",
			Help:      "Total tamper-evident SHA-256 audit chain entries appended.",
		}),
		AuditVerifyValid: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "rainbow_bridge",
			Subsystem: "audit",
			Name:      "verify_valid",
			Help:      "Result of the latest cryptographic audit chain verification (1=valid, 0=tampered).",
		}),
		AuditLockRetries: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "rainbow_bridge",
			Subsystem: "audit",
			Name:      "lock_retries_total",
			Help:      "Total multi-replica audit chain append lock or conflict retries.",
		}),
		SSEEventsPublished: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "rainbow_bridge",
			Subsystem: "sse",
			Name:      "events_published_total",
			Help:      "Total SSE events published locally or received from peer replicas.",
		}, []string{"source"}),
		SSEReconnectsTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "rainbow_bridge",
			Subsystem: "sse",
			Name:      "reconnects_total",
			Help:      "Total cross-replica SSE event bus reconnection attempts after transient broker disconnect.",
		}),
		CacheTwoLevelHits: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "rainbow_bridge",
			Subsystem: "cache",
			Name:      "twolevel_hits_total",
			Help:      "Total two-level config cache hits by cache tier (l1 or l2).",
		}, []string{"level"}),
		CacheTwoLevelMisses: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "rainbow_bridge",
			Subsystem: "cache",
			Name:      "twolevel_misses_total",
			Help:      "Total two-level config cache misses.",
		}),
		CacheTwoLevelEvictions: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "rainbow_bridge",
			Subsystem: "cache",
			Name:      "twolevel_evictions_total",
			Help:      "Total local L1 cache evictions triggered by writes or cross-replica Pub/Sub broadcasts.",
		}),
		Runtime304Total: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "rainbow_bridge",
			Subsystem: "runtime",
			Name:      "http_304_not_modified_total",
			Help:      "Total runtime config polls answered with HTTP 304 Not Modified via ETag.",
		}),
		RuntimeSnapshotHits: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "rainbow_bridge",
			Subsystem: "runtime",
			Name:      "snapshot_cache_hits_total",
			Help:      "Total immutable verified runtime snapshot cache hits avoiding repeated storage/hash reads.",
		}),
		RuntimeZip304Total: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "rainbow_bridge",
			Subsystem: "runtime",
			Name:      "zip_export_304_not_modified_total",
			Help:      "Total static release ZIP export requests short-circuited with HTTP 304 via If-None-Match.",
		}),
		RuntimeZipCacheHits: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "rainbow_bridge",
			Subsystem: "runtime",
			Name:      "zip_export_cache_hits_total",
			Help:      "Total static release ZIP exports served from the bounded immutable archive cache.",
		}),
		WriteLockDuration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: "rainbow_bridge",
			Subsystem: "writelock",
			Name:      "acquire_duration_seconds",
			Help:      "Time spent waiting to acquire the distributed write lock in seconds.",
			Buckets:   []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5},
		}),
		WriteLockTimeouts: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "rainbow_bridge",
			Subsystem: "writelock",
			Name:      "timeouts_total",
			Help:      "Total write requests rejected with HTTP 503 due to distributed write lock acquisition timeout.",
		}),
		WriteLockReleaseErrors: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "rainbow_bridge",
			Subsystem: "writelock",
			Name:      "release_errors_total",
			Help:      "Total failures releasing the distributed write lock after handler execution.",
		}),
		MinioBreakerRejects: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "rainbow_bridge",
			Subsystem: "storage",
			Name:      "minio_breaker_rejections_total",
			Help:      "Total MinIO storage calls short-circuited by the MinIO circuit breaker.",
		}),
		AuthLockoutsTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "rainbow_bridge",
			Subsystem: "auth",
			Name:      "lockouts_total",
			Help:      "Total client IP lockouts triggered by repeated failed admin login attempts.",
		}),
	}

	reg.MustRegister(
		m.WorkflowRunsTotal,
		m.WorkflowDurationSec,
		m.ApprovalsTotal,
		m.AsyncQueueEnqueued,
		m.ReconcileRecovered,
		m.LLMBreakerFallbacks,
		m.LLMBreakerState,
		m.WorkflowRerunsTotal,
		m.AuditEntriesTotal,
		m.AuditVerifyValid,
		m.AuditLockRetries,
		m.SSEEventsPublished,
		m.SSEReconnectsTotal,
		m.CacheTwoLevelHits,
		m.CacheTwoLevelMisses,
		m.CacheTwoLevelEvictions,
		m.Runtime304Total,
		m.RuntimeSnapshotHits,
		m.RuntimeZip304Total,
		m.RuntimeZipCacheHits,
		m.WriteLockDuration,
		m.WriteLockTimeouts,
		m.WriteLockReleaseErrors,
		m.MinioBreakerRejects,
		m.AuthLockoutsTotal,
	)
	m.SetLLMBreakerState("closed")
	m.AuditVerifyValid.Set(1)
	return m
}

// SetLLMBreakerState updates the one-hot gauge across closed/open/half-open.
func (m *DomainMetrics) SetLLMBreakerState(state string) {
	if m == nil || m.LLMBreakerState == nil {
		return
	}
	for _, s := range []string{"closed", "open", "half-open"} {
		if s == state {
			m.LLMBreakerState.WithLabelValues(s).Set(1)
		} else {
			m.LLMBreakerState.WithLabelValues(s).Set(0)
		}
	}
}

// RecordWorkflowRun records workflow run count and duration.
func (m *DomainMetrics) RecordWorkflowRun(wfType, status string, durationSec float64) {
	if m == nil {
		return
	}
	m.WorkflowRunsTotal.WithLabelValues(wfType, status).Inc()
	m.WorkflowDurationSec.WithLabelValues(wfType, status).Observe(durationSec)
}

var (
	defaultDomainMetricsOnce sync.Once
	defaultDomainMetrics     *DomainMetrics
)

// DomainGatherer returns the Prometheus Gatherer holding all DomainMetrics collectors.
func DomainGatherer() prometheus.Gatherer {
	return prometheus.DefaultGatherer
}

// Default returns the process-wide singleton DomainMetrics registered on
// prometheus.DefaultRegisterer (automatically included in /metrics).
func Default() *DomainMetrics {
	defaultDomainMetricsOnce.Do(func() {
		defaultDomainMetrics = NewDomainMetrics(prometheus.DefaultRegisterer)
	})
	return defaultDomainMetrics
}
