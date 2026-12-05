// Package approval provides tool invocation approval workflows, currently
// backed by Telegram.
package approval

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/mcpjungle/mcpjungle/internal/model"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

const (
	// DefaultApprovalTimeout is how long a restricted tool invocation waits
	// for a decision before it is expired.
	DefaultApprovalTimeout = 5 * time.Minute

	// approvalPollInterval is how often the DB is checked for a decision while
	// a caller is waiting for approval.
	approvalPollInterval = 2 * time.Second

	// telegramLongPollTimeoutSec is the getUpdates long-poll duration.
	telegramLongPollTimeoutSec = 30

	// countdownUpdateInterval is how often the approval card's countdown is
	// refreshed via message edits.
	countdownUpdateInterval = 30 * time.Second
)

// ToolApprover gates restricted tool invocations behind an approval workflow.
type ToolApprover interface {
	// RequestApproval blocks until the invocation is approved, rejected, or expired.
	// It returns nil when approved, and an error otherwise.
	RequestApproval(ctx context.Context, canonicalToolName string, args map[string]any, requestedBy string) error

	// Shutdown stops any background workers (eg- Telegram update polling).
	Shutdown()
}

// TelegramApprovalConfig configures the Telegram-based approver.
type TelegramApprovalConfig struct {
	BotToken        string
	ApproverUserID  int64
	DB              *gorm.DB
	Timeout         time.Duration
	PollInterval    time.Duration
	TelegramBaseURL string // defaults to https://api.telegram.org; overridable in tests
	HTTPClient      *http.Client
}

// TelegramApprover implements ToolApprover using a Telegram bot.
// Approval requests are persisted in the PendingToolApproval table so they
// survive gateway restarts (stale pending requests are expired on next wait).
type TelegramApprover struct {
	cfg        TelegramApprovalConfig
	httpClient *http.Client
	baseURL    string
	timeout    time.Duration

	cancel  context.CancelFunc
	wg      sync.WaitGroup
	mu      sync.Mutex
	stopped bool

	// countdowns tracks the active countdown stop channels per approval ID so
	// decisions can stop the periodic message edits.
	countdowns sync.Map

	// awaitingReason holds the approval ID whose rejection reason the approver
	// is about to type. The next text message from the approver is consumed as
	// the reason.
	awaitingReason sync.Map
}

// NewTelegramApprover validates the configuration and returns an approver.
func NewTelegramApprover(cfg TelegramApprovalConfig) (*TelegramApprover, error) {
	if cfg.BotToken == "" {
		return nil, fmt.Errorf("telegram bot token is required")
	}
	if cfg.ApproverUserID == 0 {
		return nil, fmt.Errorf("telegram approver user ID is required")
	}
	if cfg.DB == nil {
		return nil, fmt.Errorf("database connection is required")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultApprovalTimeout
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = approvalPollInterval
	}
	baseURL := cfg.TelegramBaseURL
	if baseURL == "" {
		baseURL = "https://api.telegram.org"
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 60 * time.Second}
	}
	return &TelegramApprover{
		cfg:        cfg,
		httpClient: httpClient,
		baseURL:    baseURL,
		timeout:    cfg.Timeout,
	}, nil
}

// Start launches the Telegram long-polling worker that processes approval
// callbacks from the configured approver.
func (a *TelegramApprover) Start() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cancel != nil || a.stopped {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.cancel = cancel
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		a.pollUpdates(ctx)
	}()
}

// Shutdown stops the Telegram update polling worker.
func (a *TelegramApprover) Shutdown() {
	a.mu.Lock()
	if a.cancel != nil {
		a.cancel()
		a.cancel = nil
	}
	a.stopped = true
	a.mu.Unlock()
	a.wg.Wait()
}

// RequestApproval creates a pending approval, notifies the approver on
// Telegram, and blocks until a decision is made or the request expires.
func (a *TelegramApprover) RequestApproval(ctx context.Context, canonicalToolName string, args map[string]any, requestedBy string) error {
	now := time.Now().UTC()
	argsJSON, err := json.Marshal(args)
	if err != nil {
		return fmt.Errorf("failed to serialize tool arguments for approval: %w", err)
	}
	approval := &model.PendingToolApproval{
		CanonicalToolName: canonicalToolName,
		Arguments:         datatypes.JSON(argsJSON),
		Status:            model.ApprovalStatusPending,
		RequestedBy:       requestedBy,
		ExpiresAt:         now.Add(a.timeout),
	}
	if err := a.cfg.DB.Create(approval).Error; err != nil {
		return fmt.Errorf("failed to create pending tool approval: %w", err)
	}

	// Best-effort notification; the decision can still be made via any other
	// mechanism that updates the DB, but normally it comes from Telegram.
	messageID, err := a.sendApprovalMessage(approval)
	if err != nil {
		a.resolveApproval(approval, model.ApprovalStatusExpired, "system", now)
		return fmt.Errorf("failed to send approval request to Telegram approver: %w", err)
	}
	a.startCountdown(approval, messageID)
	defer a.stopCountdown(approval.ID)
	a.cfg.DB.Model(approval).Update("telegram_message_id", messageID)

	for {
		select {
		case <-ctx.Done():
			a.resolveApproval(approval, model.ApprovalStatusExpired, "system", time.Now().UTC())
			return fmt.Errorf("tool %s approval cancelled: %w", canonicalToolName, ctx.Err())
		case <-time.After(a.cfg.PollInterval):
		}

		var current model.PendingToolApproval
		if err := a.cfg.DB.First(&current, approval.ID).Error; err != nil {
			return fmt.Errorf("failed to read tool approval status for %s: %w", canonicalToolName, err)
		}
		switch current.Status {
		case model.ApprovalStatusApproved:
			return nil
		case model.ApprovalStatusRejected:
			return fmt.Errorf("tool %s invocation was rejected by the approver", canonicalToolName)
		case model.ApprovalStatusExpired:
			return fmt.Errorf("tool %s approval request expired", canonicalToolName)
		}

		if time.Now().UTC().After(current.ExpiresAt) {
			a.resolveApproval(&current, model.ApprovalStatusExpired, "system", time.Now().UTC())
			return fmt.Errorf("tool %s approval request expired", canonicalToolName)
		}
	}
}

// startCountdown launches the periodic countdown editor for an approval card.
func (a *TelegramApprover) startCountdown(approval *model.PendingToolApproval, messageID int64) {
	if messageID == 0 {
		return
	}
	stop := make(chan struct{})
	a.countdowns.Store(approval.ID, stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(countdownUpdateInterval):
			}
			remaining := time.Until(approval.ExpiresAt)
			if remaining <= 0 {
				return
			}
			_ = a.editCountdown(a.cfg.ApproverUserID, messageID, approval, remaining)
		}
	}()
}

// stopCountdown stops and unregisters the countdown editor for an approval.
func (a *TelegramApprover) stopCountdown(approvalID uint) {
	if ch, ok := a.countdowns.LoadAndDelete(approvalID); ok {
		close(ch.(chan struct{}))
	}
}

// resolveApproval marks an approval record with a final status.
func (a *TelegramApprover) resolveApproval(approval *model.PendingToolApproval, status, decidedBy string, at time.Time) {
	updates := map[string]any{
		"status":      status,
		"resolved_at": at,
		"decided_by":  decidedBy,
	}
	if approval.Reason != "" {
		updates["reason"] = approval.Reason
	}
	a.cfg.DB.Model(approval).Updates(updates)
}

// pollUpdates long-polls Telegram for callback queries and applies approve /
// reject decisions, but only from the configured approver user.
func (a *TelegramApprover) pollUpdates(ctx context.Context) {
	offset := int64(0)
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		var updates struct {
			OK     bool `json:"ok"`
			Result []struct {
				UpdateID int64 `json:"update_id"`
				Message  *struct {
					From struct {
						ID int64 `json:"id"`
					} `json:"from"`
					Text           string `json:"text"`
					ReplyToMessage *struct {
						MessageID int64 `json:"message_id"`
					} `json:"reply_to_message"`
				} `json:"message"`
				CallbackQuery *struct {
					ID      string `json:"id"`
					Message *struct {
						MessageID int64 `json:"message_id"`
						Chat      struct {
							ID int64 `json:"id"`
						} `json:"chat"`
					} `json:"message"`
					From struct {
						ID int64 `json:"id"`
					} `json:"from"`
					Data string `json:"data"`
				} `json:"callback_query"`
			} `json:"result"`
		}

		url := fmt.Sprintf("%s/bot%s/getUpdates?timeout=%d&allowed_updates=%s",
			a.baseURL, a.cfg.BotToken, telegramLongPollTimeoutSec, `["callback_query","message"]`)
		if offset > 0 {
			url = fmt.Sprintf("%s&offset=%d", url, offset)
		}
		if err := a.doJSON(ctx, http.MethodGet, url, nil, &updates); err != nil {
			// Network errors are transient; back off briefly and retry.
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
			continue
		}

		for _, u := range updates.Result {
			if u.UpdateID >= offset {
				offset = u.UpdateID + 1
			}
			if msg := u.Message; msg != nil && msg.From.ID == a.cfg.ApproverUserID && msg.Text != "" {
				var replyToMessageID int64
				if msg.ReplyToMessage != nil {
					replyToMessageID = msg.ReplyToMessage.MessageID
				}
				a.handleTextMessage(msg.Text, replyToMessageID)
				continue
			}
			cb := u.CallbackQuery
			if cb == nil || cb.From.ID != a.cfg.ApproverUserID {
				continue
			}
			var messageID int64
			var chatID int64
			if cb.Message != nil {
				messageID = cb.Message.MessageID
				chatID = cb.Message.Chat.ID
			}
			a.handleCallback(cb.ID, cb.Data, chatID, messageID)
		}
	}
}

// handleCallback processes an approve:<id> or reject:<id> callback.
func (a *TelegramApprover) handleCallback(callbackID, data string, chatID, messageID int64) {
	action, id, ok := strings.Cut(data, ":")
	if !ok {
		_ = a.answerCallback(callbackID, "Invalid approval request")
		return
	}
	var approvalID uint64
	if _, err := fmt.Sscanf(id, "%d", &approvalID); err != nil {
		_ = a.answerCallback(callbackID, "Invalid approval request")
		return
	}

	var approval model.PendingToolApproval
	if err := a.cfg.DB.First(&approval, approvalID).Error; err != nil {
		_ = a.answerCallback(callbackID, "Approval request not found")
		return
	}
	if approval.Status != model.ApprovalStatusPending || time.Now().UTC().After(approval.ExpiresAt) {
		a.resolveApproval(&approval, model.ApprovalStatusExpired, "system", time.Now().UTC())
		_ = a.answerCallback(callbackID, "Approval request already expired")
		return
	}

	now := time.Now().UTC()
	// Stop the countdown edits before writing the final decision so the
	// countdown cannot overwrite the resolved card.
	a.stopCountdown(approval.ID)
	var decision string
	switch action {
	case "approve":
		a.resolveApproval(&approval, model.ApprovalStatusApproved, fmt.Sprintf("telegram:%d", a.cfg.ApproverUserID), now)
		decision = model.ApprovalStatusApproved
		_ = a.answerCallback(callbackID, "Approved")
	case "reject":
		a.resolveApproval(&approval, model.ApprovalStatusRejected, fmt.Sprintf("telegram:%d", a.cfg.ApproverUserID), now)
		decision = model.ApprovalStatusRejected
		_ = a.answerCallback(callbackID, "Rejected")
	case "reject_msg":
		// Ask for a reason; the approver's next text message completes the rejection.
		a.awaitingReason.Store(a.cfg.ApproverUserID, approval.ID)
		_ = a.answerCallback(callbackID, "Reply to this card with the rejection reason")
		return
	default:
		_ = a.answerCallback(callbackID, "Unknown action")
		return
	}
	// Update the card so the buttons disappear and the decision is visible;
	// otherwise stale buttons cause confusion when several approvals are pending.
	_ = a.editDecisionMessage(chatID, messageID, &approval, decision)
}

// handleTextMessage handles the approver's typed rejection reason. When the
// message is a reply to an approval card, it targets that specific request
// (safe with many pending approvals). Otherwise it falls back to the most
// recent "Reject with reason" prompt.
func (a *TelegramApprover) handleTextMessage(text string, replyToMessageID int64) {
	if replyToMessageID != 0 {
		var byMessage model.PendingToolApproval
		err := a.cfg.DB.Where(
			"telegram_message_id = ? AND status = ?",
			replyToMessageID, model.ApprovalStatusPending,
		).First(&byMessage).Error
		if err == nil {
			a.rejectWithReason(&byMessage, text)
			return
		}
	}

	val, ok := a.awaitingReason.LoadAndDelete(a.cfg.ApproverUserID)
	if !ok {
		return
	}
	approvalID := val.(uint64)

	var approval model.PendingToolApproval
	if err := a.cfg.DB.First(&approval, approvalID).Error; err != nil {
		return
	}
	if approval.Status != model.ApprovalStatusPending || time.Now().UTC().After(approval.ExpiresAt) {
		return
	}

	a.rejectWithReason(&approval, text)
}

// rejectWithReason resolves an approval as rejected with the given reason and
// updates its card.
func (a *TelegramApprover) rejectWithReason(approval *model.PendingToolApproval, text string) {
	// Stop the countdown edits before writing the final decision.
	a.stopCountdown(approval.ID)

	reason := strings.TrimSpace(text)
	if len(reason) > 500 {
		reason = reason[:500]
	}
	approval.Reason = reason
	a.resolveApproval(approval, model.ApprovalStatusRejected, fmt.Sprintf("telegram:%d", a.cfg.ApproverUserID), time.Now().UTC())
	_ = a.editDecisionMessage(a.cfg.ApproverUserID, approval.TelegramMessageID, approval, model.ApprovalStatusRejected)
}

// editDecisionMessage rewrites the approval card after a decision, replacing
// the buttons with the outcome.
func (a *TelegramApprover) editDecisionMessage(chatID, messageID int64, approval *model.PendingToolApproval, decision string) error {
	if chatID == 0 || messageID == 0 {
		return nil
	}
	icon := "✅"
	if decision != model.ApprovalStatusApproved {
		icon = "❌"
	}
	text := fmt.Sprintf(
		"%s\n\n<b>%s by %d at %s</b>",
		formatApprovalMessage(approval, nil),
		icon+" "+strings.ToUpper(decision[:1])+decision[1:],
		a.cfg.ApproverUserID,
		time.Now().UTC().Format("15:04:05 UTC"),
	)
	if approval.Reason != "" {
		text += fmt.Sprintf("\n<b>Reason:</b> <i>%s</i>", escapeHTML(approval.Reason))
	}
	payload := map[string]any{
		"chat_id":    chatID,
		"message_id": messageID,
		"text":       text,
		"parse_mode": "HTML",
	}
	var resp struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
	}
	url := fmt.Sprintf("%s/bot%s/editMessageText", a.baseURL, a.cfg.BotToken)
	if err := a.doJSON(context.Background(), http.MethodPost, url, payload, &resp); err != nil {
		return err
	}
	if !resp.OK {
		return fmt.Errorf("telegram editMessageText failed: %s", resp.Description)
	}
	return nil
}

// editCountdown refreshes the countdown line on a pending approval card.
func (a *TelegramApprover) editCountdown(chatID, messageID int64, approval *model.PendingToolApproval, remaining time.Duration) error {
	text := formatApprovalMessage(approval, &remaining)
	// editMessageText removes the inline keyboard unless it is re-sent, so
	// pending cards must keep their buttons across countdown refreshes.
	keyboardJSON, err := a.approvalKeyboardJSON(approval)
	if err != nil {
		return fmt.Errorf("failed to serialize approval keyboard: %w", err)
	}
	payload := map[string]any{
		"chat_id":      chatID,
		"message_id":   messageID,
		"text":         text,
		"parse_mode":   "HTML",
		"reply_markup": json.RawMessage(keyboardJSON),
	}
	var resp struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
	}
	url := fmt.Sprintf("%s/bot%s/editMessageText", a.baseURL, a.cfg.BotToken)
	if err := a.doJSON(context.Background(), http.MethodPost, url, payload, &resp); err != nil {
		return err
	}
	if !resp.OK {
		return fmt.Errorf("telegram editMessageText failed: %s", resp.Description)
	}
	return nil
}

// sendApprovalMessage sends the approval request with Approve/Reject buttons.
func (a *TelegramApprover) sendApprovalMessage(approval *model.PendingToolApproval) (int64, error) {
	keyboardJSON, err := a.approvalKeyboardJSON(approval)
	if err != nil {
		return 0, fmt.Errorf("failed to serialize approval keyboard: %w", err)
	}
	remaining := time.Until(approval.ExpiresAt)
	text := formatApprovalMessage(approval, &remaining)
	payload := map[string]any{
		"chat_id":              a.cfg.ApproverUserID,
		"text":                 text,
		"parse_mode":           "HTML",
		"link_preview_options": map[string]bool{"is_disabled": true},
		"reply_markup":         json.RawMessage(keyboardJSON),
	}
	var resp struct {
		OK     bool `json:"ok"`
		Result struct {
			MessageID int64 `json:"message_id"`
		} `json:"result"`
		Description string `json:"description"`
	}
	url := fmt.Sprintf("%s/bot%s/sendMessage", a.baseURL, a.cfg.BotToken)
	if err := a.doJSON(context.Background(), http.MethodPost, url, payload, &resp); err != nil {
		return 0, err
	}
	if !resp.OK {
		return 0, fmt.Errorf("telegram sendMessage failed: %s", resp.Description)
	}
	return resp.Result.MessageID, nil
}

// approvalKeyboardJSON builds the inline button markup for a pending card.
func (a *TelegramApprover) approvalKeyboardJSON(approval *model.PendingToolApproval) ([]byte, error) {
	keyboard := map[string]any{
		"inline_keyboard": [][]map[string]string{{
			{"text": "✅ Approve", "callback_data": fmt.Sprintf("approve:%d", approval.ID)},
			{"text": "❌ Reject", "callback_data": fmt.Sprintf("reject:%d", approval.ID)},
			{"text": "💬 Reject with reason", "callback_data": fmt.Sprintf("reject_msg:%d", approval.ID)},
		}},
	}
	return json.Marshal(keyboard)
}

// formatApprovalMessage renders the approval card as styled HTML.
func formatApprovalMessage(approval *model.PendingToolApproval, remaining *time.Duration) string {
	var sb strings.Builder
	sb.WriteString("\U0001F6A8 <b>Tool invocation approval required</b>\n\n")
	fmt.Fprintf(&sb, "<b>Tool:</b> <code>%s</code>\n", escapeHTML(approval.CanonicalToolName))

	if approval.RequestedBy != "" {
		fmt.Fprintf(&sb, "<b>Requested by:</b> %s\n", escapeHTML(approval.RequestedBy))
	}
	if len(approval.Arguments) > 0 && string(approval.Arguments) != "null" {
		var pretty bytes.Buffer
		if json.Indent(&pretty, []byte(approval.Arguments), "", "  ") == nil {
			sb.WriteString("\n<b>Arguments:</b>\n")
			fmt.Fprintf(&sb, "<pre><code>%s</code></pre>\n", escapeHTML(pretty.String()))
		}
	}

	if remaining != nil {
		fmt.Fprintf(&sb, "\n<b>Expires in:</b> %s\n", formatRemaining(*remaining))
	} else {
		fmt.Fprintf(&sb, "\n<b>Expired at:</b> %s\n", approval.ExpiresAt.Format("15:04:05 UTC"))
	}
	sb.WriteString("\n<i>This invocation is blocked until you decide.</i>")
	return sb.String()
}

// formatRemaining renders a duration as a compact human-readable countdown.
func formatRemaining(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	totalSeconds := int(d.Seconds())
	minutes := totalSeconds / 60
	seconds := totalSeconds % 60
	return fmt.Sprintf("%dm %02ds", minutes, seconds)
}

// escapeHTML escapes characters that Telegram's HTML parse mode treats as markup.
func escapeHTML(s string) string {
	replacer := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	return replacer.Replace(s)
}

// answerCallback acknowledges an inline button press with a short message.
func (a *TelegramApprover) answerCallback(callbackID, text string) error {
	payload := map[string]any{"callback_query_id": callbackID, "text": text}
	var resp struct {
		OK bool `json:"ok"`
	}
	url := fmt.Sprintf("%s/bot%s/answerCallbackQuery", a.baseURL, a.cfg.BotToken)
	return a.doJSON(context.Background(), http.MethodPost, url, payload, &resp)
}

// doJSON performs an HTTP request against the Telegram API.
func (a *TelegramApprover) doJSON(ctx context.Context, method, url string, payload any, out any) error {
	body := bytes.NewBuffer(nil)
	if payload != nil {
		if err := json.NewEncoder(body).Encode(payload); err != nil {
			return fmt.Errorf("failed to encode telegram request: %w", err)
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return fmt.Errorf("failed to create telegram request: %w", err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("failed to call telegram API: %w", err)
	}
	defer resp.Body.Close()
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return fmt.Errorf("failed to decode telegram response: %w", err)
		}
	}
	return nil
}
