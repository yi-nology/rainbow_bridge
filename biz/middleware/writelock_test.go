package middleware

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/redis/go-redis/v9"
	"github.com/yi-nology/rainbow_bridge/biz/observability"
	"github.com/yi-nology/rainbow_bridge/pkg/lock"
)

type stubWriteLock struct {
	acquireErr error
	releaseErr error
	acquired   bool
	released   bool
}

func (s *stubWriteLock) Acquire(_ context.Context) (string, error) {
	if s.acquireErr != nil {
		return "", s.acquireErr
	}
	s.acquired = true
	return "owner-123", nil
}

func (s *stubWriteLock) SafeRelease(_ context.Context, _ string) error {
	s.released = true
	return s.releaseErr
}

func TestWriteLockMwNilPassthrough(t *testing.T) {
	prev := globalWriteLock
	t.Cleanup(func() { globalWriteLock = prev })

	InitWriteLock(nil)
	if mw := WriteLockMw(); mw != nil {
		t.Fatalf("expected nil middleware when lock is uninitialized, got %d handlers", len(mw))
	}
}

func TestWriteLockHandlerMetricsAndRetryAfter(t *testing.T) {
	prev := globalWriteLock
	t.Cleanup(func() { globalWriteLock = prev })

	// 1. Acquire timeout -> 503 + Retry-After: 2 + Cache-Control: no-store + WriteLockTimeouts++.
	beforeTimeouts := mwCounterValue(t, observability.Default().WriteLockTimeouts)
	engine := server.New()
	engine.Use(writeLockHandlerFor(&stubWriteLock{acquireErr: errors.New("lock timeout")}))
	engine.POST("/api/v1/config/create", func(_ context.Context, c *app.RequestContext) {
		c.JSON(http.StatusOK, map[string]string{"ok": "unexpected"})
	})

	resp := ut.PerformRequest(engine.Engine, http.MethodPost, "/api/v1/config/create", nil)
	if resp.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", resp.Code)
	}
	if got := string(resp.Header().Peek("Retry-After")); got != "2" {
		t.Fatalf("Retry-After = %q, want %q", got, "2")
	}
	if got := string(resp.Header().Peek("Cache-Control")); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want %q", got, "no-store")
	}
	if afterTimeouts := mwCounterValue(t, observability.Default().WriteLockTimeouts); afterTimeouts != beforeTimeouts+1 {
		t.Fatalf("WriteLockTimeouts delta = %v, want 1", afterTimeouts-beforeTimeouts)
	}

	// 2. Acquire success + downstream runs + SafeRelease error increments WriteLockReleaseErrors.
	beforeReleaseErrs := mwCounterValue(t, observability.Default().WriteLockReleaseErrors)
	stub := &stubWriteLock{releaseErr: errors.New("redis unlock failed")}
	engineOK := server.New()
	engineOK.Use(writeLockHandlerFor(stub))
	engineOK.POST("/api/v1/config/create", func(_ context.Context, c *app.RequestContext) {
		c.JSON(http.StatusOK, map[string]string{"status": "ok"})
	})

	respOK := ut.PerformRequest(engineOK.Engine, http.MethodPost, "/api/v1/config/create", nil)
	if respOK.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", respOK.Code)
	}
	if !stub.acquired || !stub.released {
		t.Fatalf("expected acquire and release, got acquired=%v released=%v", stub.acquired, stub.released)
	}
	if afterReleaseErrs := mwCounterValue(t, observability.Default().WriteLockReleaseErrors); afterReleaseErrs != beforeReleaseErrs+1 {
		t.Fatalf("WriteLockReleaseErrors delta = %v, want 1", afterReleaseErrs-beforeReleaseErrs)
	}

	// 3. Real DistributedLock timeout degrades to 503 + Retry-After via InitWriteLock/WriteLockMw.
	rdb := redis.NewClient(&redis.Options{
		Addr:          "127.0.0.1:1",
		DialTimeout:   20 * time.Millisecond,
		DialerRetries: 1,
		MaxRetries:    -1,
	})
	t.Cleanup(func() { _ = rdb.Close() })
	InitWriteLock(lock.New(rdb, "rainbow_bridge:test_wl", 100*time.Millisecond, 20*time.Millisecond))
	mws := WriteLockMw()
	if len(mws) != 1 {
		t.Fatalf("expected 1 middleware handler, got %d", len(mws))
	}
	engineReal := server.New()
	engineReal.Use(mws...)
	engineReal.POST("/api/v1/config/create", func(_ context.Context, c *app.RequestContext) {
		c.JSON(http.StatusOK, map[string]string{"status": "unexpected"})
	})
	respReal := ut.PerformRequest(engineReal.Engine, http.MethodPost, "/api/v1/config/create", nil)
	if respReal.Code != http.StatusServiceUnavailable {
		t.Fatalf("real unreachable lock status = %d, want 503", respReal.Code)
	}
	if got := string(respReal.Header().Peek("Retry-After")); got != "2" {
		t.Fatalf("real lock Retry-After = %q, want %q", got, "2")
	}
}

func mwCounterValue(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		t.Fatalf("read counter: %v", err)
	}
	return m.GetCounter().GetValue()
}
