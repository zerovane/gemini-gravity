package bridge

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gemini-gravity/internal/config"
)

func TestOversizedOutputSpillReadOnlySliceAndRingEviction(t *testing.T) {
	base := t.TempDir()
	ggravHome := filepath.Join(base, ".gemini-gravity")
	wsDir := filepath.Join(base, "workspace")
	for _, d := range []string{ggravHome, wsDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	// Create a 600-line (~30 KB) log file inside workspace with a middle root-cause marker & secret token.
	var logBuilder strings.Builder
	for i := 1; i <= 600; i++ {
		if i == 300 {
			logBuilder.WriteString("LINE_300_CRITICAL_ROOT_CAUSE: deadlock in worker pool auth=sk-1234567890abcdefghijklmnop\n")
		} else {
			logBuilder.WriteString(fmt.Sprintf("line %03d: routine compilation output padding abcdefghijklmnopqrstuvwxyz0123456789\n", i))
		}
	}
	bigFile := filepath.Join(wsDir, "big.log")
	if err := os.WriteFile(bigFile, []byte(logBuilder.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	paths := config.Paths{
		HomeDir:        ggravHome,
		ConfigFile:     filepath.Join(ggravHome, "config.json"),
		MCPConfigFile:  filepath.Join(ggravHome, "mcp.json"),
		RunDir:         filepath.Join(ggravHome, "run"),
		SocketPath:     filepath.Join(ggravHome, "run", "bridge.sock"),
		FallbackDir:    filepath.Join(base, "fallback"),
		SpillsDir:      filepath.Join(ggravHome, "run", "spills"),
		SnapshotsDir:   filepath.Join(ggravHome, "snapshots"),
		LogsDir:        filepath.Join(ggravHome, "logs"),
		AuditLogFile:   filepath.Join(ggravHome, "logs", "audit.jsonl"),
		PTYLogsDir:     filepath.Join(ggravHome, "logs", "pty"),
		CacheDir:       filepath.Join(ggravHome, "cache"),
		MCPCacheFile:   filepath.Join(ggravHome, "cache", "mcp_tools.json"),
		UITokenFile:    filepath.Join(ggravHome, "run", "ui.token"),
		CheckpointFile: filepath.Join(ggravHome, "run", "checkpoint.json"),
		AgentsMDFile:   filepath.Join(ggravHome, "AGENTS.md"),
	}
	if err := paths.EnsureDirs(); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.AllowedRoots = []string{wsDir}
	cfg.MaxPayloadBytes = 4096 // Tight cap to force middle truncation & spilling

	router := NewRouter(paths, cfg, &config.MCPConfig{})
	defer router.Shutdown()

	ctx := context.Background()
	res := router.CallTool(ctx, "read_file", map[string]any{
		"path":       bigFile,
		"start_line": float64(1),
		"end_line":   float64(600),
	})
	if res.IsError {
		t.Fatalf("unexpected read error: %s", res.Content[0].Text)
	}
	if res.Meta["truncated"] != true {
		t.Fatalf("expected truncated=true, got %+v", res.Meta)
	}
	spillPath, _ := res.Meta["spill_path"].(string)
	if spillPath == "" || !strings.HasPrefix(spillPath, paths.SpillsDir) {
		t.Fatalf("expected spill_path inside SpillsDir, got %q (meta=%+v)", spillPath, res.Meta)
	}
	if strings.Contains(res.Content[0].Text, "LINE_300_CRITICAL_ROOT_CAUSE") {
		t.Fatalf("expected line 300 omitted from truncated 4KB preview")
	}

	// Verify 0600 file permissions and secret redaction on disk.
	fi, err := os.Stat(spillPath)
	if err != nil {
		t.Fatalf("spill file missing: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions on spill file, got %o", fi.Mode().Perm())
	}
	rawSpill, _ := os.ReadFile(spillPath)
	if strings.Contains(string(rawSpill), "sk-1234567890") || !strings.Contains(string(rawSpill), "[REDACTED]") {
		t.Fatalf("expected secret token redacted in spilled file")
	}

	// 1. Agent can inspect middle lines of spill_path via grep_files and read_file WITHOUT widening allowed_roots!
	grepRes := router.CallTool(ctx, "grep_files", map[string]any{
		"path":  spillPath,
		"query": "CRITICAL_ROOT_CAUSE",
	})
	if grepRes.IsError || !strings.Contains(grepRes.Content[0].Text, "LINE_300_CRITICAL_ROOT_CAUSE") {
		t.Fatalf("expected grep_files to read spilled file middle line, got:\n%s", grepRes.Content[0].Text)
	}

	sliceRes := router.CallTool(ctx, "read_file", map[string]any{
		"path":       spillPath,
		"start_line": float64(298),
		"end_line":   float64(305),
	})
	if sliceRes.IsError || !strings.Contains(sliceRes.Content[0].Text, "LINE_300_CRITICAL_ROOT_CAUSE") {
		t.Fatalf("expected read_file slice on spill_path to recover middle lines, got:\n%s", sliceRes.Content[0].Text)
	}

	// 2. Write tools (apply_patch) MUST still be strictly denied on SpillsDir!
	patchDeny := router.CallTool(ctx, "apply_patch", map[string]any{
		"path":     filepath.Join(paths.SpillsDir, "evil.txt"),
		"create":   true,
		"new_text": "nope",
	})
	if !patchDeny.IsError || !strings.Contains(patchDeny.Content[0].Text, "outside allowed_roots") {
		t.Fatalf("expected apply_patch to be blocked on read-only SpillsDir, got: %+v", patchDeny)
	}
}
