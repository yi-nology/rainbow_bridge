package ai

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
	"github.com/oekit/pkg/errors"
	"github.com/yi-nology/goagent-runtime/control"
	"github.com/yi-nology/goagent-runtime/workflow"
	"github.com/yi-nology/rainbow_bridge/biz/ai"
	"github.com/yi-nology/rainbow_bridge/biz/audit"
	"github.com/yi-nology/rainbow_bridge/biz/handler"
	"github.com/yi-nology/rainbow_bridge/biz/service"
	appconfig "github.com/yi-nology/rainbow_bridge/pkg/config"
)

var (
	aiEngine    *ai.Engine
	appService  *service.Service
	appCfg      *appconfig.Config
	appBasePath string
)

// Init wires the AI engine, service, and config for HTTP handlers.
func Init(eng *ai.Engine, svc *service.Service, cfg *appconfig.Config, basePath string) {
	aiEngine = eng
	appService = svc
	appCfg = cfg
	appBasePath = basePath
}

// Register mounts the AI workflow/agent/SSE endpoints and tamper-evident audit endpoints.
// All endpoints live under /api/v1/ so AdminSession middleware enforces session + CSRF automatically.
func Register(r *server.Hertz) {
	r.GET("/api/v1/ai/status", StatusHandler)
	r.POST("/api/v1/ai/workflows/review", StartReviewWorkflowHandler)
	r.POST("/api/v1/ai/workflows/diagnose", StartDiagnoseWorkflowHandler)
	r.POST("/api/v1/ai/workflows/async", StartAsyncWorkflowHandler)
	r.GET("/api/v1/ai/workflows", ListWorkflowsHandler)
	r.GET("/api/v1/ai/workflows/:run_id", GetWorkflowHandler)
	r.POST("/api/v1/ai/workflows/:run_id/approve", ApproveWorkflowHandler)
	r.POST("/api/v1/ai/workflows/:run_id/rerun", RerunWorkflowHandler)
	r.POST("/api/v1/ai/workflows/:run_id/cancel", CancelWorkflowHandler)
	r.POST("/api/v1/ai/sessions", RunAgentSessionHandler)
	r.GET("/api/v1/ai/sessions/:session_id", GetAgentSessionHandler)
	r.POST("/api/v1/ai/sessions/:session_id/control", ControlAgentSessionHandler)
	r.GET("/api/v1/ai/events", SSEEventsHandler)

	r.GET("/api/v1/audit/list", ListAuditHandler)
	r.GET("/api/v1/audit/verify", VerifyAuditHandler)
	r.GET("/api/v1/audit/health", AuditHealthHandler)
}

func writeOK(c *app.RequestContext, status int, data any) {
	c.Header("Cache-Control", "no-store")
	c.JSON(status, map[string]any{
		"code": status,
		"msg":  "OK",
		"data": data,
	})
}

func writeErr(c *app.RequestContext, err error) {
	c.Header("Cache-Control", "no-store")
	if errors.Is(err, workflow.ErrRunTaken) {
		msg := err.Error()
		c.JSON(http.StatusConflict, map[string]any{
			"code":       http.StatusConflict,
			"msg":        msg,
			"error":      msg,
			"error_type": "RUN_TAKEN",
		})
		return
	}
	status := consts.StatusInternalServerError
	errType := "INTERNAL_ERROR"
	msg := "internal server error"

	if be, ok := errors.AsBizError(err); ok {
		if be.HTTPCode > 0 {
			status = be.HTTPCode
		}
		msg = be.Message
		switch status {
		case http.StatusBadRequest:
			errType = "INVALID_REQUEST"
		case http.StatusNotFound:
			errType = "NOT_FOUND"
		case http.StatusConflict:
			errType = "CONFLICT"
		case http.StatusServiceUnavailable:
			errType = "AI_UNAVAILABLE"
		default:
			errType = "AI_ERROR"
		}
	} else {
		msg = err.Error()
	}
	c.JSON(status, map[string]any{
		"code":       status,
		"msg":        msg,
		"error":      msg,
		"error_type": errType,
	})
}

func actorFromCtx(ctx context.Context) string {
	if identity, ok := service.AdminIdentityFrom(ctx); ok && strings.TrimSpace(identity.Username) != "" {
		return identity.Username
	}
	return "anonymous-admin"
}

func requireEngine() (*ai.Engine, error) {
	if aiEngine == nil {
		return nil, errors.NewBizErrorWithStatus(50301, http.StatusServiceUnavailable, "AI orchestration engine is not enabled")
	}
	return aiEngine, nil
}

// GET /api/v1/ai/status
func StatusHandler(ctx context.Context, c *app.RequestContext) {
	if aiEngine == nil {
		writeOK(c, consts.StatusOK, ai.StatusInfo{Enabled: false})
		return
	}
	writeOK(c, consts.StatusOK, aiEngine.Status())
}

// POST /api/v1/ai/workflows/review
func StartReviewWorkflowHandler(ctx context.Context, c *app.RequestContext) {
	eng, err := requireEngine()
	if err != nil {
		writeErr(c, err)
		return
	}
	var req ai.ReleaseReviewRequest
	if err := handler.DecodeJSONStrict(c, &req, 2<<20); err != nil {
		writeErr(c, errors.NewBizErrorWithStatus(40001, http.StatusBadRequest, err.Error()))
		return
	}
	res, err := eng.StartReleaseReview(handler.EnrichContext(ctx, c), actorFromCtx(ctx), req)
	if err != nil {
		writeErr(c, err)
		return
	}
	writeOK(c, consts.StatusOK, res)
}

// POST /api/v1/ai/workflows/diagnose
func StartDiagnoseWorkflowHandler(ctx context.Context, c *app.RequestContext) {
	eng, err := requireEngine()
	if err != nil {
		writeErr(c, err)
		return
	}
	var req ai.DriftDiagnosisRequest
	if err := handler.DecodeJSONStrict(c, &req, 1<<20); err != nil {
		writeErr(c, errors.NewBizErrorWithStatus(40001, http.StatusBadRequest, err.Error()))
		return
	}
	res, err := eng.StartDriftDiagnosis(handler.EnrichContext(ctx, c), actorFromCtx(ctx), req)
	if err != nil {
		writeErr(c, err)
		return
	}
	writeOK(c, consts.StatusOK, res)
}

// POST /api/v1/ai/workflows/async
func StartAsyncWorkflowHandler(ctx context.Context, c *app.RequestContext) {
	eng, err := requireEngine()
	if err != nil {
		writeErr(c, err)
		return
	}
	var req ai.AsyncWorkflowRequest
	if err := handler.DecodeJSONStrict(c, &req, 2<<20); err != nil {
		writeErr(c, errors.NewBizErrorWithStatus(40001, http.StatusBadRequest, err.Error()))
		return
	}
	res, err := eng.EnqueueWorkflow(handler.EnrichContext(ctx, c), actorFromCtx(ctx), req)
	if err != nil {
		writeErr(c, err)
		return
	}
	writeOK(c, consts.StatusAccepted, res)
}

// GET /api/v1/ai/workflows
func ListWorkflowsHandler(ctx context.Context, c *app.RequestContext) {
	eng, err := requireEngine()
	if err != nil {
		writeErr(c, err)
		return
	}
	limit, _ := strconv.Atoi(strings.TrimSpace(c.Query("limit")))
	runs, err := eng.ListWorkflowRuns(handler.EnrichContext(ctx, c), limit)
	if err != nil {
		writeErr(c, err)
		return
	}
	writeOK(c, consts.StatusOK, map[string]any{"items": runs})
}

// GET /api/v1/ai/workflows/:run_id
func GetWorkflowHandler(ctx context.Context, c *app.RequestContext) {
	eng, err := requireEngine()
	if err != nil {
		writeErr(c, err)
		return
	}
	runID := strings.TrimSpace(c.Param("run_id"))
	detail, err := eng.GetWorkflowRun(handler.EnrichContext(ctx, c), runID)
	if err != nil {
		writeErr(c, err)
		return
	}
	writeOK(c, consts.StatusOK, detail)
}

// POST /api/v1/ai/workflows/:run_id/approve
func ApproveWorkflowHandler(ctx context.Context, c *app.RequestContext) {
	eng, err := requireEngine()
	if err != nil {
		writeErr(c, err)
		return
	}
	runID := strings.TrimSpace(c.Param("run_id"))
	var req struct {
		Token    string `json:"token"`
		Approved bool   `json:"approved"`
		Note     string `json:"note"`
	}
	if err := handler.DecodeJSONStrict(c, &req, 256<<10); err != nil {
		writeErr(c, errors.NewBizErrorWithStatus(40001, http.StatusBadRequest, err.Error()))
		return
	}
	res, err := eng.ApproveWorkflow(handler.EnrichContext(ctx, c), actorFromCtx(ctx), runID, req.Token, req.Approved, req.Note)
	if err != nil {
		writeErr(c, err)
		return
	}
	writeOK(c, consts.StatusOK, res)
}

// POST /api/v1/ai/workflows/:run_id/rerun
func RerunWorkflowHandler(ctx context.Context, c *app.RequestContext) {
	eng, err := requireEngine()
	if err != nil {
		writeErr(c, err)
		return
	}
	runID := strings.TrimSpace(c.Param("run_id"))
	var req ai.RerunWorkflowRequest
	_ = handler.DecodeJSONStrict(c, &req, 64<<10)
	res, err := eng.RerunWorkflow(handler.EnrichContext(ctx, c), actorFromCtx(ctx), runID, req)
	if err != nil {
		writeErr(c, err)
		return
	}
	writeOK(c, consts.StatusOK, res)
}

// POST /api/v1/ai/workflows/:run_id/cancel
func CancelWorkflowHandler(ctx context.Context, c *app.RequestContext) {
	eng, err := requireEngine()
	if err != nil {
		writeErr(c, err)
		return
	}
	runID := strings.TrimSpace(c.Param("run_id"))
	var req struct {
		Reason string `json:"reason"`
	}
	_ = handler.DecodeJSONStrict(c, &req, 64<<10)
	dec, err := eng.CancelWorkflow(handler.EnrichContext(ctx, c), actorFromCtx(ctx), runID, req.Reason)
	if err != nil {
		writeErr(c, err)
		return
	}
	writeOK(c, consts.StatusOK, dec)
}

// POST /api/v1/ai/sessions
func RunAgentSessionHandler(ctx context.Context, c *app.RequestContext) {
	eng, err := requireEngine()
	if err != nil {
		writeErr(c, err)
		return
	}
	var req struct {
		SessionID string `json:"session_id"`
		Message   string `json:"message"`
	}
	if err := handler.DecodeJSONStrict(c, &req, 256<<10); err != nil {
		writeErr(c, errors.NewBizErrorWithStatus(40001, http.StatusBadRequest, err.Error()))
		return
	}
	res, err := eng.RunAgentSession(handler.EnrichContext(ctx, c), actorFromCtx(ctx), req.SessionID, req.Message)
	if err != nil {
		writeErr(c, err)
		return
	}
	writeOK(c, consts.StatusOK, res)
}

// GET /api/v1/ai/sessions/:session_id
func GetAgentSessionHandler(ctx context.Context, c *app.RequestContext) {
	eng, err := requireEngine()
	if err != nil {
		writeErr(c, err)
		return
	}
	sessionID := strings.TrimSpace(c.Param("session_id"))
	detail, err := eng.GetAgentSession(handler.EnrichContext(ctx, c), sessionID)
	if err != nil {
		writeErr(c, err)
		return
	}
	writeOK(c, consts.StatusOK, detail)
}

// POST /api/v1/ai/sessions/:session_id/control
func ControlAgentSessionHandler(ctx context.Context, c *app.RequestContext) {
	eng, err := requireEngine()
	if err != nil {
		writeErr(c, err)
		return
	}
	sessionID := strings.TrimSpace(c.Param("session_id"))
	var req control.Request
	if err := handler.DecodeJSONStrict(c, &req, 256<<10); err != nil {
		writeErr(c, errors.NewBizErrorWithStatus(40001, http.StatusBadRequest, err.Error()))
		return
	}
	dec, err := eng.ControlAgentSession(handler.EnrichContext(ctx, c), actorFromCtx(ctx), sessionID, req)
	if err != nil {
		writeErr(c, err)
		return
	}
	writeOK(c, consts.StatusOK, dec)
}

// GET /api/v1/ai/events
func SSEEventsHandler(ctx context.Context, c *app.RequestContext) {
	eng, err := requireEngine()
	if err != nil {
		writeErr(c, err)
		return
	}
	eng.SSEHandler().Serve(ctx, c)
}

// GET /api/v1/audit/list
func ListAuditHandler(ctx context.Context, c *app.RequestContext) {
	if appService == nil || appService.AuditLedger() == nil {
		writeOK(c, consts.StatusOK, map[string]any{"items": []any{}, "total": 0})
		return
	}
	limit, _ := strconv.Atoi(strings.TrimSpace(c.Query("limit")))
	offset, _ := strconv.Atoi(strings.TrimSpace(c.Query("offset")))
	afterSeq, _ := strconv.ParseInt(strings.TrimSpace(c.Query("after_seq")), 10, 64)
	items, total, err := appService.AuditLedger().List(handler.EnrichContext(ctx, c), audit.ListQuery{
		ResourceType: strings.TrimSpace(c.Query("resource_type")),
		Action:       strings.TrimSpace(c.Query("action")),
		Actor:        strings.TrimSpace(c.Query("actor")),
		Scope:        strings.TrimSpace(c.Query("scope")),
		AfterSeq:     afterSeq,
		Limit:        limit,
		Offset:       offset,
	})
	if err != nil {
		writeErr(c, err)
		return
	}
	var nextAfterSeq int64
	if afterSeq > 0 && len(items) > 0 {
		nextAfterSeq = items[len(items)-1].Seq
	}
	writeOK(c, consts.StatusOK, map[string]any{
		"items":          items,
		"total":          total,
		"next_after_seq": nextAfterSeq,
	})
}

// GET /api/v1/audit/verify
func VerifyAuditHandler(ctx context.Context, c *app.RequestContext) {
	if appService == nil || appService.AuditLedger() == nil {
		writeOK(c, consts.StatusOK, audit.VerifyReport{Valid: true})
		return
	}
	report, err := appService.AuditLedger().Verify(handler.EnrichContext(ctx, c))
	if err != nil {
		writeErr(c, err)
		return
	}
	writeOK(c, consts.StatusOK, report)
}

// GET /api/v1/audit/health
func AuditHealthHandler(ctx context.Context, c *app.RequestContext) {
	resp := map[string]any{
		"service":         "rainbow-bridge",
		"base_path":       appBasePath,
		"ai_enabled":      aiEngine != nil,
		"metrics_enabled": appCfg != nil && appCfg.Observability.Metrics.Enabled,
		"tracing_enabled": appCfg != nil && appCfg.Observability.Tracing.Enabled,
		"audit_chain":     audit.VerifyReport{Valid: true},
	}
	if aiEngine != nil {
		resp["ai"] = aiEngine.Status()
	}
	if appService != nil && appService.AuditLedger() != nil {
		if report, err := appService.AuditLedger().VerifyCached(handler.EnrichContext(ctx, c), 10*time.Second); err == nil {
			resp["audit_chain"] = report
		}
	}
	writeOK(c, consts.StatusOK, resp)
}
