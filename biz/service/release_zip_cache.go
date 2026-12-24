package service

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"sync"
	"time"
)

const (
	releaseZipCacheMaxEntries = 16
	releaseZipCacheMaxItem    = int64(2 << 20)  // 2 MiB per cached ZIP
	releaseZipCacheMaxBytes   = int64(16 << 20) // 16 MiB total cache ceiling
	releaseZipCacheTTL        = 30 * time.Second
)

type releaseZipCacheEntry struct {
	snapshotID        string
	manifestSha256    string
	fileName          string
	data              []byte
	uncompressedBytes int64
	expiresAt         time.Time
	lastAccess        uint64
}

// releaseZipCache caches small immutable static release ZIP archives in memory
// to avoid re-reading assets from disk/MinIO and rebuilding ZIPs on repeated exports.
type releaseZipCache struct {
	mu         sync.Mutex
	entries    map[string]*releaseZipCacheEntry
	totalBytes int64
	maxEntries int
	maxItem    int64
	maxBytes   int64
	ttl        time.Duration
	now        func() time.Time
	seq        uint64
}

func newReleaseZipCache(maxEntries int, maxItem, maxBytes int64, ttl time.Duration) *releaseZipCache {
	if maxEntries <= 0 {
		maxEntries = releaseZipCacheMaxEntries
	}
	if maxItem <= 0 {
		maxItem = releaseZipCacheMaxItem
	}
	if maxBytes <= 0 {
		maxBytes = releaseZipCacheMaxBytes
	}
	if ttl <= 0 {
		ttl = releaseZipCacheTTL
	}
	return &releaseZipCache{
		entries:    make(map[string]*releaseZipCacheEntry, maxEntries),
		maxEntries: maxEntries,
		maxItem:    maxItem,
		maxBytes:   maxBytes,
		ttl:        ttl,
		now:        func() time.Time { return time.Now().UTC() },
	}
}

func releaseZipCacheKey(snapshotID, manifestSha256 string) string {
	return snapshotID + ":" + manifestSha256
}

func (c *releaseZipCache) get(snapshotID, manifestSha256 string, maxUncompressed int64) (string, []byte, bool) {
	if c == nil || snapshotID == "" || manifestSha256 == "" {
		return "", nil, false
	}
	key := releaseZipCacheKey(snapshotID, manifestSha256)
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return "", nil, false
	}
	if !now.Before(entry.expiresAt) {
		c.totalBytes -= int64(len(entry.data))
		delete(c.entries, key)
		return "", nil, false
	}
	if maxUncompressed > 0 && entry.uncompressedBytes > maxUncompressed {
		return "", nil, false
	}
	c.seq++
	entry.lastAccess = c.seq
	out := make([]byte, len(entry.data))
	copy(out, entry.data)
	return entry.fileName, out, true
}

func (c *releaseZipCache) put(snapshotID, manifestSha256, fileName string, data []byte, uncompressedBytes int64) {
	if c == nil || snapshotID == "" || manifestSha256 == "" || len(data) == 0 {
		return
	}
	size := int64(len(data))
	if size > c.maxItem || size > c.maxBytes {
		return
	}
	key := releaseZipCacheKey(snapshotID, manifestSha256)
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()

	// Purge expired entries first.
	for k, e := range c.entries {
		if !now.Before(e.expiresAt) {
			c.totalBytes -= int64(len(e.data))
			delete(c.entries, k)
		}
	}
	if old, exists := c.entries[key]; exists {
		c.totalBytes -= int64(len(old.data))
		delete(c.entries, key)
	}
	for len(c.entries) >= c.maxEntries || (c.totalBytes+size > c.maxBytes && len(c.entries) > 0) {
		var oldestKey string
		var oldestSeq uint64
		first := true
		for k, e := range c.entries {
			if first || e.lastAccess < oldestSeq {
				oldestKey = k
				oldestSeq = e.lastAccess
				first = false
			}
		}
		if oldestKey == "" {
			break
		}
		c.totalBytes -= int64(len(c.entries[oldestKey].data))
		delete(c.entries, oldestKey)
	}
	cloned := make([]byte, len(data))
	copy(cloned, data)
	c.seq++
	c.entries[key] = &releaseZipCacheEntry{
		snapshotID:        snapshotID,
		manifestSha256:    manifestSha256,
		fileName:          fileName,
		data:              cloned,
		uncompressedBytes: uncompressedBytes,
		expiresAt:         now.Add(c.ttl),
		lastAccess:        c.seq,
	}
	c.totalBytes += size
}

func (c *releaseZipCache) delete(snapshotID string) {
	if c == nil || snapshotID == "" {
		return
	}
	c.mu.Lock()
	for k, e := range c.entries {
		if e.snapshotID == snapshotID {
			c.totalBytes -= int64(len(e.data))
			delete(c.entries, k)
		}
	}
	c.mu.Unlock()
}

// ReleaseStaticZipETag builds a deterministic strong ETag for a release static ZIP export.
func ReleaseStaticZipETag(selectionMode, snapshotID, manifestSha256 string) string {
	selection := "active"
	if selectionMode == "fixed" {
		selection = "fixed"
	}
	h := sha256.Sum256([]byte(fmt.Sprintf("%s:%s:%s:zip", selection, snapshotID, manifestSha256)))
	return `"` + hex.EncodeToString(h[:16]) + `"`
}

// ReleaseAssetETag builds a deterministic strong ETag for a content-addressed release asset.
func ReleaseAssetETag(assetSha256 string) string {
	return `"` + assetSha256 + `"`
}

// writeBytesToTempFile materializes cached ZIP bytes into a fresh temporary file
// compatible with existing streaming FileAttachment + defer os.Remove callers.
func writeBytesToTempFile(prefix string, data []byte) (string, int64, error) {
	f, err := os.CreateTemp("", prefix+"*.zip")
	if err != nil {
		return "", 0, releaseStorageError(err)
	}
	pathName := f.Name()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(pathName)
		return "", 0, releaseStorageError(err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(pathName)
		return "", 0, releaseStorageError(err)
	}
	return pathName, int64(len(data)), nil
}
