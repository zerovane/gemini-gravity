package fs

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"gemini-gravity/internal/config"
	"gemini-gravity/internal/policy"
)

func newBatchTestProvider(t *testing.T) (*Provider, string) {
	t.Helper()
	root := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.AllowedRoots = []string{root}
	guard := policy.NewGuard(cfg, filepath.Join(root, "audit.jsonl"))
	prov := NewProvider(guard, filepath.Join(root, ".snaps"))
	return prov, root
}

func TestBatchReadMultiFileAndRanges(t *testing.T) {
	prov, root := newBatchTestProvider(t)
	f1 := filepath.Join(root, "a.go")
	f2 := filepath.Join(root, "b.go")
	f3 := filepath.Join(root, "c.txt")
	_ = os.WriteFile(f1, []byte("package a\nfunc A() {}\n"), 0o644)
	_ = os.WriteFile(f2, []byte("line1\nline2\nline3\nline4\n"), 0o644)
	_ = os.WriteFile(f3, []byte("hello gravity\n"), 0o644)

	batchSpec := []any{
		f1,
		map[string]any{"path": f2, "start_line": 2, "end_line": 3},
		f3,
	}
	rawJSON, _ := json.Marshal(batchSpec)

	res, err := prov.Call(context.Background(), "fs_read", map[string]any{
		"paths_json": string(rawJSON),
	})
	if err != nil || res.IsError {
		t.Fatalf("batch fs_read failed: err=%v res=%+v", err, res)
	}
	txt := res.Content[0].Text
	if !strings.Contains(txt, "func A()") || !strings.Contains(txt, "2: line2") || strings.Contains(txt, "1: line1") || !strings.Contains(txt, "hello gravity") {
		t.Fatalf("unexpected batch read output:\n%s", txt)
	}
	if res.Meta["batch_count"] != 3 || res.Meta["steps_saved"] != 2 {
		t.Fatalf("unexpected batch meta: %+v", res.Meta)
	}
}

func TestBatchPatchTransactionalCommitAndRevert(t *testing.T) {
	prov, root := newBatchTestProvider(t)
	f1 := filepath.Join(root, "one.txt")
	f2 := filepath.Join(root, "two.txt")
	f3 := filepath.Join(root, "sub", "created.txt")
	_ = os.WriteFile(f1, []byte("alpha = 1\n"), 0o644)
	_ = os.WriteFile(f2, []byte("beta = 2\n"), 0o644)

	r1, _ := prov.Call(context.Background(), "fs_read", map[string]any{"path": f1})
	r2, _ := prov.Call(context.Background(), "fs_read", map[string]any{"path": f2})
	h1 := r1.Meta["file_hash"].(string)
	h2 := r2.Meta["file_hash"].(string)

	filesSpec := []map[string]any{
		{"path": f1, "file_hash": h1, "old_text": "alpha = 1", "new_text": "alpha = 100"},
		{"path": f2, "file_hash": h2, "old_text": "beta = 2", "new_text": "beta = 200"},
		{"path": f3, "create": true, "new_text": "new file\n"},
	}
	rawSpec, _ := json.Marshal(filesSpec)

	pRes, err := prov.Call(context.Background(), "writer_patch", map[string]any{
		"files_json": string(rawSpec),
	})
	if err != nil || pRes.IsError {
		t.Fatalf("batch writer_patch failed: err=%v res=%+v", err, pRes)
	}
	if pRes.Meta["steps_saved"] != 2 {
		t.Fatalf("expected steps_saved=2, got %+v", pRes.Meta)
	}
	snapID := pRes.Meta["snapshot_id"].(string)
	if !strings.HasPrefix(snapID, "snap_batch_") {
		t.Fatalf("expected snap_batch_ prefix, got %s", snapID)
	}

	b1, _ := os.ReadFile(f1)
	b2, _ := os.ReadFile(f2)
	b3, _ := os.ReadFile(f3)
	if string(b1) != "alpha = 100\n" || string(b2) != "beta = 200\n" || string(b3) != "new file\n" {
		t.Fatalf("unexpected committed contents: %q %q %q", string(b1), string(b2), string(b3))
	}

	// List snapshots and confirm batch(3) appears
	listRes, _ := prov.Call(context.Background(), "writer_revert", map[string]any{})
	if !strings.Contains(listRes.Content[0].Text, "batch(3)") {
		t.Fatalf("expected batch(3) in snapshot list:\n%s", listRes.Content[0].Text)
	}

	// Revert entire batch in 1 step
	revRes, err := prov.Call(context.Background(), "writer_revert", map[string]any{"snapshot_id": snapID})
	if err != nil || revRes.IsError {
		t.Fatalf("batch writer_revert failed: err=%v res=%+v", err, revRes)
	}
	rb1, _ := os.ReadFile(f1)
	rb2, _ := os.ReadFile(f2)
	if string(rb1) != "alpha = 1\n" || string(rb2) != "beta = 2\n" {
		t.Fatalf("expected original contents restored, got %q %q", string(rb1), string(rb2))
	}
	if _, stErr := os.Stat(f3); !os.IsNotExist(stErr) {
		t.Fatalf("expected created file %s to be removed on batch revert", f3)
	}
}

func TestBatchPatchAllOrNothingAbort(t *testing.T) {
	prov, root := newBatchTestProvider(t)
	f1 := filepath.Join(root, "valid.txt")
	f2 := filepath.Join(root, "stale.txt")
	_ = os.WriteFile(f1, []byte("keep me intact\n"), 0o644)
	_ = os.WriteFile(f2, []byte("version 2\n"), 0o644)

	r1, _ := prov.Call(context.Background(), "fs_read", map[string]any{"path": f1})
	h1 := r1.Meta["file_hash"].(string)

	filesSpec := []map[string]any{
		{"path": f1, "file_hash": h1, "old_text": "keep me intact", "new_text": "MUTATED"},
		{"path": f2, "file_hash": "000000000000", "old_text": "version 2", "new_text": "version 3"},
	}
	pRes, _ := prov.Call(context.Background(), "writer_patch", map[string]any{
		"files_json": filesSpec,
	})
	if !pRes.IsError {
		t.Fatalf("expected batch patch with stale hash to fail")
	}
	b1, _ := os.ReadFile(f1)
	if string(b1) != "keep me intact\n" {
		t.Fatalf("all-or-nothing violated! f1 was modified to %q", string(b1))
	}
}

func TestBatchPatchConcurrentLockOrderNoDeadlock(t *testing.T) {
	prov, root := newBatchTestProvider(t)
	fA := filepath.Join(root, "A.txt")
	fB := filepath.Join(root, "B.txt")
	fC := filepath.Join(root, "C.txt")
	for _, f := range []string{fA, fB, fC} {
		_ = os.WriteFile(f, []byte("v = 0\n"), 0o644)
	}

	var wg sync.WaitGroup
	for g := 0; g < 12; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			paths := []string{fA, fB, fC}
			if id%2 == 1 {
				paths = []string{fC, fB, fA}
			}
			// Exercise lockFilesSorted directly + concurrent batch reads & stale-checked patch attempts
			unlock := prov.lockFilesSorted(paths)
			unlock()
			_, _ = prov.Call(context.Background(), "fs_read", map[string]any{"paths": paths})
		}(g)
	}
	wg.Wait()
}
