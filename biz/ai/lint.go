package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"github.com/oekit/pkg/errors"
	pbcommon "github.com/yi-nology/rainbow_bridge/biz/model/common"
	"github.com/yi-nology/rainbow_bridge/biz/service"
)

var (
	hexColorPattern = regexp.MustCompile(`^#([0-9a-fA-F]{3}|[0-9a-fA-F]{4}|[0-9a-fA-F]{6}|[0-9a-fA-F]{8})$`)
	assetURIPattern = regexp.MustCompile(`asset://([a-zA-Z0-9\-]+)`)
)

// ConfigPatch represents an approved draft change staged by a release_review workflow after human approval.
type ConfigPatch struct {
	Alias   string `json:"alias"`
	Name    string `json:"name"`
	Type    string `json:"type"`
	Content string `json:"content"`
	Remark  string `json:"remark,omitempty"`
}

// DiffEntry is a normalized change item used by both linting, AI review, and drift diagnosis.
type DiffEntry struct {
	Alias       string `json:"alias"`
	ChangeType  string `json:"change_type"` // added, modified, deleted, unchanged
	BeforeType  string `json:"before_type,omitempty"`
	AfterType   string `json:"after_type,omitempty"`
	BeforeValue string `json:"before_value,omitempty"`
	AfterValue  string `json:"after_value,omitempty"`
}

// LintConfigEntries runs deterministic static checks over a set of diff entries or draft patches.
func LintConfigEntries(entries []DiffEntry) ReviewReport {
	report := ReviewReport{
		Mode:        "deterministic",
		RiskLevel:   "low",
		Recommended: "approve",
		Findings:    make([]ReviewFinding, 0),
	}

	for _, entry := range entries {
		if entry.ChangeType == "deleted" {
			report.Findings = append(report.Findings, ReviewFinding{
				Severity:   "warning",
				Category:   "schema",
				Alias:      entry.Alias,
				Message:    fmt.Sprintf("配置项 %q 将被删除，请确认下游业务已停止读取", entry.Alias),
				Suggestion: "确认业务客户端未依赖此 alias，或先保留一个过渡版本再清理。",
			})
			continue
		}

		val := entry.AfterValue
		typ := strings.ToLower(strings.TrimSpace(entry.AfterType))
		if typ == "" {
			typ = "text"
		}

		if strings.TrimSpace(entry.Alias) == "" {
			report.Findings = append(report.Findings, ReviewFinding{
				Severity:   "critical",
				Category:   "schema",
				Alias:      entry.Alias,
				Message:    "配置项 alias 为空，将导致运行时映射冲突",
				Suggestion: "提供非空、稳定的配置 alias。",
			})
		}

		if len(val) > 64*1024 {
			report.Findings = append(report.Findings, ReviewFinding{
				Severity:   "warning",
				Category:   "payload",
				Alias:      entry.Alias,
				Message:    fmt.Sprintf("配置项 %q 内容达到 %d 字节，可能拖慢运行时分发", entry.Alias, len(val)),
				Suggestion: "建议将大文件迁移至资源库（asset://）引用。",
			})
		}

		switch typ {
		case "json", "config":
			trimmed := strings.TrimSpace(val)
			if trimmed != "" {
				var parsed any
				if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
					report.Findings = append(report.Findings, ReviewFinding{
						Severity:   "critical",
						Category:   "schema",
						Alias:      entry.Alias,
						Message:    fmt.Sprintf("JSON 配置解析失败: %v", err),
						Suggestion: "修复 JSON 语法错误后再发布。",
					})
				}
			}
		case "color":
			trimmed := strings.TrimSpace(val)
			if trimmed != "" && !hexColorPattern.MatchString(trimmed) {
				report.Findings = append(report.Findings, ReviewFinding{
					Severity:   "warning",
					Category:   "schema",
					Alias:      entry.Alias,
					Message:    fmt.Sprintf("颜色值 %q 不是标准 HEX 色值（如 #FF7F00）", trimmed),
					Suggestion: "使用 #RGB、#RRGGBB 或 #RRGGBBAA 格式。",
				})
			}
		case "int", "integer":
			trimmed := strings.TrimSpace(val)
			if trimmed != "" {
				var v int64
				if err := json.Unmarshal([]byte(trimmed), &v); err != nil {
					report.Findings = append(report.Findings, ReviewFinding{
						Severity:   "critical",
						Category:   "schema",
						Alias:      entry.Alias,
						Message:    fmt.Sprintf("整数配置值 %q 无法解析为整数", trimmed),
						Suggestion: "填写合法 64 位整数字面量。",
					})
				}
			}
		case "float", "decimal", "number":
			trimmed := strings.TrimSpace(val)
			if trimmed != "" {
				var v float64
				if err := json.Unmarshal([]byte(trimmed), &v); err != nil {
					report.Findings = append(report.Findings, ReviewFinding{
						Severity:   "critical",
						Category:   "schema",
						Alias:      entry.Alias,
						Message:    fmt.Sprintf("数值配置值 %q 无法解析为浮点数", trimmed),
						Suggestion: "填写合法数字字面量。",
					})
				}
			}
		case "web_link", "weblink":
			var link struct {
				URL   string `json:"url"`
				Token string `json:"token"`
			}
			if err := json.Unmarshal([]byte(val), &link); err != nil {
				report.Findings = append(report.Findings, ReviewFinding{
					Severity:   "critical",
					Category:   "schema",
					Alias:      entry.Alias,
					Message:    "web_link 配置不是合法 JSON",
					Suggestion: "检查 web_link 结构的 JSON 合法性。",
				})
			} else {
				if strings.TrimSpace(link.URL) != "" {
					parsed, err := url.Parse(link.URL)
					if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
						report.Findings = append(report.Findings, ReviewFinding{
							Severity:   "critical",
							Category:   "security",
							Alias:      entry.Alias,
							Message:    fmt.Sprintf("web_link URL %q 缺少合法 http/https 协议", link.URL),
							Suggestion: "仅允许 http:// 或 https:// 链接。",
						})
					} else if parsed.Scheme == "http" {
						report.Findings = append(report.Findings, ReviewFinding{
							Severity:   "warning",
							Category:   "security",
							Alias:      entry.Alias,
							Message:    "web_link 使用明文 HTTP，生产环境建议切换 HTTPS",
							Suggestion: "使用 https:// 端点。",
						})
					}
				}
			}
		}

		if refs := assetURIPattern.FindAllStringSubmatch(val, -1); len(refs) > 0 {
			report.Findings = append(report.Findings, ReviewFinding{
				Severity:   "info",
				Category:   "asset_ref",
				Alias:      entry.Alias,
				Message:    fmt.Sprintf("检测到 %d 个受管资源引用（asset://），发布快照将自动固定对应资源版本", len(refs)),
			})
		}
	}

	// Aggregate worst severity
	criticalCount, warnCount := 0, 0
	for _, f := range report.Findings {
		switch f.Severity {
		case "critical":
			criticalCount++
		case "warning":
			warnCount++
		}
	}
	switch {
	case criticalCount > 0:
		report.RiskLevel = "critical"
		report.Recommended = "block"
		report.Summary = fmt.Sprintf("静态质检发现 %d 个阻断级问题与 %d 个警告，建议修复后再审批落稿", criticalCount, warnCount)
	case warnCount > 0:
		report.RiskLevel = "medium"
		report.Recommended = "review_closely"
		report.Summary = fmt.Sprintf("静态质检通过基础校验，发现 %d 个需人工确认的告警项", warnCount)
	default:
		report.RiskLevel = "low"
		report.Recommended = "approve"
		report.Summary = fmt.Sprintf("静态质检通过（%d 项变更未检出阻断风险）", len(entries))
	}
	return report
}

func lintExistingConfigs(configs []*pbcommon.ResourceConfig) ReviewReport {
	entries := make([]DiffEntry, 0, len(configs))
	for _, cfg := range configs {
		if cfg == nil {
			continue
		}
		entries = append(entries, DiffEntry{
			Alias:      cfg.Alias,
			ChangeType: "unchanged",
			AfterType:  cfg.Type,
			AfterValue: cfg.Content,
		})
	}
	return LintConfigEntries(entries)
}

func extractDiffEntriesFromServiceCompare(cmp *service.ReleaseCompareResult) []DiffEntry {
	if cmp == nil || len(cmp.Items) == 0 {
		return []DiffEntry{}
	}
	entries := make([]DiffEntry, 0, len(cmp.Items))
	for _, item := range cmp.Items {
		ct := strings.ToLower(strings.TrimSpace(item.ChangeType))
		if ct == "unchanged" || ct == "" {
			continue
		}
		alias := item.ResourceKey
		beforeType, afterType := "", ""
		if item.Before != nil {
			if item.Before.Alias != "" {
				alias = item.Before.Alias
			}
			beforeType = item.Before.Type
		}
		if item.After != nil {
			if item.After.Alias != "" {
				alias = item.After.Alias
			}
			afterType = item.After.Type
		}
		entries = append(entries, DiffEntry{
			Alias:      alias,
			ChangeType: ct,
			BeforeType: beforeType,
			AfterType:  afterType,
		})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Alias < entries[j].Alias })
	return entries
}

// applyApprovedPatch writes an approved config patch into the scope working area using the Service write gate.
func applyApprovedPatch(ctx context.Context, svc *service.Service, envKey, pipeKey string, patch ConfigPatch) (string, error) {
	if svc == nil {
		return "", errors.New("service not initialized")
	}
	alias := strings.TrimSpace(patch.Alias)
	if alias == "" {
		return "", errors.New("patch alias is required")
	}
	cfgType := strings.TrimSpace(patch.Type)
	if cfgType == "" {
		cfgType = "text"
	}
	cfgName := strings.TrimSpace(patch.Name)
	if cfgName == "" {
		cfgName = alias
	}
	adminCtx := service.WithAdminIdentity(ctx, service.AnonymousAdmin())
	existing, err := svc.GetConfigDetail(adminCtx, envKey, pipeKey, alias)
	if err != nil {
		// Fallback lookup by alias in case resource_key differs from alias
		if list, listErr := svc.ListConfigs(adminCtx, envKey, pipeKey, "", "", "", false); listErr == nil {
			for _, item := range list {
				if item != nil && strings.EqualFold(item.Alias, alias) {
					existing = item
					err = nil
					break
				}
			}
		}
	}
	if err != nil {
		// Create new config in draft working area
		req := &pbcommon.ResourceConfig{
			EnvironmentKey: envKey,
			PipelineKey:    pipeKey,
			Alias:          alias,
			Name:           cfgName,
			Type:           cfgType,
			Content:        patch.Content,
			Remark:         patch.Remark,
		}
		if _, createErr := svc.AddConfigWithIdentity(adminCtx, req, ""); createErr != nil {
			return "", errors.Wrap(createErr, "add approved config patch", "alias", alias)
		}
		return "created:" + alias, nil
	}
	// Update existing config in draft working area (optimistic edit revision preserved)
	req := &pbcommon.ResourceConfig{
		ResourceKey:    existing.ResourceKey,
		EnvironmentKey: envKey,
		PipelineKey:    pipeKey,
		Alias:          alias,
		Name:           cfgName,
		Type:           cfgType,
		Content:        patch.Content,
		Remark:         patch.Remark,
	}
	if _, updateErr := svc.UpdateConfigWithIdentity(adminCtx, req, existing.EditRevision, ""); updateErr != nil {
		return "", errors.Wrap(updateErr, "update approved config patch", "alias", alias)
	}
	return "updated:" + alias, nil
}
