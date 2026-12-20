package middleware

import (
	"context"
	"net/http"
	"testing"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
	"github.com/yi-nology/rainbow_bridge/pkg/common"
)

func TestAuthMiddlewareIgnoresSpoofedXUserIDHeader(t *testing.T) {
	h := server.New()
	h.Use(Auth())
	h.GET("/check", func(ctx context.Context, c *app.RequestContext) {
		_, hasUser := common.GetUserID(ctx)
		if hasUser {
			c.String(consts.StatusOK, "SPOOFED")
			return
		}
		c.String(consts.StatusOK, "ANONYMOUS")
	})

	w := ut.PerformRequest(h.Engine, http.MethodGet, "/check", &ut.Body{}, ut.Header{Key: "X-User-Id", Value: "1"})
	resp := w.Result()
	if resp.StatusCode() != consts.StatusOK {
		t.Fatalf("unexpected status %d", resp.StatusCode())
	}
	if got := string(resp.Body()); got != "ANONYMOUS" {
		t.Fatalf("expected X-User-Id header to be ignored, got %q", got)
	}
}

func TestRecoveryMiddlewareDoesNotLeakPanicDetails(t *testing.T) {
	h := server.New()
	h.Use(Recovery())
	h.GET("/panic", func(_ context.Context, _ *app.RequestContext) {
		panic("secret-internal-db-password-leak")
	})

	w := ut.PerformRequest(h.Engine, http.MethodGet, "/panic", &ut.Body{})
	resp := w.Result()
	if resp.StatusCode() != consts.StatusInternalServerError {
		t.Fatalf("expected 500 on panic, got %d", resp.StatusCode())
	}
	if got := string(resp.Body()); got == "" || containsSubstring(got, "secret-internal-db-password-leak") {
		t.Fatalf("panic response leaked internal panic text: %s", got)
	}
}

func containsSubstring(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
