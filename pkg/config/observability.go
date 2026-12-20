package config

import (
	"strings"

	"github.com/oekit/pkg/errors"
)

// ObservabilityConfig configures Prometheus metrics and OpenTelemetry tracing.
type ObservabilityConfig struct {
	Metrics MetricsConfig `yaml:"metrics"`
	Tracing TracingConfig `yaml:"tracing"`
}

// MetricsConfig configures the Prometheus /metrics HTTP endpoint.
type MetricsConfig struct {
	Enabled bool   `yaml:"enabled" env:"RAINBOW_METRICS_ENABLED"`
	Path    string `yaml:"path" env:"RAINBOW_METRICS_PATH"`
}

// TracingConfig configures OpenTelemetry OTLP trace/metric export.
type TracingConfig struct {
	Enabled     bool              `yaml:"enabled" env:"OTEL_SDK_ENABLED"`
	ServiceName string            `yaml:"service_name" env:"OTEL_SERVICE_NAME"`
	Endpoint    string            `yaml:"endpoint" env:"OTEL_EXPORTER_OTLP_ENDPOINT"`
	Protocol    string            `yaml:"protocol" env:"OTEL_EXPORTER_OTLP_PROTOCOL"`
	Insecure    bool              `yaml:"insecure" env:"OTEL_EXPORTER_OTLP_INSECURE"`
	SampleRate  float64           `yaml:"sample_rate" env:"OTEL_TRACES_SAMPLER_ARG"`
	Headers     map[string]string `yaml:"headers"`
}

func applyObservabilityDefaults(cfg *ObservabilityConfig) {
	if strings.TrimSpace(cfg.Metrics.Path) == "" {
		cfg.Metrics.Path = "/metrics"
	}
	if !strings.HasPrefix(cfg.Metrics.Path, "/") {
		cfg.Metrics.Path = "/" + cfg.Metrics.Path
	}
	if strings.TrimSpace(cfg.Tracing.ServiceName) == "" {
		cfg.Tracing.ServiceName = "rainbow-bridge"
	}
	if strings.TrimSpace(cfg.Tracing.Protocol) == "" {
		cfg.Tracing.Protocol = "grpc"
	}
	if cfg.Tracing.SampleRate == 0 {
		cfg.Tracing.SampleRate = 1.0
	}
}

func validateObservabilityConfig(cfg *Config) error {
	p := strings.ToLower(strings.TrimSpace(cfg.Observability.Tracing.Protocol))
	if p != "" && p != "grpc" && p != "http" {
		return errors.Newf("observability.tracing.protocol must be grpc or http, got %q", cfg.Observability.Tracing.Protocol)
	}
	cfg.Observability.Tracing.Protocol = p
	return nil
}
