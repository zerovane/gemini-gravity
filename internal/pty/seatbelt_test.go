package pty

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gemini-gravity/internal/config"
	"gemini-gravity/internal/policy"
)

func TestSeatbeltDarwinScratchWhitelistAndDiagnosticHints(t *testing.T) {
	if !isSafeDarwinScratchDir("/var/folders/ab/cd1234/T") || !isSafeDarwinScratchDir("/private/var/folders/ab/cd1234/C/") || !isSafeDarwinScratchDir("/tmp") {
		t.Fatalf("expected standard Darwin /var/folders and /tmp dirs to pass safety check")
	}
	if isSafeDarwinScratchDir("/"+"Users/someone/Documents") || isSafeDarwinScratchDir("/") || isSafeDarwinScratchDir("") {
		t.Fatalf("expected non-scratch or home paths to be rejected by isSafeDarwinScratchDir")
	}

	prof := buildSeatbeltWriteFenceProfile([]string{"~/Documents"})
	if !strings.Contains(prof, "org.swift.swiftpm") {
		t.Fatalf("expected SwiftPM cache whitelisted in Seatbelt profile:\n%s", prof)
	}
	for _, d := range resolveDarwinUserScratchDirs() {
		if !strings.Contains(prof, escapeSeatbeltString(d)) {
			t.Fatalf("expected Darwin user scratch dir %q in Seatbelt profile:\n%s", d, prof)
		}
	}

	nestedHint := seatbeltDiagnosticHint("sandbox-exec: sandbox_apply: Operation not permitted\n", 1)
	if !strings.Contains(nestedHint, "--disable-sandbox") {
		t.Fatalf("expected nested sandbox_apply hint to recommend --disable-sandbox, got: %q", nestedHint)
	}
	writeHint := seatbeltDiagnosticHint("open /outside/file.txt: Operation not permitted\n", 1)
	if !strings.Contains(writeHint, "ggrav allow") || strings.Contains(writeHint, "--disable-sandbox") {
		t.Fatalf("expected write-fence hint to recommend ggrav allow, got: %q", writeHint)
	}
	if got := seatbeltDiagnosticHint("sandbox_apply: Operation not permitted", 0); got != "" {
		t.Fatalf("expected empty hint on exitCode=0, got: %q", got)
	}
}

func TestCodexExecCommandSeatbeltWriteFenceAndWriteStdin(t *testing.T) {
	baseTmp := t.TempDir()
	allowedDir := filepath.Join(baseTmp, "allowed-ws")
	logsDir := filepath.Join(baseTmp, "pty-logs")
	if err := os.MkdirAll(allowedDir, 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.AllowedRoots = []string{allowedDir}
	guard := policy.NewGuard(cfg, "")
	prov := NewProvider(guard, logsDir)
	defer prov.ShutdownAll()
	ctx := context.Background()

	// 1. Writing inside allowedDir, /tmp, and DARWIN_USER_TEMP_DIR succeeds via exec_command
	okFile := filepath.Join(allowedDir, "inside.txt")
	rOk, err := prov.Call(ctx, "exec_command", map[string]any{
		"cmd":     "echo 'hello seatbelt' > '" + okFile + "' && mktemp /tmp/ggrav-sb-XXXXXX && rm -f /tmp/ggrav-sb-*",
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

	// 2. Writing outside allowed_roots (into $HOME root, outside allowedDir & /var/folders & /tmp) is blocked by Seatbelt!
	if SeatbeltAvailable() {
		home := config.RealUserHomeDir()
		if home != "" && home != "/" && !isSafeDarwinScratchDir(home) {
			badFile := filepath.Join(home, fmt.Sprintf(".ggrav-seatbelt-deny-probe-%d", time.Now().UnixNano()))
			t.Cleanup(func() { _ = os.Remove(badFile) })
			rDeny, err := prov.Call(ctx, "exec_command", map[string]any{
				"cmd":     "echo 'pwned' > '" + badFile + "'",
				"workdir": allowedDir,
			})
			if err != nil {
				t.Fatal(err)
			}
			if rDeny.Meta["exit_code"] == 0 {
				t.Fatalf("expected Seatbelt kernel sandbox to block write outside allowed_roots (%s), but exit_code=0", badFile)
			}
			if _, stErr := os.Stat(badFile); !os.IsNotExist(stErr) {
				t.Fatalf("expected %s blocked from creation by Seatbelt!", badFile)
			}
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
