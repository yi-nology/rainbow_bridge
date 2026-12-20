package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/oagentkit/guardx/logredact"
	"github.com/oagentkit/queue/sqlqueue"
	"github.com/oekit/pkg/errors"
	"github.com/yi-nology/goagent-kernel/contract"
	"github.com/yi-nology/goagent-runtime/workflow"
	"github.com/yi-nology/rainbow_bridge/biz/audit"
	"github.com/yi-nology/rainbow_bridge/biz/observability"
	"gorm.io/gorm"
)

const workflowQueueTable = "ai_workflow_task_queue"

// AIWorkflowQueueItem stores durable payload and outcome metadata for each task
// dispatched through oagentkit/queue/sqlqueue + worker.Pool.
type AIWorkflowQueueItem struct {
	TaskID       string     `gorm:"primaryKey;size:64" json:"task_id"`
	RunID        string     `gorm:"size:64;not null;index" json:"run_id"`
	WorkflowType string     `gorm:"size:64;not null" json:"workflow_type"`
	Actor        string     `gorm:"size:128;not null" json:"actor"`
	Scope        string     `gorm:"size:255" json:"scope"`
	PayloadJSON  string     `gorm:"type:text;not null" json:"payload_json"`
	ResultStatus string     `gorm:"size:32;index" json:"result_status"`
	ResultError  string     `gorm:"type:text" json:"result_error,omitempty"`
	EnqueuedAt   time.Time  `gorm:"index" json:"enqueued_at"`
	CompletedAt  *time.Time `json:"completed_at,omitempty"`
	UpdatedAt    time.Time  `json:"updated_at"`
}

func (AIWorkflowQueueItem) TableName() string {
	return "ai_workflow_queue_item"
}

// AsyncWorkflowRequest enqueues a release_review or drift_diagnosis workflow for
// durable asynchronous execution by any replica's sqlqueue worker pool.
type AsyncWorkflowRequest struct {
	WorkflowType       string        `json:"workflow_type"`
	EnvironmentKey     string        `json:"environment_key"`
	PipelineKey        string        `json:"pipeline_key"`
	BaseEnvironmentKey string        `json:"base_environment_key,omitempty"`
	BasePipelineKey    string        `json:"base_pipeline_key,omitempty"`
	BaseVersion        string        `json:"base_version,omitempty"`
	TargetVersion      string        `json:"target_version,omitempty"`
	ApplyOnApprove     bool          `json:"apply_on_approve,omitempty"`
	Patches            []ConfigPatch `json:"patches,omitempty"`
}

// AsyncWorkflowResponse is returned immediately after durable enqueue.
type AsyncWorkflowResponse struct {
	TaskID       string `json:"task_id"`
	RunID        string `json:"run_id"`
	WorkflowType string `json:"workflow_type"`
	Status       string `json:"status"`
	ReplicaID    string `json:"replica_id"`
}

func sqlDialectForGorm(db *gorm.DB) sqlqueue.Dialect {
	if db == nil || db.Dialector == nil {
		return sqlqueue.SQLite
	}
	switch strings.ToLower(db.Dialector.Name()) {
	case "postgres", "postgresql":
		return sqlqueue.Postgres
	case "mysql":
		return sqlqueue.MySQL
	default:
		return sqlqueue.SQLite
	}
}

func newTaskID() string {
	return newRunID("task")
}

// EnqueueWorkflow durably persists an async workflow task into sqlqueue so any healthy
// replica worker pool can claim and execute it with heartbeat + stale-lease recovery.
func (e *Engine) EnqueueWorkflow(ctx context.Context, actor string, req AsyncWorkflowRequest) (*AsyncWorkflowResponse, error) {
	if e.queueStore == nil {
		return nil, errors.NewBizErrorWithStatus(50302, 503, "durable workflow queue is unavailable")
	}
	wfType := strings.TrimSpace(req.WorkflowType)
	if wfType == "" {
		wfType = "release_review"
	}
	if wfType != "release_review" && wfType != "drift_diagnosis" {
		return nil, errors.NewBadRequestError("workflow_type must be release_review or drift_diagnosis")
	}
	envKey := strings.TrimSpace(req.EnvironmentKey)
	pipeKey := strings.TrimSpace(req.PipelineKey)
	if envKey == "" || pipeKey == "" {
		return nil, errors.NewBadRequestError("environment_key and pipeline_key are required")
	}
	actor = strings.TrimSpace(actor)
	if actor == "" {
		actor = "admin"
	}

	prefix := "rev"
	if wfType == "drift_diagnosis" {
		prefix = "diag"
	}
	runID := newRunID(prefix)
	taskID := newTaskID()
	now := e.clock.Now().UTC()

	meta := &WorkflowRunMeta{
		RunID:          runID,
		WorkflowType:   wfType,
		EnvironmentKey: envKey,
		PipelineKey:    pipeKey,
		Scope:          envKey + "/" + pipeKey,
		Actor:          actor,
		ReplicaID:      e.replicaID,
		Status:         "queued",
		RequestJSON:    string(logredact.RedactJSON(mustMarshal(req))),
		CreatedAt:      now,
		UpdatedAt:      now,
	}

	item := &AIWorkflowQueueItem{
		TaskID:       taskID,
		RunID:        runID,
		WorkflowType: wfType,
		Actor:        actor,
		Scope:        meta.Scope,
		PayloadJSON:  string(mustMarshal(req)),
		ResultStatus: "queued",
		EnqueuedAt:   now,
		UpdatedAt:    now,
	}

	if e.db != nil {
		if err := runWithSQLRetry(ctx, func() error {
			return e.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
				if err := tx.Create(meta).Error; err != nil {
					return err
				}
				return tx.Create(item).Error
			})
		}); err != nil {
			return nil, errors.Wrap(err, "persist async workflow item")
		}
	}

	if err := runWithSQLRetry(ctx, func() error {
		return e.queueStore.Enqueue(ctx, taskID)
	}); err != nil {
		return nil, errors.Wrap(err, "enqueue workflow task into sqlqueue", "task_id", taskID)
	}

	observability.Default().AsyncQueueEnqueued.Inc()
	e.publishKernelEvent(runID, "workflow.queued", map[string]any{
		"task_id":       taskID,
		"workflow_type": wfType,
		"scope":         meta.Scope,
		"replica_id":    e.replicaID,
	})
	e.recordAudit(ctx, audit.EntryInput{
		Actor:        actor,
		Action:       "ai.workflow.enqueue",
		ResourceType: "workflow",
		ResourceID:   runID,
		Scope:        meta.Scope,
		Summary:      fmt.Sprintf("异步入队工作流 %s (task=%s, type=%s)", runID, taskID, wfType),
		Detail:       map[string]any{"task_id": taskID, "run_id": runID, "workflow_type": wfType},
	})

	return &AsyncWorkflowResponse{
		TaskID:       taskID,
		RunID:        runID,
		WorkflowType: wfType,
		Status:       "queued",
		ReplicaID:    e.replicaID,
	}, nil
}

func (e *Engine) completeQueueTask(ctx context.Context, taskID, resultStatus, resultErr string) {
	if e.db == nil {
		return
	}
	now := e.clock.Now().UTC()
	_ = e.db.WithContext(context.WithoutCancel(ctx)).
		Model(&AIWorkflowQueueItem{}).
		Where("task_id = ?", taskID).
		Updates(map[string]any{
			"result_status": resultStatus,
			"result_error":  resultErr,
			"completed_at":  &now,
			"updated_at":    now,
		}).Error
	// Remove completed row from sqlqueue table (business terminal state lives in
	// ai_workflow_queue_item and ai_workflow_run so stale heartbeat recovery never reclaims it).
	_ = runWithSQLRetry(context.WithoutCancel(ctx), func() error {
		return e.db.WithContext(context.WithoutCancel(ctx)).
			Exec("DELETE FROM "+workflowQueueTable+" WHERE task_id = ?", taskID).Error
	})
}

// executeQueuedWorkflow is the oagentkit/queue/worker.Pool Run callback.
func (e *Engine) executeQueuedWorkflow(ctx context.Context, taskID string) error {
	if e.db == nil {
		return nil
	}
	var item AIWorkflowQueueItem
	if err := e.db.WithContext(ctx).Where("task_id = ?", taskID).First(&item).Error; err != nil {
		return errors.Wrap(err, "load queued workflow payload", "task_id", taskID)
	}

	var req AsyncWorkflowRequest
	if err := json.Unmarshal([]byte(item.PayloadJSON), &req); err != nil {
		e.completeQueueTask(ctx, taskID, contract.StatusFailed, err.Error())
		return errors.Wrap(err, "decode queued workflow payload", "task_id", taskID)
	}

	// Load existing WorkflowRunMeta seeded during EnqueueWorkflow.
	var meta WorkflowRunMeta
	_ = e.db.WithContext(ctx).Where("run_id = ?", item.RunID).First(&meta).Error
	meta.RunID = item.RunID
	meta.WorkflowType = item.WorkflowType
	meta.ReplicaID = e.replicaID
	if meta.CreatedAt.IsZero() {
		meta.CreatedAt = item.EnqueuedAt
	}

	var (
		res *workflow.Result
		err error
	)
	switch item.WorkflowType {
	case "drift_diagnosis":
		in := workflow.Values{
			"run_id":               workflow.String(item.RunID),
			"actor":                workflow.String(item.Actor),
			"environment_key":      workflow.String(req.EnvironmentKey),
			"pipeline_key":         workflow.String(req.PipelineKey),
			"base_environment_key": workflow.String(req.BaseEnvironmentKey),
			"base_pipeline_key":    workflow.String(req.BasePipelineKey),
			"target_version":       workflow.String(req.TargetVersion),
		}
		res, err = e.diagnoseApp.Run(ctx, item.RunID, in)
	case "release_review":
		patchesRaw := ""
		if len(req.Patches) > 0 {
			if b, mErr := json.Marshal(req.Patches); mErr == nil {
				patchesRaw = string(b)
			}
		}
		in := workflow.Values{
			"run_id":           workflow.String(item.RunID),
			"actor":            workflow.String(item.Actor),
			"environment_key":  workflow.String(req.EnvironmentKey),
			"pipeline_key":     workflow.String(req.PipelineKey),
			"base_version":     workflow.String(req.BaseVersion),
			"target_version":   workflow.String(req.TargetVersion),
			"apply_on_approve": workflow.Bool(req.ApplyOnApprove),
			"patches_json":     workflow.String(patchesRaw),
		}
		res, err = e.reviewApp.Run(ctx, item.RunID, in)
	default:
		e.completeQueueTask(ctx, taskID, contract.StatusFailed, "unknown workflow type")
		return nil
	}

	if err != nil {
		// If another replica currently holds BoardRunGate ownership for this run,
		// let stale recovery retry later without corrupting run metadata.
		if errors.Is(err, workflow.ErrRunTaken) {
			return errors.Wrap(err, "queued workflow owned by another replica", "run_id", item.RunID)
		}
		meta.Status = contract.StatusFailed
		meta.Summary = logredact.Redact(err.Error())
		e.upsertRunMeta(ctx, &meta)
		e.completeQueueTask(ctx, taskID, contract.StatusFailed, meta.Summary)
		e.recordAudit(ctx, audit.EntryInput{
			Actor:        item.Actor,
			Action:       "ai.workflow.failed",
			ResourceType: "workflow",
			ResourceID:   item.RunID,
			Scope:        meta.Scope,
			Summary:      meta.Summary,
		})
		return nil
	}

	formatted := e.syncAndFormatResult(ctx, &meta, res)
	e.completeQueueTask(ctx, taskID, formatted.Status, "")
	return nil
}

func (e *Engine) countQueueByStatus(ctx context.Context, status string) int64 {
	if e.db == nil {
		return 0
	}
	var n int64
	_ = e.db.WithContext(ctx).Table(workflowQueueTable).Where("status = ?", status).Count(&n).Error
	return n
}
