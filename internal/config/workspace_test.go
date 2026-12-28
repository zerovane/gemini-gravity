package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkspaceAutoDiscoveryAndOnboarding(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	t.Setenv("GEMINI_GRAVITY_HOME", filepath.Join(fakeHome, ".gemini-gravity"))
	t.Setenv("GEMINI_GRAVITY_FALLBACK_DIR", filepath.Join(fakeHome, "fb"))

	// Create developer dirs, Obsidian vault, and opt-in Downloads/Desktop
	for _, rel := range []string{
		"Developer",
		"Code",
		"Downloads",
		"Desktop",
		filepath.Join("Documents", "SecondBrain", ".obsidian"),
		".cursor",
	} {
		if err := os.MkdirAll(filepath.Join(fakeHome, rel), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// External MCP configs with secret env to ensure InspectSetupEnvironment never leaks secrets
	cursorMCP := `{"mcpServers":{"playwright":{"command":"npx","args":["@playwright/mcp"],"env":{"API_SECRET":"TOP_SECRET_TOKEN_999"}}}}`
	if err := os.WriteFile(filepath.Join(fakeHome, ".cursor", "mcp.json"), []byte(cursorMCP), 0o600); err != nil {
		t.Fatal(err)
	}
	claudeMCP := `{"mcpServers":{"github":{"command":"npx","args":["@modelcontextprotocol/server-github"]},"gemini-gravity":{"command":"ggrav"}}}`
	if err := os.WriteFile(filepath.Join(fakeHome, ".claude.json"), []byte(claudeMCP), 0o600); err != nil {
		t.Fatal(err)
	}

	roots := DiscoverDefaultAllowedRoots(fakeHome)
	joined := strings.Join(roots, "|")
	if !strings.Contains(joined, "Documents") || !strings.Contains(joined, "Projects") || !strings.Contains(joined, "Developer") || !strings.Contains(joined, "Code") {
		t.Fatalf("expected Documents, Projects, Developer, Code in discovered roots, got %v", roots)
	}
	if strings.Contains(joined, "Downloads") || strings.Contains(joined, "Desktop") {
		t.Fatalf("Downloads and Desktop must stay opt-in, got %v", roots)
	}

	// TildePath & SuggestAllowTarget across macOS /private symlinks
	resolvedHome, err := filepath.EvalSymlinks(fakeHome)
	if err != nil {
		t.Fatal(err)
	}
	dlFile := filepath.Join(resolvedHome, "Downloads", "2026-q4.csv")
	if got := TildePath(dlFile); got != "~/Downloads/2026-q4.csv" {
		t.Fatalf("TildePath mismatch: got %q", got)
	}
	if sug := SuggestAllowTarget(dlFile); sug != "~/Downloads" {
		t.Fatalf("SuggestAllowTarget mismatch: got %q, want ~/Downloads", sug)
	}

	p := ResolvePaths()
	if err := p.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	env := InspectSetupEnvironment(p, roots)
	if env.SkillPath == "" || !strings.HasSuffix(env.SkillPath, "SKILL.md") {
		t.Fatalf("expected SKILL.md path materialized, got %q", env.SkillPath)
	}
	foundVault := false
	for _, c := range env.Candidates {
		if strings.Contains(c.ShortPath, "SecondBrain") && c.Category == "notes" {
			foundVault = true
		}
	}
	if !foundVault {
		t.Fatalf("expected Obsidian vault SecondBrain in setup candidates: %+v", env.Candidates)
	}

	// ImportExternalMCP merge (must skip self gemini-gravity entry)
	addedCount, _, err := ImportExternalMCP(p, "claude_code", "merge")
	if err != nil {
		t.Fatal(err)
	}
	if addedCount != 1 {
		t.Fatalf("expected 1 external MCP imported (skipping gemini-gravity self entry), got %d", addedCount)
	}
	addedCount2, _, err := ImportExternalMCP(p, "cursor", "merge")
	if err != nil || addedCount2 != 1 {
		t.Fatalf("expected 1 cursor MCP merged, got count=%d err=%v", addedCount2, err)
	}

	// MergeAllowedRoots idempotency across duplicate & tilde inputs
	updatedRoots, added, err := MergeAllowedRoots(p, []string{"~/Downloads", filepath.Join(resolvedHome, "Downloads")})
	if err != nil {
		t.Fatal(err)
	}
	if len(added) != 1 || added[0] != "~/Downloads" {
		t.Fatalf("expected exactly [~/Downloads] added once, got added=%v all=%v", added, updatedRoots)
	}
}
