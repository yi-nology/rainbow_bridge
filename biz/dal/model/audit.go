package model

import "time"

// AuditChainEntry is a tamper-evident append-only audit log row chained via oekit/pkg/auditchain.
type AuditChainEntry struct {
	ID           string    `gorm:"primaryKey;size:64" json:"id"`
	Seq          int64     `gorm:"not null;uniqueIndex;index:idx_audit_res_seq,priority:2;index:idx_audit_actor_seq,priority:2;index:idx_audit_action_seq,priority:2" json:"seq"`
	OccurredAt   time.Time `gorm:"not null;index" json:"occurred_at"`
	Actor        string    `gorm:"size:128;index;index:idx_audit_actor_seq,priority:1" json:"actor"`
	Action       string    `gorm:"size:128;index;index:idx_audit_action_seq,priority:1" json:"action"`
	ResourceType string    `gorm:"size:64;index;index:idx_audit_res_seq,priority:1" json:"resource_type"`
	ResourceID   string    `gorm:"size:128;index" json:"resource_id"`
	Scope        string    `gorm:"size:128;index" json:"scope"`
	RequestID    string    `gorm:"size:128" json:"request_id"`
	Status       string    `gorm:"size:32;not null" json:"status"`
	Summary      string    `gorm:"type:text" json:"summary"`
	DetailJSON   string    `gorm:"type:text" json:"detail_json,omitempty"`
	PrevHash     string    `gorm:"size:64;not null" json:"prev_hash"`
	EntryHash    string    `gorm:"size:64;not null" json:"entry_hash"`
}

// TableName returns the table name for AuditChainEntry.
func (AuditChainEntry) TableName() string {
	return "audit_chain_entry"
}
