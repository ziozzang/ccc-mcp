// Package claude wraps the Claude Code CLI as a subprocess.
package claude

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// StreamEvent is a single JSON line from `claude --output-format stream-json`.
type StreamEvent struct {
	Type    string          `json:"type"`
	Subtype string          `json:"subtype,omitempty"`
	Message json.RawMessage `json:"message,omitempty"`
	// For system/init
	SessionID string   `json:"session_id,omitempty"`
	CWD       string   `json:"cwd,omitempty"`
	Tools     []string `json:"tools,omitempty"`
	// For result
	Result      string  `json:"result,omitempty"`
	CostUSD     float64 `json:"cost_usd,omitempty"`
	TotalCost   float64 `json:"total_cost_usd,omitempty"`
	DurationMs  int64   `json:"duration_ms,omitempty"`
	IsError     bool    `json:"is_error,omitempty"`
	// For errors
	Error string `json:"error,omitempty"`
}

// Options controls how claude CLI is invoked.
type Options struct {
	Prompt       string
	CWD          string
	Model        string
	MaxTurns     int
	ResumeID     string // session ID to resume (--resume flag)
	AllowedTools []string
	SystemPrompt string
	Env          map[string]string
	ClaudePath   string
}

// resolveClaude finds the claude executable.
func resolveClaude(override string) (string, error) {
	if override != "" {
		return override, nil
	}
	if p := os.Getenv("CLAUDE_CODE_MCP_DEFAULT_CLAUDE_PATH"); p != "" {
		return p, nil
	}
	if cmd := os.Getenv("CLAUDE_CODE_MCP_DEFAULT_CLAUDE_COMMAND"); cmd != "" {
		return exec.LookPath(cmd)
	}
	if p, err := exec.LookPath("claude"); err == nil {
		return p, nil
	}
	return "", fmt.Errorf("claude executable not found in PATH")
}

// Run launches claude CLI and streams events to the returned channel.
// The channel is closed when the process exits or ctx is cancelled.
func Run(ctx context.Context, opts Options) (<-chan StreamEvent, error) {
	claudePath, err := resolveClaude(opts.ClaudePath)
	if err != nil {
		return nil, err
	}

	args := []string{"--output-format", "stream-json", "--verbose", "--print", opts.Prompt}
	if opts.Model != "" {
		args = append(args, "--model", opts.Model)
	}
	if opts.MaxTurns > 0 {
		args = append(args, "--max-turns", fmt.Sprintf("%d", opts.MaxTurns))
	}
	if opts.ResumeID != "" {
		args = append(args, "--resume", opts.ResumeID)
	}
	if opts.SystemPrompt != "" {
		args = append(args, "--system-prompt", opts.SystemPrompt)
	}
	if len(opts.AllowedTools) > 0 {
		args = append(args, "--allowedTools", strings.Join(opts.AllowedTools, ","))
	}

	cmd := exec.CommandContext(ctx, claudePath, args...)
	if opts.CWD != "" {
		if abs, err := filepath.Abs(opts.CWD); err == nil {
			cmd.Dir = abs
		} else {
			cmd.Dir = opts.CWD
		}
	}

	// Build environment
	cmd.Env = os.Environ()
	for k, v := range opts.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("stdout pipe: %w", err)
	}
	cmd.Stderr = os.Stderr

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start claude: %w", err)
	}

	ch := make(chan StreamEvent, 64)
	go func() {
		defer close(ch)
		defer cmd.Wait() //nolint:errcheck

		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 1024*1024), 1024*1024)
		for scanner.Scan() {
			line := scanner.Bytes()
			if len(line) == 0 {
				continue
			}
			var ev StreamEvent
			if err := json.Unmarshal(line, &ev); err != nil {
				ch <- StreamEvent{Type: "error", Error: fmt.Sprintf("parse error: %v — %s", err, line)}
				continue
			}
			select {
			case ch <- ev:
			case <-ctx.Done():
				return
			}
		}
		if err := scanner.Err(); err != nil && ctx.Err() == nil {
			ch <- StreamEvent{Type: "error", Error: fmt.Sprintf("scanner: %v", err)}
		}
	}()

	return ch, nil
}
