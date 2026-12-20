package version

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
	"github.com/oekit/pkg/errors"
	"github.com/oekit/pkg/httpjson"
	"github.com/yi-nology/rainbow_bridge/biz/ai"
	version "github.com/yi-nology/rainbow_bridge/biz/model/version"
)

var (
	// Version information, injected at build time via main package
	AppVersion   = "dev"
	AppGitCommit = "unknown"
	AppBuildTime = "unknown"

	// GitHub repository information
	GitHubOwner = "yi-nology"
	GitHubRepo  = "rainbow_bridge"

	// Intranet environment flag, injected at startup
	IsIntranet = false
)

// GitHubRelease represents the GitHub API release response
type GitHubRelease struct {
	TagName     string    `json:"tag_name"`
	Name        string    `json:"name"`
	PublishedAt time.Time `json:"published_at"`
	HTMLURL     string    `json:"html_url"`
	Prerelease  bool      `json:"prerelease"`
	Body        string    `json:"body"`
}

// GetVersion .
// @router /api/v1/version [GET]
func GetVersion(ctx context.Context, c *app.RequestContext) {
	var err error
	var req version.VersionRequest
	err = c.BindAndValidate(&req)
	if err != nil {
		c.JSON(consts.StatusOK, &version.VersionResponse{
			Code:  consts.StatusBadRequest,
			Msg:   "error",
			Error: err.Error(),
		})
		return
	}

	c.JSON(consts.StatusOK, &version.VersionResponse{
		Code: consts.StatusOK,
		Msg:  "OK",
		Data: &version.VersionData{
			VersionInfo: &version.VersionInfo{
				Version:   AppVersion,
				GitCommit: AppGitCommit,
				BuildTime: AppBuildTime,
			},
		},
	})
}

// GetLatestRelease .
// @router /api/v1/version/latest [GET]
func GetLatestRelease(ctx context.Context, c *app.RequestContext) {
	var err error
	var req version.GitHubReleaseRequest
	err = c.BindAndValidate(&req)
	if err != nil {
		c.JSON(consts.StatusOK, &version.GitHubReleaseResponse{
			Code:  consts.StatusBadRequest,
			Msg:   "error",
			Error: err.Error(),
		})
		return
	}

	// Check if in intranet environment
	if IsIntranet {
		c.JSON(consts.StatusOK, &version.GitHubReleaseResponse{
			Code: consts.StatusOK,
			Msg:  "OK",
			Data: &version.GitHubReleaseData{
				ReleaseInfo: &version.GitHubReleaseInfo{
					TagName:     "N/A",
					Name:        "内网环境",
					PublishedAt: "",
					HtmlUrl:     "",
					Prerelease:  false,
					Body:        "当前为内网环境,无法连接 GitHub 获取最新版本信息",
				},
			},
		})
		return
	}

	// Fetch latest release from GitHub API
	releaseInfo, err := fetchLatestGitHubRelease(ctx)
	if err != nil {
		c.JSON(consts.StatusOK, &version.GitHubReleaseResponse{
			Code:  consts.StatusInternalServerError,
			Msg:   "error",
			Error: err.Error(),
		})
		return
	}

	c.JSON(consts.StatusOK, &version.GitHubReleaseResponse{
		Code: consts.StatusOK,
		Msg:  "OK",
		Data: &version.GitHubReleaseData{
			ReleaseInfo: releaseInfo,
		},
	})
}

func fetchLatestGitHubRelease(ctx context.Context) (*version.GitHubReleaseInfo, error) {
	url := fmt.Sprintf("https://api.github.com/repos/%s/%s/releases/latest", GitHubOwner, GitHubRepo)

	req := httpjson.Request{
		Method: http.MethodGet,
		URL:    url,
		Header: func(h http.Header) {
			h.Set("Accept", "application/vnd.github.v3+json")
			h.Set("User-Agent", "rainbow-bridge")
		},
	}

	var release GitHubRelease
	hc, _, err := ai.NewSSRFSafeHTTPClient(10*time.Second, false)
	if err != nil {
		return nil, errors.Wrap(err, "init ssrf-safe http client")
	}
	if err := httpjson.DoJSON(ctx, hc, req, &release); err != nil {
		return nil, errors.Wrap(err, "fetch latest GitHub release")
	}

	return &version.GitHubReleaseInfo{
		TagName:     release.TagName,
		Name:        release.Name,
		PublishedAt: release.PublishedAt.Format(time.RFC3339),
		HtmlUrl:     release.HTMLURL,
		Prerelease:  release.Prerelease,
		Body:        release.Body,
	}, nil
}
