package pty

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gemini-gravity/internal/config"
	"gemini-gravity/internal/policy"
)

func TestPythonUnbufferedAndSilentWaitDiagnostics(t *testing.T) {
	tmp := t.TempDir()
	logsDir := filepath.Join(tmp, "pty-logs")
	cfg := config.DefaultConfig()
	cfg.AllowedRoots = []string{tmp}
	guard := policy.NewGuard(cfg, "")
	prov := NewProvider(guard, logsDir)
	defer prov.ShutdownAll()

	ctx := context.Background()

	// 1. Verify PYTHONUNBUFFERED=1 is injected into PTY child environment by default.
	envRes, err := prov.Call(ctx, "term_run", map[string]any{
		"command": "printf 'PY_UNBUF=%s\\n' \"$PYTHONUNBUFFERED\"",
		"cwd":     tmp,
	})
	if err != nil || envRes.IsError {
		t.Fatalf("term_run env check failed: %v %+v", err, envRes)
	}
	if !strings.Contains(envRes.Content[0].Text, "PY_UNBUF=1") {
		t.Fatalf("expected PYTHONUNBUFFERED=1 in PTY env, got:\n%s", envRes.Content[0].Text)
	}

	// 2. Start a silent background command and verify term_wait attaches active subprocess diagnostics on timeout.
	bgRes, err := prov.Call(ctx, "term_run", map[string]any{
		"command":    "sleep 15",
		"cwd":        tmp,
		"background": true,
	})
	if err != nil || bgRes.IsError {
		t.Fatalf("background term_run failed: %v %+v", err, bgRes)
	}
	sid, _ := bgRes.Meta["session_id"].(string)
	cursor, _ := bgRes.Meta["cursor"].(int64)

	waitRes, err := prov.Call(ctx, "term_wait", map[string]any{
		"session_id":   sid,
		"cursor":       float64(cursor),
		"wait_seconds": float64(1),
	})
	if err != nil || waitRes.IsError {
		t.Fatalf("term_wait failed: %v %+v", err, waitRes)
	}
	outText := waitRes.Content[0].Text
	if !strings.Contains(outText, "no new output after 1s — active:") || !strings.Contains(outText, "sleep") {
		t.Fatalf("expected active subprocess diagnostic hint mentioning sleep, got:\n%s", outText)
	}
	if diag, _ := waitRes.Meta["active_process"].(string); diag == "" {
		t.Fatalf("expected active_process in Meta, got: %+v", waitRes.Meta)
	}

	// Stop session and verify PruneExitedSessions deletes both in-memory session and disk log file.
	_, _ = prov.Call(ctx, "term_input", map[string]any{
		"session_id": sid,
		"signal":     "STOP",
	})
	time.Sleep(100 * time.Millisecond)

	removed := prov.PruneExitedSessions(0, 0)
	if removed < 2 {
		t.Fatalf("expected at least 2 exited sessions pruned, got %d", removed)
	}
	entries, _ := os.ReadDir(logsDir)
	if len(entries) != 0 {
		t.Fatalf("expected PTY log files removed on session prune, remaining: %d", len(entries))
	}
}

func TestParseActiveProcessFromPSRedactsSecrets(t *testing.T) {
	samplePS := strings.Join([]string{
		"  500     1   500   0.0  4096    00:12 /bin/zsh -lc env token=ghp_1234567890abcdef1234 git-upload",
		"  505   500   500   0.2 18432    00:11 git-remote-https origin token=ghp_1234567890abcdef1234",
		"  999     1   999   1.5 10240    05:00 /usr/sbin/unrelated-daemon",
	}, "\n")

	diag := parseActiveProcessFromPS(samplePS, 500)
	if !strings.Contains(diag, "pid=505") || !strings.Contains(diag, "git-remote-https") {
		t.Fatalf("expected leaf child pid=505 in diagnostic, got: %s", diag)
	}
	if strings.Contains(diag, "ghp_1234567890abcdef1234") {
		t.Fatalf("expected credentials in command args to be redacted, got: %s", diag)
	}
	if strings.Contains(diag, "unrelated-daemon") {
		t.Fatalf("unexpected unrelated process included: %s", diag)
	}
}

func TestPruneOrphanLogs(t *testing.T) {
	logsDir := t.TempDir()
	for i := 0; i < 5; i++ {
		p := filepath.Join(logsDir, "pty_old_"+string(rune('a'+i))+".log")
		if err := os.WriteFile(p, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	guard := policy.NewGuard(config.DefaultConfig(), "")
	prov := NewProvider(guard, logsDir)
	defer prov.ShutdownAll()

	removed := prov.PruneOrphanLogs(24*time.Hour, 2)
	if removed != 3 {
		t.Fatalf("expected 3 excess orphan logs pruned, got %d", removed)
	}
}

func TestPTYDefaultWindowSizeAndPagerEnv(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.AllowedRoots = []string{tmp}
	guard := policy.NewGuard(cfg, "")
	prov := NewProvider(guard, filepath.Join(tmp, "logs"))
	defer prov.ShutdownAll()

	res, err := prov.Call(context.Background(), "term_run", map[string]any{
		"command": "printf 'PAGER=%s GIT_PAGER=%s SIZE=' \"$PAGER\" \"$GIT_PAGER\"; stty size",
		"cwd":     tmp,
	})
	if err != nil || res.IsError {
		t.Fatalf("term_run failed: %v %+v", err, res)
	}
	out := res.Content[0].Text
	if !strings.Contains(out, "PAGER=cat GIT_PAGER=cat") {
		t.Fatalf("expected PAGER=cat and GIT_PAGER=cat in PTY env, got:\n%s", out)
	}
	if !strings.Contains(out, "SIZE=40 120") {
		t.Fatalf("expected default PTY window size 40 120, got:\n%s", out)
	}
}
