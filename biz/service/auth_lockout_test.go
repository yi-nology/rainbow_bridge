package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/redis/go-redis/v9"
	"github.com/yi-nology/rainbow_bridge/biz/observability"
)

func TestAuthLockoutBlocksAfterThresholdAndIsolatesIPs(t *testing.T) {
	f := newSessionFixture(t)
	t.Cleanup(f.svc.CloseDistributedControl)

	ctx := context.Background()
	const attackerIP = "203.0.113.10"
	const cleanIP = "203.0.113.20"

	// Replace the token-bucket limiter so we deterministically observe the
	// fail2ban lockout semantics (15m lock TTL, valid password blocked) rather
	// than conflating it with the short burst limiter.
	f.svc.loginRate = newAuthRateLimiter(func() time.Time { return *f.clock })

	for i := 0; i < authLockoutThreshold-1; i++ {
		_, err := f.svc.Login(ctx, AuthLoginInput{
			Username:  sessionTestUser,
			Password:  "wrong passphrase value",
			ClientIP:  attackerIP,
			Origin:    "http://127.0.0.1:18081",
			HasOrigin: true,
		})
		if err == nil {
			t.Fatalf("attempt %d: expected error, got nil", i+1)
		}
		var authErr *AuthError
		if !errors.As(err, &authErr) || authErr.HTTPStatus != 401 {
			t.Fatalf("attempt %d: expected 401, got %v", i+1, err)
		}
	}

	beforeLockouts := testCounterValue(t, observability.Default().AuthLockoutsTotal)

	// 5th failure crosses threshold and locks out the IP.
	_, err := f.svc.Login(ctx, AuthLoginInput{
		Username:  sessionTestUser,
		Password:  "wrong passphrase value",
		ClientIP:  attackerIP,
		Origin:    "http://127.0.0.1:18081",
		HasOrigin: true,
	})
	var authErr *AuthError
	if !errors.As(err, &authErr) || authErr.HTTPStatus != 429 || authErr.ErrorType != ErrTypeAuthRateLimited {
		t.Fatalf("5th failure: expected 429 %s, got %v", ErrTypeAuthRateLimited, err)
	}
	if authErr.RetryAfter < 1 {
		t.Fatalf("expected RetryAfter >= 1, got %d", authErr.RetryAfter)
	}

	afterLockouts := testCounterValue(t, observability.Default().AuthLockoutsTotal)
	if afterLockouts != beforeLockouts+1 {
		t.Fatalf("AuthLockoutsTotal delta = %v, want 1", afterLockouts-beforeLockouts)
	}

	// Even the correct password must be rejected while the IP is locked out.
	_, err = f.svc.Login(ctx, AuthLoginInput{
		Username:  sessionTestUser,
		Password:  sessionTestPassword,
		ClientIP:  attackerIP,
		Origin:    "http://127.0.0.1:18081",
		HasOrigin: true,
	})
	if !errors.As(err, &authErr) || authErr.HTTPStatus != 429 {
		t.Fatalf("locked IP with valid password: expected 429, got %v", err)
	}

	// A different IP is isolated and can still log in cleanly.
	res, err := f.svc.Login(ctx, AuthLoginInput{
		Username:  sessionTestUser,
		Password:  sessionTestPassword,
		ClientIP:  cleanIP,
		Origin:    "http://127.0.0.1:18081",
		HasOrigin: true,
	})
	if err != nil || res == nil || res.Token == "" {
		t.Fatalf("isolated IP login failed: res=%v err=%v", res, err)
	}
}

func TestAuthLockoutResetClearsFailuresOnValidLogin(t *testing.T) {
	f := newSessionFixture(t)
	t.Cleanup(f.svc.CloseDistributedControl)

	ctx := context.Background()
	const clientIP = "198.51.100.5"
	f.svc.loginRate = newAuthRateLimiter(func() time.Time { return *f.clock })

	// 4 failed attempts stay below threshold.
	for i := 0; i < authLockoutThreshold-1; i++ {
		_, err := f.svc.Login(ctx, AuthLoginInput{
			Username:  sessionTestUser,
			Password:  "wrong passphrase value",
			ClientIP:  clientIP,
			Origin:    "http://127.0.0.1:18081",
			HasOrigin: true,
		})
		var authErr *AuthError
		if !errors.As(err, &authErr) || authErr.HTTPStatus != 401 {
			t.Fatalf("attempt %d: expected 401, got %v", i+1, err)
		}
	}

	// Valid login resets the failure counter.
	if _, err := f.svc.Login(ctx, AuthLoginInput{
		Username:  sessionTestUser,
		Password:  sessionTestPassword,
		ClientIP:  clientIP,
		Origin:    "http://127.0.0.1:18081",
		HasOrigin: true,
	}); err != nil {
		t.Fatalf("valid login failed: %v", err)
	}

	// Advance 2 minutes so the short burst token bucket refills completely while
	// remaining well inside the 10m fail2ban sliding window. If Reset had not
	// cleared the lockout counter, the 1st or 5th failure would lock out.
	f.advance(2 * time.Minute)

	// Another 4 failures still return 401 (counter was reset, not cumulative).
	for i := 0; i < authLockoutThreshold-1; i++ {
		f.advance(15 * time.Second)
		_, err := f.svc.Login(ctx, AuthLoginInput{
			Username:  sessionTestUser,
			Password:  "wrong passphrase value",
			ClientIP:  clientIP,
			Origin:    "http://127.0.0.1:18081",
			HasOrigin: true,
		})
		var authErr *AuthError
		if !errors.As(err, &authErr) || authErr.HTTPStatus != 401 {
			t.Fatalf("post-reset attempt %d: expected 401, got %v", i+1, err)
		}
	}
}

func TestRedisAuthLockoutDegradesToLocalWhenRedisUnavailable(t *testing.T) {
	client := redis.NewClient(&redis.Options{
		Addr:          "127.0.0.1:1",
		DialTimeout:   20 * time.Millisecond,
		DialerRetries: 1,
		MaxRetries:    -1,
	})
	t.Cleanup(func() { _ = client.Close() })

	backend := newRedisAuthLockout(client)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		backend.Close(ctx)
	})

	ctx := context.Background()
	const key = "203.0.113.99"

	for i := 0; i < authLockoutThreshold-1; i++ {
		locked, _, _ := backend.RecordFailure(ctx, key)
		if locked {
			t.Fatalf("failure %d unexpectedly locked", i+1)
		}
	}
	locked, newlyLocked, remain := backend.RecordFailure(ctx, key)
	if !locked || !newlyLocked || remain <= 0 {
		t.Fatalf("5th failure: locked=%v newlyLocked=%v remain=%v", locked, newlyLocked, remain)
	}

	locked, checkRemain := backend.CheckLocked(ctx, key)
	if !locked || checkRemain <= 0 {
		t.Fatalf("CheckLocked: locked=%v remain=%v", locked, checkRemain)
	}

	backend.Reset(ctx, key)
	if locked, _ := backend.CheckLocked(ctx, key); locked {
		t.Fatal("expected Reset to clear lockout")
	}
}

func TestAuthLockoutRetryAfterSeconds(t *testing.T) {
	if got := authLockoutRetryAfterSeconds(0); got != int(authLockoutDuration.Seconds()) {
		t.Fatalf("zero duration got %d", got)
	}
	if got := authLockoutRetryAfterSeconds(100 * time.Millisecond); got != 1 {
		t.Fatalf("sub-second got %d, want 1", got)
	}
	if got := authLockoutRetryAfterSeconds(2500 * time.Millisecond); got != 3 {
		t.Fatalf("2.5s got %d, want 3", got)
	}
}

func testCounterValue(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		t.Fatalf("read counter: %v", err)
	}
	return m.GetCounter().GetValue()
}
