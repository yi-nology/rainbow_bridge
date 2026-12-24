package release

import (
	"testing"

	"github.com/cloudwego/hertz/pkg/common/ut"
	runtimehandler "github.com/yi-nology/rainbow_bridge/biz/handler/runtime"
	"github.com/yi-nology/rainbow_bridge/biz/observability"
)

func TestRuntimeOverviewZipAndAssetETag304(t *testing.T) {
	f := newHandlerFixture(t)
	runtimehandler.SetService(f.svc)
	t.Cleanup(func() { runtimehandler.SetService(nil) })
	f.engine.Engine.GET("/api/v1/runtime/overview", runtimehandler.GetOverview)
	f.engine.Engine.GET("/api/v1/runtime/static", runtimehandler.ExportStatic)
	f.engine.Engine.GET("/api/v1/release/asset/*filepath", Asset)

	// 1. GET /api/v1/runtime/overview returns 200 + ETag, then 304 on matching If-None-Match.
	ov1 := ut.PerformRequest(f.engine.Engine, "GET", "/api/v1/runtime/overview", nil)
	if ov1.Code != 200 {
		t.Fatalf("overview status=%d body=%s", ov1.Code, ov1.Body.String())
	}
	ovETag := string(ov1.Header().Peek("ETag"))
	if ovETag == "" {
		t.Fatal("expected ETag on /api/v1/runtime/overview")
	}
	ov304 := ut.PerformRequest(f.engine.Engine, "GET", "/api/v1/runtime/overview", nil,
		ut.Header{Key: "If-None-Match", Value: ovETag},
	)
	if ov304.Code != 304 || ov304.Body.Len() != 0 {
		t.Fatalf("overview 304 expected, got status=%d len=%d", ov304.Code, ov304.Body.Len())
	}

	// 2. GET /api/v1/release/asset/:snap/:asset returns 200 + ETag + X-Rainbow-Content-SHA256, then 304.
	assetURL := "/api/v1/release/asset/" + f.snapshotID + "/" + f.assetID
	a1 := ut.PerformRequest(f.engine.Engine, "GET", assetURL, nil)
	if a1.Code != 200 || string(a1.Body.Bytes()) != string(f.assetBytes) {
		t.Fatalf("asset first fetch status=%d body=%q", a1.Code, a1.Body.String())
	}
	assetETag := string(a1.Header().Peek("ETag"))
	if assetETag == "" || string(a1.Header().Peek("X-Rainbow-Content-SHA256")) == "" {
		t.Fatalf("expected ETag and SHA256 header on asset, got etag=%q sha=%q", assetETag, a1.Header().Peek("X-Rainbow-Content-SHA256"))
	}
	a304 := ut.PerformRequest(f.engine.Engine, "GET", assetURL, nil,
		ut.Header{Key: "If-None-Match", Value: assetETag},
	)
	if a304.Code != 304 || a304.Body.Len() != 0 {
		t.Fatalf("asset 304 expected, got status=%d len=%d", a304.Code, a304.Body.Len())
	}

	// 3. Static ZIP export hits bounded cache on 2nd call and returns 304 on matching If-None-Match.
	beforeZipHits := releaseHandlerCounterValue(t, observability.Default().RuntimeZipCacheHits)
	beforeZip304 := releaseHandlerCounterValue(t, observability.Default().RuntimeZip304Total)

	z1 := ut.PerformRequest(f.engine.Engine, "GET", "/api/v1/runtime/static?environment_key="+handlerEnv+"&pipeline_key="+handlerPipeline, nil)
	if z1.Code != 200 || z1.Body.Len() == 0 {
		t.Fatalf("first runtime/static status=%d len=%d", z1.Code, z1.Body.Len())
	}
	zipETag := string(z1.Header().Peek("ETag"))
	if zipETag == "" {
		t.Fatal("expected ETag on /api/v1/runtime/static")
	}

	// Second fetch without If-None-Match should hit the in-memory ZIP cache.
	z2 := ut.PerformRequest(f.engine.Engine, "GET", "/api/v1/runtime/static?environment_key="+handlerEnv+"&pipeline_key="+handlerPipeline, nil)
	if z2.Code != 200 || z2.Body.Len() != z1.Body.Len() {
		t.Fatalf("second runtime/static status=%d len=%d want=%d", z2.Code, z2.Body.Len(), z1.Body.Len())
	}
	if afterZipHits := releaseHandlerCounterValue(t, observability.Default().RuntimeZipCacheHits); afterZipHits != beforeZipHits+1 {
		t.Fatalf("RuntimeZipCacheHits delta=%v want 1", afterZipHits-beforeZipHits)
	}

	// Third fetch with matching If-None-Match short-circuits with 304 and empty body.
	z304 := ut.PerformRequest(f.engine.Engine, "GET", "/api/v1/runtime/static?environment_key="+handlerEnv+"&pipeline_key="+handlerPipeline, nil,
		ut.Header{Key: "If-None-Match", Value: zipETag},
	)
	if z304.Code != 304 || z304.Body.Len() != 0 {
		t.Fatalf("runtime/static 304 expected, got status=%d len=%d", z304.Code, z304.Body.Len())
	}
	if afterZip304 := releaseHandlerCounterValue(t, observability.Default().RuntimeZip304Total); afterZip304 != beforeZip304+1 {
		t.Fatalf("RuntimeZip304Total delta=%v want 1", afterZip304-beforeZip304)
	}

	// 4. Fixed release static export (/api/v1/runtime/release/static) also supports ETag -> 304.
	fixedURL := "/api/v1/runtime/release/static?version=v1.0&expected_snapshot_id=" + f.snapshotID
	rz1 := ut.PerformRequest(f.engine.Engine, "GET", fixedURL, nil,
		ut.Header{Key: "x-environment", Value: handlerEnv},
		ut.Header{Key: "x-pipeline", Value: handlerPipeline},
	)
	if rz1.Code != 200 {
		t.Fatalf("first release/static status=%d body=%s", rz1.Code, rz1.Body.String())
	}
	rzETag := string(rz1.Header().Peek("ETag"))
	if rzETag == "" {
		t.Fatal("expected ETag on /api/v1/runtime/release/static")
	}
	rz304 := ut.PerformRequest(f.engine.Engine, "GET", fixedURL, nil,
		ut.Header{Key: "x-environment", Value: handlerEnv},
		ut.Header{Key: "x-pipeline", Value: handlerPipeline},
		ut.Header{Key: "If-None-Match", Value: rzETag},
	)
	if rz304.Code != 304 || rz304.Body.Len() != 0 {
		t.Fatalf("release/static 304 expected, got status=%d len=%d", rz304.Code, rz304.Body.Len())
	}
}
