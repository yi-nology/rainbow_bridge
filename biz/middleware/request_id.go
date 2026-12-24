package middleware

import (
	"context"
	"regexp"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/google/uuid"
	"github.com/yi-nology/rainbow_bridge/pkg/common"
)

const requestIDHeader = "X-Request-Id"

var validRequestIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// RequestCorrelation ensures every HTTP request carries a sanitized X-Request-Id
// header in both the request context and the response headers.
func RequestCorrelation() app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		reqID := sanitizeOrGenerateRequestID(string(c.GetHeader(requestIDHeader)))
		c.Response.Header.Set(requestIDHeader, reqID)
		c.Next(common.ContextWithRequestID(ctx, reqID))
	}
}

func sanitizeOrGenerateRequestID(raw string) string {
	candidate := strings.TrimSpace(raw)
	if validRequestIDPattern.MatchString(candidate) {
		return candidate
	}
	return uuid.NewString()
}
