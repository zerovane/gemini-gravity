package fs

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gemini-gravity/internal/config"
	"gemini-gravity/internal/policy"
)

func TestCodexFuzzyApplyPatchAndFreeformGrammarAndViewImage(t *testing.T) {
	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "ws")
	snapDir := filepath.Join(tmp, "snaps")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.AllowedRoots = []string{workDir}
	guard := policy.NewGuard(cfg, filepath.Join(tmp, "audit.jsonl"))
	prov := NewProvider(guard, snapDir)
	ctx := context.Background()

	// 1. Fuzzy indentation-adaptive apply_patch (file uses tabs, caller passes 2-space indent + trailing space)
	goFile := filepath.Join(workDir, "calc.go")
	origGo := "package calc\n\nfunc Add(a, b int) int {\n\tif a == 0 {\n\t\treturn b\n\t}\n\treturn a + b\n}\n"
	if err := os.WriteFile(goFile, []byte(origGo), 0o644); err != nil {
		t.Fatal(err)
	}

	rRead, err := prov.Call(ctx, "read_file", map[string]any{"path": goFile})
	if err != nil || rRead.IsError {
		t.Fatalf("read_file failed: %v %+v", err, rRead)
	}
	fHash, _ := rRead.Meta["file_hash"].(string)

	// Pass 2-space indented old_text/new_text against tab-indented Go file
	rFuzzy, err := prov.Call(ctx, "apply_patch", map[string]any{
		"path":      goFile,
		"file_hash": fHash,
		"old_text":  "  if a == 0 {   \n    return b\n  }",
		"new_text":  "  if a == 0 {\n    return b + 0\n  }",
	})
	if err != nil || rFuzzy.IsError {
		t.Fatalf("fuzzy apply_patch failed: err=%v res=%+v", err, rFuzzy)
	}
	afterGoBytes, _ := os.ReadFile(goFile)
	if !strings.Contains(string(afterGoBytes), "\tif a == 0 {\n\t\treturn b + 0\n\t}") {
		t.Fatalf("expected tab indentation preserved after fuzzy match, got:\n%q", string(afterGoBytes))
	}

	// 2. Codex Freeform '*** Begin Patch ... *** End Patch' (Add + Update + Delete in 1 transaction + Undo!)
	delTarget := filepath.Join(workDir, "legacy.txt")
	if err := os.WriteFile(delTarget, []byte("legacy content\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	codexPatch := strings.Join([]string{
		"*** Begin Patch",
		"*** Add File: notes/todo.md",
		"+# Tasks",
		"+- ship codex hands",
		"*** Update File: calc.go",
		"@@",
		" \treturn a + b",
		" }",
		"+",
		"+func Mul(a, b int) int { return a * b }",
		"*** Delete File: legacy.txt",
		"*** End Patch",
	}, "\n")

	rFree, err := prov.Call(ctx, "apply_patch", map[string]any{
		"patch":   codexPatch,
		"workdir": workDir,
	})
	if err != nil || rFree.IsError {
		t.Fatalf("Codex freeform apply_patch failed: err=%v content=%v", err, rFree.Content)
	}
	snapID, _ := rFree.Meta["snapshot_id"].(string)
	if snapID == "" {
		t.Fatalf("expected snapshot_id for freeform patch")
	}
	if _, stErr := os.Stat(filepath.Join(workDir, "notes", "todo.md")); stErr != nil {
		t.Fatalf("expected notes/todo.md created: %v", stErr)
	}
	if _, stErr := os.Stat(delTarget); !os.IsNotExist(stErr) {
		t.Fatalf("expected legacy.txt deleted")
	}

	// Undo entire 3-file Codex patch via undo_patch -> restores calc.go, restores deleted legacy.txt, removes notes/todo.md!
	rUndo, err := prov.Call(ctx, "undo_patch", map[string]any{"snapshot_id": snapID})
	if err != nil || rUndo.IsError {
		t.Fatalf("undo_patch failed: err=%v content=%v", err, rUndo.Content)
	}
	if _, stErr := os.Stat(delTarget); stErr != nil {
		t.Fatalf("expected deleted legacy.txt restored by undo_patch: %v", stErr)
	}
	if _, stErr := os.Stat(filepath.Join(workDir, "notes", "todo.md")); !os.IsNotExist(stErr) {
		t.Fatalf("expected added notes/todo.md removed by undo_patch")
	}

	// 3. view_image & read_file multimodal image block
	imgPath := filepath.Join(workDir, "preview.png")
	img := image.NewRGBA(image.Rect(0, 0, 16, 12))
	img.Set(2, 3, color.RGBA{R: 37, G: 99, B: 235, A: 255})
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(imgPath, pngBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	rImg, err := prov.Call(ctx, "view_image", map[string]any{"path": imgPath})
	if err != nil || rImg.IsError {
		t.Fatalf("view_image failed: err=%v res=%+v", err, rImg)
	}
	if len(rImg.Content) != 2 || rImg.Content[1].Type != "image" || rImg.Content[1].MimeType != "image/png" {
		t.Fatalf("expected [text, image/png] content blocks, got %+v", rImg.Content)
	}
	if rImg.Meta["width"] != 16 || rImg.Meta["height"] != 12 {
		t.Fatalf("expected 16x12 dimensions, got %+v", rImg.Meta)
	}

	// Calling read_file on a .png auto-routes to multimodal image block as well
	rAutoImg, err := prov.Call(ctx, "read_file", map[string]any{"path": imgPath})
	if err != nil || rAutoImg.IsError || len(rAutoImg.Content) != 2 || rAutoImg.Content[1].Type != "image" {
		t.Fatalf("expected read_file on .png to return multimodal image block, got %+v", rAutoImg)
	}
}
