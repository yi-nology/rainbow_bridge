package auth

import (
	"context"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/yi-nology/rainbow_bridge/biz/dal/model"
	"github.com/yi-nology/rainbow_bridge/biz/service"
	"github.com/yi-nology/rainbow_bridge/pkg/database"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestAuthLoginEmitsRateLimitHeaders(t *testing.T) {
	t.Setenv(service.AdminInitialPasswordEnv, "rate header test password")
	t.Setenv(service.AdminUsernameEnv, "admin")
	t.Chdir(t.TempDir())

	conn, err := gorm.Open(database.OpenSQLiteDialector(filepath.Join(t.TempDir(), "auth-rl.db")),
		&gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := conn.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := conn.AutoMigrate(&model.AuthUser{}, &model.AuthSession{}); err != nil {
		t.Fatal(err)
	}
	svc := service.NewService(conn, nil, "", nil)
	t.Cleanup(svc.CloseDistributedControl)
	svc.SetAuthSettings(service.AuthSettings{
		CookieName:      "rb_test_cookie",
		CookieSecure:    false,
		IdleTimeout:     5 * 60e9,
		AbsoluteTimeout: 10 * 60e9,
		TrustedOrigins:  []string{"http://127.0.0.1:8080"},
	})
	if err := svc.EnsureAuthBootstrap(context.Background()); err != nil {
		t.Fatal(err)
	}
	prev := svc
	SetService(svc)
	t.Cleanup(func() { SetService(prev) })

	engine := server.New()
	engine.POST("/api/v1/auth/login", Login)

	// 1. Failed attempt returns 401 with X-RateLimit-Limit=5 and X-RateLimit-Remaining=4.
	badPayload := `{"username":"admin","password":"wrong-password-value"}`
	resp401 := ut.PerformRequest(engine.Engine, http.MethodPost, "/api/v1/auth/login", &ut.Body{
		Body: strings.NewReader(badPayload),
		Len:  len(badPayload),
	}, ut.Header{Key: "Content-Type", Value: "application/json"}, ut.Header{Key: "Origin", Value: "http://127.0.0.1:8080"})
	if resp401.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d body=%s", resp401.Code, resp401.Body.String())
	}
	if got := string(resp401.Header().Peek("X-RateLimit-Limit")); got != "5" {
		t.Fatalf("401 X-RateLimit-Limit = %q, want 5", got)
	}
	if got := string(resp401.Header().Peek("X-RateLimit-Remaining")); got != "4" {
		t.Fatalf("401 X-RateLimit-Remaining = %q, want 4", got)
	}
	if resetVal, _ := strconv.Atoi(string(resp401.Header().Peek("X-RateLimit-Reset"))); resetVal < 1 {
		t.Fatalf("401 X-RateLimit-Reset = %q, want >=1", resp401.Header().Peek("X-RateLimit-Reset"))
	}

	// 2. Valid login returns 200 + X-RateLimit-*.
	okPayload := `{"username":"admin","password":"rate header test password"}`
	resp200 := ut.PerformRequest(engine.Engine, http.MethodPost, "/api/v1/auth/login", &ut.Body{
		Body: strings.NewReader(okPayload),
		Len:  len(okPayload),
	}, ut.Header{Key: "Content-Type", Value: "application/json"}, ut.Header{Key: "Origin", Value: "http://127.0.0.1:8080"})
	if resp200.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", resp200.Code, resp200.Body.String())
	}
	if got := string(resp200.Header().Peek("X-RateLimit-Limit")); got != "5" {
		t.Fatalf("200 X-RateLimit-Limit = %q, want 5", got)
	}
	if got := string(resp200.Header().Peek("X-RateLimit-Remaining")); got != "3" {
		t.Fatalf("200 X-RateLimit-Remaining = %q, want 3", got)
	}
}
