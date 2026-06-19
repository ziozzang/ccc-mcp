// Package session manages Claude Code agent session lifecycle.
package session

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	StatusRunning           = "running"
	StatusIdle              = "idle"
	StatusWaitingPermission = "waiting_permission"
	StatusError             = "error"
	StatusCancelled         = "cancelled"

	DefaultSessionTTL        = 30 * time.Minute
	DefaultRunningSessionMax = 4 * time.Hour
	DefaultEventBufferSoft   = 1000
	DefaultEventBufferHard   = 2000
	DefaultMaxSessions       = 128
)

type Event struct {
	ID        int       `json:"id"`
	Type      string    `json:"type"`
	Data      any       `json:"data"`
	Timestamp time.Time `json:"timestamp"`
}

type PermissionRequest struct {
	RequestID  string    `json:"requestId"`
	ToolName   string    `json:"toolName"`
	Input      any       `json:"input"`
	Summary    string    `json:"summary"`
	CreatedAt  time.Time `json:"createdAt"`
	ExpiresAt  time.Time `json:"expiresAt"`
	TimeoutMs  int64     `json:"timeoutMs"`
	responseCh chan PermissionResponse
	cancelOnce sync.Once
}

type PermissionResponse struct {
	Decision    string `json:"decision"`
	DenyMessage string `json:"denyMessage,omitempty"`
}

type Session struct {
	ID             string    `json:"sessionId"`
	Status         string    `json:"status"`
	CreatedAt      time.Time `json:"createdAt"`
	LastActiveAt   time.Time `json:"lastActiveAt"`
	CWD            string    `json:"cwd,omitempty"`
	Model          string    `json:"model,omitempty"`
	TotalTurns     int       `json:"totalTurns"`
	TotalCostUSD   float64   `json:"totalCostUsd"`
	LastError      string    `json:"lastError,omitempty"`
	ResumeToken    string    `json:"resumeToken,omitempty"`

	mu                 sync.RWMutex
	events             []Event
	eventSeq           int
	pendingPermissions map[string]*PermissionRequest
	cancel             context.CancelFunc
	result             any
}

func (s *Session) AddEvent(typ string, data any) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.eventSeq
	s.events = append(s.events, Event{
		ID:        id,
		Type:      typ,
		Data:      data,
		Timestamp: time.Now(),
	})
	s.eventSeq++
	s.LastActiveAt = time.Now()
	// Trim to hard limit, keeping pinned events (permission, error types)
	if len(s.events) > DefaultEventBufferHard {
		s.trimEvents()
	}
	return id
}

func (s *Session) trimEvents() {
	keep := make([]Event, 0, DefaultEventBufferSoft)
	// pin permission_request and error events
	for _, e := range s.events {
		if e.Type == "permission_request" || e.Type == "error" {
			keep = append(keep, e)
		}
	}
	// fill remaining slots from tail (most recent)
	remaining := DefaultEventBufferSoft - len(keep)
	if remaining > 0 && len(s.events) > remaining {
		keep = append(keep, s.events[len(s.events)-remaining:]...)
	}
	s.events = keep
}

func (s *Session) GetEvents(cursor, max int) ([]Event, int) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if cursor >= len(s.events) {
		return nil, len(s.events)
	}
	end := len(s.events)
	if max > 0 && cursor+max < end {
		end = cursor + max
	}
	out := make([]Event, end-cursor)
	copy(out, s.events[cursor:end])
	return out, end
}

func (s *Session) SetStatus(status string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Status = status
	s.LastActiveAt = time.Now()
}

func (s *Session) GetStatus() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.Status
}

func (s *Session) SetResult(result any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.result = result
}

func (s *Session) GetResult() any {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.result
}

func (s *Session) AddPermissionRequest(toolName string, input any, summary string, timeoutMs int64) *PermissionRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	pr := &PermissionRequest{
		RequestID:  uuid.New().String(),
		ToolName:   toolName,
		Input:      input,
		Summary:    summary,
		CreatedAt:  time.Now(),
		ExpiresAt:  time.Now().Add(time.Duration(timeoutMs) * time.Millisecond),
		TimeoutMs:  timeoutMs,
		responseCh: make(chan PermissionResponse, 1),
	}
	s.pendingPermissions[pr.RequestID] = pr
	return pr
}

func (s *Session) RespondPermission(requestID, decision, denyMsg string) bool {
	s.mu.Lock()
	pr, ok := s.pendingPermissions[requestID]
	if ok {
		delete(s.pendingPermissions, requestID)
	}
	s.mu.Unlock()
	if !ok {
		return false
	}
	pr.cancelOnce.Do(func() {
		pr.responseCh <- PermissionResponse{Decision: decision, DenyMessage: denyMsg}
	})
	return true
}

func (s *Session) GetPendingPermissions() []*PermissionRequest {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*PermissionRequest, 0, len(s.pendingPermissions))
	for _, pr := range s.pendingPermissions {
		out = append(out, pr)
	}
	return out
}

// ResponseCh exposes the response channel for waiting on a decision.
func (pr *PermissionRequest) ResponseCh() <-chan PermissionResponse {
	return pr.responseCh
}

func (s *Session) CancelAllPermissions(reason string) {
	s.mu.Lock()
	prs := make([]*PermissionRequest, 0, len(s.pendingPermissions))
	for _, pr := range s.pendingPermissions {
		prs = append(prs, pr)
	}
	s.pendingPermissions = make(map[string]*PermissionRequest)
	s.mu.Unlock()
	for _, pr := range prs {
		pr.cancelOnce.Do(func() {
			pr.responseCh <- PermissionResponse{Decision: "deny", DenyMessage: reason}
		})
	}
}

// Manager holds all active sessions.
type Manager struct {
	mu          sync.RWMutex
	sessions    map[string]*Session
	maxSessions int
}

func NewManager(maxSessions int) *Manager {
	if maxSessions <= 0 {
		maxSessions = DefaultMaxSessions
	}
	m := &Manager{
		sessions:    make(map[string]*Session),
		maxSessions: maxSessions,
	}
	go m.cleanupLoop()
	return m
}

func (m *Manager) cleanupLoop() {
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		m.cleanup()
	}
}

func (m *Manager) cleanup() {
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, s := range m.sessions {
		s.mu.RLock()
		status := s.Status
		lastActive := s.LastActiveAt
		createdAt := s.CreatedAt
		s.mu.RUnlock()
		switch status {
		case StatusIdle, StatusError, StatusCancelled:
			if now.Sub(lastActive) > DefaultSessionTTL {
				delete(m.sessions, id)
			}
		case StatusRunning, StatusWaitingPermission:
			if now.Sub(createdAt) > DefaultRunningSessionMax {
				if s.cancel != nil {
					s.cancel()
				}
				s.SetStatus(StatusCancelled)
				delete(m.sessions, id)
			}
		}
	}
}

func (m *Manager) Create(cwd, model string, cancel context.CancelFunc) (*Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.maxSessions > 0 && len(m.sessions) >= m.maxSessions {
		return nil, ErrResourceExhausted
	}
	s := &Session{
		ID:                 uuid.New().String(),
		Status:             StatusRunning,
		CreatedAt:          time.Now(),
		LastActiveAt:       time.Now(),
		CWD:                cwd,
		Model:              model,
		pendingPermissions: make(map[string]*PermissionRequest),
		cancel:             cancel,
		ResumeToken:        uuid.New().String(),
	}
	m.sessions[s.ID] = s
	return s, nil
}

func (m *Manager) Get(id string) (*Session, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.sessions[id]
	return s, ok
}

func (m *Manager) List() []*Session {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		out = append(out, s)
	}
	return out
}

func (m *Manager) Cancel(id string) bool {
	m.mu.Lock()
	s, ok := m.sessions[id]
	m.mu.Unlock()
	if !ok {
		return false
	}
	s.CancelAllPermissions("session cancelled")
	if s.cancel != nil {
		s.cancel()
	}
	s.SetStatus(StatusCancelled)
	return true
}
