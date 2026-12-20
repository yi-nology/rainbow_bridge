package ai

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/oekit/pkg/timex/clocktest"
	"github.com/yi-nology/goagent-kernel/contract"
	"github.com/yi-nology/goagent-kernel/sideeffect"
	"github.com/yi-nology/goagent-kernel/taskboard"
	"github.com/yi-nology/rainbow_bridge/biz/audit"
	"github.com/yi-nology/rainbow_bridge/biz/service"
	appconfig "github.com/yi-nology/rainbow_bridge/pkg/config"
)

func TestBoardAndSideEffectRetentionPruningPreservesActiveLeases(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "retention.db")
	db := openSharedSQLiteDB(t, dbPath)
	if err := db.AutoMigrate(&AIBoardTask{}, &AISideEffectResource{}, &AISideEffectAction{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	clk := clocktest.NewFakeClock(now)
	board := NewGormBoardStore(db)
	board.SetClock(clk)
	effects := NewGormEffectStore(db)
	effects.SetClock(clk)

	ctx := context.Background()
	oldTime := now.Add(-45 * 24 * time.Hour)

	// 1. Seed board tasks: done(old), open(old), claimed-expired(old), claimed-live(new).
	boardRows := []AIBoardTask{
		{ID: "runown/done-old", Title: "done-old", State: string(taskboard.StateDone), UpdatedAt: oldTime},
		{ID: "runown/open-old", Title: "open-old", State: string(taskboard.StateOpen), UpdatedAt: oldTime},
		{ID: "runown/expired-claimed", Title: "expired", State: string(taskboard.StateClaimed), Owner: "pod-dead", Token: "tok1", UntilMS: oldTime.UnixMilli(), UpdatedAt: oldTime},
		{ID: "runown/live-claimed", Title: "live", State: string(taskboard.StateClaimed), Owner: "pod-live", Token: "tok2", UntilMS: now.Add(time.Hour).UnixMilli(), UpdatedAt: oldTime},
	}
	for i := range boardRows {
		if err := db.Create(&boardRows[i]).Error; err != nil {
			t.Fatalf("seed board row %s: %v", boardRows[i].ID, err)
		}
	}
	prunedBoard, err := board.PruneExpired(ctx, 7*24*time.Hour)
	if err != nil || prunedBoard != 3 {
		t.Fatalf("expected 3 expired board tasks pruned, got n=%d err=%v", prunedBoard, err)
	}
	var remainingBoard []AIBoardTask
	_ = db.Find(&remainingBoard).Error
	if len(remainingBoard) != 1 || remainingBoard[0].ID != "runown/live-claimed" {
		t.Fatalf("expected only live-claimed to survive pruning, got %+v", remainingBoard)
	}

	// 2. Seed sideeffect actions: done(old -> pruned), active-intent(new -> kept), uncertain(old -> kept).
	effRows := []AISideEffectAction{
		{Tenant: "default", ActionKey: "act-done-old", Resource: "r1", PayloadHash: "h1", Done: true, UpdatedAt: oldTime},
		{Tenant: "default", ActionKey: "act-active", Resource: "r2", PayloadHash: "h2", RetrySafety: int(sideeffect.RetrySafetySafe), Done: false, IntentFence: 1, IntentUntilMS: now.Add(time.Minute).UnixMilli(), UpdatedAt: oldTime},
		{Tenant: "default", ActionKey: "act-uncertain", Resource: "r3", PayloadHash: "h3", RetrySafety: int(sideeffect.RetrySafetyUnsafe), Done: false, Uncertain: true, UncertainReason: "timeout", UpdatedAt: oldTime},
	}
	for i := range effRows {
		if err := db.Create(&effRows[i]).Error; err != nil {
			t.Fatalf("seed effect row %s: %v", effRows[i].ActionKey, err)
		}
	}
	prunedEff, err := effects.PruneCompleted(ctx, 30*24*time.Hour)
	if err != nil || prunedEff != 1 {
		t.Fatalf("expected 1 completed sideeffect pruned, got n=%d err=%v", prunedEff, err)
	}
	var remainingEff []AISideEffectAction
	_ = db.Order("action_key ASC").Find(&remainingEff).Error
	if len(remainingEff) != 2 || remainingEff[0].ActionKey != "act-active" || remainingEff[1].ActionKey != "act-uncertain" {
		t.Fatalf("expected active and uncertain actions preserved, got %+v", remainingEff)
	}
}

func TestSessionLRUCapAndPeriodicMaintenanceLoop(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "maintenance.db")
	seedDB := openSharedSQLiteDB(t, dbPath)
	seedSharedSchema(t, seedDB)
	if err := seedDB.AutoMigrate(&WorkflowRunMeta{}, &WorkflowEventRow{}, &AIWorkflowQueueItem{}, &AIControlState{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	cfg := &appconfig.Config{
		Server:  appconfig.ServerConfig{Address: "127.0.0.1:0"},
		Storage: appconfig.StorageConfig{Type: "local"},
	}
	svc := service.NewService(seedDB, nil, "", cfg)
	ledger, err := audit.NewLedger(seedDB)
	if err != nil {
		t.Fatalf("NewLedger: %v", err)
	}
	svc.SetAuditLedger(ledger)

	eng, err := NewEngine(context.Background(), EngineDependencies{
		DB:                  seedDB,
		Service:             svc,
		AuditLedger:         ledger,
		MaintenanceInterval: 60 * time.Millisecond,
		MaxSessions:         3,
		Config: appconfig.AIConfig{
			Enabled:         true,
			AllowDraftApply: true,
			QueueWorkers:    1,
		},
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close(context.Background()) }()

	ctx := context.Background()

	// 1. Run 6 distinct sessions with MaxSessions=3 -> heap map stays strictly capped at 3.
	for i := 0; i < 6; i++ {
		if _, err := eng.RunAgentSession(ctx, "admin", newRunID("sess-cap"), "查看环境"); err != nil {
			t.Fatalf("RunAgentSession %d: %v", i, err)
		}
	}
	eng.sessionsMu.RLock()
	activeSessions := len(eng.sessions)
	eng.sessionsMu.RUnlock()
	if activeSessions != 3 {
		t.Fatalf("expected session map capped at 3, got %d", activeSessions)
	}

	// 2. Seed a stale peer-owned running workflow (45m old > DefaultDeadOwner=30m) ->
	// background maintLoop must converge it to failed automatically within ~2s.
	stale := time.Now().UTC().Add(-45 * time.Minute)
	if err := seedDB.Create(&WorkflowRunMeta{
		RunID:          "run-bg-maint-stale",
		WorkflowType:   "release_review",
		EnvironmentKey: "dev",
		PipelineKey:    "web",
		ReplicaID:      "dead-peer-9",
		Status:         contract.StatusRunning,
		CreatedAt:      stale,
		UpdatedAt:      stale,
	}).Error; err != nil {
		t.Fatalf("seed stale run: %v", err)
	}
	if err := seedDB.Create(&WorkflowEventRow{
		RunID:     "run-bg-maint-stale",
		EventType: "step.started",
		Payload:   "{}",
		CreatedAt: stale,
	}).Error; err != nil {
		t.Fatalf("seed stale event: %v", err)
	}

	converged := false
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		var meta WorkflowRunMeta
		if err := seedDB.Where("run_id = ?", "run-bg-maint-stale").First(&meta).Error; err == nil && meta.Status == contract.StatusFailed {
			converged = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !converged {
		t.Fatalf("expected periodic maintenance loop to converge stale peer running workflow to failed")
	}
}
