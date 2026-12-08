package backup

import (
	"archive/zip"
	"context"
	"os"
	"path/filepath"
	"testing"
)

// TestNegativeLimitsDoNotDisableSizeGuards locks the invariant behind the
// G115 fixes: a negative byte limit must never be allowed to wrap into a
// huge uint64 and silently disable the entry/manifest size guards.
//
// Before the fix, uint64(limits.MaxExtractedBytes) with a negative limit
// produced ~1.8e19, so every entry passed the "too large" check — the guard
// was inverted exactly when it mattered.
func TestNegativeLimitsDoNotDisableSizeGuards(t *testing.T) {
	limits := DefaultLimits()
	limits.MaxExtractedBytes = -1
	limits.MaxManifestBytes = -1

	t.Run("entry_size_guard", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "big.zip")
		writeTestZip(t, path, []zipTestEntry{{Name: "uploads/data.txt", Body: "payload"}})

		reader, err := zip.OpenReader(path)
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()

		_, issues := indexZipEntries(context.Background(), &reader.Reader, limits)
		if !containsIssue(issues, "entry_exceeds_size_limit:uploads/data.txt") {
			t.Fatalf("issues = %v, want entry_exceeds_size_limit:uploads/data.txt", issues)
		}
	})

	t.Run("manifest_size_guard", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "pkg.zip")
		writeTestZip(t, path, []zipTestEntry{{Name: ManifestEntry, Body: "{}"}})

		reader, err := zip.OpenReader(path)
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()

		manifest, issues := readManifest(reader.Reader.File[0], limits)
		if manifest != nil {
			t.Fatalf("manifest = %v, want nil (negative limit must reject)", manifest)
		}
		if !containsIssue(issues, "manifest_too_large") {
			t.Fatalf("issues = %v, want manifest_too_large", issues)
		}
	})
}

// TestPositiveLimitsStillEnforceSizeGuards is the positive control: the same
// guards must keep rejecting oversized entries when the limit is a normal
// positive value. Without this, a "fix" that simply disabled the check would
// also make the negative-limit test pass.
func TestPositiveLimitsStillEnforceSizeGuards(t *testing.T) {
	limits := DefaultLimits()
	limits.MaxExtractedBytes = 4
	limits.MaxManifestBytes = 4

	t.Run("entry_size_guard", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "big.zip")
		writeTestZip(t, path, []zipTestEntry{{Name: "uploads/data.txt", Body: "0123456789"}})

		reader, err := zip.OpenReader(path)
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()

		_, issues := indexZipEntries(context.Background(), &reader.Reader, limits)
		if !containsIssue(issues, "entry_exceeds_size_limit:uploads/data.txt") {
			t.Fatalf("issues = %v, want entry_exceeds_size_limit:uploads/data.txt", issues)
		}
	})

	t.Run("manifest_size_guard", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "pkg.zip")
		writeTestZip(t, path, []zipTestEntry{{Name: ManifestEntry, Body: "0123456789"}})

		reader, err := zip.OpenReader(path)
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()

		manifest, issues := readManifest(reader.Reader.File[0], limits)
		if manifest != nil {
			t.Fatalf("manifest = %v, want nil (oversized manifest must be rejected)", manifest)
		}
		if !containsIssue(issues, "manifest_too_large") {
			t.Fatalf("issues = %v, want manifest_too_large", issues)
		}
	})
}

// TestDiskFreeNeverNegative pins the G115 fix in disk_unix.go: the available
// space must never come back negative (which would read as "no space left"
// and block every backup). The real filesystem value is asserted to be
// non-negative on any host this test runs on.
func TestDiskFreeNeverNegative(t *testing.T) {
	free, err := diskFree(t.TempDir())
	if err != nil {
		t.Skipf("statfs unavailable on this host: %v", err)
	}
	if free < 0 {
		t.Fatalf("diskFree = %d, want >= 0", free)
	}
}

// TestDiskFreeOverflowClamps pins the saturating behaviour: the multiplication
// of two uint64 filesystem counters is performed in uint64 space and clamped
// to MaxInt64, never wrapped into a negative int64.
func TestDiskFreeOverflowClamps(t *testing.T) {
	maxInt64 := int64(^uint64(0) >> 1)
	got := saturatingFreeSpace(^uint64(0), maxInt64)
	if got != maxInt64 {
		t.Fatalf("saturatingFreeSpace(MaxUint64, MaxInt64) = %d, want MaxInt64", got)
	}
	got = saturatingFreeSpace(^uint64(0), -1)
	if got != 0 {
		t.Fatalf("saturatingFreeSpace(MaxUint64, -1) = %d, want 0", got)
	}
	got = saturatingFreeSpace(0, 0)
	if got != 0 {
		t.Fatalf("saturatingFreeSpace(0, 0) = %d, want 0", got)
	}
	got = saturatingFreeSpace(3, 4)
	if got != 12 {
		t.Fatalf("saturatingFreeSpace(3, 4) = %d, want 12", got)
	}
}

// TestDiskFreeOverflowWrapsBelowMaxInt64 is the case that proves the
// pre-multiplication guard is load-bearing rather than redundant.
//
// A uint64 product that wraps can land *below* MaxInt64 (e.g. 2^63 * 2 == 0),
// so a post-multiplication "did it exceed MaxInt64?" clamp would NOT catch it
// and would report "no free space" for a filesystem that has plenty.
// Only the pre-multiplication division check catches this.
func TestDiskFreeOverflowWrapsBelowMaxInt64(t *testing.T) {
	maxInt64 := int64(^uint64(0) >> 1)
	// 2^63 * 2 wraps to 0 in uint64 space.
	got := saturatingFreeSpace(uint64(1)<<63, 2)
	if got != maxInt64 {
		t.Fatalf("saturatingFreeSpace(2^63, 2) = %d, want MaxInt64 (wrapped product would be 0)", got)
	}
	// 2^32 * 2^32 also wraps to 0.
	got = saturatingFreeSpace(uint64(1)<<32, int64(uint64(1)<<32))
	if got != maxInt64 {
		t.Fatalf("saturatingFreeSpace(2^32, 2^32) = %d, want MaxInt64 (wrapped product would be 0)", got)
	}
}

// TestNormalizeBlockSizeRejectsNegative pins the Linux semantic that the
// gosec finding pointed at: on Linux syscall.Statfs_t.Bsize is int64, so a
// negative block size would wrap to a huge uint64 and make the free-space
// figure wrong (reporting "plenty of space" for a broken filesystem).
// The normalisation must clamp it to zero instead.
func TestNormalizeBlockSizeRejectsNegative(t *testing.T) {
	if got := normalizeBlockSize(-1); got != 0 {
		t.Fatalf("normalizeBlockSize(-1) = %d, want 0", got)
	}
	if got := normalizeBlockSize(4096); got != 4096 {
		t.Fatalf("normalizeBlockSize(4096) = %d, want 4096", got)
	}
}

// keep os imported for platforms where the build tag excludes the disk tests.
var _ = os.Stat
