package tests

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/a405394/claude-code-mcp-go/internal/server"
	"github.com/a405394/claude-code-mcp-go/internal/session"
)

func newTestA2AServer() (*httptest.Server, *session.Manager) {
	mgr := session.NewManager(10)
	a2a := server.NewA2AServer(mgr)
	return httptest.NewServer(a2a), mgr
}

func TestA2AAgentCard(t *testing.T) {
	ts, _ := newTestA2AServer()
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/.well-known/agent.json")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected 200, got %d", resp.StatusCode)
	}

	var card map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&card); err != nil {
		t.Fatal(err)
	}
	if card["name"] != "claude-code-mcp-go" {
		t.Errorf("unexpected name: %v", card["name"])
	}
	if _, ok := card["skills"]; !ok {
		t.Error("missing skills field")
	}
}

func TestA2ASendTaskMissingPrompt(t *testing.T) {
	ts, _ := newTestA2AServer()
	defer ts.Close()

	body := bytes.NewBufferString(`{}`)
	resp, err := http.Post(ts.URL+"/tasks/send", "application/json", body)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("expected 400, got %d", resp.StatusCode)
	}
}

func TestA2ASendTaskCreatesSession(t *testing.T) {
	ts, mgr := newTestA2AServer()
	defer ts.Close()

	body, _ := json.Marshal(map[string]any{
		"prompt": "echo hello",
		"cwd":    "/tmp",
	})
	resp, err := http.Post(ts.URL+"/tasks/send", "application/json", bytes.NewBuffer(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusAccepted {
		t.Errorf("expected 202, got %d", resp.StatusCode)
	}

	var task map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&task); err != nil {
		t.Fatal(err)
	}
	id, ok := task["id"].(string)
	if !ok || id == "" {
		t.Error("missing or empty task id")
	}

	// Verify session exists in manager
	_, exists := mgr.Get(id)
	if !exists {
		t.Error("session not found in manager after task creation")
	}
}

func TestA2AGetTaskNotFound(t *testing.T) {
	ts, _ := newTestA2AServer()
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/tasks/nonexistent-id")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("expected 404, got %d", resp.StatusCode)
	}
}

func TestA2AGetTaskStatus(t *testing.T) {
	ts, mgr := newTestA2AServer()
	defer ts.Close()

	// Create a session manually
	_, cancel := func() (struct{}, func()) { return struct{}{}, func() {} }()
	sess, _ := mgr.Create("/tmp", "", cancel)

	resp, err := http.Get(ts.URL + "/tasks/" + sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected 200, got %d", resp.StatusCode)
	}

	var task map[string]any
	json.NewDecoder(resp.Body).Decode(&task)
	if task["id"] != sess.ID {
		t.Errorf("expected id %s, got %v", sess.ID, task["id"])
	}
	if task["status"] != session.StatusRunning {
		t.Errorf("expected running, got %v", task["status"])
	}
}

func TestA2ACancelTask(t *testing.T) {
	ts, mgr := newTestA2AServer()
	defer ts.Close()

	_, cancel := func() (struct{}, func()) { return struct{}{}, func() {} }()
	sess, _ := mgr.Create("/tmp", "", cancel)

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/tasks/"+sess.ID+"/cancel", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected 200, got %d", resp.StatusCode)
	}
	if sess.GetStatus() != session.StatusCancelled {
		t.Errorf("expected cancelled, got %s", sess.GetStatus())
	}
}

func TestA2ACancelTaskNotFound(t *testing.T) {
	ts, _ := newTestA2AServer()
	defer ts.Close()

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/tasks/bad-id/cancel", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("expected 404, got %d", resp.StatusCode)
	}
}
