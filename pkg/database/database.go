package database

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/oekit/logx"
	"github.com/oekit/pkg/errors"
	"github.com/oekit/tracing/gormotel"
	"github.com/yi-nology/rainbow_bridge/pkg/config"

	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

var dbLog = logx.Delegating("database")

// Open initialises a gorm.DB according to the supplied configuration.
func Open(cfg config.DatabaseConfig) (*gorm.DB, error) {
	return OpenWithOptions(cfg, false)
}

// OpenWithOptions initialises a gorm.DB and optionally attaches the OpenTelemetry GORM tracing plugin.
func OpenWithOptions(cfg config.DatabaseConfig, enableTracing bool) (*gorm.DB, error) {
	driver := strings.ToLower(strings.TrimSpace(cfg.Driver))
	var (
		dialector gorm.Dialector
		err       error
	)

	switch driver {
	case "sqlite", "sqlite3":
		if cfg.SQLite.Path == "" {
			return nil, errors.New("sqlite path must be configured")
		}
		if err := ensureDir(filepath.Dir(cfg.SQLite.Path)); err != nil {
			return nil, err
		}
		// busy_timeout 让跨进程/多连接的写冲突有界等待,而不是立即 SQLITE_BUSY 报错;
		// 写协调(config_write_gate)依赖这一等待语义实现"先写完再锁版"。
		dialector = openModerncSQLite(withSQLiteBusyTimeout(cfg.SQLite.Path))
	case "mysql":
		if cfg.MySQL.DSN == "" {
			return nil, errors.New("mysql dsn must be configured")
		}
		dialector = mysql.Open(cfg.MySQL.DSN)
	case "postgres", "postgresql":
		if cfg.Postgres.DSN == "" {
			return nil, errors.New("postgres dsn must be configured")
		}
		dialector = postgres.Open(cfg.Postgres.DSN)
	default:
		return nil, errors.Newf("unsupported database driver: %s", cfg.Driver)
	}

	// 配置 GORM 慢查询日志器（参数化 SQL，不输出敏感值）
	newLogger := logger.New(
		&gormLogWriter{l: dbLog},
		logger.Config{
			SlowThreshold:             200 * time.Millisecond,
			LogLevel:                  logger.Warn,
			IgnoreRecordNotFoundError: true,
			Colorful:                  false,
			ParameterizedQueries:      true,
		},
	)

	db, err := gorm.Open(dialector, &gorm.Config{
		Logger: newLogger,
	})
	if err != nil {
		return nil, errors.Wrap(err, "open database", "driver", driver)
	}

	if enableTracing {
		var otelOpts []gormotel.GormOption
		if driver == "sqlite" || driver == "sqlite3" {
			otelOpts = append(otelOpts, gormotel.WithDBName(filepath.Base(cfg.SQLite.Path)))
		} else {
			otelOpts = append(otelOpts, gormotel.WithDBName(driver))
		}
		if err := db.Use(gormotel.NewPlugin(otelOpts...)); err != nil {
			return nil, errors.Wrap(err, "attach gorm otel plugin")
		}
	}

	sqlDB, err := db.DB()
	if err != nil {
		return nil, errors.Wrap(err, "unwrap sql.DB")
	}
	maxLifetime, maxIdleTime := cfg.Pool.DatabasePoolLifetimes()
	if driver == "sqlite" || driver == "sqlite3" {
		maxOpen := 1
		maxIdle := 1
		if cfg.Pool.MaxOpenConns > 0 {
			maxOpen = cfg.Pool.MaxOpenConns
		}
		if cfg.Pool.MaxIdleConns > 0 {
			maxIdle = cfg.Pool.MaxIdleConns
		}
		sqlDB.SetMaxOpenConns(maxOpen)
		sqlDB.SetMaxIdleConns(maxIdle)
	} else {
		maxOpen := 100
		maxIdle := 20
		if cfg.Pool.MaxOpenConns > 0 {
			maxOpen = cfg.Pool.MaxOpenConns
		}
		if cfg.Pool.MaxIdleConns > 0 {
			maxIdle = cfg.Pool.MaxIdleConns
		}
		sqlDB.SetMaxIdleConns(maxIdle)
		sqlDB.SetMaxOpenConns(maxOpen)
	}
	sqlDB.SetConnMaxLifetime(maxLifetime)
	sqlDB.SetConnMaxIdleTime(maxIdleTime)

	return db, nil
}

type gormLogWriter struct {
	l logx.Logger
}

func (w *gormLogWriter) Printf(format string, args ...any) {
	w.l.Warn(strings.TrimSpace(fmt.Sprintf(format, args...)))
}

func ensureDir(dir string) error {
	if dir == "." || dir == "" {
		return nil
	}
	return os.MkdirAll(dir, 0o755)
}

// withSQLiteBusyTimeout 在 DSN 上附加 busy_timeout pragma;已显式配置时不重复添加。
func withSQLiteBusyTimeout(dsn string) string {
	const pragma = "_pragma=busy_timeout(10000)"
	if strings.Contains(dsn, "busy_timeout") {
		return dsn
	}
	if strings.Contains(dsn, "?") {
		return dsn + "&" + pragma
	}
	return dsn + "?" + pragma
}
