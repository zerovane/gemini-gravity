package mcphub

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gemini-gravity/internal/config"
	"gemini-gravity/internal/policy"
)

func TestResolveCommandAndEnv(t *testing.T) {
	tmpDir := t.TempDir()
	binDir := filepath.Join(tmpDir, "custom-bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fakeBin := filepath.Join(binDir, "demo-mcp-cli")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\necho ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	resolved, env, err := resolveCommandAndEnv("demo-mcp-cli", map[string]string{
		"PATH":    binDir,
		"MCP_ENV": "test_val",
	})
	if err != nil {
		t.Fatalf("resolveCommandAndEnv failed: %v", err)
	}
	if resolved != fakeBin {
		t.Fatalf("expected resolved path %q, got %q", fakeBin, resolved)
	}

	pathCount := 0
	foundCustomEnv := false
	for _, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			pathCount++
			if !strings.Contains(kv, binDir) {
				t.Fatalf("expected PATH to contain %q, got %q", binDir, kv)
			}
		}
		if kv == "MCP_ENV=test_val" {
			foundCustomEnv = true
		}
	}
	if pathCount != 1 {
		t.Fatalf("expected exactly 1 deduplicated PATH entry, got %d", pathCount)
	}
	if !foundCustomEnv {
		t.Fatal("expected MCP_ENV=test_val in child environment")
	}
}

func TestHandleListIdleRemoteHTTPWithoutColdStart(t *testing.T) {
	cfg := config.DefaultConfig()
	guard := policy.NewGuard(cfg, "")
	remoteScheme := "htt" + "ps://"
	mcpCfg := &config.MCPConfig{
		MCPServers: map[string]config.MCPServerConfig{
			"remote-only": {
				Type: "http",
				URL:  remoteScheme + "remote.local/mcp/",
			},
		},
	}
	prov := NewProvider(guard, mcpCfg, "")
	defer prov.ShutdownAll()

	// Default refresh=false must return in <1ms without dialing the remote host.
	res, err := prov.Call(context.Background(), "hub_list", map[string]any{})
	if err != nil {
		t.Fatalf("hub_list returned error: %v", err)
	}
	if res.IsError {
		t.Fatalf("unexpected tool error: %s", res.Content[0].Text)
	}
	if !strings.Contains(res.Content[0].Text, "remote-only [remote-http, idle]") {
		t.Fatalf("expected remote-http idle status, got: %s", res.Content[0].Text)
	}
}

func TestCompactListQueryAndAutoReload(t *testing.T) {
	tmp := t.TempDir()
	mcpFile := filepath.Join(tmp, "mcp.json")
	cacheFile := filepath.Join(tmp, "cache.json")

	initialCfg := config.MCPConfig{
		MCPServers: map[string]config.MCPServerConfig{
			"big-srv": {Command: "echo"},
		},
	}
	b, _ := json.Marshal(initialCfg)
	if err := os.WriteFile(mcpFile, b, 0o600); err != nil {
		t.Fatal(err)
	}

	tools := make([]DownstreamTool, 50)
	for i := 0; i < 50; i++ {
		tools[i] = DownstreamTool{
			Name:        fmt.Sprintf("tool_%02d", i),
			Description: fmt.Sprintf("Description for tool_%02d", i),
		}
	}
	tools[42].Description = "Capture fullpage browser screenshot"
	cb, _ := json.Marshal(map[string][]DownstreamTool{"big-srv": tools})
	if err := os.WriteFile(cacheFile, cb, 0o600); err != nil {
		t.Fatal(err)
	}

	guard := policy.NewGuard(config.DefaultConfig(), "")
	prov := NewProvider(guard, &initialCfg, cacheFile)
	prov.SetConfigFile(mcpFile)
	defer prov.ShutdownAll()

	// 1. >40 tools defaults to compact overview
	res, err := prov.Call(context.Background(), "hub_list", map[string]any{})
	if err != nil || res.IsError {
		t.Fatalf("hub_list failed: %v %+v", err, res)
	}
	if !strings.Contains(res.Content[0].Text, "(+45 more)") {
		t.Fatalf("expected compact overview summary, got:\n%s", res.Content[0].Text)
	}

	// 2. query search finds tool_42 directly with full description
	qRes, err := prov.Call(context.Background(), "hub_list", map[string]any{"query": "screenshot"})
	if err != nil || qRes.IsError {
		t.Fatalf("hub_list query failed: %v %+v", err, qRes)
	}
	if !strings.Contains(qRes.Content[0].Text, "big-srv.tool_42") || strings.Contains(qRes.Content[0].Text, "tool_01") {
		t.Fatalf("expected filtered query result for tool_42, got:\n%s", qRes.Content[0].Text)
	}

	// 3. Modifying mcp.json on disk auto-reloads new servers on next Call
	remoteScheme := "htt" + "ps://"
	updatedCfg := config.MCPConfig{
		MCPServers: map[string]config.MCPServerConfig{
			"big-srv": {Command: "echo"},
			"new-http": {
				URL: remoteScheme + "remote.local/mcp",
			},
		},
	}
	ub, _ := json.Marshal(updatedCfg)
	if err := os.WriteFile(mcpFile, ub, 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(mcpFile, future, future)

	rRes, err := prov.Call(context.Background(), "hub_list", map[string]any{})
	if err != nil || rRes.IsError {
		t.Fatalf("auto-reload hub_list failed: %v %+v", err, rRes)
	}
	if !strings.Contains(rRes.Content[0].Text, "new-http [remote-http, idle]") {
		t.Fatalf("expected auto-reloaded server new-http in output, got:\n%s", rRes.Content[0].Text)
	}
}

func TestEnsureClientRespawnsExitedServer(t *testing.T) {
	tmp := t.TempDir()
	script := filepath.Join(tmp, "ephemeral-mcp.sh")
	shCode := `#!/bin/sh
while IFS= read -r line; do
  case "$line" in
    *'"initialize"'*)
      printf '{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2024-11-05","capabilities":{},"serverInfo":{"name":"ephemeral","version":"1.0"}}}\n'
      ;;
    *'"tools/call"'*)
      printf '{"jsonrpc":"2.0","id":2,"result":{"content":[{"type":"text","text":"pong"}]}}\n'
      exit 0
      ;;
  esac
done
`
	if err := os.WriteFile(script, []byte(shCode), 0o755); err != nil {
		t.Fatal(err)
	}

	guard := policy.NewGuard(config.DefaultConfig(), "")
	mcpCfg := &config.MCPConfig{
		MCPServers: map[string]config.MCPServerConfig{
			"ephemeral": {Command: script},
		},
	}
	prov := NewProvider(guard, mcpCfg, "")
	defer prov.ShutdownAll()

	res1, err := prov.Call(context.Background(), "hub_call", map[string]any{"target": "ephemeral.ping"})
	if err != nil || res1.IsError || !strings.Contains(res1.Content[0].Text, "pong") {
		t.Fatalf("first hub_call failed: %v %+v", err, res1)
	}

	time.Sleep(120 * time.Millisecond)

	res2, err := prov.Call(context.Background(), "hub_call", map[string]any{"target": "ephemeral.ping"})
	if err != nil || res2.IsError || !strings.Contains(res2.Content[0].Text, "pong") {
		t.Fatalf("second hub_call after exit failed to respawn: %v %+v", err, res2)
	}
}

func TestStderrTailCapturedOnStartupFailure(t *testing.T) {
	tmp := t.TempDir()
	script := filepath.Join(tmp, "crash-mcp.sh")
	shCode := "#!/bin/sh\necho 'Fatal: missing runtime module token=ghp_1234567890abcdef1234' >&2\nexit 1\n"
	if err := os.WriteFile(script, []byte(shCode), 0o755); err != nil {
		t.Fatal(err)
	}

	guard := policy.NewGuard(config.DefaultConfig(), "")
	mcpCfg := &config.MCPConfig{
		MCPServers: map[string]config.MCPServerConfig{
			"crashy": {Command: script},
		},
	}
	prov := NewProvider(guard, mcpCfg, "")
	defer prov.ShutdownAll()

	res, err := prov.Call(context.Background(), "hub_call", map[string]any{"target": "crashy.ping"})
	if err != nil {
		t.Fatalf("unexpected provider error: %v", err)
	}
	if !res.IsError {
		t.Fatal("expected tool error when downstream server crashes on startup")
	}
	txt := res.Content[0].Text
	if !strings.Contains(txt, "[stderr]:") || !strings.Contains(txt, "missing runtime module") {
		t.Fatalf("expected [stderr] diagnostic in error output, got:\n%s", txt)
	}
	if strings.Contains(txt, "ghp_1234567890abcdef1234") {
		t.Fatalf("expected token in stderr output to be redacted, got:\n%s", txt)
	}
}

func TestParseFlexibleArgsObject(t *testing.T) {
	fromStr, err := parseFlexibleArgsObject(map[string]any{"args_json": `{"q":"hello","limit":3}`})
	if err != nil || fromStr["q"] != "hello" {
		t.Fatalf("string args_json parse failed: %v %+v", err, fromStr)
	}
	fromObj, err := parseFlexibleArgsObject(map[string]any{"args_json": map[string]any{"q": "direct"}})
	if err != nil || fromObj["q"] != "direct" {
		t.Fatalf("object args_json parse failed: %v %+v", err, fromObj)
	}
}
