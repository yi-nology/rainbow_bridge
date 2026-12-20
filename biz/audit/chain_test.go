package audit

import (
	"context"
	"testing"

	"github.com/yi-nology/rainbow_bridge/biz/dal/model"
	"github.com/yi-nology/rainbow_bridge/pkg/database"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func openTestLedger(t *testing.T) (*Ledger, *gorm.DB) {
	t.Helper()
	db, err := gorm.Open(database.OpenSQLiteDialector(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&model.AuditChainEntry{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	ledger, err := NewLedger(db)
	if err != nil {
		t.Fatalf("NewLedger: %v", err)
	}
	return ledger, db
}

func TestAuditChainAppendRedactListAndVerify(t *testing.T) {
	ledger, db := openTestLedger(t)
	ctx := context.Background()

	for _, in := range []EntryInput{
		{
			Actor:        "admin",
			Action:       "config.create",
			ResourceType: "config",
			ResourceID:   "banner.title",
			Scope:        "default/default",
			Summary:      "created banner.title with api_key=sk-secret-999",
			Detail:       map[string]any{"password": "top-secret-password", "alias": "banner.title"},
		},
		{
			Actor:        "admin",
			Action:       "release.activate",
			ResourceType: "release",
			ResourceID:   "v2",
			Scope:        "default/default",
			Summary:      "activated release v2",
		},
		{
			Actor:        "admin",
			Action:       "ai.review.approve",
			ResourceType: "workflow",
			ResourceID:   "run-001",
			Scope:        "default/default",
			Summary:      "approved draft patch after review",
		},
	} {
		if _, err := ledger.Record(ctx, in); err != nil {
			t.Fatalf("Record(%s) failed: %v", in.Action, err)
		}
	}

	rows, total, err := ledger.List(ctx, ListQuery{Limit: 10})
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if total != 3 || len(rows) != 3 {
		t.Fatalf("expected 3 rows, got total=%d len=%d", total, len(rows))
	}
	if rows[0].EntryHash == "" || rows[1].PrevHash != rows[2].EntryHash || rows[0].PrevHash != rows[1].EntryHash {
		t.Fatalf("hash chain links are broken: seq1=%+v seq2=%+v seq3=%+v", rows[0], rows[1], rows[2])
	}

	// Verify secrets are redacted in persisted records (rows is DESC: rows[0]=seq3, rows[2]=seq1)
	if rows[2].Summary == "" || contains(rows[2].Summary, "sk-secret-999") {
		t.Fatalf("expected secret in summary to be redacted, got %q", rows[2].Summary)
	}
	if contains(rows[2].DetailJSON, "top-secret-password") {
		t.Fatalf("expected secret in detail_json to be redacted, got %q", rows[2].DetailJSON)
	}

	report, err := ledger.Verify(ctx)
	if err != nil {
		t.Fatalf("Verify failed: %v", err)
	}
	if !report.Valid || report.Total != 3 {
		t.Fatalf("expected valid chain of 3, got %+v", report)
	}

	// Mutate row 2 silently in DB and ensure Verify catches the exact broken sequence
	if err := db.Model(&model.AuditChainEntry{}).Where("seq = ?", 2).Update("summary", "TAMPERED").Error; err != nil {
		t.Fatalf("tamper row: %v", err)
	}
	tamperedReport, err := ledger.Verify(ctx)
	if err != nil {
		t.Fatalf("Verify after tamper failed: %v", err)
	}
	if tamperedReport.Valid {
		t.Fatal("expected tampered audit chain to fail verification")
	}
	if tamperedReport.FirstBrokenSeq != 2 {
		t.Fatalf("expected FirstBrokenSeq=2, got %d", tamperedReport.FirstBrokenSeq)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
