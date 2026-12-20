package audit

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oekit/pkg/distlock"
	"github.com/oekit/pkg/distlock/locallock"
	"github.com/yi-nology/rainbow_bridge/biz/dal/model"
	"github.com/yi-nology/rainbow_bridge/pkg/database"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func openAuditTestDB(t *testing.T, dbPath string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(database.OpenSQLiteDialector(dbPath+"?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("sql.DB: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

type testLockerAdapter struct {
	inner distlock.Locker
}

func (a testLockerAdapter) Acquire(ctx context.Context) (string, error) {
	return a.inner.Lock(ctx, auditChainTestLockKey, 10*time.Second, 5*time.Second)
}

func (a testLockerAdapter) SafeRelease(ctx context.Context, lockID string) error {
	return distlock.ReleaseUncancelable(context.WithoutCancel(ctx), a.inner, auditChainTestLockKey, lockID)
}

const auditChainTestLockKey = "rainbow_bridge:audit_chain_append"

func runMultiReplicaAuditStorm(t *testing.T, withDistributedLocker bool) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "audit_storm.db")
	initDB := openAuditTestDB(t, dbPath)
	if err := initDB.AutoMigrate(&model.AuditChainEntry{}); err != nil {
		t.Fatalf("migrate AuditChainEntry: %v", err)
	}

	var sharedLocker DistributedLocker
	if withDistributedLocker {
		lk, lkErr := locallock.New()
		if lkErr != nil {
			t.Fatalf("locallock.New: %v", lkErr)
		}
		sharedLocker = testLockerAdapter{inner: lk}
	}

	const (
		replicas      = 5
		writesPerPod  = 5
		expectedTotal = replicas * writesPerPod
	)
	ledgers := make([]*Ledger, replicas)
	for i := 0; i < replicas; i++ {
		l, err := NewLedger(openAuditTestDB(t, dbPath))
		if err != nil {
			t.Fatalf("NewLedger %d: %v", i, err)
		}
		if sharedLocker != nil {
			l.SetLocker(sharedLocker)
		}
		ledgers[i] = l
	}

	var (
		wg      sync.WaitGroup
		okCount atomic.Int32
		startCh = make(chan struct{})
	)
	ctx := context.Background()
	for i := 0; i < replicas; i++ {
		pod := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startCh
			for j := 0; j < writesPerPod; j++ {
				row, err := ledgers[pod].Record(ctx, EntryInput{
					Actor:        "pod-" + string(rune('a'+pod)),
					Action:       "config.update",
					ResourceType: "config",
					ResourceID:   "banner.title",
					Scope:        "prod/web",
					Summary:      "concurrent write",
					Detail:       map[string]any{"pod": pod, "iter": j, "at": time.Now().UTC().UnixNano()},
				})
				if err != nil {
					t.Errorf("pod %d iter %d Record failed: %v", pod, j, err)
					return
				}
				if row != nil && row.Seq >= 1 {
					okCount.Add(1)
				}
			}
		}()
	}
	close(startCh)
	wg.Wait()

	if okCount.Load() != expectedTotal {
		t.Fatalf("expected %d persisted audit entries across %d replicas, got %d", expectedTotal, replicas, okCount.Load())
	}
	rep, err := ledgers[0].Verify(ctx)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if !rep.Valid || rep.Total != expectedTotal || rep.Checked != expectedTotal {
		t.Fatalf("expected valid chain of %d entries, got %+v", expectedTotal, rep)
	}
}

func TestMultiReplicaAuditChainConcurrentWithDistributedLocker(t *testing.T) {
	runMultiReplicaAuditStorm(t, true)
}

func TestMultiReplicaAuditChainConcurrentWithoutDistributedLocker(t *testing.T) {
	runMultiReplicaAuditStorm(t, false)
}
