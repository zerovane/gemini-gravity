package mcphub

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"gemini-gravity/internal/config"
	"gemini-gravity/internal/policy"
	"gemini-gravity/internal/protocol"
)

// DownstreamTool describes a cached tool exposed by a downstream MCP server.
type DownstreamTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"inputSchema,omitempty"`
}

// DownstreamClient abstracts downstream MCP transports (Phase 1: stdio; Phase 2: Streamable HTTP/SSE).
type DownstreamClient interface {
	ListTools(ctx context.Context) ([]DownstreamTool, error)
	CallTool(ctx context.Context, toolName string, args map[string]any) (*protocol.ToolResult, error)
	Close() error
}

type stdioClient struct {
	name   string
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser

	writeMu sync.Mutex
	pendMu  sync.Mutex
	pending map[int64]chan jsonRPCResp
	seq     atomic.Int64
	closed  atomic.Bool
}

type jsonRPCResp struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int64           `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func startStdioClient(name string, cfg config.MCPServerConfig) (*stdioClient, error) {
	if strings.TrimSpace(cfg.Command) == "" {
		return nil, fmt.Errorf("server %q has empty command", name)
	}
	cmd := exec.Command(cfg.Command, cfg.Args...)
	env := append(os.Environ(), "PATH=/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin")
	for k, v := range cfg.Env {
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = io.Discard

	if err := cmd.Start(); err != nil {
		return nil, err
	}

	c := &stdioClient{
		name:    name,
		cmd:     cmd,
		stdin:   stdin,
		stdout:  stdout,
		pending: make(map[int64]chan jsonRPCResp),
	}
	go c.readLoop()

	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	_, err = c.request(ctx, "initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "gemini-gravity-hub", "version": "0.1.0"},
	})
	if err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("mcp initialize %q failed: %w", name, err)
	}
	_ = c.notify("notifications/initialized", map[string]any{})
	return c, nil
}

func (c *stdioClient) readLoop() {
	scanner := bufio.NewScanner(c.stdout)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var resp jsonRPCResp
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			continue
		}
		if resp.ID == 0 {
			continue
		}
		c.pendMu.Lock()
		ch, ok := c.pending[resp.ID]
		if ok {
			delete(c.pending, resp.ID)
		}
		c.pendMu.Unlock()
		if ok {
			ch <- resp
		}
	}
	c.closed.Store(true)
	c.pendMu.Lock()
	for id, ch := range c.pending {
		close(ch)
		delete(c.pending, id)
	}
	c.pendMu.Unlock()
}

func (c *stdioClient) request(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if c.closed.Load() {
		return nil, fmt.Errorf("downstream mcp %q is closed", c.name)
	}
	id := c.seq.Add(1)
	ch := make(chan jsonRPCResp, 1)
	c.pendMu.Lock()
	c.pending[id] = ch
	c.pendMu.Unlock()

	payload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	})
	c.writeMu.Lock()
	_, err := c.stdin.Write(append(payload, '\n'))
	c.writeMu.Unlock()
	if err != nil {
		c.pendMu.Lock()
		delete(c.pending, id)
		c.pendMu.Unlock()
		return nil, err
	}

	select {
	case resp, ok := <-ch:
		if !ok {
			return nil, fmt.Errorf("downstream mcp %q disconnected", c.name)
		}
		if resp.Error != nil {
			return nil, fmt.Errorf("mcp error %d: %s", resp.Error.Code, resp.Error.Message)
		}
		return resp.Result, nil
	case <-ctx.Done():
		c.pendMu.Lock()
		delete(c.pending, id)
		c.pendMu.Unlock()
		return nil, ctx.Err()
	}
}

func (c *stdioClient) notify(method string, params any) error {
	payload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	})
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err := c.stdin.Write(append(payload, '\n'))
	return err
}

func (c *stdioClient) ListTools(ctx context.Context) ([]DownstreamTool, error) {
	raw, err := c.request(ctx, "tools/list", map[string]any{})
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Tools []DownstreamTool `json:"tools"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, err
	}
	return parsed.Tools, nil
}

func (c *stdioClient) CallTool(ctx context.Context, toolName string, args map[string]any) (*protocol.ToolResult, error) {
	if args == nil {
		args = map[string]any{}
	}
	raw, err := c.request(ctx, "tools/call", map[string]any{
		"name":      toolName,
		"arguments": args,
	})
	if err != nil {
		return nil, err
	}
	var res protocol.ToolResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return protocol.TextResult(string(raw), nil), nil
	}
	return &res, nil
}

func (c *stdioClient) Close() error {
	c.closed.Store(true)
	_ = c.stdin.Close()
	if c.cmd != nil && c.cmd.Process != nil {
		_ = syscall.Kill(-c.cmd.Process.Pid, syscall.SIGTERM)
		done := make(chan struct{})
		go func() {
			_ = c.cmd.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(1500 * time.Millisecond):
			_ = syscall.Kill(-c.cmd.Process.Pid, syscall.SIGKILL)
		}
	}
	return nil
}

type managedServer struct {
	name     string
	cfg      config.MCPServerConfig
	client   DownstreamClient
	lastUsed time.Time
}

// Provider manages downstream local stdio MCP servers with lazy spawn, schema cache, and idle TTL eviction.
type Provider struct {
	guard     *policy.Guard
	cacheFile string

	mu      sync.Mutex
	configs map[string]config.MCPServerConfig
	active  map[string]*managedServer
	cache   map[string][]DownstreamTool
	stopCh  chan struct{}
}

func NewProvider(guard *policy.Guard, mcpCfg *config.MCPConfig, cacheFile string) *Provider {
	p := &Provider{
		guard:     guard,
		cacheFile: cacheFile,
		configs:   make(map[string]config.MCPServerConfig),
		active:    make(map[string]*managedServer),
		cache:     make(map[string][]DownstreamTool),
		stopCh:    make(chan struct{}),
	}
	if mcpCfg != nil {
		p.configs = mcpCfg.MCPServers
	}
	p.loadCacheFromDisk()
	go p.reapLoop()
	return p
}

func (p *Provider) Name() string { return "mcphub" }

func (p *Provider) Reload(mcpCfg *config.MCPConfig) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for name, ms := range p.active {
		_ = ms.client.Close()
		delete(p.active, name)
	}
	if mcpCfg != nil {
		p.configs = mcpCfg.MCPServers
	} else {
		p.configs = map[string]config.MCPServerConfig{}
	}
	p.cache = map[string][]DownstreamTool{}
	p.saveCacheLocked()
}

func (p *Provider) ShutdownAll() {
	select {
	case <-p.stopCh:
	default:
		close(p.stopCh)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for name, ms := range p.active {
		_ = ms.client.Close()
		delete(p.active, name)
	}
}

func (p *Provider) StatusSummary() map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	return map[string]any{
		"configured_servers": len(p.configs),
		"running_servers":    len(p.active),
	}
}

func (p *Provider) ListTools() []protocol.ToolSpec {
	return []protocol.ToolSpec{
		{
			Name:        "hub_list",
			Description: "List configured downstream local MCP servers and their cached tools (<1ms, no cold start). Set refresh=true to probe a server live.",
			Lane:        protocol.LaneFast,
			Annotations: protocol.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"server":  map[string]any{"type": "string", "description": "Optional server name to filter"},
					"refresh": map[string]any{"type": "boolean", "description": "Probe server live to refresh cached tools"},
				},
			},
		},
		{
			Name:        "hub_schema",
			Description: "Get the full input parameter schema for a specific downstream MCP tool (format: server.tool).",
			Lane:        protocol.LaneFast,
			Annotations: protocol.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"target": map[string]any{"type": "string", "description": "Downstream tool identifier as server.tool"},
				},
				"required": []string{"target"},
			},
		},
		{
			Name:        "hub_call",
			Description: "Invoke a downstream local MCP tool by server.tool with JSON arguments (lazy-spawns server and auto-evicts when idle).",
			Lane:        protocol.LaneSlow,
			Annotations: protocol.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: false},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"target":    map[string]any{"type": "string", "description": "Downstream tool identifier as server.tool"},
					"args_json": map[string]any{"type": "string", "description": "JSON object string of arguments for the downstream tool"},
				},
				"required": []string{"target"},
			},
		},
	}
}

func (p *Provider) Call(ctx context.Context, toolName string, args map[string]any) (*protocol.ToolResult, error) {
	switch toolName {
	case "hub_list":
		return p.handleList(ctx, args)
	case "hub_schema":
		return p.handleSchema(ctx, args)
	case "hub_call":
		return p.handleCall(ctx, args)
	default:
		return nil, fmt.Errorf("unknown mcphub tool: %s", toolName)
	}
}

func (p *Provider) handleList(ctx context.Context, args map[string]any) (*protocol.ToolResult, error) {
	filterServer, _ := args["server"].(string)
	refresh, _ := args["refresh"].(bool)

	p.mu.Lock()
	names := make([]string, 0, len(p.configs))
	for name, cfg := range p.configs {
		if cfg.Disabled {
			continue
		}
		if filterServer != "" && name != filterServer {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	p.mu.Unlock()

	if len(names) == 0 {
		return protocol.TextResult("No downstream MCP servers configured in ~/.gemini-gravity/mcp.json.", map[string]any{"servers": 0}), nil
	}

	var sb strings.Builder
	for _, name := range names {
		tools, running, err := p.getTools(ctx, name, refresh)
		state := "idle"
		if running {
			state = "running"
		}
		if err != nil {
			sb.WriteString(fmt.Sprintf("- %s [%s] error: %v\n", name, state, err))
			continue
		}
		sb.WriteString(fmt.Sprintf("- %s [%s] (%d tools):\n", name, state, len(tools)))
		for _, t := range tools {
			desc := t.Description
			if len(desc) > 100 {
				desc = desc[:100] + "..."
			}
			sb.WriteString(fmt.Sprintf("  - %s.%s: %s\n", name, t.Name, desc))
		}
	}
	return protocol.TextResult(sb.String(), map[string]any{"servers": len(names)}), nil
}

func (p *Provider) handleSchema(ctx context.Context, args map[string]any) (*protocol.ToolResult, error) {
	target, _ := args["target"].(string)
	serverName, toolName, err := splitTarget(target)
	if err != nil {
		return protocol.ErrorResult(err.Error()), nil
	}
	tools, _, err := p.getTools(ctx, serverName, false)
	if err != nil {
		return protocol.ErrorResult(err.Error()), nil
	}
	if len(tools) == 0 {
		tools, _, err = p.getTools(ctx, serverName, true)
		if err != nil {
			return protocol.ErrorResult(err.Error()), nil
		}
	}
	for _, t := range tools {
		if t.Name == toolName {
			b, _ := json.MarshalIndent(t, "", "  ")
			return protocol.TextResult(string(b), map[string]any{"target": target}), nil
		}
	}
	return protocol.ErrorResult(fmt.Sprintf("tool %q not found on server %q", toolName, serverName)), nil
}

func (p *Provider) handleCall(ctx context.Context, args map[string]any) (*protocol.ToolResult, error) {
	target, _ := args["target"].(string)
	serverName, toolName, err := splitTarget(target)
	if err != nil {
		return protocol.ErrorResult(err.Error()), nil
	}
	callArgs := map[string]any{}
	if rawJSON, ok := args["args_json"].(string); ok && strings.TrimSpace(rawJSON) != "" {
		if err := json.Unmarshal([]byte(rawJSON), &callArgs); err != nil {
			return protocol.ErrorResult(fmt.Sprintf("invalid args_json: %v", err)), nil
		}
	}

	client, cfg, err := p.ensureClient(serverName)
	if err != nil {
		return protocol.ErrorResult(err.Error()), nil
	}
	if !toolAllowed(toolName, cfg) {
		return protocol.ErrorResult(fmt.Sprintf("tool %q is excluded by mcp.json policy for %q", toolName, serverName)), nil
	}
	res, err := client.CallTool(ctx, toolName, callArgs)
	if err != nil {
		return protocol.ErrorResult(fmt.Sprintf("downstream call %s failed: %v", target, err)), nil
	}
	return res, nil
}

func (p *Provider) getTools(ctx context.Context, serverName string, refresh bool) ([]DownstreamTool, bool, error) {
	p.mu.Lock()
	cfg, ok := p.configs[serverName]
	_, running := p.active[serverName]
	cached, hasCache := p.cache[serverName]
	p.mu.Unlock()
	if !ok {
		return nil, false, fmt.Errorf("unknown downstream MCP server: %s", serverName)
	}
	if hasCache && !refresh {
		return filterTools(cached, cfg), running, nil
	}
	if !refresh {
		return nil, running, nil
	}
	client, _, err := p.ensureClient(serverName)
	if err != nil {
		return nil, false, err
	}
	tools, err := client.ListTools(ctx)
	if err != nil {
		return nil, true, err
	}
	p.mu.Lock()
	p.cache[serverName] = tools
	p.saveCacheLocked()
	p.mu.Unlock()
	return filterTools(tools, cfg), true, nil
}

func (p *Provider) ensureClient(serverName string) (DownstreamClient, config.MCPServerConfig, error) {
	p.mu.Lock()
	cfg, ok := p.configs[serverName]
	if !ok || cfg.Disabled {
		p.mu.Unlock()
		return nil, config.MCPServerConfig{}, fmt.Errorf("server %q is not configured or disabled", serverName)
	}
	if ms, exists := p.active[serverName]; exists {
		ms.lastUsed = time.Now()
		p.mu.Unlock()
		return ms.client, cfg, nil
	}
	p.mu.Unlock()

	if cfg.URL != "" && cfg.Command == "" {
		return nil, cfg, fmt.Errorf("HTTP/SSE downstream MCP (%s) is scheduled for Phase 2; configure stdio command for now", serverName)
	}
	c, err := startStdioClient(serverName, cfg)
	if err != nil {
		return nil, cfg, err
	}

	p.mu.Lock()
	p.active[serverName] = &managedServer{
		name:     serverName,
		cfg:      cfg,
		client:   c,
		lastUsed: time.Now(),
	}
	p.mu.Unlock()
	return c, cfg, nil
}

func (p *Provider) reapLoop() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-p.stopCh:
			return
		case <-ticker.C:
			defaultTTL := time.Duration(p.guard.Config().DefaultMCPIdleSec) * time.Second
			now := time.Now()
			p.mu.Lock()
			for name, ms := range p.active {
				ttl := defaultTTL
				if ms.cfg.IdleTimeoutSec > 0 {
					ttl = time.Duration(ms.cfg.IdleTimeoutSec) * time.Second
				}
				if now.Sub(ms.lastUsed) > ttl {
					_ = ms.client.Close()
					delete(p.active, name)
				}
			}
			p.mu.Unlock()
		}
	}
}

func (p *Provider) loadCacheFromDisk() {
	if p.cacheFile == "" {
		return
	}
	data, err := os.ReadFile(p.cacheFile)
	if err != nil {
		return
	}
	_ = json.Unmarshal(data, &p.cache)
}

func (p *Provider) saveCacheLocked() {
	if p.cacheFile == "" {
		return
	}
	b, err := json.MarshalIndent(p.cache, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(p.cacheFile, b, 0o600)
}

func splitTarget(target string) (string, string, error) {
	parts := strings.SplitN(strings.TrimSpace(target), ".", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("target must be formatted as server.tool")
	}
	return parts[0], parts[1], nil
}

func filterTools(tools []DownstreamTool, cfg config.MCPServerConfig) []DownstreamTool {
	out := make([]DownstreamTool, 0, len(tools))
	for _, t := range tools {
		if toolAllowed(t.Name, cfg) {
			out = append(out, t)
		}
	}
	return out
}

func toolAllowed(name string, cfg config.MCPServerConfig) bool {
	for _, ex := range cfg.ExcludeTools {
		if ex == name {
			return false
		}
	}
	if len(cfg.IncludeTools) == 0 {
		return true
	}
	for _, in := range cfg.IncludeTools {
		if in == name {
			return true
		}
	}
	return false
}
