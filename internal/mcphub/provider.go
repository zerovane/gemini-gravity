package mcphub

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"reflect"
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

// DownstreamClient abstracts local stdio and remote Streamable HTTP / SSE MCP transports.
type DownstreamClient interface {
	ListTools(ctx context.Context) ([]DownstreamTool, error)
	CallTool(ctx context.Context, toolName string, args map[string]any) (*protocol.ToolResult, error)
	Alive() bool
	Close() error
}

// tailBuffer retains the last max bytes written to a child process stderr for fast crash diagnostics.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func newTailBuffer(max int) *tailBuffer {
	return &tailBuffer{max: max}
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	t.mu.Lock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = append([]byte(nil), t.buf[len(t.buf)-t.max:]...)
	}
	t.mu.Unlock()
	return len(p), nil
}

func (t *tailBuffer) String() string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	raw := string(t.buf)
	t.mu.Unlock()
	return policy.SanitizeText(strings.TrimSpace(raw))
}

type stdioClient struct {
	name     string
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	stdout   io.ReadCloser
	stderr   *tailBuffer
	waitDone chan struct{}

	writeMu sync.Mutex
	pendMu  sync.Mutex
	pending map[int64]chan jsonRPCResp
	seq     atomic.Int64
	closed  atomic.Bool
}

func (c *stdioClient) formatErr(base error) error {
	if base == nil {
		return nil
	}
	if tail := c.stderr.String(); tail != "" {
		return fmt.Errorf("%w\n[stderr]: %s", base, tail)
	}
	return base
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

func resolveCommandAndEnv(rawCmd string, extraEnv map[string]string) (string, []string, error) {
	return config.ResolveExecutable(rawCmd, extraEnv)
}

func startStdioClient(name string, cfg config.MCPServerConfig) (*stdioClient, error) {
	if strings.TrimSpace(cfg.Command) == "" {
		return nil, fmt.Errorf("server %q has empty command", name)
	}
	resolvedCmd, env, err := resolveCommandAndEnv(cfg.Command, cfg.Env)
	if err != nil {
		return nil, fmt.Errorf("server %q: %w", name, err)
	}
	cmd := exec.Command(resolvedCmd, cfg.Args...)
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
	stderrBuf := newTailBuffer(4096)
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		return nil, err
	}

	c := &stdioClient{
		name:     name,
		cmd:      cmd,
		stdin:    stdin,
		stdout:   stdout,
		stderr:   stderrBuf,
		waitDone: make(chan struct{}),
		pending:  make(map[int64]chan jsonRPCResp),
	}
	go c.readLoop()
	go func() {
		_ = cmd.Wait()
		c.closed.Store(true)
		close(c.waitDone)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	_, err = c.request(ctx, "initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "gemini-gravity-hub", "version": protocol.Version},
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
		return nil, c.formatErr(fmt.Errorf("downstream mcp %q is closed", c.name))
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
		return nil, c.formatErr(err)
	}

	select {
	case resp, ok := <-ch:
		if !ok {
			return nil, c.formatErr(fmt.Errorf("downstream mcp %q disconnected", c.name))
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
	return listPaginatedTools(ctx, c.request)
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

func (c *stdioClient) Alive() bool {
	return !c.closed.Load()
}

func (c *stdioClient) Close() error {
	c.closed.Store(true)
	_ = c.stdin.Close()
	if c.cmd != nil && c.cmd.Process != nil {
		_ = syscall.Kill(-c.cmd.Process.Pid, syscall.SIGTERM)
		if c.waitDone != nil {
			select {
			case <-c.waitDone:
			case <-time.After(1500 * time.Millisecond):
				_ = syscall.Kill(-c.cmd.Process.Pid, syscall.SIGKILL)
				<-c.waitDone
			}
		}
	}
	return nil
}

type managedServer struct {
	name     string
	kind     string
	cfg      config.MCPServerConfig
	client   DownstreamClient
	lastUsed time.Time
}

// Provider manages downstream local stdio and remote HTTP/SSE MCP servers with lazy connect, schema cache, and idle TTL eviction.
type Provider struct {
	guard         *policy.Guard
	cacheFile     string
	mcpConfigFile string

	mu          sync.Mutex
	lastModTime time.Time
	configs     map[string]config.MCPServerConfig
	active      map[string]*managedServer
	cache       map[string][]DownstreamTool
	spawnLocks  sync.Map // map[string]*sync.Mutex
	stopCh      chan struct{}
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

// SetConfigFile enables automatic mtime-based hot reload of mcp.json (including symlink targets).
func (p *Provider) SetConfigFile(path string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.mcpConfigFile = path
	if info, err := os.Stat(path); err == nil {
		p.lastModTime = info.ModTime()
	}
}

func (p *Provider) maybeAutoReload() {
	p.mu.Lock()
	cfgPath := p.mcpConfigFile
	lastMod := p.lastModTime
	p.mu.Unlock()
	if cfgPath == "" {
		return
	}
	info, err := os.Stat(cfgPath)
	if err != nil || info.ModTime().Equal(lastMod) {
		return
	}
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		return
	}
	var parsed config.MCPConfig
	if err := json.Unmarshal(data, &parsed); err != nil {
		return
	}
	if parsed.MCPServers == nil {
		parsed.MCPServers = map[string]config.MCPServerConfig{}
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if info.ModTime().Equal(p.lastModTime) {
		return
	}
	p.lastModTime = info.ModTime()
	cacheDirty := false
	var toClose []DownstreamClient
	for name, oldCfg := range p.configs {
		newCfg, exists := parsed.MCPServers[name]
		if !exists || newCfg.Disabled || !reflect.DeepEqual(oldCfg, newCfg) {
			if ms, running := p.active[name]; running {
				toClose = append(toClose, ms.client)
				delete(p.active, name)
			}
			if !exists {
				p.spawnLocks.Delete(name)
			}
			if !exists || !reflect.DeepEqual(oldCfg, newCfg) {
				delete(p.cache, name)
				cacheDirty = true
			}
		}
	}
	p.configs = parsed.MCPServers
	if cacheDirty {
		p.saveCacheLocked()
	}
	// Close evicted clients outside p.mu so 1.5s SIGTERM/DELETE teardowns never stall concurrent hub requests.
	p.mu.Unlock()
	for _, cl := range toClose {
		_ = cl.Close()
	}
	p.mu.Lock()
}

func (p *Provider) Reload(mcpCfg *config.MCPConfig) {
	p.mu.Lock()
	toClose := make([]DownstreamClient, 0, len(p.active))
	for name, ms := range p.active {
		toClose = append(toClose, ms.client)
		delete(p.active, name)
	}
	nextCfgs := map[string]config.MCPServerConfig{}
	if mcpCfg != nil && mcpCfg.MCPServers != nil {
		nextCfgs = mcpCfg.MCPServers
	}
	p.spawnLocks.Range(func(key, _ any) bool {
		if name, ok := key.(string); ok {
			if _, exists := nextCfgs[name]; !exists {
				p.spawnLocks.Delete(name)
			}
		}
		return true
	})
	p.configs = nextCfgs
	if p.mcpConfigFile != "" {
		if info, err := os.Stat(p.mcpConfigFile); err == nil {
			p.lastModTime = info.ModTime()
		}
	}
	p.cache = map[string][]DownstreamTool{}
	p.saveCacheLocked()
	p.mu.Unlock()

	for _, cl := range toClose {
		_ = cl.Close()
	}
}

func (p *Provider) ShutdownAll() {
	select {
	case <-p.stopCh:
	default:
		close(p.stopCh)
	}
	p.mu.Lock()
	toClose := make([]DownstreamClient, 0, len(p.active))
	for name, ms := range p.active {
		toClose = append(toClose, ms.client)
		delete(p.active, name)
	}
	p.mu.Unlock()

	for _, cl := range toClose {
		_ = cl.Close()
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
			Description: "List configured downstream local and remote HTTP/SSE MCP servers and their cached tools (<1ms, no cold start). Uses tokenized BM25 ranking over tool names, descriptions, and inputSchema parameters when query is set, and auto-inlines inputSchema when <=5 tools match.",
			Lane:        protocol.LaneFast,
			Annotations: protocol.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"server":         map[string]any{"type": "string", "description": "Optional server name to inspect all tools of one server"},
					"query":          map[string]any{"type": "string", "description": "Optional keyword to search tool names and descriptions across all servers"},
					"detail":         map[string]any{"type": "boolean", "description": "List full descriptions for all tools even when >40 tools are cached"},
					"include_schema": map[string]any{"type": "boolean", "description": "Inline compact inputSchema JSON for matched tools (auto-enabled when query/server matches <=5 tools)"},
					"refresh":        map[string]any{"type": "boolean", "description": "Probe server(s) live to refresh cached tools"},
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
			Description: "Invoke a downstream local or remote MCP tool by server.tool with JSON arguments (lazy-connects server and auto-evicts when idle).",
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
	p.maybeAutoReload()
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
	query := strings.TrimSpace(strVal(args, "query"))
	qLower := strings.ToLower(query)
	detail, _ := args["detail"].(bool)
	includeSchema, _ := args["include_schema"].(bool)
	refresh, _ := args["refresh"].(bool)

	p.mu.Lock()
	names := make([]string, 0, len(p.configs))
	cfgsSnap := make(map[string]config.MCPServerConfig, len(p.configs))
	for name, cfg := range p.configs {
		if cfg.Disabled {
			continue
		}
		if filterServer != "" && name != filterServer {
			continue
		}
		names = append(names, name)
		cfgsSnap[name] = cfg
	}
	sort.Strings(names)
	p.mu.Unlock()

	if len(names) == 0 {
		return protocol.TextResult("No downstream MCP servers configured in ~/.gemini-gravity/mcp.json.", map[string]any{"servers": 0}), nil
	}

	type srvResult struct {
		name  string
		state string
		tools []DownstreamTool
		err   error
	}

	results := make([]srvResult, len(names))
	var wg sync.WaitGroup
	for idx, name := range names {
		wg.Add(1)
		go func(i int, srvName string) {
			defer wg.Done()
			srvCtx := ctx
			var cancel context.CancelFunc
			if refresh {
				srvCtx, cancel = context.WithTimeout(ctx, 15*time.Second)
				defer cancel()
			}
			tools, stateLabel, err := p.getToolsWithState(srvCtx, srvName, refresh)
			results[i] = srvResult{name: srvName, state: stateLabel, tools: tools, err: err}
		}(idx, name)
	}
	wg.Wait()

	if qLower != "" {
		var allCandidates []ScoredServerTool
		srvIndex := make(map[string]int, len(results))
		for i, r := range results {
			srvIndex[r.name] = i
			if r.err != nil {
				continue
			}
			for _, t := range r.tools {
				allCandidates = append(allCandidates, ScoredServerTool{Server: r.name, Tool: t})
			}
			results[i].tools = nil
		}
		ranked := rankToolsBM25(allCandidates, query, 15)
		srvBestScore := make(map[string]float64, len(results))
		for _, item := range ranked {
			idx := srvIndex[item.Server]
			results[idx].tools = append(results[idx].tools, item.Tool)
			if item.Score > srvBestScore[item.Server] {
				srvBestScore[item.Server] = item.Score
			}
		}
		sort.SliceStable(results, func(i, j int) bool {
			si, sj := srvBestScore[results[i].name], srvBestScore[results[j].name]
			if si != sj {
				return si > sj
			}
			return results[i].name < results[j].name
		})
	}

	totalTools := 0
	for _, r := range results {
		totalTools += len(r.tools)
	}
	compactMode := filterServer == "" && qLower == "" && !detail && totalTools > 40
	inlineSchemas := !compactMode && totalTools > 0 && ((includeSchema && totalTools <= 15) || ((qLower != "" || filterServer != "") && totalTools <= 5))

	var sb strings.Builder
	shown := 0
	for _, r := range results {
		if r.err != nil {
			if qLower == "" || strings.Contains(strings.ToLower(r.name), qLower) {
				sb.WriteString(fmt.Sprintf("- %s [%s] error: %v\n", r.name, r.state, r.err))
				shown++
			}
			continue
		}
		if qLower != "" && len(r.tools) == 0 {
			continue
		}
		shown++
		if compactMode {
			const previewCap = 5
			limit := len(r.tools)
			if limit > previewCap {
				limit = previewCap
			}
			samples := make([]string, 0, limit)
			for i := 0; i < limit; i++ {
				samples = append(samples, r.tools[i].Name)
			}
			if len(r.tools) == 0 {
				sb.WriteString(fmt.Sprintf("- %s [%s] (0 cached tools — pass refresh=true to probe)\n", r.name, r.state))
			} else if len(r.tools) > previewCap {
				sb.WriteString(fmt.Sprintf("- %s [%s] (%d tools): %s (+%d more)\n",
					r.name, r.state, len(r.tools), strings.Join(samples, ", "), len(r.tools)-previewCap))
			} else {
				sb.WriteString(fmt.Sprintf("- %s [%s] (%d tools): %s\n",
					r.name, r.state, len(r.tools), strings.Join(samples, ", ")))
			}
			continue
		}
		sb.WriteString(fmt.Sprintf("- %s [%s] (%d tools):\n", r.name, r.state, len(r.tools)))
		for _, t := range r.tools {
			desc := strings.ReplaceAll(strings.TrimSpace(t.Description), "\n", " ")
			if len(desc) > 100 {
				desc = desc[:100] + "..."
			}
			sb.WriteString(fmt.Sprintf("  - %s.%s: %s\n", r.name, t.Name, desc))
			if inlineSchemas && len(t.InputSchema) > 0 {
				if sch := formatCompactSchema(t.InputSchema, 560); sch != "" {
					sb.WriteString(fmt.Sprintf("    inputSchema: %s\n", sch))
				}
			}
		}
	}

	if qLower != "" && shown == 0 {
		return protocol.TextResult(fmt.Sprintf("No downstream MCP tools matched query %q.", query), map[string]any{"servers": 0, "tools": 0}), nil
	}
	if compactMode {
		sb.WriteString(fmt.Sprintf("\nTotal: %d servers, %d cached tools. Pass server=\"<name>\" or query=\"<keyword>\" to inspect specific tools.\n", len(names), totalTools))
	}
	meta := map[string]any{"servers": len(names), "tools": totalTools, "compact": compactMode}
	if inlineSchemas {
		meta["schemas_inlined"] = true
		if qLower != "" {
			meta["steps_saved"] = 1
		}
	}
	return protocol.TextResult(sb.String(), meta), nil
}

func strVal(args map[string]any, key string) string {
	if v, ok := args[key].(string); ok {
		return v
	}
	return ""
}

func (p *Provider) handleSchema(ctx context.Context, args map[string]any) (*protocol.ToolResult, error) {
	target, _ := args["target"].(string)
	serverName, toolName, err := splitTarget(target)
	if err != nil {
		return protocol.ErrorResult(err.Error()), nil
	}
	p.mu.Lock()
	preCfg, hasPreCfg := p.configs[serverName]
	p.mu.Unlock()
	if hasPreCfg && !preCfg.Disabled && !toolAllowed(toolName, preCfg) {
		return protocol.ErrorResult(fmt.Sprintf("tool %q is excluded by mcp.json policy for %q", toolName, serverName)), nil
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

func formatCompactSchema(schema map[string]any, maxChars int) string {
	if len(schema) == 0 {
		return ""
	}
	compact := make(map[string]any, 3)
	if req, ok := schema["required"]; ok {
		compact["required"] = req
	}
	if props, ok := schema["properties"].(map[string]any); ok {
		slimProps := make(map[string]any, len(props))
		for k, v := range props {
			if pm, ok := v.(map[string]any); ok {
				entry := make(map[string]any, 3)
				if t, hasT := pm["type"]; hasT {
					entry["type"] = t
				}
				if en, hasE := pm["enum"]; hasE {
					entry["enum"] = en
				}
				if d, okD := pm["description"].(string); okD && d != "" {
					d = strings.ReplaceAll(strings.TrimSpace(d), "\n", " ")
					if len(d) > 72 {
						d = d[:72] + "..."
					}
					entry["description"] = d
				}
				slimProps[k] = entry
			} else {
				slimProps[k] = v
			}
		}
		compact["properties"] = slimProps
	} else {
		compact = schema
	}
	b, err := json.Marshal(compact)
	if err != nil {
		return ""
	}
	s := string(b)
	if maxChars > 0 && len(s) > maxChars {
		s = s[:maxChars] + "..."
	}
	return s
}

func (p *Provider) cachedToolSchemaHint(serverName, toolName string) string {
	p.mu.Lock()
	cached := p.cache[serverName]
	p.mu.Unlock()
	for _, t := range cached {
		if t.Name == toolName && len(t.InputSchema) > 0 {
			if sch := formatCompactSchema(t.InputSchema, 800); sch != "" {
				return fmt.Sprintf("\n[cached inputSchema for %s.%s]: %s", serverName, toolName, sch)
			}
		}
	}
	return ""
}

func (p *Provider) handleCall(ctx context.Context, args map[string]any) (*protocol.ToolResult, error) {
	target, _ := args["target"].(string)
	serverName, toolName, err := splitTarget(target)
	if err != nil {
		return protocol.ErrorResult(err.Error()), nil
	}
	callArgs, err := parseFlexibleArgsObject(args)
	if err != nil {
		return protocol.ErrorResult(err.Error() + p.cachedToolSchemaHint(serverName, toolName)), nil
	}

	p.mu.Lock()
	preCfg, hasPreCfg := p.configs[serverName]
	p.mu.Unlock()
	if hasPreCfg && !preCfg.Disabled && !toolAllowed(toolName, preCfg) {
		return protocol.ErrorResult(fmt.Sprintf("tool %q is excluded by mcp.json policy for %q", toolName, serverName)), nil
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
		return protocol.ErrorResult(fmt.Sprintf("downstream call %s failed: %v%s", target, err, p.cachedToolSchemaHint(serverName, toolName))), nil
	}
	if res != nil && res.IsError && len(res.Content) > 0 && res.Content[0].Type == "text" {
		if hint := p.cachedToolSchemaHint(serverName, toolName); hint != "" && !strings.Contains(res.Content[0].Text, "[cached inputSchema") {
			res.Content[0].Text += hint
		}
	}
	return res, nil
}

func formatServerState(cfg config.MCPServerConfig, activeKind string, running bool) string {
	kind := activeKind
	if kind == "" && cfg.IsRemoteHTTP() {
		if strings.EqualFold(strings.TrimSpace(cfg.Type), "sse") {
			kind = "remote-sse"
		} else {
			kind = "remote-http"
		}
	}
	if kind == "remote-http" || kind == "remote-sse" {
		if running {
			return kind + ", connected"
		}
		return kind + ", idle"
	}
	if running {
		return "running"
	}
	return "idle"
}

func (p *Provider) getTools(ctx context.Context, serverName string, refresh bool) ([]DownstreamTool, bool, error) {
	tools, state, err := p.getToolsWithState(ctx, serverName, refresh)
	running := state == "running" || strings.HasSuffix(state, "connected")
	return tools, running, err
}

func (p *Provider) getToolsWithState(ctx context.Context, serverName string, refresh bool) ([]DownstreamTool, string, error) {
	p.mu.Lock()
	cfg, ok := p.configs[serverName]
	ms, running := p.active[serverName]
	activeKind := ""
	if ms != nil {
		activeKind = ms.kind
	}
	cached, hasCache := p.cache[serverName]
	p.mu.Unlock()
	if !ok {
		return nil, "idle", fmt.Errorf("unknown downstream MCP server: %s", serverName)
	}
	stateLabel := formatServerState(cfg, activeKind, running)
	if hasCache && !refresh {
		return filterTools(cached, cfg), stateLabel, nil
	}
	if !refresh {
		return nil, stateLabel, nil
	}
	client, _, err := p.ensureClient(serverName)
	if err != nil {
		return nil, stateLabel, err
	}
	p.mu.Lock()
	if msNow := p.active[serverName]; msNow != nil {
		activeKind = msNow.kind
	}
	p.mu.Unlock()
	liveState := formatServerState(cfg, activeKind, true)

	tools, err := client.ListTools(ctx)
	if err != nil {
		return nil, liveState, err
	}
	p.mu.Lock()
	p.cache[serverName] = tools
	p.saveCacheLocked()
	p.mu.Unlock()
	return filterTools(tools, cfg), liveState, nil
}

func (p *Provider) lockForServer(serverName string) *sync.Mutex {
	val, _ := p.spawnLocks.LoadOrStore(serverName, &sync.Mutex{})
	return val.(*sync.Mutex)
}

func (p *Provider) ensureClient(serverName string) (DownstreamClient, config.MCPServerConfig, error) {
	spawnMu := p.lockForServer(serverName)
	spawnMu.Lock()
	defer spawnMu.Unlock()

	p.mu.Lock()
	cfg, ok := p.configs[serverName]
	if !ok || cfg.Disabled {
		p.mu.Unlock()
		return nil, config.MCPServerConfig{}, fmt.Errorf("server %q is not configured or disabled", serverName)
	}
	if ms, exists := p.active[serverName]; exists {
		if ms.client.Alive() {
			ms.lastUsed = time.Now()
			p.mu.Unlock()
			return ms.client, cfg, nil
		}
		dead := ms.client
		delete(p.active, serverName)
		p.mu.Unlock()
		_ = dead.Close()
		p.mu.Lock()
	}
	p.mu.Unlock()

	var (
		c    DownstreamClient
		kind string
		err  error
	)
	if cfg.IsRemoteHTTP() {
		c, kind, err = startRemoteClient(serverName, cfg)
	} else {
		c, err = startStdioClient(serverName, cfg)
		kind = "stdio"
	}
	if err != nil {
		return nil, cfg, err
	}

	p.mu.Lock()
	p.active[serverName] = &managedServer{
		name:     serverName,
		kind:     kind,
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
			var toClose []DownstreamClient
			p.mu.Lock()
			for name, ms := range p.active {
				ttl := defaultTTL
				if ms.cfg.IdleTimeoutSec > 0 {
					ttl = time.Duration(ms.cfg.IdleTimeoutSec) * time.Second
				}
				if now.Sub(ms.lastUsed) > ttl {
					toClose = append(toClose, ms.client)
					delete(p.active, name)
				}
			}
			p.mu.Unlock()
			for _, cl := range toClose {
				_ = cl.Close()
			}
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

func parseFlexibleArgsObject(args map[string]any) (map[string]any, error) {
	raw, has := args["args_json"]
	if !has {
		raw, has = args["args"]
	}
	if !has || raw == nil {
		return map[string]any{}, nil
	}
	switch v := raw.(type) {
	case string:
		if strings.TrimSpace(v) == "" {
			return map[string]any{}, nil
		}
		out := map[string]any{}
		if err := json.Unmarshal([]byte(v), &out); err != nil {
			return nil, fmt.Errorf("invalid args_json: %v", err)
		}
		return out, nil
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, val := range v {
			out[k] = val
		}
		return out, nil
	default:
		return nil, fmt.Errorf("invalid args_json: expected JSON object string or object")
	}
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
