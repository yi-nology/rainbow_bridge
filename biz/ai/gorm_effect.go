package ai

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"strings"
	"time"

	"github.com/oekit/pkg/errors"
	"github.com/oekit/pkg/timex"
	"github.com/yi-nology/goagent-kernel/sideeffect"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// AISideEffectResource tracks per-resource exclusive leases and monotonic fencing tokens across replicas.
type AISideEffectResource struct {
	Tenant    string    `gorm:"primaryKey;size:128" json:"tenant"`
	Resource  string    `gorm:"primaryKey;size:255" json:"resource"`
	Fence     uint64    `gorm:"not null;default:0" json:"fence"`
	Holder    string    `gorm:"size:128;not null;default:''" json:"holder"`
	UntilMS   int64     `gorm:"not null;default:0;index" json:"until_ms"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (AISideEffectResource) TableName() string {
	return "ai_sideeffect_resource"
}

// AISideEffectAction tracks per-(tenant, key) idempotency status, immutable action identity,
// persisted execution intent, and reconciliation ownership across replicas.
type AISideEffectAction struct {
	Tenant      string `gorm:"primaryKey;size:128" json:"tenant"`
	ActionKey   string `gorm:"primaryKey;size:255" json:"action_key"`
	Resource    string `gorm:"size:255;not null" json:"resource"`
	PayloadHash string `gorm:"size:64;not null" json:"payload_hash"`
	RetrySafety int    `gorm:"not null;default:0" json:"retry_safety"`

	Done        bool   `gorm:"not null;default:false;index" json:"done"`
	ResultBytes []byte `gorm:"type:blob" json:"result_bytes,omitempty"`

	Uncertain       bool   `gorm:"not null;default:false;index" json:"uncertain"`
	UncertainReason string `gorm:"type:text" json:"uncertain_reason,omitempty"`

	IntentFence   uint64 `gorm:"not null;default:0" json:"intent_fence"`
	IntentHolder  string `gorm:"size:128;not null;default:''" json:"intent_holder"`
	IntentUntilMS int64  `gorm:"not null;default:0;index" json:"intent_until_ms"`

	ReconHolder  string    `gorm:"size:128;not null;default:''" json:"recon_holder"`
	ReconUntilMS int64     `gorm:"not null;default:0;index" json:"recon_until_ms"`
	UpdatedAt    time.Time `json:"updated_at"`
}

func (AISideEffectAction) TableName() string {
	return "ai_sideeffect_action"
}

// GormEffectStore implements goagent-kernel/sideeffect.Store on top of Rainbow Bridge's GORM DB
// so at-most-once draft application survives across Pods and process restarts.
type GormEffectStore struct {
	db    *gorm.DB
	clock timex.Clock
}

var _ sideeffect.Store = (*GormEffectStore)(nil)

// NewGormEffectStore creates a cross-replica sideeffect.Store backed by GORM.
func NewGormEffectStore(db *gorm.DB) *GormEffectStore {
	return &GormEffectStore{
		db:    db,
		clock: timex.SystemClock{},
	}
}

func (s *GormEffectStore) SetClock(c timex.Clock) {
	if c != nil {
		s.clock = c
	}
}

func (s *GormEffectStore) Acquire(ctx context.Context, act sideeffect.Action, ttl time.Duration) (sideeffect.Outcome, sideeffect.Lease, sideeffect.Result, error) {
	if act.Key == "" || strings.TrimSpace(act.Resource) == "" {
		return sideeffect.OutcomeUncertain, sideeffect.Lease{}, sideeffect.Result{}, sideeffect.ErrInvalidAction
	}
	if ttl <= 0 {
		return sideeffect.OutcomeUncertain, sideeffect.Lease{}, sideeffect.Result{}, sideeffect.ErrInvalidTTL
	}
	payloadHash := sideeffect.HashPayload(act.Payload)
	holder, err := mintEffectHolder()
	if err != nil {
		return sideeffect.OutcomeUncertain, sideeffect.Lease{}, sideeffect.Result{}, err
	}

	var (
		outcome sideeffect.Outcome
		lease   sideeffect.Lease
		result  sideeffect.Result
	)
	err = runWithSQLRetry(ctx, func() error {
		return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			now := s.clock.Now().UTC()
			nowMS := now.UnixMilli()
			// Lock order strictly matches pgstore/sqliteadapter: resource row first, then action row.
			var resRow AISideEffectResource
			resErr := lockTx(tx).
				Where("tenant = ? AND resource = ?", act.Tenant, act.Resource).
				First(&resRow).Error
			if errors.Is(resErr, gorm.ErrRecordNotFound) {
				resRow = AISideEffectResource{Tenant: act.Tenant, Resource: act.Resource}
			} else if resErr != nil {
				return resErr
			}

			var actRow AISideEffectAction
			actErr := lockTx(tx).
				Where("tenant = ? AND action_key = ?", act.Tenant, string(act.Key)).
				First(&actRow).Error
			if errors.Is(actErr, gorm.ErrRecordNotFound) {
				actRow = AISideEffectAction{
					Tenant:      act.Tenant,
					ActionKey:   string(act.Key),
					Resource:    act.Resource,
					PayloadHash: payloadHash,
					RetrySafety: int(act.RetrySafety),
				}
			} else if actErr != nil {
				return actErr
			} else {
				// Action identity is immutable: must match on every subsequent Acquire.
				if actRow.Resource != act.Resource ||
					actRow.PayloadHash != payloadHash ||
					actRow.RetrySafety != int(act.RetrySafety) {
					return sideeffect.ErrActionConflict
				}
			}

			// Judgment order strictly follows goagent-kernel/sideeffect.Store contract:
			// 1. Done > 2. Uncertain > 3. Active Intent > 4. Active Resource Lease > 5. Grant.
			if actRow.Done {
				outcome = sideeffect.OutcomeReplayed
				result = sideeffect.Result{Payload: append([]byte(nil), actRow.ResultBytes...)}
				lease = sideeffect.Lease{}
				return nil
			}
			if actRow.Uncertain {
				outcome = sideeffect.OutcomeUncertain
				result = sideeffect.Result{}
				lease = sideeffect.Lease{}
				return nil
			}
			if actRow.IntentFence > 0 {
				if actRow.IntentUntilMS > nowMS {
					outcome = sideeffect.OutcomeContended
					result = sideeffect.Result{}
					lease = sideeffect.Lease{}
					return nil
				}
				if act.RetrySafety != sideeffect.RetrySafetySafe {
					actRow.Uncertain = true
					actRow.UncertainReason = "execution intent expired without completion"
					actRow.IntentFence = 0
					actRow.IntentHolder = ""
					actRow.IntentUntilMS = 0
					actRow.UpdatedAt = now
					if saveErr := tx.Model(&AISideEffectAction{}).
						Where("tenant = ? AND action_key = ?", actRow.Tenant, actRow.ActionKey).
						Updates(map[string]any{
							"uncertain":        true,
							"uncertain_reason": actRow.UncertainReason,
							"intent_fence":     0,
							"intent_holder":    "",
							"intent_until_ms":  0,
							"updated_at":       now,
						}).Error; saveErr != nil {
						return saveErr
					}
					outcome = sideeffect.OutcomeUncertain
					result = sideeffect.Result{}
					lease = sideeffect.Lease{}
					return nil
				}
				// Safe to retry: clear expired intent and continue to resource check.
				actRow.IntentFence = 0
				actRow.IntentHolder = ""
				actRow.IntentUntilMS = 0
			}
			if resRow.Fence > 0 && resRow.UntilMS > nowMS {
				outcome = sideeffect.OutcomeContended
				result = sideeffect.Result{}
				lease = sideeffect.Lease{}
				return nil
			}

			// Grant lease: fence monotonically increases per resource; persist intent atomically.
			nextFence := resRow.Fence + 1
			untilMS := now.Add(ttl).UnixMilli()
			resRow.Fence = nextFence
			resRow.Holder = holder
			resRow.UntilMS = untilMS
			resRow.UpdatedAt = now
			if saveErr := tx.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "tenant"}, {Name: "resource"}},
				DoUpdates: clause.AssignmentColumns([]string{"fence", "holder", "until_ms", "updated_at"}),
			}).Create(&resRow).Error; saveErr != nil {
				return saveErr
			}

			actRow.IntentFence = nextFence
			actRow.IntentHolder = holder
			actRow.IntentUntilMS = untilMS
			actRow.UpdatedAt = now
			if saveErr := tx.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "tenant"}, {Name: "action_key"}},
				DoUpdates: clause.AssignmentColumns([]string{"intent_fence", "intent_holder", "intent_until_ms", "updated_at"}),
			}).Create(&actRow).Error; saveErr != nil {
				return saveErr
			}

			outcome = sideeffect.OutcomeApplied
			lease = sideeffect.Lease{
				Resource: act.Resource,
				Fence:    sideeffect.Fence(nextFence),
				Holder:   holder,
				TTL:      ttl,
			}
			result = sideeffect.Result{}
			return nil
		})
	})
	return outcome, lease, result, err
}

func (s *GormEffectStore) Complete(ctx context.Context, act sideeffect.Action, lease sideeffect.Lease, res sideeffect.Result) (sideeffect.Result, error) {
	var out sideeffect.Result
	err := runWithSQLRetry(ctx, func() error {
		return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var actRow AISideEffectAction
			if err := lockTx(tx).
				Where("tenant = ? AND action_key = ?", act.Tenant, string(act.Key)).
				First(&actRow).Error; err != nil {
				return err
			}
			if actRow.Done {
				out = sideeffect.Result{Payload: append([]byte(nil), actRow.ResultBytes...)}
				return nil
			}
			if err := verifyThreeWay(tx, act, lease, true); err != nil {
				return err
			}
			actRow.Done = true
			actRow.ResultBytes = append([]byte(nil), res.Payload...)
			actRow.IntentFence = 0
			actRow.IntentHolder = ""
			actRow.IntentUntilMS = 0
			actRow.UpdatedAt = s.clock.Now().UTC()
			if err := tx.Model(&AISideEffectAction{}).
				Where("tenant = ? AND action_key = ?", act.Tenant, string(act.Key)).
				Updates(map[string]any{
					"done":            true,
					"result_bytes":    actRow.ResultBytes,
					"intent_fence":    0,
					"intent_holder":   "",
					"intent_until_ms": 0,
					"updated_at":      actRow.UpdatedAt,
				}).Error; err != nil {
				return err
			}
			// Release the resource lease cleanly while keeping the completion record intact.
			_ = tx.Model(&AISideEffectResource{}).
				Where("tenant = ? AND resource = ? AND fence = ? AND holder = ?", act.Tenant, act.Resource, uint64(lease.Fence), lease.Holder).
				Updates(map[string]any{"holder": "", "until_ms": 0, "updated_at": actRow.UpdatedAt}).Error
			out = sideeffect.Result{Payload: append([]byte(nil), actRow.ResultBytes...)}
			return nil
		})
	})
	return out, err
}

func (s *GormEffectStore) Release(ctx context.Context, act sideeffect.Action, lease sideeffect.Lease) error {
	return runWithSQLRetry(ctx, func() error {
		return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := verifyThreeWay(tx, act, lease, false); err != nil {
				return err
			}
			return tx.Model(&AISideEffectResource{}).
				Where("tenant = ? AND resource = ? AND fence = ? AND holder = ?", act.Tenant, act.Resource, uint64(lease.Fence), lease.Holder).
				Updates(map[string]any{"holder": "", "until_ms": 0, "updated_at": s.clock.Now().UTC()}).Error
		})
	})
}

func (s *GormEffectStore) Abandon(ctx context.Context, act sideeffect.Action, lease sideeffect.Lease, _ string) error {
	return runWithSQLRetry(ctx, func() error {
		return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := verifyThreeWay(tx, act, lease, true); err != nil {
				return err
			}
			now := s.clock.Now().UTC()
			if err := tx.Model(&AISideEffectAction{}).
				Where("tenant = ? AND action_key = ? AND intent_fence = ? AND intent_holder = ?", act.Tenant, string(act.Key), uint64(lease.Fence), lease.Holder).
				Updates(map[string]any{"intent_fence": 0, "intent_holder": "", "intent_until_ms": 0, "updated_at": now}).Error; err != nil {
				return err
			}
			return tx.Model(&AISideEffectResource{}).
				Where("tenant = ? AND resource = ? AND fence = ? AND holder = ?", act.Tenant, act.Resource, uint64(lease.Fence), lease.Holder).
				Updates(map[string]any{"holder": "", "until_ms": 0, "updated_at": now}).Error
		})
	})
}

func (s *GormEffectStore) Renew(ctx context.Context, act sideeffect.Action, lease sideeffect.Lease, ttl time.Duration) (sideeffect.Lease, error) {
	if ttl <= 0 {
		return sideeffect.Lease{}, sideeffect.ErrInvalidTTL
	}
	var renewed sideeffect.Lease
	err := runWithSQLRetry(ctx, func() error {
		return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			nowMS := s.clock.Now().UTC().UnixMilli()
			if err := verifyThreeWay(tx, act, lease, true); err != nil {
				return err
			}
			// Expired lease cannot renew even if no one has taken over yet.
			var resRow AISideEffectResource
			if err := lockTx(tx).
				Where("tenant = ? AND resource = ?", act.Tenant, act.Resource).
				First(&resRow).Error; err != nil {
				return err
			}
			if resRow.UntilMS <= nowMS {
				return sideeffect.ErrFenceStale
			}
			untilMS := s.clock.Now().UTC().Add(ttl).UnixMilli()
			now := s.clock.Now().UTC()
			if err := tx.Model(&AISideEffectResource{}).
				Where("tenant = ? AND resource = ? AND fence = ? AND holder = ?", act.Tenant, act.Resource, uint64(lease.Fence), lease.Holder).
				Updates(map[string]any{"until_ms": untilMS, "updated_at": now}).Error; err != nil {
				return err
			}
			if err := tx.Model(&AISideEffectAction{}).
				Where("tenant = ? AND action_key = ? AND intent_fence = ? AND intent_holder = ?", act.Tenant, string(act.Key), uint64(lease.Fence), lease.Holder).
				Updates(map[string]any{"intent_until_ms": untilMS, "updated_at": now}).Error; err != nil {
				return err
			}
			renewed = lease
			renewed.TTL = ttl
			return nil
		})
	})
	return renewed, err
}

func (s *GormEffectStore) MarkUncertain(ctx context.Context, act sideeffect.Action, lease sideeffect.Lease, reason string) error {
	return runWithSQLRetry(ctx, func() error {
		return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := verifyThreeWay(tx, act, lease, true); err != nil {
				return err
			}
			return tx.Model(&AISideEffectAction{}).
				Where("tenant = ? AND action_key = ?", act.Tenant, string(act.Key)).
				Updates(map[string]any{
					"uncertain":        true,
					"uncertain_reason": reason,
					"intent_fence":     0,
					"intent_holder":    "",
					"intent_until_ms":  0,
					"updated_at":       s.clock.Now().UTC(),
				}).Error
		})
	})
}

func (s *GormEffectStore) ResolveUncertain(ctx context.Context, act sideeffect.Action, res sideeffect.Resolution) (sideeffect.Outcome, sideeffect.Result, error) {
	if act.Key == "" {
		return sideeffect.OutcomeUncertain, sideeffect.Result{}, sideeffect.ErrInvalidAction
	}
	var (
		outcome sideeffect.Outcome
		result  sideeffect.Result
	)
	err := runWithSQLRetry(ctx, func() error {
		return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var actRow AISideEffectAction
			err := lockTx(tx).
				Where("tenant = ? AND action_key = ?", act.Tenant, string(act.Key)).
				First(&actRow).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return sideeffect.ErrNotUncertain
			}
			if err != nil {
				return err
			}
			if actRow.Resource != act.Resource ||
				actRow.PayloadHash != sideeffect.HashPayload(act.Payload) ||
				actRow.RetrySafety != int(act.RetrySafety) {
				return sideeffect.ErrActionConflict
			}
			if actRow.Done {
				outcome = sideeffect.OutcomeReplayed
				result = sideeffect.Result{Payload: append([]byte(nil), actRow.ResultBytes...)}
				return nil
			}
			if !actRow.Uncertain {
				return sideeffect.ErrNotUncertain
			}
			now := s.clock.Now().UTC()
			if res.Applied {
				actRow.Done = true
				actRow.ResultBytes = append([]byte(nil), res.Result.Payload...)
				actRow.Uncertain = false
				actRow.UncertainReason = ""
				actRow.IntentFence = 0
				actRow.IntentHolder = ""
				actRow.IntentUntilMS = 0
				actRow.ReconHolder = ""
				actRow.ReconUntilMS = 0
				actRow.UpdatedAt = now
				if err := tx.Model(&AISideEffectAction{}).
					Where("tenant = ? AND action_key = ?", act.Tenant, string(act.Key)).
					Updates(map[string]any{
						"done":             true,
						"result_bytes":     actRow.ResultBytes,
						"uncertain":        false,
						"uncertain_reason": "",
						"intent_fence":     0,
						"intent_holder":    "",
						"intent_until_ms":  0,
						"recon_holder":     "",
						"recon_until_ms":   0,
						"updated_at":       now,
					}).Error; err != nil {
					return err
				}
				outcome = sideeffect.OutcomeReplayed
				result = sideeffect.Result{Payload: append([]byte(nil), actRow.ResultBytes...)}
				return nil
			}
			if act.RetrySafety == sideeffect.RetrySafetyUnsafe && !res.ForceRetryable {
				return sideeffect.ErrUnsafeNotRetryable
			}
			actRow.Uncertain = false
			actRow.UncertainReason = ""
			actRow.IntentFence = 0
			actRow.IntentHolder = ""
			actRow.IntentUntilMS = 0
			actRow.ReconHolder = ""
			actRow.ReconUntilMS = 0
			actRow.UpdatedAt = now
			if err := tx.Model(&AISideEffectAction{}).
				Where("tenant = ? AND action_key = ?", act.Tenant, string(act.Key)).
				Updates(map[string]any{
					"uncertain":        false,
					"uncertain_reason": "",
					"intent_fence":     0,
					"intent_holder":    "",
					"intent_until_ms":  0,
					"recon_holder":     "",
					"recon_until_ms":   0,
					"updated_at":       now,
				}).Error; err != nil {
				return err
			}
			outcome = sideeffect.OutcomeApplied
			result = sideeffect.Result{}
			return nil
		})
	})
	return outcome, result, err
}

func (s *GormEffectStore) BeginReconcile(ctx context.Context, act sideeffect.Action, ttl time.Duration) (sideeffect.Reconcile, error) {
	if ttl <= 0 {
		return sideeffect.Reconcile{}, sideeffect.ErrInvalidTTL
	}
	holder, err := mintEffectHolder()
	if err != nil {
		return sideeffect.Reconcile{}, err
	}
	var out sideeffect.Reconcile
	err = runWithSQLRetry(ctx, func() error {
		return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			now := s.clock.Now().UTC()
			nowMS := now.UnixMilli()
			var actRow AISideEffectAction
			err := lockTx(tx).
				Where("tenant = ? AND action_key = ?", act.Tenant, string(act.Key)).
				First(&actRow).Error
			if errors.Is(err, gorm.ErrRecordNotFound) || !actRow.Uncertain {
				return sideeffect.ErrNotUncertain
			}
			if err != nil {
				return err
			}
			if actRow.ReconUntilMS > nowMS {
				return sideeffect.ErrReconcileTaken
			}
			expires := now.Add(ttl)
			if err := tx.Model(&AISideEffectAction{}).
				Where("tenant = ? AND action_key = ?", act.Tenant, string(act.Key)).
				Updates(map[string]any{
					"recon_holder":   holder,
					"recon_until_ms": expires.UnixMilli(),
					"updated_at":     now,
				}).Error; err != nil {
				return err
			}
			out = sideeffect.Reconcile{Holder: holder, ExpiresAt: expires}
			return nil
		})
	})
	return out, err
}

func verifyThreeWay(tx *gorm.DB, act sideeffect.Action, lease sideeffect.Lease, checkIntent bool) error {
	if lease.Resource != act.Resource {
		return sideeffect.ErrResourceMismatch
	}
	var resRow AISideEffectResource
	if err := lockTx(tx).
		Where("tenant = ? AND resource = ?", act.Tenant, act.Resource).
		First(&resRow).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return sideeffect.ErrFenceStale
		}
		return err
	}
	if resRow.Fence != uint64(lease.Fence) {
		return sideeffect.ErrFenceStale
	}
	if resRow.Holder != lease.Holder {
		return sideeffect.ErrNotHolder
	}
	if checkIntent {
		var actRow AISideEffectAction
		if err := lockTx(tx).
			Where("tenant = ? AND action_key = ?", act.Tenant, string(act.Key)).
			First(&actRow).Error; err != nil {
			return err
		}
		if actRow.IntentFence != uint64(lease.Fence) || actRow.IntentHolder != lease.Holder {
			return sideeffect.ErrFenceStale
		}
	}
	return nil
}

func mintEffectHolder() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", errors.Wrap(err, "sideeffect: mint holder")
	}
	return hex.EncodeToString(buf), nil
}

// PruneCompleted removes completed (done=true) sideeffect action records older than
// olderThan while preserving all active intents and unresolved uncertain rows.
func (s *GormEffectStore) PruneCompleted(ctx context.Context, olderThan time.Duration) (int64, error) {
	if s == nil || s.db == nil || olderThan <= 0 {
		return 0, nil
	}
	cutoff := s.clock.Now().UTC().Add(-olderThan)
	var affected int64
	err := runWithSQLRetry(ctx, func() error {
		res := s.db.WithContext(ctx).
			Where("done = ? AND updated_at < ?", true, cutoff).
			Delete(&AISideEffectAction{})
		if res.Error != nil {
			return res.Error
		}
		affected = res.RowsAffected
		return nil
	})
	return affected, err
}
