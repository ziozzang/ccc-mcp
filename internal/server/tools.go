// Package server wires MCP tools to the session manager and claude runner.
package server

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/a405394/claude-code-mcp-go/internal/claude"
	"github.com/a405394/claude-code-mcp-go/internal/session"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// Handler holds shared state for all tool handlers.
type Handler struct {
	mgr *session.Manager
}

func NewHandler(mgr *session.Manager) *Handler {
	return &Handler{mgr: mgr}
}

// RegisterTools adds all MCP tools to the server.
func RegisterTools(s *server.MCPServer, h *Handler) {
	s.AddTool(toolClaudeCode(), h.handleClaudeCode)
	s.AddTool(toolClaudeCodeReply(), h.handleClaudeCodeReply)
	s.AddTool(toolClaudeCodeCheck(), h.handleClaudeCodeCheck)
	s.AddTool(toolClaudeCodeSession(), h.handleClaudeCodeSession)
	s.AddTool(toolClaudeCodeDelegate(), h.handleClaudeCodeDelegate)
}

// ── Tool definitions ──────────────────────────────────────────────────────────

func toolClaudeCode() mcp.Tool {
	return mcp.NewTool("claude_code",
		mcp.WithDescription("Start a new Claude Code agent session. Returns immediately with a sessionId; poll with claude_code_check for results."),
		mcp.WithString("prompt", mcp.Required(), mcp.Description("Task for the agent to execute")),
		mcp.WithString("cwd", mcp.Description("Working directory (defaults to server cwd)")),
		mcp.WithString("model", mcp.Description("Model override (e.g. claude-opus-4-8)")),
		mcp.WithNumber("maxTurns", mcp.Description("Max reasoning turns")),
		mcp.WithString("systemPrompt", mcp.Description("Custom system prompt")),
	)
}

func toolClaudeCodeReply() mcp.Tool {
	return mcp.NewTool("claude_code_reply",
		mcp.WithDescription("Send a follow-up prompt to an existing idle session."),
		mcp.WithString("sessionId", mcp.Required(), mcp.Description("Session ID from claude_code")),
		mcp.WithString("prompt", mcp.Required(), mcp.Description("Follow-up message")),
	)
}

func toolClaudeCodeCheck() mcp.Tool {
	return mcp.NewTool("claude_code_check",
		mcp.WithDescription("Poll session events or respond to a permission request."),
		mcp.WithString("action", mcp.Required(), mcp.Description("'poll' or 'respond_permission'")),
		mcp.WithString("sessionId", mcp.Required(), mcp.Description("Session ID")),
		mcp.WithNumber("cursor", mcp.Description("Event cursor for incremental polling (default 0)")),
		mcp.WithNumber("maxEvents", mcp.Description("Max events to return (default 200)")),
		mcp.WithString("requestId", mcp.Description("Permission requestId (for respond_permission)")),
		mcp.WithString("decision", mcp.Description("'allow', 'deny', or 'allow_for_session' (for respond_permission)")),
		mcp.WithString("denyMessage", mcp.Description("Custom deny reason")),
	)
}

func toolClaudeCodeSession() mcp.Tool {
	return mcp.NewTool("claude_code_session",
		mcp.WithDescription("List, inspect, or cancel sessions."),
		mcp.WithString("action", mcp.Required(), mcp.Description("'list', 'get', 'cancel', or 'interrupt'")),
		mcp.WithString("sessionId", mcp.Description("Session ID (required for get/cancel/interrupt)")),
	)
}

func toolClaudeCodeDelegate() mcp.Tool {
	return mcp.NewTool("claude_code_delegate",
		mcp.WithDescription("A2A: Delegate a sub-task to a new Claude Code agent and wait for its result synchronously. The sub-agent runs to completion and returns the result. Use for parallel or specialized sub-tasks."),
		mcp.WithString("prompt", mcp.Required(), mcp.Description("Task for the sub-agent")),
		mcp.WithString("cwd", mcp.Description("Working directory for sub-agent")),
		mcp.WithString("model", mcp.Description("Model override for sub-agent")),
		mcp.WithNumber("maxTurns", mcp.Description("Max turns for sub-agent")),
		mcp.WithNumber("timeoutSeconds", mcp.Description("Timeout in seconds (default 300)")),
	)
}

// ── Handlers ──────────────────────────────────────────────────────────────────

func (h *Handler) handleClaudeCode(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	prompt := mcp.ParseString(req, "prompt", "")
	if prompt == "" {
		return mcp.NewToolResultError("prompt is required"), nil
	}
	cwd := mcp.ParseString(req, "cwd", "")
	model := mcp.ParseString(req, "model", "")
	maxTurns := mcp.ParseInt(req, "maxTurns", 0)
	systemPrompt := mcp.ParseString(req, "systemPrompt", "")

	sessionCtx, cancel := context.WithTimeout(context.Background(), session.DefaultRunningSessionMax)
	sess, err := h.mgr.Create(cwd, model, cancel)
	if err != nil {
		cancel()
		return mcp.NewToolResultError(fmt.Sprintf("create session: %v", err)), nil
	}

	go h.runSession(sessionCtx, sess, claude.Options{
		Prompt:       prompt,
		CWD:          cwd,
		Model:        model,
		MaxTurns:     maxTurns,
		SystemPrompt: systemPrompt,
	})

	result := map[string]any{
		"sessionId":    sess.ID,
		"status":       session.StatusRunning,
		"pollInterval": 120000,
		"resumeToken":  sess.ResumeToken,
	}
	return jsonResult(result)
}

func (h *Handler) handleClaudeCodeReply(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	sessionID := mcp.ParseString(req, "sessionId", "")
	prompt := mcp.ParseString(req, "prompt", "")
	if sessionID == "" || prompt == "" {
		return mcp.NewToolResultError("sessionId and prompt are required"), nil
	}

	sess, ok := h.mgr.Get(sessionID)
	if !ok {
		return mcp.NewToolResultError(session.ErrSessionNotFound.Error()), nil
	}
	if status := sess.GetStatus(); status != session.StatusIdle && status != session.StatusError {
		return mcp.NewToolResultError(fmt.Sprintf("%v: session is %s", session.ErrSessionBusy, status)), nil
	}

	cliSessionID := "" // Get from last result event
	if r := sess.GetResult(); r != nil {
		if rm, ok := r.(map[string]any); ok {
			if sid, ok := rm["session_id"].(string); ok {
				cliSessionID = sid
			}
		}
	}

	sess.SetStatus(session.StatusRunning)
	sessionCtx, cancel := context.WithTimeout(context.Background(), session.DefaultRunningSessionMax)
	sess.TotalTurns++

	go func() {
		defer cancel()
		h.runSession(sessionCtx, sess, claude.Options{
			Prompt:   prompt,
			CWD:      sess.CWD,
			Model:    sess.Model,
			ResumeID: cliSessionID,
		})
	}()

	result := map[string]any{
		"sessionId":    sess.ID,
		"status":       session.StatusRunning,
		"pollInterval": 120000,
	}
	return jsonResult(result)
}

func (h *Handler) handleClaudeCodeCheck(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	action := mcp.ParseString(req, "action", "poll")
	sessionID := mcp.ParseString(req, "sessionId", "")
	if sessionID == "" {
		return mcp.NewToolResultError("sessionId is required"), nil
	}

	sess, ok := h.mgr.Get(sessionID)
	if !ok {
		return mcp.NewToolResultError(session.ErrSessionNotFound.Error()), nil
	}

	switch action {
	case "poll":
		cursor := mcp.ParseInt(req, "cursor", 0)
		maxEvents := mcp.ParseInt(req, "maxEvents", 200)
		events, nextCursor := sess.GetEvents(cursor, maxEvents)

		// Format pending permission actions
		pending := sess.GetPendingPermissions()
		actions := make([]map[string]any, 0, len(pending))
		for _, pr := range pending {
			actions = append(actions, map[string]any{
				"type":        "permission",
				"requestId":   pr.RequestID,
				"toolName":    pr.ToolName,
				"input":       pr.Input,
				"summary":     pr.Summary,
				"createdAt":   pr.CreatedAt.Format(time.RFC3339),
				"expiresAt":   pr.ExpiresAt.Format(time.RFC3339),
				"remainingMs": time.Until(pr.ExpiresAt).Milliseconds(),
			})
		}

		result := map[string]any{
			"sessionId":    sess.ID,
			"status":       sess.GetStatus(),
			"events":       events,
			"nextCursor":   nextCursor,
			"actions":      actions,
			"pollInterval": 120000,
			"result":       sess.GetResult(),
		}
		return jsonResult(result)

	case "respond_permission":
		requestID := mcp.ParseString(req, "requestId", "")
		decision := mcp.ParseString(req, "decision", "deny")
		denyMsg := mcp.ParseString(req, "denyMessage", "")
		if requestID == "" {
			return mcp.NewToolResultError("requestId is required for respond_permission"), nil
		}
		if !sess.RespondPermission(requestID, decision, denyMsg) {
			return mcp.NewToolResultError(session.ErrPermissionNotFound.Error()), nil
		}
		result := map[string]any{
			"sessionId": sess.ID,
			"status":    sess.GetStatus(),
			"requestId": requestID,
			"decision":  decision,
		}
		return jsonResult(result)

	default:
		return mcp.NewToolResultError(fmt.Sprintf("unknown action: %s", action)), nil
	}
}

func (h *Handler) handleClaudeCodeSession(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	action := mcp.ParseString(req, "action", "")
	sessionID := mcp.ParseString(req, "sessionId", "")

	switch action {
	case "list":
		sessions := h.mgr.List()
		out := make([]map[string]any, 0, len(sessions))
		for _, s := range sessions {
			out = append(out, sessionInfo(s))
		}
		return jsonResult(map[string]any{"sessions": out})

	case "get":
		if sessionID == "" {
			return mcp.NewToolResultError("sessionId required"), nil
		}
		s, ok := h.mgr.Get(sessionID)
		if !ok {
			return mcp.NewToolResultError(session.ErrSessionNotFound.Error()), nil
		}
		return jsonResult(map[string]any{"sessions": []map[string]any{sessionInfo(s)}})

	case "cancel", "interrupt":
		if sessionID == "" {
			return mcp.NewToolResultError("sessionId required"), nil
		}
		if !h.mgr.Cancel(sessionID) {
			return mcp.NewToolResultError(session.ErrSessionNotFound.Error()), nil
		}
		return jsonResult(map[string]any{"sessionId": sessionID, "status": session.StatusCancelled})

	default:
		return mcp.NewToolResultError(fmt.Sprintf("unknown action: %s", action)), nil
	}
}

// handleClaudeCodeDelegate implements A2A: runs a sub-agent synchronously and returns its result.
func (h *Handler) handleClaudeCodeDelegate(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	prompt := mcp.ParseString(req, "prompt", "")
	if prompt == "" {
		return mcp.NewToolResultError("prompt is required"), nil
	}
	cwd := mcp.ParseString(req, "cwd", "")
	model := mcp.ParseString(req, "model", "")
	maxTurns := mcp.ParseInt(req, "maxTurns", 0)
	timeoutSec := mcp.ParseInt(req, "timeoutSeconds", 300)

	subCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
	defer cancel()

	opts := claude.Options{
		Prompt:   prompt,
		CWD:      cwd,
		Model:    model,
		MaxTurns: maxTurns,
	}

	evCh, err := claude.Run(subCtx, opts)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("delegate failed to start: %v", err)), nil
	}

	var finalResult string
	var totalCost float64
	var isError bool
	var allEvents []map[string]any

	for ev := range evCh {
		evMap := map[string]any{"type": ev.Type}
		if ev.Message != nil {
			evMap["message"] = ev.Message
		}
		if ev.Error != "" {
			evMap["error"] = ev.Error
		}
		allEvents = append(allEvents, evMap)

		switch ev.Type {
		case "result":
			finalResult = ev.Result
			totalCost = ev.TotalCost
			isError = ev.IsError
		case "error":
			isError = true
			finalResult = ev.Error
		}
	}

	result := map[string]any{
		"result":       finalResult,
		"isError":      isError,
		"totalCostUsd": totalCost,
		"events":       allEvents,
	}
	if isError {
		result["error"] = finalResult
		return jsonResult(result)
	}
	return jsonResult(result)
}

// ── Session runner ─────────────────────────────────────────────────────────────

func (h *Handler) runSession(ctx context.Context, sess *session.Session, opts claude.Options) {
	evCh, err := claude.Run(ctx, opts)
	if err != nil {
		sess.AddEvent("error", map[string]any{"message": err.Error()})
		sess.SetStatus(session.StatusError)
		sess.LastError = err.Error()
		return
	}

	for ev := range evCh {
		switch ev.Type {
		case "system":
			if ev.Subtype == "init" {
				// Store CLI session ID so we can resume
				sess.SetResult(map[string]any{"session_id": ev.SessionID})
				sess.AddEvent("system", map[string]any{"subtype": ev.Subtype, "session_id": ev.SessionID, "tools": ev.Tools})
			}
		case "assistant":
			sess.TotalTurns++
			sess.AddEvent("output", map[string]any{"message": ev.Message})
		case "result":
			sess.TotalCostUSD += ev.TotalCost
			finalResult := map[string]any{
				"subtype":        ev.Subtype,
				"result":         ev.Result,
				"cost_usd":       ev.CostUSD,
				"total_cost_usd": ev.TotalCost,
				"duration_ms":    ev.DurationMs,
				"is_error":       ev.IsError,
			}
			// Preserve session_id from previous result
			if r := sess.GetResult(); r != nil {
				if rm, ok := r.(map[string]any); ok {
					if sid, ok := rm["session_id"].(string); ok {
						finalResult["session_id"] = sid
					}
				}
			}
			sess.SetResult(finalResult)
			sess.AddEvent("result", finalResult)
			if ev.IsError {
				sess.SetStatus(session.StatusError)
			} else {
				sess.SetStatus(session.StatusIdle)
			}
			return
		case "error":
			sess.AddEvent("error", map[string]any{"message": ev.Error})
			sess.SetStatus(session.StatusError)
			sess.LastError = ev.Error
			return
		default:
			if ev.Type != "" {
				sess.AddEvent(ev.Type, map[string]any{"raw": string(ev.Message)})
			}
		}
	}

	// Channel closed without result (e.g. context cancelled)
	if sess.GetStatus() == session.StatusRunning {
		sess.SetStatus(session.StatusCancelled)
	}
}

// ── Helpers ───────────────────────────────────────────────────────────────────

func sessionInfo(s *session.Session) map[string]any {
	s.TotalTurns++ // read only for display, revert
	s.TotalTurns--
	return map[string]any{
		"sessionId":    s.ID,
		"status":       s.GetStatus(),
		"createdAt":    s.CreatedAt.Format(time.RFC3339),
		"lastActiveAt": s.LastActiveAt.Format(time.RFC3339),
		"cwd":          s.CWD,
		"model":        s.Model,
		"totalTurns":   s.TotalTurns,
		"totalCostUsd": s.TotalCostUSD,
		"lastError":    s.LastError,
	}
}

func jsonResult(v any) (*mcp.CallToolResult, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("marshal: %v", err)), nil
	}
	return mcp.NewToolResultText(string(b)), nil
}
