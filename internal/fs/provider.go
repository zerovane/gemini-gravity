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
	"syscall"
	"time"
	"unicode"

	"gemini-gravity/internal/config"
	"gemini-gravity/internal/policy"
	"gemini-gravity/internal/protocol"
)

const maxReadableFileBytes = 10 * 1024 * 1024 // 10 MiB safety ceiling for read_file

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
	rules     []string
	expiresAt time.Time
}

const maxBatchFiles = 20

type batchSnapshotItem struct {
	TargetPath string `json:"target_path"`
	Existed    bool   `json:"existed"`
	SizeBytes  int64  `json:"size_bytes"`
	BakFile    string `json:"bak_file,omitempty"`
}

type snapshotMeta struct {
	ID           string              `json:"id"`
	TargetPath   string              `json:"target_path"`
	Existed      bool                `json:"existed"`
	CreatedAt    string              `json:"created_at"`
	SizeBytes    int64               `json:"size_bytes"`
	AddedLines   int                 `json:"added_lines,omitempty"`
	RemovedLines int                 `json:"removed_lines,omitempty"`
	VerifyCmd    string              `json:"verify_cmd,omitempty"`
	VerifyPassed *bool               `json:"verify_passed,omitempty"`
	Batch        []batchSnapshotItem `json:"batch,omitempty"`
}

// Provider implements explorer, git diff, safe atomic writer, and snapshot revert tools.
type Provider struct {
	guard        *policy.Guard
	snapshotsDir string
	checkpoints  protocol.CheckpointStore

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

func (p *Provider) SetCheckpointStore(store protocol.CheckpointStore) {
	p.checkpoints = store
}

func (p *Provider) Name() string { return "fs" }

func (p *Provider) ListTools() []protocol.ToolSpec {
	return []protocol.ToolSpec{
		{
			Name:        "list_dir",
			Description: "List a compact directory tree under an allowed workspace path, skipping build/vendor folders.",
			Lane:        protocol.LaneFast,
			Annotations: protocol.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":        map[string]any{"type": "string", "description": "Directory path to list (defaults to primary workspace root if omitted)"},
					"max_depth":   map[string]any{"type": "integer", "description": "Max recursion depth (default 4, max 8)"},
					"max_entries": map[string]any{"type": "integer", "description": "Max entries to return (default 200)"},
				},
			},
		},
		{
			Name:        "grep_files",
			Description: "Search text or regex across files using ripgrep (or native fallback), returning file paths, line numbers, snippets, and 12-char file_hash per matched file so apply_patch can edit without a separate read_file step.",
			Lane:        protocol.LaneSlow,
			Annotations: protocol.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query":          map[string]any{"type": "string", "description": "Text or regex pattern to search (alias: pattern)"},
					"pattern":        map[string]any{"type": "string", "description": "Alias for query (Codex-compatible regex/text pattern)"},
					"path":           map[string]any{"type": "string", "description": "Directory or file path to search (defaults to primary workspace root)"},
					"glob":           map[string]any{"type": "string", "description": "Optional filename glob filter, e.g. '*.go' (alias: include)"},
					"include":        map[string]any{"type": "string", "description": "Alias for glob"},
					"max_matches":    map[string]any{"type": "integer", "description": "Max matches to return (default 50, max 200; alias: limit)"},
					"context_lines":  map[string]any{"type": "integer", "description": "Optional context lines around each match (default 0, max 5)"},
					"case_sensitive": map[string]any{"type": "boolean", "description": "Force case-sensitive matching (default false uses smart-case)"},
					"fixed_strings":  map[string]any{"type": "boolean", "description": "Treat query as a literal string instead of regex (auto-enabled on invalid regex)"},
				},
			},
		},
		{
			Name:        "read_file",
			Description: "Read one file (via path) or up to 20 files/line-ranges in 1 step (via paths_json). Supports outline=true for fast AST/structural [Lstart-Lend] symbol skeletons, numbered lines, 12-char file_hash, and multimodal image loading.",
			Lane:        protocol.LaneFast,
			Annotations: protocol.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":       map[string]any{"type": "string", "description": "File path to read (alias: file_path; omit when using paths_json)"},
					"start_line": map[string]any{"type": "integer", "description": "1-indexed start line (default 1; alias: offset)"},
					"end_line":   map[string]any{"type": "integer", "description": "1-indexed inclusive end line (default start_line + 199)"},
					"limit":      map[string]any{"type": "integer", "description": "Optional line count when end_line is omitted"},
					"outline":    map[string]any{"type": "boolean", "description": "Return a zero-index structural symbol outline ([Lstart-Lend] types, functions, classes, methods, or Markdown headings) + file_hash instead of raw lines"},
					"paths_json": map[string]any{"type": "string", "description": "Optional JSON array of paths [\"a.go\",\"b.go\"] or [{\"path\":\"a.go\",\"start_line\":1,\"end_line\":120},{\"path\":\"b.go\",\"outline\":true}] to batch-read up to 20 files in 1 step"},
				},
			},
		},
		{
			Name:        "view_image",
			Description: "Load a local image file (.png, .jpg, .jpeg, .gif, .webp) from an allowed workspace folder and return it as a native multimodal image block with dimensions and file_hash.",
			Lane:        protocol.LaneFast,
			Annotations: protocol.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{"type": "string", "description": "Path to the local image file inside allowed_roots"},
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
					"path":      map[string]any{"type": "string", "description": "Repository directory or file path (defaults to primary workspace root)"},
					"staged":    map[string]any{"type": "boolean", "description": "Show staged diff (--cached) instead of working tree"},
					"target":    map[string]any{"type": "string", "description": "Optional file or subdirectory inside repo to scope diff"},
					"stat_only": map[string]any{"type": "boolean", "description": "Return compact file-level --stat summary instead of full patch"},
				},
			},
		},
		{
			Name:        "apply_patch",
			Description: "Safely create, edit, or delete files with automatic Change Time Machine snapshots, indentation-adaptive fuzzy matching, Codex '*** Begin Patch' freeform patch support, multi-file files_json transactions, and inline verify_cmd with rollback_on_fail.",
			Lane:        protocol.LaneFast,
			Annotations: protocol.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: false},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"patch":            map[string]any{"type": "string", "description": "Codex-style '*** Begin Patch ... *** End Patch' multi-file unified patch (supports Add File, Update File, Move to, Delete File with fuzzy context matching)"},
					"workdir":          map[string]any{"type": "string", "description": "Optional base directory inside allowed_roots for resolving relative paths in patch"},
					"path":             map[string]any{"type": "string", "description": "Target file path when patching via old_text/new_text or create=true"},
					"file_hash":        map[string]any{"type": "string", "description": "12-char file_hash from read_file or grep_files (required when editing existing file via old_text)"},
					"old_text":         map[string]any{"type": "string", "description": "Text block to replace (supports exact and whitespace/indent-tolerant unique matching)"},
					"new_text":         map[string]any{"type": "string", "description": "Replacement text (or full content when create=true)"},
					"edits_json":       map[string]any{"type": "string", "description": "Optional JSON array of [{\"old_text\":\"...\",\"new_text\":\"...\",\"replace_all\":false}]"},
					"files_json":       map[string]any{"type": "string", "description": "Optional JSON array of per-file patch specs for transactional multi-file edits"},
					"create":           map[string]any{"type": "boolean", "description": "Set true to create a new file"},
					"replace_all":      map[string]any{"type": "boolean", "description": "Replace all occurrences of old_text instead of requiring unique match"},
					"dry_run":          map[string]any{"type": "boolean", "description": "Validate file_hash and all patch hunks in memory and return diff preview without modifying disk or creating snapshots"},
					"verify_cmd":       map[string]any{"type": "string", "description": "Optional shell command (e.g. 'go test ./...') run immediately after commit in the same step"},
					"verify_cwd":       map[string]any{"type": "string", "description": "Optional working directory inside allowed_roots for verify_cmd"},
					"rollback_on_fail": map[string]any{"type": "boolean", "description": "Automatically revert this snapshot if verify_cmd exits non-zero"},
					"checkpoint_note":  map[string]any{"type": "string", "description": "Optional compaction-proof task progress summary saved locally"},
				},
			},
		},
		{
			Name:        "undo_patch",
			Description: "Change Time Machine: restore any single-file or multi-file snapshot created by apply_patch, list recent snapshots (omit snapshot_id), or save/clear a compaction-proof task checkpoint.",
			Lane:        protocol.LaneFast,
			Annotations: protocol.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: false},
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"snapshot_id":      map[string]any{"type": "string", "description": "Snapshot ID returned by apply_patch (omit to list recent snapshots)"},
					"path":             map[string]any{"type": "string", "description": "Optional file or directory path filter when listing snapshots"},
					"limit":            map[string]any{"type": "integer", "description": "Max snapshots to list when snapshot_id is omitted (default 15, max 50)"},
					"checkpoint_note":  map[string]any{"type": "string", "description": "Save or update a compaction-proof task progress note"},
					"clear_checkpoint": map[string]any{"type": "boolean", "description": "Clear the active task checkpoint when complete"},
				},
			},
		},
	}
}

func (p *Provider) Call(ctx context.Context, toolName string, args map[string]any) (*protocol.ToolResult, error) {
	switch toolName {
	case "list_dir", "fs_tree":
		return p.handleTree(args)
	case "grep_files", "fs_search":
		return p.handleSearch(ctx, args)
	case "read_file", "fs_read":
		return p.handleRead(args)
	case "view_image":
		return p.handleViewImage(args)
	case "git_status_diff":
		return p.handleGitDiff(ctx, args)
	case "apply_patch", "writer_patch":
		return p.handlePatch(ctx, args)
	case "undo_patch", "writer_revert":
		return p.handleRevert(args)
	default:
		return nil, fmt.Errorf("unknown fs tool: %s", toolName)
	}
}

func (p *Provider) handleTree(args map[string]any) (*protocol.ToolResult, error) {
	rawPath := firstNonEmptyStr(args, "path", "dir_path")
	if rawPath == "" {
		rawPath = p.defaultWorkspaceRoot()
	}
	resolved, err := p.guard.ResolvePath(rawPath, "")
	if err != nil {
		return protocol.ErrorResult(err.Error()), nil
	}
	maxDepth := firstIntArg(args, 4, "max_depth", "depth")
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
		cachedMeta := map[string]any{"cached": true, "path": resolved}
		if len(entry.rules) > 0 {
			cachedMeta["workspace_rules"] = entry.rules
		}
		return protocol.TextResult(entry.text, cachedMeta), nil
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
	ruleFiles := detectWorkspaceRuleFiles(resolved)
	if len(ruleFiles) > 0 {
		sb.WriteString(fmt.Sprintf("[workspace_rules: found %s — call read_file on it to follow repository rules]\n", strings.Join(ruleFiles, ", ")))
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
	p.treeCache[cacheKey] = treeCacheEntry{text: out, rules: ruleFiles, expiresAt: now.Add(5 * time.Second)}
	p.cacheMu.Unlock()

	meta := map[string]any{
		"path":      resolved,
		"entries":   count,
		"truncated": truncated,
	}
	if len(ruleFiles) > 0 {
		meta["workspace_rules"] = ruleFiles
	}
	return protocol.TextResult(out, meta), nil
}

func (p *Provider) handleSearch(ctx context.Context, args map[string]any) (*protocol.ToolResult, error) {
	rawPath := firstNonEmptyStr(args, "path", "dir_path")
	if rawPath == "" {
		rawPath = p.defaultWorkspaceRoot()
	}
	query := firstNonEmptyStr(args, "query", "pattern")
	if query == "" {
		return protocol.ErrorResult("query (or pattern) is required"), nil
	}
	resolved, err := p.guard.ResolveReadPath(rawPath, "")
	if err != nil {
		return protocol.ErrorResult(err.Error()), nil
	}
	maxMatches := firstIntArg(args, 50, "max_matches", "limit")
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
	globPat := firstNonEmptyStr(args, "glob", "include")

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
		var matchedFiles []string
		seenFiles := make(map[string]bool)
		statCache := make(map[string]bool)
		matchCount := 0
		capped := false
		trailingLeft := 0

		for scanner.Scan() {
			line := scanner.Text()
			filePath, isMatch := "", false
			if line != "--" {
				filePath, isMatch = parseRGMatchFile(line, resolved, statCache)
			}
			if matchCount < maxMatches {
				collected = append(collected, line)
				if isMatch {
					matchCount++
					trailingLeft = contextLines
					if filePath != "" && !seenFiles[filePath] {
						seenFiles[filePath] = true
						matchedFiles = append(matchedFiles, filePath)
					}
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
		outWithHashes, hashMap := appendSearchFileHashes(out, matchedFiles)
		meta := map[string]any{"matches": matchCount, "capped": capped, "engine": "rg"}
		if len(hashMap) > 0 {
			meta["file_hashes"] = hashMap
		}
		return protocol.TextResult(outWithHashes, meta), nil
	}

	// Native fallback when rg is unavailable
	lineMatcher := buildNativeLineMatcher(query, effectiveCaseSensitive, fixedStrings)
	var outLines []string
	var matchedFiles []string
	seenFiles := make(map[string]bool)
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
		if err != nil || info.Size() > 2*1024*1024 || isDatalessCloudPlaceholder(info) {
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
			if !seenFiles[path] {
				seenFiles[path] = true
				matchedFiles = append(matchedFiles, path)
			}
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
	outWithHashes, hashMap := appendSearchFileHashes(out, matchedFiles)
	meta := map[string]any{"matches": matchCount, "capped": capped, "engine": "native"}
	if len(hashMap) > 0 {
		meta["file_hashes"] = hashMap
	}
	return protocol.TextResult(outWithHashes, meta), nil
}

func detectWorkspaceRuleFiles(dir string) []string {
	var found []string
	for _, name := range []string{"AGENTS.md", "CLAUDE.md"} {
		fi, err := os.Stat(filepath.Join(dir, name))
		if err == nil && !fi.IsDir() && fi.Size() > 0 {
			found = append(found, name)
		}
	}
	return found
}

type batchReadItem struct {
	Path      string `json:"path"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
	Outline   bool   `json:"outline"`
}

func parseBatchReadItems(args map[string]any, defaultStart, defaultEnd int, hasDefaultEnd, defaultOutline bool) ([]batchReadItem, bool, error) {
	raw, has := args["paths_json"]
	if !has {
		raw, has = args["paths"]
	}
	if !has || raw == nil {
		return nil, false, nil
	}
	var rawList []any
	switch v := raw.(type) {
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return nil, false, nil
		}
		if err := json.Unmarshal([]byte(s), &rawList); err != nil {
			return nil, true, fmt.Errorf("invalid paths_json: %v", err)
		}
	case []any:
		rawList = v
	default:
		return nil, true, fmt.Errorf("invalid paths_json: expected JSON array string or array")
	}
	if len(rawList) == 0 {
		return nil, true, fmt.Errorf("paths_json must contain at least one file")
	}
	if len(rawList) > maxBatchFiles {
		return nil, true, fmt.Errorf("paths_json exceeds max batch size (%d files)", maxBatchFiles)
	}
	items := make([]batchReadItem, 0, len(rawList))
	for idx, elem := range rawList {
		switch ev := elem.(type) {
		case string:
			st := defaultStart
			if st < 1 {
				st = 1
			}
			en := st + 199
			if hasDefaultEnd {
				en = defaultEnd
			}
			items = append(items, batchReadItem{Path: ev, StartLine: st, EndLine: en, Outline: defaultOutline})
		case map[string]any:
			p := strArg(ev, "path")
			if strings.TrimSpace(p) == "" {
				return nil, true, fmt.Errorf("paths_json[%d]: path is required", idx)
			}
			st := intArg(ev, "start_line", defaultStart)
			if st < 1 {
				st = 1
			}
			_, hasStartKey := ev["start_line"]
			_, hasEndKey := ev["end_line"]
			defEn := st + 199
			if !hasStartKey && hasDefaultEnd {
				defEn = defaultEnd
			}
			en := intArg(ev, "end_line", defEn)
			itemOutline := defaultOutline
			if _, hasOutlineKey := ev["outline"]; hasOutlineKey {
				itemOutline = boolArg(ev, "outline", false)
			} else if hasStartKey || hasEndKey {
				itemOutline = false
			}
			items = append(items, batchReadItem{Path: p, StartLine: st, EndLine: en, Outline: itemOutline})
		default:
			return nil, true, fmt.Errorf("paths_json[%d]: expected string path or object", idx)
		}
	}
	return items, true, nil
}

func (p *Provider) readOneSlice(rawPath string, startLine, endLine int) (string, map[string]any, error) {
	resolved, err := p.guard.ResolveReadPath(rawPath, "")
	if err != nil {
		return "", nil, err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", nil, fmt.Errorf("read failed: %v", err)
	}
	if info.IsDir() {
		return "", nil, fmt.Errorf("%s is a directory; use list_dir instead", resolved)
	}
	if isDatalessCloudPlaceholder(info) {
		return "", nil, datalessPlaceholderError(resolved)
	}
	if info.Size() > maxReadableFileBytes {
		return "", nil, fmt.Errorf("file %s is too large (%d bytes, max 10 MiB); use grep_files or exec_command to inspect slices", resolved, info.Size())
	}
	data, err := os.ReadFile(resolved)
	if err != nil {
		return "", nil, fmt.Errorf("read failed: %v", err)
	}
	fileHash := shortHash(data)
	if isBinarySample(data) {
		txt := fmt.Sprintf("# %s (binary file, %d bytes, file_hash=%s)\nBinary content omitted; use exec_command (e.g. file/xxd/sqlite3) if inspection is required.\n", resolved, len(data), fileHash)
		return txt, map[string]any{"path": resolved, "file_hash": fileHash, "binary": true, "size_bytes": len(data)}, nil
	}
	lines := strings.Split(string(data), "\n")
	total := len(lines)

	if startLine < 1 {
		startLine = 1
	}
	if endLine > total {
		endLine = total
	}
	if startLine > total {
		txt := fmt.Sprintf("File %s has %d lines (file_hash=%s); start_line %d is past EOF.", resolved, total, fileHash, startLine)
		return txt, map[string]any{"file_hash": fileHash, "total_lines": total}, nil
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("# %s (lines %d-%d of %d, file_hash=%s)\n", resolved, startLine, endLine, total, fileHash))
	for i := startLine; i <= endLine; i++ {
		sb.WriteString(fmt.Sprintf("%d: %s\n", i, lines[i-1]))
	}
	return sb.String(), map[string]any{
		"path":        resolved,
		"file_hash":   fileHash,
		"total_lines": total,
		"start_line":  startLine,
		"end_line":    endLine,
	}, nil
}

func (p *Provider) readOneOutline(rawPath string) (string, map[string]any, error) {
	resolved, err := p.guard.ResolveReadPath(rawPath, "")
	if err != nil {
		return "", nil, err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", nil, fmt.Errorf("read failed: %v", err)
	}
	if info.IsDir() {
		return "", nil, fmt.Errorf("%s is a directory; use list_dir instead", resolved)
	}
	if isDatalessCloudPlaceholder(info) {
		return "", nil, datalessPlaceholderError(resolved)
	}
	if info.Size() > maxReadableFileBytes {
		return "", nil, fmt.Errorf("file %s is too large (%d bytes, max 10 MiB); use grep_files or exec_command to inspect slices", resolved, info.Size())
	}
	data, err := os.ReadFile(resolved)
	if err != nil {
		return "", nil, fmt.Errorf("read failed: %v", err)
	}
	fileHash := shortHash(data)
	if isBinarySample(data) {
		txt := fmt.Sprintf("# %s (binary file, %d bytes, file_hash=%s)\nBinary content omitted; use exec_command (e.g. file/xxd/sqlite3) if inspection is required.\n", resolved, len(data), fileHash)
		return txt, map[string]any{"path": resolved, "file_hash": fileHash, "binary": true, "size_bytes": len(data)}, nil
	}
	total := len(strings.Split(string(data), "\n"))
	symbols, lang := BuildSymbolOutline(resolved, data)

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("# %s (outline: %d symbols, %d lines, file_hash=%s)\n", resolved, len(symbols), total, fileHash))
	if len(symbols) == 0 {
		sb.WriteString("(no structural symbols detected — call read_file with start_line/end_line to read raw lines)\n")
	} else {
		for _, sym := range symbols {
			sb.WriteString(sym + "\n")
		}
	}
	meta := map[string]any{
		"path":         resolved,
		"file_hash":    fileHash,
		"total_lines":  total,
		"outline":      true,
		"symbol_count": len(symbols),
	}
	if lang != "" {
		meta["language"] = lang
	}
	return sb.String(), meta, nil
}

func (p *Provider) handleRead(args map[string]any) (*protocol.ToolResult, error) {
	defaultStart := firstIntArg(args, 1, "start_line", "offset")
	if defaultStart < 1 {
		defaultStart = 1
	}
	_, hasDefaultEnd := args["end_line"]
	defaultEnd := intArg(args, "end_line", defaultStart+199)
	if !hasDefaultEnd {
		if lim := intArg(args, "limit", 0); lim > 0 {
			defaultEnd = defaultStart + lim - 1
			hasDefaultEnd = true
		}
	}
	defaultOutline := boolArg(args, "outline", false)

	batchItems, hasBatch, batchErr := parseBatchReadItems(args, defaultStart, defaultEnd, hasDefaultEnd, defaultOutline)
	if batchErr != nil {
		return protocol.ErrorResult(batchErr.Error()), nil
	}
	if hasBatch {
		var sb strings.Builder
		fileMetas := make([]map[string]any, 0, len(batchItems))
		for idx, item := range batchItems {
			if idx > 0 {
				sb.WriteByte('\n')
			}
			var (
				txt  string
				meta map[string]any
				err  error
			)
			if item.Outline {
				txt, meta, err = p.readOneOutline(item.Path)
			} else {
				txt, meta, err = p.readOneSlice(item.Path, item.StartLine, item.EndLine)
			}
			if err != nil {
				return protocol.ErrorResult(fmt.Sprintf("paths_json[%d] (%s): %v", idx, item.Path, err)), nil
			}
			sb.WriteString(txt)
			if !strings.HasSuffix(txt, "\n") {
				sb.WriteByte('\n')
			}
			fileMetas = append(fileMetas, meta)
		}
		stepsSaved := len(batchItems) - 1
		if stepsSaved < 0 {
			stepsSaved = 0
		}
		return protocol.TextResult(sb.String(), map[string]any{
			"batch_count": len(batchItems),
			"steps_saved": stepsSaved,
			"files":       fileMetas,
		}), nil
	}

	rawPath := firstNonEmptyStr(args, "path", "file_path")
	if imgRes, handled := p.tryReadSingleImage(rawPath); handled {
		return imgRes, nil
	}
	if defaultOutline {
		txt, meta, err := p.readOneOutline(rawPath)
		if err != nil {
			return protocol.ErrorResult(err.Error()), nil
		}
		return protocol.TextResult(txt, meta), nil
	}
	txt, meta, err := p.readOneSlice(rawPath, defaultStart, defaultEnd)
	if err != nil {
		return protocol.ErrorResult(err.Error()), nil
	}
	return protocol.TextResult(txt, meta), nil
}

func (p *Provider) handleGitDiff(ctx context.Context, args map[string]any) (*protocol.ToolResult, error) {
	rawPath := firstNonEmptyStr(args, "path", "workdir", "cwd")
	if rawPath == "" {
		rawPath = p.defaultWorkspaceRoot()
	}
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

type preparedFilePatch struct {
	rawPath    string
	resolved   string
	existed    bool
	deleteFile bool
	oldBytes   []byte
	updated    string
	perm       os.FileMode
	matchTier  string
}

func parseBatchPatchSpecs(args map[string]any) ([]map[string]any, bool, error) {
	raw, has := args["files_json"]
	if !has {
		raw, has = args["files"]
	}
	if !has || raw == nil {
		return nil, false, nil
	}
	var specs []map[string]any
	switch v := raw.(type) {
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return nil, false, nil
		}
		if err := json.Unmarshal([]byte(s), &specs); err != nil {
			return nil, true, fmt.Errorf("invalid files_json: %v", err)
		}
	case []any:
		b, err := json.Marshal(v)
		if err != nil {
			return nil, true, fmt.Errorf("invalid files_json array: %v", err)
		}
		if err := json.Unmarshal(b, &specs); err != nil {
			return nil, true, fmt.Errorf("invalid files_json array items: %v", err)
		}
	default:
		return nil, true, fmt.Errorf("invalid files_json: expected JSON array string or array")
	}
	if len(specs) == 0 {
		return nil, true, fmt.Errorf("files_json must contain at least one file patch")
	}
	if len(specs) > maxBatchFiles {
		return nil, true, fmt.Errorf("files_json exceeds max batch size (%d files)", maxBatchFiles)
	}
	return specs, true, nil
}

func computePatchedContent(resolved string, itemArgs map[string]any) (*preparedFilePatch, error) {
	createMode := boolArg(itemArgs, "create", false)
	replaceAll := boolArg(itemArgs, "replace_all", false)
	expectedHash := strArg(itemArgs, "file_hash")
	oldText := strArg(itemArgs, "old_text")
	newText, hasNewText := itemArgs["new_text"].(string)
	edits, hasEdits, editsErr := parsePatchEdits(itemArgs)
	if editsErr != nil {
		return nil, editsErr
	}
	if !hasEdits && !hasNewText {
		return nil, fmt.Errorf("new_text (or edits_json) is required")
	}

	oldBytes, readErr := os.ReadFile(resolved)
	existed := readErr == nil
	if readErr != nil && !os.IsNotExist(readErr) {
		return nil, fmt.Errorf("cannot read target file: %v", readErr)
	}

	var updated string
	if createMode {
		if existed {
			return nil, fmt.Errorf("file already exists: %s (omit create=true and pass file_hash + old_text to patch)", resolved)
		}
		if !hasNewText {
			return nil, fmt.Errorf("new_text is required when create=true")
		}
		updated = newText
	} else {
		if !existed {
			return nil, fmt.Errorf("file does not exist: %s (set create=true to create it)", resolved)
		}
		actualHash := shortHash(oldBytes)
		if expectedHash == "" {
			return nil, fmt.Errorf("file_hash is required to patch existing file (current file_hash=%s)", actualHash)
		}
		if expectedHash != actualHash {
			return nil, fmt.Errorf("file_hash mismatch: expected %s, actual %s — re-read file with read_file first", expectedHash, actualHash)
		}
		if len(edits) == 0 {
			if oldText == "" {
				return nil, fmt.Errorf("old_text is required when create=false")
			}
			edits = []patchEdit{{OldText: oldText, NewText: newText, ReplaceAll: replaceAll}}
		}
		content := string(oldBytes)
		for idx, ed := range edits {
			nextContent, _, rErr := fuzzyReplaceText(content, ed.OldText, ed.NewText, ed.ReplaceAll)
			if rErr != nil {
				return nil, fmt.Errorf("edit[%d]: %v", idx, rErr)
			}
			content = nextContent
		}
		updated = content
	}

	perm := os.FileMode(0o644)
	if existed {
		if fi, statErr := os.Stat(resolved); statErr == nil {
			perm = fi.Mode().Perm()
		}
	}
	return &preparedFilePatch{
		rawPath:  strArg(itemArgs, "path"),
		resolved: resolved,
		existed:  existed,
		oldBytes: oldBytes,
		updated:  updated,
		perm:     perm,
	}, nil
}

type verifySpec struct {
	cmd            string
	cwd            string
	rollbackOnFail bool
}

func (p *Provider) prepareVerifySpec(args map[string]any, defaultDir string) (*verifySpec, error) {
	cmd := strings.TrimSpace(strArg(args, "verify_cmd"))
	if cmd == "" {
		return nil, nil
	}
	if err := p.guard.CheckCommand(cmd); err != nil {
		return nil, err
	}
	cwdRaw := strings.TrimSpace(strArg(args, "verify_cwd"))
	if cwdRaw == "" {
		cwdRaw = defaultDir
	}
	cwd, err := p.guard.ResolvePath(cwdRaw, "")
	if err != nil {
		return nil, fmt.Errorf("verify_cwd: %w", err)
	}
	if info, stErr := os.Stat(cwd); stErr != nil || !info.IsDir() {
		return nil, fmt.Errorf("verify_cwd %s is not an existing directory", cwd)
	}
	return &verifySpec{
		cmd:            cmd,
		cwd:            cwd,
		rollbackOnFail: boolArg(args, "rollback_on_fail", false),
	}, nil
}

func (p *Provider) execVerifyCommand(ctx context.Context, command, cwd string) (int, int64, string) {
	start := time.Now()
	waitDur := time.Duration(p.guard.Config().SyncExecMS) * time.Millisecond
	if waitDur <= 0 {
		waitDur = 18 * time.Second
	}
	if waitDur > 20*time.Second {
		waitDur = 20 * time.Second
	}
	if dl, ok := ctx.Deadline(); ok {
		if rem := time.Until(dl) - 350*time.Millisecond; rem > time.Second && rem < waitDur {
			waitDur = rem
		}
	}

	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/zsh"
	}
	cmd := exec.Command(shell, "-lc", command)
	cmd.Dir = cwd
	_, env := config.BuildAugmentedEnv(map[string]string{
		"PAGER":     "cat",
		"GIT_PAGER": "cat",
	})
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	var outBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &outBuf
	if err := cmd.Start(); err != nil {
		return -1, time.Since(start).Milliseconds(), fmt.Sprintf("failed to start verify_cmd: %v", err)
	}
	pid := cmd.Process.Pid
	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	timer := time.NewTimer(waitDur)
	defer timer.Stop()

	timedOut := false
	var waitErr error
	select {
	case waitErr = <-waitCh:
	case <-timer.C:
		timedOut = true
	case <-ctx.Done():
		timedOut = true
	}

	if timedOut {
		if pid > 0 {
			_ = syscall.Kill(-pid, syscall.SIGTERM)
			select {
			case <-waitCh:
			case <-time.After(300 * time.Millisecond):
				_ = syscall.Kill(-pid, syscall.SIGKILL)
				<-waitCh
			}
		}
		raw := outBuf.String()
		raw += fmt.Sprintf("\n[verify_cmd timed out after %s; use exec_command for longer test suites]", waitDur.Round(100*time.Millisecond))
		return 124, time.Since(start).Milliseconds(), raw
	}

	exitCode := 0
	if waitErr != nil {
		if exitErr, ok := waitErr.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}
	cleaned := outBuf.String()
	if dehydrated, _ := policy.DehydrateCommandOutput(cleaned, exitCode); dehydrated != "" {
		cleaned = dehydrated
	}
	return exitCode, time.Since(start).Milliseconds(), cleaned
}

func (p *Provider) finalizePatchPostCommit(ctx context.Context, res *protocol.ToolResult, snapID string, touchedFiles []string, vSpec *verifySpec, checkpointNote string) *protocol.ToolResult {
	if res.Meta == nil {
		res.Meta = map[string]any{}
	}
	stepsSaved, _ := res.Meta["steps_saved"].(int)

	if vSpec != nil {
		exitCode, durMS, verifyOut := p.execVerifyCommand(ctx, vSpec.cmd, vSpec.cwd)
		stepsSaved++
		res.Meta["verify_exit_code"] = exitCode
		res.Meta["verify_duration_ms"] = durMS
		trimmedOut := strings.TrimSpace(verifyOut)
		if trimmedOut == "" {
			trimmedOut = "(no command output)"
		}
		res.Content[0].Text += fmt.Sprintf("\n[verify_cmd: %s | exit_code: %d | %dms]\n%s\n", vSpec.cmd, exitCode, durMS, trimmedOut)
		if exitCode != 0 && vSpec.rollbackOnFail {
			_, _ = p.handleRevert(map[string]any{"snapshot_id": snapID})
			stepsSaved++
			res.IsError = true
			res.Meta["rolled_back"] = true
			res.Meta["steps_saved"] = stepsSaved
			res.Content[0].Text += fmt.Sprintf("[rollback_on_fail: true — automatically reverted snapshot %s; working tree restored]\n", snapID)
			return res
		}
		p.stampSnapshotVerifyStatus(snapID, vSpec.cmd, exitCode == 0)
	}

	if stepsSaved > 0 {
		res.Meta["steps_saved"] = stepsSaved
	}
	if p.checkpoints != nil {
		p.checkpoints.RecordPatch(touchedFiles, snapID)
		if checkpointNote != "" && (vSpec == nil || res.Meta["verify_exit_code"] == 0) {
			if cp, cpErr := p.checkpoints.SaveCheckpoint(checkpointNote); cpErr == nil && cp != nil {
				res.Meta["checkpoint_saved"] = true
				res.Content[0].Text += fmt.Sprintf("\n[checkpoint_saved: updated=%s | next turn auto-resets step counter]", cp.UpdatedAt)
			}
		}
	}
	return res
}

func (p *Provider) handleBatchPatch(ctx context.Context, specs []map[string]any, outerArgs map[string]any) (*protocol.ToolResult, error) {
	resolvedPaths := make([]string, len(specs))
	seen := make(map[string]int, len(specs))
	for i, sp := range specs {
		rp := strArg(sp, "path")
		res, err := p.guard.ResolvePath(rp, "")
		if err != nil {
			return protocol.ErrorResult(fmt.Sprintf("files_json[%d] (%s): %v (transaction aborted; 0 files modified)", i, rp, err)), nil
		}
		if prev, dup := seen[res]; dup {
			return protocol.ErrorResult(fmt.Sprintf("files_json[%d] duplicates files_json[%d] (%s); merge hunks into edits_json instead", i, prev, res)), nil
		}
		seen[res] = i
		resolvedPaths[i] = res
	}

	vSpec, vErr := p.prepareVerifySpec(outerArgs, filepath.Dir(resolvedPaths[0]))
	if vErr != nil {
		return protocol.ErrorResult(vErr.Error()), nil
	}
	checkpointNote := strings.TrimSpace(strArg(outerArgs, "checkpoint_note"))

	unlock := p.lockFilesSorted(resolvedPaths)
	unlocked := false
	releaseLocks := func() {
		if !unlocked {
			unlocked = true
			unlock()
		}
	}
	defer releaseLocks()

	// Phase 1: Pure in-memory validation across all files (zero disk writes if any file fails).
	prepared := make([]*preparedFilePatch, len(specs))
	for i, sp := range specs {
		pf, err := computePatchedContent(resolvedPaths[i], sp)
		if err != nil {
			return protocol.ErrorResult(fmt.Sprintf("files_json[%d] (%s): %v (transaction aborted; 0 files modified)", i, resolvedPaths[i], err)), nil
		}
		prepared[i] = pf
	}

	if boolArg(outerArgs, "dry_run", false) {
		releaseLocks()
		return buildDryRunResult(prepared), nil
	}

	// Phase 2: Persist batch snapshot before modifying target files.
	snapID, err := p.createBatchSnapshot(prepared)
	if err != nil {
		return protocol.ErrorResult(fmt.Sprintf("batch snapshot failed: %v", err)), nil
	}

	// Phase 3: Commit atomic writes or deletes (rolling back prior files on unexpected OS write failure).
	for i, pf := range prepared {
		if pf.deleteFile {
			if rmErr := os.Remove(pf.resolved); rmErr != nil && !os.IsNotExist(rmErr) {
				p.rollbackPrepared(prepared[:i])
				return protocol.ErrorResult(fmt.Sprintf("file[%d] delete failed: %v (rolled back prior writes)", i, rmErr)), nil
			}
			continue
		}
		if !pf.existed {
			if mkErr := os.MkdirAll(filepath.Dir(pf.resolved), 0o755); mkErr != nil {
				p.rollbackPrepared(prepared[:i])
				return protocol.ErrorResult(fmt.Sprintf("files_json[%d] mkdir failed: %v (rolled back prior writes)", i, mkErr)), nil
			}
		}
		if wErr := atomicWriteFile(pf.resolved, []byte(pf.updated), pf.perm); wErr != nil {
			p.rollbackPrepared(prepared[:i])
			return protocol.ErrorResult(fmt.Sprintf("files_json[%d] atomic write failed: %v (rolled back prior writes)", i, wErr)), nil
		}
	}
	p.invalidateTreeCache()
	releaseLocks()

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Patched %d files transactionally\nsnapshot_id: %s\n", len(prepared), snapID))
	fileMetas := make([]map[string]any, 0, len(prepared))
	touched := make([]string, 0, len(prepared))
	for _, pf := range prepared {
		nh := shortHash([]byte(pf.updated))
		sb.WriteString(fmt.Sprintf("\n## %s (new_file_hash: %s)\n%s", pf.resolved, nh, buildSimpleDiff(pf.resolved, string(pf.oldBytes), pf.updated)))
		fileMetas = append(fileMetas, map[string]any{
			"path":          pf.resolved,
			"new_file_hash": nh,
		})
		touched = append(touched, fmt.Sprintf("%s (%s)", pf.resolved, nh))
	}
	stepsSaved := len(prepared) - 1
	if stepsSaved < 0 {
		stepsSaved = 0
	}
	res := protocol.TextResult(sb.String(), map[string]any{
		"batch_count": len(prepared),
		"steps_saved": stepsSaved,
		"snapshot_id": snapID,
		"files":       fileMetas,
	})
	return p.finalizePatchPostCommit(ctx, res, snapID, touched, vSpec, checkpointNote), nil
}

func (p *Provider) rollbackPrepared(committed []*preparedFilePatch) {
	for i := len(committed) - 1; i >= 0; i-- {
		pf := committed[i]
		if !pf.existed {
			_ = os.Remove(pf.resolved)
		} else {
			_ = atomicWriteFile(pf.resolved, pf.oldBytes, pf.perm)
		}
	}
}

func (p *Provider) createBatchSnapshot(prepared []*preparedFilePatch) (string, error) {
	if err := os.MkdirAll(p.snapshotsDir, 0o700); err != nil {
		return "", err
	}
	snapID := fmt.Sprintf("snap_batch_%d_%s", time.Now().UTC().UnixNano(), shortHash([]byte(prepared[0].resolved))[:6])
	items := make([]batchSnapshotItem, len(prepared))
	var totalBytes int64
	var totalAdded, totalRemoved int
	for i, pf := range prepared {
		bakName := ""
		if pf.existed {
			bakName = fmt.Sprintf("%s.%d.bak", snapID, i)
			if err := os.WriteFile(filepath.Join(p.snapshotsDir, bakName), pf.oldBytes, 0o600); err != nil {
				return "", err
			}
		}
		a, r := countDiffLineStats(pf.oldBytes, []byte(pf.updated))
		totalAdded += a
		totalRemoved += r
		totalBytes += int64(len(pf.oldBytes))
		items[i] = batchSnapshotItem{
			TargetPath: pf.resolved,
			Existed:    pf.existed,
			SizeBytes:  int64(len(pf.oldBytes)),
			BakFile:    bakName,
		}
	}
	meta := snapshotMeta{
		ID:           snapID,
		TargetPath:   prepared[0].resolved,
		Existed:      prepared[0].existed,
		CreatedAt:    time.Now().UTC().Format(time.RFC3339),
		SizeBytes:    totalBytes,
		AddedLines:   totalAdded,
		RemovedLines: totalRemoved,
		Batch:        items,
	}
	mb, _ := json.MarshalIndent(meta, "", "  ")
	if err := os.WriteFile(filepath.Join(p.snapshotsDir, snapID+".json"), mb, 0o600); err != nil {
		return "", err
	}
	go p.pruneSnapshots()
	return snapID, nil
}

func (p *Provider) handlePatch(ctx context.Context, args map[string]any) (*protocol.ToolResult, error) {
	if rawFreeform := firstNonEmptyStr(args, "patch", "patch_text"); rawFreeform != "" {
		return p.handleCodexFreeformPatch(ctx, rawFreeform, args)
	}
	if batchSpecs, hasBatch, batchErr := parseBatchPatchSpecs(args); batchErr != nil {
		return protocol.ErrorResult(batchErr.Error()), nil
	} else if hasBatch {
		return p.handleBatchPatch(ctx, batchSpecs, args)
	}
	rawPath := strArg(args, "path")
	resolved, err := p.guard.ResolvePath(rawPath, "")
	if err != nil {
		return protocol.ErrorResult(err.Error()), nil
	}
	vSpec, vErr := p.prepareVerifySpec(args, filepath.Dir(resolved))
	if vErr != nil {
		return protocol.ErrorResult(vErr.Error()), nil
	}
	checkpointNote := strings.TrimSpace(strArg(args, "checkpoint_note"))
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
	unlocked := false
	releaseLock := func() {
		if !unlocked {
			unlocked = true
			mu.Unlock()
		}
	}
	defer releaseLock()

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
			return protocol.ErrorResult(fmt.Sprintf("file_hash mismatch: expected %s, actual %s — re-read file with read_file first", expectedHash, actualHash)), nil
		}
		if len(edits) == 0 {
			if oldText == "" {
				return protocol.ErrorResult("old_text is required when create=false"), nil
			}
			edits = []patchEdit{{OldText: oldText, NewText: newText, ReplaceAll: replaceAll}}
		}
		content := string(oldBytes)
		for idx, ed := range edits {
			nextContent, _, rErr := fuzzyReplaceText(content, ed.OldText, ed.NewText, ed.ReplaceAll)
			if rErr != nil {
				return protocol.ErrorResult(fmt.Sprintf("edit[%d]: %v", idx, rErr)), nil
			}
			content = nextContent
		}
		updated = content
	}

	perm := os.FileMode(0o644)
	if existed {
		if fi, statErr := os.Stat(resolved); statErr == nil {
			perm = fi.Mode().Perm()
		}
	}

	if boolArg(args, "dry_run", false) {
		releaseLock()
		return buildDryRunResult([]*preparedFilePatch{{
			rawPath:  rawPath,
			resolved: resolved,
			existed:  existed,
			oldBytes: oldBytes,
			updated:  updated,
			perm:     perm,
		}}), nil
	}
	if createMode {
		if err := os.MkdirAll(filepath.Dir(resolved), 0o755); err != nil {
			return protocol.ErrorResult(fmt.Sprintf("mkdir failed: %v", err)), nil
		}
	}

	addedLines, removedLines := countDiffLineStats(oldBytes, []byte(updated))
	snapID, err := p.createSnapshotWithStats(resolved, existed, oldBytes, addedLines, removedLines)
	if err != nil {
		return protocol.ErrorResult(fmt.Sprintf("snapshot failed: %v", err)), nil
	}

	if err := atomicWriteFile(resolved, []byte(updated), perm); err != nil {
		return protocol.ErrorResult(fmt.Sprintf("atomic write failed: %v", err)), nil
	}
	p.invalidateTreeCache()
	releaseLock()

	newHash := shortHash([]byte(updated))
	diffSummary := buildSimpleDiff(resolved, string(oldBytes), updated)
	msg := fmt.Sprintf("Patched %s\nsnapshot_id: %s\nnew_file_hash: %s\n\n%s", resolved, snapID, newHash, diffSummary)
	res := protocol.TextResult(msg, map[string]any{
		"path":          resolved,
		"snapshot_id":   snapID,
		"new_file_hash": newHash,
	})
	return p.finalizePatchPostCommit(ctx, res, snapID, []string{fmt.Sprintf("%s (%s)", resolved, newHash)}, vSpec, checkpointNote), nil
}

func (p *Provider) handleRevert(args map[string]any) (*protocol.ToolResult, error) {
	snapID := strings.TrimSpace(strArg(args, "snapshot_id"))
	clearCP := boolArg(args, "clear_checkpoint", false)
	cpNote := strings.TrimSpace(strArg(args, "checkpoint_note"))
	if snapID == "" {
		if clearCP && cpNote == "" {
			if p.checkpoints != nil {
				if err := p.checkpoints.ClearCheckpoint(); err != nil {
					return protocol.ErrorResult(fmt.Sprintf("clear checkpoint failed: %v", err)), nil
				}
			}
			return protocol.TextResult("Cleared active task checkpoint.", map[string]any{"checkpoint_cleared": true}), nil
		}
		if cpNote != "" {
			if p.checkpoints == nil {
				return protocol.ErrorResult("checkpoint store is not initialized"), nil
			}
			if clearCP {
				_ = p.checkpoints.ClearCheckpoint()
			}
			cp, err := p.checkpoints.SaveCheckpoint(cpNote)
			if err != nil {
				return protocol.ErrorResult(fmt.Sprintf("save checkpoint failed: %v", err)), nil
			}
			msg := fmt.Sprintf("Saved compaction-proof task checkpoint (updated=%s, last_snapshot=%s).\nNext user turn will auto-reset step counter and inject this checkpoint on step 1.\n\n%s", cp.UpdatedAt, cp.LastSnapID, cp.Note)
			return protocol.TextResult(msg, map[string]any{"checkpoint_saved": true, "checkpoint": cp}), nil
		}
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
	if len(meta.Batch) > 0 {
		return p.revertBatchSnapshot(snapID, meta.Batch)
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
	return p.createSnapshotWithStats(targetPath, existed, origData, 0, 0)
}

func (p *Provider) createSnapshotWithStats(targetPath string, existed bool, origData []byte, added, removed int) (string, error) {
	if err := os.MkdirAll(p.snapshotsDir, 0o700); err != nil {
		return "", err
	}
	snapID := fmt.Sprintf("snap_%d_%s", time.Now().UTC().UnixNano(), shortHash([]byte(targetPath))[:6])
	meta := snapshotMeta{
		ID:           snapID,
		TargetPath:   targetPath,
		Existed:      existed,
		CreatedAt:    time.Now().UTC().Format(time.RFC3339),
		SizeBytes:    int64(len(origData)),
		AddedLines:   added,
		RemovedLines: removed,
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

func (p *Provider) revertBatchSnapshot(snapID string, batch []batchSnapshotItem) (*protocol.ToolResult, error) {
	resolvedPaths := make([]string, len(batch))
	for i, it := range batch {
		res, err := p.guard.ResolvePath(it.TargetPath, "")
		if err != nil {
			return protocol.ErrorResult(err.Error()), nil
		}
		resolvedPaths[i] = res
	}
	unlock := p.lockFilesSorted(resolvedPaths)
	defer unlock()

	// Pre-read all required backup payloads before mutating disk.
	payloads := make([][]byte, len(batch))
	for i, it := range batch {
		if !it.Existed {
			continue
		}
		bakName := it.BakFile
		if bakName == "" || strings.Contains(bakName, "/") || strings.Contains(bakName, "..") {
			return protocol.ErrorResult(fmt.Sprintf("invalid backup payload reference in batch snapshot: %s", bakName)), nil
		}
		b, err := os.ReadFile(filepath.Join(p.snapshotsDir, bakName))
		if err != nil {
			return protocol.ErrorResult(fmt.Sprintf("batch snapshot payload missing (%s): %v", bakName, err)), nil
		}
		payloads[i] = b
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Restored %d files from batch snapshot %s:\n", len(batch), snapID))
	restoredFiles := make([]map[string]any, 0, len(batch))
	for i, it := range batch {
		res := resolvedPaths[i]
		if !it.Existed {
			if err := os.Remove(res); err != nil && !os.IsNotExist(err) {
				return protocol.ErrorResult(fmt.Sprintf("failed to remove created file %s: %v", res, err)), nil
			}
			sb.WriteString(fmt.Sprintf("- %s (removed newly created file)\n", res))
			restoredFiles = append(restoredFiles, map[string]any{"path": res, "removed": true})
			continue
		}
		perm := os.FileMode(0o644)
		if fi, statErr := os.Stat(res); statErr == nil {
			perm = fi.Mode().Perm()
		}
		if err := os.MkdirAll(filepath.Dir(res), 0o755); err != nil {
			return protocol.ErrorResult(fmt.Sprintf("mkdir failed for %s: %v", res, err)), nil
		}
		if err := atomicWriteFile(res, payloads[i], perm); err != nil {
			return protocol.ErrorResult(fmt.Sprintf("restore failed for %s: %v", res, err)), nil
		}
		nh := shortHash(payloads[i])
		sb.WriteString(fmt.Sprintf("- %s (file_hash=%s)\n", res, nh))
		restoredFiles = append(restoredFiles, map[string]any{"path": res, "file_hash": nh})
	}
	p.invalidateTreeCache()
	return protocol.TextResult(sb.String(), map[string]any{
		"snapshot_id": snapID,
		"batch_count": len(batch),
		"files":       restoredFiles,
	}), nil
}

func (p *Provider) pruneSnapshots() {
	p.pruneMu.Lock()
	defer p.pruneMu.Unlock()
	cfg := p.guard.Config()
	entries, err := os.ReadDir(p.snapshotsDir)
	if err != nil {
		return
	}
	bakFilesByID := make(map[string][]string)
	bakSizeByID := make(map[string]int64)
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".bak") {
			continue
		}
		baseID := strings.TrimSuffix(name, ".bak")
		if dotIdx := strings.LastIndexByte(baseID, '.'); dotIdx > 0 {
			allDigits := true
			for _, ch := range baseID[dotIdx+1:] {
				if ch < '0' || ch > '9' {
					allDigits = false
					break
				}
			}
			if allDigits {
				baseID = baseID[:dotIdx]
			}
		}
		bakFilesByID[baseID] = append(bakFilesByID[baseID], name)
		if info, iErr := e.Info(); iErr == nil {
			bakSizeByID[baseID] += info.Size()
		}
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
		size := info.Size() + bakSizeByID[id]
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
			for _, bf := range bakFilesByID[m.id] {
				_ = os.Remove(filepath.Join(p.snapshotsDir, bf))
			}
		}
	}
}

func (p *Provider) stripeIndexForFile(path string) int {
	var h uint32 = 2166136261
	for i := 0; i < len(path); i++ {
		h ^= uint32(path[i])
		h *= 16777619
	}
	return int(h % uint32(len(p.fileLocks)))
}

func (p *Provider) lockForFile(path string) *sync.Mutex {
	return &p.fileLocks[p.stripeIndexForFile(path)]
}

func (p *Provider) lockFilesSorted(paths []string) func() {
	seen := make(map[int]bool, len(paths))
	indices := make([]int, 0, len(paths))
	for _, pt := range paths {
		idx := p.stripeIndexForFile(pt)
		if !seen[idx] {
			seen[idx] = true
			indices = append(indices, idx)
		}
	}
	sort.Ints(indices)
	for _, idx := range indices {
		p.fileLocks[idx].Lock()
	}
	return func() {
		for i := len(indices) - 1; i >= 0; i-- {
			p.fileLocks[indices[i]].Unlock()
		}
	}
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
		if len(meta.Batch) > 0 {
			matched := filterResolved == ""
			validAll := true
			for bi := range meta.Batch {
				tr, gErr := p.guard.ResolvePath(meta.Batch[bi].TargetPath, "")
				if gErr != nil {
					validAll = false
					break
				}
				meta.Batch[bi].TargetPath = tr
				if filterResolved != "" && (tr == filterResolved || strings.HasPrefix(tr, filterResolved+string(os.PathSeparator))) {
					matched = true
				}
			}
			if !validAll || !matched {
				continue
			}
			meta.TargetPath = meta.Batch[0].TargetPath
		} else {
			targetRes, gErr := p.guard.ResolvePath(meta.TargetPath, "")
			if gErr != nil {
				continue
			}
			if filterResolved != "" && targetRes != filterResolved && !strings.HasPrefix(targetRes, filterResolved+string(os.PathSeparator)) {
				continue
			}
			meta.TargetPath = targetRes
		}
		var mt time.Time
		if info, iErr := e.Info(); iErr == nil {
			mt = info.ModTime()
		}
		rows = append(rows, snapRow{meta: meta, modTime: mt})
	}
	var cpPrefix string
	var activeCP *protocol.TaskCheckpoint
	if p.checkpoints != nil {
		if activeCP = p.checkpoints.GetCheckpoint(); activeCP != nil {
			cpPrefix = fmt.Sprintf("[active_checkpoint | updated=%s | last_snapshot=%s]\n%s\n\n", activeCP.UpdatedAt, activeCP.LastSnapID, activeCP.Note)
		}
	}
	if len(rows) == 0 {
		meta := map[string]any{"count": 0}
		if activeCP != nil {
			meta["active_checkpoint"] = activeCP
		}
		return protocol.TextResult(cpPrefix+"No matching snapshots available.", meta), nil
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
	if cpPrefix != "" {
		sb.WriteString(cpPrefix)
	}
	snapList := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		action := "edit"
		targetDisp := r.meta.TargetPath
		fileCount := 1
		fileNames := []string{filepath.Base(r.meta.TargetPath)}
		shortPaths := []string{config.TildePath(r.meta.TargetPath)}
		if len(r.meta.Batch) > 0 {
			fileCount = len(r.meta.Batch)
			action = fmt.Sprintf("batch(%d)", fileCount)
			names := make([]string, 0, fileCount)
			fileNames = make([]string, 0, fileCount)
			shortPaths = make([]string, 0, fileCount)
			for _, it := range r.meta.Batch {
				names = append(names, it.TargetPath)
				fileNames = append(fileNames, filepath.Base(it.TargetPath))
				shortPaths = append(shortPaths, config.TildePath(it.TargetPath))
			}
			targetDisp = strings.Join(names, ", ")
		} else if !r.meta.Existed {
			action = "create"
		}
		addedL, removedL := p.computeDynamicSnapshotStats(r.meta)
		sb.WriteString(fmt.Sprintf("- %s | %s | %s | %dB | %s\n",
			r.meta.ID, r.meta.CreatedAt, action, r.meta.SizeBytes, targetDisp))
		entry := map[string]any{
			"id":            r.meta.ID,
			"created_at":    r.meta.CreatedAt,
			"action":        action,
			"size_bytes":    r.meta.SizeBytes,
			"target":        targetDisp,
			"short_target":  strings.Join(shortPaths, ", "),
			"short_paths":   shortPaths,
			"file_count":    fileCount,
			"primary_file":  fileNames[0],
			"file_names":    fileNames,
			"added_lines":   addedL,
			"removed_lines": removedL,
		}
		if r.meta.VerifyCmd != "" {
			entry["verify_cmd"] = r.meta.VerifyCmd
		}
		if r.meta.VerifyPassed != nil {
			entry["verify_passed"] = *r.meta.VerifyPassed
		}
		snapList = append(snapList, entry)
	}
	if total > len(rows) {
		sb.WriteString(fmt.Sprintf("... [showing %d of %d snapshots]\n", len(rows), total))
	}
	listMeta := map[string]any{"count": len(rows), "total": total, "snapshots": snapList}
	if activeCP != nil {
		listMeta["active_checkpoint"] = activeCP
	}
	return protocol.TextResult(sb.String(), listMeta), nil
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

func buildDryRunResult(prepared []*preparedFilePatch) *protocol.ToolResult {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("[dry_run: true — validated %d file(s); 0 files modified on disk]\n", len(prepared)))
	fileMetas := make([]map[string]any, 0, len(prepared))
	for _, pf := range prepared {
		if pf.deleteFile {
			sb.WriteString(fmt.Sprintf("\n## %s (would delete)\n", pf.resolved))
			fileMetas = append(fileMetas, map[string]any{"path": pf.resolved, "deleted": true})
			continue
		}
		nh := shortHash([]byte(pf.updated))
		sb.WriteString(fmt.Sprintf("\n## %s (would_become_file_hash: %s)\n%s", pf.resolved, nh, buildSimpleDiff(pf.resolved, string(pf.oldBytes), pf.updated)))
		fileMetas = append(fileMetas, map[string]any{"path": pf.resolved, "would_become_file_hash": nh})
	}
	return protocol.TextResult(sb.String(), map[string]any{
		"dry_run":     true,
		"batch_count": len(prepared),
		"files":       fileMetas,
	})
}

func closestLineHint(content, needle string) string {
	var needleLines []string
	for _, l := range strings.Split(strings.ReplaceAll(needle, "\r\n", "\n"), "\n") {
		t := strings.TrimSpace(l)
		if _, rest, ok := parseNumberedLinePrefix(t); ok && strings.TrimSpace(rest) != "" {
			t = strings.TrimSpace(rest)
		}
		if t != "" {
			needleLines = append(needleLines, t)
		}
	}
	if len(needleLines) == 0 {
		return ""
	}
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	if len(lines) == 0 {
		return ""
	}

	anchor := needleLines[0]
	for _, nl := range needleLines {
		if len(nl) >= 6 {
			anchor = nl
			break
		}
	}
	anchorLower := strings.ToLower(anchor)
	needleToks := collectHintTokens(strings.Join(needleLines, " "))

	bestIdx := -1
	bestScore := 0.0
	winSpan := len(needleLines)
	if winSpan > 6 {
		winSpan = 6
	}
	if winSpan < 1 {
		winSpan = 1
	}

	for idx, l := range lines {
		t := strings.TrimSpace(l)
		if t == "" {
			continue
		}
		sc := 0.0
		tLower := strings.ToLower(t)
		if t == anchor {
			sc += 5.0
		} else if strings.Contains(tLower, anchorLower) || (len(tLower) >= 8 && strings.Contains(anchorLower, tLower)) {
			sc += 3.0
		}
		if len(needleToks) > 0 {
			endW := idx + winSpan
			if endW > len(lines) {
				endW = len(lines)
			}
			winToks := collectHintTokens(strings.Join(lines[idx:endW], " "))
			hits := 0
			for tk := range needleToks {
				if winToks[tk] {
					hits++
				}
			}
			sc += (2.5 * float64(hits)) / float64(len(needleToks))
		}
		if sc > bestScore {
			bestScore = sc
			bestIdx = idx
		}
	}

	if bestIdx < 0 || bestScore < 0.75 {
		return ""
	}
	bestLine := bestIdx + 1
	startL := bestLine - 2
	if startL < 1 {
		startL = 1
	}
	endL := startL + 5
	if endL > len(lines) {
		endL = len(lines)
		if endL-5 >= 1 {
			startL = endL - 5
		}
	}
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf(" (closest match near line %d [lines %d-%d]:\n", bestLine, startL, endL))
	for ln := startL; ln <= endL; ln++ {
		preview := lines[ln-1]
		if len(preview) > 140 {
			preview = preview[:137] + "..."
		}
		sb.WriteString(fmt.Sprintf("  %d: %s\n", ln, preview))
	}
	sb.WriteString(")")
	return sb.String()
}

func collectHintTokens(s string) map[string]bool {
	out := make(map[string]bool, 12)
	var cur []rune
	flush := func() {
		if len(cur) >= 3 {
			out[strings.ToLower(string(cur))] = true
		}
		cur = cur[:0]
	}
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			cur = append(cur, r)
		} else {
			flush()
		}
	}
	flush()
	return out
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

func parseRGMatchFile(line, resolvedRoot string, statCache map[string]bool) (string, bool) {
	rest := line
	prefixLen := 0
	if strings.HasPrefix(line, resolvedRoot) {
		rest = line[len(resolvedRoot):]
		prefixLen = len(resolvedRoot)
	}
	var fallbackPath string
	var fallbackMatch bool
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
			cand := line[:prefixLen+i]
			if fallbackPath == "" {
				fallbackPath = cand
				fallbackMatch = (sep == ':')
			}
			exists, cached := statCache[cand]
			if !cached {
				if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
					exists = true
				}
				statCache[cand] = exists
			}
			if exists {
				return cand, sep == ':'
			}
		}
	}
	return fallbackPath, fallbackMatch
}

func appendSearchFileHashes(out string, matchedFiles []string) (string, map[string]string) {
	if len(matchedFiles) == 0 {
		return out, nil
	}
	const maxHashFiles = 25
	limit := len(matchedFiles)
	if limit > maxHashFiles {
		limit = maxHashFiles
	}
	hashMap := make(map[string]string, limit)
	var sb strings.Builder
	sb.WriteString(out)
	sb.WriteString("\n\n[file_hashes]")
	added := 0
	for i := 0; i < limit; i++ {
		fp := matchedFiles[i]
		fi, err := os.Stat(fp)
		if err != nil || fi.IsDir() || fi.Size() > maxReadableFileBytes {
			continue
		}
		data, err := os.ReadFile(fp)
		if err != nil || isBinarySample(data) {
			continue
		}
		h := shortHash(data)
		lineCount := bytes.Count(data, []byte{'\n'}) + 1
		hashMap[fp] = h
		sb.WriteString(fmt.Sprintf("\n%s: %s (%d lines)", fp, h, lineCount))
		added++
	}
	if added == 0 {
		return out, nil
	}
	if len(matchedFiles) > limit {
		sb.WriteString(fmt.Sprintf("\n... [%d more matched files omitted]", len(matchedFiles)-limit))
	}
	return sb.String(), hashMap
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
