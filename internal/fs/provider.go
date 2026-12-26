package fs

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"gemini-gravity/internal/config"
	"gemini-gravity/internal/events"
	"gemini-gravity/internal/policy"
	"gemini-gravity/internal/protocol"
)

var defaultIgnoredDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	"dist":         true,
	"build":        true,
	".next":        true,
	"__pycache__":  true,
	".venv":        true,
	"venv":         true,
	"target":       true,
	".idea":        true,
	".vscode":      true,
}

type treeCacheEntry struct {
	text      string
	expiresAt time.Time
}

type snapshotMeta struct {
	ID         string `json:"id"`
	TargetPath string `json:"target_path"`
	Existed    bool   `json:"existed"`
	CreatedAt  string `json:"created_at"`
	SizeBytes  int64  `json:"size_bytes"`
}

// Provider implements explorer, git diff, safe atomic writer, and snapshot revert tools.
type Provider struct {
	guard        *policy.Guard
	snapshotsDir string
	bus          *events.Bus

	fileLocks sync.Map // map[string]*sync.Mutex
	cacheMu   sync.Mutex
	treeCache map[string]treeCacheEntry
}

func NewProvider(guard *policy.Guard, snapshotsDir string, bus *events.Bus) *Provider {
	return &Provider{
		guard:        guard,
		snapshotsDir: snapshotsDir,
		bus:          bus,
		treeCache:    make(map[string]treeCacheEntry),
	}
}

func (p *Provider) Name() string { return "fs" }

func (p *Provider) ListTools() []protocol.ToolSpec {
	return []protocol.ToolSpec{
		{
			Name:        "fs_tree",
			Description: "List a compact directory tree under an allowed workspace path, skipping build/vendor folders.",
			Lane:        protocol.LaneFast,
			Annotations: protocol.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":        map[string]any{"type": "string", "description": "Directory path to list"},
					"max_depth":   map[string]any{"type": "integer", "description": "Max recursion depth (default 4, max 8)"},
					"max_entries": map[string]any{"type": "integer", "description": "Max entries to return (default 200)"},
				},
				"required": []string{"path"},
			},
		},
		{
			Name:        "fs_search",
			Description: "Search text or regex across files using ripgrep (or native fallback), returning file paths, line numbers, and snippets.",
			Lane:        protocol.LaneSlow,
			Annotations: protocol.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":        map[string]any{"type": "string", "description": "Directory or file path to search"},
					"query":       map[string]any{"type": "string", "description": "Text or regex pattern to search"},
					"glob":        map[string]any{"type": "string", "description": "Optional filename glob filter (e.g. '*.go')"},
					"max_matches": map[string]any{"type": "integer", "description": "Max matches to return (default 50)"},
				},
				"required": []string{"path", "query"},
			},
		},
		{
			Name:        "fs_read",
			Description: "Read a file by 1-indexed line range. Returns numbered lines, total_lines, and file_hash required for safe patching.",
			Lane:        protocol.LaneFast,
			Annotations: protocol.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":       map[string]any{"type": "string", "description": "File path to read"},
					"start_line": map[string]any{"type": "integer", "description": "1-indexed start line (default 1)"},
					"end_line":   map[string]any{"type": "integer", "description": "1-indexed inclusive end line (default start_line + 199)"},
				},
				"required": []string{"path"},
			},
		},
		{
			Name:        "git_status_diff",
			Description: "Return concise git status and unified diff for a workspace directory or file.",
			Lane:        protocol.LaneFast,
			Annotations: protocol.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":   map[string]any{"type": "string", "description": "Repository directory path"},
					"staged": map[string]any{"type": "boolean", "description": "Show staged diff (--cached) instead of working tree"},
				},
				"required": []string{"path"},
			},
		},
		{
			Name:        "writer_patch",
			Description: "Safely create a file or patch an existing file by exact search/replace (single block or multi-hunk edits_json) with file_hash verification, atomic write, and automatic snapshot for instant rollback.",
			Lane:        protocol.LaneFast,
			Annotations: protocol.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: false},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":        map[string]any{"type": "string", "description": "Target file path"},
					"file_hash":   map[string]any{"type": "string", "description": "12-char file_hash from fs_read (required when editing existing file)"},
					"old_text":    map[string]any{"type": "string", "description": "Exact text block to replace (omit when create=true or using edits_json)"},
					"new_text":    map[string]any{"type": "string", "description": "Replacement text (or full file content when create=true)"},
					"edits_json":  map[string]any{"type": "string", "description": "Optional JSON array of [{\"old_text\":\"...\",\"new_text\":\"...\",\"replace_all\":false}] for atomic multi-hunk edits"},
					"create":      map[string]any{"type": "boolean", "description": "Set true to create a new file"},
					"replace_all": map[string]any{"type": "boolean", "description": "Replace all occurrences of old_text instead of requiring unique match"},
				},
				"required": []string{"path"},
			},
		},
		{
			Name:        "writer_revert",
			Description: "Restore a file back to a previous snapshot created by writer_patch.",
			Lane:        protocol.LaneFast,
			Annotations: protocol.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: false},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"snapshot_id": map[string]any{"type": "string", "description": "Snapshot ID returned by writer_patch"},
				},
				"required": []string{"snapshot_id"},
			},
		},
	}
}

func (p *Provider) Call(ctx context.Context, toolName string, args map[string]any) (*protocol.ToolResult, error) {
	switch toolName {
	case "fs_tree":
		return p.handleTree(args)
	case "fs_search":
		return p.handleSearch(ctx, args)
	case "fs_read":
		return p.handleRead(args)
	case "git_status_diff":
		return p.handleGitDiff(ctx, args)
	case "writer_patch":
		return p.handlePatch(args)
	case "writer_revert":
		return p.handleRevert(args)
	default:
		return nil, fmt.Errorf("unknown fs tool: %s", toolName)
	}
}

func (p *Provider) handleTree(args map[string]any) (*protocol.ToolResult, error) {
	rawPath := strArg(args, "path")
	resolved, err := p.guard.ResolvePath(rawPath, "")
	if err != nil {
		return protocol.ErrorResult(err.Error()), nil
	}
	maxDepth := intArg(args, "max_depth", 4)
	if maxDepth < 1 {
		maxDepth = 1
	}
	if maxDepth > 8 {
		maxDepth = 8
	}
	maxEntries := intArg(args, "max_entries", 200)
	if maxEntries < 10 {
		maxEntries = 10
	}
	if maxEntries > 1000 {
		maxEntries = 1000
	}

	cacheKey := fmt.Sprintf("%s|%d|%d", resolved, maxDepth, maxEntries)
	p.cacheMu.Lock()
	if entry, ok := p.treeCache[cacheKey]; ok && time.Now().Before(entry.expiresAt) {
		p.cacheMu.Unlock()
		return protocol.TextResult(entry.text, map[string]any{"cached": true, "path": resolved}), nil
	}
	p.cacheMu.Unlock()

	var sb strings.Builder
	sb.WriteString(resolved + "\n")
	count := 0
	truncated := false

	err = filepath.WalkDir(resolved, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if path == resolved {
			return nil
		}
		rel, err := filepath.Rel(resolved, path)
		if err != nil {
			return nil
		}
		depth := strings.Count(filepath.ToSlash(rel), "/") + 1
		if d.IsDir() && defaultIgnoredDirs[d.Name()] {
			return filepath.SkipDir
		}
		if depth > maxDepth {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if count >= maxEntries {
			truncated = true
			return fs.SkipAll
		}
		indent := strings.Repeat("  ", depth-1)
		name := d.Name()
		if d.IsDir() {
			name += "/"
		}
		sb.WriteString(indent + name + "\n")
		count++
		return nil
	})
	if err != nil {
		return protocol.ErrorResult(fmt.Sprintf("tree walk failed: %v", err)), nil
	}
	if truncated {
		sb.WriteString(fmt.Sprintf("... [capped at %d entries; narrow path or increase max_entries]\n", maxEntries))
	}

	out := sb.String()
	p.cacheMu.Lock()
	p.treeCache[cacheKey] = treeCacheEntry{text: out, expiresAt: time.Now().Add(5 * time.Second)}
	p.cacheMu.Unlock()

	return protocol.TextResult(out, map[string]any{
		"path":      resolved,
		"entries":   count,
		"truncated": truncated,
	}), nil
}

func (p *Provider) handleSearch(ctx context.Context, args map[string]any) (*protocol.ToolResult, error) {
	rawPath := strArg(args, "path")
	query := strArg(args, "query")
	if query == "" {
		return protocol.ErrorResult("query is required"), nil
	}
	resolved, err := p.guard.ResolvePath(rawPath, "")
	if err != nil {
		return protocol.ErrorResult(err.Error()), nil
	}
	maxMatches := intArg(args, "max_matches", 50)
	if maxMatches < 1 {
		maxMatches = 50
	}
	if maxMatches > 200 {
		maxMatches = 200
	}
	globPat := strArg(args, "glob")

	rgPath := findRipgrep()
	if rgPath != "" {
		cmdArgs := []string{
			"--line-number",
			"--no-heading",
			"--color=never",
			"--max-filesize=2M",
			"--max-count", fmt.Sprintf("%d", maxMatches),
		}
		if globPat != "" {
			cmdArgs = append(cmdArgs, "-g", globPat)
		}
		cmdArgs = append(cmdArgs, "--", query, resolved)
		cmd := exec.CommandContext(ctx, rgPath, cmdArgs...)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		runErr := cmd.Run()
		if runErr != nil && stdout.Len() == 0 {
			if exitErr, ok := runErr.(*exec.ExitError); ok && exitErr.ExitCode() == 1 {
				return protocol.TextResult("No matches found.", map[string]any{"matches": 0, "engine": "rg"}), nil
			}
			return protocol.ErrorResult(fmt.Sprintf("rg error: %v %s", runErr, strings.TrimSpace(stderr.String()))), nil
		}
		lines := strings.Split(strings.TrimRight(stdout.String(), "\n"), "\n")
		capped := false
		if len(lines) > maxMatches {
			lines = lines[:maxMatches]
			capped = true
		}
		out := strings.Join(lines, "\n")
		if capped {
			out += fmt.Sprintf("\n... [capped at %d matches]", maxMatches)
		}
		return protocol.TextResult(out, map[string]any{"matches": len(lines), "capped": capped, "engine": "rg"}), nil
	}

	// Native fallback when rg is unavailable
	var results []string
	_ = filepath.WalkDir(resolved, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || ctx.Err() != nil {
			return nil
		}
		if d.IsDir() {
			if defaultIgnoredDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if globPat != "" {
			if ok, _ := filepath.Match(globPat, d.Name()); !ok {
				return nil
			}
		}
		info, err := d.Info()
		if err != nil || info.Size() > 2*1024*1024 {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return nil
		}
		defer f.Close()
		scanner := bufio.NewScanner(f)
		lineNo := 0
		for scanner.Scan() {
			lineNo++
			line := scanner.Text()
			if strings.Contains(line, query) {
				results = append(results, fmt.Sprintf("%s:%d:%s", path, lineNo, line))
				if len(results) >= maxMatches {
					return fs.SkipAll
				}
			}
		}
		return nil
	})
	if len(results) == 0 {
		return protocol.TextResult("No matches found.", map[string]any{"matches": 0, "engine": "native"}), nil
	}
	return protocol.TextResult(strings.Join(results, "\n"), map[string]any{"matches": len(results), "engine": "native"}), nil
}

func (p *Provider) handleRead(args map[string]any) (*protocol.ToolResult, error) {
	rawPath := strArg(args, "path")
	resolved, err := p.guard.ResolvePath(rawPath, "")
	if err != nil {
		return protocol.ErrorResult(err.Error()), nil
	}
	data, err := os.ReadFile(resolved)
	if err != nil {
		return protocol.ErrorResult(fmt.Sprintf("read failed: %v", err)), nil
	}
	fileHash := shortHash(data)
	lines := strings.Split(string(data), "\n")
	total := len(lines)

	startLine := intArg(args, "start_line", 1)
	if startLine < 1 {
		startLine = 1
	}
	endLine := intArg(args, "end_line", startLine+199)
	if endLine > total {
		endLine = total
	}
	if startLine > total {
		return protocol.TextResult(
			fmt.Sprintf("File %s has %d lines (file_hash=%s); start_line %d is past EOF.", resolved, total, fileHash, startLine),
			map[string]any{"file_hash": fileHash, "total_lines": total},
		), nil
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("# %s (lines %d-%d of %d, file_hash=%s)\n", resolved, startLine, endLine, total, fileHash))
	for i := startLine; i <= endLine; i++ {
		sb.WriteString(fmt.Sprintf("%d: %s\n", i, lines[i-1]))
	}
	return protocol.TextResult(sb.String(), map[string]any{
		"path":        resolved,
		"file_hash":   fileHash,
		"total_lines": total,
		"start_line":  startLine,
		"end_line":    endLine,
	}), nil
}

func (p *Provider) handleGitDiff(ctx context.Context, args map[string]any) (*protocol.ToolResult, error) {
	rawPath := strArg(args, "path")
	resolved, err := p.guard.ResolvePath(rawPath, "")
	if err != nil {
		return protocol.ErrorResult(err.Error()), nil
	}
	staged := boolArg(args, "staged", false)

	statusCmd := exec.CommandContext(ctx, "git", "-C", resolved, "status", "--short")
	statusOut, err := statusCmd.CombinedOutput()
	if err != nil {
		return protocol.ErrorResult(fmt.Sprintf("git status failed: %v (%s)", err, strings.TrimSpace(string(statusOut)))), nil
	}

	diffArgs := []string{"-C", resolved, "diff", "--no-color"}
	if staged {
		diffArgs = append(diffArgs, "--cached")
	}
	diffCmd := exec.CommandContext(ctx, "git", diffArgs...)
	diffOut, _ := diffCmd.CombinedOutput()

	var sb strings.Builder
	sb.WriteString("## git status --short\n")
	if len(bytes.TrimSpace(statusOut)) == 0 {
		sb.WriteString("(clean)\n")
	} else {
		sb.Write(statusOut)
		if !bytes.HasSuffix(statusOut, []byte("\n")) {
			sb.WriteByte('\n')
		}
	}
	sb.WriteString("\n## git diff\n")
	if len(bytes.TrimSpace(diffOut)) == 0 {
		sb.WriteString("(no diff)\n")
	} else {
		sb.Write(diffOut)
	}
	return protocol.TextResult(sb.String(), map[string]any{"path": resolved, "staged": staged}), nil
}

type patchEdit struct {
	OldText    string `json:"old_text"`
	NewText    string `json:"new_text"`
	ReplaceAll bool   `json:"replace_all"`
}

func (p *Provider) handlePatch(args map[string]any) (*protocol.ToolResult, error) {
	rawPath := strArg(args, "path")
	resolved, err := p.guard.ResolvePath(rawPath, "")
	if err != nil {
		return protocol.ErrorResult(err.Error()), nil
	}
	createMode := boolArg(args, "create", false)
	replaceAll := boolArg(args, "replace_all", false)
	expectedHash := strArg(args, "file_hash")
	oldText := strArg(args, "old_text")
	newText, hasNewText := args["new_text"].(string)
	editsJSON := strings.TrimSpace(strArg(args, "edits_json"))

	var edits []patchEdit
	if editsJSON != "" {
		if err := json.Unmarshal([]byte(editsJSON), &edits); err != nil {
			return protocol.ErrorResult(fmt.Sprintf("invalid edits_json: %v", err)), nil
		}
		if len(edits) == 0 {
			return protocol.ErrorResult("edits_json must contain at least one edit"), nil
		}
	} else if !hasNewText {
		return protocol.ErrorResult("new_text (or edits_json) is required"), nil
	}

	mu := p.lockForFile(resolved)
	mu.Lock()
	defer mu.Unlock()

	oldBytes, readErr := os.ReadFile(resolved)
	existed := readErr == nil
	if readErr != nil && !os.IsNotExist(readErr) {
		return protocol.ErrorResult(fmt.Sprintf("cannot read target file: %v", readErr)), nil
	}

	var updated string
	if createMode {
		if existed {
			return protocol.ErrorResult(fmt.Sprintf("file already exists: %s (omit create=true and pass file_hash + old_text to patch)", resolved)), nil
		}
		if !hasNewText {
			return protocol.ErrorResult("new_text is required when create=true"), nil
		}
		if err := os.MkdirAll(filepath.Dir(resolved), 0o755); err != nil {
			return protocol.ErrorResult(fmt.Sprintf("mkdir failed: %v", err)), nil
		}
		updated = newText
	} else {
		if !existed {
			return protocol.ErrorResult(fmt.Sprintf("file does not exist: %s (set create=true to create it)", resolved)), nil
		}
		actualHash := shortHash(oldBytes)
		if expectedHash == "" {
			return protocol.ErrorResult(fmt.Sprintf("file_hash is required to patch existing file (current file_hash=%s)", actualHash)), nil
		}
		if expectedHash != actualHash {
			return protocol.ErrorResult(fmt.Sprintf("file_hash mismatch: expected %s, actual %s — re-read file with fs_read first", expectedHash, actualHash)), nil
		}
		if len(edits) == 0 {
			if oldText == "" {
				return protocol.ErrorResult("old_text is required when create=false"), nil
			}
			edits = []patchEdit{{OldText: oldText, NewText: newText, ReplaceAll: replaceAll}}
		}
		content := string(oldBytes)
		for idx, ed := range edits {
			if ed.OldText == "" {
				return protocol.ErrorResult(fmt.Sprintf("edit[%d]: old_text cannot be empty", idx)), nil
			}
			count := strings.Count(content, ed.OldText)
			if count == 0 {
				return protocol.ErrorResult(fmt.Sprintf("edit[%d]: old_text not found in file", idx)), nil
			}
			if count > 1 && !ed.ReplaceAll {
				return protocol.ErrorResult(fmt.Sprintf("edit[%d]: old_text matched %d times; include more surrounding context or set replace_all=true", idx, count)), nil
			}
			if ed.ReplaceAll {
				content = strings.ReplaceAll(content, ed.OldText, ed.NewText)
			} else {
				content = strings.Replace(content, ed.OldText, ed.NewText, 1)
			}
		}
		updated = content
	}

	perm := os.FileMode(0o644)
	if existed {
		if fi, statErr := os.Stat(resolved); statErr == nil {
			perm = fi.Mode().Perm()
		}
	}

	snapID, err := p.createSnapshot(resolved, existed, oldBytes)
	if err != nil {
		return protocol.ErrorResult(fmt.Sprintf("snapshot failed: %v", err)), nil
	}

	if err := atomicWriteFile(resolved, []byte(updated), perm); err != nil {
		return protocol.ErrorResult(fmt.Sprintf("atomic write failed: %v", err)), nil
	}
	p.invalidateTreeCache()

	newHash := shortHash([]byte(updated))
	diffSummary := buildSimpleDiff(resolved, string(oldBytes), updated)
	if p.bus != nil {
		p.bus.Publish("fs.patched", map[string]any{
			"path":        resolved,
			"snapshot_id": snapID,
			"new_hash":    newHash,
		})
	}

	msg := fmt.Sprintf("Patched %s\nsnapshot_id: %s\nnew_file_hash: %s\n\n%s", resolved, snapID, newHash, diffSummary)
	return protocol.TextResult(msg, map[string]any{
		"path":          resolved,
		"snapshot_id":   snapID,
		"new_file_hash": newHash,
	}), nil
}

func (p *Provider) handleRevert(args map[string]any) (*protocol.ToolResult, error) {
	snapID := strArg(args, "snapshot_id")
	if snapID == "" || strings.Contains(snapID, "/") || strings.Contains(snapID, "..") {
		return protocol.ErrorResult("invalid snapshot_id"), nil
	}
	metaPath := filepath.Join(p.snapshotsDir, snapID+".json")
	metaBytes, err := os.ReadFile(metaPath)
	if err != nil {
		return protocol.ErrorResult(fmt.Sprintf("snapshot not found: %s", snapID)), nil
	}
	var meta snapshotMeta
	if err := json.Unmarshal(metaBytes, &meta); err != nil {
		return protocol.ErrorResult(fmt.Sprintf("corrupt snapshot metadata: %v", err)), nil
	}
	resolved, err := p.guard.ResolvePath(meta.TargetPath, "")
	if err != nil {
		return protocol.ErrorResult(err.Error()), nil
	}

	mu := p.lockForFile(resolved)
	mu.Lock()
	defer mu.Unlock()

	if !meta.Existed {
		if err := os.Remove(resolved); err != nil && !os.IsNotExist(err) {
			return protocol.ErrorResult(fmt.Sprintf("failed to remove created file: %v", err)), nil
		}
		p.invalidateTreeCache()
		return protocol.TextResult(fmt.Sprintf("Reverted %s (removed newly created file) via snapshot %s", resolved, snapID), map[string]any{
			"path":        resolved,
			"snapshot_id": snapID,
			"removed":     true,
		}), nil
	}

	dataPath := filepath.Join(p.snapshotsDir, snapID+".bak")
	origData, err := os.ReadFile(dataPath)
	if err != nil {
		return protocol.ErrorResult(fmt.Sprintf("snapshot payload missing: %v", err)), nil
	}
	perm := os.FileMode(0o644)
	if fi, statErr := os.Stat(resolved); statErr == nil {
		perm = fi.Mode().Perm()
	}
	if err := atomicWriteFile(resolved, origData, perm); err != nil {
		return protocol.ErrorResult(fmt.Sprintf("restore failed: %v", err)), nil
	}
	p.invalidateTreeCache()
	newHash := shortHash(origData)
	return protocol.TextResult(fmt.Sprintf("Restored %s from snapshot %s (file_hash=%s)", resolved, snapID, newHash), map[string]any{
		"path":        resolved,
		"snapshot_id": snapID,
		"file_hash":   newHash,
	}), nil
}

func (p *Provider) createSnapshot(targetPath string, existed bool, origData []byte) (string, error) {
	if err := os.MkdirAll(p.snapshotsDir, 0o700); err != nil {
		return "", err
	}
	snapID := fmt.Sprintf("snap_%d_%s", time.Now().UTC().UnixNano(), shortHash([]byte(targetPath))[:6])
	meta := snapshotMeta{
		ID:         snapID,
		TargetPath: targetPath,
		Existed:    existed,
		CreatedAt:  time.Now().UTC().Format(time.RFC3339),
		SizeBytes:  int64(len(origData)),
	}
	if existed {
		if err := os.WriteFile(filepath.Join(p.snapshotsDir, snapID+".bak"), origData, 0o600); err != nil {
			return "", err
		}
	}
	mb, _ := json.MarshalIndent(meta, "", "  ")
	if err := os.WriteFile(filepath.Join(p.snapshotsDir, snapID+".json"), mb, 0o600); err != nil {
		return "", err
	}
	go p.pruneSnapshots()
	return snapID, nil
}

func (p *Provider) pruneSnapshots() {
	cfg := p.guard.Config()
	entries, err := os.ReadDir(p.snapshotsDir)
	if err != nil {
		return
	}
	type item struct {
		id      string
		modTime time.Time
		size    int64
	}
	var metas []item
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".json")
		size := info.Size()
		if bi, err := os.Stat(filepath.Join(p.snapshotsDir, id+".bak")); err == nil {
			size += bi.Size()
		}
		metas = append(metas, item{id: id, modTime: info.ModTime(), size: size})
	}
	sort.Slice(metas, func(i, j int) bool {
		return metas[i].modTime.After(metas[j].modTime)
	})
	var totalBytes int64
	for idx, m := range metas {
		totalBytes += m.size
		if (cfg.SnapshotMaxCount > 0 && idx >= cfg.SnapshotMaxCount) || (cfg.SnapshotMaxBytes > 0 && totalBytes > cfg.SnapshotMaxBytes) {
			_ = os.Remove(filepath.Join(p.snapshotsDir, m.id+".json"))
			_ = os.Remove(filepath.Join(p.snapshotsDir, m.id+".bak"))
		}
	}
}

func (p *Provider) lockForFile(path string) *sync.Mutex {
	val, _ := p.fileLocks.LoadOrStore(path, &sync.Mutex{})
	return val.(*sync.Mutex)
}

func (p *Provider) invalidateTreeCache() {
	p.cacheMu.Lock()
	p.treeCache = make(map[string]treeCacheEntry)
	p.cacheMu.Unlock()
}

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".ggrav-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func shortHash(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])[:12]
}

func buildSimpleDiff(path, oldText, newText string) string {
	oldLines := strings.Split(oldText, "\n")
	newLines := strings.Split(newText, "\n")
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("--- a/%s\n+++ b/%s\n", filepath.Base(path), filepath.Base(path)))
	if oldText == newText {
		sb.WriteString("(no content changes)\n")
		return sb.String()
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

	changes := 0
	const maxDiffLines = 80
	for i := prefix; i < oldEnd && changes < maxDiffLines; i++ {
		sb.WriteString(fmt.Sprintf("-%d: %s\n", i+1, oldLines[i]))
		changes++
	}
	for i := prefix; i < newEnd && changes < maxDiffLines; i++ {
		sb.WriteString(fmt.Sprintf("+%d: %s\n", i+1, newLines[i]))
		changes++
	}
	totalChanged := (oldEnd - prefix) + (newEnd - prefix)
	if totalChanged > changes {
		sb.WriteString(fmt.Sprintf("... [%d more changed lines omitted]\n", totalChanged-changes))
	}
	return sb.String()
}

func findRipgrep() string {
	if resolved, _, err := config.ResolveExecutable("rg", nil); err == nil {
		return resolved
	}
	return ""
}

func strArg(args map[string]any, key string) string {
	if v, ok := args[key].(string); ok {
		return v
	}
	return ""
}

func intArg(args map[string]any, key string, def int) int {
	switch v := args[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	default:
		return def
	}
}

func boolArg(args map[string]any, key string, def bool) bool {
	if v, ok := args[key].(bool); ok {
		return v
	}
	return def
}
