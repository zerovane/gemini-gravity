package bridge

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gemini-gravity/internal/config"
)

func TestCodexAlignedToolNamesAndDoomLoopGuard(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("GEMINI_GRAVITY_HOME", filepath.Join(tmp, "home"))
	t.Setenv("GEMINI_GRAVITY_FALLBACK_DIR", filepath.Join(tmp, "fb"))
	paths := config.ResolvePaths()
	if err := paths.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	workspace := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.AllowedRoots = []string{workspace}
	router := NewRouter(paths, cfg, &config.MCPConfig{MCPServers: map[string]config.MCPServerConfig{}})
	t.Cleanup(router.Shutdown)
	ctx := context.Background()

	// 1. Verify strictly 12 Codex-aligned top-level MCP tools
	tools := router.ListTools()
	if len(tools) != 12 {
		t.Fatalf("expected strictly 12 top-level tools, got %d", len(tools))
	}
	wantNames := []string{
		"list_dir", "grep_files", "read_file", "view_image",
		"git_status_diff", "apply_patch", "undo_patch",
		"exec_command", "write_stdin",
		"hub_list", "hub_schema", "hub_call",
	}
	for i, want := range wantNames {
		if tools[i].Name != want {
			t.Fatalf("tool[%d] name mismatch: got %q, want %q", i, tools[i].Name, want)
		}
	}

	// 2. Doom-Loop Guard halts 3rd consecutive identical failing call
	missing := filepath.Join(workspace, "does_not_exist.txt")
	r1 := router.CallTool(ctx, "read_file", map[string]any{"path": missing})
	r2 := router.CallTool(ctx, "read_file", map[string]any{"path": missing})
	if !r1.IsError || !r2.IsError || strings.Contains(r2.Content[0].Text, "doom_loop_guard") {
		t.Fatalf("expected first 2 failures to execute normally: r1=%v r2=%v", r1.Content, r2.Content)
	}
	r3 := router.CallTool(ctx, "read_file", map[string]any{"path": missing})
	if !r3.IsError || !strings.Contains(r3.Content[0].Text, "doom_loop_guard") {
		t.Fatalf("expected 3rd identical failing call halted by doom_loop_guard, got: %+v", r3.Content)
	}

	// 3. A successful call immediately resets the streak
	okCall := router.CallTool(ctx, "list_dir", map[string]any{"path": workspace})
	if okCall.IsError {
		t.Fatalf("list_dir failed: %+v", okCall.Content)
	}
	rAfterReset := router.CallTool(ctx, "read_file", map[string]any{"path": missing})
	if strings.Contains(rAfterReset.Content[0].Text, "doom_loop_guard") {
		t.Fatalf("expected streak reset after successful call, got: %+v", rAfterReset.Content)
	}
}
