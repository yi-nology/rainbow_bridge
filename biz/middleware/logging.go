package middleware

import (
	"github.com/cloudwego/hertz/pkg/app"
	ekitmw "github.com/oekit/middleware"
)

// Logging returns a structured access-logging middleware backed by oekit/middleware.
// Sensitive management path prefixes (auth, backup, maintenance) are redacted before logging.
func Logging() app.HandlerFunc {
	return ekitmw.AccessLogMiddleware(
		ekitmw.WithAccessLogRedactPathPrefixes(
			"/api/v1/auth/",
			"/api/v1/backup/",
			"/api/v1/maintenance/",
		),
	)
}
