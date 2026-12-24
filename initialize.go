package main

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"net"
	"strings"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	hconfig "github.com/cloudwego/hertz/pkg/common/config"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
	"github.com/oekit/hertz/health"
	"github.com/oekit/hertz/health/redischeck"
	hertzotel "github.com/oekit/hertz/hertzotel"
	hertzmetrics "github.com/oekit/hertz/metrics"
	"github.com/oekit/logx"
	ekitmw "github.com/oekit/middleware"
	"github.com/oekit/pkg/errors"
	"github.com/oekit/tracing"
	"github.com/redis/go-redis/v9"
	"github.com/yi-nology/rainbow_bridge/biz/ai"
	"github.com/yi-nology/rainbow_bridge/biz/audit"
	"github.com/yi-nology/rainbow_bridge/biz/backup"
	configdb "github.com/yi-nology/rainbow_bridge/biz/dal/db"
	"github.com/yi-nology/rainbow_bridge/biz/dal/model"
	aihandler "github.com/yi-nology/rainbow_bridge/biz/handler/ai"
	versionhandler "github.com/yi-nology/rainbow_bridge/biz/handler/version"
	"github.com/yi-nology/rainbow_bridge/biz/middleware"
	"github.com/yi-nology/rainbow_bridge/biz/observability"
	bizrouter "github.com/yi-nology/rainbow_bridge/biz/router"
	"github.com/yi-nology/rainbow_bridge/biz/service"
	appconfig "github.com/yi-nology/rainbow_bridge/pkg/config"
	"github.com/yi-nology/rainbow_bridge/pkg/database"
	"github.com/yi-nology/rainbow_bridge/pkg/lock"
	"github.com/yi-nology/rainbow_bridge/pkg/logging"
	"github.com/yi-nology/rainbow_bridge/pkg/maintcontrol"
	appredis "github.com/yi-nology/rainbow_bridge/pkg/redis"
)

var appLog = logx.Delegating("app")

// LoadConfig loads the configuration from the given path using oekit/core/config.
func LoadConfig(configPath string) (*appconfig.Config, error) {
	return appconfig.Load(configPath)
}

// BuildConfig contains build-time information.
type BuildConfig struct {
	Version   string
	GitCommit string
	BuildTime string
	BasePath  string
}

// Application contains the initialized application components and lifecycle handles.
type Application struct {
	H              *server.Hertz
	Config         *appconfig.Config
	Service        *service.Service
	BasePath       string
	SQLDB          *sql.DB
	RedisClient    *redis.Client
	TracerProvider tracing.Provider
	AIEngine       *ai.Engine
}

// Shutdown releases all application resources in strict reverse initialization order.
func (a *Application) Shutdown(ctx context.Context) error {
	if a == nil {
		return nil
	}
	var errs []error
	if a.AIEngine != nil {
		if err := a.AIEngine.Close(ctx); err != nil {
			errs = append(errs, errors.Wrap(err, "close ai engine"))
		}
	}
	if a.Service != nil {
		// Strict close-order contract (oekit/data/twolevel): stop Pub/Sub cache
		// subscribers BEFORE closing the parent Redis client so bus health probes
		// never observe a closed parent client and subscriptions exit cleanly.
		if err := a.Service.CloseCache(ctx); err != nil {
			errs = append(errs, errors.Wrap(err, "close two-level cache"))
		}
		a.Service.CloseDistributedControl()
	}
	if a.TracerProvider != nil {
		if err := a.TracerProvider.Shutdown(ctx); err != nil {
			errs = append(errs, errors.Wrap(err, "shutdown otel tracer"))
		}
	}
	if a.RedisClient != nil {
		if err := a.RedisClient.Close(); err != nil {
			errs = append(errs, errors.Wrap(err, "close redis client"))
		}
	}
	if a.SQLDB != nil {
		if err := a.SQLDB.Close(); err != nil {
			errs = append(errs, errors.Wrap(err, "close database"))
		}
	}
	if err := logging.Close(); err != nil {
		errs = append(errs, errors.Wrap(err, "close logger"))
	}
	if len(errs) == 0 {
		return nil
	}
	return errs[0]
}

// Initialize initializes the application with the given configuration file path.
// backupInstance is nil when the feature is disabled or unsupported.
func Initialize(configPath string, buildConfig BuildConfig, backupInstance *backup.Instance) (*Application, error) {
	cfg, err := appconfig.Load(configPath)
	if err != nil {
		return nil, err
	}
	return InitializeWithConfig(cfg, buildConfig, backupInstance)
}

// InitializeWithConfig initializes the application from an already-loaded Config
// to avoid loading the YAML file twice across startup.
func InitializeWithConfig(cfg *appconfig.Config, buildConfig BuildConfig, backupInstance *backup.Instance) (application *Application, err error) {
	if cfg == nil {
		cfg = &appconfig.Config{}
	}

	// Initialize unified structured logging (oekit/logx + sink + guardx/logredact)
	if err := logging.Initialize(&cfg.Log); err != nil {
		return nil, err
	}

	// Initialize OpenTelemetry tracing if enabled
	var tracerProvider tracing.Provider
	if cfg.Observability.Tracing.Enabled {
		var initErr error
		tracerProvider, initErr = tracing.Init(tracing.Config{
			ServiceName: cfg.Observability.Tracing.ServiceName,
			Endpoint:    cfg.Observability.Tracing.Endpoint,
			Insecure:    cfg.Observability.Tracing.Insecure,
			SampleRate:  cfg.Observability.Tracing.SampleRate,
			Protocol:    cfg.Observability.Tracing.Protocol,
			Headers:     cfg.Observability.Tracing.Headers,
		})
		if initErr != nil {
			return nil, errors.Wrap(initErr, "init openTelemetry tracing")
		}
		defer func() {
			if err != nil && tracerProvider != nil {
				_ = tracerProvider.Shutdown(context.Background())
			}
		}()
	}

	// Check distributed maintenance control plane before touching the business DB.
	control, err := maintcontrol.New(cfg)
	if err != nil {
		return nil, maintcontrol.ErrStartupBlocked
	}
	checking, err := control.Check(context.Background(), true)
	control.Close()
	if err != nil {
		return nil, maintcontrol.ErrStartupBlocked
	}

	db, err := database.OpenWithOptions(cfg.Database, cfg.Observability.Tracing.Enabled)
	if err != nil {
		return nil, err
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, errors.Wrap(err, "get underlying sql.DB")
	}
	defer func() {
		if err != nil {
			_ = sqlDB.Close()
		}
	}()

	// Auto migrate database tables & run idempotent schema migrations.
	if !checking {
		if err := db.AutoMigrate(
			&model.Config{}, &model.Asset{}, &model.Environment{}, &model.Pipeline{},
			&model.ConfigFreezeState{}, &model.ConfigFreezeEvent{}, &model.ConfigWriteGate{},
			&model.ConfigReleaseVersion{}, &model.ConfigReleaseAsset{}, &model.ConfigReleaseHead{}, &model.ConfigReleaseEvent{},
			&model.ReleaseStorageAttempt{},
			&model.ScopeLifecycleEvent{},
			&model.AuthUser{}, &model.AuthSession{},
			&model.AuditChainEntry{},
		); err != nil {
			return nil, err
		}

		if err := configdb.BackfillConfigRevisions(context.Background(), db); err != nil {
			return nil, err
		}
		if err := service.MigrateConfigDefaults(db); err != nil {
			return nil, err
		}
		if err := configdb.MigrateScopeIdentity(context.Background(), db); err != nil {
			return nil, err
		}
		if err := service.EnsureSystemDefaults(context.Background(), db); err != nil {
			return nil, err
		}
		if err := configdb.EnsureReleaseNumbering(context.Background(), db); err != nil {
			return nil, err
		}
		if err := database.PrepareConfigAliasConstraint(context.Background(), db); err != nil {
			return nil, err
		}
	}

	// Initialize Redis client (optional) with OTel instrumentation when enabled.
	var redisClient *redis.Client
	if cfg.Redis.Enabled {
		if cfg.Backup.Distributed.Enabled {
			cfg.Redis.Namespace = fmt.Sprintf("rb:%s:g%d:", cfg.Backup.Distributed.InstanceID, cfg.Backup.Distributed.Generation)
		}
		var redisErr error
		redisClient, redisErr = appredis.NewClientWithOptions(context.Background(), cfg.Redis, cfg.Observability.Tracing.Enabled)
		if redisErr != nil {
			return nil, redisErr
		}
		defer func() {
			if err != nil && redisClient != nil {
				_ = redisClient.Close()
			}
		}()
		writeLock := lock.New(redisClient, "rainbow_bridge:write_lock", 30*time.Second, 60*time.Second)
		middleware.InitWriteLock(writeLock)
		appLog.Info("redis distributed write lock enabled", "address", cfg.Redis.Address)
	}

	// Build Hertz server options.
	basePath := appconfig.NormalizeBasePath(buildConfig.BasePath)
	maxBodyBytes := backup.DefaultLimits().MaxPackageBytes + (64 << 20)
	if maxInt := int64(math.MaxInt); maxBodyBytes > maxInt {
		maxBodyBytes = maxInt
	}
	opts := []hconfig.Option{
		server.WithHostPorts(cfg.Server.Address),
		server.WithStreamBody(true),
		server.WithDisablePreParseMultipartForm(true),
		server.WithMaxRequestBodySize(int(maxBodyBytes)),
		server.WithReadTimeout(30 * time.Second),
		server.WithIdleTimeout(120 * time.Second),
		server.WithMaxHeaderBytes(1 << 20),
		server.WithExitWaitTime(5 * time.Second),
	}
	if basePath != "" {
		opts = append(opts, server.WithBasePath(basePath))
	}
	var hertzTracing hertzotel.ServerTracing
	if cfg.Observability.Tracing.Enabled {
		hertzTracing = hertzotel.NewServerTracing()
		opts = append(opts, hertzTracing.Option)
	}
	h := server.Default(opts...)

	// Create service instance and attach tamper-evident audit ledger
	svc := service.NewService(db, redisClient, basePath, cfg)
	var auditLedger *audit.Ledger
	if auditLedger, err = audit.NewLedger(db); err == nil {
		if redisClient != nil {
			auditLedger.SetLocker(lock.New(redisClient, "rainbow_bridge:audit_chain_append", 10*time.Second, 5*time.Second))
		}
		svc.SetAuditLedger(auditLedger)
	} else {
		appLog.Warn("failed to initialize tamper-evident audit ledger", logx.ErrKey, err)
	}

	// Initialize goagent-kernel + goagent-runtime AI/Workflow orchestration engine when enabled.
	var aiEngine *ai.Engine
	if cfg.AI.Enabled {
		pgDSN := ""
		drv := strings.ToLower(strings.TrimSpace(cfg.Database.Driver))
		if drv == "postgres" || drv == "postgresql" {
			pgDSN = cfg.Database.Postgres.DSN
		}
		aiEngine, err = ai.NewEngine(context.Background(), ai.EngineDependencies{
			DB:          db,
			Service:     svc,
			AuditLedger: auditLedger,
			Config:      cfg.AI,
			RedisClient: redisClient,
			PGDSN:       pgDSN,
		})
		if err != nil {
			appLog.Warn("failed to initialize AI orchestration engine", logx.ErrKey, err)
		}
	}
	defer func() {
		if err != nil && aiEngine != nil {
			_ = aiEngine.Close(context.Background())
		}
	}()
	if err = svc.OpenAuthenticationRepository(context.Background()); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			svc.CloseDistributedControl()
		}
	}()
	svc.SetProducer(buildConfig.Version, buildConfig.GitCommit)
	if backupInstance != nil && backupInstance.Manager != nil {
		backupInstance.Manager.AttachDatabase(db)
		svc.SetBackupManager(backupInstance.Manager)
	}

	// Admin auth configuration & bootstraps.
	authOrigins, err := appconfig.ValidateAuthConfig(cfg)
	if err != nil {
		return nil, err
	}
	idleTimeout, absoluteTimeout, err := appconfig.AuthTimeoutPair(cfg)
	if err != nil {
		return nil, err
	}
	svc.SetAuthSettings(service.AuthSettings{
		Enabled:         cfg.Auth.Enabled,
		CookieName:      cfg.Auth.CookieName,
		CookieSecure:    appconfig.AuthCookieSecure(cfg),
		IdleTimeout:     idleTimeout,
		AbsoluteTimeout: absoluteTimeout,
		TrustedOrigins:  authOrigins,
		BasePath:        basePath,
	})
	if !checking {
		if err := svc.EnsureAuthBootstrap(context.Background()); err != nil {
			return nil, err
		}
		if err := svc.EnsureAuthSessionsReady(context.Background()); err != nil {
			return nil, err
		}
		if err := svc.EnsureFreezeBootstrap(context.Background()); err != nil {
			return nil, err
		}
	}

	// Set version information
	versionhandler.AppVersion = buildConfig.Version
	versionhandler.AppGitCommit = buildConfig.GitCommit
	versionhandler.AppBuildTime = buildConfig.BuildTime
	versionhandler.IsIntranet = cfg.Intranet.Enabled

	// Initialize handlers
	bizrouter.InitHandlers(svc)
	aihandler.Init(aiEngine, svc, cfg, basePath)

	// Migrate to full asset paths
	if !checking {
		if err := svc.MigrateToFullAssetPaths(context.Background()); err != nil {
			appLog.Warn("failed to migrate asset paths", logx.ErrKey, err)
		}
	}

	// Mount oekit/middleware standard observability & safety stack with DisableResponseWrap
	// so existing API JSON contracts remain 100% intact.
	var promCfg *ekitmw.PrometheusConfig
	if cfg.Observability.Metrics.Enabled {
		promCfg = &ekitmw.PrometheusConfig{
			ServiceName: cfg.Observability.Tracing.ServiceName,
			Namespace:   "rainbow_bridge",
		}
	}
	h.Use(ekitmw.DefaultMiddleware(ekitmw.StackConfig{
		SkipPaths:           ekitmw.InfraPaths(),
		Prometheus:          promCfg,
		DisableResponseWrap: true,
		AccessLogOptions: []ekitmw.AccessLogOption{
			ekitmw.WithAccessLogRedactPathPrefixes(
				"/api/v1/auth/",
				"/api/v1/backup/",
				"/api/v1/maintenance/",
			),
		},
	})...)
	if cfg.Observability.Tracing.Enabled {
		h.Use(hertzTracing.Middleware)
	}
	if cfg.Observability.Metrics.Enabled {
		metricsPath := cfg.Observability.Metrics.Path
		if metricsPath == "" {
			metricsPath = "/metrics"
		}
		h.GET(metricsPath, hertzmetrics.MetricsHandler(
			hertzmetrics.WithExtraGatherers(observability.DomainGatherer()),
		))
	}

	// Register request correlation before infra probes and domain routes so every response carries X-Request-Id.
	h.Use(middleware.RequestCorrelation())

	// Register health check routes (/healthz) backed by oekit/hertz/health.
	checkers := []*health.Checker{
		health.NamedDBChecker("database", sqlDB),
	}
	if redisClient != nil {
		checkers = append(checkers, redischeck.NamedRedisChecker("redis", redisClient))
	}
	if aiEngine != nil && aiEngine.QueueHealthChecker() != nil {
		checkers = append(checkers, health.NamedChecker("ai-queue", aiEngine.QueueHealthChecker()))
	}
	health.RegisterHealthRoutes(h,
		health.WithPingPath(""),
		health.WithHealthPath("/healthz"),
		health.WithVersionPath(""),
		health.WithCheckTimeout(3*time.Second),
		health.WithCheckers(checkers...),
	)

	// Register domain middleware stack.
	h.Use(middleware.SecurityHeaders(basePath))
	h.Use(middleware.Recovery())
	h.Use(middleware.Logging())
	h.Use(middleware.CORS(&cfg.CORS, authOrigins, basePath, appconfig.AuthEnabled(cfg)))
	h.Use(middleware.RequestBodyLimit(basePath))
	h.Use(middleware.DistributedMaintenance(svc, cfg, basePath))
	h.Use(middleware.Auth())
	// 管理接口统一鉴权:默认拒绝,公开范围在中间件内按方法 + 路由精确匹配
	h.Use(middleware.AdminSession(svc, basePath))
	// 备份/恢复维护期间拒绝新的业务写入(认证与备份接口本身保持可用)
	h.Use(middleware.BackupMaintenance(svc))

	// Register generated IDL routes and refactored AI/Audit routes.
	bizrouter.GeneratedRegister(h)
	aihandler.Register(h)

	// Register internal business-ready endpoint used by maintenance-gateway.
	h.GET("/internal/business-ready", func(_ context.Context, c *app.RequestContext) {
		c.Header("Cache-Control", "no-store")
		c.JSON(consts.StatusOK, map[string]any{
			"ready":      true,
			"version":    buildConfig.Version,
			"instance":   cfg.Backup.Distributed.InstanceID,
			"generation": cfg.Backup.Distributed.Generation,
		})
	})

	return &Application{
		H:              h,
		Config:         cfg,
		Service:        svc,
		BasePath:       basePath,
		SQLDB:          sqlDB,
		RedisClient:    redisClient,
		TracerProvider: tracerProvider,
		AIEngine:       aiEngine,
	}, nil
}

// probeReadyAddr converts wildcard bind addresses (":8080", "0.0.0.0:8080") into a dialable loopback target.
func probeReadyAddr(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		return net.JoinHostPort("127.0.0.1", port)
	}
	return net.JoinHostPort(host, port)
}
