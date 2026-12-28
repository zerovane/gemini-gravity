package fs

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gemini-gravity/internal/config"
	"gemini-gravity/internal/policy"
)

func newTestFSProvider(t *testing.T) (*Provider, string) {
	t.Helper()
	root := t.TempDir()
	realRoot, err := filepath.EvalSymlinks(root)
	if err == nil {
		root = realRoot
	}
	snaps := filepath.Join(t.TempDir(), "snapshots")
	cfg := config.DefaultConfig()
	cfg.AllowedRoots = []string{root}
	guard := policy.NewGuard(cfg, "")
	return NewProvider(guard, snaps), root
}

func TestSearchHiddenContextAndSmartCase(t *testing.T) {
	prov, root := newTestFSProvider(t)
	ctx := context.Background()

	ghDir := filepath.Join(root, ".github", "workflows")
	gitDir := filepath.Join(root, ".git")
	srcDir := filepath.Join(root, "src")
	for _, d := range []string{ghDir, gitDir, srcDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(ghDir, "ci.yml"), []byte("name: CI\non: push\njobs:\n  build_target: macos\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "config"), []byte("build_target = secret_git_internal\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "app.go"), []byte("package app\n// Build_Target marker\nfunc Run() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Lowercase query uses smart-case (matches both build_target and Build_Target), includes .github, skips .git, and emits context lines.
	res, err := prov.Call(ctx, "fs_search", map[string]any{
		"path":          root,
		"query":         "build_target",
		"context_lines": 1,
	})
	if err != nil || res.IsError {
		t.Fatalf("fs_search failed: %v %+v", err, res)
	}
	txt := res.Content[0].Text
	if !strings.Contains(txt, "ci.yml") || !strings.Contains(txt, "app.go") {
		t.Fatalf("expected matches in both .github/workflows/ci.yml and src/app.go, got:\n%s", txt)
	}
	if strings.Contains(txt, "secret_git_internal") {
		t.Fatalf("expected .git directory to be excluded, got:\n%s", txt)
	}
	if !strings.Contains(txt, "jobs:") || !strings.Contains(txt, "func Run()") {
		t.Fatalf("expected 1 context line around matches, got:\n%s", txt)
	}

	// 2. Uppercase query triggers smart-case exact case matching.
	resCase, err := prov.Call(ctx, "fs_search", map[string]any{
		"path":  root,
		"query": "Build_Target",
	})
	if err != nil || resCase.IsError {
		t.Fatalf("smart-case fs_search failed: %v %+v", err, resCase)
	}
	if strings.Contains(resCase.Content[0].Text, "ci.yml") || !strings.Contains(resCase.Content[0].Text, "app.go") {
		t.Fatalf("expected uppercase query to match only app.go, got:\n%s", resCase.Content[0].Text)
	}

	// 3. Unclosed parenthesis literal query ("Run(") auto-falls back to fixed-strings instead of rg regex parse error.
	resLit, err := prov.Call(ctx, "fs_search", map[string]any{
		"path":  root,
		"query": "Run(",
	})
	if err != nil || resLit.IsError || !strings.Contains(resLit.Content[0].Text, "func Run()") {
		t.Fatalf("expected literal fallback match for 'Run(', got: %v %+v", err, resLit)
	}
}

func TestReadBinaryAndDirectoryGuards(t *testing.T) {
	prov, root := newTestFSProvider(t)
	ctx := context.Background()

	// Directory guard
	dirRes, err := prov.Call(ctx, "fs_read", map[string]any{"path": root})
	if err != nil || !dirRes.IsError || !strings.Contains(dirRes.Content[0].Text, "use list_dir") {
		t.Fatalf("expected directory guard error, got: %v %+v", err, dirRes)
	}

	// Binary NUL guard
	binPath := filepath.Join(root, "sample.bin")
	if err := os.WriteFile(binPath, []byte{'S', 'Q', 'L', 'i', 't', 'e', 0x00, 0x01, 0x02}, 0o644); err != nil {
		t.Fatal(err)
	}
	binRes, err := prov.Call(ctx, "fs_read", map[string]any{"path": binPath})
	if err != nil || binRes.IsError {
		t.Fatalf("unexpected error on binary fs_read: %v %+v", err, binRes)
	}
	if isBin, _ := binRes.Meta["binary"].(bool); !isBin || !strings.Contains(binRes.Content[0].Text, "binary file") {
		t.Fatalf("expected binary file detection, got: %+v", binRes)
	}
}

func TestPatchMultiHunkCRLFClosestHintAndSnapshotList(t *testing.T) {
	prov, root := newTestFSProvider(t)
	ctx := context.Background()

	// 1. Multi-hunk localized diff + native array edits_json
	var lines []string
	for i := 1; i <= 50; i++ {
		lines = append(lines, fmt.Sprintf("line_%02d = %d", i, i))
	}
	target := filepath.Join(root, "multi.txt")
	if err := os.WriteFile(target, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	readRes, _ := prov.Call(ctx, "fs_read", map[string]any{"path": target, "start_line": 1, "end_line": 10})
	hash1, _ := readRes.Meta["file_hash"].(string)

	patchRes, err := prov.Call(ctx, "writer_patch", map[string]any{
		"path":      target,
		"file_hash": hash1,
		"edits_json": []any{
			map[string]any{"old_text": "line_03 = 3", "new_text": "line_03 = 300"},
			map[string]any{"old_text": "line_48 = 48", "new_text": "line_48 = 4800"},
		},
	})
	if err != nil || patchRes.IsError {
		t.Fatalf("multi-hunk patch failed: %v %+v", err, patchRes)
	}
	diffOut := patchRes.Content[0].Text
	if !strings.Contains(diffOut, "-3: line_03 = 3") || !strings.Contains(diffOut, "-48: line_48 = 48") {
		t.Fatalf("expected both localized hunks in diff output, got:\n%s", diffOut)
	}
	if strings.Contains(diffOut, "line_25 = 25") {
		t.Fatalf("expected untouched middle lines to be omitted from multi-hunk diff, got:\n%s", diffOut)
	}

	// 2. Closest-line diagnostic hint on mismatched old_text
	hash2, _ := patchRes.Meta["new_file_hash"].(string)
	missRes, _ := prov.Call(ctx, "writer_patch", map[string]any{
		"path":      target,
		"file_hash": hash2,
		"old_text":  "line_25 = 25\nwrong_second_line",
		"new_text":  "replaced",
	})
	if !missRes.IsError || !strings.Contains(missRes.Content[0].Text, "closest match near line 25") {
		t.Fatalf("expected closest match near line 25 hint, got:\n%s", missRes.Content[0].Text)
	}

	// 3. CRLF preservation when patched with LF input
	crlfPath := filepath.Join(root, "win.txt")
	if err := os.WriteFile(crlfPath, []byte("alpha\r\nbeta\r\ngamma\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rCRLF, _ := prov.Call(ctx, "fs_read", map[string]any{"path": crlfPath})
	hCRLF, _ := rCRLF.Meta["file_hash"].(string)
	pCRLF, err := prov.Call(ctx, "writer_patch", map[string]any{
		"path":      crlfPath,
		"file_hash": hCRLF,
		"old_text":  "alpha\nbeta",
		"new_text":  "alpha\nbeta_updated",
	})
	if err != nil || pCRLF.IsError {
		t.Fatalf("CRLF patch with LF input failed: %v %+v", err, pCRLF)
	}
	updatedBytes, _ := os.ReadFile(crlfPath)
	if string(updatedBytes) != "alpha\r\nbeta_updated\r\ngamma\r\n" {
		t.Fatalf("expected CRLF line endings preserved, got %q", string(updatedBytes))
	}

	// 4. Snapshot listing when snapshot_id is omitted + revert
	listRes, err := prov.Call(ctx, "writer_revert", map[string]any{"path": target})
	if err != nil || listRes.IsError {
		t.Fatalf("writer_revert snapshot listing failed: %v %+v", err, listRes)
	}
	snapID, _ := patchRes.Meta["snapshot_id"].(string)
	if !strings.Contains(listRes.Content[0].Text, snapID) {
		t.Fatalf("expected snapshot %s in listing, got:\n%s", snapID, listRes.Content[0].Text)
	}
	revRes, err := prov.Call(ctx, "writer_revert", map[string]any{"snapshot_id": snapID})
	if err != nil || revRes.IsError {
		t.Fatalf("writer_revert restore failed: %v %+v", err, revRes)
	}
}

func TestGitStatusDiffTargetAndStatOnly(t *testing.T) {
	prov, root := newTestFSProvider(t)
	ctx := context.Background()

	runGit := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
		}
	}

	runGit("init")
	fileA := filepath.Join(root, "a.txt")
	fileB := filepath.Join(root, "b.txt")
	_ = os.WriteFile(fileA, []byte("hello A\n"), 0o644)
	_ = os.WriteFile(fileB, []byte("hello B\n"), 0o644)
	runGit("add", "a.txt", "b.txt")
	runGit("commit", "-m", "init")

	_ = os.WriteFile(fileA, []byte("hello A modified\n"), 0o644)
	_ = os.WriteFile(fileB, []byte("hello B modified\n"), 0o644)

	// Scoped target diff
	resTarget, err := prov.Call(ctx, "git_status_diff", map[string]any{
		"path":   root,
		"target": "a.txt",
	})
	if err != nil || resTarget.IsError {
		t.Fatalf("git_status_diff target failed: %v %+v", err, resTarget)
	}
	if !strings.Contains(resTarget.Content[0].Text, "hello A modified") || strings.Contains(resTarget.Content[0].Text, "hello B modified") {
		t.Fatalf("expected diff scoped only to a.txt, got:\n%s", resTarget.Content[0].Text)
	}

	// Direct file path in path argument + stat_only
	resStat, err := prov.Call(ctx, "git_status_diff", map[string]any{
		"path":      fileB,
		"stat_only": true,
	})
	if err != nil || resStat.IsError {
		t.Fatalf("git_status_diff file path + stat_only failed: %v %+v", err, resStat)
	}
	if !strings.Contains(resStat.Content[0].Text, "git diff --stat") || !strings.Contains(resStat.Content[0].Text, "b.txt") {
		t.Fatalf("expected --stat summary for b.txt, got:\n%s", resStat.Content[0].Text)
	}
}
