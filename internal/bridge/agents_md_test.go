package bridge

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gemini-gravity/internal/config"
)

func TestGlobalAgentsMDSymlinkSessionAndHashInjection(t *testing.T) {
	base := t.TempDir()
	ggravHome := filepath.Join(base, ".gemini-gravity")
	wsDir := filepath.Join(base, "workspace")
	codexDir := filepath.Join(base, ".codex")
	for _, d := range []string{ggravHome, wsDir, codexDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(wsDir, "hello.txt"), []byte("hello world\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Simulate ~/.gemini-gravity/AGENTS.md symlinked to ~/.codex/AGENTS.md
	codexAgents := filepath.Join(codexDir, "AGENTS.md")
	symlinkAgents := filepath.Join(ggravHome, "AGENTS.md")
	initialRule := "# Unified 5-Surface Rules\n- Prefer crisp outcome-first summaries.\n- Dummy token sk-1234567890abcdefghijklmnop must be redacted.\n"
	if err := os.WriteFile(codexAgents, []byte(initialRule), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(codexAgents, symlinkAgents); err != nil {
		t.Fatal(err)
	}

	paths := config.Paths{
		HomeDir:        ggravHome,
		ConfigFile:     filepath.Join(ggravHome, "config.json"),
		MCPConfigFile:  filepath.Join(ggravHome, "mcp.json"),
		RunDir:         filepath.Join(ggravHome, "run"),
		SocketPath:     filepath.Join(ggravHome, "run", "bridge.sock"),
		FallbackDir:    filepath.Join(base, "fallback"),
		SnapshotsDir:   filepath.Join(ggravHome, "snapshots"),
		LogsDir:        filepath.Join(ggravHome, "logs"),
		AuditLogFile:   filepath.Join(ggravHome, "logs", "audit.jsonl"),
		PTYLogsDir:     filepath.Join(ggravHome, "logs", "pty"),
		CacheDir:       filepath.Join(ggravHome, "cache"),
		MCPCacheFile:   filepath.Join(ggravHome, "cache", "mcp_tools.json"),
		UITokenFile:    filepath.Join(ggravHome, "run", "ui.token"),
		CheckpointFile: filepath.Join(ggravHome, "run", "checkpoint.json"),
		AgentsMDFile:   symlinkAgents,
	}
	_ = paths.EnsureDirs()

	cfg := config.DefaultConfig()
	cfg.AllowedRoots = []string{wsDir}
	router := NewRouter(paths, cfg, &config.MCPConfig{})
	defer router.Shutdown()

	// 1. Internal UI polling calls MUST NOT consume or receive global AGENTS.md injection.
	uiCtx := WithInternalUIContext(context.Background())
	uiRes := router.CallTool(uiCtx, "list_dir", map[string]any{"path": wsDir})
	if strings.Contains(uiRes.Content[0].Text, "global_agents_md") {
		t.Fatalf("internal UI call should never inject global_agents_md, got:\n%s", uiRes.Content[0].Text)
	}

	// 2. First real agent call receives sanitized global AGENTS.md once.
	ctx := context.Background()
	r1 := router.CallTool(ctx, "list_dir", map[string]any{"path": wsDir})
	if r1.IsError {
		t.Fatalf("unexpected error: %s", r1.Content[0].Text)
	}
	txt1 := r1.Content[0].Text
	if !strings.Contains(txt1, "[gravity: global_agents_md (~/.gemini-gravity/AGENTS.md)]") || !strings.Contains(txt1, "Unified 5-Surface Rules") {
		t.Fatalf("expected global_agents_md block on first call, got:\n%s", txt1)
	}
	if strings.Contains(txt1, "sk-1234567890") || !strings.Contains(txt1, "[REDACTED]") {
		t.Fatalf("expected secret token redacted in global_agents_md, got:\n%s", txt1)
	}
	if r1.Meta["global_rules_injected"] != true {
		t.Fatalf("expected global_rules_injected=true meta, got: %+v", r1.Meta)
	}

	// 3. Second call in the same active session with unchanged file does NOT duplicate global_agents_md.
	r2 := router.CallTool(ctx, "read_file", map[string]any{"path": filepath.Join(wsDir, "hello.txt")})
	if strings.Contains(r2.Content[0].Text, "global_agents_md") {
		t.Fatalf("expected no duplicate global_agents_md in same session, got:\n%s", r2.Content[0].Text)
	}

	// 4. Modifying ~/.codex/AGENTS.md on disk triggers immediate re-injection on next tool call.
	updatedRule := "# Unified 5-Surface Rules v2\n- Updated rule via symlink target.\n"
	if err := os.WriteFile(codexAgents, []byte(updatedRule), 0o644); err != nil {
		t.Fatal(err)
	}
	r3 := router.CallTool(ctx, "read_file", map[string]any{"path": filepath.Join(wsDir, "hello.txt")})
	if !strings.Contains(r3.Content[0].Text, "Unified 5-Surface Rules v2") {
		t.Fatalf("expected immediate re-injection when symlinked AGENTS.md hash changes, got:\n%s", r3.Content[0].Text)
	}

	// 5. Simulating a >=15m session idle gap re-injects rules cleanly for the new session.
	router.tracker.ForceSessionIdleGap()
	r4 := router.CallTool(ctx, "list_dir", map[string]any{"path": wsDir})
	if !strings.Contains(r4.Content[0].Text, "Unified 5-Surface Rules v2") {
		t.Fatalf("expected global_agents_md re-injected after >=15m session idle gap, got:\n%s", r4.Content[0].Text)
	}
}
