package ai

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/oekit/pkg/errors"
	"github.com/oekit/pkg/timex"
	"github.com/yi-nology/goagent-kernel/taskboard"
	"gorm.io/gorm"
)

// AIBoardTask persists goagent-kernel/taskboard.Task rows so multiple Rainbow Bridge replicas
// coordinate exclusive workflow run ownership via workflow.BoardRunGate.
type AIBoardTask struct {
	ID        string    `gorm:"primaryKey;size:191" json:"id"`
	Title     string    `gorm:"size:255;not null;default:''" json:"title"`
	DepsJSON  string    `gorm:"type:text" json:"deps_json"`
	State     string    `gorm:"size:32;not null;index" json:"state"`
	Owner     string    `gorm:"size:128;not null;default:''" json:"owner"`
	Token     string    `gorm:"size:128;not null;default:''" json:"token"`
	Fence     uint64    `gorm:"not null;default:0" json:"fence"`
	UntilMS   int64     `gorm:"not null;default:0;index" json:"until_ms"`
	Seq       uint64    `gorm:"not null;default:0" json:"seq"`
	RunID     string    `gorm:"size:64;not null;default:'';index" json:"run_id"`
	UpdatedAt time.Time `json:"updated_at"`
}

// TableName returns the GORM table name for AIBoardTask.
func (AIBoardTask) TableName() string {
	return "ai_board_task"
}

// GormBoardStore implements goagent-kernel/taskboard.Board on top of Rainbow Bridge's GORM DB
// (SQLite / MySQL / PostgreSQL), enabling cross-replica exclusive workflow ownership.
type GormBoardStore struct {
	db    *gorm.DB
	clock timex.Clock
}

var _ taskboard.Board = (*GormBoardStore)(nil)

// NewGormBoardStore creates a shared cross-replica taskboard.Board backed by GORM.
func NewGormBoardStore(db *gorm.DB) *GormBoardStore {
	return &GormBoardStore{
		db:    db,
		clock: timex.SystemClock{},
	}
}

func (b *GormBoardStore) SetClock(c timex.Clock) {
	if c != nil {
		b.clock = c
	}
}

func (b *GormBoardStore) List(ctx context.Context) ([]taskboard.Task, error) {
	var rows []AIBoardTask
	if err := b.db.WithContext(ctx).Order("id ASC").Find(&rows).Error; err != nil {
		return nil, errors.Wrap(err, "list board tasks")
	}
	out := make([]taskboard.Task, 0, len(rows))
	for _, r := range rows {
		out = append(out, rowToBoardTask(r).Clone())
	}
	return out, nil
}

// Claim atomically claims a task (creating an open task row if the workflow runID is new)
// and mints a fresh 128-bit lease token + strictly increasing takeover fence.
func (b *GormBoardStore) Claim(ctx context.Context, id taskboard.TaskID, agent taskboard.AgentID, req taskboard.ClaimRequest) (taskboard.Task, error) {
	if strings.TrimSpace(string(id)) == "" || strings.TrimSpace(string(agent)) == "" {
		return taskboard.Task{}, errors.New("taskboard: task ID and agent ID are required")
	}
	token, err := taskboard.MintLeaseToken()
	if err != nil {
		return taskboard.Task{}, errors.Wrap(err, "taskboard: mint lease token")
	}

	var out taskboard.Task
	err = runWithSQLRetry(ctx, func() error {
		return b.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			now := b.clock.Now().UTC()
			var row AIBoardTask
			findErr := lockTx(tx).Where("id = ?", string(id)).First(&row).Error
			if errors.Is(findErr, gorm.ErrRecordNotFound) {
				untilMS := int64(0)
				if req.TTL > 0 {
					untilMS = now.Add(req.TTL).UnixMilli()
				}
				row = AIBoardTask{
					ID:        string(id),
					Title:     string(id),
					DepsJSON:  "[]",
					State:     string(taskboard.StateClaimed),
					Owner:     string(agent),
					Token:     token,
					Fence:     1,
					UntilMS:   untilMS,
					Seq:       1,
					RunID:     strings.TrimPrefix(string(id), "runown/"),
					UpdatedAt: now,
				}
				if createErr := tx.Create(&row).Error; createErr != nil {
					return createErr
				}
				out = rowToBoardTask(row).Clone()
				return nil
			}
			if findErr != nil {
				return findErr
			}

			// Delegate claimability & live-lease judgment strictly to goagent-kernel/taskboard.
			cur := rowToBoardTask(row)
			if cerr := cur.State.Claimable(); cerr != nil {
				return errors.Wrap(cerr, "taskboard: task not claimable", "task", string(id), "state", string(cur.State))
			}
			if err := verifyBoardDepsDone(ctx, tx, cur.Deps); err != nil {
				return err
			}
			if taskboard.LeaseHeld(cur, now) {
				return errors.Wrap(taskboard.ErrTaken, "taskboard: task already claimed by another active replica",
					"task", string(id), "owner", cur.Owner)
			}

			untilMS := int64(0)
			if req.TTL > 0 {
				untilMS = now.Add(req.TTL).UnixMilli()
			}
			updates := map[string]any{
				"state":      string(taskboard.StateClaimed),
				"owner":      string(agent),
				"token":      token,
				"fence":      uint64(cur.Lease.Fence) + 1,
				"until_ms":   untilMS,
				"seq":        row.Seq + 1,
				"updated_at": now,
			}
			if res := tx.Model(&AIBoardTask{}).Where("id = ?", string(id)).Updates(updates); res.Error != nil {
				return res.Error
			} else if res.RowsAffected != 1 {
				return errors.Wrap(taskboard.ErrTaken, "taskboard: concurrent claim race", "task", string(id))
			}
			row.State = string(taskboard.StateClaimed)
			row.Owner = string(agent)
			row.Token = token
			row.Fence = uint64(cur.Lease.Fence) + 1
			row.UntilMS = untilMS
			row.Seq++
			out = rowToBoardTask(row).Clone()
			return nil
		})
	})
	if err != nil {
		return taskboard.Task{}, err
	}
	return out, nil
}

// Release releases a claimed lease strictly by token (without rejecting expired leases).
func (b *GormBoardStore) Release(ctx context.Context, id taskboard.TaskID, token string) error {
	if token == "" {
		return taskboard.ErrLeaseLost
	}
	return runWithSQLRetry(ctx, func() error {
		return b.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var row AIBoardTask
			if err := lockTx(tx).Where("id = ?", string(id)).First(&row).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return errors.Wrap(taskboard.ErrLeaseLost, "taskboard: task not found on release", "task", string(id))
				}
				return err
			}
			if row.Token != token {
				return errors.Wrap(taskboard.ErrLeaseLost, "taskboard: lease token mismatch on release", "task", string(id))
			}
			return tx.Model(&AIBoardTask{}).Where("id = ?", string(id)).Updates(map[string]any{
				"state":      string(taskboard.StateOpen),
				"owner":      "",
				"token":      "",
				"until_ms":   0,
				"seq":        row.Seq + 1,
				"updated_at": b.clock.Now().UTC(),
			}).Error
		})
	})
}

// Complete transitions a claimed task to terminal StateDone, requiring matching token AND unexpired lease.
func (b *GormBoardStore) Complete(ctx context.Context, id taskboard.TaskID, token string) error {
	if token == "" {
		return taskboard.ErrLeaseLost
	}
	return runWithSQLRetry(ctx, func() error {
		return b.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			now := b.clock.Now().UTC()
			var row AIBoardTask
			if err := lockTx(tx).Where("id = ?", string(id)).First(&row).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return errors.Wrap(taskboard.ErrLeaseLost, "taskboard: task not found on complete", "task", string(id))
				}
				return err
			}
			cur := rowToBoardTask(row)
			if cur.State == taskboard.StateDone {
				return nil
			}
			if cur.Lease.Token != token || !taskboard.LeaseHeld(cur, now) {
				return errors.Wrap(taskboard.ErrLeaseLost, "taskboard: lease lost or expired on complete", "task", string(id))
			}
			return tx.Model(&AIBoardTask{}).Where("id = ?", string(id)).Updates(map[string]any{
				"state":      string(taskboard.StateDone),
				"owner":      "",
				"token":      "",
				"until_ms":   0,
				"seq":        row.Seq + 1,
				"updated_at": now,
			}).Error
		})
	})
}

// PruneExpired removes completed, stale open, or long-expired taskboard rows older than
// olderThan so ai_board_task stays bounded on long-running multi-replica clusters.
// Live claimed leases are never deleted.
func (b *GormBoardStore) PruneExpired(ctx context.Context, olderThan time.Duration) (int64, error) {
	if b == nil || b.db == nil || olderThan <= 0 {
		return 0, nil
	}
	now := b.clock.Now().UTC()
	cutoff := now.Add(-olderThan)
	nowMS := now.UnixMilli()
	var affected int64
	err := runWithSQLRetry(ctx, func() error {
		res := b.db.WithContext(ctx).
			Where("updated_at < ? AND (state IN ? OR (state = ? AND until_ms > 0 AND until_ms < ?))",
				cutoff,
				[]string{string(taskboard.StateDone), string(taskboard.StateOpen)},
				string(taskboard.StateClaimed),
				nowMS,
			).
			Delete(&AIBoardTask{})
		if res.Error != nil {
			return res.Error
		}
		affected = res.RowsAffected
		return nil
	})
	return affected, err
}

func verifyBoardDepsDone(ctx context.Context, tx *gorm.DB, deps []taskboard.TaskID) error {
	for _, d := range deps {
		var row AIBoardTask
		err := tx.Where("id = ?", string(d)).First(&row).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return errors.Wrap(taskboard.ErrBlocked, "taskboard: dependency missing", "dep", string(d))
		}
		if err != nil {
			return err
		}
		if taskboard.State(row.State) != taskboard.StateDone {
			return errors.Wrap(taskboard.ErrBlocked, "taskboard: dependency not done", "dep", string(d))
		}
	}
	return nil
}

func rowToBoardTask(r AIBoardTask) taskboard.Task {
	var deps []taskboard.TaskID
	if r.DepsJSON != "" && r.DepsJSON != "[]" {
		var raw []string
		if err := json.Unmarshal([]byte(r.DepsJSON), &raw); err == nil && len(raw) > 0 {
			deps = make([]taskboard.TaskID, len(raw))
			for i, s := range raw {
				deps[i] = taskboard.TaskID(s)
			}
		}
	}
	var expiresAt time.Time
	if r.UntilMS > 0 {
		expiresAt = time.UnixMilli(r.UntilMS).UTC()
	}
	return taskboard.Task{
		ID:    taskboard.TaskID(r.ID),
		Title: r.Title,
		Deps:  deps,
		State: taskboard.State(r.State),
		Owner: taskboard.AgentID(r.Owner),
		Seq:   r.Seq,
		Lease: taskboard.Lease{Token: r.Token, Fence: taskboard.Fence(r.Fence), Until: expiresAt},
	}
}

func runWithSQLRetry(ctx context.Context, fn func() error) error {
	var err error
	for attempt := 0; attempt < 6; attempt++ {
		err = fn()
		if err == nil {
			return nil
		}
		if !isTransientSQLError(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt+1) * 10 * time.Millisecond):
		}
	}
	return err
}

func isTransientSQLError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "SQLITE_BUSY") ||
		strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "deadlock detected")
}
