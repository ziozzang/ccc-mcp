package tests

import (
	"context"
	"testing"
	"time"

	"github.com/a405394/claude-code-mcp-go/internal/session"
)

func TestSessionCreate(t *testing.T) {
	mgr := session.NewManager(10)
	ctx, cancel := context.WithCancel(context.Background())
	sess, err := mgr.Create("/tmp", "claude-opus-4-8", cancel)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	defer cancel()

	if sess.ID == "" {
		t.Error("empty session ID")
	}
	if sess.GetStatus() != session.StatusRunning {
		t.Errorf("expected running, got %s", sess.GetStatus())
	}
	if sess.CWD != "/tmp" {
		t.Errorf("unexpected cwd: %s", sess.CWD)
	}

	got, ok := mgr.Get(sess.ID)
	if !ok || got.ID != sess.ID {
		t.Error("Get failed after Create")
	}

	ctx.Done()
}

func TestSessionStatusTransition(t *testing.T) {
	mgr := session.NewManager(10)
	_, cancel := context.WithCancel(context.Background())
	sess, _ := mgr.Create("/tmp", "", cancel)
	defer cancel()

	sess.SetStatus(session.StatusIdle)
	if sess.GetStatus() != session.StatusIdle {
		t.Error("expected idle")
	}
	sess.SetStatus(session.StatusError)
	if sess.GetStatus() != session.StatusError {
		t.Error("expected error")
	}
}

func TestSessionEventBuffer(t *testing.T) {
	mgr := session.NewManager(10)
	_, cancel := context.WithCancel(context.Background())
	sess, _ := mgr.Create("/tmp", "", cancel)
	defer cancel()

	for i := 0; i < 5; i++ {
		sess.AddEvent("output", map[string]any{"msg": i})
	}

	events, next := sess.GetEvents(0, 10)
	if len(events) != 5 {
		t.Errorf("expected 5 events, got %d", len(events))
	}
	if next != 5 {
		t.Errorf("expected cursor 5, got %d", next)
	}

	// incremental fetch
	events2, _ := sess.GetEvents(3, 10)
	if len(events2) != 2 {
		t.Errorf("expected 2 events from cursor 3, got %d", len(events2))
	}
}

func TestSessionPermissionLifecycle(t *testing.T) {
	mgr := session.NewManager(10)
	_, cancel := context.WithCancel(context.Background())
	sess, _ := mgr.Create("/tmp", "", cancel)
	defer cancel()

	pr := sess.AddPermissionRequest("Bash", map[string]any{"cmd": "ls"}, "run ls", 5000)
	if pr.RequestID == "" {
		t.Error("empty request ID")
	}
	if pr.ToolName != "Bash" {
		t.Error("wrong tool name")
	}

	pending := sess.GetPendingPermissions()
	if len(pending) != 1 {
		t.Errorf("expected 1 pending, got %d", len(pending))
	}

	ok := sess.RespondPermission(pr.RequestID, "allow", "")
	if !ok {
		t.Error("respond failed")
	}

	// response should be readable
	select {
	case resp := <-pr.ResponseCh():
		if resp.Decision != "allow" {
			t.Errorf("expected allow, got %s", resp.Decision)
		}
	case <-time.After(time.Second):
		t.Error("timeout waiting for permission response")
	}

	// second respond is idempotent
	ok2 := sess.RespondPermission(pr.RequestID, "deny", "")
	if ok2 {
		t.Error("second respond should return false (already removed)")
	}
}

func TestSessionCancel(t *testing.T) {
	mgr := session.NewManager(10)
	_, cancel := context.WithCancel(context.Background())
	sess, _ := mgr.Create("/tmp", "", cancel)
	defer cancel()

	mgr.Cancel(sess.ID)
	if sess.GetStatus() != session.StatusCancelled {
		t.Errorf("expected cancelled, got %s", sess.GetStatus())
	}
}

func TestManagerMaxSessions(t *testing.T) {
	mgr := session.NewManager(2)
	c1, c2, c3 := func() {}, func() {}, func() {}
	_, err1 := mgr.Create("/tmp", "", c1)
	_, err2 := mgr.Create("/tmp", "", c2)
	if err1 != nil || err2 != nil {
		t.Fatal("first two creates should succeed")
	}
	_, err3 := mgr.Create("/tmp", "", c3)
	if err3 == nil {
		t.Error("third create should fail with ResourceExhausted")
	}
}

func TestSessionList(t *testing.T) {
	mgr := session.NewManager(10)
	c := func() {}
	mgr.Create("/a", "", c)
	mgr.Create("/b", "", c)
	list := mgr.List()
	if len(list) != 2 {
		t.Errorf("expected 2 sessions, got %d", len(list))
	}
}
