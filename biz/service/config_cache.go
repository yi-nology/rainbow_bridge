package service

import (
	"context"
	"fmt"
	"strings"
	"time"

	configdb "github.com/yi-nology/rainbow_bridge/biz/dal/db"
	"github.com/yi-nology/rainbow_bridge/biz/dal/model"
	"github.com/yi-nology/rainbow_bridge/pkg/redis"
)

var configCacheGlobEscaper = strings.NewReplacer("\\", "\\\\", "*", "\\*", "?", "\\?", "[", "\\[", "]", "\\]")

func (l *Logic) activeScopeID(ctx context.Context, environmentKey, pipelineKey string) (string, error) {
	if l.cache == nil {
		return configdb.ActiveScopeID(ctx, l.db, environmentKey, pipelineKey)
	}
	return l.cache.ResolveScopeID(ctx, environmentKey, pipelineKey, func(loadCtx context.Context) (string, error) {
		return configdb.ActiveScopeID(loadCtx, l.db, environmentKey, pipelineKey)
	})
}

func (l *Logic) invalidateScopeBinding(ctx context.Context, environmentKey, pipelineKey string) {
	if l == nil || l.cache == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	l.cache.InvalidateScopeBindings(ctx, environmentKey, pipelineKey)
}

func (l *Logic) invalidateEnvBindings(ctx context.Context, environmentKey string) {
	if l == nil || l.cache == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	l.cache.InvalidateEnvBindings(ctx, environmentKey)
}

// Shared by ordinary config writes and committed imports. Cache errors cannot
// undo a successful database write.
func (l *Logic) invalidateConfigCaches(ctx context.Context, configs []model.Config) {
	if l.redisClient == nil || len(configs) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	scopes := make(map[[2]string]bool)
	identities := make(map[string]bool)
	exactKeys := make([]string, 0, len(configs)*3+4)
	patterns := make([]string, 0, len(configs)+2)
	broadcastPrefixes := make([]string, 0, len(identities)+len(scopes))

	for _, cfg := range configs {
		// Writers pass the identity captured inside their transaction. Never
		// resolve a missing ID by a business key after commit: it may be a new generation.
		if cfg.ScopeID == "" {
			configLog.CtxWarn(ctx, "config write committed; cache invalidation missing scope identity", "resource_key", cfg.ResourceKey)
		} else {
			identities[cfg.ScopeID] = true
			exactKeys = append(exactKeys, redis.GenerateScopedConfigKey(cfg.ScopeID, cfg.ResourceKey))
		}
		exactKeys = append(exactKeys,
			redis.GenerateConfigKey(cfg.EnvironmentKey, cfg.PipelineKey, cfg.ResourceKey),
			fmt.Sprintf("rainbow_bridge:config:key:%s", cfg.ResourceKey),
		)
		scopes[[2]string{cfg.EnvironmentKey, cfg.PipelineKey}] = true
	}
	for scopeID := range identities {
		listPfx := redis.GenerateScopedConfigListPrefix(scopeID)
		patterns = append(patterns, configCacheGlobEscaper.Replace(listPfx)+":*")
		exactKeys = append(exactKeys, redis.GenerateScopedConfigMapKey(scopeID))
		broadcastPrefixes = append(broadcastPrefixes, listPfx+":", redis.GenerateScopedConfigMapKey(scopeID))
	}
	for scope := range scopes {
		listPfx := fmt.Sprintf("rainbow_bridge:config:list:%s:%s:", configCacheGlobEscaper.Replace(scope[0]), configCacheGlobEscaper.Replace(scope[1]))
		patterns = append(patterns, listPfx+"*")
		mapKey := redis.GenerateConfigMapKey(scope[0], scope[1])
		exactKeys = append(exactKeys, mapKey)
		broadcastPrefixes = append(broadcastPrefixes, listPfx, mapKey)
	}

	if l.cache != nil {
		l.cache.Invalidate(ctx, exactKeys, patterns, exactKeys, broadcastPrefixes)
		return
	}

	for _, key := range exactKeys {
		if err := redis.Delete(ctx, l.redisClient, key); err != nil {
			configLog.CtxWarn(ctx, "config write committed; cache invalidation failed", "key", key, "err", err)
		}
	}
	for _, pattern := range patterns {
		if err := redis.DeleteByPatternScan(ctx, l.redisClient, pattern); err != nil {
			configLog.CtxWarn(ctx, "config write committed; cache invalidation failed", "pattern", pattern, "err", err)
		}
	}
}

// invalidateScopeCaches drops every cached view of a deleted generation.
// Old key-based keys are removed too so a recreated same-key scope cannot be
// served a cached predecessor response.
func (l *Logic) invalidateScopeCaches(ctx context.Context, scopeID, environmentKey, pipelineKey string) {
	if l.redisClient == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	listScopedPfx := redis.GenerateScopedConfigListPrefix(scopeID) + ":"
	listEnvPfx := configCacheGlobEscaper.Replace(redis.GenerateConfigListKey(environmentKey, pipelineKey)) + ":"
	patterns := []string{
		listScopedPfx + "*",
		redis.GenerateScopedConfigKey(scopeID, "*"),
		listEnvPfx + "*",
		fmt.Sprintf("rainbow_bridge:config:%s:%s:*",
			configCacheGlobEscaper.Replace(environmentKey), configCacheGlobEscaper.Replace(pipelineKey)),
	}
	exactKeys := []string{
		redis.GenerateScopedConfigMapKey(scopeID),
		redis.GenerateConfigMapKey(environmentKey, pipelineKey),
	}
	broadcastPrefixes := []string{
		listScopedPfx,
		redis.GenerateScopedConfigMapKey(scopeID),
		listEnvPfx,
		redis.GenerateConfigMapKey(environmentKey, pipelineKey),
	}
	if l.cache != nil {
		l.cache.Invalidate(ctx, exactKeys, patterns, exactKeys, broadcastPrefixes)
		l.cache.InvalidateScopeBindings(ctx, environmentKey, pipelineKey)
		return
	}
	for _, pattern := range patterns {
		// Same bounded-SCAN discipline as invalidateConfigCaches: the Redis
		// instance is shared, so a blocking KEYS sweep here would stall every
		// instance for the whole keyspace (see redis.DeleteByPatternScan).
		if err := redis.DeleteByPatternScan(ctx, l.redisClient, pattern); err != nil {
			configLog.CtxWarn(ctx, "scope delete committed; cache invalidation failed", "pattern", pattern, "err", err)
		}
	}
	for _, key := range exactKeys {
		if err := redis.Delete(ctx, l.redisClient, key); err != nil {
			configLog.CtxWarn(ctx, "scope delete committed; cache invalidation failed", "key", key, "err", err)
		}
	}
}
