package bridge_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gemini-gravity/internal/bridge"
	"gemini-gravity/internal/config"
	"gemini-gravity/internal/mcp"
)

func setupTestEnv(t *testing.T) (config.Paths, string, *bridge.Router) {
	t.Helper()
	tmpHome := t.TempDir()
	workspace := filepath.Join(tmpHome, "workspace")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GEMINI_GRAVITY_HOME", filepath.Join(tmpHome, ".gemini-gravity"))
	t.Setenv("GEMINI_GRAVITY_FALLBACK_DIR", filepath.Join(tmpHome, "fallback"))
	paths := config.ResolvePaths()
	if err := paths.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.AllowedRoots = []string{workspace}
	if err := config.SaveConfig(paths.ConfigFile, cfg); err != nil {
		t.Fatal(err)
	}
	mcpCfg := &config.MCPConfig{MCPServers: map[string]config.MCPServerConfig{}}
	router := bridge.NewRouter(paths, cfg, mcpCfg)
	t.Cleanup(router.Shutdown)
	return paths, workspace, router
}

func TestPolicyAndWriterPatchRevert(t *testing.T) {
	_, workspace, router := setupTestEnv(t)
	ctx := context.Background()

	// 1. Create file via writer_patch
	target := filepath.Join(workspace, "hello.txt")
	res := router.CallTool(ctx, "writer_patch", map[string]any{
		"path":     target,
		"create":   true,
		"new_text": "line1\nline2\nline3\n",
	})
	if res.IsError {
		t.Fatalf("create failed: %s", res.Content[0].Text)
	}
	createSnap, _ := res.Meta["snapshot_id"].(string)
	if createSnap == "" {
		t.Fatal("expected snapshot_id on create")
	}

	// 2. Read file to obtain file_hash
	readRes := router.CallTool(ctx, "fs_read", map[string]any{"path": target})
	if readRes.IsError {
		t.Fatalf("read failed: %s", readRes.Content[0].Text)
	}
	fileHash, _ := readRes.Meta["file_hash"].(string)
	if len(fileHash) != 12 {
		t.Fatalf("expected 12-char file_hash, got %q", fileHash)
	}

	// 3. Patch with wrong hash must fail
	badRes := router.CallTool(ctx, "writer_patch", map[string]any{
		"path":      target,
		"file_hash": "000000000000",
		"old_text":  "line2",
		"new_text":  "LINE_TWO",
	})
	if !badRes.IsError || !strings.Contains(badRes.Content[0].Text, "mismatch") {
		t.Fatalf("expected hash mismatch error, got: %+v", badRes)
	}

	// 4. Patch with valid hash succeeds
	patchRes := router.CallTool(ctx, "writer_patch", map[string]any{
		"path":      target,
		"file_hash": fileHash,
		"old_text":  "line2",
		"new_text":  "LINE_TWO",
	})
	if patchRes.IsError {
		t.Fatalf("patch failed: %s", patchRes.Content[0].Text)
	}
	patchSnap, _ := patchRes.Meta["snapshot_id"].(string)

	gotBytes, _ := os.ReadFile(target)
	if !strings.Contains(string(gotBytes), "LINE_TWO") {
		t.Fatalf("expected patched content, got %q", string(gotBytes))
	}

	// 5. Revert patch restores original content
	revRes := router.CallTool(ctx, "writer_revert", map[string]any{"snapshot_id": patchSnap})
	if revRes.IsError {
		t.Fatalf("revert failed: %s", revRes.Content[0].Text)
	}
	restored, _ := os.ReadFile(target)
	if string(restored) != "line1\nline2\nline3\n" {
		t.Fatalf("expected restored content, got %q", string(restored))
	}

	// 6. Security checks: path escape and .env must be blocked
	escRes := router.CallTool(ctx, "fs_read", map[string]any{"path": "/etc/passwd"})
	if !escRes.IsError {
		t.Fatal("expected /etc/passwd to be blocked")
	}
	envRes := router.CallTool(ctx, "writer_patch", map[string]any{
		"path":     filepath.Join(workspace, ".env"),
		"create":   true,
		"new_text": "SECRET=123",
	})
	if !envRes.IsError {
		t.Fatal("expected .env to be blocked by deny_path_patterns")
	}
}

func TestPTYRunWaitAndStop(t *testing.T) {
	_, workspace, router := setupTestEnv(t)
	ctx := context.Background()

	// 1. Short sync command
	res := router.CallTool(ctx, "term_run", map[string]any{
		"command": "echo gravity_ok",
		"cwd":     workspace,
	})
	if res.IsError {
		t.Fatalf("term_run failed: %s", res.Content[0].Text)
	}
	if !strings.Contains(res.Content[0].Text, "gravity_ok") {
		t.Fatalf("expected gravity_ok in output, got: %s", res.Content[0].Text)
	}

	// 2. High-risk command blocked
	blocked := router.CallTool(ctx, "term_run", map[string]any{
		"command": "sudo ls",
		"cwd":     workspace,
	})
	if !blocked.IsError {
		t.Fatal("expected sudo command to be blocked")
	}

	// 3. Background persistent session + incremental cursor wait + STOP
	bg := router.CallTool(ctx, "term_run", map[string]any{
		"command":    "echo started; sleep 10",
		"cwd":        workspace,
		"background": true,
	})
	if bg.IsError {
		t.Fatalf("background term_run failed: %s", bg.Content[0].Text)
	}
	sid, _ := bg.Meta["session_id"].(string)
	if sid == "" {
		t.Fatal("expected session_id")
	}
	stopRes := router.CallTool(ctx, "term_input", map[string]any{
		"session_id": sid,
		"signal":     "STOP",
	})
	if stopRes.IsError {
		t.Fatalf("term_input STOP failed: %s", stopRes.Content[0].Text)
	}
}

func TestUnixSocketDaemonAndMCPStdio(t *testing.T) {
	_, workspace, router := setupTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Use real Unix socket when permitted, or fall back to net.Pipe() inside restricted macOS sandboxes.
	sockPath := filepath.Join("/tmp", "ggrav-test-"+time.Now().Format("150405.000")+".sock")
	t.Cleanup(func() { _ = os.Remove(sockPath) })

	daemon := bridge.NewDaemon(router, sockPath)
	var client *bridge.Client

	if ln, err := net.Listen("unix", sockPath); err == nil {
		go func() {
			_ = daemon.ServeListener(ctx, ln)
		}()
		client = bridge.NewClient(sockPath)
	} else {
		serverConn, clientConn := net.Pipe()
		go daemon.ServeConn(ctx, serverConn)
		client = bridge.NewClientWithConn(clientConn)
	}
	defer client.Close()

	// Feed initialize + tools/list + tools/call into MCP StdioServer
	inBuf := bytes.NewBufferString(
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}` + "\n" +
			`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}` + "\n" +
			`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"fs_tree","arguments":{"path":"` + workspace + `"}}}` + "\n",
	)
	var outBuf bytes.Buffer
	srv := mcp.NewStdioServer(client, inBuf, &outBuf)
	if err := srv.Serve(ctx); err != nil {
		t.Fatalf("stdio serve failed: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(outBuf.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 JSON-RPC responses, got %d:\n%s", len(lines), outBuf.String())
	}
	foundTools := false
	for _, line := range lines {
		var msg map[string]any
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			t.Fatalf("invalid json response: %v", err)
		}
		if id, ok := msg["id"].(float64); ok && int(id) == 2 {
			res := msg["result"].(map[string]any)
			tools := res["tools"].([]any)
			if len(tools) != 12 {
				t.Fatalf("expected 12 MCP tools, got %d", len(tools))
			}
			foundTools = true
		}
	}
	if !foundTools {
		t.Fatal("did not receive tools/list response")
	}
}

func TestMultiHunkWriterPatchAndRevert(t *testing.T) {
	_, workspace, router := setupTestEnv(t)
	ctx := context.Background()

	target := filepath.Join(workspace, "multi.txt")
	res := router.CallTool(ctx, "writer_patch", map[string]any{
		"path":     target,
		"create":   true,
		"new_text": "alpha\nbeta\ngamma\ndelta\n",
	})
	if res.IsError {
		t.Fatalf("create failed: %s", res.Content[0].Text)
	}

	readRes := router.CallTool(ctx, "fs_read", map[string]any{"path": target})
	hash, _ := readRes.Meta["file_hash"].(string)

	patchRes := router.CallTool(ctx, "writer_patch", map[string]any{
		"path":       target,
		"file_hash":  hash,
		"edits_json": `[{"old_text":"alpha","new_text":"ALPHA"},{"old_text":"delta","new_text":"DELTA"}]`,
	})
	if patchRes.IsError {
		t.Fatalf("multi-hunk patch failed: %s", patchRes.Content[0].Text)
	}
	snapID, _ := patchRes.Meta["snapshot_id"].(string)

	got, _ := os.ReadFile(target)
	if string(got) != "ALPHA\nbeta\ngamma\nDELTA\n" {
		t.Fatalf("unexpected patched content: %q", string(got))
	}

	revRes := router.CallTool(ctx, "writer_revert", map[string]any{"snapshot_id": snapID})
	if revRes.IsError {
		t.Fatalf("revert failed: %s", revRes.Content[0].Text)
	}
	restored, _ := os.ReadFile(target)
	if string(restored) != "alpha\nbeta\ngamma\ndelta\n" {
		t.Fatalf("unexpected restored content: %q", string(restored))
	}
}

func TestFIFOFallbackTransportAndSymlinkGuard(t *testing.T) {
	paths, workspace, router := setupTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 1. Symlink directory must be rejected by EnsureSecureFallbackDir.
	symTarget := filepath.Join(t.TempDir(), "real")
	_ = os.MkdirAll(symTarget, 0o700)
	symLink := filepath.Join(t.TempDir(), "symlink-fallback")
	if err := os.Symlink(symTarget, symLink); err != nil {
		t.Fatal(err)
	}
	if err := bridge.EnsureSecureFallbackDir(symLink); err == nil {
		t.Fatal("expected symlink fallback dir to be rejected")
	}

	// 2. Start FIFO fallback server and connect with an unreachable Unix socket path.
	blockedSock := filepath.Join(paths.HomeDir, "unreachable", "blocked.sock")
	daemon := bridge.NewDaemon(router, blockedSock)
	daemon.SetFallbackDir(paths.FallbackDir)
	go func() {
		_ = daemon.ServeFIFO(ctx)
	}()

	wakeFIFO := filepath.Join(paths.FallbackDir, "wake.fifo")
	for i := 0; i < 40; i++ {
		if _, err := os.Lstat(wakeFIFO); err == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	client := bridge.NewClientWithFallback(blockedSock, paths.FallbackDir)
	defer client.Close()

	specs, err := client.ListTools(ctx)
	if err != nil || len(specs) != 12 {
		t.Fatalf("FIFO ListTools failed: err=%v count=%d", err, len(specs))
	}

	res, err := client.CallTool(ctx, "term_run", map[string]any{
		"command": "echo fifo_ok",
		"cwd":     workspace,
	})
	if err != nil || res.IsError || !strings.Contains(res.Content[0].Text, "fifo_ok") {
		t.Fatalf("FIFO CallTool term_run failed: err=%v res=%+v", err, res)
	}
}

func TestConfigAutoReload(t *testing.T) {
	paths, workspace, router := setupTestEnv(t)
	ctx := context.Background()

	extraRoot := filepath.Join(t.TempDir(), "extra-workspace")
	if err := os.MkdirAll(extraRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	// Initially blocked because extraRoot is not in AllowedRoots.
	denied := router.CallTool(ctx, "fs_tree", map[string]any{"path": extraRoot})
	if !denied.IsError {
		t.Fatal("expected extraRoot to be denied before config.json update")
	}

	// Update config.json on disk without calling router.Reload().
	cfg := config.DefaultConfig()
	cfg.AllowedRoots = []string{workspace, extraRoot}
	if err := config.SaveConfig(paths.ConfigFile, cfg); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(paths.ConfigFile, future, future)

	allowed := router.CallTool(ctx, "fs_tree", map[string]any{"path": extraRoot})
	if allowed.IsError {
		t.Fatalf("expected config.json auto-reload to allow extraRoot, got: %s", allowed.Content[0].Text)
	}
}
