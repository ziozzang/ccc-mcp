package server

// ACP (Agent Communication Protocol) — BeeAI/IBM spec
// Endpoints:
//   GET  /agents                       — list agents
//   POST /agents/{name}/runs           — create a run
//   GET  /agents/{name}/runs/{run_id}  — get run status + output
//   POST /agents/{name}/runs/{run_id}/cancel — cancel run

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/a405394/claude-code-mcp-go/internal/claude"
	"github.com/a405394/claude-code-mcp-go/internal/session"
)

const acpAgentName = "claude-code"

type ACPServer struct {
	mgr *session.Manager
	mux *http.ServeMux
}

func NewACPServer(mgr *session.Manager) *ACPServer {
	a := &ACPServer{mgr: mgr, mux: http.NewServeMux()}
	a.mux.HandleFunc("GET /acp/agents", a.listAgents)
	a.mux.HandleFunc("POST /acp/agents/{name}/runs", a.createRun)
	a.mux.HandleFunc("GET /acp/agents/{name}/runs/{runId}", a.getRun)
	a.mux.HandleFunc("POST /acp/agents/{name}/runs/{runId}/cancel", a.cancelRun)
	return a
}

func (a *ACPServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mux.ServeHTTP(w, r)
}

// ── ACP types ─────────────────────────────────────────────────────────────────

type ACPAgent struct {
	Name        string            `json:"name"`
	Description string            `json:"description"`
	Metadata    map[string]string `json:"metadata,omitempty"`
}

type ACPMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type ACPRunRequest struct {
	Input   []ACPMessage      `json:"input"`
	Config  map[string]any    `json:"config,omitempty"`
}

type ACPRunResponse struct {
	RunID     string       `json:"run_id"`
	AgentName string       `json:"agent_name"`
	Status    string       `json:"status"` // created | running | completed | failed | cancelled
	CreatedAt time.Time    `json:"created_at"`
	UpdatedAt time.Time    `json:"updated_at"`
	Output    []ACPMessage `json:"output,omitempty"`
	Error     string       `json:"error,omitempty"`
}

// ── Handlers ──────────────────────────────────────────────────────────────────

func (a *ACPServer) listAgents(w http.ResponseWriter, r *http.Request) {
	agents := []ACPAgent{
		{
			Name:        acpAgentName,
			Description: "Claude Code CLI agent — executes coding, file, and shell tasks autonomously",
			Metadata: map[string]string{
				"version":   "1.0.0",
				"transport": "http",
			},
		},
	}
	writeJSON(w, http.StatusOK, map[string]any{"agents": agents})
}

func (a *ACPServer) createRun(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name != acpAgentName {
		writeErr(w, http.StatusNotFound, "agent not found: "+name)
		return
	}

	var body ACPRunRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid request body")
		return
	}

	// Extract prompt from input messages (concatenate user messages)
	var promptParts []string
	for _, msg := range body.Input {
		if msg.Role == "user" || msg.Role == "human" {
			promptParts = append(promptParts, msg.Content)
		}
	}
	prompt := strings.Join(promptParts, "\n")
	if prompt == "" {
		writeErr(w, http.StatusBadRequest, "no user message in input")
		return
	}

	// Extract optional config
	cwd, _ := body.Config["cwd"].(string)
	model, _ := body.Config["model"].(string)
	maxTurns, _ := body.Config["maxTurns"].(float64)

	sessCtx, cancel := context.WithTimeout(context.Background(), session.DefaultRunningSessionMax)
	sess, err := a.mgr.Create(cwd, model, cancel)
	if err != nil {
		cancel()
		writeErr(w, http.StatusServiceUnavailable, err.Error())
		return
	}

	h := &Handler{mgr: a.mgr}
	go h.runSession(sessCtx, sess, claude.Options{
		Prompt:   prompt,
		CWD:      cwd,
		Model:    model,
		MaxTurns: int(maxTurns),
	})

	resp := ACPRunResponse{
		RunID:     sess.ID,
		AgentName: acpAgentName,
		Status:    "running",
		CreatedAt: sess.CreatedAt,
		UpdatedAt: sess.LastActiveAt,
	}
	writeJSON(w, http.StatusCreated, resp)
}

func (a *ACPServer) getRun(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("runId")
	sess, ok := a.mgr.Get(runID)
	if !ok {
		writeErr(w, http.StatusNotFound, "run not found")
		return
	}

	resp := ACPRunResponse{
		RunID:     sess.ID,
		AgentName: acpAgentName,
		Status:    acpStatus(sess.GetStatus()),
		CreatedAt: sess.CreatedAt,
		UpdatedAt: sess.LastActiveAt,
		Error:     sess.LastError,
	}

	// Add output when complete
	if result := sess.GetResult(); result != nil {
		if rm, ok := result.(map[string]any); ok {
			if text, ok := rm["result"].(string); ok && text != "" {
				resp.Output = []ACPMessage{{Role: "assistant", Content: text}}
			}
		}
	}

	writeJSON(w, http.StatusOK, resp)
}

func (a *ACPServer) cancelRun(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("runId")
	if !a.mgr.Cancel(runID) {
		writeErr(w, http.StatusNotFound, "run not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"run_id": runID, "status": "cancelled"})
}

// acpStatus maps internal session status to ACP run status.
func acpStatus(s string) string {
	switch s {
	case session.StatusRunning, session.StatusWaitingPermission:
		return "running"
	case session.StatusIdle:
		return "completed"
	case session.StatusError:
		return "failed"
	case session.StatusCancelled:
		return "cancelled"
	default:
		return "created"
	}
}
