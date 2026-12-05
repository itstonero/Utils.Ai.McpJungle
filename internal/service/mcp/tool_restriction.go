package mcp

import (
	"context"
	"fmt"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mcpjungle/mcpjungle/internal/model"
	"gorm.io/gorm"
)

// requireToolApproval checks whether the given tool is restricted and, if so,
// blocks until the invocation is approved. It returns an error when the tool
// is restricted and approval is rejected, expired, cancelled, or unavailable.
func (m *MCPService) requireToolApproval(
	ctx context.Context,
	canonicalToolName string,
	serverName string,
	toolName string,
	args map[string]any,
) error {
	server, err := m.GetMcpServer(serverName)
	if err != nil {
		return fmt.Errorf("failed to get details about MCP server %s from DB: %w", serverName, err)
	}

	var tool model.Tool
	err = m.db.Where("server_id = ? AND name = ?", server.ID, toolName).First(&tool).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			// The tool is not tracked in the registry yet (eg- not synced);
			// nothing to restrict here. Normal invocation errors apply.
			return nil
		}
		return fmt.Errorf("failed to get tool %s: %w", canonicalToolName, err)
	}
	if !tool.Restricted {
		return nil
	}
	if m.approver == nil {
		return fmt.Errorf(
			"tool %s is restricted but no approval mechanism is configured; invocation denied",
			canonicalToolName,
		)
	}

	requestedBy := ""
	if client, ok := ctx.Value("client").(*model.McpClient); ok && client != nil {
		requestedBy = client.Name
	}
	if err := m.approver.RequestApproval(ctx, canonicalToolName, args, requestedBy); err != nil {
		return fmt.Errorf("tool %s invocation not approved: %w", canonicalToolName, err)
	}
	return nil
}

// latestRejectionReason returns the reason recorded for the most recent
// rejected approval of the given tool, if any.
func (m *MCPService) latestRejectionReason(canonicalToolName string) string {
	var approval model.PendingToolApproval
	err := m.db.Where(
		"canonical_tool_name = ? AND status = ?",
		canonicalToolName, model.ApprovalStatusRejected,
	).Order("id desc").First(&approval).Error
	if err != nil {
		return ""
	}
	return approval.Reason
}

// rejectionToolResult builds an MCP tool error result carrying the rejection
// (and reason when available) so agents receive it as a normal tool error
// instead of a transport-level failure.
func (m *MCPService) rejectionToolResult(canonicalToolName string, approvalErr error) *mcp.CallToolResult {
	msg := approvalErr.Error()
	if reason := m.latestRejectionReason(canonicalToolName); reason != "" {
		msg += fmt.Sprintf(" (reason: %s)", reason)
	}
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{mcp.NewTextContent(msg)},
	}
}
