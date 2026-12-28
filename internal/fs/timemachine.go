package fs

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gemini-gravity/internal/config"
)

func countDiffLineStats(oldBytes, newBytes []byte) (added int, removed int) {
	if string(oldBytes) == string(newBytes) {
		return 0, 0
	}
	oldStr := strings.ReplaceAll(string(oldBytes), "\r\n", "\n")
	newStr := strings.ReplaceAll(string(newBytes), "\r\n", "\n")
	var oldLines, newLines []string
	if len(oldBytes) > 0 {
		oldLines = strings.Split(strings.TrimSuffix(oldStr, "\n"), "\n")
	}
	if len(newBytes) > 0 {
		newLines = strings.Split(strings.TrimSuffix(newStr, "\n"), "\n")
	}
	prefix := 0
	for prefix < len(oldLines) && prefix < len(newLines) && oldLines[prefix] == newLines[prefix] {
		prefix++
	}
	oldEnd := len(oldLines)
	newEnd := len(newLines)
	for oldEnd > prefix && newEnd > prefix && oldLines[oldEnd-1] == newLines[newEnd-1] {
		oldEnd--
		newEnd--
	}
	ops, ok := myersDiffOps(oldLines[prefix:oldEnd], newLines[prefix:newEnd], prefix, prefix, 500)
	if !ok {
		return newEnd - prefix, oldEnd - prefix
	}
	for _, op := range ops {
		switch op.kind {
		case '+':
			added++
		case '-':
			removed++
		}
	}
	return added, removed
}

func (p *Provider) stampSnapshotVerifyStatus(snapID, verifyCmd string, passed bool) {
	if snapID == "" || strings.Contains(snapID, "/") || strings.Contains(snapID, "..") {
		return
	}
	metaPath := filepath.Join(p.snapshotsDir, snapID+".json")
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		return
	}
	var meta snapshotMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return
	}
	meta.VerifyCmd = verifyCmd
	meta.VerifyPassed = &passed
	if mb, mErr := json.MarshalIndent(meta, "", "  "); mErr == nil {
		_ = atomicWriteFile(metaPath, append(mb, '\n'), 0o600)
	}
}

func (p *Provider) computeDynamicSnapshotStats(meta snapshotMeta) (added int, removed int) {
	if meta.AddedLines > 0 || meta.RemovedLines > 0 {
		return meta.AddedLines, meta.RemovedLines
	}
	if meta.SizeBytes > 256*1024 {
		return 0, 0
	}
	if len(meta.Batch) > 0 {
		for _, it := range meta.Batch {
			var before []byte
			if it.Existed && it.BakFile != "" && !strings.Contains(it.BakFile, "/") && !strings.Contains(it.BakFile, "..") {
				before, _ = os.ReadFile(filepath.Join(p.snapshotsDir, it.BakFile))
			}
			cur, err := os.ReadFile(it.TargetPath)
			if err != nil && it.Existed {
				continue
			}
			if isBinarySample(before) || isBinarySample(cur) {
				continue
			}
			a, r := countDiffLineStats(before, cur)
			added += a
			removed += r
		}
		return added, removed
	}
	var before []byte
	if meta.Existed {
		before, _ = os.ReadFile(filepath.Join(p.snapshotsDir, meta.ID+".bak"))
	}
	cur, err := os.ReadFile(meta.TargetPath)
	if err != nil && meta.Existed {
		return 0, 0
	}
	if isBinarySample(before) || isBinarySample(cur) {
		return 0, 0
	}
	return countDiffLineStats(before, cur)
}

// InspectSnapshotDiff computes a live visual diff comparing the pre-edit backup payload(s)
// of snapID against the current file(s) on disk for the Change Time Machine UI.
func (p *Provider) InspectSnapshotDiff(snapID string) (map[string]any, error) {
	snapID = strings.TrimSpace(snapID)
	if snapID == "" || strings.Contains(snapID, "/") || strings.Contains(snapID, "..") {
		return nil, fmt.Errorf("invalid snapshot_id")
	}
	metaPath := filepath.Join(p.snapshotsDir, snapID+".json")
	metaBytes, err := os.ReadFile(metaPath)
	if err != nil {
		return nil, fmt.Errorf("snapshot not found: %s", snapID)
	}
	var meta snapshotMeta
	if err := json.Unmarshal(metaBytes, &meta); err != nil {
		return nil, fmt.Errorf("corrupt snapshot metadata: %w", err)
	}

	type fileSpec struct {
		targetPath string
		existed    bool
		bakFile    string
	}
	var specs []fileSpec
	if len(meta.Batch) > 0 {
		for _, b := range meta.Batch {
			specs = append(specs, fileSpec{
				targetPath: b.TargetPath,
				existed:    b.Existed,
				bakFile:    b.BakFile,
			})
		}
	} else {
		bak := ""
		if meta.Existed {
			bak = snapID + ".bak"
		}
		specs = append(specs, fileSpec{
			targetPath: meta.TargetPath,
			existed:    meta.Existed,
			bakFile:    bak,
		})
	}

	fileDiffs := make([]map[string]any, 0, len(specs))
	totalAdded := 0
	totalRemoved := 0
	allAtPreEdit := true

	for _, sp := range specs {
		resolved, gErr := p.guard.ResolvePath(sp.targetPath, "")
		if gErr != nil {
			return nil, gErr
		}
		var beforeBytes []byte
		if sp.existed && sp.bakFile != "" {
			if strings.Contains(sp.bakFile, "/") || strings.Contains(sp.bakFile, "..") {
				return nil, fmt.Errorf("invalid backup payload name")
			}
			b, rErr := os.ReadFile(filepath.Join(p.snapshotsDir, sp.bakFile))
			if rErr != nil {
				return nil, fmt.Errorf("snapshot backup payload missing: %w", rErr)
			}
			beforeBytes = b
		}

		curBytes, curErr := os.ReadFile(resolved)
		curExists := curErr == nil

		status := "modified"
		diffText := ""
		added, removed := 0, 0

		switch {
		case !sp.existed && !curExists:
			status = "already_reverted"
			diffText = "(file creation was already undone — file does not exist on disk)\n"
		case !sp.existed && curExists:
			status = "created"
			allAtPreEdit = false
			if isBinarySample(curBytes) {
				diffText = fmt.Sprintf("(created binary file, %d bytes)\n", len(curBytes))
			} else {
				added, removed = countDiffLineStats(nil, curBytes)
				diffText = buildSimpleDiff(resolved, "", string(curBytes))
			}
		case sp.existed && !curExists:
			status = "missing_on_disk"
			allAtPreEdit = false
			if isBinarySample(beforeBytes) {
				diffText = fmt.Sprintf("(file deleted on disk; restoring will recover %d binary bytes)\n", len(beforeBytes))
			} else {
				added, removed = countDiffLineStats(beforeBytes, nil)
				diffText = buildSimpleDiff(resolved, string(beforeBytes), "")
			}
		default:
			if shortHash(beforeBytes) == shortHash(curBytes) && len(beforeBytes) == len(curBytes) {
				status = "already_reverted"
				diffText = "(current file on disk already matches the pre-edit snapshot byte-for-byte)\n"
			} else {
				allAtPreEdit = false
				if isBinarySample(beforeBytes) || isBinarySample(curBytes) {
					diffText = fmt.Sprintf("(binary file changed: %d B -> %d B)\n", len(beforeBytes), len(curBytes))
				} else {
					added, removed = countDiffLineStats(beforeBytes, curBytes)
					diffText = buildSimpleDiff(resolved, string(beforeBytes), string(curBytes))
				}
			}
		}

		totalAdded += added
		totalRemoved += removed
		fileDiffs = append(fileDiffs, map[string]any{
			"short_path":    config.TildePath(resolved),
			"base_name":     filepath.Base(resolved),
			"status":        status,
			"existed":       sp.existed,
			"added_lines":   added,
			"removed_lines": removed,
			"diff":          diffText,
		})
	}

	out := map[string]any{
		"snapshot_id":     snapID,
		"created_at":      meta.CreatedAt,
		"file_count":      len(fileDiffs),
		"total_added":     totalAdded,
		"total_removed":   totalRemoved,
		"all_at_pre_edit": allAtPreEdit,
		"files":           fileDiffs,
	}
	if meta.VerifyCmd != "" {
		out["verify_cmd"] = meta.VerifyCmd
	}
	if meta.VerifyPassed != nil {
		out["verify_passed"] = *meta.VerifyPassed
	}
	return out, nil
}
