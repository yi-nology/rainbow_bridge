package middleware

import (
	"context"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/yi-nology/rainbow_bridge/pkg/config"
)

// SecurityHeaders attaches defensive browser security headers to every response
// and enforces Cache-Control: no-store on auth, audit, and AI management endpoints.
func SecurityHeaders(basePath string) app.HandlerFunc {
	prefix := config.NormalizeBasePath(basePath)
	sensitivePrefixes := []string{
		prefix + "/api/v1/auth",
		prefix + "/api/v1/audit",
		prefix + "/api/v1/ai",
	}
	return func(ctx context.Context, c *app.RequestContext) {
		c.Header("X-Content-Type-Options", "nosniff")
		c.Header("X-Frame-Options", "DENY")
		c.Header("Referrer-Policy", "strict-origin-when-cross-origin")
		c.Header("Permissions-Policy", "camera=(), microphone=(), geolocation=()")

		path := string(c.Path())
		for _, p := range sensitivePrefixes {
			if path == p || strings.HasPrefix(path, p+"/") {
				c.Header("Cache-Control", "no-store")
				break
			}
		}
		c.Next(ctx)
	}
}
