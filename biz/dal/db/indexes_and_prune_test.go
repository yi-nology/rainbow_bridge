package db

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yi-nology/rainbow_bridge/biz/dal/model"
	"github.com/yi-nology/rainbow_bridge/pkg/database"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestCompositeIndexesCreatedAndUsedByQueryPlanner(t *testing.T) {
	conn, err := gorm.Open(database.OpenSQLiteDialector(filepath.Join(t.TempDir(), "idx.db")),
		&gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, err := conn.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	if err := conn.AutoMigrate(
		&model.Config{},
		&model.Asset{},
		&model.ConfigReleaseVersion{},
		&model.ConfigReleaseEvent{},
		&model.AuditChainEntry{},
		&model.AuthUser{},
		&model.AuthSession{},
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}

	expectedIndexes := map[string][]string{
		"resource_config":        {"idx_config_scope_alias", "idx_config_scope_reskey", "idx_config_scope_updated"},
		"asset":                  {"idx_asset_scope_del"},
		"config_release_version": {"idx_release_version_scope_ver", "idx_release_version_scope_del_id"},
		"config_release_event":   {"idx_release_event_scope_seq"},
		"audit_chain_entry":      {"idx_audit_res_seq", "idx_audit_actor_seq", "idx_audit_action_seq"},
		"auth_sessions":          {"idx_auth_session_user_active"},
	}
	for table, want := range expectedIndexes {
		var names []string
		if err := conn.Raw("SELECT name FROM sqlite_master WHERE type='index' AND tbl_name = ?", table).Scan(&names).Error; err != nil {
			t.Fatalf("query indexes for %s: %v", table, err)
		}
		have := make(map[string]bool, len(names))
		for _, n := range names {
			have[n] = true
		}
		for _, idx := range want {
			if !have[idx] {
				t.Errorf("table %s missing composite index %s (have=%v)", table, idx, names)
			}
		}
	}

	// Verify SQLite query planner uses composite index for (scope_id, alias) lookup.
	var planRows []struct {
		Detail string `gorm:"column:detail"`
	}
	if err := conn.Raw("EXPLAIN QUERY PLAN SELECT * FROM resource_config WHERE scope_id = ? AND alias = ? AND deleted_at IS NULL", "s1", "k1").Scan(&planRows).Error; err != nil {
		t.Fatalf("explain query plan: %v", err)
	}
	joined := ""
	for _, r := range planRows {
		joined += r.Detail + "\n"
	}
	if !strings.Contains(joined, "idx_config_scope_alias") && !strings.Contains(joined, "idx_config_scope") {
		t.Fatalf("expected index usage for resource_config scope+alias query, got plan:\n%s", joined)
	}
}

func TestDeleteSessionsBeforePrunesExpiredAndRevokedKeepsActive(t *testing.T) {
	conn, err := gorm.Open(database.OpenSQLiteDialector(filepath.Join(t.TempDir(), "sess.db")),
		&gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, err := conn.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := conn.AutoMigrate(&model.AuthSession{}); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	dao := NewAuthDAO()
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	revokedAt := now.Add(-time.Hour)

	sessions := []model.AuthSession{
		{TokenHash: "h-active", UserID: 1, CredentialVersion: 1, CSRFToken: "c1", CreatedAt: now.Add(-time.Hour), LastSeenAt: now, ExpiresAt: now.Add(4 * time.Hour), IdleExpiresAt: now.Add(time.Hour)},
		{TokenHash: "h-expired-abs", UserID: 1, CredentialVersion: 1, CSRFToken: "c2", CreatedAt: now.Add(-10 * time.Hour), LastSeenAt: now.Add(-9 * time.Hour), ExpiresAt: now.Add(-time.Minute), IdleExpiresAt: now.Add(time.Hour)},
		{TokenHash: "h-expired-idle", UserID: 1, CredentialVersion: 1, CSRFToken: "c3", CreatedAt: now.Add(-3 * time.Hour), LastSeenAt: now.Add(-2 * time.Hour), ExpiresAt: now.Add(4 * time.Hour), IdleExpiresAt: now.Add(-time.Second)},
		{TokenHash: "h-revoked", UserID: 1, CredentialVersion: 1, CSRFToken: "c4", CreatedAt: now.Add(-time.Hour), LastSeenAt: now, ExpiresAt: now.Add(4 * time.Hour), IdleExpiresAt: now.Add(time.Hour), RevokedAt: &revokedAt},
	}
	for i := range sessions {
		if err := dao.CreateSession(ctx, conn, &sessions[i]); err != nil {
			t.Fatal(err)
		}
	}

	deleted, err := dao.DeleteSessionsBefore(ctx, conn, now, 100)
	if err != nil {
		t.Fatalf("DeleteSessionsBefore: %v", err)
	}
	if deleted != 3 {
		t.Fatalf("deleted = %d, want 3", deleted)
	}

	var remaining []model.AuthSession
	if err := conn.Find(&remaining).Error; err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 1 || remaining[0].TokenHash != "h-active" {
		t.Fatalf("expected only h-active remaining, got %+v", remaining)
	}
}
