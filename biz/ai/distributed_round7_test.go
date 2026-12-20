package ai

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/yi-nology/goagent-runtime/chat"
	"github.com/yi-nology/rainbow_bridge/biz/observability"
)

func TestDomainMetricsUpdatedByEndToEndWorkflowBreakerAndSSE(t *testing.T) {
	// Ensure process-wide Default() metrics are initialized on prometheus.DefaultGatherer.
	_ = observability.Default()

	dbPath := filepath.Join(t.TempDir(), "metrics_e2e.db")
	seedDB := openSharedSQLiteDB(t, dbPath)
	seedSharedSchema(t, seedDB)

	broker := NewInMemoryClusterBus()
	podA, _, ledgerA := buildReplicaEngineWithBus(t, openSharedSQLiteDB(t, dbPath), broker.Replica())
	podB, _, _ := buildReplicaEngineWithBus(t, openSharedSQLiteDB(t, dbPath), broker.Replica())

	ctx := context.Background()
	// 1. Workflow + Approval + Audit metrics
	res, err := podA.StartReleaseReview(ctx, "obs-op", ReleaseReviewRequest{
		EnvironmentKey: "dev",
		PipelineKey:    "web",
		ApplyOnApprove: true,
		Patches:        []ConfigPatch{{Alias: "banner.title", Type: "text", Content: "MetricTest"}},
	})
	if err != nil {
		t.Fatalf("StartReleaseReview: %v", err)
	}
	if _, err := podB.ApproveWorkflow(ctx, "obs-op", res.RunID, res.PendingToken, true, "metrics ok"); err != nil {
		t.Fatalf("ApproveWorkflow: %v", err)
	}
	if rep, err := ledgerA.Verify(ctx); err != nil || !rep.Valid {
		t.Fatalf("audit verify: rep=%+v err=%v", rep, err)
	}

	// 2. LLM breaker fallback metric
	stub := &stubChatModel{}
	stub.fail.Store(true)
	rm := newResilientChatModel(stub, resilientChatConfig{ConsecutiveFailures: 1})
	_ = runModelOrFallback(ctx, rm, "release_review", "sys", "usr", func() ReviewReport {
		return ReviewReport{Mode: "deterministic", Summary: "fallback", RiskLevel: "low", Recommended: "approve"}
	})

	// 3. Verify all metric families are present and non-zero in prometheus.DefaultGatherer
	// (the exact gatherer served by oekit/hertz/metrics.MetricsHandler at /metrics).
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("DefaultGatherer.Gather: %v", err)
	}
	seen := make(map[string]float64, len(families))
	for _, f := range families {
		if len(f.GetMetric()) == 0 {
			continue
		}
		if c := f.GetMetric()[0].GetCounter(); c != nil {
			seen[f.GetName()] += c.GetValue()
		} else if g := f.GetMetric()[0].GetGauge(); g != nil {
			seen[f.GetName()] += g.GetValue()
		} else if h := f.GetMetric()[0].GetHistogram(); h != nil {
			seen[f.GetName()] += float64(h.GetSampleCount())
		}
	}
	_ = chat.RoleUser

	mustBePositive := []string{
		"rainbow_bridge_ai_workflow_runs_total",
		"rainbow_bridge_ai_approvals_total",
		"rainbow_bridge_ai_llm_breaker_fallbacks_total",
		"rainbow_bridge_audit_entries_total",
		"rainbow_bridge_sse_events_published_total",
	}
	for _, name := range mustBePositive {
		if seen[name] <= 0 {
			t.Fatalf("expected positive sample for %s in DefaultGatherer, got %v (all=%v)", name, seen[name], seen)
		}
	}
	if seen["rainbow_bridge_audit_verify_valid"] != 1 {
		t.Fatalf("expected audit_verify_valid == 1, got %v", seen["rainbow_bridge_audit_verify_valid"])
	}
}
