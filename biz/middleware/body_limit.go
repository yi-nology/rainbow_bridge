package middleware

import (
	"context"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
)

const (
	// AuthRequestBodyLimit caps login/password payloads strictly to prevent large-body abuse on unauthenticated routes.
	AuthRequestBodyLimit int64 = 64 << 10 // 64 KiB
	// DefaultAPIRequestBodyLimit caps non-upload management/JSON API endpoints.
	DefaultAPIRequestBodyLimit int64 = 4 << 20 // 4 MiB
	// AssetUploadRequestBodyLimit caps resource asset uploads at the transport layer.
	AssetUploadRequestBodyLimit int64 = 32 << 20 // 32 MiB
	// TransferRequestBodyLimit leaves headroom above handler.MaxTransferArchive (256 MiB).
	TransferRequestBodyLimit int64 = 260 << 20 // 260 MiB
)

// RequestBodyLimit returns a middleware enforcing route-tiered request body caps
// before handlers read or parse request payloads. Backup/maintenance streaming
// routes return 0 so their own bounded streaming policies apply.
func RequestBodyLimit(basePath string) app.HandlerFunc {
	prefix := normalizeBasePrefix(basePath)
	return func(ctx context.Context, c *app.RequestContext) {
		if limit := RequestBodyLimitForPath(prefix, string(c.Path())); limit > 0 {
			if !enforceRequestBodyLimit(c, limit) {
				return
			}
		}
		c.Next(ctx)
	}
}

func enforceRequestBodyLimit(c *app.RequestContext, limit int64) bool {
	if c == nil || limit <= 0 {
		return true
	}
	if cl := int64(c.Request.Header.ContentLength()); cl > limit {
		rejectPayloadTooLarge(c, limit)
		return false
	}
	if int64(len(c.Request.Body())) > limit {
		rejectPayloadTooLarge(c, limit)
		return false
	}
	return true
}

func rejectPayloadTooLarge(c *app.RequestContext, limit int64) {
	c.Header("Cache-Control", "no-store")
	c.JSON(consts.StatusRequestEntityTooLarge, map[string]any{
		"code":       consts.StatusRequestEntityTooLarge,
		"msg":        "request body too large",
		"error":      "request body exceeds maximum allowed size",
		"error_type": "PAYLOAD_TOO_LARGE",
		"limit":      limit,
	})
	c.Abort()
}

// RequestBodyLimitForPath returns the maximum permitted request body bytes for a
// request path after stripping basePath. Zero means defer to the route's own streaming cap.
func RequestBodyLimitForPath(basePath, rawPath string) int64 {
	path := strings.TrimSpace(rawPath)
	prefix := normalizeBasePrefix(basePath)
	if prefix != "" {
		if path == prefix {
			path = "/"
		} else if strings.HasPrefix(path, prefix+"/") {
			path = strings.TrimPrefix(path, prefix)
		}
	}
	if !strings.HasPrefix(path, "/api/v1/") && path != "/api/v1" {
		return 0
	}
	switch {
	case strings.HasPrefix(path, "/api/v1/auth/"):
		return AuthRequestBodyLimit
	case strings.HasPrefix(path, "/api/v1/backup/") || strings.HasPrefix(path, "/api/v1/maintenance/"):
		return 0
	case strings.HasPrefix(path, "/api/v1/asset/upload"):
		return AssetUploadRequestBodyLimit
	case strings.HasPrefix(path, "/api/v1/transfer/"):
		return TransferRequestBodyLimit
	default:
		return DefaultAPIRequestBodyLimit
	}
}

func normalizeBasePrefix(basePath string) string {
	bp := strings.TrimSpace(basePath)
	bp = strings.TrimRight(bp, "/")
	return bp
}
