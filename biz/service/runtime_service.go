package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path"
	"regexp"
	"strings"

	"github.com/yi-nology/rainbow_bridge/biz/model/common"
	"github.com/yi-nology/rainbow_bridge/biz/model/runtime"
)

// --------------------- Runtime operations ---------------------

// GetRuntimeOverview returns all active environments and their active pipelines in two queries.
func (s *Service) GetRuntimeOverview(ctx context.Context) (*runtime.RuntimeOverviewResponse, error) {
	isActive := true
	envs, err := s.logic.environmentDAO.List(ctx, s.logic.db, &isActive, 0, 0)
	if err != nil {
		return nil, err
	}
	allPipelines, err := s.logic.pipelineDAO.ListAllActive(ctx, s.logic.db, &isActive)
	if err != nil {
		return nil, err
	}
	byEnvID := make(map[string][]*runtime.PipelineOverview, len(envs))
	for _, pl := range allPipelines {
		byEnvID[pl.EnvironmentID] = append(byEnvID[pl.EnvironmentID], &runtime.PipelineOverview{
			ScopeId:       pl.ScopeID,
			EnvironmentId: pl.EnvironmentID,
			PipelineKey:   pl.PipelineKey,
			PipelineName:  pl.PipelineName,
			// 公开 overview 链路也带上管理端配置的排序语义,消费端无需管理员凭据即可还原顺序。
			SortOrder: int32(pl.SortOrder), // #nosec G115 -- sort order is a small non-negative int
		})
	}

	var envOverviews []*runtime.EnvironmentOverview
	for _, env := range envs {
		envOverviews = append(envOverviews, &runtime.EnvironmentOverview{
			EnvironmentId:   env.EnvironmentID,
			EnvironmentKey:  env.EnvironmentKey,
			EnvironmentName: env.EnvironmentName,
			Pipelines:       byEnvID[env.EnvironmentID],
			SortOrder:       int32(env.SortOrder), // #nosec G115 -- sort order is a small non-negative int
		})
	}

	return &runtime.RuntimeOverviewResponse{
		Code: 200,
		Msg:  "OK",
		Data: &runtime.RuntimeOverviewData{
			Total: int32(len(envOverviews)), // #nosec G115 -- count will not exceed int32
			List:  envOverviews,
		},
	}, nil
}

// RuntimeOverviewETag builds a deterministic strong ETag for /api/v1/runtime/overview.
func RuntimeOverviewETag(resp *runtime.RuntimeOverviewResponse) string {
	if resp == nil || resp.Data == nil {
		return `"empty"`
	}
	h := sha256.New()
	for _, env := range resp.Data.List {
		if env == nil {
			continue
		}
		_, _ = fmt.Fprintf(h, "e:%s:%s:%d|", env.EnvironmentId, env.EnvironmentKey, env.SortOrder)
		for _, pl := range env.Pipelines {
			if pl == nil {
				continue
			}
			_, _ = fmt.Fprintf(h, "p:%s:%s:%d|", pl.ScopeId, pl.PipelineKey, pl.SortOrder)
		}
	}
	return `"` + hex.EncodeToString(h.Sum(nil))[:32] + `"`
}

func extractAssetIDsFromCommonConfigs(configs []*common.ResourceConfig) []string {
	var ids []string
	for _, cfg := range configs {
		if cfg == nil {
			continue
		}
		for _, rx := range []*regexp.Regexp{assetRefRegexp, fileURLRefRegexp} {
			matches := rx.FindAllStringSubmatch(cfg.Content, -1)
			for _, match := range matches {
				if len(match) >= 2 {
					ids = append(ids, match[1])
				}
			}
		}
	}
	return ids
}

// buildFilesPrefix constructs the files directory prefix based on basePath.
// Examples:
//
//	basePath="" -> "asset/file"
//	basePath="/rainbow-bridge" -> "rainbow-bridge/api/v1/asset/file"
func buildFilesPrefix(basePath string) string {
	if basePath == "" {
		return path.Join("api", "v1", "asset", "file")
	}
	// 移除前导的 /
	cleanBase := strings.TrimPrefix(basePath, "/")
	return path.Join(cleanBase, "api", "v1", "asset", "file")
}
