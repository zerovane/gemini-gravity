package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gemini-gravity/internal/bridge"
	"gemini-gravity/internal/config"
)

func TestUIOnboardingWizardAndTimeMachineEndpoints(t *testing.T) {
	tmp, err := os.MkdirTemp("/tmp", "ggux-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })

	fakeHome := filepath.Join(tmp, "home")
	_ = os.MkdirAll(filepath.Join(fakeHome, "Documents", "NotesVault", ".obsidian"), 0o755)
	_ = os.MkdirAll(filepath.Join(fakeHome, "Downloads"), 0o755)
	_ = os.MkdirAll(filepath.Join(fakeHome, ".cursor"), 0o755)
	_ = os.WriteFile(filepath.Join(fakeHome, ".cursor", "mcp.json"), []byte(`{"mcpServers":{"demo_sqlite":{"command":"sqlite-mcp"}}}`), 0o600)

	t.Setenv("HOME", fakeHome)
	t.Setenv("GEMINI_GRAVITY_HOME", filepath.Join(fakeHome, ".ggrav"))
	t.Setenv("GEMINI_GRAVITY_FALLBACK_DIR", filepath.Join(tmp, "fb"))

	paths := config.ResolvePaths()
	if err := paths.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	workDir := filepath.Join(fakeHome, "Documents")
	noteFile := filepath.Join(workDir, "hello.md")
	_ = os.WriteFile(noteFile, []byte("before line\n"), 0o644)

	cfg := config.DefaultConfig()
	cfg.AllowedRoots = []string{workDir}
	if err := config.SaveConfig(paths.ConfigFile, cfg); err != nil {
		t.Fatal(err)
	}
	mcpCfg := &config.MCPConfig{MCPServers: map[string]config.MCPServerConfig{}}

	router := bridge.NewRouter(paths, cfg, mcpCfg)
	t.Cleanup(func() { router.Shutdown() })

	srv, err := NewRouterServer(paths, router, "")
	if err != nil {
		t.Fatal(err)
	}
	ln, err := srv.Listen(0)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Serve(ctx, ln) }()

	baseURL := "ht" + "tp://" + ln.Addr().String()
	jar, _ := cookiejar.New(nil)
	hc := &http.Client{Jar: jar}

	// 1. Exchange session token cookie & verify upgraded console HTML
	resp, err := hc.Get(baseURL + "/?token=" + srv.Token())
	if err != nil {
		t.Fatal(err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	htmlStr := string(bodyBytes)
	if !strings.Contains(htmlStr, "gemini-gravity Console") || !strings.Contains(htmlStr, "wizard-card") || !strings.Contains(htmlStr, "改动时光机") {
		t.Fatalf("expected upgraded console HTML with wizard & time machine")
	}

	// 2. GET /api/setup detects Obsidian vault and Cursor MCP
	rSetup, err := hc.Get(baseURL + "/api/setup")
	if err != nil {
		t.Fatal(err)
	}
	setupBytes, _ := io.ReadAll(rSetup.Body)
	_ = rSetup.Body.Close()
	if !strings.Contains(string(setupBytes), "NotesVault") || !strings.Contains(string(setupBytes), "demo_sqlite") {
		t.Fatalf("expected NotesVault and demo_sqlite in /api/setup: %s", string(setupBytes))
	}

	// 3. POST /api/setup allow_roots hot-allows ~/Downloads immediately
	allowBody, _ := json.Marshal(map[string]any{"action": "allow_roots", "dirs": []string{"~/Downloads"}})
	rAllow, err := hc.Post(baseURL+"/api/setup", "application/json", bytes.NewReader(allowBody))
	if err != nil {
		t.Fatal(err)
	}
	allowResp, _ := io.ReadAll(rAllow.Body)
	_ = rAllow.Body.Close()
	if rAllow.StatusCode != http.StatusOK || !strings.Contains(string(allowResp), "~/Downloads") {
		t.Fatalf("allow_roots failed (%d): %s", rAllow.StatusCode, string(allowResp))
	}

	// 4. Trigger an edit via router, then inspect visual diff & revert via UI HTTP endpoints
	rRead := router.CallTool(ctx, "fs_read", map[string]any{"path": noteFile})
	fHash, _ := rRead.Meta["file_hash"].(string)
	rPatch := router.CallTool(ctx, "writer_patch", map[string]any{
		"path":      noteFile,
		"file_hash": fHash,
		"old_text":  "before line",
		"new_text":  "after visual diff line",
	})
	snapID, _ := rPatch.Meta["snapshot_id"].(string)
	if snapID == "" {
		t.Fatalf("expected snapshot_id from writer_patch")
	}

	rDiff, err := hc.Get(baseURL + "/api/snapshots/diff?id=" + snapID)
	if err != nil {
		t.Fatal(err)
	}
	diffResp, _ := io.ReadAll(rDiff.Body)
	_ = rDiff.Body.Close()
	if rDiff.StatusCode != http.StatusOK || !strings.Contains(string(diffResp), "+1: after visual diff line") {
		t.Fatalf("expected diff payload from /api/snapshots/diff (%d): %s", rDiff.StatusCode, string(diffResp))
	}

	revPayload, _ := json.Marshal(map[string]any{"snapshot_id": snapID})
	rRev, err := hc.Post(baseURL+"/api/revert", "application/json", bytes.NewReader(revPayload))
	if err != nil {
		t.Fatal(err)
	}
	_ = rRev.Body.Close()
	if rRev.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on /api/revert, got %d", rRev.StatusCode)
	}

	rDiff2, err := hc.Get(baseURL + "/api/snapshots/diff?id=" + snapID)
	if err != nil {
		t.Fatal(err)
	}
	diffResp2, _ := io.ReadAll(rDiff2.Body)
	_ = rDiff2.Body.Close()
	if !strings.Contains(string(diffResp2), `"all_at_pre_edit":true`) {
		t.Fatalf("expected all_at_pre_edit=true after revert, got %s", string(diffResp2))
	}
}
