package middleware

import (
	"context"
	"net/http"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/oekit/logx"
	"github.com/yi-nology/rainbow_bridge/biz/observability"
	"github.com/yi-nology/rainbow_bridge/pkg/lock"
)

const writeLockRetryAfterHeader = "2"

var (
	globalWriteLock writeLockAcquirer
	writeLockLog    = logx.Delegating("middleware/writelock")
)

type writeLockAcquirer interface {
	Acquire(ctx context.Context) (string, error)
	SafeRelease(ctx context.Context, lockID string) error
}

// InitWriteLock sets the global distributed write lock instance.
// When set, all write endpoints will serialize through this lock.
func InitWriteLock(l *lock.DistributedLock) {
	if l == nil {
		globalWriteLock = nil
		return
	}
	globalWriteLock = l
}

// WriteLockMw returns a middleware slice that acquires the global write lock.
// If the lock is not initialized (Redis disabled), returns nil so requests
// pass through without any locking overhead.
func WriteLockMw() []app.HandlerFunc {
	if globalWriteLock == nil {
		return nil
	}
	return []app.HandlerFunc{writeLockHandlerFor(globalWriteLock)}
}

func writeLockHandlerFor(lk writeLockAcquirer) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		if lk == nil {
			c.Next(ctx)
			return
		}
		start := time.Now()
		lockID, err := lk.Acquire(ctx)
		elapsed := time.Since(start).Seconds()
		metrics := observability.Default()
		if metrics != nil {
			metrics.WriteLockDuration.Observe(elapsed)
		}
		if err != nil {
			if metrics != nil {
				metrics.WriteLockTimeouts.Inc()
			}
			writeLockLog.CtxWarn(ctx, "failed to acquire distributed write lock", logx.ErrKey, err)
			c.Header("Cache-Control", "no-store")
			c.Header("Retry-After", writeLockRetryAfterHeader)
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
			if releaseErr := lk.SafeRelease(ctx, lockID); releaseErr != nil {
				if m := observability.Default(); m != nil {
					m.WriteLockReleaseErrors.Inc()
				}
				writeLockLog.CtxError(ctx, "failed to release distributed write lock", logx.ErrKey, releaseErr)
			}
		}()
		c.Next(ctx)
	}
}
