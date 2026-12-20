package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/yi-nology/rainbow_bridge/biz/ai"
	"github.com/yi-nology/rainbow_bridge/biz/audit"
	"github.com/yi-nology/rainbow_bridge/biz/dal/model"
	"github.com/yi-nology/rainbow_bridge/biz/service"
	appconfig "github.com/yi-nology/rainbow_bridge/pkg/config"
	"github.com/yi-nology/rainbow_bridge/pkg/database"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestAsyncWorkflowHTTP202AndWorkerExecution(t *testing.T) {
	dir := t.TempDir()
	db, err := gorm.Open(database.OpenSQLiteDialector(filepath.Join(dir, "async_http.db")+"?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)"), &gorm.Config{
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
	_ = db.Create(&env)
	pipe := model.Pipeline{ScopeID: "scope-dev-web", EnvironmentID: env.EnvironmentID, EnvironmentKey: "dev", PipelineKey: "web", ActiveSlot: &active, PipelineName: "Web"}
	_ = db.Create(&pipe)
	_ = svc.EnsureFreezeBootstrap(context.Background())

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
	Register(h)

	body, _ := json.Marshal(map[string]any{
		"workflow_type":   "release_review",
		"environment_key": "dev",
		"pipeline_key":    "web",
	})
	w := ut.PerformRequest(h.Engine, http.MethodPost, "/api/v1/ai/workflows/async", &ut.Body{
		Body: bytes.NewReader(body),
		Len:  len(body),
	}, ut.Header{Key: "Content-Type", Value: "application/json"})
	if w.Code != http.StatusAccepted {
		t.Fatalf("expected HTTP 202 Accepted, got %d body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Data ai.AsyncWorkflowResponse `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || resp.Data.TaskID == "" || resp.Data.RunID == "" {
		t.Fatalf("unexpected async response: %s err=%v", w.Body.String(), err)
	}

	// Poll GET /api/v1/ai/workflows/:run_id until worker pool completes step 1-3 and pauses at waiting_approval.
	reachedWaiting := false
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		gw := ut.PerformRequest(h.Engine, http.MethodGet, "/api/v1/ai/workflows/"+resp.Data.RunID, nil)
		if gw.Code == http.StatusOK && bytes.Contains(gw.Body.Bytes(), []byte("waiting_approval")) {
			reachedWaiting = true
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if !reachedWaiting {
		t.Fatalf("async workflow %s did not reach waiting_approval via HTTP", resp.Data.RunID)
	}
}
