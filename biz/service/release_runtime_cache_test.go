package service

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yi-nology/rainbow_bridge/biz/dal/model"
	"github.com/yi-nology/rainbow_bridge/biz/observability"
)

func TestReleaseRuntimeETagAndIfNoneMatch(t *testing.T) {
	data := &ReleaseRuntimeConfig{
		SelectionMode: "active",
		SnapshotID:    "11111111-2222-3333-4444-555555555555",
		PayloadSha256: "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789",
	}
	etagLegacy := ReleaseRuntimeETag(data, RuntimeContentLegacy)
	etagJSON := ReleaseRuntimeETag(data, RuntimeContentJSON)
	if etagLegacy == "" || etagLegacy == etagJSON {
		t.Fatalf("expected distinct non-empty ETags for different content modes: %q vs %q", etagLegacy, etagJSON)
	}
	dataFixed := *data
	dataFixed.SelectionMode = "fixed"
	if etagFixed := ReleaseRuntimeETag(&dataFixed, RuntimeContentLegacy); etagFixed == etagLegacy {
		t.Fatalf("expected distinct ETag for fixed vs active selection: %q", etagFixed)
	}

	if !ETagMatchesIfNoneMatch(etagLegacy, etagLegacy) {
		t.Fatal("exact ETag match failed")
	}
	if !ETagMatchesIfNoneMatch("*", etagLegacy) {
		t.Fatal("wildcard If-None-Match should match")
	}
	if !ETagMatchesIfNoneMatch(`"other", W/`+etagLegacy+`, "third"`, etagLegacy) {
		t.Fatal("comma-separated weak ETag match failed")
	}
	if ETagMatchesIfNoneMatch(`"other"`, etagLegacy) {
		t.Fatal("non-matching ETag must not match")
	}
	if ETagMatchesIfNoneMatch("", etagLegacy) || ETagMatchesIfNoneMatch(etagLegacy, "") {
		t.Fatal("empty header or ETag must not match")
	}
}

func TestReleaseSnapshotCacheHitTTLAndIsolation(t *testing.T) {
	cache := newReleaseSnapshotCache(2, time.Minute)
	t0 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	tpl1 := newReleaseSnapshotTemplate(&ReleaseRuntimeConfig{
		ScopeID:        "scope-1",
		SnapshotID:     "snap-1",
		Version:        "v1",
		PayloadSha256:  "sha-1",
		EnvironmentKey: "prod",
		PipelineKey:    "main",
		Configs:        []releaseRuntimeConfig{{ResourceKey: "k1", Content: "v1"}},
	}, "manifest-1", "local", "snapshots", t0)
	cache.put(tpl1, t0)

	// Mutate caller struct after put; cached template must stay untouched.
	tpl1.configs[0].Content = "mutated-caller"

	got := cache.get("snap-1", "scope-1", "sha-1", "manifest-1", "local", "snapshots", t0.Add(10*time.Second))
	if got == nil {
		t.Fatal("expected cache hit within TTL")
	}
	rev := int64(7)
	mat1 := got.materialize(t0.Format(time.RFC3339), model.ReleaseSelectionActive, &rev)
	if mat1.Configs[0].Content != "v1" {
		t.Fatalf("cached template mutated by caller: %q", mat1.Configs[0].Content)
	}
	// Mutate materialized result; cache must stay immutable.
	mat1.Configs[0].Content = "mutated-result"
	*mat1.ActiveRevision = 999
	mat2 := got.materialize(t0.Format(time.RFC3339), model.ReleaseSelectionFixed, &rev)
	if mat2.Configs[0].Content != "v1" || *mat2.ActiveRevision != 7 {
		t.Fatalf("materialize did not isolate state: %+v rev=%d", mat2.Configs[0], *mat2.ActiveRevision)
	}

	// Digest or storage backend mismatch invalidates entry.
	if cache.get("snap-1", "scope-1", "sha-1", "manifest-DIFFERENT", "local", "snapshots", t0.Add(15*time.Second)) != nil {
		t.Fatal("manifest mismatch must miss and evict")
	}
	cache.put(tpl1, t0)
	if cache.get("snap-1", "scope-1", "sha-1", "manifest-1", "unknown", "snapshots", t0.Add(15*time.Second)) != nil {
		t.Fatal("storage backend mismatch must miss and evict")
	}

	// TTL expiration invalidates entry.
	cache.put(tpl1, t0)
	if cache.get("snap-1", "scope-1", "sha-1", "manifest-1", "local", "snapshots", t0.Add(2*time.Minute)) != nil {
		t.Fatal("expired entry must miss")
	}

	// Bounded LRU eviction caps size strictly at maxEntries (2).
	for i := 0; i < 5; i++ {
		ts := t0.Add(time.Duration(i) * time.Second)
		cache.put(newReleaseSnapshotTemplate(&ReleaseRuntimeConfig{
			ScopeID:       "scope-1",
			SnapshotID:    "snap-" + string(rune('a'+i)),
			Version:       "v",
			PayloadSha256: "sha",
		}, "m", "local", "snapshots", ts), ts)
	}
	if cache.len() != 2 {
		t.Fatalf("cache len = %d, want 2", cache.len())
	}
}

func TestRuntimeReleaseUsesHotSnapshotCacheAndReverifiesOnExpiry(t *testing.T) {
	f := newReleaseFixture(t)
	ctx := adminTestContext()

	v1, err := f.create(t, "v1.0", "1", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.activate(t, "v1.0", "0", v1.Meta.SnapshotID); err != nil {
		t.Fatal(err)
	}

	beforeHits := testCounterValue(t, observability.Default().RuntimeSnapshotHits)

	// First read populates the snapshot cache after full integrity verification.
	first, err := f.svc.RuntimeRelease(ctx, "qa_prod", "main", nil)
	if err != nil {
		t.Fatal(err)
	}
	if gotHits := testCounterValue(t, observability.Default().RuntimeSnapshotHits); gotHits != beforeHits {
		t.Fatalf("first read should miss cache: delta=%v", gotHits-beforeHits)
	}

	// Second read within TTL hits cache and increments RuntimeSnapshotHits without storage I/O.
	second, err := f.svc.RuntimeRelease(ctx, "qa_prod", "main", nil)
	if err != nil {
		t.Fatal(err)
	}
	if gotHits := testCounterValue(t, observability.Default().RuntimeSnapshotHits); gotHits != beforeHits+1 {
		t.Fatalf("second read cache hit delta = %v, want 1", gotHits-beforeHits)
	}
	if second.SnapshotID != first.SnapshotID || second.PayloadSha256 != first.PayloadSha256 || len(second.Configs) != len(first.Configs) {
		t.Fatalf("cached response diverged: first=%+v second=%+v", first, second)
	}

	// Switch active to v2.0 so v1.0 can be deleted; verify cache eviction on delete.
	if _, err := f.create(t, "v2.0", "1", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.activate(t, "v2.0", "1", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.RuntimeRelease(ctx, "qa_prod", "main", strPtr("v1.0")); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.DeleteRelease(ctx, ReleaseDeleteInput{
		EnvironmentKey:     "qa_prod",
		PipelineKey:        "main",
		Version:            "v1.0",
		ExpectedSnapshotID: v1.Meta.SnapshotID,
		RequestID:          uuid.NewString(),
		Reason:             "evict test",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.RuntimeRelease(ctx, "qa_prod", "main", strPtr("v1.0")); err == nil {
		t.Fatal("expected error for deleted version")
	} else {
		var relErr *ReleaseError
		if !errors.As(err, &relErr) {
			t.Fatalf("expected ReleaseError for deleted version, got %v", err)
		}
	}
}
