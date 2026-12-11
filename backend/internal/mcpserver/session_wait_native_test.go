package mcpserver

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/chatdriver/anthropicnative"
)

func TestNativeSessionWaitUsesSessionScopedMCP(t *testing.T) {
	fastWait(t, time.Millisecond)
	daemon := startFakeDaemon(t, map[string]func() (int, string){"GET /api/v1/sessions/ao-2": fixed(200, `{"session":{"id":"ao-2","provisionState":"ready","status":"needs_input","activity":{"state":"waiting_input"}}}`)})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	in, send := io.Pipe()
	receive, out := io.Pipe()
	served := make(chan error, 1)
	go func() { served <- Serve(ctx, in, out, NewDaemonClient(), "test"); _ = out.Close() }()
	defer func() {
		_ = send.Close()
		_ = receive.Close()
		if err := <-served; err != nil {
			t.Error(err)
		}
	}()
	client, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, &mcp.IOTransport{Reader: receive, Writer: send}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	tool, err := anthropicnative.SessionWaitTool(ctx, client)
	if err != nil {
		t.Fatal(err)
	}
	text, err := tool.Execute(ctx, anthropicnative.ToolCall{Name: tool.Name, ID: "job", Input: json.RawMessage(`{"sessionIds":["ao-2"]}`)})
	if err != nil || !strings.Contains(text, "needs_input") {
		t.Fatalf("MCP wait: %q %v", text, err)
	}
	if _, err = tool.Execute(ctx, anthropicnative.ToolCall{Name: tool.Name, ID: "self", Input: json.RawMessage(`{"sessionIds":["ao-1"]}`)}); err == nil {
		t.Fatal("native tool bypassed self-wait refusal")
	}
	for _, call := range daemon.seen() {
		if call.caller != "ao-1" || call.bearer != "" {
			t.Errorf("unscoped daemon call: %+v", call)
		}
	}
}
