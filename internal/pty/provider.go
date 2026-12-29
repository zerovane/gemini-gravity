package pty

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"gemini-gravity/internal/config"
	"gemini-gravity/internal/policy"
	"gemini-gravity/internal/protocol"
)

var ansiRegexp = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(\x07|\x1b\\)|\x1b[@-Z\\-_]`)

// RingBuffer stores the most recent capBytes of PTY output with a monotonic cursor.
type RingBuffer struct {
	mu       sync.Mutex
	buf      []byte
	capBytes int
	total    int64
	notify   chan struct{}
}

func NewRingBuffer(capBytes int) *RingBuffer {
	if capBytes < 64*1024 {
		capBytes = 64 * 1024
	}
	return &RingBuffer{
		capBytes: capBytes,
		notify:   make(chan struct{}),
	}
}

func (r *RingBuffer) Write(p []byte) {
	if len(p) == 0 {
		return
	}
	r.mu.Lock()
	r.total += int64(len(p))
	r.buf = append(r.buf, p...)
	if len(r.buf) > r.capBytes {
		r.buf = append([]byte(nil), r.buf[len(r.buf)-r.capBytes:]...)
	}
	close(r.notify)
	r.notify = make(chan struct{})
	r.mu.Unlock()
}

func (r *RingBuffer) ReadFrom(cursor int64) ([]byte, int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	startOffset := r.total - int64(len(r.buf))
	if cursor < startOffset {
		cursor = startOffset
	}
	if cursor >= r.total {
		return nil, r.total
	}
	idx := int(cursor - startOffset)
	out := make([]byte, len(r.buf)-idx)
	copy(out, r.buf[idx:])
	return out, r.total
}

func (r *RingBuffer) WaitChan() <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.notify
}

type Session struct {
	ID        string
	Command   string
	Cwd       string
	CreatedAt time.Time

	cmd     *exec.Cmd
	master  *os.File
	ring    *RingBuffer
	logF    *os.File
	logPath string

	mu       sync.RWMutex
	running  bool
	exitCode int
	exitedAt time.Time
	doneCh   chan struct{}
}

// Provider implements persistent PTY terminal sessions with sync-to-async promotion.
type Provider struct {
	guard   *policy.Guard
	logsDir string

	mu       sync.RWMutex
	sessions map[string]*Session
	seq      int64
	stopCh   chan struct{}
}

func NewProvider(guard *policy.Guard, logsDir string) *Provider {
	p := &Provider{
		guard:    guard,
		logsDir:  logsDir,
		sessions: make(map[string]*Session),
		stopCh:   make(chan struct{}),
	}
	p.PruneOrphanLogs(24*time.Hour, 64)
	go p.reapLoop()
	return p
}

func (p *Provider) Name() string { return "pty" }

func (p *Provider) ListTools() []protocol.ToolSpec {
	return []protocol.ToolSpec{
		{
			Name:        "exec_command",
			Description: "Run a shell command in a persistent macOS PTY protected by a kernel Seatbelt write-fence (writes locked to allowed_roots + /tmp). Returns immediately when finished within yield_time_ms / sync_wait_sec (default 18s, max 20s); longer commands or background=true promote to an async session_id for write_stdin polling.",
			Lane:        protocol.LaneSlow,
			Annotations: protocol.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: false},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"cmd":           map[string]any{"type": "string", "description": "Shell command to execute (alias: command)"},
					"command":       map[string]any{"type": "string", "description": "Alias for cmd"},
					"workdir":       map[string]any{"type": "string", "description": "Working directory inside allowed_roots (alias: cwd; defaults to primary workspace root)"},
					"cwd":           map[string]any{"type": "string", "description": "Alias for workdir"},
					"yield_time_ms": map[string]any{"type": "integer", "description": "Milliseconds to wait before yielding async session_id (default 18000, max 20000)"},
					"sync_wait_sec": map[string]any{"type": "integer", "description": "Seconds to wait before promoting to async (default 18, max 20)"},
					"background":    map[string]any{"type": "boolean", "description": "Start immediately in background (e.g. dev server)"},
					"raw_output":    map[string]any{"type": "boolean", "description": "Disable smart boilerplate dehydration on exit (default false)"},
				},
			},
		},
		{
			Name:        "write_stdin",
			Description: "Interact with or poll an active PTY session from exec_command: pass chars to send stdin input, pass empty chars (or omit chars) to poll/wait up to 20s for new output, or pass signal ('CTRL_C' or 'STOP') to interrupt or kill the process group.",
			Lane:        protocol.LaneSlow,
			Annotations: protocol.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: false},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"session_id":    map[string]any{"type": "string", "description": "Target PTY session_id from exec_command (omit to list active sessions)"},
					"chars":         map[string]any{"type": "string", "description": "Text to write to stdin (append newline to submit; omit or pass empty string to poll output)"},
					"input":         map[string]any{"type": "string", "description": "Alias for chars"},
					"cursor":        map[string]any{"type": "integer", "description": "Byte cursor from previous exec_command / write_stdin call"},
					"yield_time_ms": map[string]any{"type": "integer", "description": "Max milliseconds to wait for output when polling (default 20000, max 21000)"},
					"wait_seconds":  map[string]any{"type": "integer", "description": "Alias for yield_time_ms in seconds (default 20, max 21)"},
					"signal":        map[string]any{"type": "string", "description": "Optional control signal: CTRL_C or STOP (terminates process group)"},
					"raw_output":    map[string]any{"type": "boolean", "description": "Disable smart boilerplate dehydration on exit (default false)"},
				},
			},
		},
	}
}

func (p *Provider) Call(ctx context.Context, toolName string, args map[string]any) (*protocol.ToolResult, error) {
	switch toolName {
	case "exec_command", "term_run":
		return p.handleRun(ctx, args)
	case "write_stdin":
		return p.handleWriteStdin(ctx, args)
	case "term_wait":
		return p.handleWait(ctx, args)
	case "term_input":
		return p.handleInput(args)
	default:
		return nil, fmt.Errorf("unknown pty tool: %s", toolName)
	}
}

func (p *Provider) ActiveSessionCount() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	count := 0
	for _, s := range p.sessions {
		s.mu.RLock()
		if s.running {
			count++
		}
		s.mu.RUnlock()
	}
	return count
}

func (p *Provider) ShutdownAll() {
	select {
	case <-p.stopCh:
	default:
		close(p.stopCh)
	}
	p.mu.RLock()
	sessions := make([]*Session, 0, len(p.sessions))
	for _, s := range p.sessions {
		sessions = append(sessions, s)
	}
	p.mu.RUnlock()
	for _, s := range sessions {
		stopSession(s)
	}
}

func (p *Provider) reapLoop() {
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-p.stopCh:
			return
		case <-ticker.C:
			p.PruneExitedSessions(30*time.Minute, 32)
			p.PruneOrphanLogs(24*time.Hour, 64)
		}
	}
}

// PruneExitedSessions evicts exited PTY sessions older than maxAge or beyond maxExited count
// and removes their session log files so long-running launchd daemons leak neither RAM nor disk.
func (p *Provider) PruneExitedSessions(maxAge time.Duration, maxExited int) int {
	now := time.Now().UTC()
	p.mu.Lock()
	type exitedItem struct {
		id       string
		exitedAt time.Time
		logPath  string
	}
	var exited []exitedItem
	var logsToRemove []string
	removed := 0
	for id, s := range p.sessions {
		s.mu.RLock()
		running := s.running
		exAt := s.exitedAt
		lp := s.logPath
		s.mu.RUnlock()
		if running {
			continue
		}
		if maxAge >= 0 && !exAt.IsZero() && now.Sub(exAt) >= maxAge {
			delete(p.sessions, id)
			if lp != "" {
				logsToRemove = append(logsToRemove, lp)
			}
			removed++
			continue
		}
		exited = append(exited, exitedItem{id: id, exitedAt: exAt, logPath: lp})
	}
	if maxExited > 0 && len(exited) > maxExited {
		sort.Slice(exited, func(i, j int) bool {
			return exited[i].exitedAt.Before(exited[j].exitedAt)
		})
		excess := len(exited) - maxExited
		for i := 0; i < excess; i++ {
			delete(p.sessions, exited[i].id)
			if exited[i].logPath != "" {
				logsToRemove = append(logsToRemove, exited[i].logPath)
			}
			removed++
		}
	}
	p.mu.Unlock()

	for _, lp := range logsToRemove {
		_ = os.Remove(lp)
	}
	return removed
}

// PruneOrphanLogs removes stale PTY log files from previous daemon runs that are older than maxAge
// or exceed maxFiles while preserving logs of currently tracked sessions.
func (p *Provider) PruneOrphanLogs(maxAge time.Duration, maxFiles int) int {
	if p.logsDir == "" {
		return 0
	}
	entries, err := os.ReadDir(p.logsDir)
	if err != nil {
		return 0
	}

	p.mu.RLock()
	activeFiles := make(map[string]bool, len(p.sessions))
	for _, s := range p.sessions {
		if s.logPath != "" {
			activeFiles[filepath.Base(s.logPath)] = true
		}
	}
	p.mu.RUnlock()

	type logEntry struct {
		path    string
		modTime time.Time
	}
	now := time.Now()
	var orphans []logEntry
	removed := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".log") {
			continue
		}
		if activeFiles[e.Name()] {
			continue
		}
		fullPath := filepath.Join(p.logsDir, e.Name())
		info, infoErr := e.Info()
		if infoErr != nil {
			continue
		}
		if maxAge >= 0 && now.Sub(info.ModTime()) >= maxAge {
			if os.Remove(fullPath) == nil {
				removed++
			}
			continue
		}
		orphans = append(orphans, logEntry{path: fullPath, modTime: info.ModTime()})
	}

	if maxFiles >= 0 && len(orphans)+len(activeFiles) > maxFiles {
		sort.Slice(orphans, func(i, j int) bool {
			return orphans[i].modTime.Before(orphans[j].modTime)
		})
		keepOrphans := maxFiles - len(activeFiles)
		if keepOrphans < 0 {
			keepOrphans = 0
		}
		if len(orphans) > keepOrphans {
			for _, old := range orphans[:len(orphans)-keepOrphans] {
				if os.Remove(old.path) == nil {
					removed++
				}
			}
		}
	}
	return removed
}

func (p *Provider) handleRun(ctx context.Context, args map[string]any) (*protocol.ToolResult, error) {
	command, _ := args["cmd"].(string)
	if strings.TrimSpace(command) == "" {
		command, _ = args["command"].(string)
	}
	cwdRaw, _ := args["workdir"].(string)
	if strings.TrimSpace(cwdRaw) == "" {
		cwdRaw, _ = args["cwd"].(string)
	}
	if strings.TrimSpace(cwdRaw) == "" {
		if roots := p.guard.Config().AllowedRoots; len(roots) > 0 {
			cwdRaw = roots[0]
		}
	}
	if strings.TrimSpace(command) == "" {
		return protocol.ErrorResult("cmd (or command) is required"), nil
	}
	if err := p.guard.CheckCommand(command); err != nil {
		return protocol.ErrorResult(err.Error()), nil
	}
	cwd, err := p.guard.ResolvePath(cwdRaw, "")
	if err != nil {
		return protocol.ErrorResult(err.Error()), nil
	}

	background, _ := args["background"].(bool)
	rawOutput, _ := args["raw_output"].(bool)
	cfg := p.guard.Config()
	waitDur := time.Duration(cfg.SyncExecMS) * time.Millisecond
	if waitDur <= 0 {
		waitDur = 18 * time.Second
	}
	if v, ok := args["sync_wait_sec"].(float64); ok && v > 0 {
		waitDur = time.Duration(v * float64(time.Second))
	}
	if yms, ok := args["yield_time_ms"].(float64); ok && yms > 0 {
		if yms < 200 {
			yms = 200
		}
		waitDur = time.Duration(yms) * time.Millisecond
	}
	if waitDur > 20*time.Second {
		waitDur = 20 * time.Second
	}

	sess, err := p.startSession(command, cwd)
	if err != nil {
		return protocol.ErrorResult(fmt.Sprintf("failed to start PTY session: %v", err)), nil
	}

	if background {
		time.Sleep(150 * time.Millisecond)
		chunk, cursor := sess.ring.ReadFrom(0)
		cleaned := cleanTerminalOutput(string(chunk))
		status, exitCode := sess.state()
		return protocol.TextResult(
			fmt.Sprintf("Started background session %s (status=%s, cursor=%d)\n%s", sess.ID, status, cursor, cleaned),
			map[string]any{
				"session_id": sess.ID,
				"status":     status,
				"exit_code":  exitCode,
				"cursor":     cursor,
			},
		), nil
	}

	timer := time.NewTimer(waitDur)
	defer timer.Stop()

	select {
	case <-sess.doneCh:
		// Give reader goroutine a brief moment to flush remaining PTY bytes
		time.Sleep(40 * time.Millisecond)
	case <-timer.C:
	case <-ctx.Done():
	}

	chunk, cursor := sess.ring.ReadFrom(0)
	cleaned := cleanTerminalOutput(string(chunk))
	status, exitCode := sess.state()
	meta := map[string]any{
		"session_id": sess.ID,
		"status":     status,
		"exit_code":  exitCode,
		"cursor":     cursor,
	}
	if status == "exited" && !rawOutput {
		if dehydrated, omitted := policy.DehydrateCommandOutput(cleaned, exitCode); omitted > 0 {
			cleaned = dehydrated
			meta["dehydrated_lines"] = omitted
		}
	}
	header := fmt.Sprintf("session_id: %s | status: %s | exit_code: %d | cursor: %d\n", sess.ID, status, exitCode, cursor)
	if status == "running" {
		header += "(promoted to async background PTY — call write_stdin with session_id and cursor to poll output)\n"
	}
	if status == "exited" {
		header += seatbeltDiagnosticHint(cleaned, exitCode)
	}
	return protocol.TextResult(header+cleaned, meta), nil
}

func (p *Provider) handleWait(ctx context.Context, args map[string]any) (*protocol.ToolResult, error) {
	sid, _ := args["session_id"].(string)
	if sid == "" {
		return p.listSessionsResult(), nil
	}
	p.mu.RLock()
	sess, ok := p.sessions[sid]
	p.mu.RUnlock()
	if !ok {
		return protocol.ErrorResult(fmt.Sprintf("session not found: %s", sid)), nil
	}

	var cursor int64
	if v, ok := args["cursor"].(float64); ok && v > 0 {
		cursor = int64(v)
	}
	rawOutput, _ := args["raw_output"].(bool)
	waitSec := 20
	if v, ok := args["wait_seconds"].(float64); ok && int(v) >= 0 {
		waitSec = int(v)
	} else if yms, ok := args["yield_time_ms"].(float64); ok && yms >= 0 {
		waitSec = int((yms + 999) / 1000)
	}
	if waitSec > 21 {
		waitSec = 21
	}

	chunk, nextCursor := sess.ring.ReadFrom(cursor)
	status, exitCode := sess.state()
	timedOut := false
	if len(chunk) == 0 && status == "running" && waitSec > 0 {
		deadline := time.NewTimer(time.Duration(waitSec) * time.Second)
		defer deadline.Stop()
		select {
		case <-sess.doneCh:
			time.Sleep(40 * time.Millisecond)
		case <-sess.ring.WaitChan():
			time.Sleep(80 * time.Millisecond)
		case <-deadline.C:
			timedOut = true
		case <-ctx.Done():
		}
		chunk, nextCursor = sess.ring.ReadFrom(cursor)
		status, exitCode = sess.state()
	}

	cleaned := cleanTerminalOutput(string(chunk))
	meta := map[string]any{
		"session_id": sess.ID,
		"status":     status,
		"exit_code":  exitCode,
		"cursor":     nextCursor,
	}
	if status == "exited" && !rawOutput {
		if dehydrated, omitted := policy.DehydrateCommandOutput(cleaned, exitCode); omitted > 0 {
			cleaned = dehydrated
			meta["dehydrated_lines"] = omitted
		}
	}
	header := fmt.Sprintf("session_id: %s | status: %s | exit_code: %d | cursor: %d\n", sess.ID, status, exitCode, nextCursor)
	if timedOut && len(chunk) == 0 && status == "running" {
		if diag := inspectActiveProcess(ctx, sess); diag != "" {
			header += fmt.Sprintf("(no new output after %ds — active: %s)\n", waitSec, diag)
			meta["active_process"] = diag
		}
	}
	if status == "exited" {
		header += seatbeltDiagnosticHint(cleaned, exitCode)
	}
	return protocol.TextResult(header+cleaned, meta), nil
}

func seatbeltDiagnosticHint(output string, exitCode int) string {
	if exitCode == 0 || !strings.Contains(output, "Operation not permitted") {
		return ""
	}
	if strings.Contains(output, "sandbox_apply") || strings.Contains(output, "sandbox-exec:") {
		return "[gravity seatbelt: inner tool tried to nest macOS sandbox-exec (forbidden by Darwin kernel) — re-run with '--disable-sandbox' (e.g. 'swift build --disable-sandbox' or 'swift test --disable-sandbox')]\n"
	}
	return "[gravity seatbelt: macOS kernel sandbox blocked a write outside allowed_roots — enable the target folder in 'ggrav ui' or via 'ggrav allow <dir>']\n"
}

func (p *Provider) handleWriteStdin(ctx context.Context, args map[string]any) (*protocol.ToolResult, error) {
	sid, _ := args["session_id"].(string)
	if strings.TrimSpace(sid) == "" {
		return p.listSessionsResult(), nil
	}
	sig, _ := args["signal"].(string)
	chars, hasChars := args["chars"].(string)
	if !hasChars || chars == "" {
		if inp, ok := args["input"].(string); ok {
			chars = inp
		}
	}
	if strings.TrimSpace(sig) != "" {
		return p.handleInput(args)
	}
	if chars == "" {
		return p.handleWait(ctx, args)
	}
	p.mu.RLock()
	sess, ok := p.sessions[sid]
	p.mu.RUnlock()
	if !ok {
		return protocol.ErrorResult(fmt.Sprintf("session not found: %s", sid)), nil
	}
	_, beforeCursor := sess.ring.ReadFrom(1 << 60)
	if cVal, ok := args["cursor"].(float64); ok && cVal >= 0 {
		beforeCursor = int64(cVal)
	}
	if _, err := sess.master.Write([]byte(chars)); err != nil {
		return protocol.ErrorResult(fmt.Sprintf("write to PTY failed: %v", err)), nil
	}
	waitMS := 300
	if yms, ok := args["yield_time_ms"].(float64); ok && yms >= 0 {
		waitMS = int(yms)
		if waitMS > 20000 {
			waitMS = 20000
		}
	} else if ws, ok := args["wait_seconds"].(float64); ok && ws > 0 {
		waitMS = int(ws * 1000)
		if waitMS > 20000 {
			waitMS = 20000
		}
	}
	if waitMS > 0 {
		timer := time.NewTimer(time.Duration(waitMS) * time.Millisecond)
		select {
		case <-sess.doneCh:
			time.Sleep(40 * time.Millisecond)
		case <-sess.ring.WaitChan():
			time.Sleep(60 * time.Millisecond)
		case <-timer.C:
		case <-ctx.Done():
		}
		timer.Stop()
	}
	chunk, nextCursor := sess.ring.ReadFrom(beforeCursor)
	cleaned := cleanTerminalOutput(string(chunk))
	status, exitCode := sess.state()
	header := fmt.Sprintf("session_id: %s | sent_bytes: %d | status: %s | exit_code: %d | cursor: %d\n", sess.ID, len(chars), status, exitCode, nextCursor)
	return protocol.TextResult(header+cleaned, map[string]any{
		"session_id": sess.ID,
		"sent_bytes": len(chars),
		"status":     status,
		"exit_code":  exitCode,
		"cursor":     nextCursor,
	}), nil
}

func (p *Provider) handleInput(args map[string]any) (*protocol.ToolResult, error) {
	sid, _ := args["session_id"].(string)
	p.mu.RLock()
	sess, ok := p.sessions[sid]
	p.mu.RUnlock()
	if !ok {
		return protocol.ErrorResult(fmt.Sprintf("session not found: %s", sid)), nil
	}

	sig, _ := args["signal"].(string)
	switch strings.ToUpper(strings.TrimSpace(sig)) {
	case "STOP":
		stopSession(sess)
		return protocol.TextResult(fmt.Sprintf("Stopped session %s (process group terminated)", sid), map[string]any{
			"session_id": sid,
			"status":     "exited",
		}), nil
	case "CTRL_C":
		if _, err := sess.master.Write([]byte{0x03}); err != nil {
			return protocol.ErrorResult(fmt.Sprintf("failed to send CTRL_C: %v", err)), nil
		}
		return protocol.TextResult(fmt.Sprintf("Sent CTRL_C to session %s", sid), map[string]any{"session_id": sid}), nil
	}

	input, _ := args["input"].(string)
	if input == "" {
		return protocol.ErrorResult("either input or signal (CTRL_C / STOP) is required"), nil
	}
	if _, err := sess.master.Write([]byte(input)); err != nil {
		return protocol.ErrorResult(fmt.Sprintf("write to PTY failed: %v", err)), nil
	}
	return protocol.TextResult(fmt.Sprintf("Sent %d bytes to session %s", len(input), sid), map[string]any{"session_id": sid}), nil
}

func (p *Provider) listSessionsResult() *protocol.ToolResult {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if len(p.sessions) == 0 {
		return protocol.TextResult("No PTY sessions.", map[string]any{"count": 0})
	}
	list := make([]*Session, 0, len(p.sessions))
	for _, s := range p.sessions {
		list = append(list, s)
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].CreatedAt.Before(list[j].CreatedAt)
	})
	var sb strings.Builder
	for _, s := range list {
		status, code := s.state()
		sb.WriteString(fmt.Sprintf("- %s [%s, exit=%d] cwd=%s cmd=%q\n", s.ID, status, code, s.Cwd, s.Command))
	}
	return protocol.TextResult(sb.String(), map[string]any{"count": len(list)})
}

func (p *Provider) startSession(command, cwd string) (*Session, error) {
	master, slave, err := openPTY()
	if err != nil {
		return nil, err
	}

	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/zsh"
	}
	cmd, sandboxed := buildSandboxedShellCommand(shell, command, p.guard.Config().AllowedRoots)
	cmd.Dir = cwd
	cmd.Stdin = slave
	cmd.Stdout = slave
	cmd.Stderr = slave
	extraEnv := map[string]string{
		"TERM":                   "xterm-256color",
		"PAGER":                  "cat",
		"GIT_PAGER":              "cat",
		"SHELL_SESSIONS_DISABLE": "1",
	}
	if sandboxed {
		extraEnv["TMPDIR"] = "/tmp"
	}
	_, env := config.BuildAugmentedEnv(extraEnv)
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid:  true,
		Setctty: true,
		Ctty:    0,
	}

	if err := cmd.Start(); err != nil {
		_ = master.Close()
		_ = slave.Close()
		return nil, err
	}
	_ = slave.Close()

	p.mu.Lock()
	p.seq++
	sid := fmt.Sprintf("pty_%d", p.seq)
	p.mu.Unlock()

	var logF *os.File
	var logPath string
	if p.logsDir != "" {
		_ = os.MkdirAll(p.logsDir, 0o700)
		logPath = filepath.Join(p.logsDir, sid+".log")
		logF, _ = os.OpenFile(logPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	}

	sess := &Session{
		ID:        sid,
		Command:   command,
		Cwd:       cwd,
		CreatedAt: time.Now().UTC(),
		cmd:       cmd,
		master:    master,
		ring:      NewRingBuffer(p.guard.Config().PTYRingBytes),
		logF:      logF,
		logPath:   logPath,
		running:   true,
		doneCh:    make(chan struct{}),
	}

	p.mu.Lock()
	p.sessions[sid] = sess
	p.mu.Unlock()

	go func() {
		buf := make([]byte, 8192)
		for {
			n, err := master.Read(buf)
			if n > 0 {
				data := buf[:n]
				sess.ring.Write(data)
				if sess.logF != nil {
					_, _ = sess.logF.Write(data)
				}
			}
			if err != nil {
				if err != io.EOF {
					// PTY closed after child exit is expected on macOS (EIO)
				}
				return
			}
		}
	}()

	go func() {
		err := cmd.Wait()
		code := 0
		if err != nil {
			if exitErr, ok := err.(*exec.ExitError); ok {
				code = exitErr.ExitCode()
			} else {
				code = -1
			}
		}
		sess.mu.Lock()
		sess.running = false
		sess.exitCode = code
		sess.exitedAt = time.Now().UTC()
		sess.mu.Unlock()
		close(sess.doneCh)
		_ = master.Close()
		if sess.logF != nil {
			_ = sess.logF.Close()
		}
	}()

	return sess, nil
}

func (s *Session) state() (string, int) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.running {
		return "running", 0
	}
	return "exited", s.exitCode
}

func stopSession(s *Session) {
	s.mu.RLock()
	running := s.running
	pid := 0
	if s.cmd != nil && s.cmd.Process != nil {
		pid = s.cmd.Process.Pid
	}
	s.mu.RUnlock()
	if !running || pid <= 0 {
		return
	}
	// Kill entire process group (-PGID) so grandchild processes never leak.
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	select {
	case <-s.doneCh:
	case <-time.After(2 * time.Second):
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
}

type psRow struct {
	pid   int
	ppid  int
	pgid  int
	cpu   string
	rssKB int64
	etime string
	cmd   string
}

func inspectActiveProcess(ctx context.Context, s *Session) string {
	s.mu.RLock()
	running := s.running
	rootPID := 0
	if s.cmd != nil && s.cmd.Process != nil {
		rootPID = s.cmd.Process.Pid
	}
	createdAt := s.CreatedAt
	rawCmd := s.Command
	s.mu.RUnlock()
	if !running || rootPID <= 0 {
		return ""
	}

	psCtx, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(psCtx, "/bin/ps", "-axo", "pid=,ppid=,pgid=,%cpu=,rss=,etime=,command=")
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err == nil && out.Len() > 0 {
		if parsed := parseActiveProcessFromPS(out.String(), rootPID); parsed != "" {
			return parsed
		}
	}

	// Fallback when running inside a restricted macOS sandbox where setuid /bin/ps is blocked.
	elapsed := time.Since(createdAt).Round(time.Second)
	cleanCmd := policy.SanitizeText(strings.TrimSpace(rawCmd))
	if runes := []rune(cleanCmd); len(runes) > 110 {
		cleanCmd = string(runes[:110]) + "..."
	}
	return fmt.Sprintf("pgid=%d elapsed=%s cmd=%q", rootPID, elapsed, cleanCmd)
}

func parseActiveProcessFromPS(psOut string, rootPID int) string {
	if rootPID <= 0 || strings.TrimSpace(psOut) == "" {
		return ""
	}
	byPID := make(map[int]psRow, 128)
	for _, rawLine := range strings.Split(psOut, "\n") {
		fields := splitFieldsN(rawLine, 7)
		if len(fields) < 7 {
			continue
		}
		pid, err1 := strconv.Atoi(fields[0])
		ppid, err2 := strconv.Atoi(fields[1])
		pgid, err3 := strconv.Atoi(fields[2])
		if err1 != nil || err2 != nil || err3 != nil || pid <= 0 {
			continue
		}
		rssKB, _ := strconv.ParseInt(fields[4], 10, 64)
		byPID[pid] = psRow{
			pid:   pid,
			ppid:  ppid,
			pgid:  pgid,
			cpu:   fields[3],
			rssKB: rssKB,
			etime: fields[5],
			cmd:   fields[6],
		}
	}

	inTree := func(r psRow) bool {
		if r.pid == rootPID || r.pgid == rootPID {
			return true
		}
		cur := r.ppid
		for hop := 0; hop < 16 && cur > 1; hop++ {
			if cur == rootPID {
				return true
			}
			parent, ok := byPID[cur]
			if !ok {
				break
			}
			if parent.pgid == rootPID {
				return true
			}
			cur = parent.ppid
		}
		return false
	}

	var matched []psRow
	hasChild := make(map[int]bool)
	for _, r := range byPID {
		if inTree(r) {
			matched = append(matched, r)
		}
	}
	if len(matched) == 0 {
		return ""
	}
	for _, r := range matched {
		if r.pid != rootPID {
			hasChild[r.ppid] = true
			hasChild[rootPID] = true
		}
	}

	var leaves []psRow
	for _, r := range matched {
		if !hasChild[r.pid] {
			leaves = append(leaves, r)
		}
	}
	if len(leaves) == 0 {
		leaves = matched
	}
	sort.Slice(leaves, func(i, j int) bool {
		return leaves[i].pid > leaves[j].pid
	})
	if len(leaves) > 2 {
		leaves = leaves[:2]
	}

	parts := make([]string, 0, len(leaves))
	for _, r := range leaves {
		cleanCmd := policy.SanitizeText(strings.TrimSpace(r.cmd))
		if runes := []rune(cleanCmd); len(runes) > 110 {
			cleanCmd = string(runes[:110]) + "..."
		}
		parts = append(parts, fmt.Sprintf(
			"pid=%d cpu=%s%% mem=%.1fMB elapsed=%s cmd=%q",
			r.pid, r.cpu, float64(r.rssKB)/1024.0, r.etime, cleanCmd,
		))
	}
	return strings.Join(parts, "; ")
}

func splitFieldsN(s string, n int) []string {
	s = strings.TrimSpace(s)
	if s == "" || n <= 0 {
		return nil
	}
	out := make([]string, 0, n)
	i := 0
	for len(out) < n-1 && i < len(s) {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		start := i
		for i < len(s) && s[i] != ' ' && s[i] != '\t' {
			i++
		}
		if start < i {
			out = append(out, s[start:i])
		}
	}
	for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
		i++
	}
	if i < len(s) {
		out = append(out, s[i:])
	}
	return out
}

// cleanTerminalOutput strips ANSI escape sequences and collapses \r progress-bar overwrites.
func cleanTerminalOutput(raw string) string {
	stripped := ansiRegexp.ReplaceAllString(raw, "")
	stripped = strings.ReplaceAll(stripped, "\r\n", "\n")
	lines := strings.Split(stripped, "\n")
	for i, line := range lines {
		if idx := strings.LastIndex(line, "\r"); idx >= 0 {
			lines[i] = line[idx+1:]
		}
	}
	return strings.Join(lines, "\n")
}
