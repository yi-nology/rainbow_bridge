package service

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

const (
	releaseSnapshotCacheMaxEntries = 256
	releaseSnapshotCacheTTL        = 30 * time.Second
)

// releaseSnapshotTemplate holds the verified, pre-rendered immutable portion of
// a release snapshot. Per-request fields (ActivatedAt, SelectionMode,
// ActiveRevision) are layered on via materialize() so cached templates stay
// strictly read-only across concurrent callers.
type releaseSnapshotTemplate struct {
	scopeID              string
	snapshotID           string
	version              string
	sourceFreezeRevision int64
	payloadSha256        string
	manifestSha256       string
	storageBackend       string
	storageBucket        string
	environmentKey       string
	environmentName      string
	pipelineKey          string
	pipelineName         string
	configs              []releaseRuntimeConfig
	verifiedAt           time.Time
	lastAccess           uint64
}

func newReleaseSnapshotTemplate(data *ReleaseRuntimeConfig, manifestSha256, storageBackend, storageBucket string, now time.Time) *releaseSnapshotTemplate {
	configs := make([]releaseRuntimeConfig, len(data.Configs))
	copy(configs, data.Configs)
	return &releaseSnapshotTemplate{
		scopeID:              data.ScopeID,
		snapshotID:           data.SnapshotID,
		version:              data.Version,
		sourceFreezeRevision: data.SourceFreezeRevision,
		payloadSha256:        data.PayloadSha256,
		manifestSha256:       manifestSha256,
		storageBackend:       storageBackend,
		storageBucket:        storageBucket,
		environmentKey:       data.EnvironmentKey,
		environmentName:      data.EnvironmentName,
		pipelineKey:          data.PipelineKey,
		pipelineName:         data.PipelineName,
		configs:              configs,
		verifiedAt:           now,
	}
}

func (tpl *releaseSnapshotTemplate) materialize(activatedAt, selectionMode string, activeRevision *int64) *ReleaseRuntimeConfig {
	configs := make([]releaseRuntimeConfig, len(tpl.configs))
	copy(configs, tpl.configs)
	var revPtr *int64
	if activeRevision != nil {
		rev := *activeRevision
		revPtr = &rev
	}
	return &ReleaseRuntimeConfig{
		ScopeID:              tpl.scopeID,
		ActivatedAt:          activatedAt,
		SnapshotID:           tpl.snapshotID,
		Version:              tpl.version,
		SourceFreezeRevision: tpl.sourceFreezeRevision,
		PayloadSha256:        tpl.payloadSha256,
		SelectionMode:        selectionMode,
		EnvironmentKey:       tpl.environmentKey,
		EnvironmentName:      tpl.environmentName,
		PipelineKey:          tpl.pipelineKey,
		PipelineName:         tpl.pipelineName,
		Configs:              configs,
		ActiveRevision:       revPtr,
	}
}

type releaseSnapshotCache struct {
	mu         sync.Mutex
	entries    map[string]*releaseSnapshotTemplate
	maxEntries int
	ttl        time.Duration
	now        func() time.Time
	seq        uint64
}

func newReleaseSnapshotCache(maxEntries int, ttl time.Duration) *releaseSnapshotCache {
	if maxEntries <= 0 {
		maxEntries = releaseSnapshotCacheMaxEntries
	}
	if ttl <= 0 {
		ttl = releaseSnapshotCacheTTL
	}
	return &releaseSnapshotCache{
		entries:    make(map[string]*releaseSnapshotTemplate),
		maxEntries: maxEntries,
		ttl:        ttl,
		now:        func() time.Time { return time.Now().UTC() },
	}
}

func (c *releaseSnapshotCache) currentTime() time.Time {
	if c != nil && c.now != nil {
		return c.now().UTC()
	}
	return time.Now().UTC()
}

func (c *releaseSnapshotCache) get(snapshotID, scopeID, payloadSha256, manifestSha256, storageBackend, storageBucket string, now time.Time) *releaseSnapshotTemplate {
	if c == nil || snapshotID == "" {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	tpl, ok := c.entries[snapshotID]
	if !ok {
		return nil
	}
	if now.Sub(tpl.verifiedAt) > c.ttl ||
		tpl.scopeID != scopeID ||
		tpl.payloadSha256 != payloadSha256 ||
		tpl.manifestSha256 != manifestSha256 ||
		tpl.storageBackend != storageBackend ||
		tpl.storageBucket != storageBucket {
		delete(c.entries, snapshotID)
		return nil
	}
	c.seq++
	tpl.lastAccess = c.seq
	return tpl
}

func (c *releaseSnapshotCache) put(tpl *releaseSnapshotTemplate, now time.Time) {
	if c == nil || tpl == nil || tpl.snapshotID == "" {
		return
	}
	cloned := *tpl
	cloned.configs = make([]releaseRuntimeConfig, len(tpl.configs))
	copy(cloned.configs, tpl.configs)
	cloned.verifiedAt = now

	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.entries[tpl.snapshotID]; !exists && len(c.entries) >= c.maxEntries {
		var oldestID string
		var oldestSeq uint64
		first := true
		for id, entry := range c.entries {
			if first || entry.lastAccess < oldestSeq {
				oldestID = id
				oldestSeq = entry.lastAccess
				first = false
			}
		}
		if oldestID != "" {
			delete(c.entries, oldestID)
		}
	}
	c.seq++
	cloned.lastAccess = c.seq
	c.entries[cloned.snapshotID] = &cloned
}

func (c *releaseSnapshotCache) delete(snapshotID string) {
	if c == nil || snapshotID == "" {
		return
	}
	c.mu.Lock()
	delete(c.entries, snapshotID)
	c.mu.Unlock()
}

func (c *releaseSnapshotCache) len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// ReleaseRuntimeETag builds a deterministic strong ETag covering selection mode,
// snapshot identity, canonical payload digest, and response content format.
func ReleaseRuntimeETag(data *ReleaseRuntimeConfig, contentMode RuntimeContentMode) string {
	if data == nil {
		return ""
	}
	mode := "legacy"
	switch contentMode {
	case RuntimeContentJSON:
		mode = "json"
	case RuntimeContentRaw:
		mode = "raw"
	}
	selection := strings.TrimSpace(data.SelectionMode)
	if selection == "" {
		selection = "active"
	}
	return fmt.Sprintf(`"%s-%s-%s-%s"`, selection, data.SnapshotID, data.PayloadSha256, mode)
}

// ETagMatchesIfNoneMatch implements RFC 9110 §13.1.2 If-None-Match matching:
// wildcard "*", comma-separated entity-tag lists, and weak comparison (W/ prefix).
func ETagMatchesIfNoneMatch(ifNoneMatch, etag string) bool {
	header := strings.TrimSpace(ifNoneMatch)
	target := strings.TrimSpace(etag)
	if header == "" || target == "" {
		return false
	}
	if header == "*" {
		return true
	}
	targetNorm := normalizeWeakETag(target)
	if targetNorm == "" {
		return false
	}
	for _, part := range strings.Split(header, ",") {
		candidate := normalizeWeakETag(strings.TrimSpace(part))
		if candidate != "" && candidate == targetNorm {
			return true
		}
	}
	return false
}

func normalizeWeakETag(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "W/") || strings.HasPrefix(raw, "w/") {
		raw = strings.TrimSpace(raw[2:])
	}
	return raw
}
