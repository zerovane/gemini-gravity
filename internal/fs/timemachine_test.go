package fs

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gemini-gravity/internal/config"
	"gemini-gravity/internal/policy"
)

func TestTimeMachineVisualDiffAndUndo(t *testing.T) {
	tmp := t.TempDir()
	workDir := filepath.Join(tmp, "workspace")
	snapDir := filepath.Join(tmp, "snapshots")
	auditFile := filepath.Join(tmp, "audit.jsonl")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	noteFile := filepath.Join(workDir, "roadmap.md")
	if err := os.WriteFile(noteFile, []byte("# Roadmap\n- old item\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.AllowedRoots = []string{workDir}
	guard := policy.NewGuard(cfg, auditFile)
	prov := NewProvider(guard, snapDir)
	ctx := context.Background()

	readRes, err := prov.Call(ctx, "fs_read", map[string]any{"path": noteFile})
	if err != nil || readRes.IsError {
		t.Fatalf("fs_read failed: err=%v content=%v", err, readRes.Content)
	}
	hash, _ := readRes.Meta["file_hash"].(string)

	patchRes, err := prov.Call(ctx, "writer_patch", map[string]any{
		"path":       noteFile,
		"file_hash":  hash,
		"old_text":   "- old item",
		"new_text":   "- shipped time machine\n- shipped onboarding wizard",
		"verify_cmd": "true",
	})
	if err != nil || patchRes.IsError {
		t.Fatalf("writer_patch failed: err=%v content=%v", err, patchRes.Content)
	}
	snapID, _ := patchRes.Meta["snapshot_id"].(string)
	if snapID == "" {
		t.Fatalf("expected snapshot_id in meta")
	}

	// Listing via writer_revert carries human-friendly metadata
	listRes, err := prov.Call(ctx, "writer_revert", map[string]any{"limit": 10})
	if err != nil || listRes.IsError {
		t.Fatalf("writer_revert list failed: err=%v content=%v", err, listRes.Content)
	}
	rawSnaps, _ := json.Marshal(listRes.Meta["snapshots"])
	if !strings.Contains(string(rawSnaps), `"primary_file":"roadmap.md"`) || !strings.Contains(string(rawSnaps), `"verify_passed":true`) {
		t.Fatalf("expected human metadata in snapshot list, got %s", string(rawSnaps))
	}

	// InspectSnapshotDiff before undo
	diffBefore, err := prov.InspectSnapshotDiff(snapID)
	if err != nil {
		t.Fatalf("InspectSnapshotDiff error: %v", err)
	}
	if diffBefore["all_at_pre_edit"] != false {
		t.Fatalf("expected all_at_pre_edit=false before revert, got %+v", diffBefore)
	}
	diffJSON, _ := json.Marshal(diffBefore)
	if !strings.Contains(string(diffJSON), "-2: - old item") || !strings.Contains(string(diffJSON), "+2: - shipped time machine") {
		t.Fatalf("expected unified diff lines in InspectSnapshotDiff, got %s", string(diffJSON))
	}

	// Revert and confirm InspectSnapshotDiff reports all_at_pre_edit=true
	revRes, err := prov.Call(ctx, "writer_revert", map[string]any{"snapshot_id": snapID})
	if err != nil || revRes.IsError {
		t.Fatalf("writer_revert undo failed: err=%v content=%v", err, revRes.Content)
	}
	diffAfter, err := prov.InspectSnapshotDiff(snapID)
	if err != nil {
		t.Fatalf("InspectSnapshotDiff after revert error: %v", err)
	}
	if diffAfter["all_at_pre_edit"] != true {
		t.Fatalf("expected all_at_pre_edit=true after revert, got %+v", diffAfter)
	}

	// Multi-file transactional batch snapshot diff & undo
	readRes2, err := prov.Call(ctx, "fs_read", map[string]any{"path": noteFile})
	if err != nil {
		t.Fatal(err)
	}
	hash2, _ := readRes2.Meta["file_hash"].(string)
	newPath := filepath.Join(workDir, "summary.txt")
	batchSpec, _ := json.Marshal([]map[string]any{
		{"path": noteFile, "file_hash": hash2, "old_text": "- old item", "new_text": "- batch item"},
		{"path": newPath, "create": true, "new_text": "created summary\n"},
	})
	batchRes, err := prov.Call(ctx, "writer_patch", map[string]any{"files_json": string(batchSpec)})
	if err != nil || batchRes.IsError {
		t.Fatalf("batch writer_patch failed: err=%v content=%v", err, batchRes.Content)
	}
	batchSnapID, _ := batchRes.Meta["snapshot_id"].(string)
	batchDiff, err := prov.InspectSnapshotDiff(batchSnapID)
	if err != nil {
		t.Fatal(err)
	}
	if batchDiff["file_count"] != 2 {
		t.Fatalf("expected file_count=2, got %+v", batchDiff)
	}
	_, _ = prov.Call(ctx, "writer_revert", map[string]any{"snapshot_id": batchSnapID})
	if _, stErr := os.Stat(newPath); !os.IsNotExist(stErr) {
		t.Fatalf("expected created file %s removed on batch revert", newPath)
	}
}
