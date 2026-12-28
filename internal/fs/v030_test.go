package fs

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSearchInlineFileHashDirectPatchAndVerifyRollback(t *testing.T) {
	prov, root := newBatchTestProvider(t)
	ctx := context.Background()

	f1 := filepath.Join(root, "task-2-service.go")
	orig := "package svc\n\nfunc Compute() int {\n\treturn 41\n}\n"
	if err := os.WriteFile(f1, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	if realF1, err := filepath.EvalSymlinks(f1); err == nil {
		f1 = realF1
	}

	// 1. fs_search must return inline [file_hashes] and Meta["file_hashes"] so fs_read can be skipped.
	sRes, err := prov.Call(ctx, "fs_search", map[string]any{
		"path":          root,
		"query":         "return 41",
		"context_lines": 2,
	})
	if err != nil || sRes.IsError {
		t.Fatalf("fs_search failed: err=%v res=%+v", err, sRes)
	}
	if !strings.Contains(sRes.Content[0].Text, "[file_hashes]") {
		t.Fatalf("expected [file_hashes] in fs_search output:\n%s", sRes.Content[0].Text)
	}
	hashMap, ok := sRes.Meta["file_hashes"].(map[string]string)
	if !ok || len(hashMap[f1]) != 12 {
		t.Fatalf("expected 12-char file_hash for %s in Meta, got: %+v", f1, sRes.Meta)
	}
	h1 := hashMap[f1]

	// 2. Policy guard must block forbidden verify_cmd BEFORE mutating disk.
	denyRes, err := prov.Call(ctx, "writer_patch", map[string]any{
		"path":       f1,
		"file_hash":  h1,
		"old_text":   "return 41",
		"new_text":   "return 42",
		"verify_cmd": "sudo echo nope",
	})
	if err != nil || !denyRes.IsError {
		t.Fatalf("expected forbidden verify_cmd to fail, got: %+v", denyRes)
	}
	if diskBytes, _ := os.ReadFile(f1); string(diskBytes) != orig {
		t.Fatalf("file was modified despite forbidden verify_cmd: %q", string(diskBytes))
	}

	// 3. Patch with failing verify_cmd + rollback_on_fail=true must auto-revert disk state.
	failPatch, err := prov.Call(ctx, "writer_patch", map[string]any{
		"path":             f1,
		"file_hash":        h1,
		"old_text":         "return 41",
		"new_text":         "return 999",
		"verify_cmd":       "grep -q 'return 42' " + filepath.Base(f1),
		"rollback_on_fail": true,
	})
	if err != nil || !failPatch.IsError {
		t.Fatalf("expected rollback_on_fail error result, got: err=%v res=%+v", err, failPatch)
	}
	if failPatch.Meta["rolled_back"] != true || failPatch.Meta["steps_saved"] != 2 {
		t.Fatalf("expected rolled_back=true and steps_saved=2, got: %+v", failPatch.Meta)
	}
	if diskBytes, _ := os.ReadFile(f1); string(diskBytes) != orig {
		t.Fatalf("expected original content restored after rollback_on_fail, got: %q", string(diskBytes))
	}

	// 4. Patch directly with hash from fs_search + passing verify_cmd succeeds in 1 step.
	okPatch, err := prov.Call(ctx, "writer_patch", map[string]any{
		"path":       f1,
		"file_hash":  h1,
		"old_text":   "return 41",
		"new_text":   "return 42",
		"verify_cmd": "grep -q 'return 42' " + filepath.Base(f1) + " && echo VERIFY_OK",
	})
	if err != nil || okPatch.IsError {
		t.Fatalf("expected passing verify_cmd patch to succeed, got: err=%v res=%+v", err, okPatch)
	}
	if okPatch.Meta["verify_exit_code"] != 0 || okPatch.Meta["steps_saved"] != 1 || !strings.Contains(okPatch.Content[0].Text, "VERIFY_OK") {
		t.Fatalf("unexpected verify_cmd result: meta=%+v text=%s", okPatch.Meta, okPatch.Content[0].Text)
	}

	// 5. Batch files_json + failing verify_cmd + rollback_on_fail restores all files including newly created ones.
	h1After := okPatch.Meta["new_file_hash"].(string)
	fNew := filepath.Join(root, "created_temp.txt")
	batchSpec, _ := json.Marshal([]map[string]any{
		{"path": f1, "file_hash": h1After, "old_text": "return 42", "new_text": "return 0"},
		{"path": fNew, "create": true, "new_text": "temp"},
	})
	batchFail, err := prov.Call(ctx, "writer_patch", map[string]any{
		"files_json":       string(batchSpec),
		"verify_cmd":       "exit 3",
		"rollback_on_fail": true,
	})
	if err != nil || !batchFail.IsError || batchFail.Meta["rolled_back"] != true {
		t.Fatalf("expected batch rollback_on_fail, got: err=%v res=%+v", err, batchFail)
	}
	if diskBytes, _ := os.ReadFile(f1); !strings.Contains(string(diskBytes), "return 42") {
		t.Fatalf("expected batch f1 rolled back to return 42, got: %q", string(diskBytes))
	}
	if _, stErr := os.Stat(fNew); !os.IsNotExist(stErr) {
		t.Fatalf("expected newly created file %s removed on batch rollback", fNew)
	}
}
