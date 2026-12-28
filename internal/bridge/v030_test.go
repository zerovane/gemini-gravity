package bridge_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gemini-gravity/internal/bridge"
	"gemini-gravity/internal/config"
)

func TestTurnStepWatermarkAndCompactionProofCheckpoint(t *testing.T) {
	paths, workspace, _ := setupTestEnv(t)
	cfg, err := config.LoadOrInitConfig(paths)
	if err != nil {
		t.Fatal(err)
	}
	cfg.StepWarnThreshold = 3
	cfg.AllowedRoots = []string{workspace}
	mcpCfg := &config.MCPConfig{MCPServers: map[string]config.MCPServerConfig{}}
	router := bridge.NewRouter(paths, cfg, mcpCfg)
	t.Cleanup(router.Shutdown)

	ctx := context.Background()
	target := filepath.Join(workspace, "mod.go")

	// Step 1 & Step 2: below threshold (no warning).
	r1 := router.CallTool(ctx, "writer_patch", map[string]any{
		"path":     target,
		"create":   true,
		"new_text": "package mod\nvar V = 1\n",
	})
	if r1.IsError || r1.Meta["turn_step"] != 1 || r1.Meta["step_warning"] != nil {
		t.Fatalf("unexpected step 1 meta: %+v", r1.Meta)
	}

	// Internal UI polling calls must NOT increment turn_step.
	uiCtx := bridge.WithInternalUIContext(ctx)
	_ = router.CallTool(uiCtx, "fs_tree", map[string]any{"path": workspace})

	r2 := router.CallTool(ctx, "fs_read", map[string]any{"path": target})
	if r2.IsError || r2.Meta["turn_step"] != 2 {
		t.Fatalf("expected step 2 after internal UI call was ignored, got: %+v", r2.Meta)
	}
	hash := r2.Meta["file_hash"].(string)

	// Step 3 hits StepWarnThreshold=3 -> must emit [gravity: step_watermark ...].
	r3 := router.CallTool(ctx, "fs_tree", map[string]any{"path": workspace})
	if r3.Meta["turn_step"] != 3 || r3.Meta["step_warning"] != true || !strings.Contains(r3.Content[0].Text, "step_watermark turn_step=3/3") {
		t.Fatalf("expected step watermark warning at step 3, got meta=%+v text=%s", r3.Meta, r3.Content[0].Text)
	}

	// Step 4 wraps up Turn 1 by patching + saving checkpoint_note (which arms pendingTurnReset).
	r4 := router.CallTool(ctx, "writer_patch", map[string]any{
		"path":            target,
		"file_hash":       hash,
		"old_text":        "var V = 1",
		"new_text":        "var V = 2",
		"checkpoint_note": "Completed V=2 migration; next update tests in mod_test.go",
	})
	if r4.IsError || r4.Meta["checkpoint_saved"] != true {
		t.Fatalf("expected checkpoint_saved=true, got: %+v %s", r4.Meta, r4.Content[0].Text)
	}

	// Immediate next call (simulating user tapping Continue 10ms later after cloud compaction):
	// Must start Turn 2 at turn_step=1 AND auto-inject [gravity: active_checkpoint ...] once!
	t2s1 := router.CallTool(ctx, "fs_tree", map[string]any{"path": workspace})
	if t2s1.Meta["turn_number"] != 2 || t2s1.Meta["turn_step"] != 1 || t2s1.Meta["checkpoint_injected"] != true {
		t.Fatalf("expected turn 2 step 1 with checkpoint_injected=true, got: %+v", t2s1.Meta)
	}
	if !strings.Contains(t2s1.Content[0].Text, "[gravity: active_checkpoint") || !strings.Contains(t2s1.Content[0].Text, "Completed V=2 migration") {
		t.Fatalf("expected active_checkpoint prepended on Turn 2 Step 1, got:\n%s", t2s1.Content[0].Text)
	}

	// Turn 2 Step 2 must NOT re-inject the checkpoint banner.
	t2s2 := router.CallTool(ctx, "fs_tree", map[string]any{"path": workspace})
	if t2s2.Meta["turn_step"] != 2 || t2s2.Meta["checkpoint_injected"] != nil {
		t.Fatalf("expected no duplicate checkpoint injection on step 2, got: %+v", t2s2.Meta)
	}

	// Clear checkpoint when done.
	clr := router.CallTool(ctx, "writer_revert", map[string]any{"clear_checkpoint": true})
	if clr.IsError || clr.Meta["checkpoint_cleared"] != true {
		t.Fatalf("expected checkpoint_cleared=true, got: %+v", clr.Meta)
	}
	if _, stErr := os.Stat(paths.CheckpointFile); !os.IsNotExist(stErr) {
		t.Fatalf("expected checkpoint.json removed from disk, err=%v", stErr)
	}
}

func TestFIFOFallbackDelayedDaemonStartAndAccurateError(t *testing.T) {
	tmp, err := os.MkdirTemp("/tmp", "ggfifo-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })

	fbDir := filepath.Join(tmp, "fb")
	missingSock := filepath.Join(tmp, "nonexistent", "bridge.sock")

	paths := config.ResolvePaths()
	cfg := config.DefaultConfig()
	cfg.AllowedRoots = []string{tmp}
	router := bridge.NewRouter(paths, cfg, &config.MCPConfig{MCPServers: map[string]config.MCPServerConfig{}})
	t.Cleanup(router.Shutdown)

	daemon := bridge.NewDaemon(router, missingSock)
	daemon.SetFallbackDir(fbDir)

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()

	// Start ServeFIFO 220ms late to simulate launchctl kickstart restart window.
	go func() {
		time.Sleep(220 * time.Millisecond)
		_ = daemon.ServeFIFO(ctx)
	}()

	client := bridge.NewClientWithFallback(missingSock, fbDir)
	defer client.Close()

	raw, callErr := client.Call(ctx, "ping", nil)
	if callErr != nil || !strings.Contains(string(raw), "pong") {
		t.Fatalf("expected FIFO retry backoff to succeed across daemon startup, err=%v raw=%s", callErr, string(raw))
	}
}
