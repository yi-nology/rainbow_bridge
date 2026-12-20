package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/yi-nology/rainbow_bridge/biz/ai"
	"github.com/yi-nology/rainbow_bridge/biz/audit"
	"github.com/yi-nology/rainbow_bridge/biz/dal/model"
	"github.com/yi-nology/rainbow_bridge/biz/middleware"
	"github.com/yi-nology/rainbow_bridge/biz/service"
	appconfig "github.com/yi-nology/rainbow_bridge/pkg/config"
	"github.com/yi-nology/rainbow_bridge/pkg/database"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestAIAndAuditHTTPHandlersEndToEnd(t *testing.T) {
	dir := t.TempDir()
	db, err := gorm.Open(database.OpenSQLiteDialector(filepath.Join(dir, "api.db")+"?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
		sqlDB.SetMaxIdleConns(1)
	}
	if err := db.AutoMigrate(
		&model.Config{}, &model.Asset{}, &model.Environment{}, &model.Pipeline{},
		&model.ConfigFreezeState{}, &model.ConfigFreezeEvent{}, &model.ConfigWriteGate{},
		&model.ConfigReleaseVersion{}, &model.ConfigReleaseAsset{}, &model.ConfigReleaseHead{}, &model.ConfigReleaseEvent{},
		&model.ReleaseStorageAttempt{}, &model.ScopeLifecycleEvent{}, &model.AuthUser{}, &model.AuthSession{},
		&model.AuditChainEntry{},
	); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	enabled := false
	cfg := &appconfig.Config{
		Server:  appconfig.ServerConfig{Address: "127.0.0.1:0"},
		Auth:    appconfig.AuthConfig{Enabled: &enabled},
		Storage: appconfig.StorageConfig{Type: "local"},
		AI: appconfig.AIConfig{
			Enabled:         true,
			DBPath:          filepath.Join(dir, "agent.db"),
			AllowDraftApply: true,
		},
	}
	svc := service.NewService(db, nil, "", cfg)
	ledger, err := audit.NewLedger(db)
	if err != nil {
		t.Fatalf("NewLedger: %v", err)
	}
	svc.SetAuditLedger(ledger)

	active := model.ActiveSlotActive
	env := model.Environment{EnvironmentID: "env-dev", ActiveSlot: &active, EnvironmentKey: "dev", EnvironmentName: "Dev"}
	if err := db.Create(&env).Error; err != nil {
		t.Fatalf("seed env: %v", err)
	}
	pipe := model.Pipeline{ScopeID: "scope-dev-web", EnvironmentID: env.EnvironmentID, EnvironmentKey: "dev", PipelineKey: "web", ActiveSlot: &active, PipelineName: "Web"}
	if err := db.Create(&pipe).Error; err != nil {
		t.Fatalf("seed pipe: %v", err)
	}
	if err := svc.EnsureFreezeBootstrap(context.Background()); err != nil {
		t.Fatalf("EnsureFreezeBootstrap: %v", err)
	}

	eng, err := ai.NewEngine(context.Background(), ai.EngineDependencies{
		DB:          db,
		Service:     svc,
		AuditLedger: ledger,
		Config:      cfg.AI,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close(context.Background()) }()

	Init(eng, svc, cfg, "")

	h := server.New()
	h.Use(middleware.AdminSession(svc, ""))
	Register(h)

	// 1. GET /api/v1/ai/status
	w := ut.PerformRequest(h.Engine, http.MethodGet, "/api/v1/ai/status", &ut.Body{})
	if w.Result().StatusCode() != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Result().StatusCode(), w.Result().Body())
	}

	// 2. POST /api/v1/ai/workflows/review
	body := `{"environment_key":"dev","pipeline_key":"web","apply_on_approve":true,"patches":[{"alias":"hero.title","type":"text","content":"Hello Spectrum"}]}`
	w = ut.PerformRequest(h.Engine, http.MethodPost, "/api/v1/ai/workflows/review", &ut.Body{Body: bytes.NewBufferString(body), Len: len(body)})
	if w.Result().StatusCode() != http.StatusOK {
		t.Fatalf("start review status=%d body=%s", w.Result().StatusCode(), w.Result().Body())
	}
	var reviewResp struct {
		Data ai.WorkflowRunResponse `json:"data"`
	}
	if err := json.Unmarshal(w.Result().Body(), &reviewResp); err != nil {
		t.Fatalf("decode review resp: %v", err)
	}
	if reviewResp.Data.RunID == "" || reviewResp.Data.PendingToken == "" {
		t.Fatalf("expected waiting_approval run with token, got %+v", reviewResp.Data)
	}

	// 3. POST /api/v1/ai/workflows/:run_id/approve
	approveBody, _ := json.Marshal(map[string]any{
		"token":    reviewResp.Data.PendingToken,
		"approved": true,
		"note":     "verified via e2e",
	})
	w = ut.PerformRequest(h.Engine, http.MethodPost, "/api/v1/ai/workflows/"+reviewResp.Data.RunID+"/approve", &ut.Body{Body: bytes.NewReader(approveBody), Len: len(approveBody)})
	if w.Result().StatusCode() != http.StatusOK {
		t.Fatalf("approve status=%d body=%s", w.Result().StatusCode(), w.Result().Body())
	}

	// 4. GET /api/v1/ai/workflows & GET /api/v1/audit/list & GET /api/v1/audit/verify
	for _, path := range []string{
		"/api/v1/ai/workflows",
		"/api/v1/ai/workflows/" + reviewResp.Data.RunID,
		"/api/v1/audit/list",
		"/api/v1/audit/verify",
		"/api/v1/audit/health",
	} {
		w = ut.PerformRequest(h.Engine, http.MethodGet, path, &ut.Body{})
		if w.Result().StatusCode() != http.StatusOK {
			t.Fatalf("GET %s failed: status=%d body=%s", path, w.Result().StatusCode(), w.Result().Body())
		}
	}
}
