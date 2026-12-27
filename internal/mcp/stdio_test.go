package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"gemini-gravity/internal/protocol"
)

type stubBackend struct{}

func (stubBackend) ListTools(_ context.Context) ([]protocol.ToolSpec, error) {
	return []protocol.ToolSpec{{Name: "fs_tree", Description: "List tree"}}, nil
}

func (stubBackend) CallTool(_ context.Context, name string, args map[string]any) (*protocol.ToolResult, error) {
	return protocol.TextResult("called:"+name, args), nil
}

func TestStdioServerLifecycleAndErrors(t *testing.T) {
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"fs_tree","arguments":{"path":"."}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"unknown/method"}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	srv := NewStdioServer(stubBackend{}, strings.NewReader(input), &out)
	if err := srv.Serve(context.Background()); err != nil {
		t.Fatalf("Serve returned error: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 5 {
		t.Fatalf("expected 5 JSON-RPC responses (notification skipped), got %d:\n%s", len(lines), out.String())
	}

	byID := make(map[int]map[string]any, 5)
	for _, l := range lines {
		var msg map[string]any
		if err := json.Unmarshal([]byte(l), &msg); err != nil {
			t.Fatalf("invalid JSON response %q: %v", l, err)
		}
		if idFloat, ok := msg["id"].(float64); ok {
			byID[int(idFloat)] = msg
		}
	}
	if len(byID) != 5 || byID[5]["error"] == nil {
		t.Fatalf("expected responses for IDs 1..5 with error on ID 5, got: %+v", byID)
	}
}
