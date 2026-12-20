package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/oekit/pkg/errors"
	"github.com/oekit/pkg/timex"
	"github.com/yi-nology/goagent-kernel/contract"
	"github.com/yi-nology/goagent-kernel/eventbus"
	"github.com/yi-nology/goagent-kernel/reconcile"
	"github.com/yi-nology/goagent-runtime/control"
	"gorm.io/gorm"
)

// AIControlState persists goagent-runtime/control.State rows across replicas using
// database-level optimistic CAS on version (replacing single-pod .control.json).
type AIControlState struct {
	SessionID string    `gorm:"primaryKey;size:128" json:"session_id"`
	Version   uint64    `gorm:"not null;default:0;index" json:"version"`
	Epoch     uint64    `gorm:"not null;default:1" json:"epoch"`
	Paused    bool      `gorm:"not null;default:false;index" json:"paused"`
	Cancelled bool      `gorm:"not null;default:false;index" json:"cancelled"`
	StateJSON string    `gorm:"type:text;not null" json:"state_json"`
	UpdatedAt time.Time `gorm:"index" json:"updated_at"`
}

func (AIControlState) TableName() string {
	return "ai_control_state"
}

// GormControlStore implements goagent-runtime/control.Store on top of GORM so
// pause/resume/cancel/steer state is shared and CAS-coordinated across all replicas.
type GormControlStore struct {
	db    *gorm.DB
	clock timex.Clock
}

var _ control.Store = (*GormControlStore)(nil)

func NewGormControlStore(db *gorm.DB) *GormControlStore {
	return &GormControlStore{
		db:    db,
		clock: timex.SystemClock{},
	}
}

func (s *GormControlStore) Load(ctx context.Context, sessionID string) (control.State, error) {
	if err := ctx.Err(); err != nil {
		return control.State{}, err
	}
	if strings.TrimSpace(sessionID) == "" {
		return control.State{}, errors.Wrap(control.ErrInvalidRequest, "control: empty session ID")
	}
	var row AIControlState
	if err := s.db.WithContext(ctx).Where("session_id = ?", sessionID).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return control.State{}, control.ErrNotFound
		}
		return control.State{}, errors.Wrap(err, "control: load state from db", "session_id", sessionID)
	}
	var st control.State
	if err := json.Unmarshal([]byte(row.StateJSON), &st); err != nil {
		return control.State{}, errors.Wrap(err, "control: decode state json", "session_id", sessionID)
	}
	return st, nil
}

func (s *GormControlStore) CAS(ctx context.Context, expectedVersion uint64, next control.State) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if strings.TrimSpace(next.SessionID) == "" {
		return 0, errors.Wrap(control.ErrInvalidRequest, "control: state missing session ID")
	}
	if next.Version != expectedVersion+1 {
		return 0, errors.Wrap(control.ErrInvalidRequest, fmt.Sprintf(
			"control: next version must be expectedVersion+1 (expected=%d next=%d)", expectedVersion, next.Version))
	}
	if next.Epoch == 0 {
		return 0, errors.Wrap(control.ErrInvalidRequest, "control: state missing epoch")
	}

	raw, err := json.Marshal(next)
	if err != nil {
		return 0, errors.Wrap(err, "control: marshal state")
	}
	now := s.clock.Now().UTC()
	if next.UpdatedAt.IsZero() {
		next.UpdatedAt = now
		if reRaw, mErr := json.Marshal(next); mErr == nil {
			raw = reRaw
		}
	}

	var committedVersion uint64
	err = runWithSQLRetry(ctx, func() error {
		return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if expectedVersion == 0 {
				var existing AIControlState
				findErr := lockTx(tx).Where("session_id = ?", next.SessionID).First(&existing).Error
				if findErr == nil {
					return errors.Wrap(control.ErrStale, fmt.Sprintf("control: session %q already exists", next.SessionID))
				}
				if !errors.Is(findErr, gorm.ErrRecordNotFound) {
					return findErr
				}
				row := AIControlState{
					SessionID: next.SessionID,
					Version:   next.Version,
					Epoch:     next.Epoch,
					Paused:    next.Paused,
					Cancelled: next.Cancelled,
					StateJSON: string(raw),
					UpdatedAt: next.UpdatedAt,
				}
				if createErr := tx.Create(&row).Error; createErr != nil {
					return createErr
				}
				committedVersion = next.Version
				return nil
			}

			var existing AIControlState
			findErr := lockTx(tx).Where("session_id = ?", next.SessionID).First(&existing).Error
			if errors.Is(findErr, gorm.ErrRecordNotFound) {
				return errors.Wrap(control.ErrStale, fmt.Sprintf("control: session %q does not exist", next.SessionID))
			}
			if findErr != nil {
				return findErr
			}
			if existing.Version != expectedVersion {
				return errors.Wrap(control.ErrStale, fmt.Sprintf(
					"control: session %q version mismatch (expected=%d actual=%d)",
					next.SessionID, expectedVersion, existing.Version))
			}
			updates := map[string]any{
				"version":    next.Version,
				"epoch":      next.Epoch,
				"paused":     next.Paused,
				"cancelled":  next.Cancelled,
				"state_json": string(raw),
				"updated_at": next.UpdatedAt,
			}
			res := tx.Model(&AIControlState{}).
				Where("session_id = ? AND version = ?", next.SessionID, expectedVersion).
				Updates(updates)
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected != 1 {
				return errors.Wrap(control.ErrStale, fmt.Sprintf("control: concurrent CAS race on session %q", next.SessionID))
			}
			committedVersion = next.Version
			return nil
		})
	})
	if err != nil {
		return 0, err
	}
	return committedVersion, nil
}

// GormReconcileStore implements goagent-kernel/reconcile.Store over WorkflowRunMeta
// and WorkflowEventRow so crashed replicas' orphaned running workflows are converged
// deterministically to failed (deny-by-default, zero silent step replay).
type GormReconcileStore struct {
	db *gorm.DB
}

var _ reconcile.Store = (*GormReconcileStore)(nil)

func NewGormReconcileStore(db *gorm.DB) *GormReconcileStore {
	return &GormReconcileStore{db: db}
}

func (s *GormReconcileStore) ListRunning(ctx context.Context, owner string) ([]reconcile.Session, error) {
	q := s.db.WithContext(ctx).Where("status = ?", contract.StatusRunning)
	if owner != "" {
		// Must include empty owner (unowned rows) per reconcile.Store contract.
		q = q.Where("replica_id = ? OR replica_id = ''", owner)
	}
	var rows []WorkflowRunMeta
	if err := q.Order("created_at ASC").Find(&rows).Error; err != nil {
		return nil, errors.Wrap(err, "reconcile: list running workflow runs")
	}
	out := make([]reconcile.Session, 0, len(rows))
	for _, r := range rows {
		out = append(out, reconcile.Session{
			ID:        r.RunID,
			CaseID:    r.WorkflowType,
			Owner:     r.ReplicaID,
			CreatedAt: r.CreatedAt,
		})
	}
	return out, nil
}

func (s *GormReconcileStore) LastActivity(ctx context.Context, sessionID string) (time.Time, error) {
	var row WorkflowEventRow
	err := s.db.WithContext(ctx).
		Where("run_id = ?", sessionID).
		Order("created_at DESC").
		Select("created_at").
		First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, errors.Wrap(err, "reconcile: query last activity", "run_id", sessionID)
	}
	return row.CreatedAt.UTC(), nil
}

func (s *GormReconcileStore) ListBeats(_ context.Context) (map[string]time.Time, error) {
	// Peer heartbeats are explicitly disabled in Engine reconciler config (event-stall
	// + boot-anchor recovery only), so return empty map cleanly.
	return map[string]time.Time{}, nil
}

func (s *GormReconcileStore) ConvergeCAS(ctx context.Context, sessionID, from, to string, cause reconcile.Cause) (bool, error) {
	var updated bool
	err := runWithSQLRetry(ctx, func() error {
		return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			now := time.Now().UTC()
			summary := fmt.Sprintf("[%s] %s", cause.By, cause.Reason)
			updates := map[string]any{
				"status":     to,
				"summary":    summary,
				"updated_at": now,
			}
			res := tx.Model(&WorkflowRunMeta{}).
				Where("run_id = ? AND status = ?", sessionID, from).
				Updates(updates)
			if res.Error != nil {
				return res.Error
			}
			updated = res.RowsAffected == 1
			return nil
		})
	})
	return updated, err
}

func (s *GormReconcileStore) CloseBracket(ctx context.Context, sessionID, closedBy string) error {
	now := time.Now().UTC()
	payload, _ := json.Marshal(map[string]any{
		"run_id":    sessionID,
		"closed_by": closedBy,
		"at":        now.Format(time.RFC3339Nano),
	})
	row := WorkflowEventRow{
		RunID:     sessionID,
		EventType: "reconcile.closed",
		Payload:   string(payload),
		CreatedAt: now,
	}
	if err := s.db.WithContext(ctx).Create(&row).Error; err != nil {
		return errors.Wrap(err, "reconcile: persist close bracket event", "run_id", sessionID)
	}
	return nil
}

// publishReconcileEvent adapts reconcile.Pub to Engine's cross-replica SSE publisher.
func (e *Engine) publishReconcileEvent(runID, _ string, _ *uint64, typ, _ string, payload map[string]any) {
	if e == nil {
		return
	}
	e.publishKernelEvent(runID, eventbus.EventSessionFinished, map[string]any{
		"event":   typ,
		"payload": payload,
	})
}
