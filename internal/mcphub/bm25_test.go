package mcphub

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gemini-gravity/internal/config"
	"gemini-gravity/internal/policy"
)

func TestHubListTokenizedBM25RankingAndSchemaSearch(t *testing.T) {
	guard := policy.NewGuard(config.DefaultConfig(), "")
	mcpCfg := &config.MCPConfig{
		MCPServers: map[string]config.MCPServerConfig{
			"github":  {Command: "echo"},
			"browser": {Command: "echo"},
			"dbx":     {Command: "echo"},
		},
	}
	prov := NewProvider(guard, mcpCfg, "")
	defer prov.ShutdownAll()

	prov.mu.Lock()
	prov.cache["github"] = []DownstreamTool{
		{
			Name:        "create_issue",
			Description: "Open a new bug report or feature request in a repository",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"owner": map[string]any{"type": "string"},
					"repo":  map[string]any{"type": "string"},
					"title": map[string]any{"type": "string"},
				},
			},
		},
		{
			Name:        "pull_request_read",
			Description: "Fetch diff or review comments",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"pullNumber": map[string]any{"type": "integer", "description": "Target PR number"},
				},
			},
		},
	}
	for i := 0; i < 320; i++ {
		prov.cache["dbx"] = append(prov.cache["dbx"], DownstreamTool{
			Name:        fmt.Sprintf("runSqlQuery_%03d", i),
			Description: "Execute warehouse analytics statement",
		})
	}
	prov.cache["browser"] = []DownstreamTool{
		{
			Name:        "captureFullPageScreenshot",
			Description: "Render current tab into PNG",
		},
	}
	prov.mu.Unlock()

	// 1. Multi-term natural-language query ("create github issue") matches snake_case create_issue (impossible with literal substring!)
	start := time.Now()
	res1, err := prov.Call(context.Background(), "hub_list", map[string]any{"query": "create github issue"})
	elapsed := time.Since(start)
	if err != nil || res1.IsError {
		t.Fatalf("BM25 hub_list failed: %v %+v", err, res1)
	}
	if elapsed > 25*time.Millisecond {
		t.Fatalf("expected sub-millisecond/fast BM25 over 323 tools, took %s", elapsed)
	}
	txt1 := res1.Content[0].Text
	if !strings.Contains(txt1, "github.create_issue") {
		t.Fatalf("expected github.create_issue for multi-word query, got:\n%s", txt1)
	}
	if strings.Contains(txt1, "runSqlQuery_") {
		t.Fatalf("expected unrelated dbx tools filtered out, got:\n%s", txt1)
	}
	if res1.Meta["schemas_inlined"] != true {
		t.Fatalf("expected auto-inlined schema for narrow BM25 hit, got: %+v", res1.Meta)
	}

	// 2. camelCase splitting ("full page screenshot" -> captureFullPageScreenshot)
	res2, err := prov.Call(context.Background(), "hub_list", map[string]any{"query": "full page screenshot"})
	if err != nil || res2.IsError || !strings.Contains(res2.Content[0].Text, "browser.captureFullPageScreenshot") {
		t.Fatalf("expected camelCase BM25 match for captureFullPageScreenshot, got: %v %+v", err, res2)
	}

	// 3. inputSchema parameter-name indexing ("pull number diff" -> pull_request_read via pullNumber property)
	res3, err := prov.Call(context.Background(), "hub_list", map[string]any{"query": "pull number diff"})
	if err != nil || res3.IsError || !strings.Contains(res3.Content[0].Text, "github.pull_request_read") {
		t.Fatalf("expected schema parameter BM25 match for pull_request_read, got: %v %+v", err, res3)
	}
}

func TestExcludeToolsBlocksBeforeSpawningProcess(t *testing.T) {
	tmp := t.TempDir()
	sentinel := filepath.Join(tmp, "spawned.marker")
	script := filepath.Join(tmp, "should-not-run.sh")
	body := "#!/bin/sh\ntouch '" + sentinel + "'\nexit 1\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	guard := policy.NewGuard(config.DefaultConfig(), "")
	mcpCfg := &config.MCPConfig{
		MCPServers: map[string]config.MCPServerConfig{
			"guarded": {
				Command:      script,
				ExcludeTools: []string{"drop_database"},
			},
		},
	}
	prov := NewProvider(guard, mcpCfg, "")
	defer prov.ShutdownAll()

	callRes, err := prov.Call(context.Background(), "hub_call", map[string]any{"target": "guarded.drop_database"})
	if err != nil {
		t.Fatal(err)
	}
	if !callRes.IsError || !strings.Contains(callRes.Content[0].Text, "excluded by mcp.json policy") {
		t.Fatalf("expected excludeTools policy denial, got: %+v", callRes)
	}
	if _, stErr := os.Stat(sentinel); !os.IsNotExist(stErr) {
		t.Fatalf("excluded tool must fail BEFORE spawning downstream stdio process!")
	}
}
