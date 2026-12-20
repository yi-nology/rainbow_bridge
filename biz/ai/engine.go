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
	"github.com/oagentkit/toolgate/policy"
	"github.com/oekit/concurrency/async"
	hertzsse "github.com/oekit/hertz/sse"
	"github.com/oekit/logx"
	"github.com/oekit/pkg/errors"
	"github.com/oekit/pkg/sse"
	"github.com/oekit/pkg/timex"
	"github.com/yi-nology/goagent-kernel/checkpoint"
	"github.com/yi-nology/goagent-kernel/commitgate"
	"github.com/yi-nology/goagent-kernel/contract"
	"github.com/yi-nology/goagent-kernel/eventbus"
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
	Enabled            bool     `json:"enabled"`
	LLMConfigured      bool     `json:"llm_configured"`
	Model              string   `json:"model"`
	WorkflowBackend    string   `json:"workflow_backend"`
	AgentBackend       string    `json:"agent_backend"`
	QueueWorkers       int      `json:"queue_workers"`
	AllowDraftApply    bool     `json:"allow_draft_apply"`
	Workflows          []string `json:"workflows"`
	Tools              []string `json:"tools"`
	KernelVersion      string   `json:"kernel_version"`
	ActiveRuns         int      `json:"active_runs"`
}

// Engine wires goagent-runtime (Workflow + Standalone Agent Runtime + Control + Trace),
// goagent-kernel (commitgate + contract + eventbus), oagentkit (toolgate/policy + guardx),
// oekit/pkg/sse, and biz/audit into Rainbow Bridge.
type Engine struct {
	db          *gorm.DB
	svc         *service.Service
	auditLedger *audit.Ledger
	cfg         appconfig.AIConfig
	model       chat.Model
	modelName   string
	clock       timex.Clock

	agentRT        *runtime.Runtime
	store          storage.Provider
	control        *control.Controller
	wf             *runtime.Workflow
	checkpoints    checkpoint.StoreCAS
	reviewEngine   *workflow.Engine
	diagnoseEngine *workflow.Engine
	tools       []pipeline.Tool
	policyGate  *policy.Gate
	commitGuard *commitgate.Guard

	traces      *trace.Collector
	sseHub      *sse.Hub
	sseResp     *hertzsse.Responder
	sseMu       sync.Mutex
	sseReplay   []sse.Event
	sseNextID   uint64
	bgWG        sync.WaitGroup
	sessionsMu  sync.RWMutex
	sessions    map[string]*runtime.Session
}

// EngineDependencies bundles collaborators injected into NewEngine.
type EngineDependencies struct {
	DB          *gorm.DB
	Service     *service.Service
	AuditLedger *audit.Ledger
	Config      appconfig.AIConfig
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
		if err := deps.DB.AutoMigrate(&WorkflowRunMeta{}, &WorkflowEventRow{}, &AICheckpointSnapshot{}); err != nil {
			return nil, errors.Wrap(err, "migrate ai workflow tables")
		}
	}

	if cfg.DBPath != "" && cfg.DBPath != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(cfg.DBPath), 0o755); err != nil {
			return nil, errors.Wrap(err, "create ai runtime db dir")
		}
	}

	model, modelName, err := buildChatModel(ctx, cfg.LLM)
	if err != nil {
		return nil, errors.Wrap(err, "build chat model")
	}

	var ctrlStore control.Store
	if fileStore, err := control.OpenFile(cfg.DBPath + ".control.json"); err == nil {
		ctrlStore = fileStore
	} else {
		ctrlStore = control.NewMemStore()
	}
	ctrl, err := control.New(ctrlStore)
	if err != nil {
		return nil, errors.Wrap(err, "init control controller")
	}

	hub := sse.NewHub()
	eng := &Engine{
		db:          deps.DB,
		svc:         deps.Service,
		auditLedger: deps.AuditLedger,
		cfg:         cfg,
		model:       model,
		modelName:   modelName,
		clock:       timex.SystemClock{},
		control:     ctrl,
		policyGate:  policy.NewGate(policy.DefaultPolicy(), nil),
		commitGuard: commitgate.NewGuard(contract.IsTerminalStatus),
		traces:      trace.NewCollector(),
		sseHub:      hub,
		sessions:    make(map[string]*runtime.Session),
	}
	eng.sseResp = hertzsse.NewResponder(hub, eng.replaySSEEvents)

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
		Model: agentModel,
		Tools: tools,
		System: "你是虹桥计划（Rainbow Bridge）配置运维助手。只根据工具返回的真实配置数据作答，敏感项必须提醒人工确认，不得编造环境或版本号。",
		Budget: roundguard.Budget{
			MaxRounds:    6,
			MaxToolCalls: 12,
		},
		Observer:     redactingSink,
		ApprovalGate: approvalGate,
		Controller:   ctrl,
	}
	// Build durable Workflow Engines backed by Rainbow Bridge's own GORM DB checkpoint.StoreCAS
	// (works across SQLite/MySQL/Postgres and survives process restarts without driver conflicts).
	obsSink := observe.RedactSink(func(ev eventbus.Event) {
		eng.traces.Handle(ev)
		eng.publishKernelEvent(ev.SessionID, ev.Type, ev.Payload)
	}, logredact.Redact)
	eng.store = storage.NewMem()
	agentRT, err := runtime.NewEmbedded(rtCfg, runtime.WithStorage(eng.store), runtime.WithSideEffectTTL(cfg.ParseReviewTTL()))
	if err != nil {
		return nil, errors.Wrap(err, "init embedded agent runtime")
	}
	eng.agentRT = agentRT

	var wf *runtime.Workflow
	if deps.DB != nil {
		eng.checkpoints = newGormCheckpointStore(deps.DB)
		wf, err = runtime.NewWorkflow(runtime.WorkflowConfig{
			Backend:  runtime.WorkflowMemory(),
			Observer: obsSink,
		})
	} else {
		wf, err = runtime.NewWorkflow(runtime.WorkflowConfig{
			Backend:  runtime.WorkflowMemory(),
			Observer: obsSink,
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
	var reviewEng *workflow.Engine
	if deps.DB != nil {
		reviewEng, err = workflow.New(workflow.Config{
			Store:       newGormCheckpointStore(deps.DB),
			Bus:         wf.Bus(),
			MaxParallel: 2,
		}, reviewGraph)
	} else {
		wfApp, bindErr := wf.Bind(reviewGraph)
		if bindErr != nil {
			_ = wf.Close()
			_ = agentRT.Close()
			return nil, errors.Wrap(bindErr, "bind release_review workflow")
		}
		reviewEng = wfApp.Engine()
	}
	if err != nil {
		_ = wf.Close()
		_ = agentRT.Close()
		return nil, errors.Wrap(err, "init release_review workflow engine")
	}
	eng.reviewEngine = reviewEng

	diagnoseGraph, err := eng.buildDriftDiagnosisGraph()
	if err != nil {
		_ = wf.Close()
		_ = agentRT.Close()
		return nil, errors.Wrap(err, "build drift_diagnosis workflow graph")
	}
	var diagnoseEng *workflow.Engine
	if deps.DB != nil {
		diagnoseEng, err = workflow.New(workflow.Config{
			Store:       newGormCheckpointStore(deps.DB),
			Bus:         wf.Bus(),
			MaxParallel: 2,
		}, diagnoseGraph)
	} else {
		wfApp, bindErr := wf.Bind(diagnoseGraph)
		if bindErr != nil {
			_ = wf.Close()
			_ = agentRT.Close()
			return nil, errors.Wrap(bindErr, "bind drift_diagnosis workflow")
		}
		diagnoseEng = wfApp.Engine()
	}
	if err != nil {
		_ = wf.Close()
		_ = agentRT.Close()
		return nil, errors.Wrap(err, "init drift_diagnosis workflow engine")
	}
	eng.diagnoseEngine = diagnoseEng

	return eng, nil
}

// Close releases all runtime resources and waits for background event writes to finish.
func (e *Engine) Close(ctx context.Context) error {
	if e == nil {
		return nil
	}
	if e.sseHub != nil {
		_ = e.sseHub.Close(ctx)
	}
	var firstErr error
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
	return StatusInfo{
		Enabled:         true,
		LLMConfigured:   e.model != nil,
		Model:           e.modelName,
		WorkflowBackend: e.wf.Report(),
		AgentBackend:    "goagent-runtime/standalone(sqlite-wal)",
		QueueWorkers:    e.cfg.QueueWorkers,
		AllowDraftApply: e.cfg.AllowDraftApply,
		Workflows:       []string{"release_review", "drift_diagnosis"},
		Tools:           toolNames,
		KernelVersion:   "goagent-kernel+v0.101.0",
		ActiveRuns:      int(active),
	}
}

func (e *Engine) publishKernelEvent(runID, eventType string, payload map[string]any) {
	if e == nil || e.sseHub == nil {
		return
	}
	cleanPayload := logredact.RedactValue(payload)
	encoded, _ := json.Marshal(map[string]any{
		"run_id":   runID,
		"type":     eventType,
		"payload":  cleanPayload,
		"at":       e.clock.Now().UTC().Format(time.RFC3339Nano),
	})

	e.sseMu.Lock()
	e.sseNextID++
	seq := e.sseNextID
	sseEv := sse.Event{
		ID:   seq,
		Type: eventType,
		Data: string(encoded),
	}
	e.sseReplay = append(e.sseReplay, sseEv)
	if len(e.sseReplay) > 256 {
		e.sseReplay = e.sseReplay[len(e.sseReplay)-256:]
	}
	e.sseMu.Unlock()

	if e.db != nil {
		row := WorkflowEventRow{
			RunID:     runID,
			EventType: eventType,
			Payload:   string(encoded),
			CreatedAt: e.clock.Now().UTC(),
		}
		// Persist asynchronously via oekit/concurrency/async so SSE hot path never blocks.
		e.bgWG.Add(1)
		async.GoSafe(func() {
			defer e.bgWG.Done()
			_ = e.db.Create(&row).Error
		})
	}
	e.sseHub.Emit(sseEv)
}

func (e *Engine) replaySSEEvents(after uint64) []sse.Event {
	e.sseMu.Lock()
	defer e.sseMu.Unlock()
	if len(e.sseReplay) == 0 {
		return nil
	}
	out := make([]sse.Event, 0)
	for _, ev := range e.sseReplay {
		if ev.ID > after {
			out = append(out, ev)
		}
	}
	return out
}

func newRunID(prefix string) string {
	buf := make([]byte, 6)
	_, _ = rand.Read(buf)
	return fmt.Sprintf("%s-%d-%s", prefix, time.Now().UTC().Unix(), hex.EncodeToString(buf))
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
		} else if errors.Is(loadErr, checkpoint.ErrNotFound) {
			return nil, errors.NewNotFoundError("workflow run not found")
		}
	}
	if plan, planErr := e.reviewEngine.Plan(ctx, runID); planErr == nil {
		planVal = plan
	}
	sessionTrace, hasTrace := e.traces.Session(runID)
	usage := e.traces.UsageSummary(runID)

	out := map[string]any{
		"run_id":         runID,
		"meta":           meta,
		"snapshot":       snapMap,
		"plan":           planVal,
		"usage":          usage,
		"has_trace":      hasTrace,
		"outputs":        decodeResultOutputs(meta.ResultJSON),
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
