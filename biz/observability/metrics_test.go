package observability

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

func TestDomainMetricsRegisterAndGatherAllFamilies(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewDomainMetrics(reg)

	m.RecordWorkflowRun("release_review", "succeeded", 0.42)
	m.WorkflowRerunsTotal.Inc()
	m.ApprovalsTotal.WithLabelValues("approved").Inc()
	m.AsyncQueueEnqueued.Inc()
	m.ReconcileRecovered.WithLabelValues("boot").Add(2)
	m.LLMBreakerFallbacks.Inc()
	m.SetLLMBreakerState("open")
	m.AuditEntriesTotal.Add(5)
	m.AuditVerifyValid.Set(1)
	m.AuditLockRetries.Inc()
	m.SSEEventsPublished.WithLabelValues("remote").Inc()
	m.SSEReconnectsTotal.Inc()
	m.CacheTwoLevelHits.WithLabelValues("l1").Add(10)
	m.CacheTwoLevelHits.WithLabelValues("l2").Add(3)
	m.CacheTwoLevelMisses.Inc()
	m.CacheTwoLevelEvictions.Add(4)
	m.Runtime304Total.Inc()
	m.RuntimeSnapshotHits.Inc()
	m.RuntimeZip304Total.Inc()
	m.RuntimeZipCacheHits.Inc()
	m.WriteLockDuration.Observe(0.01)
	m.WriteLockTimeouts.Inc()
	m.WriteLockReleaseErrors.Inc()
	m.MinioBreakerRejects.Inc()
	m.AuthLockoutsTotal.Inc()

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	got := make(map[string]bool, len(families))
	for _, f := range families {
		got[f.GetName()] = true
	}
	expected := []string{
		"rainbow_bridge_ai_workflow_runs_total",
		"rainbow_bridge_ai_workflow_duration_seconds",
		"rainbow_bridge_ai_workflow_reruns_total",
		"rainbow_bridge_ai_approvals_total",
		"rainbow_bridge_ai_async_queue_enqueued_total",
		"rainbow_bridge_ai_reconcile_recovered_total",
		"rainbow_bridge_ai_llm_breaker_fallbacks_total",
		"rainbow_bridge_ai_llm_breaker_state",
		"rainbow_bridge_audit_entries_total",
		"rainbow_bridge_audit_verify_valid",
		"rainbow_bridge_audit_lock_retries_total",
		"rainbow_bridge_sse_events_published_total",
		"rainbow_bridge_sse_reconnects_total",
		"rainbow_bridge_cache_twolevel_hits_total",
		"rainbow_bridge_cache_twolevel_misses_total",
		"rainbow_bridge_cache_twolevel_evictions_total",
		"rainbow_bridge_runtime_http_304_not_modified_total",
		"rainbow_bridge_runtime_snapshot_cache_hits_total",
		"rainbow_bridge_runtime_zip_export_304_not_modified_total",
		"rainbow_bridge_runtime_zip_export_cache_hits_total",
		"rainbow_bridge_writelock_acquire_duration_seconds",
		"rainbow_bridge_writelock_timeouts_total",
		"rainbow_bridge_writelock_release_errors_total",
		"rainbow_bridge_storage_minio_breaker_rejections_total",
		"rainbow_bridge_auth_lockouts_total",
	}
	for _, name := range expected {
		if !got[name] {
			t.Fatalf("expected metric family %q to be registered and gathered; got=%v", name, got)
		}
	}
}
