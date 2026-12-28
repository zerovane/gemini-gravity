package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sync"

	"gemini-gravity/internal/protocol"
)

const (
	ServerName = "gemini-gravity"
)

// ServerVersion returns the active build version of gemini-gravity.
func ServerVersion() string {
	return protocol.Version
}

// Backend abstracts either the multiplexed Unix Socket bridge client or an in-process Router.
type Backend interface {
	ListTools(ctx context.Context) ([]protocol.ToolSpec, error)
	CallTool(ctx context.Context, name string, args map[string]any) (*protocol.ToolResult, error)
}

type rpcIncoming struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcOutgoing struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcErr         `json:"error,omitempty"`
}

type rpcErr struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// StdioServer serves MCP over stdin/stdout with concurrent request dispatch (zero HOL blocking).
type StdioServer struct {
	backend Backend
	in      io.Reader
	out     io.Writer
	writeMu sync.Mutex
}

func NewStdioServer(backend Backend, in io.Reader, out io.Writer) *StdioServer {
	return &StdioServer{
		backend: backend,
		in:      in,
		out:     out,
	}
}

func (s *StdioServer) Serve(ctx context.Context) error {
	scanner := bufio.NewScanner(s.in)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)

	var wg sync.WaitGroup
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var req rpcIncoming
		if err := json.Unmarshal(line, &req); err != nil {
			continue
		}
		// Notifications have no ID; ignore notifications/initialized cleanly.
		if len(req.ID) == 0 || string(req.ID) == "null" {
			continue
		}
		wg.Add(1)
		go func(r rpcIncoming) {
			defer wg.Done()
			s.handleRequest(ctx, r)
		}(req)
	}
	wg.Wait()
	return scanner.Err()
}

func (s *StdioServer) handleRequest(ctx context.Context, req rpcIncoming) {
	if out, ok := evalRPCRequest(ctx, s.backend, req, "2024-11-05"); ok {
		s.write(out)
	}
}

func evalRPCRequest(ctx context.Context, backend Backend, req rpcIncoming, defaultProtoVer string) (rpcOutgoing, bool) {
	if len(req.ID) == 0 || string(req.ID) == "null" {
		return rpcOutgoing{}, false
	}
	switch req.Method {
	case "initialize":
		protoVer := defaultProtoVer
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if err := json.Unmarshal(req.Params, &p); err == nil && p.ProtocolVersion != "" {
			protoVer = p.ProtocolVersion
		}
		return rpcOutgoing{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": protoVer,
				"capabilities": map[string]any{
					"tools": map[string]any{"listChanged": false},
				},
				"serverInfo": map[string]any{
					"name":    ServerName,
					"version": protocol.Version,
				},
			},
		}, true
	case "ping":
		return rpcOutgoing{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}, true
	case "tools/list":
		tools, err := backend.ListTools(ctx)
		if err != nil {
			return rpcOutgoing{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &rpcErr{Code: -32000, Message: err.Error()},
			}, true
		}
		return rpcOutgoing{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{"tools": tools},
		}, true
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return rpcOutgoing{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &rpcErr{Code: -32602, Message: fmt.Sprintf("invalid params: %v", err)},
			}, true
		}
		res, err := backend.CallTool(ctx, p.Name, p.Arguments)
		if err != nil {
			res = protocol.ErrorResult(err.Error())
		}
		return rpcOutgoing{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  res,
		}, true
	default:
		return rpcOutgoing{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcErr{Code: -32601, Message: fmt.Sprintf("method not found: %s", req.Method)},
		}, true
	}
}

func (s *StdioServer) write(msg rpcOutgoing) {
	b, err := json.Marshal(msg)
	if err != nil {
		return
	}
	s.writeMu.Lock()
	_, _ = s.out.Write(append(b, '\n'))
	s.writeMu.Unlock()
}
