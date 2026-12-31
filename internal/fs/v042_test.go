package fs

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gemini-gravity/internal/config"
	"gemini-gravity/internal/policy"
)

func TestApplyPatchLinePrefixStrippingNearestContextAndDryRun(t *testing.T) {
	ws := t.TempDir()
	snaps := filepath.Join(ws, ".snaps")
	target := filepath.Join(ws, "calc.go")
	orig := `package calc

func Alpha() int {
	return 1
}

func ComputeScore(base int, weight int) int {
	adjusted := base * weight
	if adjusted < 0 {
		return 0
	}
	return adjusted + 10
}

func Omega() string {
	return "ok: done"
}
`
	if err := os.WriteFile(target, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.AllowedRoots = []string{ws}
	prov := NewProvider(policy.NewGuard(cfg, ""), snaps)
	ctx := context.Background()

	rRead, err := prov.Call(ctx, "read_file", map[string]any{"path": target})
	if err != nil || rRead.IsError {
		t.Fatalf("read_file failed: %v %+v", err, rRead)
	}
	fHash, _ := rRead.Meta["file_hash"].(string)

	// 1. dry_run: true validates hash & hunk and previews diff without touching disk or creating snapshots.
	rDry, err := prov.Call(ctx, "apply_patch", map[string]any{
		"path":      target,
		"file_hash": fHash,
		"old_text":  "return adjusted + 10",
		"new_text":  "return adjusted + 42",
		"dry_run":   true,
	})
	if err != nil || rDry.IsError {
		t.Fatalf("dry_run apply_patch failed: %v %+v", err, rDry)
	}
	if rDry.Meta["dry_run"] != true || !strings.Contains(rDry.Content[0].Text, "[dry_run: true") {
		t.Fatalf("expected dry_run preview output, got:\n%s", rDry.Content[0].Text)
	}
	diskAfterDry, _ := os.ReadFile(target)
	if string(diskAfterDry) != orig {
		t.Fatalf("dry_run modified file on disk!")
	}
	if entries, _ := os.ReadDir(snaps); len(entries) != 0 {
		t.Fatalf("dry_run should not create snapshot files, found %d", len(entries))
	}

	// 2. Patch miss returns the nearest 6-line numbered context window inline so agent doesn't need a separate read_file!
	rMiss, err := prov.Call(ctx, "apply_patch", map[string]any{
		"path":      target,
		"file_hash": fHash,
		"old_text":  "func ComputeScore(base int, weight int) int {\n\tadjusted := base * 999\n}",
		"new_text":  "func ComputeScore(base int, weight int) int { return 0 }",
	})
	if err != nil || !rMiss.IsError {
		t.Fatalf("expected apply_patch miss error, got: %v %+v", err, rMiss)
	}
	missTxt := rMiss.Content[0].Text
	if !strings.Contains(missTxt, "closest match near line 7") || !strings.Contains(missTxt, "8: \tadjusted := base * weight") {
		t.Fatalf("expected nearest 6-line numbered context window in error, got:\n%s", missTxt)
	}

	// 3. Tier 5 strips accidentally pasted sequential read_file line-number prefixes ("7: ...", "8: ...")!
	rNumbered, err := prov.Call(ctx, "apply_patch", map[string]any{
		"path":      target,
		"file_hash": fHash,
		"old_text":  "7: func ComputeScore(base int, weight int) int {\n8: \tadjusted := base * weight",
		"new_text":  "7: func ComputeScore(base int, weight int) int {\n8: \tadjusted := (base + 1) * weight",
	})
	if err != nil || rNumbered.IsError {
		t.Fatalf("expected line-number-prefixed patch to auto-strip and succeed, got: %v %+v", err, rNumbered)
	}
	diskAfterPatch, _ := os.ReadFile(target)
	if !strings.Contains(string(diskAfterPatch), "adjusted := (base + 1) * weight") || strings.Contains(string(diskAfterPatch), "8: ") {
		t.Fatalf("unexpected patched content:\n%s", string(diskAfterPatch))
	}
}

func TestDatalessCloudPlaceholderFlagDetection(t *testing.T) {
	if !isStatFlagsDataless(0x40000000) || !isStatFlagsDataless(0x40000020) {
		t.Fatalf("expected SF_DATALESS bit (0x40000000) detected as dataless")
	}
	if isStatFlagsDataless(0) || isStatFlagsDataless(0x00000020) {
		t.Fatalf("expected normal st_flags not marked dataless")
	}
	ws := t.TempDir()
	realFile := filepath.Join(ws, "local.txt")
	if err := os.WriteFile(realFile, []byte("local bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(realFile)
	if err != nil {
		t.Fatal(err)
	}
	if isDatalessCloudPlaceholder(fi) {
		t.Fatalf("regular local file should never trigger isDatalessCloudPlaceholder")
	}
}
