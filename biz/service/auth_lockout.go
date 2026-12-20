package service

import (
	"context"
	"math"
	"strings"
	"time"

	concrl "github.com/oekit/concurrency/ratelimit"
	"github.com/oekit/logx"
	"github.com/oekit/redisx/distlock"
	"github.com/redis/go-redis/v9"
	"github.com/yi-nology/rainbow_bridge/biz/observability"
)

var authLockoutLog = logx.Delegating("service/auth_lockout")

const (
	authLockoutThreshold = 5
	authLockoutWindow    = 10 * time.Minute
	authLockoutDuration  = 15 * time.Minute
	authLockoutMaxKeys   = 50_000
	authLockoutKeyPrefix = "rainbow_bridge:auth_lockout:"
)

// authLockoutBackend tracks repeated failed admin login attempts per client IP
// across replicas (Redis distlock.BruteForceGuard with local degradation) or locally
// when Redis is disabled.
type authLockoutBackend interface {
	CheckLocked(ctx context.Context, key string) (bool, time.Duration)
	RecordFailure(ctx context.Context, key string) (locked bool, newlyLocked bool, remain time.Duration)
	Reset(ctx context.Context, key string)
	Close(ctx context.Context)
}

func authLockoutKey(clientIP string) string {
	ip := strings.TrimSpace(clientIP)
	if ip == "" {
		return "unknown"
	}
	return ip
}

type redisAuthLockout struct {
	guard *distlock.BruteForceGuard
}

func newRedisAuthLockout(client *redis.Client) authLockoutBackend {
	if client == nil {
		return newLocalAuthLockout()
	}
	var universal redis.UniversalClient = client
	return &redisAuthLockout{
		guard: distlock.NewBruteForceGuard(universal, distlock.GuardConfig{
			KeyPrefix:     authLockoutKeyPrefix,
			MaxFails:      authLockoutThreshold,
			Window:        authLockoutWindow,
			LockTTL:       authLockoutDuration,
			MemFallback:   true,
			MemMaxEntries: authLockoutMaxKeys,
		}),
	}
}

func (l *redisAuthLockout) CheckLocked(ctx context.Context, key string) (bool, time.Duration) {
	locked, remain, err := l.guard.Check(ctx, key)
	if err != nil {
		return false, 0
	}
	return locked, remain
}

func (l *redisAuthLockout) RecordFailure(ctx context.Context, key string) (bool, bool, time.Duration) {
	res, err := l.guard.FailWithResult(ctx, key)
	if err != nil {
		return false, false, 0
	}
	return res.Locked, res.NewlyLocked, res.Remain
}

func (l *redisAuthLockout) Reset(ctx context.Context, key string) {
	_ = l.guard.Reset(ctx, key)
}

func (l *redisAuthLockout) Close(ctx context.Context) {
	if l != nil && l.guard != nil {
		_ = l.guard.Close(ctx)
	}
}

type localAuthLockout struct {
	lockout *concrl.Lockout
}

func newLocalAuthLockout() authLockoutBackend {
	return &localAuthLockout{
		lockout: concrl.NewLockout(concrl.LockoutConfig{
			Window:       authLockoutWindow,
			Threshold:    authLockoutThreshold,
			LockDuration: authLockoutDuration,
			MaxEntries:   authLockoutMaxKeys,
		}),
	}
}

func (l *localAuthLockout) CheckLocked(_ context.Context, key string) (bool, time.Duration) {
	return l.lockout.CheckLocked(key)
}

func (l *localAuthLockout) RecordFailure(_ context.Context, key string) (bool, bool, time.Duration) {
	wasLocked, _ := l.lockout.CheckLocked(key)
	locked, remain := l.lockout.RecordFailure(key)
	return locked, locked && !wasLocked, remain
}

func (l *localAuthLockout) Reset(_ context.Context, key string) {
	l.lockout.Reset(key)
}

func (l *localAuthLockout) Close(ctx context.Context) {
	if l != nil && l.lockout != nil {
		_ = l.lockout.Close(ctx)
	}
}

func authLockoutRetryAfterSeconds(d time.Duration) int {
	if d <= 0 {
		return int(math.Ceil(authLockoutDuration.Seconds()))
	}
	seconds := int(math.Ceil(d.Seconds()))
	if seconds < 1 {
		seconds = 1
	}
	return seconds
}

func (s *Service) checkAuthLockout(ctx context.Context, clientIP string) (bool, int) {
	if s == nil || s.authLockout == nil {
		return false, 0
	}
	locked, remain := s.authLockout.CheckLocked(ctx, authLockoutKey(clientIP))
	if !locked {
		return false, 0
	}
	return true, authLockoutRetryAfterSeconds(remain)
}

func (s *Service) recordAuthFailure(ctx context.Context, clientIP string) (bool, int) {
	if s == nil || s.authLockout == nil {
		return false, 0
	}
	locked, newlyLocked, remain := s.authLockout.RecordFailure(ctx, authLockoutKey(clientIP))
	if newlyLocked {
		observability.Default().AuthLockoutsTotal.Inc()
		authLockoutLog.CtxWarn(ctx, "admin login brute-force lockout triggered", "client_ip", authLockoutKey(clientIP), "lock_ttl", remain.String())
	}
	if !locked {
		return false, 0
	}
	return true, authLockoutRetryAfterSeconds(remain)
}

func (s *Service) resetAuthLockout(ctx context.Context, clientIP string) {
	if s == nil || s.authLockout == nil {
		return
	}
	s.authLockout.Reset(ctx, authLockoutKey(clientIP))
}
