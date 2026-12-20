package ai

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/oagentkit/queue/sqlqueue"
)

func TestDistributedAsyncWorkflowQueueCrossReplicaExecution(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "async_queue.db")
	seedDB := openSharedSQLiteDB(t, dbPath)
	seedSharedSchema(t, seedDB)

	podA, _, _ := buildReplicaEngine(t, openSharedSQLiteDB(t, dbPath))
	podB, _, _ := buildReplicaEngine(t, openSharedSQLiteDB(t, dbPath))

	if podA.Status().QueueBackend != "sqlqueue-worker-pool" || podB.Status().QueueBackend != "sqlqueue-worker-pool" {
		t.Fatalf("expected queue_backend=sqlqueue-worker-pool on both pods: A=%+v B=%+v", podA.Status(), podB.Status())
	}

	ctx := context.Background()

	// Enqueue a release_review workflow from Pod A; either Pod A or Pod B's worker pool claims and executes it.
	enq, err := podA.EnqueueWorkflow(ctx, "ops-async", AsyncWorkflowRequest{
		WorkflowType:   "release_review",
		EnvironmentKey: "dev",
		PipelineKey:    "web",
		ApplyOnApprove: true,
		Patches: []ConfigPatch{
			{Alias: "banner.title", Type: "text", Content: "AppliedViaAsyncQueue"},
		},
	})
	if err != nil {
		t.Fatalf("EnqueueWorkflow review: %v", err)
	}
	if enq.Status != "queued" || enq.TaskID == "" || enq.RunID == "" {
		t.Fatalf("unexpected enqueue response: %+v", enq)
	}

	// Wait until a replica worker executes the workflow up to waiting_approval.
	var pendingToken string
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		var meta WorkflowRunMeta
		if err := seedDB.Where("run_id = ?", enq.RunID).First(&meta).Error; err == nil {
			if meta.Status == "waiting_approval" && meta.PendingToken != "" {
				pendingToken = meta.PendingToken
				break
			}
			if meta.Status == "failed" {
				t.Fatalf("async review workflow unexpectedly failed: %s", meta.Summary)
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if pendingToken == "" {
		t.Fatalf("timed out waiting for async release_review %s to reach waiting_approval", enq.RunID)
	}

	// Approve on Pod B and confirm idempotent draft apply.
	doneRes, err := podB.ApproveWorkflow(ctx, "ops-b", enq.RunID, pendingToken, true, "approved after async review")
	if err != nil || doneRes.Status != "succeeded" || !strings.Contains(doneRes.AppliedResult, "banner.title") {
		t.Fatalf("ApproveWorkflow failed: res=%+v err=%v", doneRes, err)
	}

	// Enqueue a drift_diagnosis workflow asynchronously and wait for completion.
	diagEnq, err := podB.EnqueueWorkflow(ctx, "ops-async", AsyncWorkflowRequest{
		WorkflowType:       "drift_diagnosis",
		EnvironmentKey:     "dev",
		PipelineKey:        "web",
		BaseEnvironmentKey: "dev",
		BasePipelineKey:    "web",
	})
	if err != nil {
		t.Fatalf("EnqueueWorkflow drift_diagnosis: %v", err)
	}
	diagDone := false
	deadline = time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		var item AIWorkflowQueueItem
		if err := seedDB.Where("task_id = ?", diagEnq.TaskID).First(&item).Error; err == nil {
			if item.ResultStatus == "succeeded" {
				diagDone = true
				break
			}
			if item.ResultStatus == "failed" {
				t.Fatalf("async drift_diagnosis failed: %s", item.ResultError)
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !diagDone {
		t.Fatalf("timed out waiting for async drift_diagnosis %s to complete", diagEnq.TaskID)
	}

	// Verify sqlqueue table drained cleanly (0 pending, 0 running).
	st := podA.Status()
	if st.QueuePending != 0 || st.QueueRunning != 0 {
		t.Fatalf("expected drained sqlqueue table, got pending=%d running=%d", st.QueuePending, st.QueueRunning)
	}
}

func TestDistributedAsyncQueueStaleLeaseRecoveryAndDeadLetter(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "stale_recovery.db")
	db := openSharedSQLiteDB(t, dbPath)
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("sql.DB: %v", err)
	}

	ctx := context.Background()
	store := sqlqueue.New(sqlDB, sqlqueue.SQLite, "runner-recovery-pod").
		WithTable(workflowQueueTable).
		WithMaxAttempts(2)
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	// Enqueue a task and simulate a crashed runner claiming it and dying without heartbeat.
	if err := store.Enqueue(ctx, "task-stale-001"); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	claimedID, ok, err := store.ClaimNextPending(ctx)
	if err != nil || !ok || claimedID != "task-stale-001" {
		t.Fatalf("ClaimNextPending: id=%q ok=%v err=%v", claimedID, ok, err)
	}

	// Age heartbeat_at by 5 minutes (300s > staleAfter=60s).
	if err := db.Exec("UPDATE "+workflowQueueTable+" SET heartbeat_at = strftime('%s','now') - 300 WHERE task_id = ?", claimedID).Error; err != nil {
		t.Fatalf("age heartbeat: %v", err)
	}

	// First stale reset puts it back to pending (attempts: 1 -> 2; 2 < 2*2-1=3).
	n, err := store.ResetRunningToPending(ctx, 60*time.Second)
	if err != nil || n != 1 {
		t.Fatalf("first ResetRunningToPending: n=%d err=%v", n, err)
	}
	var status1 string
	if err := db.Raw("SELECT status FROM "+workflowQueueTable+" WHERE task_id = ?", claimedID).Scan(&status1).Error; err != nil {
		t.Fatalf("query status1: %v", err)
	}
	if status1 != sqlqueue.StatusPending {
		t.Fatalf("expected status=pending after 1st reset, got %q", status1)
	}

	// Second claim + stale reset exhausts maxAttempts=2 -> moves cleanly to dead_letter!
	if _, ok, err := store.ClaimNextPending(ctx); err != nil || !ok {
		t.Fatalf("second ClaimNextPending: ok=%v err=%v", ok, err)
	}
	if err := db.Exec("UPDATE "+workflowQueueTable+" SET heartbeat_at = strftime('%s','now') - 300 WHERE task_id = ?", claimedID).Error; err != nil {
		t.Fatalf("age heartbeat 2: %v", err)
	}
	n2, err := store.ResetRunningToPending(ctx, 60*time.Second)
	if err != nil || n2 != 1 {
		t.Fatalf("second ResetRunningToPending: n=%d err=%v", n2, err)
	}
	var status2 string
	if err := db.Raw("SELECT status FROM "+workflowQueueTable+" WHERE task_id = ?", claimedID).Scan(&status2).Error; err != nil {
		t.Fatalf("query status2: %v", err)
	}
	if status2 != sqlqueue.StatusDeadLetter {
		t.Fatalf("expected status=dead_letter after exhausting maxAttempts, got %q", status2)
	}
}
