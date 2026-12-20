package middleware

import (
	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
	ekitmw "github.com/oekit/middleware"
)

// Recovery returns a middleware backed by oekit/middleware.RecoveryMiddleware.
// Panics are captured with full stack traces in structured logs, while HTTP 500
// responses never leak raw panic messages or internal stack traces to clients.
func Recovery() app.HandlerFunc {
	return ekitmw.RecoveryMiddleware(
		ekitmw.WithRecoveryErrorHandler(func(c *app.RequestContext, _ any, _ string) {
			c.JSON(consts.StatusInternalServerError, map[string]any{
				"code":       consts.StatusInternalServerError,
				"error":      "internal server error",
				"msg":        "internal server error",
				"error_type": "INTERNAL_ERROR",
			})
		}),
	)
}
