package ai

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oekit/pkg/errors"
	"github.com/oekit/pkg/timex/clocktest"
	"github.com/yi-nology/goagent-kernel/contract"
	"github.com/yi-nology/goagent-kernel/controlplane"
	"github.com/yi-nology/goagent-kernel/reconcile"
	"github.com/yi-nology/goagent-runtime/control"
)

func TestGormControlStoreMultiReplicaCASAndConcurrentSteer(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "control_cas.db")
	dbA := openSharedSQLiteDB(t, dbPath)
	dbB := openSharedSQLiteDB(t, dbPath)
	if err := dbA.AutoMigrate(&AIControlState{}); err != nil {
		t.Fatalf("migrate AIControlState: %v", err)
	}

	storeA := NewGormControlStore(dbA)
	storeB := NewGormControlStore(dbB)
	ctrlA, err := control.New(storeA)
	if err != nil {
		t.Fatalf("control.New A: %v", err)
	}
	ctrlB, err := control.New(storeB)
	if err != nil {
		t.Fatalf("control.New B: %v", err)
	}

	ctx := context.Background()
	const sid = "sess-cluster-1"

	if _, err := storeA.Load(ctx, sid); !errors.Is(err, control.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing session, got %v", err)
	}

	// Pod A declares full command support (creates v1).
	if err := ctrlA.Declare(ctx, sid, controlplane.FullCommandSupport()); err != nil {
		t.Fatalf("podA Declare: %v", err)
	}

	// Pod B immediately observes Pod A's persisted state.
	st, err := ctrlB.State(ctx, sid)
	if err != nil || st.Version != 1 {
		t.Fatalf("expected podB to read v1, got st=%+v err=%v", st, err)
	}

	// Direct stale CAS write from Pod B with expectedVersion=1 after Pod A updates to v2 must fail.
	st2 := st
	st2.Version = 2
	if _, err := storeA.CAS(ctx, 1, st2); err != nil {
		t.Fatalf("podA CAS v2: %v", err)
	}
	stConflict := st
	stConflict.Version = 2
	if _, err := storeB.CAS(ctx, 1, stConflict); !errors.Is(err, control.ErrStale) {
		t.Fatalf("expected ErrStale on concurrent cross-pod CAS, got %v", err)
	}

	// Concurrent Pod A + Pod B steer submissions: optimistic ExpectedGeneration rejects
	// the stale-epoch loser and succeeds cleanly on retry with fresh State().
	var wg sync.WaitGroup
	var okCount, staleCount atomic.Int32
	startCh := make(chan struct{})
	for i, ctrl := range []*control.Controller{ctrlA, ctrlB} {
		idx := i
		wg.Add(1)
		go func(c *control.Controller) {
			defer wg.Done()
			<-startCh
			dec, sErr := c.Submit(ctx, control.Request{
				Command: controlplane.Command{
					ID:                 newRunID("cmd"),
					Type:               controlplane.ActionSteer,
					Target:             controlplane.CommandTarget{RunID: sid},
					ExpectedGeneration: st.Epoch,
					Operator:           "pod-" + string(rune('a'+idx)),
					Basis:              "manual-steer",
					Note:               "adjust threshold",
				},
				Content: "adjust threshold",
			}, control.SubmitOptions{})
			if sErr == nil && dec.Accepted() {
				okCount.Add(1)
				return
			}
			if errors.Is(sErr, control.ErrStale) || (sErr == nil && dec.Outcome == controlplane.DecisionRejectedStale) {
				staleCount.Add(1)
				// Retry with refreshed generation (caller-side cross-pod CAS loop).
				fresh, fErr := c.State(ctx, sid)
				if fErr != nil {
					return
				}
				retryDec, rErr := c.Submit(ctx, control.Request{
					Command: controlplane.Command{
						ID:                 newRunID("cmd-retry"),
						Type:               controlplane.ActionSteer,
						Target:             controlplane.CommandTarget{RunID: sid},
						ExpectedGeneration: fresh.Epoch,
						Operator:           "pod-" + string(rune('a'+idx)),
						Basis:              "manual-steer-retry",
						Note:               "adjust threshold",
					},
					Content: "adjust threshold",
				}, control.SubmitOptions{})
				if rErr == nil && retryDec.Accepted() {
					okCount.Add(1)
				}
			}
		}(ctrl)
	}
	close(startCh)
	wg.Wait()

	if okCount.Load() != 2 || staleCount.Load() != 1 {
		t.Fatalf("expected 1 immediate winner + 1 stale-retry winner (ok=2, stale=1), got ok=%d stale=%d",
			okCount.Load(), staleCount.Load())
	}
	finalState, err := ctrlA.State(ctx, sid)
	if err != nil {
		t.Fatalf("final State: %v", err)
	}
	if finalState.Version < 5 || len(finalState.Queue) != 2 {
		t.Fatalf("expected merged queue of 2 steer items with version>=5, got version=%d queue=%d",
			finalState.Version, len(finalState.Queue))
	}
}

func TestReconcileBootOrphanRecoveryAndDeadReplicaSweep(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "reconcile.db")
	seedDB := openSharedSQLiteDB(t, dbPath)
	seedSharedSchema(t, seedDB)
	if err := seedDB.AutoMigrate(&WorkflowRunMeta{}, &WorkflowEventRow{}, &AIControlState{}); err != nil {
		t.Fatalf("migrate ai tables: %v", err)
	}

	realNow := time.Now().UTC()
	// Seed two crashed/stalled runs with timestamps 45 minutes in the past (> DefaultDeadOwner=30m):
	// 1. Owned by an older replica ("pod-dead-1") with stale event 45m ago.
	// 2. Unowned run left behind before a crash with stale event 45m ago.
	stale := realNow.Add(-45 * time.Minute)
	rows := []WorkflowRunMeta{
		{
			RunID:          "run-orphan-dead-pod",
			WorkflowType:   "release_review",
			EnvironmentKey: "dev",
			PipelineKey:    "web",
			ReplicaID:      "pod-dead-1",
			Status:         contract.StatusRunning,
			CreatedAt:      stale,
			UpdatedAt:      stale,
		},
		{
			RunID:          "run-orphan-unowned",
			WorkflowType:   "drift_diagnosis",
			EnvironmentKey: "dev",
			PipelineKey:    "web",
			ReplicaID:      "",
			Status:         contract.StatusRunning,
			CreatedAt:      stale,
			UpdatedAt:      stale,
		},
		{
			RunID:          "run-waiting-healthy",
			WorkflowType:   "release_review",
			EnvironmentKey: "dev",
			PipelineKey:    "web",
			ReplicaID:      "pod-dead-1",
			Status:         contract.StatusWaitingApproval,
			CreatedAt:      stale,
			UpdatedAt:      stale,
		},
	}
	for i := range rows {
		if err := seedDB.Create(&rows[i]).Error; err != nil {
			t.Fatalf("seed run %s: %v", rows[i].RunID, err)
		}
		if err := seedDB.Create(&WorkflowEventRow{
			RunID:     rows[i].RunID,
			EventType: "step.started",
			Payload:   "{}",
			CreatedAt: stale,
		}).Error; err != nil {
			t.Fatalf("seed event: %v", err)
		}
	}

	podA, _, _ := buildReplicaEngine(t, openSharedSQLiteDB(t, dbPath))
	if podA.Status().ControlBackend != "gorm-cas" {
		t.Fatalf("expected control_backend=gorm-cas, got %+v", podA.Status())
	}

	// Boot-time RecoverBootOrphans inside NewEngine already reclaimed the unowned orphan;
	// periodic RecoverInterrupted recovers the remaining stalled peer-owned run ("pod-dead-1").
	recovered, err := podA.RecoverInterrupted(context.Background())
	if err != nil {
		t.Fatalf("RecoverInterrupted: %v", err)
	}
	if recovered != 1 {
		t.Fatalf("expected 1 remaining stalled peer-owned run recovered, got %d", recovered)
	}

	var deadMeta, unownedMeta, waitingMeta WorkflowRunMeta
	if err := seedDB.Where("run_id = ?", "run-orphan-dead-pod").First(&deadMeta).Error; err != nil {
		t.Fatalf("load deadMeta: %v", err)
	}
	if err := seedDB.Where("run_id = ?", "run-orphan-unowned").First(&unownedMeta).Error; err != nil {
		t.Fatalf("load unownedMeta: %v", err)
	}
	if err := seedDB.Where("run_id = ?", "run-waiting-healthy").First(&waitingMeta).Error; err != nil {
		t.Fatalf("load waitingMeta: %v", err)
	}
	if deadMeta.Status != contract.StatusFailed || !strings.Contains(deadMeta.Summary, reconcile.ByRecovery) {
		t.Fatalf("expected deadMeta converged to failed with %q, got status=%q summary=%q",
			reconcile.ByRecovery, deadMeta.Status, deadMeta.Summary)
	}
	if unownedMeta.Status != contract.StatusFailed || !strings.Contains(unownedMeta.Summary, reconcile.ByBootReconcile) {
		t.Fatalf("expected unownedMeta reclaimed at boot with %q, got status=%q summary=%q",
			reconcile.ByBootReconcile, unownedMeta.Status, unownedMeta.Summary)
	}
	if waitingMeta.Status != contract.StatusWaitingApproval {
		t.Fatalf("waiting_approval run must NOT be reclaimed by orphan reconciler, got %q", waitingMeta.Status)
	}

	// Verify deterministic Boot-Anchored orphan reclamation (ByBootReconcile) using injected FakeClock.
	clk := clocktest.NewFakeClock(realNow)
	if err := seedDB.Create(&WorkflowRunMeta{
		RunID:          "run-boot-orphan",
		WorkflowType:   "release_review",
		EnvironmentKey: "dev",
		PipelineKey:    "web",
		ReplicaID:      "replica-restarted-1",
		Status:         contract.StatusRunning,
		CreatedAt:      realNow.Add(-5 * time.Minute),
		UpdatedAt:      realNow.Add(-5 * time.Minute),
	}).Error; err != nil {
		t.Fatalf("seed boot orphan: %v", err)
	}
	if err := seedDB.Create(&WorkflowEventRow{
		RunID:     "run-boot-orphan",
		EventType: "step.started",
		Payload:   "{}",
		CreatedAt: realNow.Add(-5 * time.Minute),
	}).Error; err != nil {
		t.Fatalf("seed boot orphan event: %v", err)
	}
	rec, err := reconcile.NewWithClock(
		NewGormReconcileStore(seedDB),
		podA.publishReconcileEvent,
		reconcile.Config{
			InstanceID:       "replica-restarted-1",
			Boot:             clk.Now(),
			DisableHeartbeat: true,
		},
		clk.Now,
	)
	if err != nil {
		t.Fatalf("reconcile.NewWithClock: %v", err)
	}
	bootRecovered, err := rec.RecoverBootOrphans(context.Background())
	if err != nil || bootRecovered != 1 {
		t.Fatalf("expected 1 boot orphan reclaimed, got n=%d err=%v", bootRecovered, err)
	}
	var bootMeta WorkflowRunMeta
	if err := seedDB.Where("run_id = ?", "run-boot-orphan").First(&bootMeta).Error; err != nil {
		t.Fatalf("load bootMeta: %v", err)
	}
	if bootMeta.Status != contract.StatusFailed || !strings.Contains(bootMeta.Summary, reconcile.ByBootReconcile) {
		t.Fatalf("expected boot orphan converged with %q, got status=%q summary=%q",
			reconcile.ByBootReconcile, bootMeta.Status, bootMeta.Summary)
	}
}
