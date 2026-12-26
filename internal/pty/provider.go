package pty

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"gemini-gravity/internal/config"
	"gemini-gravity/internal/events"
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

	cmd    *exec.Cmd
	master *os.File
	ring   *RingBuffer
	logF   *os.File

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
	bus     *events.Bus

	mu       sync.RWMutex
	sessions map[string]*Session
	seq      int64
	stopCh   chan struct{}
}

func NewProvider(guard *policy.Guard, logsDir string, bus *events.Bus) *Provider {
	p := &Provider{
		guard:    guard,
		logsDir:  logsDir,
		bus:      bus,
		sessions: make(map[string]*Session),
		stopCh:   make(chan struct{}),
	}
	go p.reapLoop()
	return p
}

func (p *Provider) Name() string { return "pty" }

func (p *Provider) ListTools() []protocol.ToolSpec {
	return []protocol.ToolSpec{
		{
			Name:        "term_run",
			Description: "Run a shell command in a persistent macOS PTY. Returns immediately when finished within sync_wait_sec (default 10s); longer commands or background=true auto-promote to an async session with session_id and cursor.",
			Lane:        protocol.LaneSlow,
			Annotations: protocol.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: false},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command":       map[string]any{"type": "string", "description": "Shell command to execute"},
					"cwd":           map[string]any{"type": "string", "description": "Working directory inside allowed_roots"},
					"background":    map[string]any{"type": "boolean", "description": "Start immediately in background (e.g. dev server)"},
					"sync_wait_sec": map[string]any{"type": "integer", "description": "Seconds to wait before promoting to async (default 10, max 16)"},
				},
				"required": []string{"command", "cwd"},
			},
		},
		{
			Name:        "term_wait",
			Description: "Poll or wait (up to 18s) for incremental output or completion of an active PTY session without hitting Gemini's 25s timeout.",
			Lane:        protocol.LaneSlow,
			Annotations: protocol.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"session_id":   map[string]any{"type": "string", "description": "Session ID from term_run (omit to list active sessions)"},
					"cursor":       map[string]any{"type": "integer", "description": "Byte cursor from previous call"},
					"wait_seconds": map[string]any{"type": "integer", "description": "Max seconds to wait for new output/exit (default 15, max 18)"},
				},
			},
		},
		{
			Name:        "term_input",
			Description: "Send interactive input, CTRL_C, or STOP (kills entire process group) to an active PTY session.",
			Lane:        protocol.LaneFast,
			Annotations: protocol.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: false},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"session_id": map[string]any{"type": "string", "description": "Target session ID"},
					"input":      map[string]any{"type": "string", "description": "Text to send to stdin (append newline if submitting)"},
					"signal":     map[string]any{"type": "string", "description": "Optional control signal: CTRL_C or STOP"},
				},
				"required": []string{"session_id"},
			},
		},
	}
}

func (p *Provider) Call(ctx context.Context, toolName string, args map[string]any) (*protocol.ToolResult, error) {
	switch toolName {
	case "term_run":
		return p.handleRun(ctx, args)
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
		}
	}
}

// PruneExitedSessions evicts exited PTY sessions older than maxAge or beyond maxExited count
// so long-running launchd daemons never accumulate stale 2MB RingBuffers in memory.
func (p *Provider) PruneExitedSessions(maxAge time.Duration, maxExited int) int {
	now := time.Now().UTC()
	p.mu.Lock()
	defer p.mu.Unlock()

	type exitedItem struct {
		id       string
		exitedAt time.Time
	}
	var exited []exitedItem
	removed := 0
	for id, s := range p.sessions {
		s.mu.RLock()
		running := s.running
		exAt := s.exitedAt
		s.mu.RUnlock()
		if running {
			continue
		}
		if maxAge >= 0 && !exAt.IsZero() && now.Sub(exAt) >= maxAge {
			delete(p.sessions, id)
			removed++
			continue
		}
		exited = append(exited, exitedItem{id: id, exitedAt: exAt})
	}
	if maxExited > 0 && len(exited) > maxExited {
		sort.Slice(exited, func(i, j int) bool {
			return exited[i].exitedAt.Before(exited[j].exitedAt)
		})
		excess := len(exited) - maxExited
		for i := 0; i < excess; i++ {
			delete(p.sessions, exited[i].id)
			removed++
		}
	}
	return removed
}

func (p *Provider) handleRun(ctx context.Context, args map[string]any) (*protocol.ToolResult, error) {
	command, _ := args["command"].(string)
	cwdRaw, _ := args["cwd"].(string)
	if strings.TrimSpace(command) == "" {
		return protocol.ErrorResult("command is required"), nil
	}
	if err := p.guard.CheckCommand(command); err != nil {
		return protocol.ErrorResult(err.Error()), nil
	}
	cwd, err := p.guard.ResolvePath(cwdRaw, "")
	if err != nil {
		return protocol.ErrorResult(err.Error()), nil
	}

	background, _ := args["background"].(bool)
	cfg := p.guard.Config()
	waitSec := cfg.SyncExecMS / 1000
	if waitSec <= 0 {
		waitSec = 10
	}
	if v, ok := args["sync_wait_sec"].(float64); ok && int(v) > 0 {
		waitSec = int(v)
	}
	if waitSec > 16 {
		waitSec = 16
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

	timer := time.NewTimer(time.Duration(waitSec) * time.Second)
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
	header := fmt.Sprintf("session_id: %s | status: %s | exit_code: %d | cursor: %d\n", sess.ID, status, exitCode, cursor)
	if status == "running" {
		header += "(promoted to async background PTY — call term_wait with session_id and cursor to continue)\n"
	}
	return protocol.TextResult(header+cleaned, map[string]any{
		"session_id": sess.ID,
		"status":     status,
		"exit_code":  exitCode,
		"cursor":     cursor,
	}), nil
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
	waitSec := 15
	if v, ok := args["wait_seconds"].(float64); ok && int(v) >= 0 {
		waitSec = int(v)
	}
	if waitSec > 18 {
		waitSec = 18
	}

	chunk, nextCursor := sess.ring.ReadFrom(cursor)
	status, exitCode := sess.state()
	if len(chunk) == 0 && status == "running" && waitSec > 0 {
		deadline := time.NewTimer(time.Duration(waitSec) * time.Second)
		defer deadline.Stop()
		select {
		case <-sess.doneCh:
			time.Sleep(40 * time.Millisecond)
		case <-sess.ring.WaitChan():
			time.Sleep(80 * time.Millisecond)
		case <-deadline.C:
		case <-ctx.Done():
		}
		chunk, nextCursor = sess.ring.ReadFrom(cursor)
		status, exitCode = sess.state()
	}

	cleaned := cleanTerminalOutput(string(chunk))
	header := fmt.Sprintf("session_id: %s | status: %s | exit_code: %d | cursor: %d\n", sess.ID, status, exitCode, nextCursor)
	return protocol.TextResult(header+cleaned, map[string]any{
		"session_id": sess.ID,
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
	cmd := exec.Command(shell, "-lc", command)
	cmd.Dir = cwd
	cmd.Stdin = slave
	cmd.Stdout = slave
	cmd.Stderr = slave
	_, env := config.BuildAugmentedEnv(map[string]string{
		"TERM": "xterm-256color",
	})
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
	if p.logsDir != "" {
		_ = os.MkdirAll(p.logsDir, 0o700)
		logF, _ = os.OpenFile(filepath.Join(p.logsDir, sid+".log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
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
		if p.bus != nil {
			p.bus.Publish("pty.exited", map[string]any{"session_id": sid, "exit_code": code})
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
