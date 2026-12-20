package service

import (
	"context"
	"testing"
	"time"

	"github.com/oekit/concurrency/breaker"
	"github.com/oekit/pkg/errors"
	"github.com/oekit/pkg/timex/clocktest"
)

func TestMinioCircuitBreakerTripsAndRecovers(t *testing.T) {
	clk := clocktest.NewFakeClock(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
	b := newMinioBreaker(breaker.WithBreakerClock(clk.Now))

	ctx := context.Background()
	for i := 0; i < minioBreakerConsecutiveFailures; i++ {
		if err := guardMinioCallWithBreaker(ctx, b, func() error { return errors.New("minio connection refused") }); err == nil {
			t.Fatalf("call %d expected error", i)
		}
	}
	if b.State().String() != "open" {
		t.Fatalf("expected minio breaker open after %d consecutive failures, got %s", minioBreakerConsecutiveFailures, b.State())
	}
	// Next call must be short-circuited with ErrCircuitOpen without touching MinIO.
	called := false
	err := guardMinioCallWithBreaker(ctx, b, func() error {
		called = true
		return nil
	})
	if !errors.Is(err, breaker.ErrCircuitOpen) || called {
		t.Fatalf("expected ErrCircuitOpen short-circuit (called=false), got err=%v called=%v", err, called)
	}

	// Advance past cooldown and verify probe recovers breaker to closed.
	clk.Advance(minioBreakerCooldown + time.Second)
	if err := guardMinioCallWithBreaker(ctx, b, func() error { return nil }); err != nil {
		t.Fatalf("expected recovery probe success after cooldown, got %v", err)
	}
	if b.State().String() != "closed" {
		t.Fatalf("expected closed state after recovery probe, got %s", b.State())
	}
}
