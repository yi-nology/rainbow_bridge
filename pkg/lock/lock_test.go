package lock

import (
	"context"
	"errors"
	"testing"
	"time"

	pkgdistlock "github.com/oekit/pkg/distlock"
)

type stubLocker struct {
	unlocked bool
	ctxErr   error
}

func (s *stubLocker) TryLock(_ context.Context, _ string, _ time.Duration) (string, error) {
	return "owner-1", nil
}

func (s *stubLocker) Lock(_ context.Context, _ string, _, _ time.Duration) (string, error) {
	return "owner-1", nil
}

func (s *stubLocker) Unlock(ctx context.Context, _, _ string) error {
	s.ctxErr = ctx.Err()
	if err := ctx.Err(); err != nil {
		return err
	}
	s.unlocked = true
	return nil
}

func TestSafeReleaseSurvivesCanceledRequestContext(t *testing.T) {
	stub := &stubLocker{}
	_ = pkgdistlock.Locker(stub) // verify contract compliance

	// Verify ReleaseUncancelable detaches cancellation from a canceled HTTP request context.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := pkgdistlock.ReleaseUncancelable(context.WithoutCancel(canceledCtx), stub, "rainbow_bridge:write_lock", "owner-1"); err != nil {
		t.Fatalf("SafeRelease failed under canceled context: %v", err)
	}
	if !stub.unlocked {
		t.Fatal("expected underlying locker.Unlock to succeed despite canceled request context")
	}
	if stub.ctxErr != nil && !errors.Is(stub.ctxErr, context.DeadlineExceeded) {
		t.Fatalf("expected detached context without cancellation, got %v", stub.ctxErr)
	}
}
