package middleware

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/yi-nology/rainbow_bridge/pkg/common"
)

func TestRequestBodyLimitForPathTiers(t *testing.T) {
	cases := []struct {
		basePath string
		path     string
		want     int64
	}{
		{"", "/api/v1/auth/login", AuthRequestBodyLimit},
		{"/rainbow-bridge", "/rainbow-bridge/api/v1/auth/password", AuthRequestBodyLimit},
		{"", "/api/v1/config/create", DefaultAPIRequestBodyLimit},
		{"/rainbow-bridge", "/rainbow-bridge/api/v1/ai/workflows/review", DefaultAPIRequestBodyLimit},
		{"", "/api/v1/asset/upload", AssetUploadRequestBodyLimit},
		{"", "/api/v1/transfer/import", TransferRequestBodyLimit},
		{"", "/api/v1/backup/restore", 0},
		{"", "/api/v1/maintenance/import", 0},
		{"", "/healthz", 0},
	}
	for _, tc := range cases {
		if got := RequestBodyLimitForPath(tc.basePath, tc.path); got != tc.want {
			t.Errorf("RequestBodyLimitForPath(%q, %q) = %d, want %d", tc.basePath, tc.path, got, tc.want)
		}
	}
}

func TestRequestBodyLimitRejectsOversizedAuthAndAllowsValid(t *testing.T) {
	engine := server.New()
	engine.Use(RequestBodyLimit("/rainbow-bridge"))
	var hit bool
	engine.POST("/rainbow-bridge/api/v1/auth/login", func(_ context.Context, c *app.RequestContext) {
		hit = true
		c.JSON(http.StatusOK, map[string]string{"ok": "true"})
	})

	// Oversized auth body (>64 KiB) must be rejected with 413 PAYLOAD_TOO_LARGE.
	bigBody := strings.Repeat("a", int(AuthRequestBodyLimit)+16)
	resp := ut.PerformRequest(engine.Engine, http.MethodPost, "/rainbow-bridge/api/v1/auth/login", &ut.Body{
		Body: strings.NewReader(bigBody),
		Len:  len(bigBody),
	}, ut.Header{Key: "Content-Type", Value: "application/json"})
	if resp.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413 (body=%s)", resp.Code, resp.Body.String())
	}
	if !strings.Contains(resp.Body.String(), `"PAYLOAD_TOO_LARGE"`) {
		t.Fatalf("expected PAYLOAD_TOO_LARGE, got %s", resp.Body.String())
	}
	if got := string(resp.Header().Peek("Cache-Control")); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	if hit {
		t.Fatal("downstream handler should not run for oversized body")
	}

	// Small auth body passes through.
	okResp := ut.PerformRequest(engine.Engine, http.MethodPost, "/rainbow-bridge/api/v1/auth/login", &ut.Body{
		Body: strings.NewReader(`{"username":"admin"}`),
		Len:  20,
	}, ut.Header{Key: "Content-Type", Value: "application/json"})
	if okResp.Code != http.StatusOK || !hit {
		t.Fatalf("small body failed: status=%d hit=%v", okResp.Code, hit)
	}
}

func TestRequestCorrelationPropagatesAndSanitizes(t *testing.T) {
	engine := server.New()
	engine.Use(RequestCorrelation())
	var seenCtxID string
	engine.GET("/ping", func(ctx context.Context, c *app.RequestContext) {
		seenCtxID = common.GetRequestID(ctx)
		c.JSON(http.StatusOK, map[string]string{"id": seenCtxID})
	})

	// Valid client-supplied X-Request-Id is echoed and bound into context.
	resp := ut.PerformRequest(engine.Engine, http.MethodGet, "/ping", nil,
		ut.Header{Key: "X-Request-Id", Value: "trace-abc_123.45"})
	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d", resp.Code)
	}
	if got := string(resp.Header().Peek("X-Request-Id")); got != "trace-abc_123.45" || seenCtxID != "trace-abc_123.45" {
		t.Fatalf("valid X-Request-Id not propagated: header=%q ctx=%q", got, seenCtxID)
	}

	// Malformed X-Request-Id (spaces / control chars / overlong) is replaced by fresh UUID.
	badID := "bad id\r\nX-Injected: 1"
	resp2 := ut.PerformRequest(engine.Engine, http.MethodGet, "/ping", nil,
		ut.Header{Key: "X-Request-Id", Value: badID})
	if got := string(resp2.Header().Peek("X-Request-Id")); got == "" || got == badID || !validRequestIDPattern.MatchString(got) {
		t.Fatalf("expected sanitized generated ID, got %q", got)
	}
}
