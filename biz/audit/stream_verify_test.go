package audit

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/oekit/pkg/timex"
	"github.com/yi-nology/rainbow_bridge/biz/dal/model"
	"github.com/yi-nology/rainbow_bridge/pkg/database"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestStreamingVerifyMultiBatchTamperDetectionCursorAndCache(t *testing.T) {
	conn, err := gorm.Open(database.OpenSQLiteDialector(filepath.Join(t.TempDir(), "audit_stream.db")),
		&gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, err := conn.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := conn.AutoMigrate(&model.AuditChainEntry{}); err != nil {
		t.Fatal(err)
	}

	ledger, err := NewLedger(conn)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	ledger.clock = fixedAuditClock{t: now}

	ctx := context.Background()
	// Append 1005 entries (crosses the 1000-row streaming batch boundary).
	const totalRows = 1005
	var targetID string
	for i := 1; i <= totalRows; i++ {
		row, err := ledger.Record(ctx, EntryInput{
			Actor:        "admin",
			Action:       "config.update",
			ResourceType: "config",
			ResourceID:   "cfg-1",
			Summary:      "batch entry",
		})
		if err != nil {
			t.Fatalf("record %d: %v", i, err)
		}
		if i == 1003 {
			targetID = row.ID
		}
	}

	// 1. Streaming Verify succeeds across multiple batches.
	rep, err := ledger.Verify(ctx)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if !rep.Valid || rep.Total != totalRows || rep.Checked != totalRows {
		t.Fatalf("unexpected verify report: %+v", rep)
	}

	// 2. VerifyCached hits cache when head seq unchanged within TTL.
	c1, err := ledger.VerifyCached(ctx, time.Minute)
	if err != nil || !c1.Valid || !c1.VerifiedAt.Equal(rep.VerifiedAt) {
		t.Fatalf("expected cached verify hit, got rep=%+v err=%v", c1, err)
	}

	// Appending a new entry advances MAX(seq), immediately invalidating VerifyCached.
	ledger.clock = fixedAuditClock{t: now.Add(2 * time.Second)}
	if _, err := ledger.Record(ctx, EntryInput{
		Actor:        "admin",
		Action:       "release.activate",
		ResourceType: "release",
		ResourceID:   "v2",
		Summary:      "invalidates cache",
	}); err != nil {
		t.Fatal(err)
	}
	c2, err := ledger.VerifyCached(ctx, time.Minute)
	if err != nil || !c2.Valid || c2.Total != totalRows+1 || c2.VerifiedAt.Equal(rep.VerifiedAt) {
		t.Fatalf("expected fresh verify after append, got rep=%+v err=%v", c2, err)
	}

	// 3. Cursor pagination (AfterSeq > 0) returns ascending incremental rows (1003..1006).
	page, total, err := ledger.List(ctx, ListQuery{AfterSeq: 1002, Limit: 5})
	if err != nil || total != 4 || len(page) != 4 {
		t.Fatalf("after_seq list: len=%d total=%d err=%v", len(page), total, err)
	}
	if page[0].Seq != 1003 || page[1].Seq != 1004 || page[2].Seq != 1005 || page[3].Seq != 1006 {
		t.Fatalf("unexpected cursor sequence: %d, %d, %d, %d", page[0].Seq, page[1].Seq, page[2].Seq, page[3].Seq)
	}

	// 4. Tampering a row in batch 2 is caught with exact FirstBrokenSeq.
	if err := conn.Model(&model.AuditChainEntry{}).Where("id = ?", targetID).Update("summary", "tampered-value").Error; err != nil {
		t.Fatal(err)
	}
	badRep, err := ledger.Verify(ctx)
	if err != nil {
		t.Fatalf("Verify after tamper: %v", err)
	}
	if badRep.Valid || badRep.FirstBrokenSeq != 1003 || badRep.BrokenID != targetID {
		t.Fatalf("expected broken at seq=1003 id=%s, got %+v", targetID, badRep)
	}
}

type fixedAuditClock struct {
	timex.SystemClock
	t time.Time
}

func (c fixedAuditClock) Now() time.Time { return c.t }
