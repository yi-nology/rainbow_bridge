package release

import (
	"strconv"
	"testing"

	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	runtimehandler "github.com/yi-nology/rainbow_bridge/biz/handler/runtime"
	commonpb "github.com/yi-nology/rainbow_bridge/biz/model/common"
	"github.com/yi-nology/rainbow_bridge/biz/observability"
	"github.com/yi-nology/rainbow_bridge/biz/service"
)

func TestRuntimeConfigAndReleaseETag304ConditionalFetch(t *testing.T) {
	f := newHandlerFixture(t)
	runtimehandler.SetService(f.svc)
	t.Cleanup(func() { runtimehandler.SetService(nil) })
	f.engine.Engine.GET("/api/v1/runtime/config", runtimehandler.GetConfig)

	before304 := releaseHandlerCounterValue(t, observability.Default().Runtime304Total)

	// 1. First GET /api/v1/runtime/config returns 200 + strong ETag + snapshot headers.
	first := ut.PerformRequest(f.engine.Engine, "GET", "/api/v1/runtime/config", nil,
		ut.Header{Key: "x-environment", Value: handlerEnv},
		ut.Header{Key: "x-pipeline", Value: handlerPipeline},
	)
	if first.Code != 200 {
		t.Fatalf("first runtime/config status=%d body=%s", first.Code, first.Body.String())
	}
	etag1 := string(first.Header().Peek("ETag"))
	if etag1 == "" {
		t.Fatal("expected non-empty ETag on /api/v1/runtime/config")
	}
	if string(first.Header().Peek("X-Rainbow-Snapshot-Id")) != f.snapshotID {
		t.Fatalf("unexpected snapshot header: %s", first.Header().Peek("X-Rainbow-Snapshot-Id"))
	}

	// 2. Conditional GET with matching If-None-Match returns 304 with empty body.
	second := ut.PerformRequest(f.engine.Engine, "GET", "/api/v1/runtime/config", nil,
		ut.Header{Key: "x-environment", Value: handlerEnv},
		ut.Header{Key: "x-pipeline", Value: handlerPipeline},
		ut.Header{Key: "If-None-Match", Value: etag1},
	)
	if second.Code != 304 {
		t.Fatalf("expected 304 on matching If-None-Match, got %d body=%s", second.Code, second.Body.String())
	}
	if second.Body.Len() != 0 {
		t.Fatalf("expected empty body on 304, got %d bytes", second.Body.Len())
	}
	if gotETag := string(second.Header().Peek("ETag")); gotETag != etag1 {
		t.Fatalf("304 ETag=%q, want %q", gotETag, etag1)
	}
	if gotSnap := string(second.Header().Peek("X-Rainbow-Snapshot-Id")); gotSnap != f.snapshotID {
		t.Fatalf("304 X-Rainbow-Snapshot-Id=%q, want %q", gotSnap, f.snapshotID)
	}
	if after304 := releaseHandlerCounterValue(t, observability.Default().Runtime304Total); after304 != before304+1 {
		t.Fatalf("Runtime304Total delta=%v, want 1", after304-before304)
	}

	// 3. /api/v1/runtime/release defaults to content_format=json, so it gets its own ETag
	// (no cross-format 304 collision with legacy config) and returns 304 on matching ETag.
	relFirst := ut.PerformRequest(f.engine.Engine, "GET", "/api/v1/runtime/release", nil,
		ut.Header{Key: "x-environment", Value: handlerEnv},
		ut.Header{Key: "x-pipeline", Value: handlerPipeline},
		ut.Header{Key: "If-None-Match", Value: etag1},
	)
	if relFirst.Code != 200 {
		t.Fatalf("/api/v1/runtime/release (json) must not 304 on legacy ETag, got %d", relFirst.Code)
	}
	relETag := string(relFirst.Header().Peek("ETag"))
	if relETag == "" || relETag == etag1 {
		t.Fatalf("expected distinct json-mode ETag on /api/v1/runtime/release, got %q", relETag)
	}
	rel304 := ut.PerformRequest(f.engine.Engine, "GET", "/api/v1/runtime/release", nil,
		ut.Header{Key: "x-environment", Value: handlerEnv},
		ut.Header{Key: "x-pipeline", Value: handlerPipeline},
		ut.Header{Key: "If-None-Match", Value: relETag},
	)
	if rel304.Code != 304 || rel304.Body.Len() != 0 {
		t.Fatalf("/api/v1/runtime/release expected 304 empty body, got %d len=%d", rel304.Code, rel304.Body.Len())
	}
	if after304 := releaseHandlerCounterValue(t, observability.Default().Runtime304Total); after304 != before304+2 {
		t.Fatalf("Runtime304Total delta=%v, want 2", after304-before304)
	}

	// 4. Different content_format produces a different ETag and returns 200 even with old If-None-Match.
	diffMode := ut.PerformRequest(f.engine.Engine, "GET", "/api/v1/runtime/config?content_format=raw", nil,
		ut.Header{Key: "x-environment", Value: handlerEnv},
		ut.Header{Key: "x-pipeline", Value: handlerPipeline},
		ut.Header{Key: "If-None-Match", Value: etag1},
	)
	if diffMode.Code != 200 || string(diffMode.Header().Peek("ETag")) == etag1 {
		t.Fatalf("content_format change must yield 200 + new ETag, got %d etag=%q", diffMode.Code, diffMode.Header().Peek("ETag"))
	}

	// 5. Fixed version selection (?version=v1.0) yields a distinct ETag and 200 even with active ETag.
	fixedMode := ut.PerformRequest(f.engine.Engine, "GET", "/api/v1/runtime/config?version=v1.0", nil,
		ut.Header{Key: "x-environment", Value: handlerEnv},
		ut.Header{Key: "x-pipeline", Value: handlerPipeline},
		ut.Header{Key: "If-None-Match", Value: etag1},
	)
	if fixedMode.Code != 200 || string(fixedMode.Header().Peek("ETag")) == etag1 {
		t.Fatalf("selection mode change must yield 200 + new ETag, got %d etag=%q", fixedMode.Code, fixedMode.Header().Peek("ETag"))
	}

	// 6. Unlock, publish v2, and verify ETag updates to 200 for clients sending etag1.
	ctx := service.WithAdminIdentity(t.Context(), service.AdminIdentity{UserID: 1, Username: "admin", Role: "admin"})
	status, err := f.svc.FreezeStatus(ctx, handlerEnv, handlerPipeline)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.UnlockFreeze(ctx, handlerEnv, handlerPipeline, "publish v2", strconv.FormatInt(status.Revision, 10)); err != nil {
		t.Fatalf("unlock: %v", err)
	}
	if _, err := f.svc.AddConfig(ctx, &commonpb.ResourceConfig{
		Alias: "HTTP_V2", Name: "v2cfg", Type: "text",
		Content: "hello-v2", EnvironmentKey: handlerEnv, PipelineKey: handlerPipeline,
	}); err != nil {
		t.Fatal(err)
	}
	lockAndPublish(t, f.svc, handlerEnv, handlerPipeline, "v2")

	updated := ut.PerformRequest(f.engine.Engine, "GET", "/api/v1/runtime/config", nil,
		ut.Header{Key: "x-environment", Value: handlerEnv},
		ut.Header{Key: "x-pipeline", Value: handlerPipeline},
		ut.Header{Key: "If-None-Match", Value: etag1},
	)
	if updated.Code != 200 {
		t.Fatalf("after activating v2 expected 200, got %d", updated.Code)
	}
	etag2 := string(updated.Header().Peek("ETag"))
	if etag2 == "" || etag2 == etag1 {
		t.Fatalf("expected new ETag after activation: old=%q new=%q", etag1, etag2)
	}

	// 7. Weak If-None-Match matching etag2 returns 304 with empty body.
	notModV2 := ut.PerformRequest(f.engine.Engine, "GET", "/api/v1/runtime/config", nil,
		ut.Header{Key: "x-environment", Value: handlerEnv},
		ut.Header{Key: "x-pipeline", Value: handlerPipeline},
		ut.Header{Key: "If-None-Match", Value: "W/" + etag2},
	)
	if notModV2.Code != 304 || notModV2.Body.Len() != 0 {
		t.Fatalf("weak If-None-Match expected 304, got %d len=%d", notModV2.Code, notModV2.Body.Len())
	}
}

func releaseHandlerCounterValue(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		t.Fatalf("read counter: %v", err)
	}
	return m.GetCounter().GetValue()
}
