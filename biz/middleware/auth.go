package middleware

import (
	"context"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/yi-nology/rainbow_bridge/pkg/common"
)

// ClientContext enriches the request context with non-sensitive client metadata
// (X-Client-Version / client_version query param). User identity is NEVER read
// from unauthenticated client headers such as X-User-Id; it is strictly
// established by AdminSession middleware.
func Auth() app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		clientVersion := string(c.GetHeader("X-Client-Version"))
		if clientVersion == "" {
			clientVersion = c.Query("client_version")
		}
		if clientVersion != "" {
			ctx = common.ContextWithClientVersion(ctx, clientVersion)
		}
		c.Next(ctx)
	}
}
