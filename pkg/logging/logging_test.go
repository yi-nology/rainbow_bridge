package logging

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/oekit/logx"
	"github.com/yi-nology/rainbow_bridge/pkg/config"
)

func TestInitializeJSONAndFileRotationWithRedaction(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "app.log")
	cfg := &config.LogConfig{
		Level:      "info",
		Output:     "file",
		File:       logPath,
		MaxSize:    10,
		MaxBackups: 2,
		MaxAge:     7,
		JSON:       true,
	}

	if err := Initialize(cfg); err != nil {
		t.Fatalf("Initialize failed: %v", err)
	}
	defer func() { _ = Close() }()

	logx.Default().Info("db connect postgres://admin:supersecretpass@db.internal:5432/app", "password", "my-secret-value")
	Audit().Info("release approved", "release_version", "v3", "token", "tok_123456")
	if err := Sync(); err != nil {
		t.Fatalf("Sync failed: %v", err)
	}

	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log file: %v", err)
	}
	content := string(raw)
	if !strings.Contains(content, `"msg"`) {
		t.Fatalf("expected JSON structured log output, got: %s", content)
	}
	if strings.Contains(content, "supersecretpass") || strings.Contains(content, "my-secret-value") {
		t.Fatalf("expected secrets to be redacted from logs, got: %s", content)
	}
	if strings.Contains(content, "tok_123456") {
		t.Fatalf("expected token field to be redacted from audit log, got: %s", content)
	}
}

func slogAnyFormat(format string, args ...any) string {
	return fmt.Sprintf(format, args...)
}
