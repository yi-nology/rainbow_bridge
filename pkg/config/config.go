package config

import (
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/oagentkit/guardx/logredact"
	ekitconfig "github.com/oekit/core/config"
	"github.com/oekit/logx"
	"github.com/oekit/pkg/errors"
)

// Config captures service level configuration loaded from config.yaml.
type Config struct {
	Server         ServerConfig         `yaml:"server"`
	Database       DatabaseConfig       `yaml:"database"`
	Auth           AuthConfig           `yaml:"auth"`
	CORS           CORSConfig           `yaml:"cors"`
	Upload         UploadConfig         `yaml:"upload"`
	Intranet       IntranetConfig       `yaml:"intranet"`
	Redis          RedisConfig          `yaml:"redis"`
	Storage        StorageConfig        `yaml:"storage"`
	ReleaseStorage ReleaseStorageConfig `yaml:"release_storage"`
	Backup         BackupConfig         `yaml:"backup"`
	Log            LogConfig            `yaml:"log"`
	Observability  ObservabilityConfig  `yaml:"observability"`
	AI             AIConfig             `yaml:"ai"`
}

// BackupConfig controls the whole-instance business backup feature.
// The feature stays disabled unless explicitly enabled; control_dir is an
// absolute path outside the replaceable <cwd>/data business root.
type BackupConfig struct {
	Distributed       DistributedBackupConfig `yaml:"distributed"`
	Enabled           bool                    `yaml:"enabled" env:"RAINBOW_BACKUP_ENABLED"`
	ControlDir        string                  `yaml:"control_dir" env:"RAINBOW_BACKUP_CONTROL_DIR"`
	RollbackKeepCount int                     `yaml:"rollback_keep_count"` // default 3, allowed 1-20
}

const (
	DefaultBackupRollbackKeepCount = 3
	MaxBackupRollbackKeepCount     = 20
)

// NormalizeBackupRollbackKeepCount applies the default and rejects values
// outside the supported range instead of silently changing policy.
func NormalizeBackupRollbackKeepCount(value int) (int, error) {
	if value == 0 {
		return DefaultBackupRollbackKeepCount, nil
	}
	if value < 1 || value > MaxBackupRollbackKeepCount {
		return 0, errors.Newf("backup.rollback_keep_count must be between 1 and %d, got %d",
			MaxBackupRollbackKeepCount, value)
	}
	return value, nil
}

// LogConfig defines logging configuration.
type LogConfig struct {
	Level      string `yaml:"level" env:"LOG_LEVEL"` // debug, info, warn, error
	Output     string `yaml:"output"`               // stdout, file, both
	File       string `yaml:"file" env:"LOG_FILE"`   // log file path
	MaxSize    int    `yaml:"max_size"`              // max file size in MB
	MaxBackups int    `yaml:"max_backups"`           // max number of backup files
	MaxAge     int    `yaml:"max_age"`               // max age in days
	Compress   bool   `yaml:"compress"`              // compress old logs
	JSON       bool   `yaml:"json" env:"LOG_JSON"`   // use JSON format
}

// StorageConfig defines storage backend configuration.
type StorageConfig struct {
	Type  string      `yaml:"type"` // local, minio
	Minio MinioConfig `yaml:"minio"`
}

// ReleaseStorageConfig selects only NEW snapshots. History uses its persisted locator.
type ReleaseStorageConfig struct {
	Type   string `yaml:"type"`
	Bucket string `yaml:"bucket"`
}

// MinioConfig contains MinIO specific connection details.
type MinioConfig struct {
	Endpoint  string `yaml:"endpoint" env:"RAINBOW_MINIO_ENDPOINT"`
	AccessKey string `yaml:"access_key" env:"RAINBOW_MINIO_ACCESS_KEY"`
	SecretKey string `yaml:"secret_key" env:"RAINBOW_MINIO_SECRET_KEY"`
	UseSSL    bool   `yaml:"use_ssl" env:"RAINBOW_MINIO_USE_SSL"`
	Bucket    string `yaml:"bucket" env:"RAINBOW_MINIO_BUCKET"`
	Region    string `yaml:"region" env:"RAINBOW_MINIO_REGION"`
}

// RedisConfig defines Redis connection settings for distributed locking.
type RedisConfig struct {
	// Namespace is derived from the independent maintenance generation, never restored data.
	Namespace string `yaml:"-"`
	Enabled   bool   `yaml:"enabled" env:"RAINBOW_REDIS_ENABLED"`
	Address   string `yaml:"address" env:"RAINBOW_REDIS_ADDRESS"`
	Password  string `yaml:"password" env:"RAINBOW_REDIS_PASSWORD"`
	DB        int    `yaml:"db" env:"RAINBOW_REDIS_DB"`
}

// AuthConfig defines admin login session settings.
type AuthConfig struct {
	Enabled      *bool  `yaml:"enabled"`
	CookieName   string `yaml:"cookie_name"`
	CookieSecure *bool  `yaml:"cookie_secure"`
	// AllowInsecureLocal permits cookie_secure=false on loopback binds only.
	AllowInsecureLocal bool `yaml:"allow_insecure_localhost"`
	// AllowInsecureRemote explicitly permits cookie_secure=false on any bind.
	// Plain-HTTP sessions are transmitted unencrypted; enable only on trusted networks.
	AllowInsecureRemote bool     `yaml:"allow_insecure_remote"`
	IdleTimeout         string   `yaml:"idle_timeout"`
	AbsoluteTimeout     string   `yaml:"absolute_timeout"`
	TrustedOrigins      []string `yaml:"trusted_origins"`
}

// CORSConfig defines CORS middleware settings.
type CORSConfig struct {
	AllowOrigin      string `yaml:"allow_origin" default:"*"`
	AllowMethods     string `yaml:"allow_methods" default:"*"`
	AllowHeaders     string `yaml:"allow_headers" default:"*"`
	AllowCredentials bool   `yaml:"allow_credentials" default:"false"`
}

// UploadConfig defines file upload constraints.
type UploadConfig struct {
	MaxSize      int64    `yaml:"max_size"`
	AllowedTypes []string `yaml:"allowed_types"`
}

// IntranetConfig defines intranet environment settings.
type IntranetConfig struct {
	Enabled bool `yaml:"enabled"`
}

// ServerConfig defines HTTP server options.
type ServerConfig struct {
	Address  string `yaml:"address" env:"SERVER_ADDRESS"`
	BasePath string `yaml:"base_path" env:"BASE_PATH"`
}

// DatabaseConfig defines the database backend configuration.
type DatabaseConfig struct {
	Driver   string            `yaml:"driver" env:"RAINBOW_DB_DRIVER"`
	Pool     DatabasePoolConfig `yaml:"pool"`
	SQLite   SQLiteConfig      `yaml:"sqlite"`
	MySQL    MySQLConfig       `yaml:"mysql"`
	Postgres PostgresConfig    `yaml:"postgres"`
}

// DatabasePoolConfig defines optional SQL connection pool tuning.
type DatabasePoolConfig struct {
	MaxOpenConns    int    `yaml:"max_open_conns"`
	MaxIdleConns    int    `yaml:"max_idle_conns"`
	ConnMaxLifetime string `yaml:"conn_max_lifetime"`
	ConnMaxIdleTime string `yaml:"conn_max_idle_time"`
}

// SQLiteConfig contains SQLite specific settings.
type SQLiteConfig struct {
	Path string `yaml:"path" env:"RAINBOW_SQLITE_PATH"`
}

// MySQLConfig contains MySQL specific connection details.
type MySQLConfig struct {
	DSN string `yaml:"dsn" env:"RAINBOW_MYSQL_DSN"`
}

// PostgresConfig contains PostgreSQL specific connection details.
type PostgresConfig struct {
	DSN string `yaml:"dsn" env:"RAINBOW_POSTGRES_DSN"`
}

// Load reads a YAML configuration file from the provided path using
// oekit/core/config strict decoding and 12-factor environment overlay.
// If the path is absolute, it reads directly from that path.
// If the path is relative, it searches in the current working directory first,
// then next to the binary executable.
func Load(name string) (*Config, error) {
	cfg := defaultConfig()

	var configPath string
	if filepath.IsAbs(name) {
		configPath = name
	} else {
		configPath = findConfigFile(name)
	}
	if configPath == "" {
		logx.Default().Warn("config file not found, using defaults", "file", name)
		applyDefaults(cfg)
		if err := applyEnvOverlay(cfg); err != nil {
			return nil, err
		}
		if err := validateLoadedConfig(cfg); err != nil {
			return nil, err
		}
		return cfg, nil
	}

	logx.Default().Info("loading configuration", "path", configPath)
	var parsed Config
	if err := ekitconfig.LoadFile(configPath, &parsed, ekitconfig.WithStrict()); err != nil {
		return nil, errors.Wrap(err, "decode config", "path", configPath)
	}
	applyDefaults(&parsed)
	if err := applyEnvOverlay(&parsed); err != nil {
		return nil, err
	}
	if err := validateLoadedConfig(&parsed); err != nil {
		return nil, err
	}
	return &parsed, nil
}

func applyEnvOverlay(cfg *Config) error {
	if err := ekitconfig.ApplyEnvOverlay(cfg, ekitconfig.WithLenientEnv()); err != nil {
		return errors.Wrap(err, "apply env overlay")
	}
	return nil
}

func validateLoadedConfig(cfg *Config) error {
	if _, err := ValidateAuthConfig(cfg); err != nil {
		return err
	}
	if err := validateBackupConfig(cfg); err != nil {
		return err
	}
	if err := validateObservabilityConfig(cfg); err != nil {
		return err
	}
	if err := validateAIConfig(cfg); err != nil {
		return err
	}
	return nil
}

func validateBackupConfig(cfg *Config) error {
	keep, err := NormalizeBackupRollbackKeepCount(cfg.Backup.RollbackKeepCount)
	if err != nil {
		return err
	}
	cfg.Backup.RollbackKeepCount = keep
	return nil
}

// RedactedSummary returns a secret-free key-value view of Config for safe startup logging.
func (c *Config) RedactedSummary() map[string]any {
	if c == nil {
		return nil
	}
	return map[string]any{
		"server_address":    c.Server.Address,
		"server_base_path":  c.Server.BasePath,
		"database_driver":   c.Database.Driver,
		"storage_type":      c.Storage.Type,
		"redis_enabled":     c.Redis.Enabled,
		"auth_enabled":      AuthEnabled(c),
		"backup_enabled":    c.Backup.Enabled,
		"maintenance_ctrl":  c.Backup.Distributed.Enabled,
		"metrics_enabled":   c.Observability.Metrics.Enabled,
		"tracing_enabled":   c.Observability.Tracing.Enabled,
		"ai_enabled":        c.AI.Enabled,
		"ai_llm_provider":   logredact.Redact(c.AI.LLM.Provider),
		"ai_llm_model":      logredact.Redact(c.AI.LLM.Model),
		"ai_llm_configured": strings.TrimSpace(c.AI.LLM.BaseURL) != "" && strings.TrimSpace(c.AI.LLM.APIKey) != "",
		"log_level":         c.Log.Level,
		"log_json":          c.Log.JSON,
	}
}

// DatabasePoolLifetimes returns parsed connection lifetime durations with safe defaults.
func (p DatabasePoolConfig) DatabasePoolLifetimes() (maxLifetime, maxIdleTime time.Duration) {
	maxLifetime = time.Hour
	maxIdleTime = 30 * time.Minute
	if strings.TrimSpace(p.ConnMaxLifetime) != "" {
		if d := ekitconfig.ParseDuration(p.ConnMaxLifetime, time.Hour); d > 0 {
			maxLifetime = d
		}
	}
	if strings.TrimSpace(p.ConnMaxIdleTime) != "" {
		if d := ekitconfig.ParseDuration(p.ConnMaxIdleTime, 30*time.Minute); d > 0 {
			maxIdleTime = d
		}
	}
	return maxLifetime, maxIdleTime
}

// DefaultAllowedMIMETypes returns the single source of truth for allowed asset upload MIME types.
func DefaultAllowedMIMETypes() []string {
	return []string{
		// 常见图片格式
		"image/jpeg",               // .jpg, .jpeg
		"image/png",                // .png
		"image/gif",                // .gif
		"image/webp",               // .webp
		"image/svg+xml",            // .svg
		"image/bmp",                // .bmp
		"image/x-ms-bmp",           // .bmp (Windows)
		"image/tiff",               // .tif, .tiff
		"image/x-icon",             // .ico
		"image/vnd.microsoft.icon", // .ico
		"image/heic",               // .heic (iOS)
		"image/heif",               // .heif
		// 压缩包格式
		"application/zip",              // .zip
		"application/x-zip-compressed", // .zip
		"application/x-rar-compressed", // .rar
		"application/x-7z-compressed",  // .7z
		"application/x-tar",            // .tar
		"application/gzip",             // .gz
		"application/x-gzip",           // .gz
		"application/x-bzip2",          // .bz2
		// 字体文件格式
		"font/ttf",               // .ttf
		"font/otf",               // .otf
		"font/woff",              // .woff
		"font/woff2",             // .woff2
		"application/x-font-ttf", // .ttf
		"application/x-font-otf", // .otf
		"application/font-woff",  // .woff
		"application/font-woff2", // .woff2
		// 文档格式
		"application/pdf",    // .pdf
		"application/msword", // .doc
		"application/vnd.openxmlformats-officedocument.wordprocessingml.document", // .docx
		"application/vnd.ms-excel", // .xls
		"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",         // .xlsx
		"application/vnd.ms-powerpoint",                                             // .ppt
		"application/vnd.openxmlformats-officedocument.presentationml.presentation", // .pptx
		// 文本格式
		"text/plain",       // .txt
		"text/csv",         // .csv
		"text/html",        // .html
		"text/css",         // .css
		"text/javascript",  // .js
		"application/json", // .json
		"application/xml",  // .xml
		"text/xml",         // .xml
		// 音视频格式
		"audio/mpeg",      // .mp3
		"audio/wav",       // .wav
		"audio/ogg",       // .ogg
		"video/mp4",       // .mp4
		"video/mpeg",      // .mpeg
		"video/webm",      // .webm
		"video/quicktime", // .mov
	}
}

func defaultConfig() *Config {
	return &Config{
		Server: ServerConfig{
			Address: ":8080",
		},
		Database: DatabaseConfig{
			Driver: "sqlite",
			SQLite: SQLiteConfig{
				Path: "data/resource.db",
			},
		},
		CORS: CORSConfig{
			AllowOrigin:      "*",
			AllowMethods:     "GET,POST,PUT,DELETE,OPTIONS",
			AllowHeaders:     "*",
			AllowCredentials: false,
		},
		Intranet: IntranetConfig{
			Enabled: false,
		},
		Upload: UploadConfig{
			MaxSize:      10 * 1024 * 1024, // 10MB
			AllowedTypes: DefaultAllowedMIMETypes(),
		},
		Storage: StorageConfig{
			Type: "local",
			Minio: MinioConfig{
				Endpoint: "localhost:9000",
				Bucket:   "rainbow-bridge",
				Region:   "us-east-1",
			},
		},
		Log: LogConfig{
			Level:      "info",
			Output:     "stdout",
			File:       "logs/rainbow-bridge.log",
			MaxSize:    100,
			MaxBackups: 10,
			MaxAge:     30,
			Compress:   true,
			JSON:       false,
		},
	}
}

func applyDefaults(cfg *Config) {
	if cfg.Server.Address == "" {
		cfg.Server.Address = ":8080"
	}
	if cfg.Database.Driver == "" {
		cfg.Database.Driver = "sqlite"
	}
	if cfg.Database.SQLite.Path == "" {
		cfg.Database.SQLite.Path = "data/resource.db"
	}
	if cfg.Storage.Type == "" {
		cfg.Storage.Type = "local"
	}
	if cfg.Storage.Minio.Endpoint == "" {
		cfg.Storage.Minio.Endpoint = "localhost:9000"
	}
	if cfg.Storage.Minio.Bucket == "" {
		cfg.Storage.Minio.Bucket = "rainbow-bridge"
	}
	if cfg.Storage.Minio.Region == "" {
		cfg.Storage.Minio.Region = "us-east-1"
	}
	if len(cfg.Upload.AllowedTypes) == 0 {
		cfg.Upload.AllowedTypes = DefaultAllowedMIMETypes()
	}
	if cfg.Log.Level == "" {
		cfg.Log.Level = "info"
	}
	if cfg.Log.Output == "" {
		cfg.Log.Output = "stdout"
	}
	if cfg.Log.File == "" {
		cfg.Log.File = "logs/rainbow-bridge.log"
	}
	if cfg.Log.MaxSize <= 0 {
		cfg.Log.MaxSize = 100
	}
	if cfg.Log.MaxBackups <= 0 {
		cfg.Log.MaxBackups = 10
	}
	if cfg.Log.MaxAge <= 0 {
		cfg.Log.MaxAge = 30
	}
	if cfg.Backup.RollbackKeepCount == 0 {
		cfg.Backup.RollbackKeepCount = DefaultBackupRollbackKeepCount
	}
	ApplyAuthDefaults(cfg)
	applyObservabilityDefaults(&cfg.Observability)
	applyAIDefaults(&cfg.AI)
}

// findConfigFile searches for a config file in the current directory first,
// then next to the binary executable. Returns the full path or empty string.
func findConfigFile(name string) string {
	if _, err := os.Stat(name); err == nil {
		abs, _ := filepath.Abs(name)
		return abs
	}

	exe, err := os.Executable()
	if err == nil {
		exeDir := filepath.Dir(exe)
		candidate := filepath.Join(exeDir, name)
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}

	return ""
}

// NormalizeBasePath cleans up user input and returns a URL path prefix suitable for routing.
func NormalizeBasePath(input string) string {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return ""
	}
	cleaned := path.Clean("/" + strings.TrimPrefix(trimmed, "/"))
	if cleaned == "." || cleaned == "/" {
		return ""
	}
	return strings.TrimSuffix(cleaned, "/")
}
