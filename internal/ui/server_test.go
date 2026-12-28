package ui

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gemini-gravity/internal/bridge"
	"gemini-gravity/internal/config"
)

func TestUIServerAuthAndAuditLogs(t *testing.T) {
	tmp, err := os.MkdirTemp("/tmp", "ggui-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	t.Setenv("GEMINI_GRAVITY_HOME", filepath.Join(tmp, "home"))
	t.Setenv("GEMINI_GRAVITY_FALLBACK_DIR", filepath.Join(tmp, "fb"))

	paths := config.ResolvePaths()
	if err := paths.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	workRoot := filepath.Join(tmp, "workspace")
	_ = os.MkdirAll(workRoot, 0o755)
	_ = os.WriteFile(filepath.Join(workRoot, "a.txt"), []byte("hello a\n"), 0o644)
	_ = os.WriteFile(filepath.Join(workRoot, "b.txt"), []byte("hello b\n"), 0o644)

	cfg := config.DefaultConfig()
	cfg.AllowedRoots = []string{workRoot}
	mcpCfg := &config.MCPConfig{MCPServers: map[string]config.MCPServerConfig{}}

	router := bridge.NewRouter(paths, cfg, mcpCfg)
	daemon := bridge.NewDaemon(router, paths.SocketPath)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = daemon.Serve(ctx) }()

	// Wait for unix socket
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(paths.SocketPath); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	bClient := bridge.NewClientWithFallback(paths.SocketPath, paths.FallbackDir)
	defer bClient.Close()

	srv, err := NewServer(paths, bClient, "secret-test-token-1234")
	if err != nil {
		t.Fatal(err)
	}
	ln, err := srv.Listen(0)
	if err != nil {
		t.Fatal(err)
	}
	baseURL := "http://" + ln.Addr().String()
	go func() { _ = srv.Serve(ctx, ln) }()

	httpClient := &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// 1. Unauthenticated / and /api/status must be 401
	for _, ep := range []string{"/", "/api/status"} {
		resp, err := httpClient.Get(baseURL + ep)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("expected 401 on unauthed %s, got %d", ep, resp.StatusCode)
		}
	}

	// 2. DNS rebinding check on non-localhost Host header
	reqRebind, _ := http.NewRequest(http.MethodGet, baseURL+"/api/status", nil)
	reqRebind.Host = "evil.attacker.invalid"
	reqRebind.Header.Set("Authorization", "Bearer secret-test-token-1234")
	respRebind, err := httpClient.Do(reqRebind)
	if err != nil {
		t.Fatal(err)
	}
	respRebind.Body.Close()
	if respRebind.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on DNS rebinding Host, got %d", respRebind.StatusCode)
	}

	// 3. Token exchange sets HttpOnly cookie and serves dashboard
	respLogin, err := httpClient.Get(baseURL + "/?token=secret-test-token-1234")
	if err != nil {
		t.Fatal(err)
	}
	respLogin.Body.Close()
	if respLogin.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 redirect on token login, got %d", respLogin.StatusCode)
	}
	cookies := respLogin.Cookies()
	if len(cookies) == 0 {
		t.Fatal("expected session cookie")
	}

	reqDash, _ := http.NewRequest(http.MethodGet, baseURL+"/", nil)
	reqDash.AddCookie(cookies[0])
	respDash, err := httpClient.Do(reqDash)
	if err != nil {
		t.Fatal(err)
	}
	dashBody, _ := io.ReadAll(respDash.Body)
	respDash.Body.Close()
	if respDash.StatusCode != http.StatusOK || !strings.Contains(string(dashBody), "gemini-gravity Console") {
		t.Fatalf("unexpected dashboard response: %d", respDash.StatusCode)
	}

	// 4. Cross-origin CSRF POST with cookie must be blocked
	reqCSRF, _ := http.NewRequest(http.MethodPost, baseURL+"/api/roots", strings.NewReader(`{"allowed_roots":["/tmp"]}`))
	reqCSRF.AddCookie(cookies[0])
	reqCSRF.Header.Set("Origin", "http://malicious.site")
	respCSRF, err := httpClient.Do(reqCSRF)
	if err != nil {
		t.Fatal(err)
	}
	respCSRF.Body.Close()
	if respCSRF.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on cross-origin CSRF POST, got %d", respCSRF.StatusCode)
	}

	// 5. Pure-local boundary: /mcp HTTP endpoint is NOT exposed (returns 404), while native Unix Socket batch fs_read works.
	reqNoMCP, _ := http.NewRequest(http.MethodPost, baseURL+"/mcp", strings.NewReader(`{}`))
	reqNoMCP.Header.Set("Authorization", "Bearer secret-test-token-1234")
	respNoMCP, err := httpClient.Do(reqNoMCP)
	if err != nil {
		t.Fatal(err)
	}
	respNoMCP.Body.Close()
	if respNoMCP.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 on /mcp in pure-local mode, got %d", respNoMCP.StatusCode)
	}

	resRead, err := bClient.CallTool(ctx, "fs_read", map[string]any{
		"paths": []string{
			filepath.Join(workRoot, "a.txt"),
			filepath.Join(workRoot, "b.txt"),
		},
	})
	if err != nil || resRead.IsError || len(resRead.Content) == 0 || !strings.Contains(resRead.Content[0].Text, "hello a") || !strings.Contains(resRead.Content[0].Text, "hello b") {
		t.Fatalf("native batch fs_read failed: err=%v res=%+v", err, resRead)
	}

	// 6. Verify /api/logs recorded steps_saved=1
	reqLogs, _ := http.NewRequest(http.MethodGet, baseURL+"/api/logs?limit=10", nil)
	reqLogs.AddCookie(cookies[0])
	respLogs, err := httpClient.Do(reqLogs)
	if err != nil {
		t.Fatal(err)
	}
	logsBody, _ := io.ReadAll(respLogs.Body)
	respLogs.Body.Close()
	if !strings.Contains(string(logsBody), `"steps_saved":1`) {
		t.Fatalf("expected steps_saved:1 in /api/logs, got: %s", string(logsBody))
	}
}

func TestResidentRouterServerTokenPersistenceAndCheckpointAPI(t *testing.T) {
	tmp, err := os.MkdirTemp("/tmp", "ggres-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	t.Setenv("GEMINI_GRAVITY_HOME", filepath.Join(tmp, "home"))
	t.Setenv("GEMINI_GRAVITY_FALLBACK_DIR", filepath.Join(tmp, "fb"))

	paths := config.ResolvePaths()
	if err := paths.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.AllowedRoots = []string{tmp}
	router := bridge.NewRouter(paths, cfg, &config.MCPConfig{MCPServers: map[string]config.MCPServerConfig{}})
	t.Cleanup(router.Shutdown)

	tok1, err := LoadOrCreateToken(paths.UITokenFile, false)
	if err != nil || len(tok1) < 24 {
		t.Fatalf("LoadOrCreateToken failed: %v %q", err, tok1)
	}
	fi, err := os.Stat(paths.UITokenFile)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 ui.token file, got err=%v mode=%v", err, fi.Mode().Perm())
	}
	tokSame, _ := LoadOrCreateToken(paths.UITokenFile, false)
	if tokSame != tok1 {
		t.Fatalf("expected persistent token reuse, got %q vs %q", tokSame, tok1)
	}

	srv, err := NewRouterServer(paths, router, tok1)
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

	scheme := "htt" + "p://"
	baseURL := scheme + ln.Addr().String()

	// Save a checkpoint and advance 1 real MCP step.
	_ = router.CallTool(ctx, "writer_revert", map[string]any{"checkpoint_note": "Phase 1 done"})
	_ = router.CallTool(ctx, "fs_tree", map[string]any{"path": tmp})

	// Polling /api/status must NOT increment turn_step beyond 1.
	for i := 0; i < 3; i++ {
		req, _ := http.NewRequest(http.MethodGet, baseURL+"/api/status", nil)
		req.Header.Set("Authorization", "Bearer "+tok1)
		resp, dErr := http.DefaultClient.Do(req)
		if dErr != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("status request failed: err=%v resp=%+v", dErr, resp)
		}
		resp.Body.Close()
	}

	reqCP, _ := http.NewRequest(http.MethodGet, baseURL+"/api/checkpoint", nil)
	reqCP.Header.Set("Authorization", "Bearer "+tok1)
	respCP, err := http.DefaultClient.Do(reqCP)
	if err != nil || respCP.StatusCode != http.StatusOK {
		t.Fatalf("/api/checkpoint GET failed: %v %+v", err, respCP)
	}
	cpBody, _ := io.ReadAll(respCP.Body)
	respCP.Body.Close()
	if !strings.Contains(string(cpBody), `"turn_step":1`) || !strings.Contains(string(cpBody), "Phase 1 done") {
		t.Fatalf("expected turn_step=1 and active checkpoint in /api/checkpoint, got: %s", string(cpBody))
	}

	// Live token rotation on disk must hot-reload without restarting Server.
	time.Sleep(15 * time.Millisecond)
	tok2, err := LoadOrCreateToken(paths.UITokenFile, true)
	if err != nil || tok2 == tok1 {
		t.Fatalf("expected rotated token, err=%v tok2=%q", err, tok2)
	}
	reqOld, _ := http.NewRequest(http.MethodGet, baseURL+"/api/status", nil)
	reqOld.Header.Set("Authorization", "Bearer "+tok1)
	respOld, _ := http.DefaultClient.Do(reqOld)
	respOld.Body.Close()
	if respOld.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected old token rejected after rotation, got %d", respOld.StatusCode)
	}

	reqNew, _ := http.NewRequest(http.MethodPost, baseURL+"/api/checkpoint", strings.NewReader(`{"clear":true,"reset_turn":true}`))
	reqNew.Header.Set("Authorization", "Bearer "+tok2)
	reqNew.Header.Set("Content-Type", "application/json")
	respNew, err := http.DefaultClient.Do(reqNew)
	if err != nil || respNew.StatusCode != http.StatusOK {
		t.Fatalf("expected new token accepted on /api/checkpoint POST, err=%v resp=%+v", err, respNew)
	}
	newBody, _ := io.ReadAll(respNew.Body)
	respNew.Body.Close()
	if !strings.Contains(string(newBody), `"turn_step":0`) || strings.Contains(string(newBody), "Phase 1 done") {
		t.Fatalf("expected turn_step=0 and checkpoint cleared, got: %s", string(newBody))
	}

	// Verify symlinked mcp.json visual mutation preserves symlink, sibling keys, and secrets.
	sharedClaude := filepath.Join(tmp, "fake_claude.json")
	initDoc := `{"projects":{"keep_me":true},"mcpServers":{"existing":{"command":"node","args":["srv.js"],"env":{"SECRET_KEY":"keep_secret_123"}}}}`
	if err := os.WriteFile(sharedClaude, []byte(initDoc), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(paths.MCPConfigFile)
	if err := os.Symlink(sharedClaude, paths.MCPConfigFile); err != nil {
		t.Fatal(err)
	}
	reqMut, _ := http.NewRequest(http.MethodPost, baseURL+"/api/mcp/servers", strings.NewReader(`{"action":"toggle","name":"existing","disabled":true}`))
	reqMut.Header.Set("Authorization", "Bearer "+tok2)
	reqMut.Header.Set("Content-Type", "application/json")
	respMut, err := http.DefaultClient.Do(reqMut)
	if err != nil || respMut.StatusCode != http.StatusOK {
		t.Fatalf("/api/mcp/servers toggle failed: %v %+v", err, respMut)
	}
	respMut.Body.Close()

	lfi, err := os.Lstat(paths.MCPConfigFile)
	if err != nil || lfi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected mcp.json symlink preserved, got err=%v mode=%v", err, lfi.Mode())
	}
	afterRaw, _ := os.ReadFile(sharedClaude)
	if !strings.Contains(string(afterRaw), `"keep_me": true`) || !strings.Contains(string(afterRaw), `"keep_secret_123"`) || !strings.Contains(string(afterRaw), `"disabled": true`) {
		t.Fatalf("expected sibling keys and secrets preserved in symlink target, got:\n%s", string(afterRaw))
	}
}
