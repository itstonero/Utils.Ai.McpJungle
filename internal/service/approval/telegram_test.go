package approval

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mcpjungle/mcpjungle/internal/model"
)

// newTestApprover builds an approver backed by a fake Telegram API and a real
// (test) database connection.
func newTestApprover(t *testing.T, handle func(method, path string, body map[string]any) (any, bool)) (*TelegramApprover, func()) {
	t.Helper()
	db := testDB(t)

	var approver *TelegramApprover
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&payload)
		}
		out, ok := handle(r.Method, strings.TrimPrefix(r.URL.Path, "/bottoken"), payload)
		if !ok {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_ = json.NewEncoder(w).Encode(out)
	}))

	var err error
	approver, err = NewTelegramApprover(TelegramApprovalConfig{
		BotToken:        "token",
		ApproverUserID:  42,
		DB:              db,
		Timeout:         10 * time.Second,
		PollInterval:    20 * time.Millisecond,
		TelegramBaseURL: server.URL,
	})
	if err != nil {
		t.Fatalf("failed to create approver: %v", err)
	}
	return approver, server.Close
}

func TestRequestApprovalApproved(t *testing.T) {
	var captured *TelegramApprover
	approver, cleanup := newTestApprover(t, func(method, path string, body map[string]any) (any, bool) {
		if path == "/sendMessage" {
			// Simulate the approver pressing "Approve" asynchronously.
			go func() {
				time.Sleep(50 * time.Millisecond)
				var approval model.PendingToolApproval
				if err := captured.cfg.DB.First(&approval).Error; err == nil {
					now := time.Now().UTC()
					captured.resolveApproval(&approval, model.ApprovalStatusApproved, "test", now)
				}
			}()
			return map[string]any{"ok": true}, true
		}
		return map[string]any{"ok": true}, true
	})
	defer cleanup()
	captured = approver

	if err := approver.RequestApproval(context.Background(), "github__create_issue", map[string]any{"title": "hi"}, "tester"); err != nil {
		t.Fatalf("expected approval to succeed, got error: %v", err)
	}

	var approval model.PendingToolApproval
	if err := approver.cfg.DB.First(&approval).Error; err != nil {
		t.Fatalf("failed to read approval record: %v", err)
	}
	if approval.Status != model.ApprovalStatusApproved {
		t.Errorf("expected status approved, got %s", approval.Status)
	}
}

func TestRequestApprovalRejected(t *testing.T) {
	var captured *TelegramApprover
	approver, cleanup := newTestApprover(t, func(method, path string, body map[string]any) (any, bool) {
		if path == "/sendMessage" {
			go func() {
				time.Sleep(50 * time.Millisecond)
				var approval model.PendingToolApproval
				if err := captured.cfg.DB.First(&approval).Error; err == nil {
					now := time.Now().UTC()
					captured.resolveApproval(&approval, model.ApprovalStatusRejected, "test", now)
				}
			}()
			return map[string]any{"ok": true}, true
		}
		return map[string]any{"ok": true}, true
	})
	defer cleanup()
	captured = approver

	err := approver.RequestApproval(context.Background(), "github__delete_repo", nil, "tester")
	if err == nil || !strings.Contains(err.Error(), "rejected") {
		t.Fatalf("expected rejection error, got: %v", err)
	}
}

func TestRequestApprovalExpired(t *testing.T) {
	approver, cleanup := newTestApprover(t, func(method, path string, body map[string]any) (any, bool) {
		return map[string]any{"ok": true}, true
	})
	defer cleanup()
	approver.timeout = 30 * time.Millisecond

	err := approver.RequestApproval(context.Background(), "slow__tool", nil, "tester")
	if err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expected expiry error, got: %v", err)
	}

	var approval model.PendingToolApproval
	if err := approver.cfg.DB.First(&approval).Error; err != nil {
		t.Fatalf("failed to read approval record: %v", err)
	}
	if approval.Status != model.ApprovalStatusExpired {
		t.Errorf("expected status expired, got %s", approval.Status)
	}
}

func TestNewTelegramApproverValidation(t *testing.T) {
	if _, err := NewTelegramApprover(TelegramApprovalConfig{BotToken: "t"}); err == nil {
		t.Error("expected error when approver user ID is missing")
	}
	if _, err := NewTelegramApprover(TelegramApprovalConfig{ApproverUserID: 1}); err == nil {
		t.Error("expected error when bot token is missing")
	}
}

func TestFormatApprovalMessage(t *testing.T) {
	approval := &model.PendingToolApproval{
		CanonicalToolName: "gh<b>__create_issue",
		RequestedBy:       "tester",
		Arguments:         []byte(`{"title":"<hi>","count":1}`),
		ExpiresAt:         time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
	}
	remaining := 3 * time.Minute
	msg := formatApprovalMessage(approval, &remaining)

	for _, want := range []string{
		"\U0001F6A8 <b>Tool invocation approval required</b>",
		"<code>gh&lt;b&gt;__create_issue</code>",
		"<b>Requested by:</b> tester",
		"<pre><code>{\n  \"title\": \"&lt;hi&gt;\",\n  \"count\": 1\n}</code></pre>",
		"<b>Expires in:</b> 3m 00s",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("expected message to contain %q, got:\n%s", want, msg)
		}
	}
}

func TestFormatApprovalMessageWithoutArgs(t *testing.T) {
	approval := &model.PendingToolApproval{CanonicalToolName: "tool"}
	msg := formatApprovalMessage(approval, nil)
	if strings.Contains(msg, "<pre>") {
		t.Errorf("expected no arguments block, got:\n%s", msg)
	}
	if !strings.Contains(msg, "<b>Expired at:</b>") {
		t.Errorf("expected resolved card to show expiry time, got:\n%s", msg)
	}
}

func TestFormatRemaining(t *testing.T) {
	tests := []struct {
		in   time.Duration
		want string
	}{
		{-5 * time.Second, "0m 00s"},
		{90 * time.Second, "1m 30s"},
		{4 * time.Minute, "4m 00s"},
	}
	for _, tt := range tests {
		if got := formatRemaining(tt.in); got != tt.want {
			t.Errorf("formatRemaining(%v) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestHandleTextMessageRejectsWithReason(t *testing.T) {
	approver, cleanup := newTestApprover(t, func(method, path string, body map[string]any) (any, bool) {
		return map[string]any{"ok": true}, true
	})
	defer cleanup()

	approval := &model.PendingToolApproval{
		CanonicalToolName: "test__tool",
		Status:            model.ApprovalStatusPending,
		ExpiresAt:         time.Now().Add(time.Minute).UTC(),
		TelegramMessageID: 77,
	}
	if err := approver.cfg.DB.Create(approval).Error; err != nil {
		t.Fatalf("failed to create approval: %v", err)
	}

	approver.awaitingReason.Store(approver.cfg.ApproverUserID, uint64(approval.ID))
	approver.handleTextMessage("  too risky  ", 0)

	var updated model.PendingToolApproval
	if err := approver.cfg.DB.First(&updated, approval.ID).Error; err != nil {
		t.Fatalf("failed to read approval: %v", err)
	}
	if updated.Status != model.ApprovalStatusRejected {
		t.Errorf("expected rejected, got %s", updated.Status)
	}
	if updated.Reason != "too risky" {
		t.Errorf("expected reason %q, got %q", "too risky", updated.Reason)
	}
	if _, still := approver.awaitingReason.Load(approver.cfg.ApproverUserID); still {
		t.Error("expected awaiting-reason state to be cleared")
	}
}

func TestHandleTextMessageIgnoredWithoutPrompt(t *testing.T) {
	approver, cleanup := newTestApprover(t, func(method, path string, body map[string]any) (any, bool) {
		return map[string]any{"ok": true}, true
	})
	defer cleanup()

	approval := &model.PendingToolApproval{
		CanonicalToolName: "test__tool",
		Status:            model.ApprovalStatusPending,
		ExpiresAt:         time.Now().Add(time.Minute).UTC(),
	}
	if err := approver.cfg.DB.Create(approval).Error; err != nil {
		t.Fatalf("failed to create approval: %v", err)
	}

	approver.handleTextMessage("unrelated chat", 0)

	var updated model.PendingToolApproval
	if err := approver.cfg.DB.First(&updated, approval.ID).Error; err != nil {
		t.Fatalf("failed to read approval: %v", err)
	}
	if updated.Status != model.ApprovalStatusPending {
		t.Errorf("expected approval to remain pending, got %s", updated.Status)
	}
}

func TestHandleTextMessageReplyTargetsSpecificApproval(t *testing.T) {
	approver, cleanup := newTestApprover(t, func(method, path string, body map[string]any) (any, bool) {
		return map[string]any{"ok": true}, true
	})
	defer cleanup()

	first := &model.PendingToolApproval{
		CanonicalToolName: "test__first",
		Status:            model.ApprovalStatusPending,
		ExpiresAt:         time.Now().Add(time.Minute).UTC(),
		TelegramMessageID: 101,
	}
	second := &model.PendingToolApproval{
		CanonicalToolName: "test__second",
		Status:            model.ApprovalStatusPending,
		ExpiresAt:         time.Now().Add(time.Minute).UTC(),
		TelegramMessageID: 202,
	}
	if err := approver.cfg.DB.Create(first).Error; err != nil {
		t.Fatalf("failed to create first approval: %v", err)
	}
	if err := approver.cfg.DB.Create(second).Error; err != nil {
		t.Fatalf("failed to create second approval: %v", err)
	}

	// A prompt was armed for "first", but the reply explicitly targets "second";
	// the reply must win so concurrent requests cannot be mixed up.
	approver.awaitingReason.Store(approver.cfg.ApproverUserID, uint64(first.ID))
	approver.handleTextMessage("unsafe operation", 202)

	var updatedFirst model.PendingToolApproval
	var updatedSecond model.PendingToolApproval
	if err := approver.cfg.DB.First(&updatedFirst, first.ID).Error; err != nil {
		t.Fatalf("failed to read first approval: %v", err)
	}
	if err := approver.cfg.DB.First(&updatedSecond, second.ID).Error; err != nil {
		t.Fatalf("failed to read second approval: %v", err)
	}
	if updatedSecond.Status != model.ApprovalStatusRejected || updatedSecond.Reason != "unsafe operation" {
		t.Errorf("expected second to be rejected with reason, got status=%s reason=%q", updatedSecond.Status, updatedSecond.Reason)
	}
	if updatedFirst.Status != model.ApprovalStatusPending {
		t.Errorf("expected first to remain pending, got %s", updatedFirst.Status)
	}
}
