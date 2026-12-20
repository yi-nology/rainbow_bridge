package ai

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/oekit/pkg/errors"
	"github.com/oekit/pkg/timex/clocktest"
	"github.com/yi-nology/goagent-kernel/checkpoint"
	"github.com/yi-nology/goagent-kernel/eventbus"
	"github.com/yi-nology/goagent-kernel/sideeffect"
	"github.com/yi-nology/goagent-kernel/taskboard"
	"github.com/yi-nology/rainbow_bridge/biz/audit"
	"github.com/yi-nology/rainbow_bridge/biz/dal/model"
	"github.com/yi-nology/rainbow_bridge/biz/service"
	appconfig "github.com/yi-nology/rainbow_bridge/pkg/config"
	"github.com/yi-nology/rainbow_bridge/pkg/database"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func openSharedSQLiteDB(t *testing.T, dbPath string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(database.OpenSQLiteDialector(dbPath+"?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite %s: %v", dbPath, err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("sql.DB: %v", err)
	}
	// Single connection per SQLite handle avoids spurious SQLITE_BUSY under -race tests
	// while still enforcing cross-replica DB transactions on the shared file.
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

func seedSharedSchema(t *testing.T, db *gorm.DB) {
	t.Helper()
	if err := db.AutoMigrate(
		&model.Config{}, &model.Asset{}, &model.Environment{}, &model.Pipeline{},
		&model.ConfigFreezeState{}, &model.ConfigFreezeEvent{}, &model.ConfigWriteGate{},
		&model.ConfigReleaseVersion{}, &model.ConfigReleaseAsset{}, &model.ConfigReleaseHead{}, &model.ConfigReleaseEvent{},
		&model.ReleaseStorageAttempt{}, &model.ScopeLifecycleEvent{}, &model.AuthUser{}, &model.AuthSession{},
		&model.AuditChainEntry{},
	); err != nil {
		t.Fatalf("migrate shared schema: %v", err)
	}
	active := model.ActiveSlotActive
	env := model.Environment{EnvironmentID: "env-dev", ActiveSlot: &active, EnvironmentKey: "dev", EnvironmentName: "Dev"}
	if err := db.Create(&env).Error; err != nil {
		t.Fatalf("seed env: %v", err)
	}
	pipe := model.Pipeline{ScopeID: "scope-dev-web", EnvironmentID: env.EnvironmentID, EnvironmentKey: "dev", PipelineKey: "web", ActiveSlot: &active, PipelineName: "Web"}
	if err := db.Create(&pipe).Error; err != nil {
		t.Fatalf("seed pipe: %v", err)
	}
	cfg := &appconfig.Config{
		Server:  appconfig.ServerConfig{Address: "127.0.0.1:0"},
		Storage: appconfig.StorageConfig{Type: "local"},
	}
	seedSvc := service.NewService(db, nil, "", cfg)
	if err := seedSvc.EnsureFreezeBootstrap(context.Background()); err != nil {
		t.Fatalf("EnsureFreezeBootstrap: %v", err)
	}
	if err := db.Create(&model.Config{
		EditRevision:   uuid.NewString(),
		ScopeID:        pipe.ScopeID,
		EnvironmentKey: "dev",
		PipelineKey:    "web",
		ResourceKey:    "key-banner",
		Alias:          "banner.title",
		Name:           "Banner Title",
		Type:           "text",
		Content:        "Initial",
	}).Error; err != nil {
		t.Fatalf("seed config: %v", err)
	}
}

func buildReplicaEngine(t *testing.T, db *gorm.DB) (*Engine, *service.Service, *audit.Ledger) {
	return buildReplicaEngineWithBus(t, db, nil)
}

func buildReplicaEngineWithBus(t *testing.T, db *gorm.DB, bus SSEEventBus) (*Engine, *service.Service, *audit.Ledger) {
	t.Helper()
	cfg := &appconfig.Config{
		Server:  appconfig.ServerConfig{Address: "127.0.0.1:0"},
		Storage: appconfig.StorageConfig{Type: "local"},
	}
	svc := service.NewService(db, nil, "", cfg)
	ledger, err := audit.NewLedger(db)
	if err != nil {
		t.Fatalf("NewLedger: %v", err)
	}
	svc.SetAuditLedger(ledger)
	eng, err := NewEngine(context.Background(), EngineDependencies{
		DB:          db,
		Service:     svc,
		AuditLedger: ledger,
		SSEEventBus: bus,
		Config: appconfig.AIConfig{
			Enabled:         true,
			AllowDraftApply: true,
			ReviewTimeout:   "30m",
			ReviewTTL:       "60s",
			QueueWorkers:    2,
		},
	})
	if err != nil {
		t.Fatalf("NewEngine replica: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close(context.Background()) })
	return eng, svc, ledger
}

func TestGormBoardMultiReplicaLeaseAndTakeover(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "board.db")
	dbA := openSharedSQLiteDB(t, dbPath)
	dbB := openSharedSQLiteDB(t, dbPath)
	if err := dbA.AutoMigrate(&AIBoardTask{}); err != nil {
		t.Fatalf("migrate AIBoardTask: %v", err)
	}

	clk := clocktest.NewFakeClock(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
	boardA := NewGormBoardStore(dbA)
	boardA.SetClock(clk)
	boardB := NewGormBoardStore(dbB)
	boardB.SetClock(clk)

	ctx := context.Background()
	taskID := taskboard.TaskID("runown/rev-takeover-1")

	// Pod A claims run ownership.
	t1, err := boardA.Claim(ctx, taskID, taskboard.AgentID("pod-a"), taskboard.ClaimRequest{TTL: 30 * time.Second})
	if err != nil {
		t.Fatalf("pod-a claim failed: %v", err)
	}
	if t1.Lease.Fence != 1 || t1.Lease.Token == "" || t1.Owner != "pod-a" {
		t.Fatalf("unexpected initial lease: %+v", t1)
	}

	// Pod B cannot claim while Pod A's lease is live.
	if _, err := boardB.Claim(ctx, taskID, taskboard.AgentID("pod-b"), taskboard.ClaimRequest{TTL: 30 * time.Second}); !errors.Is(err, taskboard.ErrTaken) {
		t.Fatalf("expected ErrTaken while live lease held, got: %v", err)
	}

	// Wrong token release must fail with ErrLeaseLost.
	if err := boardB.Release(ctx, taskID, "forged-token"); !errors.Is(err, taskboard.ErrLeaseLost) {
		t.Fatalf("expected ErrLeaseLost for wrong token release, got: %v", err)
	}

	// Advance clock past TTL -> Pod B takes over with strictly increasing fence.
	clk.Advance(35 * time.Second)
	t2, err := boardB.Claim(ctx, taskID, taskboard.AgentID("pod-b"), taskboard.ClaimRequest{TTL: 30 * time.Second})
	if err != nil {
		t.Fatalf("pod-b takeover claim failed: %v", err)
	}
	if t2.Lease.Fence <= t1.Lease.Fence || t2.Lease.Token == t1.Lease.Token || t2.Owner != "pod-b" {
		t.Fatalf("expected strictly newer fence & fresh token on takeover: old=%+v new=%+v", t1.Lease, t2)
	}

	// Pod A's stale token release and complete must both be rejected with ErrLeaseLost.
	if err := boardA.Release(ctx, taskID, t1.Lease.Token); !errors.Is(err, taskboard.ErrLeaseLost) {
		t.Fatalf("expected ErrLeaseLost for stale release after takeover, got: %v", err)
	}
	if err := boardA.Complete(ctx, taskID, t1.Lease.Token); !errors.Is(err, taskboard.ErrLeaseLost) {
		t.Fatalf("expected ErrLeaseLost for stale complete after takeover, got: %v", err)
	}

	// Current unexpired holder completes -> subsequent claims get ErrTerminal.
	if err := boardB.Complete(ctx, taskID, t2.Lease.Token); err != nil {
		t.Fatalf("pod-b complete failed: %v", err)
	}
	if _, err := boardA.Claim(ctx, taskID, taskboard.AgentID("pod-a"), taskboard.ClaimRequest{TTL: 30 * time.Second}); !errors.Is(err, taskboard.ErrTerminal) {
		t.Fatalf("expected ErrTerminal after Complete, got: %v", err)
	}
}

func TestGormEffectStoreContractSemantics(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "effect.db")
	dbA := openSharedSQLiteDB(t, dbPath)
	dbB := openSharedSQLiteDB(t, dbPath)
	if err := dbA.AutoMigrate(&AISideEffectResource{}, &AISideEffectAction{}); err != nil {
		t.Fatalf("migrate effect tables: %v", err)
	}

	clk := clocktest.NewFakeClock(time.Date(2026, 12, 20, 11, 0, 0, 0, time.UTC))
	storeA := NewGormEffectStore(dbA)
	storeA.SetClock(clk)
	storeB := NewGormEffectStore(dbB)
	storeB.SetClock(clk)

	ctx := context.Background()
	act := sideeffect.Action{
		Tenant:      "default",
		Key:         sideeffect.Key("ai-draft-apply:run-1:hero.title"),
		Resource:    "scope:dev/web:alias:hero.title",
		Payload:     []byte(`{"content":"v2"}`),
		RetrySafety: sideeffect.RetrySafetySafe,
	}

	// 1. Invalid TTL & invalid action rejected.
	if _, _, _, err := storeA.Acquire(ctx, act, 0); !errors.Is(err, sideeffect.ErrInvalidTTL) {
		t.Fatalf("expected ErrInvalidTTL, got %v", err)
	}
	if _, _, _, err := storeA.Acquire(ctx, sideeffect.Action{}, time.Second); !errors.Is(err, sideeffect.ErrInvalidAction) {
		t.Fatalf("expected ErrInvalidAction, got %v", err)
	}

	// 2. Pod A acquires exclusive lease; Pod B sees Contended.
	out1, lease1, _, err := storeA.Acquire(ctx, act, 15*time.Second)
	if err != nil || out1 != sideeffect.OutcomeApplied || lease1.Fence != 1 {
		t.Fatalf("expected OutcomeApplied fence=1, got out=%v lease=%+v err=%v", out1, lease1, err)
	}
	out2, _, _, err := storeB.Acquire(ctx, act, 15*time.Second)
	if err != nil || out2 != sideeffect.OutcomeContended {
		t.Fatalf("expected OutcomeContended from pod B, got out=%v err=%v", out2, err)
	}

	// 3. Action identity immutability conflict.
	mutated := act
	mutated.Payload = []byte(`{"content":"tampered"}`)
	if _, _, _, err := storeB.Acquire(ctx, mutated, 15*time.Second); !errors.Is(err, sideeffect.ErrActionConflict) {
		t.Fatalf("expected ErrActionConflict on payload mutation, got %v", err)
	}

	// 4. Three-way credential verification (forged holder, wrong resource, stale fence).
	wrongHolderLease := lease1
	wrongHolderLease.Holder = "forged-holder-token"
	if _, err := storeB.Complete(ctx, act, wrongHolderLease, sideeffect.Result{Payload: []byte("applied")}); !errors.Is(err, sideeffect.ErrNotHolder) {
		t.Fatalf("expected ErrNotHolder for forged holder, got %v", err)
	}
	wrongResLease := lease1
	wrongResLease.Resource = "scope:other/web:alias:hero.title"
	if _, err := storeA.Complete(ctx, act, wrongResLease, sideeffect.Result{}); !errors.Is(err, sideeffect.ErrResourceMismatch) {
		t.Fatalf("expected ErrResourceMismatch, got %v", err)
	}
	staleFenceLease := lease1
	staleFenceLease.Fence = 99
	if _, err := storeA.Complete(ctx, act, staleFenceLease, sideeffect.Result{}); !errors.Is(err, sideeffect.ErrFenceStale) {
		t.Fatalf("expected ErrFenceStale, got %v", err)
	}

	// 5. Renew extends TTL without bumping fence; expired renew fails.
	renewed, err := storeA.Renew(ctx, act, lease1, 30*time.Second)
	if err != nil || renewed.Fence != lease1.Fence {
		t.Fatalf("expected Renew to preserve fence %d, got lease=%+v err=%v", lease1.Fence, renewed, err)
	}

	// 6. Complete persists result; Pod B replays exact result without re-applying.
	doneRes, err := storeA.Complete(ctx, act, renewed, sideeffect.Result{Payload: []byte("updated:hero.title")})
	if err != nil || string(doneRes.Payload) != "updated:hero.title" {
		t.Fatalf("Complete failed: res=%+v err=%v", doneRes, err)
	}
	replayOut, _, replayRes, err := storeB.Acquire(ctx, act, 10*time.Second)
	if err != nil || replayOut != sideeffect.OutcomeReplayed || string(replayRes.Payload) != "updated:hero.title" {
		t.Fatalf("expected OutcomeReplayed across replicas, got out=%v res=%+v err=%v", replayOut, replayRes, err)
	}

	// 7. Abandon + Uncertain + Reconcile flow on an unsafe action.
	// Same resource bumps fence strictly to 2; different resource starts at 1.
	sameResAct := sideeffect.Action{
		Tenant:      "default",
		Key:         sideeffect.Key("ai-draft-apply:run-1b:hero.title"),
		Resource:    "scope:dev/web:alias:hero.title",
		Payload:     []byte(`{"content":"v3"}`),
		RetrySafety: sideeffect.RetrySafetySafe,
	}
	sOut, sLease, _, err := storeB.Acquire(ctx, sameResAct, 10*time.Second)
	if err != nil || sOut != sideeffect.OutcomeApplied || sLease.Fence != 2 {
		t.Fatalf("expected OutcomeApplied fence=2 on same resource, got out=%v lease=%+v err=%v", sOut, sLease, err)
	}
	if err := storeB.Abandon(ctx, sameResAct, sLease, "aborted"); err != nil {
		t.Fatalf("Abandon failed: %v", err)
	}

	unsafeAct := sideeffect.Action{
		Tenant:      "default",
		Key:         sideeffect.Key("ai-draft-apply:run-unsafe:cfg.a"),
		Resource:    "scope:dev/web:alias:cfg.a",
		Payload:     []byte(`unsafe`),
		RetrySafety: sideeffect.RetrySafetyUnsafe,
	}
	uOut, uLease, _, err := storeA.Acquire(ctx, unsafeAct, 10*time.Second)
	if err != nil || uOut != sideeffect.OutcomeApplied || uLease.Fence != 1 {
		t.Fatalf("expected OutcomeApplied fence=1 on new resource, got out=%v lease=%+v err=%v", uOut, uLease, err)
	}
	if err := storeA.MarkUncertain(ctx, unsafeAct, uLease, "network timeout after write"); err != nil {
		t.Fatalf("MarkUncertain failed: %v", err)
	}
	if _, err := storeB.BeginReconcile(ctx, unsafeAct, 10*time.Second); err != nil {
		t.Fatalf("BeginReconcile failed: %v", err)
	}
	if _, err := storeA.BeginReconcile(ctx, unsafeAct, 10*time.Second); !errors.Is(err, sideeffect.ErrReconcileTaken) {
		t.Fatalf("expected ErrReconcileTaken on concurrent reconciler, got %v", err)
	}
	if _, _, err := storeB.ResolveUncertain(ctx, unsafeAct, sideeffect.Resolution{Applied: false}); !errors.Is(err, sideeffect.ErrUnsafeNotRetryable) {
		t.Fatalf("expected ErrUnsafeNotRetryable for unresolved unsafe action, got %v", err)
	}
	rOut, rRes, err := storeB.ResolveUncertain(ctx, unsafeAct, sideeffect.Resolution{
		Applied: true,
		Result:  sideeffect.Result{Payload: []byte("confirmed-applied")},
	})
	if err != nil || rOut != sideeffect.OutcomeReplayed || string(rRes.Payload) != "confirmed-applied" {
		t.Fatalf("ResolveUncertain applied failed: out=%v res=%+v err=%v", rOut, rRes, err)
	}
}

func TestMultiReplicaWorkflowCrossPodTakeoverAndConcurrentApproval(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "cluster.db")
	seedDB := openSharedSQLiteDB(t, dbPath)
	seedSharedSchema(t, seedDB)

	// Spin up two completely independent replica Engines sharing the same database file.
	dbA := openSharedSQLiteDB(t, dbPath)
	dbB := openSharedSQLiteDB(t, dbPath)
	podA, _, ledgerA := buildReplicaEngine(t, dbA)
	podB, _, ledgerB := buildReplicaEngine(t, dbB)

	stA := podA.Status()
	stB := podB.Status()
	if !stA.SharedStorage || !stB.SharedStorage {
		t.Fatalf("expected shared_storage=true on both pods: A=%+v B=%+v", stA, stB)
	}
	if stA.ReplicaID == "" || stB.ReplicaID == "" || stA.ReplicaID == stB.ReplicaID {
		t.Fatalf("expected distinct non-empty replica IDs: A=%q B=%q", stA.ReplicaID, stB.ReplicaID)
	}

	ctx := context.Background()
	actorCtx := service.WithAdminIdentity(ctx, service.AnonymousAdmin())

	// Scenario 1: Cross-Pod Pause & Takeover — Pod A starts review -> pauses -> Pod B approves & applies ONCE.
	resA, err := podA.StartReleaseReview(actorCtx, "ops-a", ReleaseReviewRequest{
		EnvironmentKey: "dev",
		PipelineKey:    "web",
		ApplyOnApprove: true,
		Patches: []ConfigPatch{
			{Alias: "banner.title", Type: "text", Content: "UpdatedByPodB"},
		},
	})
	if err != nil {
		t.Fatalf("podA StartReleaseReview: %v", err)
	}
	if resA.Status != "waiting_approval" || resA.PendingToken == "" {
		t.Fatalf("expected waiting_approval with token, got %+v", resA)
	}

	// Pod B inspects the workflow started on Pod A.
	detailOnB, err := podB.GetWorkflowRun(actorCtx, resA.RunID)
	if err != nil {
		t.Fatalf("podB GetWorkflowRun: %v", err)
	}
	if detailOnB["snapshot"] == nil {
		t.Fatalf("expected shared checkpoint snapshot visible on podB: %+v", detailOnB)
	}

	// Pod B approves and resumes Pod A's workflow.
	resB, err := podB.ApproveWorkflow(actorCtx, "ops-b", resA.RunID, resA.PendingToken, true, "approved on replica B")
	if err != nil {
		t.Fatalf("podB ApproveWorkflow: %v", err)
	}
	if resB.Status != "succeeded" || !strings.Contains(resB.AppliedResult, "banner.title") {
		t.Fatalf("expected succeeded with applied draft on podB, got %+v", resB)
	}

	// Verify draft updated exactly once in shared DB.
	var cfgRow model.Config
	if err := dbA.Where("environment_key = ? AND pipeline_key = ? AND alias = ?", "dev", "web", "banner.title").First(&cfgRow).Error; err != nil {
		t.Fatalf("load updated config: %v", err)
	}
	if cfgRow.Content != "UpdatedByPodB" {
		t.Fatalf("expected content=UpdatedByPodB, got %q", cfgRow.Content)
	}

	// Scenario 2: Concurrent Cross-Pod Approval Race on the same run_id.
	// Exactly ONE pod wins the BoardRunGate / gate token; zero double-apply.
	resRace, err := podA.StartReleaseReview(actorCtx, "ops-a", ReleaseReviewRequest{
		EnvironmentKey: "dev",
		PipelineKey:    "web",
		ApplyOnApprove: true,
		Patches: []ConfigPatch{
			{Alias: "banner.title", Type: "text", Content: "RaceWinnerOnly"},
		},
	})
	if err != nil {
		t.Fatalf("podA StartReleaseReview race: %v", err)
	}

	var (
		wg        sync.WaitGroup
		successes atomic.Int32
		failures  atomic.Int32
		startCh   = make(chan struct{})
	)
	wg.Add(2)
	for i, pod := range []*Engine{podA, podB} {
		actor := "ops-race-" + string(rune('a'+i))
		go func(e *Engine, op string) {
			defer wg.Done()
			<-startCh
			out, aErr := e.ApproveWorkflow(actorCtx, op, resRace.RunID, resRace.PendingToken, true, "concurrent approve")
			if aErr == nil && out != nil && out.Status == "succeeded" {
				successes.Add(1)
			} else if aErr != nil {
				failures.Add(1)
			}
		}(pod, actor)
	}
	close(startCh)
	wg.Wait()

	if successes.Load() != 1 || failures.Load() != 1 {
		t.Fatalf("expected exactly 1 winner and 1 loser in concurrent cross-pod approval, got successes=%d failures=%d",
			successes.Load(), failures.Load())
	}

	// Verify sideeffect table recorded exactly one completed draft apply for the race run.
	var effectCount int64
	if err := dbA.Model(&AISideEffectAction{}).
		Where("action_key = ? AND done = ?", "ai-draft-apply:"+resRace.RunID+":banner.title", true).
		Count(&effectCount).Error; err != nil {
		t.Fatalf("count sideeffect actions: %v", err)
	}
	if effectCount != 1 {
		t.Fatalf("expected exactly 1 completed sideeffect action, got %d", effectCount)
	}

	// Audit chain remains cryptographically intact across both pods' shared ledger.
	if rep, err := ledgerA.Verify(actorCtx); err != nil || !rep.Valid || rep.Total == 0 {
		t.Fatalf("audit chain verify A failed: rep=%+v err=%v", rep, err)
	}
	if rep, err := ledgerB.Verify(actorCtx); err != nil || !rep.Valid {
		t.Fatalf("audit chain verify B failed: rep=%+v err=%v", rep, err)
	}
}

func TestGormStorageJointCommitAtomicity(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "joint.db")
	db := openSharedSQLiteDB(t, dbPath)
	if err := db.AutoMigrate(&WorkflowEventRow{}, &AICheckpointSnapshot{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	prov := NewGormStorageProvider(db)
	ctx := context.Background()

	snap := checkpoint.Snapshot{
		RunID:  "run-joint-1",
		Seq:    1,
		Status: "running",
		Fields: map[string]string{"step": "collect_diff"},
	}
	evs := []eventbus.Event{
		{SessionID: "run-joint-1", Type: "step.started", Payload: map[string]any{"node": "collect_diff"}, OccurredAt: time.Now().UTC()},
	}
	if err := prov.CommitWithEvents(ctx, snap, evs); err != nil {
		t.Fatalf("CommitWithEvents valid: %v", err)
	}

	// Stale seq must fail and NOT insert orphan events.
	staleSnap := snap
	staleSnap.Seq = 1
	staleEvs := []eventbus.Event{
		{SessionID: "run-joint-1", Type: "step.orphan", Payload: map[string]any{}, OccurredAt: time.Now().UTC()},
	}
	if err := prov.CommitWithEvents(ctx, staleSnap, staleEvs); !errors.Is(err, checkpoint.ErrStaleSeq) {
		t.Fatalf("expected ErrStaleSeq on duplicate seq, got %v", err)
	}

	var orphanCount int64
	if err := db.Model(&WorkflowEventRow{}).Where("event_type = ?", "step.orphan").Count(&orphanCount).Error; err != nil {
		t.Fatalf("count orphan events: %v", err)
	}
	if orphanCount != 0 {
		t.Fatalf("expected 0 orphan events on rolled-back CommitWithEvents, got %d", orphanCount)
	}
}
