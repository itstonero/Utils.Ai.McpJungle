package model

import (
	"time"

	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// Tool approval request statuses.
const (
	ApprovalStatusPending  = "pending"
	ApprovalStatusApproved = "approved"
	ApprovalStatusRejected = "rejected"
	ApprovalStatusExpired  = "expired"
)

// PendingToolApproval records a restricted tool invocation that is waiting
// for (or has received) an approval decision.
type PendingToolApproval struct {
	gorm.Model

	// CanonicalToolName is the full tool name including the server prefix
	// (eg- "github__create_issue").
	CanonicalToolName string `json:"canonical_tool_name" gorm:"not null;index"`

	Arguments datatypes.JSON `json:"arguments" gorm:"type:jsonb"`

	Status string `json:"status" gorm:"not null;default:pending;index"`

	// RequestedBy is the identity of the caller that requested the invocation,
	// when it is available (eg- MCP client name in enterprise mode).
	RequestedBy string `json:"requested_by"`

	// ExpiresAt is the deadline after which a pending request is treated as expired.
	ExpiresAt time.Time `json:"expires_at" gorm:"not null"`

	// ResolvedAt is set when the request is approved, rejected, or expired.
	ResolvedAt *time.Time `json:"resolved_at"`

	// DecidedBy records who approved or rejected the request (eg- Telegram user ID).
	DecidedBy string `json:"decided_by"`

	// Reason is an optional rejection message provided by the approver.
	Reason string `json:"reason"`

	// TelegramMessageID is the ID of the Telegram card for this request, used
	// to match the approver's reply-based rejection.
	TelegramMessageID int64 `json:"telegram_message_id" gorm:"index"`
}
