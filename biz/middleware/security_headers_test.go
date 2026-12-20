package middleware

import (
	"context"
	"net/http"
	"testing"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
)

func TestSecurityHeadersEnforcesDefensiveAndNoStoreHeaders(t *testing.T) {
	h := server.New()
	h.Use(SecurityHeaders("/rainbow-bridge"))
	okHandler := func(_ context.Context, c *app.RequestContext) {
		c.JSON(http.StatusOK, map[string]string{"status": "ok"})
	}
	h.GET("/rainbow-bridge/api/v1/auth/me", okHandler)
	h.GET("/rainbow-bridge/api/v1/audit/list", okHandler)
	h.GET("/rainbow-bridge/api/v1/ai/status", okHandler)
	h.GET("/rainbow-bridge/api/v1/config/list", okHandler)

	cases := []struct {
		path        string
		wantNoStore bool
	}{
		{"/rainbow-bridge/api/v1/auth/me", true},
		{"/rainbow-bridge/api/v1/audit/list", true},
		{"/rainbow-bridge/api/v1/ai/status", true},
		{"/rainbow-bridge/api/v1/config/list", false},
	}

	for _, tc := range cases {
		w := ut.PerformRequest(h.Engine, http.MethodGet, tc.path, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: expected 200, got %d", tc.path, w.Code)
		}
		hdr := w.Header()
		if got := string(hdr.Peek("X-Content-Type-Options")); got != "nosniff" {
			t.Fatalf("%s: expected X-Content-Type-Options=nosmiff, got %q", tc.path, got)
		}
		if got := string(hdr.Peek("X-Frame-Options")); got != "DENY" {
			t.Fatalf("%s: expected X-Frame-Options=DENY, got %q", tc.path, got)
		}
		if got := string(hdr.Peek("Referrer-Policy")); got != "strict-origin-when-cross-origin" {
			t.Fatalf("%s: unexpected Referrer-Policy=%q", tc.path, got)
		}
		cc := string(hdr.Peek("Cache-Control"))
		if tc.wantNoStore && cc != "no-store" {
			t.Fatalf("%s: expected Cache-Control=no-store, got %q", tc.path, cc)
		}
		if !tc.wantNoStore && cc == "no-store" {
			t.Fatalf("%s: did not expect Cache-Control=no-store on non-sensitive route", tc.path)
		}
	}
}
