package audit

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/oagentkit/guardx/logredact"
	obsaudit "github.com/oagentkit/obs/audit"
	"github.com/oekit/logx"
	"github.com/oekit/pkg/auditchain"
	"github.com/oekit/pkg/errors"
	"github.com/oekit/pkg/timex"
	"github.com/yi-nology/rainbow_bridge/biz/dal/model"
	"github.com/yi-nology/rainbow_bridge/biz/observability"
	"github.com/yi-nology/rainbow_bridge/pkg/logging"
	"gorm.io/gorm"
)

// EntryInput describes a single auditable action to append to the tamper-evident hash chain.
type EntryInput struct {
	Actor        string
	Action       string
	ResourceType string
	ResourceID   string
	Scope        string
	RequestID    string
	Status       string
	Summary      string
	Detail       any
}

// ListQuery controls filtering and pagination for reading the audit chain.
type ListQuery struct {
	ResourceType string
	Action       string
	Actor        string
	Scope        string
	AfterSeq     int64
	Limit        int
	Offset       int
}

// VerifyReport summarizes the cryptographic integrity verification of the audit chain.
type VerifyReport struct {
	Valid          bool      `json:"valid"`
	Total          int64     `json:"total"`
	Checked        int64     `json:"checked"`
	FirstBrokenSeq int64     `json:"first_broken_seq,omitempty"`
	BrokenID       string    `json:"broken_id,omitempty"`
	Reason         string    `json:"reason,omitempty"`
	VerifiedAt     time.Time `json:"verified_at"`
}

// DistributedLocker serializes hash-chain appends across Rainbow Bridge replicas
// (implemented natively by *pkg/lock.DistributedLock backed by oekit/redisx/distlock).
type DistributedLocker interface {
	Acquire(ctx context.Context) (string, error)
	SafeRelease(ctx context.Context, lockID string) error
}

// Ledger appends and verifies tamper-evident audit entries backed by oekit/pkg/auditchain
// and mirrors every event to oagentkit/obs/audit.
type Ledger struct {
	db           *gorm.DB
	chain        *auditchain.Chain[model.AuditChainEntry]
	logger       *obsaudit.Logger
	clock        timex.Clock
	locker       DistributedLocker
	mu           sync.Mutex
	verifyMu     sync.Mutex
	cachedVerify VerifyReport
	cachedSeq    int64
	cachedAt     time.Time
}

// NewLedger constructs a tamper-evident audit ledger on top of the application GORM DB.
func NewLedger(db *gorm.DB) (*Ledger, error) {
	ch, err := auditchain.NewChain(canonicalAuditRow)
	if err != nil {
		return nil, errors.Wrap(err, "init auditchain")
	}
	return &Ledger{
		db:     db,
		chain:  ch,
		logger: obsaudit.New(logging.Audit(), "rainbow-bridge"),
		clock:  timex.SystemClock{},
	}, nil
}

// SetLocker configures a cross-replica distributed lock (e.g. Redis distlock) used to
// serialize hash-chain sequence allocation across replicas.
func (l *Ledger) SetLocker(locker DistributedLocker) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.locker = locker
}

func canonicalAuditRow(row model.AuditChainEntry) []string {
	return []string{
		fmt.Sprintf("%d", row.Seq),
		row.ID,
		auditchain.NormalizeTs(row.OccurredAt).UTC().Format(time.RFC3339Nano),
		row.Actor,
		row.Action,
		row.ResourceType,
		row.ResourceID,
		row.Scope,
		row.RequestID,
		row.Status,
		row.Summary,
		row.DetailJSON,
	}
}

// Record appends one credential-redacted entry to the hash chain and emits an audit log record.
const (
	auditChainMaxRetry = 10
	auditPgAdvisoryKey = int64(872164901)
)

func (l *Ledger) Record(ctx context.Context, input EntryInput) (*model.AuditChainEntry, error) {
	if l == nil || l.db == nil {
		return nil, nil
	}
	action := strings.TrimSpace(input.Action)
	if action == "" {
		return nil, errors.New("audit action is required")
	}
	actor := strings.TrimSpace(input.Actor)
	if actor == "" {
		actor = "system"
	}
	status := strings.TrimSpace(input.Status)
	if status == "" {
		status = "ok"
	}
	redactedSummary := logredact.Redact(strings.TrimSpace(input.Summary))
	detailJSON := encodeRedactedDetail(input.Detail)

	l.mu.Lock()
	locker := l.locker
	l.mu.Unlock()

	if locker != nil {
		ownerID, lockErr := locker.Acquire(ctx)
		if lockErr != nil {
			observability.Default().AuditLockRetries.Inc()
			return nil, errors.Wrap(lockErr, "acquire distributed audit chain lock", "action", action)
		}
		defer func() {
			if relErr := locker.SafeRelease(context.WithoutCancel(ctx), ownerID); relErr != nil {
				logx.Delegating("audit").Warn("failed to release distributed audit chain lock", logx.ErrKey, relErr)
			}
		}()
	}

	// Also serialize same-process callers without holding l.mu across network lock waits.
	l.mu.Lock()
	defer l.mu.Unlock()

	var created *model.AuditChainEntry
	var txErr error
	for attempt := 0; attempt < auditChainMaxRetry; attempt++ {
		txErr = l.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if tx.Dialector != nil {
				dialect := strings.ToLower(tx.Dialector.Name())
				if dialect == "postgres" || dialect == "postgresql" {
					if lockErr := tx.Exec("SELECT pg_advisory_xact_lock(?)", auditPgAdvisoryKey).Error; lockErr != nil {
						return lockErr
					}
				}
			}
			var head model.AuditChainEntry
			nextSeq := int64(1)
			prevHash := auditchain.GenesisHash
			err := tx.Order("seq DESC").First(&head).Error
			if err == nil {
				nextSeq = head.Seq + 1
				prevHash = head.EntryHash
			} else if !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}

			row := model.AuditChainEntry{
				ID:           uuid.NewString(),
				Seq:          nextSeq,
				OccurredAt:   auditchain.NormalizeTs(l.clock.Now().UTC()),
				Actor:        logredact.Redact(actor),
				Action:       action,
				ResourceType: strings.TrimSpace(input.ResourceType),
				ResourceID:   logredact.Redact(strings.TrimSpace(input.ResourceID)),
				Scope:        strings.TrimSpace(input.Scope),
				RequestID:    strings.TrimSpace(input.RequestID),
				Status:       status,
				Summary:      redactedSummary,
				DetailJSON:   detailJSON,
				PrevHash:     prevHash,
			}
			row.EntryHash = l.chain.HashRow(row)
			if err := tx.Create(&row).Error; err != nil {
				return err
			}
			created = &row
			return nil
		})
		if txErr == nil || !isRetryableAuditConflict(txErr) {
			break
		}
		observability.Default().AuditLockRetries.Inc()
		jitter := time.Duration((attempt*13+7)%17) * time.Millisecond
		wait := time.Duration(attempt+1)*15*time.Millisecond + jitter
		select {
		case <-ctx.Done():
			return nil, errors.Wrap(ctx.Err(), "append audit chain entry canceled during retry", "action", action)
		case <-time.After(wait):
		}
	}
	if txErr != nil {
		return nil, errors.Wrap(txErr, "append audit chain entry", "action", action)
	}
	observability.Default().AuditEntriesTotal.Inc()

	if l.logger != nil {
		l.logger.Log(obsaudit.Action(action),
			"audit_id", created.ID,
			"seq", created.Seq,
			"actor", created.Actor,
			"resource_type", created.ResourceType,
			"resource_id", created.ResourceID,
			"scope", created.Scope,
			"request_id", created.RequestID,
			"status", created.Status,
			"summary", created.Summary,
			"entry_hash", created.EntryHash,
		)
	}
	return created, nil
}

// List returns audit entries in reverse chronological sequence order.
func (l *Ledger) List(ctx context.Context, q ListQuery) ([]model.AuditChainEntry, int64, error) {
	if l == nil || l.db == nil {
		return nil, 0, nil
	}
	tx := l.db.WithContext(ctx).Model(&model.AuditChainEntry{})
	if v := strings.TrimSpace(q.ResourceType); v != "" {
		tx = tx.Where("resource_type = ?", v)
	}
	if v := strings.TrimSpace(q.Action); v != "" {
		tx = tx.Where("action = ?", v)
	}
	if v := strings.TrimSpace(q.Actor); v != "" {
		tx = tx.Where("actor = ?", v)
	}
	if v := strings.TrimSpace(q.Scope); v != "" {
		tx = tx.Where("scope = ?", v)
	}
	if q.AfterSeq > 0 {
		tx = tx.Where("seq > ?", q.AfterSeq)
	}

	var total int64
	if err := tx.Count(&total).Error; err != nil {
		return nil, 0, errors.Wrap(err, "count audit chain entries")
	}

	limit := q.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	offset := q.Offset
	if offset < 0 {
		offset = 0
	}

	var rows []model.AuditChainEntry
	if q.AfterSeq > 0 {
		if err := tx.Order("seq ASC").Limit(limit).Find(&rows).Error; err != nil {
			return nil, 0, errors.Wrap(err, "list audit chain entries after cursor")
		}
		return rows, total, nil
	}
	if err := tx.Order("seq DESC").Limit(limit).Offset(offset).Find(&rows).Error; err != nil {
		return nil, 0, errors.Wrap(err, "list audit chain entries")
	}
	return rows, total, nil
}

const auditVerifyBatchSize = 1000

// gormAuditRecordSource streams audit_chain_entry rows in fixed keyset batches
// so Verify runs in O(1) memory regardless of audit chain length.
type gormAuditRecordSource struct {
	ctx       context.Context
	db        *gorm.DB
	batchSize int
	lastSeq   int64
	buf       []auditchain.Record
	idx       int
	count     int64
}

func (s *gormAuditRecordSource) Next() (auditchain.Record, error) {
	if s.idx < len(s.buf) {
		rec := s.buf[s.idx]
		s.idx++
		s.count++
		return rec, nil
	}
	var rows []model.AuditChainEntry
	if err := s.db.WithContext(s.ctx).
		Where("seq > ?", s.lastSeq).
		Order("seq ASC").
		Limit(s.batchSize).
		Find(&rows).Error; err != nil {
		return auditchain.Record{}, err
	}
	if len(rows) == 0 {
		return auditchain.Record{}, io.EOF
	}
	s.buf = make([]auditchain.Record, len(rows))
	for i, row := range rows {
		s.buf[i] = auditchain.Record{
			ID:        row.ID,
			Canonical: strings.Join(canonicalAuditRow(row), "\x1f"),
			PrevHash:  row.PrevHash,
			Hash:      row.EntryHash,
		}
	}
	s.lastSeq = rows[len(rows)-1].Seq
	s.idx = 1
	s.count++
	return s.buf[0], nil
}

// Verify checks every entry in the hash chain from Seq 1 to head using bounded-memory streaming.
func (l *Ledger) Verify(ctx context.Context) (VerifyReport, error) {
	report := VerifyReport{
		Valid:      true,
		VerifiedAt: l.clock.Now().UTC(),
	}
	if l == nil || l.db == nil {
		return report, nil
	}
	src := &gormAuditRecordSource{
		ctx:       ctx,
		db:        l.db,
		batchSize: auditVerifyBatchSize,
	}
	res, err := auditchain.Verify(src)
	if err != nil {
		return report, errors.Wrap(err, "verify audit chain")
	}
	report.Total = src.count
	if src.count == 0 {
		l.storeVerifyCache(report, 0)
		return report, nil
	}
	report.Valid = res.OK
	report.Checked = res.Checked
	report.Reason = res.Reason
	if res.OK {
		observability.Default().AuditVerifyValid.Set(1)
	} else {
		observability.Default().AuditVerifyValid.Set(0)
	}
	if !res.OK {
		report.BrokenID = res.FirstBrokenID
		if report.BrokenID != "" {
			var broken model.AuditChainEntry
			if qErr := l.db.WithContext(ctx).Select("seq").Where("id = ?", report.BrokenID).First(&broken).Error; qErr == nil {
				report.FirstBrokenSeq = broken.Seq
			}
		}
		logx.Delegating("audit").Error("audit chain verification failed",
			"broken_id", report.BrokenID,
			"first_broken_seq", report.FirstBrokenSeq,
			"reason", res.Reason,
		)
	}
	l.storeVerifyCache(report, src.lastSeq)
	return report, nil
}

// VerifyCached returns a recent verification report when the audit head sequence has not
// changed and maxAge has not elapsed; otherwise it performs a full streaming verification.
func (l *Ledger) VerifyCached(ctx context.Context, maxAge time.Duration) (VerifyReport, error) {
	if l == nil || l.db == nil {
		return VerifyReport{Valid: true, VerifiedAt: time.Now().UTC()}, nil
	}
	if maxAge <= 0 {
		return l.Verify(ctx)
	}
	var maxSeq int64
	if err := l.db.WithContext(ctx).Model(&model.AuditChainEntry{}).Select("COALESCE(MAX(seq), 0)").Scan(&maxSeq).Error; err != nil {
		return l.Verify(ctx)
	}
	now := l.clock.Now().UTC()
	l.verifyMu.Lock()
	if !l.cachedAt.IsZero() && l.cachedSeq == maxSeq && now.Sub(l.cachedAt) <= maxAge {
		cached := l.cachedVerify
		l.verifyMu.Unlock()
		return cached, nil
	}
	l.verifyMu.Unlock()
	return l.Verify(ctx)
}

func (l *Ledger) storeVerifyCache(report VerifyReport, headSeq int64) {
	if l == nil {
		return
	}
	l.verifyMu.Lock()
	l.cachedVerify = report
	l.cachedSeq = headSeq
	l.cachedAt = l.clock.Now().UTC()
	l.verifyMu.Unlock()
}

func encodeRedactedDetail(detail any) string {
	if detail == nil {
		return ""
	}
	switch v := detail.(type) {
	case string:
		return logredact.Redact(v)
	case []byte:
		return string(logredact.RedactJSON(v))
	default:
		raw, err := json.Marshal(detail)
		if err != nil {
			return logredact.Redact(fmt.Sprintf("%v", detail))
		}
		return string(logredact.RedactJSON(raw))
	}
}

func isRetryableAuditConflict(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "sqlite_busy") ||
		strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "unique constraint failed") ||
		strings.Contains(msg, "duplicate key") ||
		strings.Contains(msg, "duplicate entry") ||
		strings.Contains(msg, "23505") ||
		strings.Contains(msg, "deadlock detected") ||
		strings.Contains(msg, "1213") ||
		strings.Contains(msg, "could not serialize access") ||
		strings.Contains(msg, "40001")
}
