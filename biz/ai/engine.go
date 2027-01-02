package ai

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/oagentkit/agent/roundguard"
	"github.com/oagentkit/guardx/logredact"
	"github.com/oagentkit/queue/sqlqueue"
	"github.com/oagentkit/queue/worker"
	"github.com/oagentkit/toolgate/policy"
	"github.com/oekit/concurrency/async"
	"github.com/oekit/concurrency/loop"
	"github.com/oekit/hertz/health"
	hertzsse "github.com/oekit/hertz/sse"
	"github.com/oekit/logx"
	"github.com/oekit/pkg/errors"
	"github.com/oekit/pkg/sse"
	"github.com/oekit/pkg/timex"
	"github.com/redis/go-redis/v9"
	"github.com/yi-nology/goagent-kernel/checkpoint"
	"github.com/yi-nology/goagent-kernel/commitgate"
	"github.com/yi-nology/goagent-kernel/contract"
	"github.com/yi-nology/goagent-kernel/eventbus"
	"github.com/yi-nology/goagent-kernel/reconcile"
	"github.com/yi-nology/goagent-kernel/sideeffect"
	"github.com/yi-nology/goagent-kernel/taskboard"
	"github.com/yi-nology/goagent-runtime/agentloop"
	"github.com/yi-nology/goagent-runtime/chat"
	"github.com/yi-nology/goagent-runtime/control"
	"github.com/yi-nology/goagent-runtime/observe"
	"github.com/yi-nology/goagent-runtime/pipeline"
	"github.com/yi-nology/goagent-runtime/runtime"
	"github.com/yi-nology/goagent-runtime/storage"
	"github.com/yi-nology/goagent-runtime/trace"
	"github.com/yi-nology/goagent-runtime/workflow"
	"github.com/yi-nology/rainbow_bridge/biz/audit"
	"github.com/yi-nology/rainbow_bridge/biz/observability"
	"github.com/yi-nology/rainbow_bridge/biz/service"
	appconfig "github.com/yi-nology/rainbow_bridge/pkg/config"
	"gorm.io/gorm"
)

var aiLog = logx.Delegating("ai/engine")

// SSEEventRecord stores a persisted SSE frame so reconnecting browsers can replay missed events.
type SSEEventRecord struct {
	Seq       uint64    `json:"seq"`
	RunID     string    `json:"run_id,omitempty"`
	EventType string    `json:"event_type"`
	Payload   string    `json:"payload"`
	CreatedAt time.Time `json:"created_at"`
}

// WorkflowRunMeta is persisted in the business database so operators can list/inspect runs cleanly.
type WorkflowRunMeta struct {
	RunID          string    `gorm:"primaryKey;size:64" json:"run_id"`
	WorkflowType   string    `gorm:"size:64;not null;index" json:"workflow_type"`
	EnvironmentKey string    `gorm:"size:191;index" json:"environment_key"`
	PipelineKey    string    `gorm:"size:191;index" json:"pipeline_key"`
	Scope          string    `gorm:"size:255" json:"scope"`
	Actor          string    `gorm:"size:128;index" json:"actor"`
	ReplicaID      string    `gorm:"size:128;index" json:"replica_id,omitempty"`
	Status         string    `gorm:"size:32;not null;index" json:"status"`
	PendingNode    string    `gorm:"size:64" json:"pending_node,omitempty"`
	PendingToken   string    `gorm:"size:128" json:"-"`
	PendingPrompt  string    `gorm:"type:text" json:"pending_prompt,omitempty"`
	RiskLevel      string    `gorm:"size:32" json:"risk_level"`
	Summary        string    `gorm:"type:text" json:"summary"`
	RequestJSON    string    `gorm:"type:text" json:"request_json,omitempty"`
	ResultJSON     string    `gorm:"type:text" json:"result_json,omitempty"`
	CreatedAt      time.Time `gorm:"index" json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// TableName returns the GORM table name for WorkflowRunMeta.
func (WorkflowRunMeta) TableName() string {
	return "ai_workflow_run"
}

// WorkflowEventRow persists SSE events for cursor-based replay.
type WorkflowEventRow struct {
	ID        uint64    `gorm:"primaryKey;autoIncrement" json:"id"`
	RunID     string    `gorm:"size:64;index" json:"run_id"`
	EventType string    `gorm:"size:64;not null;index" json:"event_type"`
	Payload   string    `gorm:"type:text" json:"payload"`
	CreatedAt time.Time `gorm:"index" json:"created_at"`
}

// TableName returns the GORM table name for WorkflowEventRow.
func (WorkflowEventRow) TableName() string {
	return "ai_workflow_event"
}

// StatusInfo reports engine capabilities and active integrations to the workbench.
type StatusInfo struct {
	Enabled          bool     `json:"enabled"`
	LLMConfigured    bool     `json:"llm_configured"`
	Model            string   `json:"model"`
	ReplicaID        string   `json:"replica_id,omitempty"`
	SharedStorage    bool     `json:"shared_storage"`
	EventBusMode     string   `json:"event_bus_mode,omitempty"`
	ControlBackend   string   `json:"control_backend,omitempty"`
	WorkflowBackend  string   `json:"workflow_backend"`
	AgentBackend     string   `json:"agent_backend"`
	QueueWorkers     int      `json:"queue_workers"`
	QueueBackend     string   `json:"queue_backend,omitempty"`
	QueuePending     int64    `json:"queue_pending"`
	QueueRunning     int64    `json:"queue_running"`
	QueueDeadLetter  int64    `json:"queue_dead_letter"`
	BreakerState     string   `json:"breaker_state,omitempty"`
	BreakerFallbacks uint64   `json:"breaker_fallbacks"`
	SSRFGuardEnabled bool     `json:"ssrf_guard_enabled"`
	AllowDraftApply  bool     `json:"allow_draft_apply"`
	Workflows        []string `json:"workflows"`
	Tools            []string `json:"tools"`
	KernelVersion    string   `json:"kernel_version"`
	ActiveRuns       int      `json:"active_runs"`
}

// Engine wires goagent-runtime (Workflow + Standalone Agent Runtime + Control + Trace),
// goagent-kernel (commitgate + contract + eventbus), oagentkit (toolgate/policy + guardx),
// oekit/pkg/sse, and biz/audit into Rainbow Bridge.
type Engine struct {
	db             *gorm.DB
	svc            *service.Service
	auditLedger    *audit.Ledger
	cfg            appconfig.AIConfig
	model          chat.Model
	modelName      string
	replicaID      string
	sharedStorage  bool
	eventBusMode   string
	controlBackend string
	clock          timex.Clock

	agentRT     *runtime.Runtime
	store       storage.Provider
	effects     sideeffect.Store
	board       *GormBoardStore
	control     *control.Controller
	reconciler  *reconcile.Reconciler
	queueStore  *sqlqueue.Store
	queuePool   *worker.Pool
	wf          *runtime.Workflow
	checkpoints checkpoint.StoreCAS
	reviewApp   *runtime.WorkflowApp
	diagnoseApp *runtime.WorkflowApp
	tools       []pipeline.Tool
	policyGate  *policy.Gate
	commitGuard *commitgate.Guard

	traces       *trace.Collector
	sseHub       *sse.Hub
	sseResp      *hertzsse.Responder
	eventBus     SSEEventBus
	sseMu        sync.Mutex
	sseReplay    []sse.Event
	seenSeqs     map[uint64]struct{}
	seenOrder    []uint64
	sseNextID    uint64
	bgWG         sync.WaitGroup
	maintCancel  context.CancelFunc
	maintLoop    *loop.Loop
	sessionsMu   sync.RWMutex
	sessions     map[string]*runtime.Session
	sessionOrder []string
	maxSessions  int
}

// EngineDependencies bundles collaborators injected into NewEngine.
type EngineDependencies struct {
	DB                     *gorm.DB
	Service                *service.Service
	AuditLedger            *audit.Ledger
	Config                 appconfig.AIConfig
	RedisClient            *redis.Client
	PGDSN                  string
	SSEEventBus            SSEEventBus
	QueueHeartbeatInterval time.Duration
	QueueStaleAfter        time.Duration
	MaintenanceInterval    time.Duration
	MaxSessions            int
}

// NewEngine constructs and migrates the goagent-kernel + goagent-runtime AI & Workflow engine.
func NewEngine(ctx context.Context, deps EngineDependencies) (*Engine, error) {
	if deps.Service == nil {
		return nil, errors.New("ai engine requires service")
	}
	cfg := deps.Config
	if cfg.QueueWorkers <= 0 {
		cfg.QueueWorkers = 2
	}
	if cfg.ReviewTimeout == "" {
		cfg.ReviewTimeout = "30m"
	}
	if cfg.ReviewTTL == "" {
		cfg.ReviewTTL = "60s"
	}

	if deps.DB != nil {
		if err := deps.DB.AutoMigrate(
			&WorkflowRunMeta{},
			&WorkflowEventRow{},
			&AICheckpointSnapshot{},
			&AIBoardTask{},
			&AISideEffectResource{},
			&AISideEffectAction{},
			&AIControlState{},
			&AIWorkflowQueueItem{},
		); err != nil {
			return nil, errors.Wrap(err, "migrate ai distributed runtime tables")
		}
	}

	if cfg.DBPath != "" && cfg.DBPath != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(cfg.DBPath), 0o755); err != nil {
			return nil, errors.Wrap(err, "create ai runtime db dir")
		}
	}

	model, modelName, err := buildChatModel(ctx, cfg)
	if err != nil {
		return nil, errors.Wrap(err, "build chat model")
	}

	replicaID := newReplicaID()
	bootTime := time.Now().UTC()

	var (
		ctrlStore      control.Store
		controlBackend string
	)
	if deps.DB != nil {
		ctrlStore = NewGormControlStore(deps.DB)
		controlBackend = "gorm-cas"
	} else {
		ctrlStore = control.NewMemStore()
		controlBackend = "memory"
	}
	ctrl, err := control.New(ctrlStore)
	if err != nil {
		return nil, errors.Wrap(err, "init control controller")
	}

	hub := sse.NewHub()
	maxSessions := deps.MaxSessions
	if maxSessions <= 0 {
		maxSessions = 256
	}
	eng := &Engine{
		db:             deps.DB,
		svc:            deps.Service,
		auditLedger:    deps.AuditLedger,
		cfg:            cfg,
		model:          model,
		modelName:      modelName,
		replicaID:      replicaID,
		controlBackend: controlBackend,
		clock:          timex.SystemClock{},
		control:        ctrl,
		policyGate:     policy.NewGate(policy.DefaultPolicy(), nil),
		commitGuard:    commitgate.NewGuard(contract.IsTerminalStatus),
		traces:         trace.NewCollector(),
		sseHub:         hub,
		seenSeqs:       make(map[uint64]struct{}, 256),
		sessions:       make(map[string]*runtime.Session),
		maxSessions:    maxSessions,
	}
	eng.sseResp = hertzsse.NewResponder(hub, eng.replaySSEEvents)

	if deps.DB != nil {
		rec, recErr := reconcile.New(NewGormReconcileStore(deps.DB), eng.publishReconcileEvent, reconcile.Config{
			InstanceID:       replicaID,
			Boot:             bootTime,
			DisableHeartbeat: true,
		})
		if recErr != nil {
			return nil, errors.Wrap(recErr, "init orphan reconciler")
		}
		eng.reconciler = rec
	}

	// Wire cross-replica SSE event fan-out bus:
	// explicit bus > Redis Pub/Sub > PostgreSQL LISTEN/NOTIFY > local-only.
	switch {
	case deps.SSEEventBus != nil:
		eng.eventBus = deps.SSEEventBus
	case deps.RedisClient != nil:
		eng.eventBus = NewRedisSSEEventBus(deps.RedisClient, "rb:ai:events")
	case strings.TrimSpace(deps.PGDSN) != "":
		if pgBus, pgErr := NewPGNotifySSEEventBus(deps.PGDSN, "rb_ai_events"); pgErr == nil {
			eng.eventBus = pgBus
		} else {
			aiLog.Warn("failed to init postgres LISTEN/NOTIFY bus, falling back to local-only", logx.ErrKey, pgErr)
		}
	}
	if eng.eventBus != nil {
		eng.eventBusMode = eng.eventBus.Mode()
		if subErr := eng.eventBus.Subscribe(context.Background(), eng.handleRemoteSSEEvent); subErr != nil {
			aiLog.Warn("failed to subscribe cross-replica SSE bus", "mode", eng.eventBusMode, logx.ErrKey, subErr)
			_ = eng.eventBus.Close()
			eng.eventBus = nil
			eng.eventBusMode = "local-only"
		}
	} else {
		eng.eventBusMode = "local-only"
	}

	tools := eng.buildGovernedTools()
	eng.tools = tools

	// Approval gate uses oagentkit/toolgate/policy to enforce mutating tool governance.
	approvalGate := func(_ context.Context, _ string, call chat.ToolCall) (agentloop.Approval, error) {
		mutating := false
		for _, t := range tools {
			if t.Name == call.Name {
				mutating = !t.Safe
				break
			}
		}
		dec := eng.policyGate.Decide(ctx, policy.Op{
			Type:     policy.OpToolCall,
			Mode:     policy.ModeConfirm,
			Tool:     call.Name,
			Risk:     riskForTool(call.Name, mutating),
			Mutating: policy.Mutating(mutating),
		})
		switch dec.Verdict {
		case policy.VerdictAuto:
			return agentloop.ApprovalApprove, nil
		case policy.VerdictDeny:
			return agentloop.ApprovalDeny, nil
		default:
			return agentloop.ApprovalSuspend, nil
		}
	}

	redactingSink := observe.RedactSink(func(ev eventbus.Event) {
		eng.traces.Handle(ev)
		eng.publishKernelEvent(ev.SessionID, ev.Type, ev.Payload)
	}, logredact.Redact)

	agentModel := eng.model
	if agentModel == nil {
		agentModel = &deterministicAgentModel{eng: eng}
	}

	rtCfg := runtime.Config{
		Model:  agentModel,
		Tools:  tools,
		System: "你是虹桥计划（Rainbow Bridge）配置运维助手。只根据工具返回的真实配置数据作答，敏感项必须提醒人工确认，不得编造环境或版本号。",
		Budget: roundguard.Budget{
			MaxRounds:    6,
			MaxToolCalls: 12,
		},
		Observer:     redactingSink,
		ApprovalGate: approvalGate,
		Controller:   ctrl,
	}
	// Build durable Workflow + Agent Runtime backed by shared GORM storage (SQLite/MySQL/Postgres)
	// with cross-replica exclusive ownership via taskboard.Board + workflow.BoardRunGate.
	obsSink := observe.RedactSink(func(ev eventbus.Event) {
		eng.traces.Handle(ev)
		eng.publishKernelEvent(ev.SessionID, ev.Type, ev.Payload)
	}, logredact.Redact)

	var runGate workflow.RunGate
	if deps.DB != nil {
		eng.sharedStorage = true
		eng.store = NewGormStorageProvider(deps.DB)
		eng.checkpoints = eng.store.Checkpoints()
		eng.effects = eng.store.Effects()
		eng.board = NewGormBoardStore(deps.DB)
		var gateErr error
		runGate, gateErr = workflow.BoardRunGate(eng.board, taskboard.AgentID(replicaID))
		if gateErr != nil {
			return nil, errors.Wrap(gateErr, "init distributed workflow run gate")
		}
	} else {
		eng.store = storage.NewMem()
		eng.effects = eng.store.Effects()
	}

	agentRT, err := runtime.NewEmbedded(rtCfg, runtime.WithStorage(eng.store), runtime.WithSideEffectTTL(cfg.ParseReviewTTL()))
	if err != nil {
		return nil, errors.Wrap(err, "init embedded agent runtime")
	}
	eng.agentRT = agentRT

	var wf *runtime.Workflow
	if deps.DB != nil {
		wf, err = runtime.NewWorkflow(runtime.WorkflowConfig{
			Backend:      runtime.WorkflowMemory(),
			RunGate:      runGate,
			OwnershipTTL: runtime.DefaultOwnershipTTL,
			Observer:     obsSink,
		}, runtime.WithStorage(eng.store))
	} else {
		wf, err = runtime.NewWorkflow(runtime.WorkflowConfig{
			Backend:      runtime.WorkflowMemory(),
			OwnershipTTL: runtime.DefaultOwnershipTTL,
			Observer:     obsSink,
		})
		if err == nil {
			eng.checkpoints = wf.Store()
		}
	}
	if err != nil {
		_ = agentRT.Close()
		return nil, errors.Wrap(err, "init workflow runtime")
	}
	eng.wf = wf

	reviewGraph, err := eng.buildReleaseReviewGraph()
	if err != nil {
		_ = wf.Close()
		_ = agentRT.Close()
		return nil, errors.Wrap(err, "build release_review workflow graph")
	}
	reviewApp, err := wf.Bind(reviewGraph)
	if err != nil {
		_ = wf.Close()
		_ = agentRT.Close()
		return nil, errors.Wrap(err, "bind release_review workflow")
	}
	eng.reviewApp = reviewApp

	diagnoseGraph, err := eng.buildDriftDiagnosisGraph()
	if err != nil {
		_ = wf.Close()
		_ = agentRT.Close()
		return nil, errors.Wrap(err, "build drift_diagnosis workflow graph")
	}
	diagnoseApp, err := wf.Bind(diagnoseGraph)
	if err != nil {
		_ = wf.Close()
		_ = agentRT.Close()
		return nil, errors.Wrap(err, "bind drift_diagnosis workflow")
	}
	eng.diagnoseApp = diagnoseApp

	if eng.reconciler != nil {
		if recovered, recErr := eng.RecoverBootOrphans(ctx); recErr != nil {
			aiLog.Warn("boot-time orphan workflow reconciliation completed with warnings", "recovered", recovered, logx.ErrKey, recErr)
		} else if recovered > 0 {
			observability.Default().ReconcileRecovered.WithLabelValues("boot").Add(float64(recovered))
			aiLog.Info("boot-time orphan workflow reconciliation reclaimed stalled runs", "recovered", recovered, "replica", eng.replicaID)
		}
	}

	// Start durable cross-replica async workflow queue worker pool (oagentkit/queue/sqlqueue + worker.Pool).
	if deps.DB != nil {
		if sqlDB, dbErr := deps.DB.DB(); dbErr == nil && sqlDB != nil {
			qStore := sqlqueue.New(sqlDB, sqlDialectForGorm(deps.DB), replicaID).
				WithTable(workflowQueueTable).
				WithMaxAttempts(3)
			if migErr := qStore.Migrate(ctx); migErr != nil {
				_ = eng.Close(context.Background())
				return nil, errors.Wrap(migErr, "migrate sqlqueue workflow task table")
			}
			eng.queueStore = qStore
			pool := &worker.Pool{
				Queue:             qStore,
				Run:               eng.executeQueuedWorkflow,
				N:                 cfg.QueueWorkers,
				Log:               logx.Delegating("ai/queue"),
				HeartbeatInterval: deps.QueueHeartbeatInterval,
				StaleAfter:        deps.QueueStaleAfter,
			}
			pool.Start(context.Background())
			eng.queuePool = pool
		}
	}

	// Start periodic background maintenance loop:
	// - event-stall dead-replica workflow reconciliation (RecoverInterrupted)
	// - bounded retention pruning for ai_board_task (7d) and ai_sideeffect_action (30d)
	if deps.DB != nil {
		maintInterval := deps.MaintenanceInterval
		if maintInterval <= 0 {
			maintInterval = 60 * time.Second
		}
		maintCtx, maintCancel := context.WithCancel(context.Background())
		eng.maintCancel = maintCancel
		eng.maintLoop = loop.Run(maintCtx, loop.Config{
			Interval:   maintInterval,
			FirstDelay: maintInterval,
			Name:       "ai.maintenance",
		}, eng.runMaintenanceTick)
	}

	return eng, nil
}

func (e *Engine) runMaintenanceTick(_ context.Context) {
	if e == nil {
		return
	}
	tickCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := e.RecoverInterrupted(tickCtx); err != nil {
		aiLog.Warn("periodic orphan workflow reconciliation completed with warnings", logx.ErrKey, err)
	}
	if e.board != nil {
		if _, err := e.board.PruneExpired(tickCtx, 7*24*time.Hour); err != nil {
			aiLog.Warn("prune expired taskboard leases failed", logx.ErrKey, err)
		}
	}
	if es, ok := e.effects.(*GormEffectStore); ok && es != nil {
		if _, err := es.PruneCompleted(tickCtx, 30*24*time.Hour); err != nil {
			aiLog.Warn("prune completed sideeffect records failed", logx.ErrKey, err)
		}
	}
	if e.db != nil {
		if _, err := NewGormEventStore(e.db).PruneOlderThan(tickCtx, 30*24*time.Hour); err != nil {
			aiLog.Warn("prune old ai_workflow_event rows failed", logx.ErrKey, err)
		}
	}
	if e.svc != nil {
		if err := e.svc.EnsureAuthSessionsReady(tickCtx); err != nil {
			aiLog.Warn("periodic prune expired auth sessions failed", logx.ErrKey, err)
		}
	}
}

func (e *Engine) getOrCreateSession(ctx context.Context, sessionID string) (*runtime.Session, error) {
	e.sessionsMu.Lock()
	if sess, ok := e.sessions[sessionID]; ok {
		e.touchSessionLocked(sessionID)
		e.sessionsMu.Unlock()
		return sess, nil
	}
	e.sessionsMu.Unlock()

	// Create session outside sessionsMu so DB I/O never blocks concurrent readers.
	sess, err := e.agentRT.NewSession(ctx, runtime.SessionOptions{ID: sessionID})
	if err != nil {
		return nil, err
	}

	e.sessionsMu.Lock()
	if existing, ok := e.sessions[sessionID]; ok {
		e.touchSessionLocked(sessionID)
		e.sessionsMu.Unlock()
		return existing, nil
	}
	e.sessions[sessionID] = sess
	e.sessionOrder = append(e.sessionOrder, sessionID)
	if e.maxSessions > 0 && len(e.sessions) > e.maxSessions {
		oldestID := e.sessionOrder[0]
		e.sessionOrder = e.sessionOrder[1:]
		delete(e.sessions, oldestID)
	}
	e.sessionsMu.Unlock()
	return sess, nil
}

func (e *Engine) touchSessionLocked(sessionID string) {
	for i, id := range e.sessionOrder {
		if id == sessionID {
			e.sessionOrder = append(e.sessionOrder[:i], e.sessionOrder[i+1:]...)
			break
		}
	}
	e.sessionOrder = append(e.sessionOrder, sessionID)
}

// RecoverBootOrphans reclaims running workflows owned by this replica (or unowned)
// whose last activity predates this process's boot anchor.
func (e *Engine) RecoverBootOrphans(ctx context.Context) (int, error) {
	if e == nil || e.reconciler == nil {
		return 0, nil
	}
	return e.reconciler.RecoverBootOrphans(ctx)
}

// RecoverInterrupted runs periodic event-stall reconciliation across running workflows.
func (e *Engine) RecoverInterrupted(ctx context.Context) (int, error) {
	if e == nil || e.reconciler == nil {
		return 0, nil
	}
	n, err := e.reconciler.RecoverInterrupted(ctx)
	if n > 0 {
		observability.Default().ReconcileRecovered.WithLabelValues("interrupted").Add(float64(n))
	}
	return n, err
}

// Close releases all runtime resources and waits for background event writes to finish.
func (e *Engine) Close(ctx context.Context) error {
	if e == nil {
		return nil
	}
	var firstErr error
	if e.maintCancel != nil {
		e.maintCancel()
	}
	if e.maintLoop != nil {
		e.maintLoop.Wait()
	}
	if e.queuePool != nil {
		if err := e.queuePool.Close(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if e.eventBus != nil {
		if err := e.eventBus.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if e.sseHub != nil {
		_ = e.sseHub.Close(ctx)
	}
	if e.wf != nil {
		if err := e.wf.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if e.agentRT != nil {
		if err := e.agentRT.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	e.bgWG.Wait()
	return firstErr
}

// SSEHandler returns the oekit/hertz/sse Responder HTTP handler for /api/v1/ai/events.
func (e *Engine) SSEHandler() *hertzsse.Responder {
	return e.sseResp
}

// QueueHealthChecker returns an oekit/hertz/health checker verifying sqlqueue
// reachability and guarding against dead-letter queue buildup (> 50 dead-letter items).
func (e *Engine) QueueHealthChecker() health.HealthChecker {
	if e == nil || e.queueStore == nil || e.db == nil {
		return nil
	}
	return func(ctx context.Context) error {
		var dead int64
		if err := e.db.WithContext(ctx).Table(workflowQueueTable).
			Where("status = ?", sqlqueue.StatusDeadLetter).
			Count(&dead).Error; err != nil {
			return errors.Wrap(err, "check ai workflow queue table")
		}
		if dead > 50 {
			return errors.Newf("ai workflow dead-letter backlog exceeded threshold (%d > 50)", dead)
		}
		return nil
	}
}

// Status returns current engine capabilities.
func (e *Engine) Status() StatusInfo {
	var active int64
	if e.db != nil {
		_ = e.db.Model(&WorkflowRunMeta{}).
			Where("status IN ?", []string{contract.StatusRunning, contract.StatusCreated, contract.StatusWaitingApproval}).
			Count(&active).Error
	}
	toolNames := make([]string, 0, len(e.tools))
	for _, t := range e.tools {
		toolNames = append(toolNames, t.Name)
	}
	sort.Strings(toolNames)
	wfBackend := e.wf.Report()
	agentBackend := "goagent-runtime/embedded(memory)"
	if e.sharedStorage {
		wfBackend = "ownership=board-gate(shared-gorm,replica=" + e.replicaID + ")"
		agentBackend = "goagent-runtime/embedded(shared-gorm)"
	}
	var qPending, qRunning, qDead int64
	qBackend := "disabled"
	if e.queueStore != nil {
		qBackend = "sqlqueue-worker-pool"
		qPending = e.countQueueByStatus(context.Background(), sqlqueue.StatusPending)
		qRunning = e.countQueueByStatus(context.Background(), sqlqueue.StatusRunning)
		qDead = e.countQueueByStatus(context.Background(), sqlqueue.StatusDeadLetter)
	}
	breakerState := "closed"
	var breakerFallbacks uint64
	if rm, ok := e.model.(*resilientChatModel); ok {
		breakerState = rm.State()
		breakerFallbacks = rm.FallbackCount()
	}
	return StatusInfo{
		Enabled:          true,
		LLMConfigured:    e.model != nil,
		Model:            e.modelName,
		ReplicaID:        e.replicaID,
		SharedStorage:    e.sharedStorage,
		EventBusMode:     e.eventBusMode,
		ControlBackend:   e.controlBackend,
		WorkflowBackend:  wfBackend,
		AgentBackend:     agentBackend,
		QueueWorkers:     e.cfg.QueueWorkers,
		QueueBackend:     qBackend,
		QueuePending:     qPending,
		QueueRunning:     qRunning,
		QueueDeadLetter:  qDead,
		BreakerState:     breakerState,
		BreakerFallbacks: breakerFallbacks,
		SSRFGuardEnabled: true,
		AllowDraftApply:  e.cfg.AllowDraftApply,
		Workflows:        []string{"release_review", "drift_diagnosis"},
		Tools:            toolNames,
		KernelVersion:    "goagent-kernel+v0.101.0",
		ActiveRuns:       int(active),
	}
}

func (e *Engine) markSeenSeqLocked(seq uint64) bool {
	if e.seenSeqs == nil {
		e.seenSeqs = make(map[uint64]struct{}, 256)
	}
	if _, dup := e.seenSeqs[seq]; dup {
		return true
	}
	e.seenSeqs[seq] = struct{}{}
	e.seenOrder = append(e.seenOrder, seq)
	if len(e.seenOrder) > 512 {
		evict := e.seenOrder[0]
		e.seenOrder = e.seenOrder[1:]
		delete(e.seenSeqs, evict)
	}
	return false
}

func (e *Engine) publishKernelEvent(runID, eventType string, payload map[string]any) {
	if e == nil || e.sseHub == nil {
		return
	}
	now := e.clock.Now().UTC()
	cleanPayload := logredact.RedactValue(payload)
	encoded, _ := json.Marshal(map[string]any{
		"run_id":     runID,
		"type":       eventType,
		"payload":    cleanPayload,
		"replica_id": e.replicaID,
		"at":         now.Format(time.RFC3339Nano),
	})

	var seq uint64
	persisted := false
	if e.db != nil {
		row := WorkflowEventRow{
			RunID:     runID,
			EventType: eventType,
			Payload:   string(encoded),
			CreatedAt: now,
		}
		// Persist before fan-out so row.ID provides a cluster-wide monotonic SSE cursor
		// enabling gap-free Last-Event-ID replay on any replica or after Pod restart.
		if err := runWithSQLRetry(context.Background(), func() error {
			return e.db.Create(&row).Error
		}); err == nil && row.ID > 0 {
			seq = row.ID
			persisted = true
		}
	}
	if !persisted {
		e.sseMu.Lock()
		e.sseNextID++
		seq = e.sseNextID
		e.sseMu.Unlock()
	}

	sseEv := sse.Event{
		ID:   seq,
		Type: eventType,
		Data: string(encoded),
	}

	e.sseMu.Lock()
	e.markSeenSeqLocked(seq)
	e.sseReplay = append(e.sseReplay, sseEv)
	if len(e.sseReplay) > 256 {
		e.sseReplay = e.sseReplay[len(e.sseReplay)-256:]
	}
	e.sseMu.Unlock()

	e.sseHub.Emit(sseEv)
	observability.Default().SSEEventsPublished.WithLabelValues("local").Inc()

	if e.eventBus != nil {
		crossEv := CrossReplicaEvent{
			OriginReplica: e.replicaID,
			Seq:           seq,
			RunID:         runID,
			EventType:     eventType,
			Data:          string(encoded),
			CreatedAt:     now,
		}
		bus := e.eventBus
		e.bgWG.Add(1)
		async.GoSafe(func() {
			defer e.bgWG.Done()
			pubCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if err := bus.Publish(pubCtx, crossEv); err != nil {
				aiLog.Debug("cross-replica sse publish skipped", "mode", bus.Mode(), logx.ErrKey, err)
			}
		})
	}
}

func (e *Engine) handleRemoteSSEEvent(ev CrossReplicaEvent) {
	if e == nil || e.sseHub == nil || ev.Seq == 0 {
		return
	}
	// Deduplicate self-echoes and repeated Pub/Sub deliveries.
	if ev.OriginReplica == e.replicaID {
		return
	}
	sseEv := sse.Event{
		ID:   ev.Seq,
		Type: ev.EventType,
		Data: ev.Data,
	}
	e.sseMu.Lock()
	if e.markSeenSeqLocked(ev.Seq) {
		e.sseMu.Unlock()
		return
	}
	e.sseReplay = append(e.sseReplay, sseEv)
	if len(e.sseReplay) > 256 {
		e.sseReplay = e.sseReplay[len(e.sseReplay)-256:]
	}
	e.sseMu.Unlock()

	e.sseHub.Emit(sseEv)
	observability.Default().SSEEventsPublished.WithLabelValues("remote").Inc()
}

func (e *Engine) replaySSEEvents(ctx context.Context, after uint64) []sse.Event {
	const replayLimit = 256
	var out []sse.Event
	var maxDBID uint64
	seen := make(map[uint64]struct{}, replayLimit)

	// 1. Primary cursor replay from shared DB so reconnects work across any replica or Pod restart.
	if e.db != nil {
		var rows []WorkflowEventRow
		if err := e.db.Where("id > ?", after).Order("id ASC").Limit(replayLimit).Find(&rows).Error; err == nil {
			out = make([]sse.Event, 0, len(rows))
			for _, r := range rows {
				out = append(out, sse.Event{
					ID:   r.ID,
					Type: r.EventType,
					Data: r.Payload,
				})
				seen[r.ID] = struct{}{}
				if r.ID > maxDBID {
					maxDBID = r.ID
				}
			}
		}
	}

	// 2. Merge any local in-memory events beyond DB snapshot (e.g. DB-less mode or in-flight publish).
	e.sseMu.Lock()
	for _, ev := range e.sseReplay {
		if ev.ID > after {
			if _, dup := seen[ev.ID]; !dup {
				out = append(out, ev)
				seen[ev.ID] = struct{}{}
			}
		}
	}
	e.sseMu.Unlock()

	if len(out) > 1 {
		sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	}
	return out
}

func newRunID(prefix string) string {
	buf := make([]byte, 6)
	_, _ = rand.Read(buf)
	return fmt.Sprintf("%s-%d-%s", prefix, time.Now().UTC().Unix(), hex.EncodeToString(buf))
}

func newReplicaID() string {
	host, _ := os.Hostname()
	host = strings.TrimSpace(host)
	if host == "" {
		host = "rb"
	}
	if len(host) > 24 {
		host = host[:24]
	}
	buf := make([]byte, 4)
	_, _ = rand.Read(buf)
	return fmt.Sprintf("%s-%s", host, hex.EncodeToString(buf))
}

func (e *Engine) upsertRunMeta(ctx context.Context, meta *WorkflowRunMeta) {
	if e.db == nil || meta == nil {
		return
	}
	meta.UpdatedAt = e.clock.Now().UTC()
	if meta.CreatedAt.IsZero() {
		meta.CreatedAt = meta.UpdatedAt
	}
	_ = e.db.WithContext(context.WithoutCancel(ctx)).Save(meta).Error
}

func (e *Engine) recordAudit(ctx context.Context, input audit.EntryInput) {
	if e.svc != nil {
		e.svc.RecordAudit(ctx, input)
	}
}

// ListWorkflowRuns returns recent workflow runs ordered newest first.
func (e *Engine) ListWorkflowRuns(ctx context.Context, limit int) ([]WorkflowRunMeta, error) {
	if e.db == nil {
		return []WorkflowRunMeta{}, nil
	}
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	var rows []WorkflowRunMeta
	if err := e.db.WithContext(ctx).Order("created_at DESC").Limit(limit).Find(&rows).Error; err != nil {
		return nil, errors.Wrap(err, "list workflow runs")
	}
	return rows, nil
}

// GetWorkflowRun returns full live status, deterministic plan, metadata, and trace trajectory for one run.
func (e *Engine) GetWorkflowRun(ctx context.Context, runID string) (map[string]any, error) {
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return nil, errors.New("run_id is required")
	}
	var meta WorkflowRunMeta
	if e.db != nil {
		if err := e.db.WithContext(ctx).Where("run_id = ?", runID).First(&meta).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errors.Wrap(err, "load workflow run meta")
		}
	}
	var snapMap any
	var planVal any
	if e.checkpoints != nil {
		if snap, loadErr := e.checkpoints.Load(ctx, runID); loadErr == nil {
			snapMap = map[string]any{
				"run_id": snap.RunID,
				"seq":    snap.Seq,
				"status": snap.Status,
				"done":   snap.Done,
				"fields": snap.Fields,
			}
			if meta.Status != "" && snap.Status != "" {
				meta.Status = snap.Status
			}
		} else if errors.Is(loadErr, checkpoint.ErrNotFound) && meta.RunID == "" {
			return nil, errors.NewNotFoundError("workflow run not found")
		}
	}
	if plan, planErr := e.workflowAppFor(meta.WorkflowType).Plan(ctx, runID); planErr == nil {
		planVal = plan
	}
	sessionTrace, hasTrace := e.traces.Session(runID)
	usage := e.traces.UsageSummary(runID)

	out := map[string]any{
		"run_id":    runID,
		"meta":      meta,
		"snapshot":  snapMap,
		"plan":      planVal,
		"usage":     usage,
		"has_trace": hasTrace,
		"outputs":   decodeResultOutputs(meta.ResultJSON),
	}
	if hasTrace {
		out["trace"] = sessionTrace
	}
	return out, nil
}

func decodeResultOutputs(raw string) any {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return raw
	}
	return m
}
