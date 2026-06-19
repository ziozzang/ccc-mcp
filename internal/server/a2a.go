package server

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/a405394/claude-code-mcp-go/internal/claude"
	"github.com/a405394/claude-code-mcp-go/internal/session"
)

// A2AServer exposes claude_code over HTTP following a simplified A2A task protocol.
// Endpoints:
//   GET  /.well-known/agent.json   — agent card
//   POST /tasks/send               — submit a task (async)
//   GET  /tasks/{id}               — poll task status
//   POST /tasks/{id}/cancel        — cancel a task

type A2AServer struct {
	mgr  *session.Manager
	mux  *http.ServeMux
}

func NewA2AServer(mgr *session.Manager) *A2AServer {
	a := &A2AServer{mgr: mgr, mux: http.NewServeMux()}
	a.mux.HandleFunc("GET /.well-known/agent.json", a.agentCard)
	a.mux.HandleFunc("POST /tasks/send", a.sendTask)
	a.mux.HandleFunc("GET /tasks/{id}", a.getTask)
	a.mux.HandleFunc("POST /tasks/{id}/cancel", a.cancelTask)
	return a
}

func (a *A2AServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mux.ServeHTTP(w, r)
}

// agentCard returns the A2A agent descriptor.
func (a *A2AServer) agentCard(w http.ResponseWriter, r *http.Request) {
	card := map[string]any{
		"name":        "claude-code-mcp-go",
		"description": "Claude Code agent accessible via A2A protocol",
		"version":     "1.0.0",
		"capabilities": map[string]any{
			"streaming":     false,
			"pushNotify":    false,
			"stateTransitionHistory": true,
		},
		"skills": []map[string]any{
			{
				"id":          "execute",
				"name":        "Execute coding task",
				"description": "Run any coding, file, or shell task via Claude Code CLI",
				"inputModes":  []string{"text"},
				"outputModes": []string{"text"},
			},
		},
	}
	writeJSON(w, http.StatusOK, card)
}

// TaskSendRequest is the body for POST /tasks/send.
type TaskSendRequest struct {
	Prompt    string `json:"prompt"`
	CWD       string `json:"cwd,omitempty"`
	Model     string `json:"model,omitempty"`
	MaxTurns  int    `json:"maxTurns,omitempty"`
}

// TaskResponse is returned for task status queries.
type TaskResponse struct {
	ID           string    `json:"id"`
	Status       string    `json:"status"`
	CreatedAt    time.Time `json:"createdAt"`
	LastActiveAt time.Time `json:"lastActiveAt"`
	Result       any       `json:"result,omitempty"`
	Error        string    `json:"error,omitempty"`
}

func (a *A2AServer) sendTask(w http.ResponseWriter, r *http.Request) {
	var body TaskSendRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if body.Prompt == "" {
		writeErr(w, http.StatusBadRequest, "prompt is required")
		return
	}

	sessCtx, cancel := context.WithTimeout(context.Background(), session.DefaultRunningSessionMax)

	sess, err := a.mgr.Create(body.CWD, body.Model, cancel)
	if err != nil {
		cancel()
		writeErr(w, http.StatusServiceUnavailable, err.Error())
		return
	}

	h := &Handler{mgr: a.mgr}
	go h.runSession(sessCtx, sess, claude.Options{
		Prompt:   body.Prompt,
		CWD:      body.CWD,
		Model:    body.Model,
		MaxTurns: body.MaxTurns,
	})

	writeJSON(w, http.StatusAccepted, TaskResponse{
		ID:           sess.ID,
		Status:       session.StatusRunning,
		CreatedAt:    sess.CreatedAt,
		LastActiveAt: sess.LastActiveAt,
	})
}

func (a *A2AServer) getTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sess, ok := a.mgr.Get(id)
	if !ok {
		writeErr(w, http.StatusNotFound, "task not found")
		return
	}
	resp := TaskResponse{
		ID:           sess.ID,
		Status:       sess.GetStatus(),
		CreatedAt:    sess.CreatedAt,
		LastActiveAt: sess.LastActiveAt,
		Result:       sess.GetResult(),
		Error:        sess.LastError,
	}
	writeJSON(w, http.StatusOK, resp)
}

func (a *A2AServer) cancelTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !a.mgr.Cancel(id) {
		writeErr(w, http.StatusNotFound, "task not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"id": id, "status": session.StatusCancelled})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v) //nolint:errcheck
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}
