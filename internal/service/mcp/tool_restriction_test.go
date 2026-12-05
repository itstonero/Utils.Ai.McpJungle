package mcp

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mcpjungle/mcpjungle/internal/model"
	"github.com/mcpjungle/mcpjungle/pkg/types"
)

type fakeApprover struct {
	calls   int
	err     error
	tool    string
	granted bool
}

func (f *fakeApprover) RequestApproval(_ context.Context, canonicalToolName string, _ map[string]any, _ string) error {
	f.calls++
	f.tool = canonicalToolName
	if f.err != nil {
		return f.err
	}
	if !f.granted {
		return errors.New("rejected")
	}
	return nil
}

func (f *fakeApprover) Shutdown() {}

func newRestrictionTestService(t *testing.T) (*MCPService, *fakeApprover) {
	t.Helper()
	db := testDB(t)
	approver := &fakeApprover{}
	s := &MCPService{db: db, approver: approver}
	return s, approver
}

func seedRestrictionTool(t *testing.T, s *MCPService, restricted bool) (serverName, canonical string) {
	t.Helper()
	server := &model.McpServer{Name: "gh", Transport: types.TransportStreamableHTTP, Config: []byte(`{"url": "http://localhost"}`)}
	if err := s.db.Create(server).Error; err != nil {
		t.Fatalf("failed to create server: %v", err)
	}
	tool := &model.Tool{Name: "create_issue", ServerID: server.ID, Enabled: true, Restricted: restricted}
	if err := s.db.Create(tool).Error; err != nil {
		t.Fatalf("failed to create tool: %v", err)
	}
	return server.Name, "gh__create_issue"
}

func TestRequireToolApprovalUnrestrictedToolSkipsApproval(t *testing.T) {
	s, approver := newRestrictionTestService(t)
	serverName, canonical := seedRestrictionTool(t, s, false)

	if err := s.requireToolApproval(context.Background(), canonical, serverName, "create_issue", nil); err != nil {
		t.Fatalf("expected unrestricted tool to pass, got error: %v", err)
	}
	if approver.calls != 0 {
		t.Errorf("expected no approval calls, got %d", approver.calls)
	}
}

func TestRequireToolApprovalRestrictedToolApproved(t *testing.T) {
	s, approver := newRestrictionTestService(t)
	serverName, canonical := seedRestrictionTool(t, s, true)
	approver.granted = true

	if err := s.requireToolApproval(context.Background(), canonical, serverName, "create_issue", map[string]any{"a": 1}); err != nil {
		t.Fatalf("expected approval to succeed, got error: %v", err)
	}
	if approver.calls != 1 || approver.tool != canonical {
		t.Errorf("unexpected approver usage: calls=%d tool=%s", approver.calls, approver.tool)
	}
}

func TestRequireToolApprovalRestrictedToolRejected(t *testing.T) {
	s, approver := newRestrictionTestService(t)
	serverName, canonical := seedRestrictionTool(t, s, true)
	approver.granted = false

	err := s.requireToolApproval(context.Background(), canonical, serverName, "create_issue", nil)
	if err == nil {
		t.Fatal("expected rejection error, got nil")
	}
	if want := "tool gh__create_issue invocation not approved"; want != "" && err.Error()[:len(want)] != want {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestRequireToolApprovalRestrictedWithoutApproverDenied(t *testing.T) {
	s, _ := newRestrictionTestService(t)
	serverName, canonical := seedRestrictionTool(t, s, true)
	s.approver = nil

	err := s.requireToolApproval(context.Background(), canonical, serverName, "create_issue", nil)
	if err == nil {
		t.Fatal("expected denial when no approver is configured, got nil")
	}
}

func TestRejectionToolResultIncludesLatestReason(t *testing.T) {
	s, _ := newRestrictionTestService(t)
	_, canonical := seedRestrictionTool(t, s, true)

	if got := s.latestRejectionReason(canonical); got != "" {
		t.Errorf("expected no reason initially, got %q", got)
	}
	result := s.rejectionToolResult(canonical, errors.New("rejected by the approver"))
	if !result.IsError {
		t.Error("expected IsError result")
	}

	approval := &model.PendingToolApproval{
		CanonicalToolName: canonical,
		Status:            model.ApprovalStatusRejected,
		Reason:            "not now",
		ExpiresAt:         time.Now().Add(time.Minute).UTC(),
	}
	if err := s.db.Create(approval).Error; err != nil {
		t.Fatalf("failed to create approval: %v", err)
	}

	if got := s.latestRejectionReason(canonical); got != "not now" {
		t.Errorf("expected reason %q, got %q", "not now", got)
	}
	result = s.rejectionToolResult(canonical, errors.New("rejected by the approver"))
	text := result.Content[0].(mcp.TextContent).Text
	if !strings.Contains(text, "reason: not now") {
		t.Errorf("expected result text to include reason, got %q", text)
	}
}
