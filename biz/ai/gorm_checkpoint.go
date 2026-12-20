package ai

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/oekit/pkg/errors"
	"github.com/yi-nology/goagent-kernel/checkpoint"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// AICheckpointSnapshot persists goagent-kernel/checkpoint.Snapshot rows inside Rainbow Bridge's DB
// so workflow approvals and completed steps survive process restarts across SQLite, MySQL, and Postgres.
type AICheckpointSnapshot struct {
	RunID         string    `gorm:"primaryKey;size:64" json:"run_id"`
	Seq           uint64    `gorm:"not null" json:"seq"`
	Status        string    `gorm:"size:32;not null" json:"status"`
	DoneJSON      string    `gorm:"type:text" json:"done_json"`
	FieldsJSON    string    `gorm:"type:text" json:"fields_json"`
	SchemaVersion uint32    `gorm:"not null;default:0" json:"schema_version"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// TableName returns the GORM table name for AICheckpointSnapshot.
func (AICheckpointSnapshot) TableName() string {
	return "ai_workflow_checkpoint"
}

type gormCheckpointStore struct {
	db *gorm.DB
}

func newGormCheckpointStore(db *gorm.DB) *gormCheckpointStore {
	return &gormCheckpointStore{db: db}
}

// SaveIfNewer implements checkpoint.StoreCAS with monotonic sequence enforcement.
func (s *gormCheckpointStore) SaveIfNewer(ctx context.Context, snap checkpoint.Snapshot) error {
	if s == nil || s.db == nil {
		return errors.New("checkpoint db not initialized")
	}
	if snap.RunID == "" || snap.Seq == 0 {
		return checkpoint.ErrStaleSeq
	}
	cloned := snap.Clone()
	doneBytes, _ := json.Marshal(cloned.Done)
	fieldsBytes, _ := json.Marshal(cloned.Fields)
	now := time.Now().UTC()

	var saveErr error
	for attempt := 0; attempt < 5; attempt++ {
		saveErr = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var existing AICheckpointSnapshot
			err := tx.Where("run_id = ?", cloned.RunID).First(&existing).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				row := AICheckpointSnapshot{
					RunID:         cloned.RunID,
					Seq:           cloned.Seq,
					Status:        cloned.Status,
					DoneJSON:      string(doneBytes),
					FieldsJSON:    string(fieldsBytes),
					SchemaVersion: cloned.SchemaVersion,
					UpdatedAt:     now,
				}
				if createErr := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error; createErr != nil {
					return createErr
				}
				var current AICheckpointSnapshot
				if err := tx.Where("run_id = ?", cloned.RunID).First(&current).Error; err != nil {
					return err
				}
				if current.Seq != cloned.Seq {
					return checkpoint.ErrStaleSeq
				}
				return nil
			}
			if err != nil {
				return err
			}
			if existing.Seq >= cloned.Seq {
				return checkpoint.ErrStaleSeq
			}
			res := tx.Model(&AICheckpointSnapshot{}).
				Where("run_id = ? AND seq < ?", cloned.RunID, cloned.Seq).
				Updates(map[string]any{
					"seq":            cloned.Seq,
					"status":         cloned.Status,
					"done_json":      string(doneBytes),
					"fields_json":    string(fieldsBytes),
					"schema_version": cloned.SchemaVersion,
					"updated_at":     now,
				})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 0 {
				return checkpoint.ErrStaleSeq
			}
			return nil
		})
		if saveErr == nil || !strings.Contains(saveErr.Error(), "SQLITE_BUSY") {
			return saveErr
		}
		time.Sleep(time.Duration(attempt+1) * 15 * time.Millisecond)
	}
	return saveErr
}

// Load implements checkpoint.StoreCAS.
func (s *gormCheckpointStore) Load(ctx context.Context, runID string) (checkpoint.Snapshot, error) {
	var row AICheckpointSnapshot
	err := s.db.WithContext(ctx).Where("run_id = ?", runID).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return checkpoint.Snapshot{}, checkpoint.ErrNotFound
	}
	if err != nil {
		return checkpoint.Snapshot{}, err
	}
	snap := checkpoint.Snapshot{
		RunID:         row.RunID,
		Seq:           row.Seq,
		Status:        row.Status,
		SchemaVersion: row.SchemaVersion,
	}
	if row.DoneJSON != "" {
		_ = json.Unmarshal([]byte(row.DoneJSON), &snap.Done)
	}
	if row.FieldsJSON != "" {
		_ = json.Unmarshal([]byte(row.FieldsJSON), &snap.Fields)
	}
	return snap, nil
}
