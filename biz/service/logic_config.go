package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/oekit/concurrency/singleflight"
	"github.com/oekit/logx"
	configdb "github.com/yi-nology/rainbow_bridge/biz/dal/db"
	"github.com/yi-nology/rainbow_bridge/biz/dal/model"
	"github.com/yi-nology/rainbow_bridge/pkg/common"
	"github.com/yi-nology/rainbow_bridge/pkg/redis"

	"gorm.io/gorm"
)

var (
	configLog      = logx.Delegating("service/config")
	configMapFlight singleflight.Flight[[]model.Config]
)

// --------------------- Config Operations ---------------------

func (l *Logic) AddConfig(ctx context.Context, cfg *model.Config) error {
	if cfg == nil {
		return nil
	}
	normalizeConfigPayload(cfg)
	if err := l.validateConfigContent(ctx, cfg); err != nil {
		return err
	}
	if cfg.ScopeID == "" {
		scopeID, err := configdb.ActiveScopeID(ctx, l.db, cfg.EnvironmentKey, cfg.PipelineKey)
		if err != nil {
			return err
		}
		cfg.ScopeID = scopeID
	}
	if cfg.Alias != "" {
		existing, err := l.configDAO.GetByAliasInScope(ctx, l.db, cfg.ScopeID, cfg.Alias)
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if existing != nil {
			return ErrConfigAliasExists
		}
	}
	return l.configDAO.Create(ctx, l.db, cfg)
}

func (l *Logic) UpdateConfig(ctx context.Context, cfg *model.Config, expected string) error {
	if !configdb.ValidEditRevision(expected) {
		return configdb.ErrEditRevisionInvalid
	}
	if cfg == nil {
		return errors.New("config payload required")
	}
	if err := l.checkEditBaseline(ctx, cfg, expected); err != nil {
		return err
	}
	return l.writeConfig(ctx, cfg, expected)
}

func (l *Logic) checkEditBaseline(ctx context.Context, cfg *model.Config, expected string) error {
	scopeID := cfg.ScopeID
	if scopeID == "" {
		resolved, err := configdb.ActiveScopeID(ctx, l.db, cfg.EnvironmentKey, cfg.PipelineKey)
		if err != nil {
			return err
		}
		scopeID = resolved
		cfg.ScopeID = scopeID
	}
	current, err := l.configDAO.GetByScopeAndResourceKey(ctx, l.db, scopeID, cfg.ResourceKey)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return configdb.ErrEditTargetNotFound
	}
	if err != nil {
		return err
	}
	if current.EditRevision != expected {
		return configdb.ErrEditConflict
	}
	return nil
}

// overwriteConfig is reserved for explicit migration writes.
func (l *Logic) overwriteConfig(ctx context.Context, cfg *model.Config) error {
	return l.writeConfig(ctx, cfg, "")
}

func (l *Logic) writeConfig(ctx context.Context, cfg *model.Config, expected string) error {
	normalizeConfigPayload(cfg)
	if err := l.validateConfigContent(ctx, cfg); err != nil {
		return err
	}
	if expected != "" {
		return l.configDAO.UpdateIfRevision(ctx, l.db, cfg, expected)
	}
	return l.configDAO.OverwriteByEnvironmentAndPipeline(ctx, l.db, cfg.EnvironmentKey, cfg.PipelineKey, cfg)
}

func (l *Logic) DeleteConfig(ctx context.Context, environmentKey, pipelineKey, resourceKey string) error {
	scopeID, err := configdb.ActiveScopeID(ctx, l.db, environmentKey, pipelineKey)
	if err != nil {
		return err
	}
	if _, err := l.configDAO.GetByScopeAndResourceKey(ctx, l.db, scopeID, resourceKey); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrResourceNotFound
		}
		return err
	}
	return l.configDAO.DeleteByScopeAndResourceKey(ctx, l.db, scopeID, resourceKey)
}

func (l *Logic) GetConfig(ctx context.Context, environmentKey, pipelineKey, resourceKey string) (*model.Config, error) {
	scopeID, err := configdb.ActiveScopeID(ctx, l.db, environmentKey, pipelineKey)
	if err != nil {
		return nil, err
	}
	cacheKey := redis.GenerateScopedConfigKey(scopeID, resourceKey)
	var cachedConfig model.Config
	found, err := redis.Get(ctx, l.redisClient, cacheKey, &cachedConfig)
	if err == nil && found && configdb.ValidEditRevision(cachedConfig.EditRevision) {
		return &cachedConfig, nil
	}
	cfg, err := l.configDAO.GetByScopeAndResourceKey(ctx, l.db, scopeID, resourceKey)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrResourceNotFound
	}
	if err != nil {
		return nil, err
	}
	cfg.ScopeID = scopeID
	if err := redis.Set(ctx, l.redisClient, cacheKey, cfg, time.Hour); err != nil {
		configLog.CtxWarn(ctx, "failed to cache config", "key", cacheKey, logx.ErrKey, err)
	}
	return cfg, nil
}

func (l *Logic) ListConfigs(ctx context.Context, environmentKey, pipelineKey, minVersion, maxVersion, resourceType string, latestOnly bool) ([]model.Config, error) {
	scopeID, err := configdb.ActiveScopeID(ctx, l.db, environmentKey, pipelineKey)
	if err != nil {
		return nil, err
	}
	cacheKey := fmt.Sprintf("%s:%s:%s:%s:%t", redis.GenerateScopedConfigListPrefix(scopeID),
		minVersion, maxVersion, resourceType, latestOnly)
	var cachedConfigs []model.Config
	found, err := redis.Get(ctx, l.redisClient, cacheKey, &cachedConfigs)
	if err == nil && found && validConfigRevisions(cachedConfigs) {
		return cachedConfigs, nil
	}
	var configs []model.Config
	if latestOnly {
		configs, err = l.configDAO.ListLatestByScope(ctx, l.db, scopeID)
	} else {
		configs, err = l.configDAO.ListByScopeWithFilter(ctx, l.db, scopeID, resourceType, 0, 0)
	}
	if err != nil {
		return nil, err
	}
	for i := range configs {
		configs[i].ScopeID = scopeID
	}
	if err := redis.Set(ctx, l.redisClient, cacheKey, configs, 30*time.Minute); err != nil {
		configLog.CtxWarn(ctx, "failed to cache config list", "key", cacheKey, logx.ErrKey, err)
	}
	return configs, nil
}

// ListConfigsAsMap returns alias -> content for the scope.
// Security invariant: Redis caches the raw unfiltered []model.Config slice under scopeID
// (never a caller-filtered map) and coalesces concurrent misses via singleflight;
// is_perm filtering is applied per request after cache resolution to prevent cross-user cache poisoning.
func (l *Logic) ListConfigsAsMap(ctx context.Context, environmentKey, pipelineKey string) (map[string]any, error) {
	scopeID, err := configdb.ActiveScopeID(ctx, l.db, environmentKey, pipelineKey)
	if err != nil {
		return nil, err
	}
	cacheKey := redis.GenerateScopedConfigMapKey(scopeID)
	loadScopeConfigs := func(loadCtx context.Context) ([]model.Config, error) {
		var raw []model.Config
		found, cacheErr := redis.Get(loadCtx, l.redisClient, cacheKey, &raw)
		if cacheErr == nil && found {
			return raw, nil
		}
		data, dbErr := l.configDAO.ListByScopeWithFilter(loadCtx, l.db, scopeID, "", 0, 0)
		if dbErr != nil {
			return nil, dbErr
		}
		if err := redis.Set(context.WithoutCancel(loadCtx), l.redisClient, cacheKey, data, time.Hour); err != nil {
			configLog.CtxWarn(loadCtx, "failed to cache raw config list", "key", cacheKey, logx.ErrKey, err)
		}
		return data, nil
	}

	var data []model.Config
	if l.redisClient != nil {
		data, err = configMapFlight.Do(ctx, cacheKey, loadScopeConfigs)
	} else {
		data, err = loadScopeConfigs(ctx)
	}
	if err != nil {
		return nil, err
	}

	_, hasAdmin := AdminIdentityFrom(ctx)
	userID, hasUser := common.GetUserID(ctx)
	privileged := hasAdmin || (hasUser && userID > 0)

	result := make(map[string]any, len(data))
	for _, res := range data {
		if res.IsPerm && !privileged {
			continue
		}
		result[res.Alias] = res.Content
	}
	return result, nil
}

func (l *Logic) ExportConfigs(ctx context.Context, environmentKey, pipelineKey string) ([]model.Config, error) {
	scopeID, err := configdb.ActiveScopeID(ctx, l.db, environmentKey, pipelineKey)
	if err != nil {
		return nil, err
	}
	data, err := l.configDAO.ListByScopeWithFilter(ctx, l.db, scopeID, "", 0, 0)
	if err != nil {
		return nil, err
	}
	for i := range data {
		data[i].ResourceKey = ""
		data[i].ScopeID = scopeID
	}
	return data, nil
}

func (l *Logic) ListBusinessKeys(ctx context.Context) ([]string, error) {
	return []string{}, errors.New("business_key is deprecated")
}

func validConfigRevisions(configs []model.Config) bool {
	for _, cfg := range configs {
		if !configdb.ValidEditRevision(cfg.EditRevision) {
			return false
		}
	}
	return true
}