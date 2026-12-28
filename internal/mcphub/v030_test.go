package mcphub

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"gemini-gravity/internal/config"
	"gemini-gravity/internal/policy"
)

func TestHubListAutoInlineSchemaAndCallErrorSchemaHint(t *testing.T) {
	tmp := t.TempDir()
	cacheFile := filepath.Join(tmp, "mcp_tools.json")
	cfg := config.DefaultConfig()
	guard := policy.NewGuard(cfg, "")
	remoteScheme := "htt" + "ps://"
	mcpCfg := &config.MCPConfig{
		MCPServers: map[string]config.MCPServerConfig{
			"gh": {
				Type: "http",
				URL:  remoteScheme + "invalid.example.test/mcp",
			},
		},
	}
	prov := NewProvider(guard, mcpCfg, cacheFile)
	defer prov.ShutdownAll()

	// Seed cached tools with inputSchema.
	prov.mu.Lock()
	prov.cache["gh"] = []DownstreamTool{
		{
			Name:        "get_issue",
			Description: "Fetch a GitHub issue by number",
			InputSchema: map[string]any{
				"type":     "object",
				"required": []string{"owner", "repo", "issue_number"},
				"properties": map[string]any{
					"owner":        map[string]any{"type": "string", "description": "Repo owner"},
					"repo":         map[string]any{"type": "string", "description": "Repo name"},
					"issue_number": map[string]any{"type": "integer", "description": "Issue number"},
				},
			},
		},
		{
			Name:        "list_pulls",
			Description: "List pull requests",
			InputSchema: map[string]any{"type": "object"},
		},
	}
	prov.mu.Unlock()

	// 1. hub_list with query matching <=5 tools automatically inlines inputSchema and records steps_saved=1.
	lRes, err := prov.Call(context.Background(), "hub_list", map[string]any{"query": "get_issue"})
	if err != nil || lRes.IsError {
		t.Fatalf("hub_list query failed: %v %+v", err, lRes)
	}
	if !strings.Contains(lRes.Content[0].Text, "inputSchema:") || !strings.Contains(lRes.Content[0].Text, "issue_number") {
		t.Fatalf("expected inlined inputSchema in hub_list output, got:\n%s", lRes.Content[0].Text)
	}
	if lRes.Meta["schemas_inlined"] != true || lRes.Meta["steps_saved"] != 1 {
		t.Fatalf("expected schemas_inlined=true and steps_saved=1, got: %+v", lRes.Meta)
	}

	// 2. hub_call with malformed args_json automatically appends cached inputSchema hint.
	cRes, err := prov.Call(context.Background(), "hub_call", map[string]any{
		"target":    "gh.get_issue",
		"args_json": "{bad_json",
	})
	if err != nil || !cRes.IsError {
		t.Fatalf("expected malformed args_json error, got: %v %+v", err, cRes)
	}
	if !strings.Contains(cRes.Content[0].Text, "[cached inputSchema for gh.get_issue]") || !strings.Contains(cRes.Content[0].Text, "issue_number") {
		t.Fatalf("expected cached inputSchema hint on hub_call error, got:\n%s", cRes.Content[0].Text)
	}
}
