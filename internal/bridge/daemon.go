package bridge

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"gemini-gravity/internal/config"
	"gemini-gravity/internal/events"
	"gemini-gravity/internal/fs"
	"gemini-gravity/internal/mcphub"
	"gemini-gravity/internal/policy"
	"gemini-gravity/internal/protocol"
	"gemini-gravity/internal/pty"
)

// Router dispatches tools across Fast/Slow lanes with uniform policy, payload cap, and audit middleware.
type Router struct {
	paths     config.Paths
	guard     *policy.Guard
	bus       *events.Bus
	fsProv    *fs.Provider
	ptyProv   *pty.Provider
	hubProv   *mcphub.Provider
	startedAt time.Time

	mu        sync.RWMutex
	specs     []protocol.ToolSpec
	providers map[string]protocol.ToolProvider
	lanes     map[string]protocol.Lane

	fastSem chan struct{}
	slowSem chan struct{}
}

func NewRouter(paths config.Paths, cfg *config.Config, mcpCfg *config.MCPConfig) *Router {
	bus := events.NewBus()
	guard := policy.NewGuard(cfg, paths.AuditLogFile)
	fsProv := fs.NewProvider(guard, paths.SnapshotsDir, bus)
	ptyProv := pty.NewProvider(guard, paths.PTYLogsDir, bus)
	hubProv := mcphub.NewProvider(guard, mcpCfg, paths.MCPCacheFile)
	hubProv.SetConfigFile(paths.MCPConfigFile)

	r := &Router{
		paths:     paths,
		guard:     guard,
		bus:       bus,
		fsProv:    fsProv,
		ptyProv:   ptyProv,
		hubProv:   hubProv,
		startedAt: time.Now().UTC(),
		providers: make(map[string]protocol.ToolProvider),
		lanes:     make(map[string]protocol.Lane),
		fastSem:   make(chan struct{}, 16),
		slowSem:   make(chan struct{}, 8),
	}
	r.RegisterProvider(fsProv)
	r.RegisterProvider(ptyProv)
	r.RegisterProvider(hubProv)
	return r
}

func (r *Router) RegisterProvider(p protocol.ToolProvider) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, spec := range p.ListTools() {
		r.specs = append(r.specs, spec)
		r.providers[spec.Name] = p
		lane := spec.Lane
		if lane == "" {
			lane = protocol.LaneSlow
		}
		r.lanes[spec.Name] = lane
	}
}

func (r *Router) ListTools() []protocol.ToolSpec {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]protocol.ToolSpec, len(r.specs))
	copy(out, r.specs)
	return out
}

func (r *Router) CallTool(parentCtx context.Context, name string, args map[string]any) *protocol.ToolResult {
	start := time.Now()

	r.mu.RLock()
	prov, ok := r.providers[name]
	lane := r.lanes[name]
	r.mu.RUnlock()
	if !ok {
		return protocol.ErrorResult(fmt.Sprintf("unknown tool: %s", name))
	}

	cfg := r.guard.Config()
	if (name == "hub_list" && args["refresh"] == true) || name == "hub_schema" {
		lane = protocol.LaneSlow
	}
	sem := r.slowSem
	timeout := time.Duration(cfg.SlowTimeoutMS) * time.Millisecond
	if lane == protocol.LaneFast {
		sem = r.fastSem
		timeout = time.Duration(cfg.FastTimeoutMS) * time.Millisecond
	}

	ctx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()

	select {
	case sem <- struct{}{}:
		defer func() { <-sem }()
	case <-ctx.Done():
		r.guard.Audit(name, args, "timeout_queue", time.Since(start).Milliseconds(), ctx.Err().Error())
		return protocol.ErrorResult("bridge scheduler busy; timed out waiting for lane slot")
	}

	res, err := prov.Call(ctx, name, args)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		r.guard.Audit(name, args, "error", latency, err.Error())
		return protocol.ErrorResult(err.Error())
	}
	if res == nil {
		res = protocol.TextResult("", nil)
	}

	// Enforce response payload budget across all tools.
	truncatedAny := false
	for i := range res.Content {
		if res.Content[i].Type == "text" {
			trimmed, trunc := policy.TruncatePayload(res.Content[i].Text, cfg.MaxPayloadBytes)
			res.Content[i].Text = trimmed
			if trunc {
				truncatedAny = true
			}
		}
	}
	if res.Meta == nil {
		res.Meta = map[string]any{}
	}
	res.Meta["latency_ms"] = latency
	res.Meta["lane"] = string(lane)
	if truncatedAny {
		res.Meta["truncated"] = true
	}

	status := "ok"
	errMsg := ""
	if res.IsError {
		status = "tool_error"
		if len(res.Content) > 0 {
			errMsg = res.Content[0].Text
		}
	}
	r.guard.Audit(name, args, status, latency, errMsg)
	return res
}

func (r *Router) Reload() error {
	cfg, err := config.LoadOrInitConfig(r.paths)
	if err != nil {
		return err
	}
	mcpCfg, err := config.LoadOrInitMCPConfig(r.paths)
	if err != nil {
		return err
	}
	r.guard.UpdateConfig(cfg)
	r.hubProv.Reload(mcpCfg)
	return nil
}

func (r *Router) Status() map[string]any {
	return map[string]any{
		"status":              "running",
		"pid":                 os.Getpid(),
		"uptime_sec":          int64(time.Since(r.startedAt).Seconds()),
		"socket":              r.paths.SocketPath,
		"tools_count":         len(r.ListTools()),
		"active_pty_sessions": r.ptyProv.ActiveSessionCount(),
		"mcp_hub":             r.hubProv.StatusSummary(),
		"allowed_roots":       r.guard.Config().AllowedRoots,
	}
}

func (r *Router) Shutdown() {
	r.ptyProv.ShutdownAll()
	r.hubProv.ShutdownAll()
}

// Daemon serves the Router over a 0600 Unix Domain Socket with per-connection multiplexing.
type Daemon struct {
	router   *Router
	sockPath string
	ln       net.Listener
}

func NewDaemon(router *Router, sockPath string) *Daemon {
	return &Daemon{
		router:   router,
		sockPath: sockPath,
	}
}

func (d *Daemon) Serve(ctx context.Context) error {
	if err := os.MkdirAll(filepath.Dir(d.sockPath), 0o700); err != nil {
		return err
	}
	_ = os.Remove(d.sockPath)
	ln, err := net.Listen("unix", d.sockPath)
	if err != nil {
		return fmt.Errorf("listen unix %s: %w", d.sockPath, err)
	}
	if err := os.Chmod(d.sockPath, 0o600); err != nil {
		_ = ln.Close()
		return err
	}
	defer os.Remove(d.sockPath)
	return d.ServeListener(ctx, ln)
}

func (d *Daemon) ServeListener(ctx context.Context, ln net.Listener) error {
	d.ln = ln
	go func() {
		<-ctx.Done()
		_ = ln.Close()
		d.router.Shutdown()
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			continue
		}
		go d.handleConn(ctx, conn)
	}
}

func (d *Daemon) ServeConn(ctx context.Context, conn net.Conn) {
	d.handleConn(ctx, conn)
}

func (d *Daemon) handleConn(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	var writeMu sync.Mutex
	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)

	writeResp := func(resp protocol.RPCResponse) {
		b, err := json.Marshal(resp)
		if err != nil {
			return
		}
		writeMu.Lock()
		_, _ = conn.Write(append(b, '\n'))
		writeMu.Unlock()
	}

	var wg sync.WaitGroup
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var req protocol.RPCRequest
		if err := json.Unmarshal(line, &req); err != nil {
			writeResp(protocol.RPCResponse{Error: "invalid request json"})
			continue
		}
		wg.Add(1)
		go func(r protocol.RPCRequest) {
			defer wg.Done()
			resp := d.dispatch(ctx, r)
			writeResp(resp)
		}(req)
	}
	wg.Wait()
}

func (d *Daemon) dispatch(ctx context.Context, req protocol.RPCRequest) protocol.RPCResponse {
	switch req.Method {
	case "ping":
		return protocol.RPCResponse{ID: req.ID, Result: map[string]any{"pong": true}}
	case "status":
		return protocol.RPCResponse{ID: req.ID, Result: d.router.Status()}
	case "reload":
		if err := d.router.Reload(); err != nil {
			return protocol.RPCResponse{ID: req.ID, Error: err.Error()}
		}
		return protocol.RPCResponse{ID: req.ID, Result: map[string]any{"reloaded": true}}
	case "tools/list":
		return protocol.RPCResponse{ID: req.ID, Result: d.router.ListTools()}
	case "tools/call":
		name, _ := req.Params["name"].(string)
		args, _ := req.Params["arguments"].(map[string]any)
		res := d.router.CallTool(ctx, name, args)
		return protocol.RPCResponse{ID: req.ID, Result: res}
	default:
		return protocol.RPCResponse{ID: req.ID, Error: fmt.Sprintf("unknown method: %s", req.Method)}
	}
}
