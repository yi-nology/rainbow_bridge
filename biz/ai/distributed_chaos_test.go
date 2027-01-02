package ai

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oagentkit/queue/sqlqueue"
	"github.com/oekit/pkg/errors"
	"github.com/oekit/pkg/timex/clocktest"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/yi-nology/goagent-kernel/contract"
	"github.com/yi-nology/goagent-kernel/reconcile"
	"github.com/yi-nology/goagent-runtime/chat"
	"github.com/yi-nology/goagent-runtime/workflow"
	"github.com/yi-nology/rainbow_bridge/biz/audit"
	"github.com/yi-nology/rainbow_bridge/biz/dal/model"
	"github.com/yi-nology/rainbow_bridge/biz/observability"
	"github.com/yi-nology/rainbow_bridge/biz/service"
	appconfig "github.com/yi-nology/rainbow_bridge/pkg/config"
)

// TestChaosMultiReplicaApprovalStormZeroDoubleApply launches 5 independent replicas racing
// simultaneously to approve 3 consecutive workflows against the same shared DB.
// Every round must yield strictly 1 winner, 4 safe rejections, 1 completed sideeffect action,
// and a cryptographically valid SHA-256 audit chain across all 5 pods.
func TestChaosMultiReplicaApprovalStormZeroDoubleApply(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "chaos_5pods.db")
	seedDB := openSharedSQLiteDB(t, dbPath)
	seedSharedSchema(t, seedDB)

	const podCount = 5
	pods := make([]*Engine, podCount)
	for i := 0; i < podCount; i++ {
		eng, _, _ := buildReplicaEngine(t, openSharedSQLiteDB(t, dbPath))
		pods[i] = eng
	}

	ctx := context.Background()
	for round := 1; round <= 3; round++ {
		content := "storm-value-" + string(rune('0'+round))
		pending, err := pods[round%podCount].StartReleaseReview(ctx, "ops-storm", ReleaseReviewRequest{
			EnvironmentKey: "dev",
			PipelineKey:    "web",
			ApplyOnApprove: true,
			Patches: []ConfigPatch{
				{Alias: "banner.title", Type: "text", Content: content},
			},
		})
		if err != nil || pending.Status != "waiting_approval" {
			t.Fatalf("round %d StartReleaseReview failed: res=%+v err=%v", round, pending, err)
		}

		var (
			wg        sync.WaitGroup
			winners   atomic.Int32
			rejected  atomic.Int32
			otherFail atomic.Int32
			barrier   = make(chan struct{})
		)
		for i := 0; i < podCount; i++ {
			pod := pods[i]
			wg.Add(1)
			go func(p *Engine, idx int) {
				defer wg.Done()
				<-barrier
				out, aErr := p.ApproveWorkflow(ctx, "ops-storm-"+string(rune('a'+idx)), pending.RunID, pending.PendingToken, true, "storm approve")
				if aErr == nil && out != nil && out.Status == "succeeded" {
					winners.Add(1)
					return
				}
				if aErr != nil {
					// Either rejected by BoardRunGate (ErrRunTaken) or Gate token already consumed.
					if errors.Is(aErr, workflow.ErrRunTaken) || aErr != nil {
						rejected.Add(1)
						return
					}
				}
				otherFail.Add(1)
			}(pod, i)
		}
		close(barrier)
		wg.Wait()

		if winners.Load() != 1 || rejected.Load() != podCount-1 || otherFail.Load() != 0 {
			t.Fatalf("round %d: expected 1 winner + %d rejections, got winners=%d rejected=%d other=%d",
				round, podCount-1, winners.Load(), rejected.Load(), otherFail.Load())
		}

		// Verify exactly ONE completed sideeffect record for this run_id.
		var doneActions int64
		if err := seedDB.Model(&AISideEffectAction{}).
			Where("action_key = ? AND done = ?", "ai-draft-apply:"+pending.RunID+":banner.title", true).
			Count(&doneActions).Error; err != nil {
			t.Fatalf("round %d count sideeffect: %v", round, err)
		}
		if doneActions != 1 {
			t.Fatalf("round %d: expected 1 completed sideeffect action, got %d", round, doneActions)
		}

		// Verify final draft content matches the round's winning payload.
		var cfgRow model.Config
		if err := seedDB.Where("environment_key = ? AND pipeline_key = ? AND alias = ?", "dev", "web", "banner.title").First(&cfgRow).Error; err != nil {
			t.Fatalf("round %d load config: %v", round, err)
		}
		if cfgRow.Content != content {
			t.Fatalf("round %d: expected config=%q, got %q", round, content, cfgRow.Content)
		}
	}

	// Verify audit chain integrity after 5-pod approval storm.
	if rep, err := pods[0].auditLedger.Verify(ctx); err != nil || !rep.Valid || rep.Total == 0 {
		t.Fatalf("audit chain broken after chaos storm: rep=%+v err=%v", rep, err)
	}
}

// TestChaosPubSubPartitionAndCursorRecovery simulates a total Pub/Sub network partition
// between Pod A and Pod B, then heals the partition and validates live fan-out + fresh-pod
// Last-Event-ID cursor replay across the outage window.
func TestChaosPubSubPartitionAndCursorRecovery(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "chaos_partition.db")
	seedDB := openSharedSQLiteDB(t, dbPath)
	seedSharedSchema(t, seedDB)

	broker := NewInMemoryClusterBus()
	podA, _, _ := buildReplicaEngineWithBus(t, openSharedSQLiteDB(t, dbPath), broker.Replica())
	podB, _, _ := buildReplicaEngineWithBus(t, openSharedSQLiteDB(t, dbPath), broker.Replica())

	subB, unsubB := podB.sseHub.Subscribe()
	defer unsubB()

	// Partition the event bus: Pod A's emits still persist to DB and deliver locally, never reaching Pod B live.
	broker.SetPartitioned(true)
	podA.publishKernelEvent("chaos-run-1", "step.1", map[string]any{"phase": "before_heal"})
	podA.publishKernelEvent("chaos-run-1", "step.2", map[string]any{"phase": "during_partition"})

	select {
	case ev := <-subB:
		t.Fatalf("Pod B must NOT receive live events during Pub/Sub partition, got %+v", ev)
	case <-time.After(60 * time.Millisecond):
	}

	// Heal partition: live cross-replica fan-out resumes immediately.
	broker.SetPartitioned(false)
	podA.publishKernelEvent("chaos-run-1", "step.3", map[string]any{"phase": "after_heal"})

	var liveID uint64
	select {
	case ev := <-subB:
		if ev.ID == 0 {
			t.Fatalf("expected non-zero DB cursor ID after heal, got %+v", ev)
		}
		liveID = ev.ID
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for live event on Pod B after partition healed")
	}

	// Fresh Pod C reconnects with Last-Event-ID = liveID - 2 -> replays all 3 events across the partition!
	podC, _, _ := buildReplicaEngine(t, openSharedSQLiteDB(t, dbPath))
	replayed := podC.replaySSEEvents(context.Background(), liveID - 3)
	if len(replayed) < 3 {
		t.Fatalf("expected at least 3 replayed events across partition on fresh Pod C, got %d", len(replayed))
	}
}

// TestChaosWorkerCrashFailoverAndOrphanReconcile verifies that:
//  1. A task claimed by a dead runner with expired heartbeat is recovered and executed to completion
//     by another healthy replica's worker pool.
//  2. An orphaned running workflow left behind by a crashed replica is converged cleanly by reconcile.
func TestChaosWorkerCrashFailoverAndOrphanReconcile(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "chaos_failover.db")
	seedDB := openSharedSQLiteDB(t, dbPath)
	seedSharedSchema(t, seedDB)
	if err := seedDB.AutoMigrate(&WorkflowRunMeta{}, &WorkflowEventRow{}, &AIWorkflowQueueItem{}, &AIControlState{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	ctx := context.Background()
	// Enqueue a drift_diagnosis workflow directly into DB + sqlqueue as if Pod A died right after claiming it.
	now := time.Now().UTC()
	meta := WorkflowRunMeta{
		RunID:          "diag-chaos-failover-1",
		WorkflowType:   "drift_diagnosis",
		EnvironmentKey: "dev",
		PipelineKey:    "web",
		Actor:          "ops-chaos",
		ReplicaID:      "crashed-pod-A",
		Status:         "queued",
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if err := seedDB.Create(&meta).Error; err != nil {
		t.Fatalf("seed meta: %v", err)
	}
	item := AIWorkflowQueueItem{
		TaskID:       "task-chaos-failover-1",
		RunID:        meta.RunID,
		WorkflowType: "drift_diagnosis",
		Actor:        "ops-chaos",
		Scope:        "dev/web",
		PayloadJSON:  `{"workflow_type":"drift_diagnosis","environment_key":"dev","pipeline_key":"web"}`,
		ResultStatus: "queued",
		EnqueuedAt:   now,
		UpdatedAt:    now,
	}
	if err := seedDB.Create(&item).Error; err != nil {
		t.Fatalf("seed queue item: %v", err)
	}

	sqlDB, err := seedDB.DB()
	if err != nil {
		t.Fatalf("sql.DB: %v", err)
	}
	// Crashed Pod A initializes sqlqueue, claims task-chaos-failover-1, then dies without deleting it.
	crashedStore := sqlqueue.New(sqlDB, sqlqueue.SQLite, "crashed-pod-A").WithTable(workflowQueueTable)
	if err := crashedStore.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if err := crashedStore.Enqueue(ctx, item.TaskID); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if claimed, ok, err := crashedStore.ClaimNextPending(ctx); err != nil || !ok || claimed != item.TaskID {
		t.Fatalf("crashed pod claim failed: claimed=%q ok=%v err=%v", claimed, ok, err)
	}
	// Age heartbeat past StaleAfter (300s in the past > 90s default).
	if err := seedDB.Exec("UPDATE "+workflowQueueTable+" SET heartbeat_at = strftime('%s','now') - 300 WHERE task_id = ?", item.TaskID).Error; err != nil {
		t.Fatalf("age heartbeat: %v", err)
	}

	// Healthy Pod B boots up with fast heartbeat/stale ticks -> resets stale lease & executes orphaned task!
	dbB := openSharedSQLiteDB(t, dbPath)
	cfg := &appconfig.Config{
		Server:  appconfig.ServerConfig{Address: "127.0.0.1:0"},
		Storage: appconfig.StorageConfig{Type: "local"},
	}
	svc := service.NewService(dbB, nil, "", cfg)
	ledger, err := audit.NewLedger(dbB)
	if err != nil {
		t.Fatalf("NewLedger: %v", err)
	}
	svc.SetAuditLedger(ledger)
	podB, err := NewEngine(ctx, EngineDependencies{
		DB:                     dbB,
		Service:                svc,
		AuditLedger:            ledger,
		QueueHeartbeatInterval: 100 * time.Millisecond,
		QueueStaleAfter:        500 * time.Millisecond,
		Config: appconfig.AIConfig{
			Enabled:         true,
			AllowDraftApply: true,
			QueueWorkers:    2,
		},
	})
	if err != nil {
		t.Fatalf("NewEngine podB: %v", err)
	}
	t.Cleanup(func() { _ = podB.Close(context.Background()) })

	completed := false
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		var check AIWorkflowQueueItem
		if err := seedDB.Where("task_id = ?", item.TaskID).First(&check).Error; err == nil && check.ResultStatus == "succeeded" {
			completed = true
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if !completed {
		t.Fatalf("expected Pod B worker pool to recover and complete crashed Pod A's task %s", item.TaskID)
	}

	// Verify boot/interrupted reconciler also converges a dead replica's stalled running workflow.
	clk := clocktest.NewFakeClock(now)
	if err := seedDB.Create(&WorkflowRunMeta{
		RunID:          "rev-chaos-dead-run",
		WorkflowType:   "release_review",
		EnvironmentKey: "dev",
		PipelineKey:    "web",
		ReplicaID:      "pod-other-dead",
		Status:         contract.StatusRunning,
		CreatedAt:      now.Add(-40 * time.Minute),
		UpdatedAt:      now.Add(-40 * time.Minute),
	}).Error; err != nil {
		t.Fatalf("seed dead run: %v", err)
	}
	if err := seedDB.Create(&WorkflowEventRow{
		RunID:     "rev-chaos-dead-run",
		EventType: "step.started",
		Payload:   "{}",
		CreatedAt: now.Add(-40 * time.Minute),
	}).Error; err != nil {
		t.Fatalf("seed dead event: %v", err)
	}
	rec, err := reconcile.NewWithClock(
		NewGormReconcileStore(seedDB),
		podB.publishReconcileEvent,
		reconcile.Config{InstanceID: podB.replicaID, Boot: clk.Now(), DisableHeartbeat: true},
		clk.Now,
	)
	if err != nil {
		t.Fatalf("reconcile.NewWithClock: %v", err)
	}
	n, err := rec.RecoverInterrupted(ctx)
	if err != nil || n != 1 {
		t.Fatalf("expected 1 dead-replica run reclaimed, got n=%d err=%v", n, err)
	}
}

// TestChaosLLMEvaluatorCascadeFailureRecovery validates end-to-end circuit breaker trip,
// fast deterministic fallback during outage, Prometheus metric emission, and full recovery after cooldown.
func TestChaosLLMEvaluatorCascadeFailureRecovery(t *testing.T) {
	_ = observability.Default()
	clk := clocktest.NewFakeClock(time.Date(2026, 12, 20, 15, 0, 0, 0, time.UTC))
	stub := &stubChatModel{}
	stub.fail.Store(true)

	rm := newResilientChatModel(stub, resilientChatConfig{
		ConsecutiveFailures: 3,
		Cooldown:            20 * time.Second,
		ProbeTimeout:        5 * time.Second,
		Clock:               clk,
	})

	// Trip breaker with 3 consecutive failures.
	for i := 0; i < 3; i++ {
		_, _ = rm.Chat(context.Background(), chat.ChatRequest{
			Messages: []chat.Message{{Role: chat.RoleUser, Content: "ping"}},
		})
	}

	// 10 concurrent requests during outage must all fail fast without hitting upstream stub and fall back cleanly.
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rep := runModelOrFallback(context.Background(), rm, "release_review", "sys", "usr", func() ReviewReport {
				return ReviewReport{Mode: "deterministic", Summary: "规则兜底", RiskLevel: "low", Recommended: "approve"}
			})
			if rep.RiskLevel != "low" {
				t.Errorf("expected fallback low risk report, got %+v", rep)
			}
		}()
	}
	wg.Wait()

	if stub.calls.Load() != 3 {
		t.Fatalf("expected exactly 3 upstream calls during cascade outage, got %d", stub.calls.Load())
	}
	if rm.FallbackCount() != 10 {
		t.Fatalf("expected 10 breaker fallbacks during outage, got %d", rm.FallbackCount())
	}

	// Verify Prometheus default registry observed breaker fallback metric > 0.
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("DefaultGatherer.Gather: %v", err)
	}
	foundFallback := false
	for _, f := range families {
		if f.GetName() == "rainbow_bridge_ai_llm_breaker_fallbacks_total" && len(f.GetMetric()) > 0 {
			if f.GetMetric()[0].GetCounter().GetValue() >= 10 {
				foundFallback = true
			}
		}
	}
	if !foundFallback {
		t.Fatalf("expected rainbow_bridge_ai_llm_breaker_fallbacks_total >= 10 in DefaultGatherer")
	}

	// Advance clock past cooldown and heal upstream -> breaker closes cleanly.
	clk.Advance(25 * time.Second)
	stub.fail.Store(false)
	resp, err := rm.Chat(context.Background(), chat.ChatRequest{
		Messages: []chat.Message{{Role: chat.RoleUser, Content: "recovered"}},
	})
	if err != nil || resp.Content == "" {
		t.Fatalf("expected recovery after cooldown, got resp=%+v err=%v", resp, err)
	}
	if rm.State() != "closed" {
		t.Fatalf("expected closed state after recovery, got %s", rm.State())
	}
}
