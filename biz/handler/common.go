package handler

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
	pkgerrors "github.com/oekit/pkg/errors"
	"github.com/yi-nology/rainbow_bridge/biz/model/common"
	"github.com/yi-nology/rainbow_bridge/biz/model/transfer"
	pkgcommon "github.com/yi-nology/rainbow_bridge/pkg/common"
	pkgconfig "github.com/yi-nology/rainbow_bridge/pkg/config"
)

// Upload constraints
const (
	MaxUploadSize       = 10 * 1024 * 1024  // 10MB
	MaxTransferArchive  = 256 * 1024 * 1024 // 256MB hard cap for transfer archive uploads
	MaxStrictJSONBody   = 4 * 1024 * 1024   // 4MB strict JSON request body cap
)

// AllowedMimeTypes defines the single-source whitelist of allowed MIME types for uploads.
var AllowedMimeTypes = buildAllowedMimeTypeSet()

func buildAllowedMimeTypeSet() map[string]bool {
	types := pkgconfig.DefaultAllowedMIMETypes()
	m := make(map[string]bool, len(types))
	for _, t := range types {
		m[t] = true
	}
	return m
}

// ReadBoundedAll reads up to maxBytes from r and fails closed if the payload exceeds maxBytes.
func ReadBoundedAll(r io.Reader, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = MaxTransferArchive
	}
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, pkgerrors.Newf("upload exceeds maximum allowed size of %d bytes", maxBytes)
	}
	return data, nil
}

// DecodeJSONStrict reads a bounded JSON request body, rejects unknown fields,
// and rejects trailing tokens after the first JSON value.
func DecodeJSONStrict(c *app.RequestContext, dst any, maxBytes int64) error {
	if maxBytes <= 0 {
		maxBytes = MaxStrictJSONBody
	}
	body := c.Request.Body()
	if int64(len(body)) > maxBytes {
		return pkgerrors.Newf("request body exceeds maximum allowed size of %d bytes", maxBytes)
	}
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return pkgerrors.Wrap(err, "invalid json body")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return pkgerrors.New("request body must contain a single JSON object")
	}
	return nil
}

// EnrichContext propagates safe client metadata (X-Client-Version / client_version).
// Unauthenticated X-User-Id headers are intentionally ignored to prevent identity spoofing.
func EnrichContext(ctx context.Context, c *app.RequestContext) context.Context {
	clientVersion := string(c.GetHeader("X-Client-Version"))
	if clientVersion == "" {
		clientVersion = c.Query("client_version")
	}
	if clientVersion != "" {
		ctx = pkgcommon.ContextWithClientVersion(ctx, clientVersion)
	}
	return ctx
}

func WriteBadRequest(c *app.RequestContext, err error) {
	c.JSON(consts.StatusOK, pkgcommon.CommonResponse{
		Code:  consts.StatusBadRequest,
		Msg:   err.Error(),
		Error: err.Error(),
	})
}

func WriteInternalError(c *app.RequestContext, err error) {
	c.JSON(consts.StatusOK, pkgcommon.CommonResponse{
		Code:  consts.StatusInternalServerError,
		Msg:   "internal error",
		Error: err.Error(),
	})
}

func WriteNotFound(c *app.RequestContext, err error) {
	c.JSON(consts.StatusOK, pkgcommon.CommonResponse{
		Code:  consts.StatusNotFound,
		Msg:   err.Error(),
		Error: err.Error(),
	})
}

// --------------------- Response helpers ---------------------

// Response type for config operations
type ConfigOperateResponse struct {
	Code   int32                  `json:"code"`
	Msg    string                 `json:"msg,omitempty"`
	Error  string                 `json:"error,omitempty"`
	Config *common.ResourceConfig `json:"config,omitempty"`
}

func RespondConfig(c *app.RequestContext, cfg *common.ResourceConfig) {
	c.JSON(consts.StatusOK, &ConfigOperateResponse{
		Code:   consts.StatusOK,
		Msg:    http.StatusText(consts.StatusOK),
		Config: cfg,
	})
}

func RespondOK(c *app.RequestContext) {
	c.JSON(consts.StatusOK, &common.OperateResponse{Code: consts.StatusOK, Msg: http.StatusText(consts.StatusOK)})
}

func RespondOKWithSummary(c *app.RequestContext, summary *transfer.ImportSummary) {
	if summary == nil {
		RespondOK(c)
		return
	}
	c.JSON(consts.StatusOK, &transfer.ImportResponse{
		Code: consts.StatusOK,
		Msg:  http.StatusText(consts.StatusOK),
		Data: summary,
	})
}

func RespondError(c *app.RequestContext, status int, err error) {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	c.JSON(consts.StatusOK, &common.OperateResponse{
		Code:  int32(status),
		Msg:   msg,
		Error: msg,
	})
}

// --------------------- Utility functions ---------------------

func ParseBusinessKeys(raw string) []string {
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	keys := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		keys = append(keys, part)
	}
	return keys
}

func SanitizeBusinessKeys(keys []string) []string {
	seen := make(map[string]struct{}, len(keys))
	result := make([]string, 0, len(keys))
	for _, key := range keys {
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		result = append(result, key)
	}
	return result
}

// SummaryItem is a helper struct for building config summaries
type SummaryItem struct {
	ResourceKey    string
	EnvironmentKey string
	PipelineKey    string
	Name           string
	Alias          string
	Type           string
}

// ConfigSummary is a helper struct for building config summaries
type ConfigSummary struct {
	Total           int
	EnvironmentKeys []string
	PipelineKeys    []string
	Items           []SummaryItem
}

func BuildConfigSummary(configs []*common.ResourceConfig) *ConfigSummary {
	if len(configs) == 0 {
		return &ConfigSummary{
			EnvironmentKeys: []string{},
			PipelineKeys:    []string{},
			Items:           []SummaryItem{},
		}
	}

	envSet := make(map[string]struct{})
	pipeSet := make(map[string]struct{})
	items := make([]SummaryItem, 0, len(configs))

	for _, cfg := range configs {
		if cfg == nil {
			continue
		}
		envKey := cfg.EnvironmentKey
		pipeKey := cfg.PipelineKey
		if envKey != "" {
			envSet[envKey] = struct{}{}
		}
		if pipeKey != "" {
			pipeSet[pipeKey] = struct{}{}
		}
		items = append(items, SummaryItem{
			ResourceKey:    cfg.ResourceKey,
			EnvironmentKey: envKey,
			PipelineKey:    pipeKey,
			Name:           cfg.Name,
			Alias:          cfg.Alias,
			Type:           cfg.Type,
		})
	}

	sort.Slice(items, func(i, j int) bool {
		if items[i].EnvironmentKey == items[j].EnvironmentKey {
			if items[i].PipelineKey == items[j].PipelineKey {
				if items[i].Name == items[j].Name {
					return items[i].Alias < items[j].Alias
				}
				return items[i].Name < items[j].Name
			}
			return items[i].PipelineKey < items[j].PipelineKey
		}
		return items[i].EnvironmentKey < items[j].EnvironmentKey
	})

	envKeys := make([]string, 0, len(envSet))
	for key := range envSet {
		envKeys = append(envKeys, key)
	}
	sort.Strings(envKeys)

	pipeKeys := make([]string, 0, len(pipeSet))
	for key := range pipeSet {
		pipeKeys = append(pipeKeys, key)
	}
	sort.Strings(pipeKeys)

	return &ConfigSummary{
		Total:           len(items),
		EnvironmentKeys: envKeys,
		PipelineKeys:    pipeKeys,
		Items:           items,
	}
}
