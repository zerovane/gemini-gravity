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
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"gemini-gravity/internal/config"
	"gemini-gravity/internal/policy"
	"gemini-gravity/internal/protocol"
)

const maxReadableFileBytes = 10 * 1024 * 1024 // 10 MiB safety ceiling for fs_read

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

	fileLocks [64]sync.Mutex
	pruneMu   sync.Mutex
	cacheMu   sync.Mutex
	treeCache map[string]treeCacheEntry
}

func NewProvider(guard *policy.Guard, snapshotsDir string) *Provider {
	return &Provider{
		guard:        guard,
		snapshotsDir: snapshotsDir,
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
					"path":           map[string]any{"type": "string", "description": "Directory or file path to search"},
					"query":          map[string]any{"type": "string", "description": "Text or regex pattern to search"},
					"glob":           map[string]any{"type": "string", "description": "Optional filename glob filter (e.g. '*.go')"},
					"max_matches":    map[string]any{"type": "integer", "description": "Max matches to return (default 50, max 200)"},
					"context_lines":  map[string]any{"type": "integer", "description": "Optional context lines around each match (default 0, max 5)"},
					"case_sensitive": map[string]any{"type": "boolean", "description": "Force case-sensitive matching (default false uses smart-case)"},
					"fixed_strings":  map[string]any{"type": "boolean", "description": "Treat query as a literal string instead of regex (auto-enabled on invalid regex)"},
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
					"path":      map[string]any{"type": "string", "description": "Repository directory or file path"},
					"staged":    map[string]any{"type": "boolean", "description": "Show staged diff (--cached) instead of working tree"},
					"target":    map[string]any{"type": "string", "description": "Optional file or subdirectory inside repo to scope diff"},
					"stat_only": map[string]any{"type": "boolean", "description": "Return compact file-level --stat summary instead of full patch"},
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
			Description: "Restore a file back to a previous snapshot created by writer_patch, or omit snapshot_id to list recent snapshots.",
			Lane:        protocol.LaneFast,
			Annotations: protocol.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: false},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"snapshot_id": map[string]any{"type": "string", "description": "Snapshot ID returned by writer_patch (omit to list recent snapshots)"},
					"path":        map[string]any{"type": "string", "description": "Optional file or directory path filter when listing snapshots"},
					"limit":       map[string]any{"type": "integer", "description": "Max snapshots to list when snapshot_id is omitted (default 15, max 50)"},
				},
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
	now := time.Now()
	p.cacheMu.Lock()
	if len(p.treeCache) >= 64 {
		for k, v := range p.treeCache {
			if now.After(v.expiresAt) {
				delete(p.treeCache, k)
			}
		}
		if len(p.treeCache) >= 128 {
			p.treeCache = make(map[string]treeCacheEntry)
		}
	}
	p.treeCache[cacheKey] = treeCacheEntry{text: out, expiresAt: now.Add(5 * time.Second)}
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
	contextLines := intArg(args, "context_lines", 0)
	if contextLines < 0 {
		contextLines = 0
	}
	if contextLines > 5 {
		contextLines = 5
	}
	caseSensitive := boolArg(args, "case_sensitive", false)
	effectiveCaseSensitive := caseSensitive || hasUpperRune(query)
	fixedStrings := boolArg(args, "fixed_strings", false)
	if !fixedStrings {
		if _, rxErr := regexp.Compile(query); rxErr != nil {
			fixedStrings = true
		}
	}
	globPat := strArg(args, "glob")

	rgPath := findRipgrep()
	if rgPath != "" {
		cmdArgs := []string{
			"--with-filename",
			"--line-number",
			"--no-heading",
			"--color=never",
			"--max-filesize=2M",
			"--hidden",
		}
		if fixedStrings {
			cmdArgs = append(cmdArgs, "-F")
		}
		for ignored := range defaultIgnoredDirs {
			cmdArgs = append(cmdArgs, "-g", "!"+ignored, "-g", "!**/"+ignored+"/**")
		}
		if caseSensitive {
			cmdArgs = append(cmdArgs, "-s")
		} else {
			cmdArgs = append(cmdArgs, "-S")
		}
		if contextLines > 0 {
			cmdArgs = append(cmdArgs, "-C", fmt.Sprintf("%d", contextLines))
		}
		if globPat != "" {
			cmdArgs = append(cmdArgs, "-g", globPat)
		}
		cmdArgs = append(cmdArgs, "--", query, resolved)

		subCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		cmd := exec.CommandContext(subCtx, rgPath, cmdArgs...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		stdoutPipe, pipeErr := cmd.StdoutPipe()
		if pipeErr != nil {
			return protocol.ErrorResult(fmt.Sprintf("rg pipe error: %v", pipeErr)), nil
		}
		if startErr := cmd.Start(); startErr != nil {
			return protocol.ErrorResult(fmt.Sprintf("rg start error: %v", startErr)), nil
		}

		scanner := bufio.NewScanner(stdoutPipe)
		scanner.Buffer(make([]byte, 64*1024), 2*1024*1024)
		var collected []string
		matchCount := 0
		capped := false
		trailingLeft := 0

		for scanner.Scan() {
			line := scanner.Text()
			isMatch := line != "--" && isRGMatchLine(line, resolved)
			if matchCount < maxMatches {
				collected = append(collected, line)
				if isMatch {
					matchCount++
					trailingLeft = contextLines
				}
				continue
			}
			if !isMatch && line != "--" && trailingLeft > 0 {
				collected = append(collected, line)
				trailingLeft--
				continue
			}
			capped = true
			cancel()
			break
		}
		runErr := cmd.Wait()
		if !capped && runErr != nil && len(collected) == 0 {
			if exitErr, ok := runErr.(*exec.ExitError); ok && exitErr.ExitCode() == 1 {
				return protocol.TextResult("No matches found.", map[string]any{"matches": 0, "engine": "rg"}), nil
			}
			return protocol.ErrorResult(fmt.Sprintf("rg error: %v %s", runErr, strings.TrimSpace(stderr.String()))), nil
		}
		for len(collected) > 0 && collected[len(collected)-1] == "--" {
			collected = collected[:len(collected)-1]
		}
		if len(collected) == 0 {
			return protocol.TextResult("No matches found.", map[string]any{"matches": 0, "engine": "rg"}), nil
		}
		out := strings.Join(collected, "\n")
		if capped {
			out += fmt.Sprintf("\n... [capped at %d matches]", maxMatches)
		}
		return protocol.TextResult(out, map[string]any{"matches": matchCount, "capped": capped, "engine": "rg"}), nil
	}

	// Native fallback when rg is unavailable
	lineMatcher := buildNativeLineMatcher(query, effectiveCaseSensitive, fixedStrings)
	var outLines []string
	matchCount := 0
	capped := false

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
		data, err := os.ReadFile(path)
		if err != nil || isBinarySample(data) {
			return nil
		}
		fileLines := strings.Split(string(data), "\n")
		lastPrinted := -1
		for idx, line := range fileLines {
			if !lineMatcher(line) {
				continue
			}
			if matchCount >= maxMatches {
				capped = true
				return fs.SkipAll
			}
			matchCount++
			startIdx := idx - contextLines
			if startIdx < 0 {
				startIdx = 0
			}
			endIdx := idx + contextLines
			if endIdx >= len(fileLines) {
				endIdx = len(fileLines) - 1
			}
			if contextLines > 0 && len(outLines) > 0 && (lastPrinted == -1 || startIdx > lastPrinted+1) {
				outLines = append(outLines, "--")
			}
			for k := startIdx; k <= endIdx; k++ {
				if k <= lastPrinted {
					continue
				}
				sep := "-"
				if k == idx {
					sep = ":"
				}
				outLines = append(outLines, fmt.Sprintf("%s%s%d%s%s", path, sep, k+1, sep, fileLines[k]))
				lastPrinted = k
			}
		}
		return nil
	})
	if matchCount == 0 {
		return protocol.TextResult("No matches found.", map[string]any{"matches": 0, "engine": "native"}), nil
	}
	out := strings.Join(outLines, "\n")
	if capped {
		out += fmt.Sprintf("\n... [capped at %d matches]", maxMatches)
	}
	return protocol.TextResult(out, map[string]any{"matches": matchCount, "capped": capped, "engine": "native"}), nil
}

func (p *Provider) handleRead(args map[string]any) (*protocol.ToolResult, error) {
	rawPath := strArg(args, "path")
	resolved, err := p.guard.ResolvePath(rawPath, "")
	if err != nil {
		return protocol.ErrorResult(err.Error()), nil
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return protocol.ErrorResult(fmt.Sprintf("read failed: %v", err)), nil
	}
	if info.IsDir() {
		return protocol.ErrorResult(fmt.Sprintf("%s is a directory; use fs_tree instead", resolved)), nil
	}
	if info.Size() > maxReadableFileBytes {
		return protocol.ErrorResult(fmt.Sprintf("file %s is too large (%d bytes, max 10 MiB); use fs_search or term_run to inspect slices", resolved, info.Size())), nil
	}
	data, err := os.ReadFile(resolved)
	if err != nil {
		return protocol.ErrorResult(fmt.Sprintf("read failed: %v", err)), nil
	}
	fileHash := shortHash(data)
	if isBinarySample(data) {
		return protocol.TextResult(
			fmt.Sprintf("# %s (binary file, %d bytes, file_hash=%s)\nBinary content omitted; use term_run (e.g. file/xxd/sqlite3) if inspection is required.\n", resolved, len(data), fileHash),
			map[string]any{"path": resolved, "file_hash": fileHash, "binary": true, "size_bytes": len(data)},
		), nil
	}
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
	statOnly := boolArg(args, "stat_only", false)
	targetRaw := strings.TrimSpace(strArg(args, "target"))

	repoDir := resolved
	var targetResolved string
	if info, statErr := os.Stat(resolved); statErr == nil && !info.IsDir() {
		repoDir = filepath.Dir(resolved)
		targetResolved = resolved
	}
	if targetRaw != "" {
		candidate := targetRaw
		if !filepath.IsAbs(candidate) && !strings.HasPrefix(candidate, "~") {
			candidate = filepath.Join(repoDir, candidate)
		}
		tRes, tErr := p.guard.ResolvePath(candidate, "")
		if tErr != nil {
			return protocol.ErrorResult(tErr.Error()), nil
		}
		targetResolved = tRes
	}

	statusArgs := []string{"-C", repoDir, "status", "--short"}
	if targetResolved != "" {
		statusArgs = append(statusArgs, "--", targetResolved)
	}
	statusCmd := exec.CommandContext(ctx, "git", statusArgs...)
	statusOut, err := statusCmd.CombinedOutput()
	if err != nil {
		return protocol.ErrorResult(fmt.Sprintf("git status failed: %v (%s)", err, strings.TrimSpace(string(statusOut)))), nil
	}

	diffArgs := []string{"-C", repoDir, "diff", "--no-color"}
	if staged {
		diffArgs = append(diffArgs, "--cached")
	}
	if statOnly {
		diffArgs = append(diffArgs, "--stat")
	}
	if targetResolved != "" {
		diffArgs = append(diffArgs, "--", targetResolved)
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
	if statOnly {
		sb.WriteString("\n## git diff --stat\n")
	} else {
		sb.WriteString("\n## git diff\n")
	}
	if len(bytes.TrimSpace(diffOut)) == 0 {
		sb.WriteString("(no diff)\n")
	} else {
		sb.Write(diffOut)
	}
	return protocol.TextResult(sb.String(), map[string]any{
		"path":      repoDir,
		"target":    targetResolved,
		"staged":    staged,
		"stat_only": statOnly,
	}), nil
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
	edits, hasEdits, editsErr := parsePatchEdits(args)
	if editsErr != nil {
		return protocol.ErrorResult(editsErr.Error()), nil
	}
	if !hasEdits && !hasNewText {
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
		fileHasCRLF := strings.Contains(content, "\r\n")
		for idx, ed := range edits {
			if ed.OldText == "" {
				return protocol.ErrorResult(fmt.Sprintf("edit[%d]: old_text cannot be empty", idx)), nil
			}
			matchOld := ed.OldText
			matchNew := ed.NewText
			count := strings.Count(content, matchOld)
			if count == 0 {
				if fileHasCRLF && !strings.Contains(matchOld, "\r\n") && strings.Contains(matchOld, "\n") {
					crlfOld := strings.ReplaceAll(matchOld, "\n", "\r\n")
					if c := strings.Count(content, crlfOld); c > 0 {
						matchOld = crlfOld
						matchNew = strings.ReplaceAll(strings.ReplaceAll(matchNew, "\r\n", "\n"), "\n", "\r\n")
						count = c
					}
				} else if !fileHasCRLF && strings.Contains(matchOld, "\r\n") {
					lfOld := strings.ReplaceAll(matchOld, "\r\n", "\n")
					if c := strings.Count(content, lfOld); c > 0 {
						matchOld = lfOld
						matchNew = strings.ReplaceAll(matchNew, "\r\n", "\n")
						count = c
					}
				}
			}
			if count == 0 {
				hint := closestLineHint(content, ed.OldText)
				return protocol.ErrorResult(fmt.Sprintf("edit[%d]: old_text not found in file%s", idx, hint)), nil
			}
			if count > 1 && !ed.ReplaceAll {
				return protocol.ErrorResult(fmt.Sprintf("edit[%d]: old_text matched %d times; include more surrounding context or set replace_all=true", idx, count)), nil
			}
			if ed.ReplaceAll {
				content = strings.ReplaceAll(content, matchOld, matchNew)
			} else {
				content = strings.Replace(content, matchOld, matchNew, 1)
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
	msg := fmt.Sprintf("Patched %s\nsnapshot_id: %s\nnew_file_hash: %s\n\n%s", resolved, snapID, newHash, diffSummary)
	return protocol.TextResult(msg, map[string]any{
		"path":          resolved,
		"snapshot_id":   snapID,
		"new_file_hash": newHash,
	}), nil
}

func (p *Provider) handleRevert(args map[string]any) (*protocol.ToolResult, error) {
	snapID := strings.TrimSpace(strArg(args, "snapshot_id"))
	if snapID == "" {
		return p.listSnapshotsResult(args)
	}
	if strings.Contains(snapID, "/") || strings.Contains(snapID, "..") {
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
	p.pruneMu.Lock()
	defer p.pruneMu.Unlock()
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
	var h uint32 = 2166136261
	for i := 0; i < len(path); i++ {
		h ^= uint32(path[i])
		h *= 16777619
	}
	return &p.fileLocks[h%uint32(len(p.fileLocks))]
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

func (p *Provider) listSnapshotsResult(args map[string]any) (*protocol.ToolResult, error) {
	limit := intArg(args, "limit", 15)
	if limit < 1 {
		limit = 15
	}
	if limit > 50 {
		limit = 50
	}
	filterRaw := strings.TrimSpace(strArg(args, "path"))
	var filterResolved string
	if filterRaw != "" {
		res, err := p.guard.ResolvePath(filterRaw, "")
		if err != nil {
			return protocol.ErrorResult(err.Error()), nil
		}
		filterResolved = res
	}

	entries, err := os.ReadDir(p.snapshotsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return protocol.TextResult("No snapshots available.", map[string]any{"count": 0}), nil
		}
		return protocol.ErrorResult(fmt.Sprintf("read snapshots failed: %v", err)), nil
	}

	type snapRow struct {
		meta    snapshotMeta
		modTime time.Time
	}
	var rows []snapRow
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		mb, rErr := os.ReadFile(filepath.Join(p.snapshotsDir, e.Name()))
		if rErr != nil {
			continue
		}
		var meta snapshotMeta
		if json.Unmarshal(mb, &meta) != nil || meta.ID == "" {
			continue
		}
		targetRes, gErr := p.guard.ResolvePath(meta.TargetPath, "")
		if gErr != nil {
			continue
		}
		if filterResolved != "" && targetRes != filterResolved && !strings.HasPrefix(targetRes, filterResolved+string(os.PathSeparator)) {
			continue
		}
		var mt time.Time
		if info, iErr := e.Info(); iErr == nil {
			mt = info.ModTime()
		}
		meta.TargetPath = targetRes
		rows = append(rows, snapRow{meta: meta, modTime: mt})
	}
	if len(rows) == 0 {
		return protocol.TextResult("No matching snapshots available.", map[string]any{"count": 0}), nil
	}

	sort.Slice(rows, func(i, j int) bool {
		if !rows[i].modTime.Equal(rows[j].modTime) {
			return rows[i].modTime.After(rows[j].modTime)
		}
		return rows[i].meta.ID > rows[j].meta.ID
	})

	total := len(rows)
	if len(rows) > limit {
		rows = rows[:limit]
	}

	var sb strings.Builder
	for _, r := range rows {
		action := "edit"
		if !r.meta.Existed {
			action = "create"
		}
		sb.WriteString(fmt.Sprintf("- %s | %s | %s | %dB | %s\n",
			r.meta.ID, r.meta.CreatedAt, action, r.meta.SizeBytes, r.meta.TargetPath))
	}
	if total > len(rows) {
		sb.WriteString(fmt.Sprintf("... [showing %d of %d snapshots]\n", len(rows), total))
	}
	return protocol.TextResult(sb.String(), map[string]any{"count": len(rows), "total": total}), nil
}

func parsePatchEdits(args map[string]any) ([]patchEdit, bool, error) {
	raw, has := args["edits_json"]
	if !has {
		raw, has = args["edits"]
	}
	if !has || raw == nil {
		return nil, false, nil
	}
	var edits []patchEdit
	switch v := raw.(type) {
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return nil, false, nil
		}
		if err := json.Unmarshal([]byte(s), &edits); err != nil {
			return nil, true, fmt.Errorf("invalid edits_json: %v", err)
		}
	case []any:
		b, err := json.Marshal(v)
		if err != nil {
			return nil, true, fmt.Errorf("invalid edits_json array: %v", err)
		}
		if err := json.Unmarshal(b, &edits); err != nil {
			return nil, true, fmt.Errorf("invalid edits_json array items: %v", err)
		}
	default:
		return nil, true, fmt.Errorf("invalid edits_json: expected JSON array string or array")
	}
	if len(edits) == 0 {
		return nil, true, fmt.Errorf("edits_json must contain at least one edit")
	}
	return edits, true, nil
}

func closestLineHint(content, needle string) string {
	var anchor string
	for _, l := range strings.Split(strings.ReplaceAll(needle, "\r\n", "\n"), "\n") {
		t := strings.TrimSpace(l)
		if t == "" {
			continue
		}
		if anchor == "" {
			anchor = t
		}
		if len(t) >= 6 {
			anchor = t
			break
		}
	}
	if anchor == "" {
		return ""
	}
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	anchorLower := strings.ToLower(anchor)
	bestLine := 0
	for idx, l := range lines {
		t := strings.TrimSpace(l)
		if t == "" {
			continue
		}
		if t == anchor {
			return fmt.Sprintf(" (closest match near line %d — inspect around that line with fs_read)", idx+1)
		}
		if bestLine == 0 && (strings.Contains(strings.ToLower(t), anchorLower) || (len(t) >= 8 && strings.Contains(anchorLower, strings.ToLower(t)))) {
			bestLine = idx + 1
		}
	}
	if bestLine > 0 {
		return fmt.Sprintf(" (closest match near line %d — inspect around that line with fs_read)", bestLine)
	}
	return ""
}

type diffOp struct {
	kind byte // ' ', '-', '+'
	oldN int
	newN int
	text string
}

// buildSimpleDiff produces a compact multi-hunk unified diff with 2 lines of context around each edit,
// using Myers O(ND) shortest-edit-script on the active window so multi-hunk patches omit unchanged middle regions.
func buildSimpleDiff(path, oldText, newText string) string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("--- a/%s\n+++ b/%s\n", filepath.Base(path), filepath.Base(path)))
	if oldText == newText {
		sb.WriteString("(no content changes)\n")
		return sb.String()
	}

	oldLines := strings.Split(strings.ReplaceAll(oldText, "\r\n", "\n"), "\n")
	newLines := strings.Split(strings.ReplaceAll(newText, "\r\n", "\n"), "\n")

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

	ops, ok := myersDiffOps(oldLines[prefix:oldEnd], newLines[prefix:newEnd], prefix, prefix, 400)
	if !ok {
		// Fallback for massive whole-file rewrites (>400 changed lines)
		changes := 0
		const maxDiffLines = 80
		sb.WriteString(fmt.Sprintf("@@ -%d,%d +%d,%d @@\n", prefix+1, oldEnd-prefix, prefix+1, newEnd-prefix))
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

	// Attach up to 2 lines of leading prefix and trailing suffix context for boundary hunks.
	const ctxWin = 2
	var fullOps []diffOp
	leadStart := prefix - ctxWin
	if leadStart < 0 {
		leadStart = 0
	}
	for i := leadStart; i < prefix; i++ {
		fullOps = append(fullOps, diffOp{kind: ' ', oldN: i + 1, newN: i + 1, text: oldLines[i]})
	}
	fullOps = append(fullOps, ops...)
	trailEnd := oldEnd + ctxWin
	if trailEnd > len(oldLines) {
		trailEnd = len(oldLines)
	}
	for k := 0; oldEnd+k < trailEnd; k++ {
		fullOps = append(fullOps, diffOp{kind: ' ', oldN: oldEnd + k + 1, newN: newEnd + k + 1, text: oldLines[oldEnd+k]})
	}

	type span struct{ lo, hi int }
	var hunks []span
	for i, op := range fullOps {
		if op.kind == ' ' {
			continue
		}
		lo := i - ctxWin
		if lo < 0 {
			lo = 0
		}
		hi := i + ctxWin
		if hi >= len(fullOps) {
			hi = len(fullOps) - 1
		}
		if len(hunks) > 0 && lo <= hunks[len(hunks)-1].hi+1 {
			if hi > hunks[len(hunks)-1].hi {
				hunks[len(hunks)-1].hi = hi
			}
		} else {
			hunks = append(hunks, span{lo: lo, hi: hi})
		}
	}

	totalChanged := 0
	for _, op := range fullOps {
		if op.kind != ' ' {
			totalChanged++
		}
	}
	emittedChanges := 0
	const maxDiffLines = 80
	for _, h := range hunks {
		if emittedChanges >= maxDiffLines {
			break
		}
		oldStart, oldCnt, newStart, newCnt := hunkRange(fullOps[h.lo : h.hi+1])
		sb.WriteString(fmt.Sprintf("@@ -%d,%d +%d,%d @@\n", oldStart, oldCnt, newStart, newCnt))
		for i := h.lo; i <= h.hi; i++ {
			op := fullOps[i]
			switch op.kind {
			case ' ':
				sb.WriteString(fmt.Sprintf(" %d: %s\n", op.newN, op.text))
			case '-':
				if emittedChanges < maxDiffLines {
					sb.WriteString(fmt.Sprintf("-%d: %s\n", op.oldN, op.text))
					emittedChanges++
				}
			case '+':
				if emittedChanges < maxDiffLines {
					sb.WriteString(fmt.Sprintf("+%d: %s\n", op.newN, op.text))
					emittedChanges++
				}
			}
		}
	}
	if totalChanged > emittedChanges {
		sb.WriteString(fmt.Sprintf("... [%d more changed lines omitted]\n", totalChanged-emittedChanges))
	}
	return sb.String()
}

func hunkRange(slice []diffOp) (oldStart, oldCnt, newStart, newCnt int) {
	for _, op := range slice {
		if op.oldN > 0 && oldStart == 0 {
			oldStart = op.oldN
		}
		if op.newN > 0 && newStart == 0 {
			newStart = op.newN
		}
		if op.kind == ' ' || op.kind == '-' {
			oldCnt++
		}
		if op.kind == ' ' || op.kind == '+' {
			newCnt++
		}
	}
	if oldStart == 0 {
		oldStart = 1
	}
	if newStart == 0 {
		newStart = 1
	}
	return
}

func myersDiffOps(a, b []string, oldBase, newBase, maxD int) ([]diffOp, bool) {
	n, m := len(a), len(b)
	if n == 0 && m == 0 {
		return nil, true
	}
	maxEdit := n + m
	if maxEdit > maxD {
		maxEdit = maxD
	}
	offset := n + m
	v := make([]int, 2*offset+1)
	var trace [][]int

	foundD := -1
	for d := 0; d <= maxEdit; d++ {
		snap := make([]int, len(v))
		copy(snap, v)
		trace = append(trace, snap)

		for k := -d; k <= d; k += 2 {
			var x int
			if k == -d || (k != d && v[offset+k-1] < v[offset+k+1]) {
				x = v[offset+k+1]
			} else {
				x = v[offset+k-1] + 1
			}
			y := x - k
			for x < n && y < m && a[x] == b[y] {
				x++
				y++
			}
			v[offset+k] = x
			if x >= n && y >= m {
				foundD = d
				break
			}
		}
		if foundD >= 0 {
			break
		}
	}
	if foundD < 0 {
		return nil, false
	}

	var rev []diffOp
	x, y := n, m
	for d := foundD; d > 0; d-- {
		prevV := trace[d]
		k := x - y
		var prevK int
		if k == -d || (k != d && prevV[offset+k-1] < prevV[offset+k+1]) {
			prevK = k + 1
		} else {
			prevK = k - 1
		}
		prevX := prevV[offset+prevK]
		prevY := prevX - prevK
		for x > prevX && y > prevY {
			x--
			y--
			rev = append(rev, diffOp{kind: ' ', oldN: oldBase + x + 1, newN: newBase + y + 1, text: a[x]})
		}
		if x == prevX {
			y--
			rev = append(rev, diffOp{kind: '+', newN: newBase + y + 1, text: b[y]})
		} else {
			x--
			rev = append(rev, diffOp{kind: '-', oldN: oldBase + x + 1, text: a[x]})
		}
	}
	for x > 0 && y > 0 {
		x--
		y--
		rev = append(rev, diffOp{kind: ' ', oldN: oldBase + x + 1, newN: newBase + y + 1, text: a[x]})
	}
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev, true
}

func isBinarySample(data []byte) bool {
	limit := len(data)
	if limit > 8192 {
		limit = 8192
	}
	return bytes.IndexByte(data[:limit], 0) >= 0
}

func hasUpperRune(s string) bool {
	for _, r := range s {
		if unicode.IsUpper(r) {
			return true
		}
	}
	return false
}

func buildNativeLineMatcher(query string, caseSensitive bool, fixedStrings bool) func(string) bool {
	if !fixedStrings {
		pat := query
		if !caseSensitive {
			pat = "(?i)" + pat
		}
		if re, err := regexp.Compile(pat); err == nil {
			return re.MatchString
		}
	}
	if caseSensitive {
		return func(line string) bool { return strings.Contains(line, query) }
	}
	qLower := strings.ToLower(query)
	return func(line string) bool { return strings.Contains(strings.ToLower(line), qLower) }
}

func isRGMatchLine(line, resolvedRoot string) bool {
	rest := line
	if strings.HasPrefix(line, resolvedRoot) {
		rest = line[len(resolvedRoot):]
	}
	for i := 0; i < len(rest); i++ {
		if rest[i] != ':' && rest[i] != '-' {
			continue
		}
		sep := rest[i]
		j := i + 1
		for j < len(rest) && rest[j] >= '0' && rest[j] <= '9' {
			j++
		}
		if j > i+1 && j < len(rest) && rest[j] == sep {
			return sep == ':'
		}
	}
	return false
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
