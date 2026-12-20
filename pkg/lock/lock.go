package lock

import (
	"context"
	"strings"
	"time"

	pkgdistlock "github.com/oekit/pkg/distlock"
	redisdistlock "github.com/oekit/redisx/distlock"
	"github.com/redis/go-redis/v9"
)

// DistributedLock implements a global exclusive lock backed by oekit/redisx/distlock
// with automatic TTL renewal (watchdog) and context-independent safe unlock.
type DistributedLock struct {
	locker         pkgdistlock.Locker
	lockKey        string
	lockTTL        time.Duration
	acquireTimeout time.Duration
}

// New creates a DistributedLock.
//   - key: the Redis key used for the lock (e.g. "rainbow_bridge:write_lock")
//   - ttl: how long the lock is held before auto-expiry (auto-renewed while held)
//   - acquireTimeout: max time to wait when trying to acquire the lock
func New(client redis.UniversalClient, key string, ttl, acquireTimeout time.Duration) *DistributedLock {
	var opts []redisdistlock.RedisLockerOption
	if ttl > 0 {
		opts = append(opts, redisdistlock.WithAutoRenew(), redisdistlock.WithMaxAutoRenew(2*time.Hour))
	}
	locker := redisdistlock.NewRedisLocker(client, opts...)
	return &DistributedLock{
		locker:         locker,
		lockKey:        strings.TrimSpace(key),
		lockTTL:        ttl,
		acquireTimeout: acquireTimeout,
	}
}

// Acquire attempts to obtain the lock, blocking with backoff
// until success or timeout. Returns a unique lockID used for Release.
func (l *DistributedLock) Acquire(ctx context.Context) (string, error) {
	ownerID, err := l.locker.Lock(ctx, l.lockKey, l.lockTTL, l.acquireTimeout)
	if err != nil {
		return "", err
	}
	return ownerID, nil
}

// Release releases the lock only if it is still owned by the given lockID.
func (l *DistributedLock) Release(ctx context.Context, lockID string) error {
	return l.locker.Unlock(ctx, l.lockKey, lockID)
}

// SafeRelease unlocks the lock using a context detached from request cancellation
// so client disconnects never strand the distributed lock until TTL expiry.
func (l *DistributedLock) SafeRelease(ctx context.Context, lockID string) error {
	return pkgdistlock.ReleaseUncancelable(context.WithoutCancel(ctx), l.locker, l.lockKey, lockID)
}
