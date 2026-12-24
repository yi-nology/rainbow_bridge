package service

import (
	"testing"
	"time"
)

func TestReleaseZipCacheBoundsTTLAndETags(t *testing.T) {
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	cache := newReleaseZipCache(2, 128, 200, time.Minute)
	cache.now = func() time.Time { return now }

	cache.put("snap-1", "m1", "a.zip", []byte("hello-zip-1"), 11)
	name, data, ok := cache.get("snap-1", "m1", 1024)
	if !ok || name != "a.zip" || string(data) != "hello-zip-1" {
		t.Fatalf("cache get mismatch: ok=%v name=%q data=%q", ok, name, data)
	}
	if _, _, ok := cache.get("snap-1", "m1", 10); ok {
		t.Fatal("tighter maxUncompressed must reject cached entry")
	}

	// Oversized item (> maxItem 128) is skipped cleanly without error.
	cache.put("snap-big", "mbig", "big.zip", make([]byte, 200), 200)
	if _, _, ok := cache.get("snap-big", "mbig", 1024); ok {
		t.Fatal("oversized item must not be cached")
	}

	// TTL expiration invalidates entry.
	now = now.Add(2 * time.Minute)
	if _, _, ok := cache.get("snap-1", "m1", 1024); ok {
		t.Fatal("expired zip entry must miss")
	}

	// ETag determinism and mode separation.
	eActive := ReleaseStaticZipETag("active", "snap-1", "manifest-1")
	eFixed := ReleaseStaticZipETag("fixed", "snap-1", "manifest-1")
	if eActive == "" || eActive == eFixed {
		t.Fatalf("expected distinct ETags for active vs fixed ZIP: %q vs %q", eActive, eFixed)
	}
	if got := ReleaseAssetETag("deadbeef"); got != `"deadbeef"` {
		t.Fatalf("ReleaseAssetETag = %q", got)
	}
}
