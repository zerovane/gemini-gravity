package pty

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gemini-gravity/internal/config"
	"gemini-gravity/internal/policy"
)

func TestCodexExecCommandSeatbeltWriteFenceAndWriteStdin(t *testing.T) {
	baseTmp := t.TempDir()
	allowedDir := filepath.Join(baseTmp, "allowed-ws")
	forbiddenDir := filepath.Join(baseTmp, "forbidden-private")
	logsDir := filepath.Join(baseTmp, "pty-logs")
	if err := os.MkdirAll(allowedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(forbiddenDir, 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.AllowedRoots = []string{allowedDir}
	guard := policy.NewGuard(cfg, "")
	prov := NewProvider(guard, logsDir)
	defer prov.ShutdownAll()
	ctx := context.Background()

	// 1. Writing inside allowedDir and /tmp succeeds via exec_command (Codex cmd + workdir args)
	okFile := filepath.Join(allowedDir, "inside.txt")
	rOk, err := prov.Call(ctx, "exec_command", map[string]any{
		"cmd":     "echo 'hello seatbelt' > '" + okFile + "' && mktemp /tmp/ggrav-sb-XXXXXX",
		"workdir": allowedDir,
	})
	if err != nil || rOk.IsError {
		t.Fatalf("exec_command inside allowedDir failed: %v %+v", err, rOk)
	}
	if rOk.Meta["exit_code"] != 0 {
		t.Fatalf("expected exit_code=0 inside allowedDir, got %+v:\n%s", rOk.Meta, rOk.Content[0].Text)
	}
	if _, stErr := os.Stat(okFile); stErr != nil {
		t.Fatalf("expected inside.txt written: %v", stErr)
	}

	// 2. Writing outside allowed_roots (into sibling forbiddenDir) is blocked by macOS kernel Seatbelt!
	if SeatbeltAvailable() {
		badFile := filepath.Join(forbiddenDir, "escaped.txt")
		rDeny, err := prov.Call(ctx, "exec_command", map[string]any{
			"cmd":     "echo 'pwned' > '" + badFile + "'",
			"workdir": allowedDir,
		})
		if err != nil {
			t.Fatal(err)
		}
		if rDeny.Meta["exit_code"] == 0 {
			t.Fatalf("expected Seatbelt kernel sandbox to block write outside allowed_roots, but exit_code=0")
		}
		if _, stErr := os.Stat(badFile); !os.IsNotExist(stErr) {
			t.Fatalf("expected %s blocked from creation by Seatbelt!", badFile)
		}
	}

	// 3. Interactive write_stdin (chars input + empty chars polling)
	rInteractive, err := prov.Call(ctx, "exec_command", map[string]any{
		"cmd":           "python3 -u -c \"line = input('PROMPT>'); print('GOT:' + line)\"",
		"workdir":       allowedDir,
		"yield_time_ms": float64(400),
	})
	if err != nil || rInteractive.IsError {
		t.Fatalf("interactive exec_command failed: %v %+v", err, rInteractive)
	}
	sid, _ := rInteractive.Meta["session_id"].(string)
	cur, _ := rInteractive.Meta["cursor"].(int64)

	rSend, err := prov.Call(ctx, "write_stdin", map[string]any{
		"session_id":    sid,
		"chars":         "codex_aligned\n",
		"cursor":        float64(cur),
		"yield_time_ms": float64(1500),
	})
	if err != nil || rSend.IsError {
		t.Fatalf("write_stdin failed: %v %+v", err, rSend)
	}
	if !strings.Contains(rSend.Content[0].Text, "GOT:codex_aligned") {
		// Poll once with empty chars if output arrived slightly after initial yield
		rPoll, _ := prov.Call(ctx, "write_stdin", map[string]any{
			"session_id":    sid,
			"chars":         "",
			"yield_time_ms": float64(2000),
		})
		if rPoll == nil || !strings.Contains(rSend.Content[0].Text+rPoll.Content[0].Text, "GOT:codex_aligned") {
			t.Fatalf("expected GOT:codex_aligned from write_stdin, got:\n%s", rSend.Content[0].Text)
		}
	}
}
