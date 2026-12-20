package ai

import (
	"context"
	stderrors "errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/oekit/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/yi-nology/goagent-kernel/eventbus"
	"github.com/yi-nology/goagent-kernel/taskboard"
	"github.com/yi-nology/goagent-runtime/runtime"
	"github.com/yi-nology/goagent-runtime/workflow"
	"github.com/yi-nology/rainbow_bridge/biz/audit"
	"github.com/yi-nology/rainbow_bridge/biz/observability"
)

func TestRerunWorkflowCrossReplicaRecoveryAndOwnershipGate(t *testing.T) {
	_ = observability.Default()

	dbPath := filepath.Join(t.TempDir(), "round18_rerun.db")
	seedDB := openSharedSQLiteDB(t, dbPath)
	seedSharedSchema(t, seedDB)

	broker := NewInMemoryClusterBus()
	podA, _, ledgerA := buildReplicaEngineWithBus(t, openSharedSQLiteDB(t, dbPath), broker.Replica())
	podB, _, _ := buildReplicaEngineWithBus(t, openSharedSQLiteDB(t, dbPath), broker.Replica())

	ctx := context.Background()

	// 1. Unknown run_id returns NotFound.
	if _, err := podB.RerunWorkflow(ctx, "ops-b", "diag-does-not-exist", RerunWorkflowRequest{}); err == nil {
		t.Fatal("expected error for unknown run_id")
	} else if be, ok := errors.AsBizError(err); !ok || be.HTTPCode != 404 {
		t.Fatalf("expected 404 NotFound, got %v", err)
	}

	// 2. Start a drift_diagnosis workflow on podA, then selectively rerun on podB.
	orig, err := podA.StartDriftDiagnosis(ctx, "ops-a", DriftDiagnosisRequest{
		EnvironmentKey: "dev",
		PipelineKey:    "web",
	})
	if err != nil {
		t.Fatalf("StartDriftDiagnosis: %v", err)
	}
	if orig.Status != "succeeded" {
		t.Fatalf("initial drift_diagnosis status = %q, want succeeded", orig.Status)
	}

	beforeReruns := aiCounterValue(t, observability.Default().WorkflowRerunsTotal)

	rerunRes, err := podB.RerunWorkflow(ctx, "ops-b", orig.RunID, RerunWorkflowRequest{})
	if err != nil {
		t.Fatalf("RerunWorkflow on podB: %v", err)
	}
	if rerunRes.Status != "succeeded" {
		t.Fatalf("rerun status = %q, want succeeded", rerunRes.Status)
	}
	if rerunRes.RunID != orig.RunID {
		t.Fatalf("rerun run_id = %q, want %q", rerunRes.RunID, orig.RunID)
	}
	if afterReruns := aiCounterValue(t, observability.Default().WorkflowRerunsTotal); afterReruns != beforeReruns+1 {
		t.Fatalf("WorkflowRerunsTotal delta = %v, want 1", afterReruns-beforeReruns)
	}

	// Verify metadata updated with podB replica and audit chain includes ai.workflow.rerun.
	detail, err := podA.GetWorkflowRun(ctx, orig.RunID)
	if err != nil {
		t.Fatalf("GetWorkflowRun: %v", err)
	}
	meta, ok := detail["meta"].(WorkflowRunMeta)
	if !ok || meta.ReplicaID != podB.replicaID {
		t.Fatalf("expected meta.ReplicaID=%q, got %+v", podB.replicaID, detail["meta"])
	}
	items, total, err := ledgerA.List(ctx, audit.ListQuery{Action: "ai.workflow.rerun"})
	if err != nil || total < 1 || len(items) < 1 {
		t.Fatalf("expected ai.workflow.rerun audit entry, total=%d err=%v", total, err)
	}
	if rep, err := ledgerA.Verify(ctx); err != nil || !rep.Valid {
		t.Fatalf("audit chain verify failed: rep=%+v err=%v", rep, err)
	}

	// 3. Cross-replica ownership exclusivity: when another replica holds the BoardRunGate lease,
	// RerunWorkflow must return workflow.ErrRunTaken rather than running concurrently.
	otherGate, err := workflow.BoardRunGate(podA.board, taskboard.AgentID("pod-lock-holder"))
	if err != nil {
		t.Fatalf("BoardRunGate: %v", err)
	}
	lease, err := otherGate.Acquire(ctx, orig.RunID, runtime.DefaultOwnershipTTL)
	if err != nil {
		t.Fatalf("otherGate.Acquire: %v", err)
	}
	_, rerunErr := podB.RerunWorkflow(ctx, "ops-b", orig.RunID, RerunWorkflowRequest{})
	if !stderrors.Is(rerunErr, workflow.ErrRunTaken) {
		_ = lease.Release(ctx)
		t.Fatalf("expected workflow.ErrRunTaken while lease held elsewhere, got %v", rerunErr)
	}
	if err := lease.Release(ctx); err != nil {
		t.Fatalf("lease.Release: %v", err)
	}

	// After lease release, selective node rerun succeeds cleanly.
	if _, err := podB.RerunWorkflow(ctx, "ops-b", orig.RunID, RerunWorkflowRequest{
		NodeIDs: []string{"diagnose"},
	}); err != nil {
		t.Fatalf("selective node rerun after lease release: %v", err)
	}
}

func TestGormEventStorePruneOlderThan(t *testing.T) {
	_ = observability.Default()

	dbPath := filepath.Join(t.TempDir(), "round18_prune.db")
	db := openSharedSQLiteDB(t, dbPath)
	seedSharedSchema(t, db)
	if err := db.AutoMigrate(&WorkflowEventRow{}); err != nil {
		t.Fatalf("migrate WorkflowEventRow: %v", err)
	}

	ctx := context.Background()
	store := NewGormEventStore(db)

	now := time.Now().UTC()
	for i := 0; i < 5; i++ {
		if _, err := store.Insert(ctx, eventbus.Event{
			SessionID:  "run-old",
			Type:       "workflow.step",
			Payload:    map[string]any{"i": i},
			OccurredAt: now.Add(-45 * 24 * time.Hour),
		}); err != nil {
			t.Fatalf("insert old %d: %v", i, err)
		}
	}
	for i := 0; i < 3; i++ {
		if _, err := store.Insert(ctx, eventbus.Event{
			SessionID:  "run-fresh",
			Type:       "workflow.step",
			Payload:    map[string]any{"i": i},
			OccurredAt: now.Add(-1 * time.Hour),
		}); err != nil {
			t.Fatalf("insert fresh %d: %v", i, err)
		}
	}

	deleted, err := store.PruneOlderThan(ctx, 30*24*time.Hour)
	if err != nil {
		t.Fatalf("PruneOlderThan: %v", err)
	}
	if deleted != 5 {
		t.Fatalf("deleted = %d, want 5", deleted)
	}

	var remaining int64
	if err := db.Model(&WorkflowEventRow{}).Count(&remaining).Error; err != nil {
		t.Fatalf("count remaining: %v", err)
	}
	if remaining != 3 {
		t.Fatalf("remaining = %d, want 3", remaining)
	}

	// Verify maintenance tick runs cleanly with event pruning wired in.
	pod, _, _ := buildReplicaEngineWithBus(t, openSharedSQLiteDB(t, dbPath), nil)
	pod.runMaintenanceTick(ctx)
}

func aiCounterValue(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		t.Fatalf("read counter: %v", err)
	}
	return m.GetCounter().GetValue()
}
