package mcphub

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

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

func TestHandleListSkipsRemoteHTTPServer(t *testing.T) {
	cfg := config.DefaultConfig()
	guard := policy.NewGuard(cfg, "")
	mcpCfg := &config.MCPConfig{
		MCPServers: map[string]config.MCPServerConfig{
			"remote-only": {
				URL: "https://example.com/mcp/",
			},
		},
	}
	prov := NewProvider(guard, mcpCfg, "")
	defer prov.ShutdownAll()

	res, err := prov.Call(context.Background(), "hub_list", map[string]any{"refresh": true})
	if err != nil {
		t.Fatalf("hub_list returned error: %v", err)
	}
	if res.IsError {
		t.Fatalf("unexpected tool error: %s", res.Content[0].Text)
	}
	if !strings.Contains(res.Content[0].Text, "remote-only [remote-http]") {
		t.Fatalf("expected remote-http skip notice, got: %s", res.Content[0].Text)
	}
}
