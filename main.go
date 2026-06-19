package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"github.com/a405394/claude-code-mcp-go/internal/server"
	"github.com/a405394/claude-code-mcp-go/internal/session"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

func main() {
	mode := flag.String("mode", "stdio", "Transport mode: stdio or http")
	addr := flag.String("addr", ":8080", "HTTP listen address (for -mode=http)")
	maxSessions := flag.Int("max-sessions", session.DefaultMaxSessions, "Max concurrent sessions")
	flag.Parse()

	mgr := session.NewManager(*maxSessions)
	h := server.NewHandler(mgr)

	switch *mode {
	case "stdio":
		runStdio(h)
	case "http":
		runHTTP(h, mgr, *addr)
	default:
		log.Fatalf("unknown mode: %s (use stdio or http)", *mode)
	}
}

func runStdio(h *server.Handler) {
	s := mcpserver.NewMCPServer(
		"claude-code-mcp-go",
		"1.0.0",
		mcpserver.WithToolCapabilities(true),
		mcpserver.WithInstructions("Claude Code MCP server. Use claude_code to start sessions, claude_code_check to poll results, and claude_code_delegate for A2A sub-agent calls."),
	)
	server.RegisterTools(s, h)

	log.SetOutput(os.Stderr)
	if err := mcpserver.ServeStdio(s); err != nil && err.Error() != "EOF" {
		log.Fatalf("stdio server: %v", err)
	}
}

func runHTTP(h *server.Handler, mgr *session.Manager, addr string) {
	mux := http.NewServeMux()

	// A2A endpoints (Google A2A protocol)
	a2a := server.NewA2AServer(mgr)
	mux.Handle("/", a2a)

	// ACP endpoints (BeeAI/IBM Agent Communication Protocol)
	acp := server.NewACPServer(mgr)
	mux.Handle("/acp/", acp)

	// MCP over SSE (optional extension)
	mcpSrv := mcpserver.NewMCPServer(
		"claude-code-mcp-go",
		"1.0.0",
		mcpserver.WithToolCapabilities(true),
	)
	server.RegisterTools(mcpSrv, h)
	sseSrv := mcpserver.NewSSEServer(mcpSrv, mcpserver.WithBaseURL("http://"+addr))
	mux.Handle("/mcp/", sseSrv)

	httpSrv := &http.Server{Addr: addr, Handler: mux}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	go func() {
		log.Printf("HTTP server listening on %s", addr)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("http: %v", err)
		}
	}()

	<-ctx.Done()
	log.Println("shutting down")
	httpSrv.Shutdown(context.Background()) //nolint:errcheck
}
