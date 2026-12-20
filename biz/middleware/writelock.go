package middleware

import (
	"context"
	"net/http"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/oekit/logx"
	"github.com/yi-nology/rainbow_bridge/pkg/lock"
)

var (
	globalWriteLock *lock.DistributedLock
	writeLockLog    = logx.Delegating("middleware/writelock")
)

// InitWriteLock sets the global distributed write lock instance.
// When set, all write endpoints will serialize through this lock.
func InitWriteLock(l *lock.DistributedLock) {
	globalWriteLock = l
}

// WriteLockMw returns a middleware slice that acquires the global write lock.
// If the lock is not initialized (Redis disabled), returns nil so requests
// pass through without any locking overhead.
func WriteLockMw() []app.HandlerFunc {
	if globalWriteLock == nil {
		return nil
	}
	return []app.HandlerFunc{writeLockHandler()}
}

func writeLockHandler() app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		lockID, err := globalWriteLock.Acquire(ctx)
		if err != nil {
			writeLockLog.CtxWarn(ctx, "failed to acquire distributed write lock", logx.ErrKey, err)
			c.JSON(http.StatusServiceUnavailable, map[string]interface{}{
				"code":       http.StatusServiceUnavailable,
				"msg":        "service busy, please retry later",
				"error_type": "LOCK_TIMEOUT",
			})
			c.Abort()
			return
		}
		defer func() {
			// Use ReleaseUncancelable so client disconnects never strand the Redis lock.
			if releaseErr := globalWriteLock.SafeRelease(ctx, lockID); releaseErr != nil {
				writeLockLog.CtxError(ctx, "failed to release distributed write lock", logx.ErrKey, releaseErr)
			}
		}()
		c.Next(ctx)
	}
}
