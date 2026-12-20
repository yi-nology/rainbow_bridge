package ai

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/oekit/pkg/errors"
	"github.com/yi-nology/goagent-kernel/checkpoint"
	"github.com/yi-nology/goagent-kernel/eventbus"
	"github.com/yi-nology/goagent-kernel/sideeffect"
	"github.com/yi-nology/goagent-runtime/storage"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// GormEventStore persists kernel eventbus.Event rows into ai_workflow_event.
type GormEventStore struct {
	db *gorm.DB
}

var _ eventbus.Store = (*GormEventStore)(nil)

func NewGormEventStore(db *gorm.DB) *GormEventStore {
	return &GormEventStore{db: db}
}

func (s *GormEventStore) Insert(ctx context.Context, ev eventbus.Event) (uint64, error) {
	payloadBytes, _ := json.Marshal(map[string]any{
		"payload": ev.Payload,
		"level":   ev.Level,
		"tenant":  ev.Tenant,
		"case_id": ev.CaseID,
	})
	row := WorkflowEventRow{
		RunID:     ev.SessionID,
		EventType: ev.Type,
		Payload:   string(payloadBytes),
		CreatedAt: ev.OccurredAt,
	}
	if err := s.db.WithContext(ctx).Create(&row).Error; err != nil {
		return 0, errors.Wrap(err, "persist eventbus event")
	}
	return row.ID, nil
}

// PruneOlderThan deletes persisted ai_workflow_event rows older than retention age
// in bounded batches so high-frequency SSE workflows cannot grow the table unboundedly.
func (s *GormEventStore) PruneOlderThan(ctx context.Context, olderThan time.Duration) (int64, error) {
	if s == nil || s.db == nil || olderThan <= 0 {
		return 0, nil
	}
	cutoff := time.Now().UTC().Add(-olderThan)
	var total int64
	const (
		batchSize  = 500
		maxBatches = 20
	)
	for i := 0; i < maxBatches; i++ {
		var ids []uint64
		if err := s.db.WithContext(ctx).Model(&WorkflowEventRow{}).
			Where("created_at < ?", cutoff).
			Order("id ASC").
			Limit(batchSize).
			Pluck("id", &ids).Error; err != nil {
			return total, errors.Wrap(err, "select expired ai_workflow_event rows")
		}
		if len(ids) == 0 {
			break
		}
		res := s.db.WithContext(ctx).Where("id IN ?", ids).Delete(&WorkflowEventRow{})
		if res.Error != nil {
			return total, errors.Wrap(res.Error, "delete expired ai_workflow_event rows")
		}
		total += res.RowsAffected
		if len(ids) < batchSize {
			break
		}
	}
	return total, nil
}

// GormStorageProvider implements goagent-runtime/storage.Provider and storage.JointCommitter
// on top of Rainbow Bridge's shared GORM database (SQLite / MySQL / PostgreSQL).
type GormStorageProvider struct {
	db          *gorm.DB
	checkpoints *gormCheckpointStore
	effects     *GormEffectStore
	events      *GormEventStore
}

var (
	_ storage.Provider       = (*GormStorageProvider)(nil)
	_ storage.JointCommitter = (*GormStorageProvider)(nil)
)

func NewGormStorageProvider(db *gorm.DB) *GormStorageProvider {
	return &GormStorageProvider{
		db:          db,
		checkpoints: newGormCheckpointStore(db),
		effects:     NewGormEffectStore(db),
		events:      NewGormEventStore(db),
	}
}

func (p *GormStorageProvider) Checkpoints() checkpoint.StoreCAS { return p.checkpoints }
func (p *GormStorageProvider) Effects() sideeffect.Store        { return p.effects }
func (p *GormStorageProvider) Events() eventbus.Store           { return p.events }

// CommitWithEvents atomically commits a monotonic checkpoint snapshot together with its outbox events.
func (p *GormStorageProvider) CommitWithEvents(ctx context.Context, snap checkpoint.Snapshot, events []eventbus.Event) error {
	return runWithSQLRetry(ctx, func() error {
		return p.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			txStore := &gormCheckpointStore{db: tx}
			if err := txStore.SaveIfNewer(ctx, snap); err != nil {
				return err
			}
			txEvents := &GormEventStore{db: tx}
			for _, ev := range events {
				if _, err := txEvents.Insert(ctx, ev); err != nil {
					return err
				}
			}
			return nil
		})
	})
}

// lockTx applies SELECT ... FOR UPDATE on dialects that support row-level locking (Postgres/MySQL).
// SQLite uses database-level write locks managed by the engine and rejects FOR UPDATE syntax.
func lockTx(tx *gorm.DB) *gorm.DB {
	if tx == nil || tx.Dialector == nil {
		return tx
	}
	dialect := strings.ToLower(tx.Dialector.Name())
	if dialect == "postgres" || dialect == "postgresql" || dialect == "mysql" {
		return tx.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	return tx
}
