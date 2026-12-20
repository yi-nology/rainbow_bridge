package main

import (
	"context"
	"flag"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/oekit/bootstrap"
	ekithertz "github.com/oekit/hertz"
	"github.com/oekit/logx"
	"github.com/oekit/pkg/errors"
	"github.com/oekit/pkg/pathx"
	"github.com/yi-nology/rainbow_bridge/biz/backup"
	"github.com/yi-nology/rainbow_bridge/pkg/maintcontrol"
	"github.com/yi-nology/rainbow_bridge/pkg/static"
)

var (
	// Version information, injected at build time
	Version   = "dev"
	GitCommit = "unknown"
	BuildTime = "unknown"
	// BasePath is the URL path prefix, injected at build time
	// Empty string means deploy at root path, e.g. "rainbow-bridge" means /rainbow-bridge
	BasePath = ""
)

func main() {
	configPath := flag.String("config", "config.yaml", "path to config file")
	noFrontend := flag.Bool("no-frontend", false, "disable frontend static files")
	flag.Parse()

	// 先加载一次配置文件，后续 InitializeWithConfig 直接复用，避免重复解析
	cfg, err := LoadConfig(*configPath)
	if err != nil {
		appLog.Warn("failed to load config, falling back to defaults", "config", *configPath, logx.ErrKey, err)
	}

	// 优先级：配置文件 > 环境变量 > 编译时参数
	effectiveBasePath := ""
	if cfg != nil && cfg.Server.BasePath != "" {
		effectiveBasePath = cfg.Server.BasePath
		appLog.Info("using BASE_PATH from config file", "base_path", effectiveBasePath)
	} else if envBasePath := os.Getenv("BASE_PATH"); envBasePath != "" {
		effectiveBasePath = envBasePath
		appLog.Info("using BASE_PATH from environment", "base_path", effectiveBasePath)
	} else if BasePath != "" {
		effectiveBasePath = BasePath
		appLog.Info("using BASE_PATH from build time", "base_path", BasePath)
	}

	// The instance lock and any pending restore switch must complete before the
	// business database is opened, migrated or HTTP starts listening.
	backupInstance, err := backup.Boot(cfg, backup.Producer{
		AppVersion: Version,
		GitCommit:  GitCommit,
	})
	if err != nil {
		appLog.Error("backup startup failed", logx.ErrKey, err)
		os.Exit(1)
	}

	application, err := InitializeWithConfig(cfg, BuildConfig{
		Version:   Version,
		GitCommit: GitCommit,
		BuildTime: BuildTime,
		BasePath:  effectiveBasePath,
	}, backupInstance)
	if err != nil {
		if backupInstance != nil {
			if abortErr := backupInstance.AbortInitialization(); abortErr != nil {
				appLog.Error("restore rollback after initialization failure", logx.ErrKey, abortErr)
			}
			backupInstance.Close()
		}
		if errors.Is(err, maintcontrol.ErrStartupBlocked) {
			_ = os.WriteFile("/dev/termination-log", []byte("rainbow-maintenance-v1:blocked-before-business-db"), 0o600)
			appLog.Error("startup blocked by maintenance control", logx.ErrKey, err)
			os.Exit(78)
		}
		appLog.Error("initialize app failed", logx.ErrKey, err)
		os.Exit(1)
	}
	if backupInstance != nil {
		backupInstance.CompleteStartup()
	}

	// Serve embedded frontend static files if not disabled. The API fallback is
	// registered independently so --no-frontend has the same JSON 404 contract.
	var spaFallback func(context.Context, *app.RequestContext)
	if !*noFrontend {
		spaFallback = setupStaticFileServer(application.H, application.BasePath)
		appLog.Info("full application configured (with frontend)", "address", application.Config.Server.Address)
	} else {
		appLog.Info("API server configured (no frontend)", "address", application.Config.Server.Address)
	}
	setupHTTPFallback(application.H, application.BasePath, spaFallback)

	if application.BasePath != "" {
		appLog.Info("server base path configured", "base_path", application.BasePath)
	}

	// Run under oekit/bootstrap lifecycle management for readiness probe and ordered graceful shutdown.
	b, err := bootstrap.New(
		bootstrap.WithServiceName("rainbow-bridge"),
		bootstrap.WithShutdownTimeout(15*time.Second),
	)
	if err != nil {
		appLog.Error("create bootstrapper failed", logx.ErrKey, err)
		_ = application.Shutdown(context.Background())
		if backupInstance != nil {
			backupInstance.Close()
		}
		os.Exit(1)
	}

	if err := b.Run(func(app *bootstrap.App) error {
		app.AddPreCloseHook("distributed-control", func(_ context.Context) error {
			application.Service.CloseDistributedControl()
			return nil
		})
		if backupInstance != nil {
			app.AddResource("backup-instance", func(_ context.Context) error {
				backupInstance.Close()
				return nil
			})
		}
		app.AddResource("application", application.Shutdown)

		ekithertz.RunServer(app, "rainbow-bridge-http", application.H,
			ekithertz.WithOnReady(func(ctx context.Context) {
				if application.SQLDB != nil {
					pingCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
					defer cancel()
					if pingErr := application.SQLDB.PingContext(pingCtx); pingErr != nil {
						appLog.Error("business health check failed before ready", logx.ErrKey, pingErr)
					}
				}
				appLog.Info("rainbow-bridge server is ready", "address", application.Config.Server.Address)
				app.Ready()
			}),
		)

		<-app.Context().Done()
		return nil
	}); err != nil {
		appLog.Error("server stopped with error", logx.ErrKey, err)
		os.Exit(1)
	}

	if application.Service.DistributedInFlight() != 0 {
		appLog.Error("maintenance shutdown ended with undrained in-flight requests or writes")
		os.Exit(3)
	}
}

func setupStaticFileServer(h *server.Hertz, basePath string) func(context.Context, *app.RequestContext) {
	webFS, err := static.WebFS()
	if err != nil {
		appLog.Warn("failed to load web static filesystem", logx.ErrKey, err)
		return nil
	}

	useEmbed := static.UseEmbedFS()
	appLog.Info("serving frontend static files", "embedded", useEmbed)

	staticHandler := func(c context.Context, ctx *app.RequestContext) {
		requestPath := string(ctx.URI().Path())
		if isAPIPath(requestPath, basePath) {
			writeAPI404(ctx)
			return
		}
		reqPath := requestPath

		if basePath != "" {
			reqPath = strings.TrimPrefix(reqPath, basePath)
		}

		if reqPath == "" || reqPath == "/" {
			reqPath = "/index.html"
		}

		if !strings.HasPrefix(reqPath, "/") {
			reqPath = "/" + reqPath
		}

		if ext := path.Ext(reqPath); ext == "" && reqPath != "/index.html" {
			reqPath = "/index.html"
		}

		relPath, ok := pathx.SanitizeRelStrict(strings.TrimPrefix(reqPath, "/"))
		if !ok {
			ctx.Status(http.StatusBadRequest)
			return
		}

		content, err := fs.ReadFile(webFS, relPath)
		if err != nil {
			ctx.Status(http.StatusNotFound)
			return
		}

		if relPath == "index.html" {
			ctx.Header("Cache-Control", "no-cache")
		} else if strings.HasPrefix(relPath, "assets/") {
			ctx.Header("Cache-Control", "public, max-age=31536000, immutable")
		}

		contentType := getContentType(reqPath)
		ctx.Data(http.StatusOK, contentType, content)
	}

	h.GET("/*filepath", staticHandler)
	h.HEAD("/*filepath", staticHandler)

	return func(c context.Context, ctx *app.RequestContext) {
		data, err := fs.ReadFile(webFS, "index.html")
		if err != nil {
			ctx.Status(http.StatusNotFound)
			return
		}
		ctx.Header("Cache-Control", "no-cache")
		ctx.Data(http.StatusOK, "text/html; charset=utf-8", data)
	}
}

func getContentType(reqPath string) string {
	switch filepath.Ext(reqPath) {
	case ".html":
		return "text/html; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".js", ".mjs":
		return "application/javascript; charset=utf-8"
	case ".json":
		return "application/json; charset=utf-8"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".svg":
		return "image/svg+xml"
	case ".webp":
		return "image/webp"
	case ".ico":
		return "image/x-icon"
	case ".woff", ".woff2":
		return "font/woff2"
	case ".ttf":
		return "font/ttf"
	default:
		if detected := mime.TypeByExtension(filepath.Ext(reqPath)); detected != "" {
			return detected
		}
		return "application/octet-stream"
	}
}
