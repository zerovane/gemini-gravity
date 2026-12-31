package bridge

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"gemini-gravity/internal/config"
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
	fsProv    *fs.Provider
	ptyProv   *pty.Provider
	hubProv   *mcphub.Provider
	tracker   *StepTracker
	startedAt time.Time

	uiMu      sync.RWMutex
	uiURL     string
	uiTokenFn func(rotate bool) (string, error)

	cfgMu      sync.Mutex
	cfgModTime time.Time

	mu        sync.RWMutex
	specs     []protocol.ToolSpec
	providers map[string]protocol.ToolProvider
	lanes     map[string]protocol.Lane

	fastSem  chan struct{}
	slowSem  chan struct{}
	doomLoop doomLoopGuard
	spiller  *policy.SpillManager
}

func NewRouter(paths config.Paths, cfg *config.Config, mcpCfg *config.MCPConfig) *Router {
	guard := policy.NewGuard(cfg, paths.AuditLogFile)
	guard.AddReadOnlyRoot(paths.SpillsDir)
	spiller := policy.NewSpillManager(paths.SpillsDir, 32, 32*1024*1024)
	fsProv := fs.NewProvider(guard, paths.SnapshotsDir)
	ptyProv := pty.NewProvider(guard, paths.PTYLogsDir)
	hubProv := mcphub.NewProvider(guard, mcpCfg, paths.MCPCacheFile)
	hubProv.SetConfigFile(paths.MCPConfigFile)
	tracker := NewStepTracker(paths.CheckpointFile)
	tracker.SetAgentsMDFile(paths.AgentsMDFile)
	fsProv.SetCheckpointStore(tracker)

	r := &Router{
		paths:     paths,
		guard:     guard,
		fsProv:    fsProv,
		ptyProv:   ptyProv,
		hubProv:   hubProv,
		tracker:   tracker,
		startedAt: time.Now().UTC(),
		providers: make(map[string]protocol.ToolProvider),
		lanes:     make(map[string]protocol.Lane),
		fastSem:   make(chan struct{}, 16),
		slowSem:   make(chan struct{}, 8),
		spiller:   spiller,
	}
	if info, err := os.Stat(paths.ConfigFile); err == nil {
		r.cfgModTime = info.ModTime()
	}
	r.RegisterProvider(fsProv)
	r.RegisterProvider(ptyProv)
	r.RegisterProvider(hubProv)
	r.registerLegacyAliases(fsProv, ptyProv)
	return r
}

func (r *Router) registerLegacyAliases(fsProv protocol.ToolProvider, ptyProv protocol.ToolProvider) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for alias, canonical := range legacyToolAliases {
		if p, ok := r.providers[canonical]; ok {
			r.providers[alias] = p
			r.lanes[alias] = r.lanes[canonical]
		}
	}
	// Preserve legacy term_input (Fast) and term_wait (Slow) dispatch for backwards compatibility
	r.providers["term_input"] = ptyProv
	r.lanes["term_input"] = protocol.LaneFast
	r.providers["term_wait"] = ptyProv
	r.lanes["term_wait"] = protocol.LaneSlow
}

func (r *Router) maybeAutoReloadConfig() {
	if r.paths.ConfigFile == "" {
		return
	}
	info, err := os.Stat(r.paths.ConfigFile)
	if err != nil {
		return
	}
	r.cfgMu.Lock()
	unchanged := info.ModTime().Equal(r.cfgModTime)
	r.cfgMu.Unlock()
	if unchanged {
		return
	}
	cfg, err := config.ReadConfigReadOnly(r.paths)
	if err != nil {
		return
	}
	r.cfgMu.Lock()
	if !info.ModTime().Equal(r.cfgModTime) {
		r.cfgModTime = info.ModTime()
		r.guard.UpdateConfig(cfg)
		r.doomLoop.Reset()
	}
	r.cfgMu.Unlock()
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

func (r *Router) SetUIEndpoint(url string) {
	r.uiMu.Lock()
	r.uiURL = url
	r.uiMu.Unlock()
}

func (r *Router) SetUIAccess(url string, tokenFn func(rotate bool) (string, error)) {
	r.uiMu.Lock()
	r.uiURL = url
	r.uiTokenFn = tokenFn
	r.uiMu.Unlock()
}

func (r *Router) OpenResidentUI(params map[string]any) (map[string]any, error) {
	r.uiMu.RLock()
	uiURL := r.uiURL
	tokFn := r.uiTokenFn
	r.uiMu.RUnlock()
	if uiURL == "" || tokFn == nil {
		return nil, fmt.Errorf("resident UI is not active in daemon")
	}
	rotate, _ := params["rotate"].(bool)
	openBrowser, _ := params["open"].(bool)
	tok, err := tokFn(rotate)
	if err != nil {
		return nil, err
	}
	consoleURL := fmt.Sprintf("%s/?token=%s", uiURL, tok)
	if openBrowser {
		_ = exec.Command("/usr/bin/open", consoleURL).Start()
	}
	return map[string]any{
		"ui_url":      uiURL,
		"console_url": consoleURL,
		"token":       tok,
	}, nil
}

func (r *Router) ListMCPServers() (map[string]any, error) {
	mc, err := config.LoadOrInitMCPConfig(r.paths)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(mc.MCPServers))
	for k := range mc.MCPServers {
		names = append(names, k)
	}
	sort.Strings(names)
	items := make([]map[string]any, 0, len(names))
	for _, name := range names {
		sc := mc.MCPServers[name]
		kind := "stdio"
		target := strings.TrimSpace(sc.Command + " " + strings.Join(sc.Args, " "))
		if sc.IsRemoteHTTP() {
			if strings.EqualFold(strings.TrimSpace(sc.Type), "sse") {
				kind = "remote-sse"
			} else {
				kind = "remote-http"
			}
			target = sc.EffectiveURL()
		}
		items = append(items, map[string]any{
			"name":     name,
			"kind":     kind,
			"target":   policy.SanitizeText(target),
			"disabled": sc.Disabled,
		})
	}
	return map[string]any{"servers": items}, nil
}

// MutateMCPServer safely updates mcpServers in-place while resolving symlinks (e.g. ~/.claude.json)
// and preserving 100% of sibling non-mcpServers keys and existing secrets.
func (r *Router) MutateMCPServer(params map[string]any) (map[string]any, error) {
	action, _ := params["action"].(string)
	name, _ := params["name"].(string)
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("server name is required")
	}

	targetFile := r.paths.MCPConfigFile
	if realTarget, err := filepath.EvalSymlinks(targetFile); err == nil && realTarget != "" {
		targetFile = realTarget
	}

	rootDoc := map[string]any{}
	if raw, err := os.ReadFile(targetFile); err == nil && len(strings.TrimSpace(string(raw))) > 0 {
		if err := json.Unmarshal(raw, &rootDoc); err != nil {
			return nil, fmt.Errorf("parse %s failed: %w", targetFile, err)
		}
	}
	serversMap, _ := rootDoc["mcpServers"].(map[string]any)
	if serversMap == nil {
		serversMap = map[string]any{}
	}

	switch action {
	case "toggle":
		entry, ok := serversMap[name].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("unknown MCP server %q", name)
		}
		disabled, _ := params["disabled"].(bool)
		if disabled {
			entry["disabled"] = true
		} else {
			delete(entry, "disabled")
		}
		serversMap[name] = entry
	case "delete":
		delete(serversMap, name)
	case "upsert":
		entry, _ := serversMap[name].(map[string]any)
		if entry == nil {
			entry = map[string]any{}
		}
		kind, _ := params["kind"].(string)
		if kind == "http" || kind == "sse" {
			urlStr, _ := params["url"].(string)
			urlStr = strings.TrimSpace(urlStr)
			if urlStr == "" {
				return nil, fmt.Errorf("url is required for remote %s MCP server", kind)
			}
			entry["type"] = kind
			entry["url"] = urlStr
			delete(entry, "command")
			delete(entry, "args")
		} else {
			cmdStr, _ := params["command"].(string)
			cmdStr = strings.TrimSpace(cmdStr)
			if cmdStr == "" {
				return nil, fmt.Errorf("command is required for stdio MCP server")
			}
			entry["command"] = cmdStr
			if rawArgs, ok := params["args"].([]any); ok {
				cleanArgs := make([]string, 0, len(rawArgs))
				for _, a := range rawArgs {
					if as, ok := a.(string); ok && strings.TrimSpace(as) != "" {
						cleanArgs = append(cleanArgs, strings.TrimSpace(as))
					}
				}
				entry["args"] = cleanArgs
			}
			delete(entry, "url")
			delete(entry, "serverUrl")
			delete(entry, "type")
		}
		serversMap[name] = entry
	default:
		return nil, fmt.Errorf("unsupported mcp action %q", action)
	}
	rootDoc["mcpServers"] = serversMap

	perm := os.FileMode(0o600)
	if fi, stErr := os.Stat(targetFile); stErr == nil {
		perm = fi.Mode().Perm()
	}
	if err := os.MkdirAll(filepath.Dir(targetFile), 0o700); err != nil {
		return nil, err
	}
	outBytes, err := json.MarshalIndent(rootDoc, "", "  ")
	if err != nil {
		return nil, err
	}
	tmp := targetFile + ".ggrav.tmp"
	if err := os.WriteFile(tmp, append(outBytes, '\n'), perm); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, targetFile); err != nil {
		_ = os.Remove(tmp)
		return nil, err
	}
	_ = r.Reload()
	return r.ListMCPServers()
}

func (r *Router) UIEndpoint() string {
	r.uiMu.RLock()
	defer r.uiMu.RUnlock()
	return r.uiURL
}

func (r *Router) Tracker() *StepTracker {
	return r.tracker
}

func (r *Router) ListTools() []protocol.ToolSpec {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]protocol.ToolSpec, len(r.specs))
	copy(out, r.specs)
	return out
}

func (r *Router) CallTool(parentCtx context.Context, name string, args map[string]any) *protocol.ToolResult {
	return r.CallToolWithTimeout(parentCtx, name, args, 0)
}

func (r *Router) CallToolWithTimeout(parentCtx context.Context, name string, args map[string]any, overrideTimeout time.Duration) *protocol.ToolResult {
	start := time.Now()
	r.maybeAutoReloadConfig()

	r.mu.RLock()
	prov, ok := r.providers[name]
	lane := r.lanes[name]
	r.mu.RUnlock()
	if !ok {
		return protocol.ErrorResult(fmt.Sprintf("unknown tool: %s", name))
	}

	cfg := r.guard.Config()
	canonicalName := canonicalToolName(name)
	hasVerifyCmd := false
	if vc, ok := args["verify_cmd"].(string); ok && strings.TrimSpace(vc) != "" {
		hasVerifyCmd = true
	}
	if (canonicalName == "hub_list" && args["refresh"] == true) || canonicalName == "hub_schema" || (canonicalName == "apply_patch" && hasVerifyCmd) {
		lane = protocol.LaneSlow
	}
	isInternalUI := IsInternalUIContext(parentCtx)
	turnNum, stepNum := 0, 0
	if !isInternalUI {
		turnNum, stepNum = r.tracker.BeginStep(cfg.TurnGapSec)
		if blockedMsg, blocked := r.doomLoop.CheckBeforeCall(turnNum, canonicalName, args); blocked {
			_, _, _ = r.tracker.FinishStep(turnNum, stepNum, cfg.StepWarnThreshold, 0)
			r.guard.Audit(name, args, "doom_loop_blocked", 0, blockedMsg)
			return protocol.ErrorResult(blockedMsg)
		}
	}
	sem := r.slowSem
	timeout := time.Duration(cfg.SlowTimeoutMS) * time.Millisecond
	if lane == protocol.LaneFast {
		sem = r.fastSem
		timeout = time.Duration(cfg.FastTimeoutMS) * time.Millisecond
	}
	if overrideTimeout > timeout {
		if overrideTimeout > 5*time.Minute {
			overrideTimeout = 5 * time.Minute
		}
		timeout = overrideTimeout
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
		if !isInternalUI {
			r.doomLoop.RecordOutcome(turnNum, canonicalName, args, true, err.Error())
			_, _, _ = r.tracker.FinishStep(turnNum, stepNum, cfg.StepWarnThreshold, 0)
			r.guard.Audit(name, args, "error", latency, err.Error())
		}
		return protocol.ErrorResult(err.Error())
	}
	if res == nil {
		res = protocol.TextResult("", nil)
	}

	// Enforce response payload budget across all tools (spilling full UTF-8 text to 0600 scratch file).
	truncatedAny := false
	lastSpillPath := ""
	lastSpillLines := 0
	for i := range res.Content {
		if res.Content[i].Type == "text" {
			if !isInternalUI && r.spiller != nil {
				trimmed, trunc, spPath, spLines := r.spiller.TruncateAndSpill(canonicalName, res.Content[i].Text, cfg.MaxPayloadBytes)
				res.Content[i].Text = trimmed
				if trunc {
					truncatedAny = true
					if spPath != "" {
						lastSpillPath = spPath
						lastSpillLines = spLines
					}
				}
			} else {
				trimmed, trunc := policy.TruncatePayload(res.Content[i].Text, cfg.MaxPayloadBytes)
				res.Content[i].Text = trimmed
				if trunc {
					truncatedAny = true
				}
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
		if lastSpillPath != "" {
			res.Meta["spill_path"] = lastSpillPath
			res.Meta["spill_lines"] = lastSpillLines
		}
	}

	status := "ok"
	errMsg := ""
	if res.IsError {
		status = "tool_error"
		if len(res.Content) > 0 {
			errMsg = res.Content[0].Text
		}
	}
	stepsSaved := 0
	if res.Meta != nil {
		switch v := res.Meta["steps_saved"].(type) {
		case int:
			stepsSaved = v
		case float64:
			stepsSaved = int(v)
		}
	}
	if !isInternalUI {
		_, isClearCP := args["clear_checkpoint"].(bool)
		prependCP, appendWarn, warned := r.tracker.FinishStep(turnNum, stepNum, cfg.StepWarnThreshold, stepsSaved)
		if isClearCP {
			prependCP = ""
		}
		if len(res.Content) > 0 && res.Content[0].Type == "text" {
			globalRules := ""
			if !res.IsError {
				globalRules = r.tracker.ConsumeGlobalRules()
			}
			if prependCP != "" {
				res.Content[0].Text = prependCP + res.Content[0].Text
				res.Meta["checkpoint_injected"] = true
			}
			if globalRules != "" {
				res.Content[0].Text = globalRules + res.Content[0].Text
				res.Meta["global_rules_injected"] = true
			}
			if appendWarn != "" {
				res.Content[0].Text += appendWarn
			}
		}
		res.Meta["turn_number"] = turnNum
		res.Meta["turn_step"] = stepNum
		if warned {
			res.Meta["step_warning"] = true
		}
		r.doomLoop.RecordOutcome(turnNum, canonicalName, args, res.IsError, errMsg)
		r.guard.AuditWithSteps(name, args, status, latency, errMsg, stepsSaved)
	}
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
	r.cfgMu.Lock()
	if info, statErr := os.Stat(r.paths.ConfigFile); statErr == nil {
		r.cfgModTime = info.ModTime()
	}
	r.cfgMu.Unlock()
	r.guard.UpdateConfig(cfg)
	r.doomLoop.Reset()
	r.hubProv.Reload(mcpCfg)
	return nil
}

func (r *Router) Status() map[string]any {
	r.maybeAutoReloadConfig()
	cfg := r.guard.Config()
	st := map[string]any{
		"status":              "running",
		"version":             protocol.Version,
		"pid":                 os.Getpid(),
		"uptime_sec":          int64(time.Since(r.startedAt).Seconds()),
		"socket":              r.paths.SocketPath,
		"fallback_dir":        r.paths.FallbackDir,
		"tools_count":         len(r.ListTools()),
		"active_pty_sessions": r.ptyProv.ActiveSessionCount(),
		"mcp_hub":             r.hubProv.StatusSummary(),
		"allowed_roots":       cfg.AllowedRoots,
		"step_budget":         r.tracker.SnapshotStats(cfg.StepWarnThreshold),
	}
	if uiURL := r.UIEndpoint(); uiURL != "" {
		st["ui_url"] = uiURL
	}
	return st
}

func (r *Router) ReadAuditLogs(params map[string]any) (map[string]any, error) {
	auditPath := r.paths.AuditLogFile
	fi, err := os.Stat(auditPath)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]any{"entries": []map[string]any{}, "next_offset": int64(0)}, nil
		}
		return nil, err
	}
	fileSize := fi.Size()

	if rawOff, hasOff := params["offset"]; hasOff && rawOff != nil {
		var off int64
		switch v := rawOff.(type) {
		case float64:
			off = int64(v)
		case int64:
			off = v
		case int:
			off = int64(v)
		}
		if off > fileSize || off < 0 {
			off = 0
		}
		if off == fileSize {
			return map[string]any{"entries": []map[string]any{}, "next_offset": fileSize}, nil
		}
		f, err := os.Open(auditPath)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		if _, err := f.Seek(off, io.SeekStart); err != nil {
			return nil, err
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 2*1024*1024)
		entries := make([]map[string]any, 0, 16)
		for sc.Scan() {
			ln := strings.TrimSpace(sc.Text())
			if ln == "" || ln[0] != '{' {
				continue
			}
			var obj map[string]any
			if json.Unmarshal([]byte(ln), &obj) == nil {
				entries = append(entries, obj)
			}
		}
		nextOff := fileSize
		if pos, pErr := f.Seek(0, io.SeekCurrent); pErr == nil {
			nextOff = pos
		}
		return map[string]any{"entries": entries, "next_offset": nextOff}, nil
	}

	limit := 50
	if rawLim, ok := params["limit"].(float64); ok && int(rawLim) > 0 && int(rawLim) <= 1000 {
		limit = int(rawLim)
	}
	f, err := os.Open(auditPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if fileSize > 512*1024 {
		_, _ = f.Seek(fileSize-512*1024, io.SeekStart)
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 2*1024*1024)
	var all []map[string]any
	for sc.Scan() {
		ln := strings.TrimSpace(sc.Text())
		if ln == "" || ln[0] != '{' {
			continue
		}
		var obj map[string]any
		if json.Unmarshal([]byte(ln), &obj) == nil {
			all = append(all, obj)
		}
	}
	if len(all) > limit {
		all = all[len(all)-limit:]
	}
	if all == nil {
		all = []map[string]any{}
	}
	return map[string]any{"entries": all, "next_offset": fileSize}, nil
}

func (r *Router) SetAllowedRoots(params map[string]any) (map[string]any, error) {
	rawList, _ := params["allowed_roots"].([]any)
	cleaned := make([]string, 0, len(rawList))
	seen := make(map[string]bool)
	for _, item := range rawList {
		s, _ := item.(string)
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		cleaned = append(cleaned, s)
	}
	if len(cleaned) == 0 {
		return nil, fmt.Errorf("at least one allowed_root is required")
	}
	cfg, err := config.LoadOrInitConfig(r.paths)
	if err != nil {
		return nil, err
	}
	cfg.AllowedRoots = cleaned
	rawCfg, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(r.paths.ConfigFile), 0o700); err != nil {
		return nil, err
	}
	tmp := r.paths.ConfigFile + ".tmp"
	if err := os.WriteFile(tmp, append(rawCfg, '\n'), 0o600); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, r.paths.ConfigFile); err != nil {
		return nil, err
	}
	_ = r.Reload()
	return map[string]any{"allowed_roots": cleaned}, nil
}

func (r *Router) AllowRoots(params map[string]any) (map[string]any, error) {
	rawList, _ := params["dirs"].([]any)
	dirs := make([]string, 0, len(rawList))
	for _, item := range rawList {
		if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
			dirs = append(dirs, strings.TrimSpace(s))
		}
	}
	if len(dirs) == 0 {
		return nil, fmt.Errorf("at least one directory is required")
	}
	roots, added, err := config.MergeAllowedRoots(r.paths, dirs)
	if err != nil {
		return nil, err
	}
	_ = r.Reload()
	shortRoots := make([]string, 0, len(roots))
	for _, rt := range roots {
		shortRoots = append(shortRoots, config.TildePath(rt))
	}
	return map[string]any{
		"allowed_roots":       roots,
		"short_allowed_roots": shortRoots,
		"added":               added,
	}, nil
}

func (r *Router) InspectSetup() map[string]any {
	env := config.InspectSetupEnvironment(r.paths, r.guard.Config().AllowedRoots)
	return map[string]any{"setup": env}
}

func (r *Router) ImportExternalMCP(ctx context.Context, params map[string]any) (map[string]any, error) {
	source, _ := params["source"].(string)
	mode, _ := params["mode"].(string)
	if mode == "" {
		mode = "merge"
	}
	count, summary, err := config.ImportExternalMCP(r.paths, source, mode)
	if err != nil {
		return nil, err
	}
	_ = r.Reload()
	go func() {
		bgCtx, cancel := context.WithTimeout(WithInternalUIContext(context.Background()), 15*time.Second)
		defer cancel()
		_ = r.CallTool(bgCtx, "hub_list", map[string]any{"refresh": true})
	}()
	return map[string]any{
		"imported": count,
		"summary":  summary,
		"setup":    config.InspectSetupEnvironment(r.paths, r.guard.Config().AllowedRoots),
	}, nil
}

func (r *Router) PerformSetupAction(params map[string]any) (map[string]any, error) {
	act, _ := params["action"].(string)
	binPath, skillPath := config.ResolvePreferredBinaryAndSkill(r.paths)
	switch act {
	case "reveal_skill":
		if err := exec.Command("/usr/bin/open", "-R", skillPath).Start(); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "skill_path": config.TildePath(skillPath)}, nil
	case "copy_stdio":
		cmd := exec.Command("/usr/bin/pbcopy")
		cmd.Stdin = strings.NewReader(binPath + " --transport stdio")
		if err := cmd.Run(); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true, "stdio_command": binPath + " --transport stdio"}, nil
	default:
		return nil, fmt.Errorf("unknown setup action %q", act)
	}
}

func (r *Router) Shutdown() {
	r.ptyProv.ShutdownAll()
	r.hubProv.ShutdownAll()
}

// Daemon serves the Router over a 0600 Unix Domain Socket plus an optional /tmp FIFO fallback bridge.
type Daemon struct {
	router      *Router
	sockPath    string
	fallbackDir string
	ln          net.Listener
}

func NewDaemon(router *Router, sockPath string) *Daemon {
	return &Daemon{
		router:   router,
		sockPath: sockPath,
	}
}

func (d *Daemon) SetFallbackDir(dir string) {
	d.fallbackDir = dir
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
	if d.fallbackDir != "" {
		go func() {
			_ = d.ServeFIFO(ctx)
		}()
	}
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

// DispatchRPC handles control and MCP tool RPC methods directly on Router (used by both Daemon and embedded UI).
func (r *Router) DispatchRPC(ctx context.Context, req protocol.RPCRequest) protocol.RPCResponse {
	switch req.Method {
	case "ping":
		return protocol.RPCResponse{ID: req.ID, Result: map[string]any{"pong": true}}
	case "status":
		return protocol.RPCResponse{ID: req.ID, Result: r.Status()}
	case "reload":
		if err := r.Reload(); err != nil {
			return protocol.RPCResponse{ID: req.ID, Error: err.Error()}
		}
		return protocol.RPCResponse{ID: req.ID, Result: map[string]any{"reloaded": true}}
	case "logs":
		res, err := r.ReadAuditLogs(req.Params)
		if err != nil {
			return protocol.RPCResponse{ID: req.ID, Error: err.Error()}
		}
		return protocol.RPCResponse{ID: req.ID, Result: res}
	case "roots/set":
		res, err := r.SetAllowedRoots(req.Params)
		if err != nil {
			return protocol.RPCResponse{ID: req.ID, Error: err.Error()}
		}
		return protocol.RPCResponse{ID: req.ID, Result: res}
	case "roots/allow":
		res, err := r.AllowRoots(req.Params)
		if err != nil {
			return protocol.RPCResponse{ID: req.ID, Error: err.Error()}
		}
		return protocol.RPCResponse{ID: req.ID, Result: res}
	case "snapshots/diff":
		snapID, _ := req.Params["snapshot_id"].(string)
		res, err := r.fsProv.InspectSnapshotDiff(snapID)
		if err != nil {
			return protocol.RPCResponse{ID: req.ID, Error: err.Error()}
		}
		return protocol.RPCResponse{ID: req.ID, Result: res}
	case "setup/inspect":
		return protocol.RPCResponse{ID: req.ID, Result: r.InspectSetup()}
	case "setup/import_mcp":
		res, err := r.ImportExternalMCP(ctx, req.Params)
		if err != nil {
			return protocol.RPCResponse{ID: req.ID, Error: err.Error()}
		}
		return protocol.RPCResponse{ID: req.ID, Result: res}
	case "setup/action":
		res, err := r.PerformSetupAction(req.Params)
		if err != nil {
			return protocol.RPCResponse{ID: req.ID, Error: err.Error()}
		}
		return protocol.RPCResponse{ID: req.ID, Result: res}
	case "ui/open":
		res, err := r.OpenResidentUI(req.Params)
		if err != nil {
			return protocol.RPCResponse{ID: req.ID, Error: err.Error()}
		}
		return protocol.RPCResponse{ID: req.ID, Result: res}
	case "mcp/list":
		res, err := r.ListMCPServers()
		if err != nil {
			return protocol.RPCResponse{ID: req.ID, Error: err.Error()}
		}
		return protocol.RPCResponse{ID: req.ID, Result: res}
	case "mcp/mutate":
		res, err := r.MutateMCPServer(req.Params)
		if err != nil {
			return protocol.RPCResponse{ID: req.ID, Error: err.Error()}
		}
		return protocol.RPCResponse{ID: req.ID, Result: res}
	case "checkpoint/get":
		return protocol.RPCResponse{ID: req.ID, Result: r.tracker.SnapshotStats(r.guard.Config().StepWarnThreshold)}
	case "checkpoint/clear":
		if err := r.tracker.ClearCheckpoint(); err != nil {
			return protocol.RPCResponse{ID: req.ID, Error: err.Error()}
		}
		return protocol.RPCResponse{ID: req.ID, Result: map[string]any{"cleared": true}}
	case "turn/reset":
		r.tracker.ResetTurn()
		return protocol.RPCResponse{ID: req.ID, Result: r.tracker.SnapshotStats(r.guard.Config().StepWarnThreshold)}
	case "tools/list":
		return protocol.RPCResponse{ID: req.ID, Result: r.ListTools()}
	case "tools/call":
		name, _ := req.Params["name"].(string)
		args, _ := req.Params["arguments"].(map[string]any)
		callCtx := ctx
		if internalUI, _ := req.Params["internal_ui"].(bool); internalUI {
			callCtx = WithInternalUIContext(callCtx)
		}
		var override time.Duration
		if tms, ok := req.Params["timeout_ms"].(float64); ok && tms > 0 {
			override = time.Duration(int64(tms)) * time.Millisecond
		}
		res := r.CallToolWithTimeout(callCtx, name, args, override)
		return protocol.RPCResponse{ID: req.ID, Result: res}
	default:
		return protocol.RPCResponse{ID: req.ID, Error: fmt.Sprintf("unknown method: %s", req.Method)}
	}
}

func (d *Daemon) dispatch(ctx context.Context, req protocol.RPCRequest) protocol.RPCResponse {
	return d.router.DispatchRPC(ctx, req)
}
