package service

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/oekit/concurrency/async"
	"github.com/oekit/concurrency/singleflight"
	"github.com/oekit/data/twolevel"
	"github.com/oekit/logx"
	"github.com/oekit/pkg/cache"
	"github.com/oekit/redisx"
	rediscache "github.com/oekit/redisx/cache"
	goredis "github.com/redis/go-redis/v9"
	"github.com/yi-nology/rainbow_bridge/biz/dal/model"
	"github.com/yi-nology/rainbow_bridge/biz/observability"
	"github.com/yi-nology/rainbow_bridge/pkg/redis"
)

const (
	defaultL1TTL        = 15 * time.Second
	defaultL1MaxEntries = 4096
	defaultL1ListMax    = 1024
	defaultCacheChannel = "rb:cache:evict:config"
)

var twoLevelLog = logx.Delegating("service/cache")

// CacheStats captures L1/L2 hit ratios and cross-replica invalidation counters.
type CacheStats struct {
	Mode           string `json:"mode"`
	L1Hits         uint64 `json:"l1_hits"`
	L2Hits         uint64 `json:"l2_hits"`
	Misses         uint64 `json:"misses"`
	Invalidations  uint64 `json:"invalidations"`
	BroadcastsSent uint64 `json:"broadcasts_sent"`
	BroadcastsRecv uint64 `json:"broadcasts_recv"`
	Evictions      uint64 `json:"evictions"`
}

type twoLevelEvictMsg struct {
	Keys     []string `json:"keys,omitempty"`
	Prefixes []string `json:"prefixes,omitempty"`
}

// TwoLevelConfigCache combines an in-process L1 LRU LocalCache (with CloneOnRead and
// finite TTL) with an L2 Redis cache and Redis Pub/Sub cross-replica eviction broadcast
// built on oekit/data/twolevel.
type TwoLevelConfigCache struct {
	rawRedis *goredis.Client
	rdbx     *redisx.Client
	bus      *twolevel.Bus
	channel  string

	entryL1     *cache.LocalCache[model.Config]
	entryCache  *twolevel.TwoLevelCache[model.Config]
	listL1      *indexedSliceL1
	mapL1       *indexedSliceL1
	scopeL1     *indexedStringL1
	scopeFlight *singleflight.Flight[string]

	subMu     sync.Mutex
	subCancel context.CancelFunc
	subDone   chan struct{}
	closeOnce sync.Once

	l1Hits         atomic.Uint64
	l2Hits         atomic.Uint64
	misses         atomic.Uint64
	invalidations  atomic.Uint64
	broadcastsSent atomic.Uint64
	broadcastsRecv atomic.Uint64
	evictions      atomic.Uint64
}

const scopeBindingPrefix = "scope:"

func scopeBindingCacheKey(envKey, pipeKey string) string {
	return envKey + "\x00" + pipeKey
}

func scopeBindingBroadcastKey(envKey, pipeKey string) string {
	return scopeBindingPrefix + envKey + "\x00" + pipeKey
}

func scopeBindingBroadcastPrefix(envKey string) string {
	return scopeBindingPrefix + envKey + "\x00"
}

// indexedStringL1 caches (env, pipeline) -> scope_id bindings in RAM with bounded
// prefix eviction so warm runtime config reads skip SQL ActiveScopeID lookups entirely.
type indexedStringL1 struct {
	inner   *cache.LocalCache[string]
	maxKeys int
	mu      sync.RWMutex
	keys    map[string]struct{}
}

func newIndexedStringL1(maxSize int) *indexedStringL1 {
	return &indexedStringL1{
		inner: cache.NewLocalCache(cache.LocalConfig[string]{
			TTL:         defaultL1TTL,
			MaxSize:     maxSize,
			NullTTL:     -1,
			EvictPolicy: cache.EvictLRU,
		}),
		maxKeys: maxSize * 2,
		keys:    make(map[string]struct{}, 32),
	}
}

func (l *indexedStringL1) Get(ctx context.Context, key string) (string, bool) {
	v, err := l.inner.Get(ctx, key)
	if err != nil || v == nil || *v == "" {
		return "", false
	}
	return *v, true
}

func (l *indexedStringL1) Set(ctx context.Context, key, val string) {
	if key == "" || val == "" {
		return
	}
	v := val
	l.mu.Lock()
	if len(l.keys) >= l.maxKeys {
		l.keys = make(map[string]struct{}, 32)
		l.inner.Clear()
	}
	l.keys[key] = struct{}{}
	l.mu.Unlock()
	_ = l.inner.Set(ctx, key, &v)
}

func (l *indexedStringL1) DelKey(key string) int {
	l.mu.Lock()
	_, ok := l.keys[key]
	delete(l.keys, key)
	l.mu.Unlock()
	if ok {
		_ = l.inner.Del(context.Background(), key)
		return 1
	}
	return 0
}

func (l *indexedStringL1) EvictPrefix(prefix string) int {
	if prefix == "" {
		return 0
	}
	l.mu.Lock()
	var matched []string
	for k := range l.keys {
		if strings.HasPrefix(k, prefix) {
			matched = append(matched, k)
			delete(l.keys, k)
		}
	}
	l.mu.Unlock()
	if len(matched) > 0 {
		_ = l.inner.DelBatch(context.Background(), matched...)
	}
	return len(matched)
}

func (l *indexedStringL1) Close(ctx context.Context) error {
	l.mu.Lock()
	l.keys = make(map[string]struct{})
	l.mu.Unlock()
	return l.inner.Close(ctx)
}

// indexedSliceL1 wraps cache.LocalCache[[]model.Config] with a bounded key index
// so cross-replica prefix invalidation evicts only matching scope keys in RAM.
type indexedSliceL1 struct {
	inner   *cache.LocalCache[[]model.Config]
	maxKeys int
	mu      sync.RWMutex
	keys    map[string]struct{}
}

func newIndexedSliceL1(maxSize int) *indexedSliceL1 {
	return &indexedSliceL1{
		inner: cache.NewLocalCache(cache.LocalConfig[[]model.Config]{
			TTL:         defaultL1TTL,
			MaxSize:     maxSize,
			NullTTL:     -1,
			EvictPolicy: cache.EvictLRU,
			CloneOnRead: cloneModelConfigSlice,
		}),
		maxKeys: maxSize * 2,
		keys:    make(map[string]struct{}, 64),
	}
}

func (l *indexedSliceL1) Get(ctx context.Context, key string) ([]model.Config, bool) {
	v, err := l.inner.Get(ctx, key)
	if err != nil || v == nil {
		return nil, false
	}
	return *v, true
}

func (l *indexedSliceL1) Set(ctx context.Context, key string, items []model.Config) {
	cp := make([]model.Config, len(items))
	copy(cp, items)
	_ = l.inner.Set(ctx, key, &cp)
	l.mu.Lock()
	if len(l.keys) >= l.maxKeys {
		l.keys = make(map[string]struct{}, 64)
		l.inner.Clear()
	}
	l.keys[key] = struct{}{}
	l.mu.Unlock()
}

func (l *indexedSliceL1) DelKeys(keys []string) int {
	if len(keys) == 0 {
		return 0
	}
	l.mu.Lock()
	removed := 0
	for _, k := range keys {
		if _, ok := l.keys[k]; ok {
			delete(l.keys, k)
			removed++
		}
	}
	l.mu.Unlock()
	_ = l.inner.DelBatch(context.Background(), keys...)
	return removed
}

func (l *indexedSliceL1) EvictPrefixes(prefixes []string) int {
	if len(prefixes) == 0 {
		return 0
	}
	l.mu.Lock()
	var matched []string
	for k := range l.keys {
		for _, pfx := range prefixes {
			if pfx != "" && strings.HasPrefix(k, pfx) {
				matched = append(matched, k)
				delete(l.keys, k)
				break
			}
		}
	}
	l.mu.Unlock()
	if len(matched) > 0 {
		_ = l.inner.DelBatch(context.Background(), matched...)
	}
	return len(matched)
}

func (l *indexedSliceL1) Close(ctx context.Context) error {
	l.mu.Lock()
	l.keys = make(map[string]struct{})
	l.mu.Unlock()
	return l.inner.Close(ctx)
}

func cloneModelConfig(src *model.Config) *model.Config {
	if src == nil {
		return nil
	}
	cp := *src
	return &cp
}

func cloneModelConfigSlice(src *[]model.Config) *[]model.Config {
	if src == nil {
		return nil
	}
	cp := make([]model.Config, len(*src))
	copy(cp, *src)
	return &cp
}

// NewTwoLevelConfigCache constructs and starts an L1+L2 config cache with cross-replica
// Pub/Sub invalidation broadcast. Returns (nil, nil) when redisClient is nil.
func NewTwoLevelConfigCache(ctx context.Context, redisClient *goredis.Client, channel string) (*TwoLevelConfigCache, error) {
	if redisClient == nil {
		return nil, nil
	}
	ch := strings.TrimSpace(channel)
	if ch == "" {
		ch = defaultCacheChannel
	}
	rdbx := redisx.NewClientFromClient(redisClient)
	bus := twolevel.NewBus(rdbx, ch)

	entryL1 := cache.NewLocalCache(cache.LocalConfig[model.Config]{
		TTL:         defaultL1TTL,
		MaxSize:     defaultL1MaxEntries,
		NullTTL:     defaultL1TTL,
		EvictPolicy: cache.EvictLRU,
		CloneOnRead: cloneModelConfig,
	})
	entryL2 := rediscache.NewRedisCache[model.Config](redisClient, rediscache.RedisConfig[model.Config]{
		Prefix:  "",
		TTL:     time.Hour,
		NullTTL: -1, // Keep legacy Redis JSON layout for backwards compatibility with existing tests & tooling.
	})
	entryTL, err := twolevel.NewTwoLevelCache(entryL1, entryL2, twolevel.WithBus[model.Config](bus))
	if err != nil {
		_ = entryL1.Close(context.Background())
		return nil, err
	}
	if err := entryTL.Start(ctx); err != nil {
		_ = entryTL.Close(context.Background())
		return nil, err
	}

	listL1 := newIndexedSliceL1(defaultL1ListMax)
	mapL1 := newIndexedSliceL1(defaultL1ListMax)
	scopeL1 := newIndexedStringL1(2048)

	c := &TwoLevelConfigCache{
		rawRedis:    redisClient,
		rdbx:        rdbx,
		bus:         bus,
		channel:     ch,
		entryL1:     entryL1,
		entryCache:  entryTL,
		listL1:      listL1,
		mapL1:       mapL1,
		scopeL1:     scopeL1,
		scopeFlight: singleflight.New[string](),
		subDone:     make(chan struct{}),
	}
	c.startListPrefixSubscriber(ctx)
	return c, nil
}

func (c *TwoLevelConfigCache) startListPrefixSubscriber(parent context.Context) {
	subCtx, cancel := context.WithCancel(parent)
	c.subMu.Lock()
	c.subCancel = cancel
	c.subMu.Unlock()

	pubsub := c.rdbx.Subscribe(subCtx, c.channel)
	async.GoSafe(func() {
		defer close(c.subDone)
		defer func() { _ = pubsub.Close() }()
		msgCh := pubsub.Channel()
		for {
			select {
			case <-subCtx.Done():
				return
			case msg, ok := <-msgCh:
				if !ok {
					return
				}
				var payload twoLevelEvictMsg
				if err := json.Unmarshal([]byte(msg.Payload), &payload); err != nil {
					continue
				}
				if len(payload.Keys) == 0 && len(payload.Prefixes) == 0 {
					continue
				}
				c.broadcastsRecv.Add(1)
				c.evictLocalKeysAndPrefixes(payload.Keys, payload.Prefixes)
			}
		}
	})
}

// Stats returns a point-in-time snapshot of cache hits, misses, and broadcast evictions.
func (c *TwoLevelConfigCache) Stats() CacheStats {
	if c == nil {
		return CacheStats{Mode: "db-only"}
	}
	return CacheStats{
		Mode:           "twolevel-redis",
		L1Hits:         c.l1Hits.Load(),
		L2Hits:         c.l2Hits.Load(),
		Misses:         c.misses.Load(),
		Invalidations:  c.invalidations.Load(),
		BroadcastsSent: c.broadcastsSent.Load(),
		BroadcastsRecv: c.broadcastsRecv.Load(),
		Evictions:      c.evictions.Load(),
	}
}

// GetEntry reads a single config entry from L1 -> L2 (Redis) -> miss.
// Returned pointer is safe for caller mutation (CloneOnRead).
func (c *TwoLevelConfigCache) GetEntry(ctx context.Context, key string) (*model.Config, bool) {
	if c == nil {
		return nil, false
	}
	if v, ok, err := c.entryL1.Peek(ctx, key); err == nil && ok && v != nil {
		c.l1Hits.Add(1)
		observability.Default().CacheTwoLevelHits.WithLabelValues("l1").Inc()
		return v, true
	}
	if v, err := c.entryCache.Get(ctx, key); err == nil && v != nil {
		c.l2Hits.Add(1)
		observability.Default().CacheTwoLevelHits.WithLabelValues("l2").Inc()
		return v, true
	}
	c.misses.Add(1)
	observability.Default().CacheTwoLevelMisses.Inc()
	return nil, false
}

// PutEntry writes a config entry into both L1 and L2 with the given TTL.
func (c *TwoLevelConfigCache) PutEntry(ctx context.Context, key string, cfg *model.Config, ttl time.Duration) error {
	if c == nil || cfg == nil {
		return nil
	}
	return c.entryCache.SetWithTTL(ctx, key, cfg, ttl)
}

// GetList reads a cached []model.Config from L1 -> L2 -> miss.
// Returned slice is an independent clone (CloneOnRead).
func (c *TwoLevelConfigCache) GetList(ctx context.Context, l1 *indexedSliceL1, key string) ([]model.Config, bool) {
	if c == nil {
		return nil, false
	}
	if v, ok := l1.Get(ctx, key); ok {
		c.l1Hits.Add(1)
		observability.Default().CacheTwoLevelHits.WithLabelValues("l1").Inc()
		return v, true
	}
	var raw []model.Config
	found, err := redis.Get(ctx, c.rawRedis, key, &raw)
	if err == nil && found {
		c.l2Hits.Add(1)
		observability.Default().CacheTwoLevelHits.WithLabelValues("l2").Inc()
		l1.Set(ctx, key, raw)
		return raw, true
	}
	c.misses.Add(1)
	observability.Default().CacheTwoLevelMisses.Inc()
	return nil, false
}

// PutList writes []model.Config to L2 and L1.
func (c *TwoLevelConfigCache) PutList(ctx context.Context, l1 *indexedSliceL1, key string, items []model.Config, l2TTL time.Duration) error {
	if c == nil {
		return nil
	}
	if err := redis.Set(ctx, c.rawRedis, key, items, l2TTL); err != nil {
		return err
	}
	l1.Set(ctx, key, items)
	return nil
}

// Invalidate deletes exact keys from L2 and L1, scans & deletes matching L2 patterns
// (bounded SCAN, never KEYS), evicts local L1 keys and prefixes, and broadcasts eviction
// to all peer replicas over Redis Pub/Sub.
func (c *TwoLevelConfigCache) Invalidate(ctx context.Context, exactKeys []string, patterns []string, broadcastKeys []string, broadcastPrefixes []string) {
	if c == nil {
		return
	}
	c.invalidations.Add(1)

	// 1. Remote L2 deletion first (twolevel contract: remote before local).
	for _, key := range exactKeys {
		if err := redis.Delete(ctx, c.rawRedis, key); err != nil {
			twoLevelLog.CtxWarn(ctx, "l2 exact delete failed", "key", key, logx.ErrKey, err)
		}
	}
	for _, pat := range patterns {
		if err := redis.DeleteByPatternScan(ctx, c.rawRedis, pat); err != nil {
			twoLevelLog.CtxWarn(ctx, "l2 scan delete failed", "pattern", pat, logx.ErrKey, err)
		}
	}

	// 2. Local L1 eviction (exact keys + prefixes).
	c.evictLocalKeysAndPrefixes(broadcastKeys, broadcastPrefixes)

	// 3. Broadcast exact key evictions through twolevel.Bus for entryCache subscribers.
	if len(broadcastKeys) > 0 {
		if err := c.entryCache.DelBatch(ctx, broadcastKeys...); err != nil {
			twoLevelLog.CtxWarn(ctx, "twolevel entry DelBatch failed", logx.ErrKey, err)
		}
		c.broadcastsSent.Add(1)
	}

	// 4. Broadcast list/map L1 keys & prefix evictions to peer replicas.
	if len(broadcastPrefixes) > 0 {
		raw, err := json.Marshal(twoLevelEvictMsg{
			Keys:     broadcastKeys,
			Prefixes: broadcastPrefixes,
		})
		if err == nil {
			if pubErr := c.rdbx.Publish(ctx, c.channel, raw).Err(); pubErr != nil {
				twoLevelLog.CtxWarn(ctx, "publish prefix eviction failed", "channel", c.channel, logx.ErrKey, pubErr)
			} else {
				c.broadcastsSent.Add(1)
			}
		}
	}
}

// ResolveScopeID returns the active scopeID for (envKey, pipeKey) from L1 cache
// (zero SQL queries on hit) and coalesces concurrent misses through singleflight.
func (c *TwoLevelConfigCache) ResolveScopeID(
	ctx context.Context,
	envKey, pipeKey string,
	loader func(context.Context) (string, error),
) (string, error) {
	if c == nil || c.scopeL1 == nil {
		return loader(ctx)
	}
	key := scopeBindingCacheKey(envKey, pipeKey)
	if scopeID, ok := c.scopeL1.Get(ctx, key); ok {
		c.l1Hits.Add(1)
		return scopeID, nil
	}
	scopeID, err := c.scopeFlight.Do(ctx, key, func(loadCtx context.Context) (string, error) {
		resolved, loadErr := loader(loadCtx)
		if loadErr != nil {
			return "", loadErr
		}
		c.scopeL1.Set(loadCtx, key, resolved)
		return resolved, nil
	})
	if err != nil {
		return "", err
	}
	return scopeID, nil
}

// InvalidateScopeBindings evicts a specific (envKey, pipeKey) scope binding locally
// and broadcasts the eviction to all peer replicas over Redis Pub/Sub.
func (c *TwoLevelConfigCache) InvalidateScopeBindings(ctx context.Context, envKey, pipeKey string) {
	if c == nil || c.rdbx == nil {
		return
	}
	c.invalidations.Add(1)
	bKey := scopeBindingBroadcastKey(envKey, pipeKey)
	c.evictLocalKeysAndPrefixes([]string{bKey}, nil)
	if raw, err := json.Marshal(twoLevelEvictMsg{Keys: []string{bKey}}); err == nil {
		if pubErr := c.rdbx.Publish(ctx, c.channel, raw).Err(); pubErr != nil {
			twoLevelLog.CtxWarn(ctx, "publish scope binding eviction failed", "channel", c.channel, logx.ErrKey, pubErr)
		} else {
			c.broadcastsSent.Add(1)
		}
	}
}

// InvalidateEnvBindings evicts all cached scope bindings belonging to envKey locally
// and broadcasts prefix eviction to all peer replicas over Redis Pub/Sub.
func (c *TwoLevelConfigCache) InvalidateEnvBindings(ctx context.Context, envKey string) {
	if c == nil || c.rdbx == nil {
		return
	}
	c.invalidations.Add(1)
	bPfx := scopeBindingBroadcastPrefix(envKey)
	c.evictLocalKeysAndPrefixes(nil, []string{bPfx})
	if raw, err := json.Marshal(twoLevelEvictMsg{Prefixes: []string{bPfx}}); err == nil {
		if pubErr := c.rdbx.Publish(ctx, c.channel, raw).Err(); pubErr != nil {
			twoLevelLog.CtxWarn(ctx, "publish env scope binding eviction failed", "channel", c.channel, logx.ErrKey, pubErr)
		} else {
			c.broadcastsSent.Add(1)
		}
	}
}

func (c *TwoLevelConfigCache) evictLocalKeysAndPrefixes(keys []string, prefixes []string) {
	if c == nil {
		return
	}
	var listMapKeys []string
	for _, k := range keys {
		if strings.HasPrefix(k, scopeBindingPrefix) {
			if c.scopeL1 != nil {
				if n := c.scopeL1.DelKey(strings.TrimPrefix(k, scopeBindingPrefix)); n > 0 {
					c.evictions.Add(uint64(n))
					observability.Default().CacheTwoLevelEvictions.Add(float64(n))
				}
			}
			continue
		}
		listMapKeys = append(listMapKeys, k)
	}
	var listMapPrefixes []string
	for _, pfx := range prefixes {
		if strings.HasPrefix(pfx, scopeBindingPrefix) {
			if c.scopeL1 != nil {
				if n := c.scopeL1.EvictPrefix(strings.TrimPrefix(pfx, scopeBindingPrefix)); n > 0 {
					c.evictions.Add(uint64(n))
					observability.Default().CacheTwoLevelEvictions.Add(float64(n))
				}
			}
			continue
		}
		listMapPrefixes = append(listMapPrefixes, pfx)
	}
	if n := c.listL1.DelKeys(listMapKeys) + c.mapL1.DelKeys(listMapKeys); n > 0 {
		c.evictions.Add(uint64(n))
		observability.Default().CacheTwoLevelEvictions.Add(float64(n))
	}
	if n := c.listL1.EvictPrefixes(listMapPrefixes) + c.mapL1.EvictPrefixes(listMapPrefixes); n > 0 {
		c.evictions.Add(uint64(n))
		observability.Default().CacheTwoLevelEvictions.Add(float64(n))
	}
}

// Close stops Pub/Sub subscriptions and closes all L1 caches idempotently.
// Callers MUST invoke Close BEFORE closing the underlying Redis client (twolevel close-order contract).
func (c *TwoLevelConfigCache) Close(ctx context.Context) error {
	if c == nil {
		return nil
	}
	var closeErr error
	c.closeOnce.Do(func() {
		c.subMu.Lock()
		cancel := c.subCancel
		c.subMu.Unlock()
		if cancel != nil {
			cancel()
		}
		if c.subDone != nil {
			select {
			case <-c.subDone:
			case <-time.After(2 * time.Second):
			}
		}
		if err := c.entryCache.Close(ctx); err != nil {
			closeErr = err
		}
		_ = c.listL1.Close(ctx)
		_ = c.mapL1.Close(ctx)
		if c.scopeL1 != nil {
			_ = c.scopeL1.Close(ctx)
		}
	})
	return closeErr
}
