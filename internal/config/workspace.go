package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

func timeAfter150ms() <-chan time.Time {
	return time.After(150 * time.Millisecond)
}

// CommonCodeDirNames lists standard macOS developer workspace directories under $HOME
// that are auto-allowed on fresh setup if they already exist on disk.
var CommonCodeDirNames = []string{
	"Developer",
	"Code",
	"workspace",
	"Workspace",
	"github",
	"GitHub",
	"src",
	"repos",
}

func canonicalizeMaybeMissing(p string) string {
	clean := filepath.Clean(p)
	if clean == "" || clean == "." {
		return clean
	}
	cur := clean
	var tail []string
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return filepath.Clean(resolved)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// TildePath formats an absolute path under the real user home directory as ~/... for
// clean human readability and screenshot privacy.
func TildePath(p string) string {
	if strings.TrimSpace(p) == "" {
		return p
	}
	rawClean := filepath.Clean(ExpandHome(p))
	home := canonicalizeMaybeMissing(RealUserHomeDir())
	clean := canonicalizeMaybeMissing(rawClean)
	if home != "" && home != "/" {
		if clean == home {
			return "~"
		}
		prefix := home + string(os.PathSeparator)
		if strings.HasPrefix(clean, prefix) {
			return "~/" + filepath.ToSlash(clean[len(prefix):])
		}
	}
	return rawClean
}

// DiscoverDefaultAllowedRoots returns the initial allowed_roots for a brand-new config.json:
// always ~/Documents and ~/Projects, plus any existing common developer folders under home.
func DiscoverDefaultAllowedRoots(home string) []string {
	if strings.TrimSpace(home) == "" {
		home = RealUserHomeDir()
	}
	roots := []string{
		filepath.Join(home, "Documents"),
		filepath.Join(home, "Projects"),
	}
	seen := map[string]bool{
		strings.ToLower(roots[0]): true,
		strings.ToLower(roots[1]): true,
	}
	for _, name := range CommonCodeDirNames {
		cand := filepath.Join(home, name)
		key := strings.ToLower(cand)
		if seen[key] {
			continue
		}
		if fi, err := os.Stat(cand); err == nil && fi.IsDir() {
			seen[key] = true
			roots = append(roots, cand)
		}
	}
	return roots
}

// SuggestAllowTarget computes a clean, user-friendly directory argument for `ggrav allow <dir>`
// when rawOrResolvedPath falls outside allowed_roots.
func SuggestAllowTarget(rawOrResolvedPath string) string {
	clean := canonicalizeMaybeMissing(ExpandHome(rawOrResolvedPath))
	home := canonicalizeMaybeMissing(RealUserHomeDir())
	if home != "" && home != "/" {
		prefix := home + string(os.PathSeparator)
		if strings.HasPrefix(clean, prefix) {
			rel := clean[len(prefix):]
			parts := strings.Split(filepath.ToSlash(rel), "/")
			if len(parts) >= 1 && parts[0] != "" && !strings.HasPrefix(parts[0], ".") {
				top := filepath.Join(home, parts[0])
				return TildePath(top)
			}
		}
	}
	if fi, err := os.Stat(clean); err == nil && !fi.IsDir() {
		return TildePath(filepath.Dir(clean))
	}
	return TildePath(clean)
}

// WorkspaceCandidate describes a suggested workspace root for the 3-step onboarding wizard.
type WorkspaceCandidate struct {
	Path      string `json:"path"`
	ShortPath string `json:"short_path"`
	Category  string `json:"category"` // "code" | "notes" | "data"
	LabelZh   string `json:"label_zh"`
	LabelEn   string `json:"label_en"`
	Exists    bool   `json:"exists"`
	Allowed   bool   `json:"allowed"`
}

// ExternalMCPSource describes a detected local MCP config file from Claude Code, Cursor, or Claude Desktop.
type ExternalMCPSource struct {
	ID            string   `json:"id"`
	Label         string   `json:"label"`
	ShortPath     string   `json:"short_path"`
	Exists        bool     `json:"exists"`
	ServerCount   int      `json:"server_count"`
	ServerNames   []string `json:"server_names"`
	AlreadyLinked bool     `json:"already_linked"`
}

// SetupEnvironment aggregates everything needed by `ggrav setup` and the Console Onboarding Wizard.
type SetupEnvironment struct {
	StdioCommand        string               `json:"stdio_command"`
	BinaryPath          string               `json:"binary_path"`
	ShortBinaryPath     string               `json:"short_binary_path"`
	SkillPath           string               `json:"skill_path"`
	ShortSkillPath      string               `json:"short_skill_path"`
	AllowedRoots        []string             `json:"allowed_roots"`
	ShortAllowedRoots   []string             `json:"short_allowed_roots"`
	Candidates          []WorkspaceCandidate `json:"candidates"`
	ExternalMCPs        []ExternalMCPSource  `json:"external_mcps"`
	CurrentMCPCount     int                  `json:"current_mcp_count"`
	CurrentMCPNames     []string             `json:"current_mcp_names"`
	MCPConfigIsSymlink  bool                 `json:"mcp_config_is_symlink"`
	MCPConfigLinkTarget string               `json:"mcp_config_link_target,omitempty"`
}

const fallbackEmbeddedSkillMD = `---
name: gemini-gravity
description: Use gemini-gravity Codex-aligned local MCP tools for macOS workspace exploration, fuzzy/freeform apply_patch with Change Time Machine undo, Seatbelt-sandboxed PTY execution, multimodal image inspection, and downstream MCP routing.
---

# Gemini Gravity Local Workspace Workflow (Codex-Aligned 12 Tools)

0. Keep ALL local workspace/code/AGENTS.md audits in the main conversation — NEVER delegate local '~' paths to cloud background subagents (subagents have zero local MCP access, and server wakeup turns omit desktop handles).
1. Explore with list_dir (flags workspace AGENTS.md/CLAUDE.md) or grep_files (returns inline [file_hashes]), inspect large file skeletons via read_file(outline: true), batch-read up to 20 files via read_file(paths_json), and inspect local images via view_image(path).
2. Edit safely with apply_patch (supports Codex '*** Begin Patch' multi-file patches, indentation-tolerant old_text/new_text, or files_json + inline verify_cmd & rollback_on_fail: true); restore any change via undo_patch.
3. Run commands in Seatbelt-protected 120x40 PTYs via exec_command (cmd, workdir, yield_time_ms); interact or poll output (empty chars) via write_stdin, and terminate servers with write_stdin(signal: "STOP").
4. Search and invoke local stdio & remote HTTP/SSE MCP tools via hub_list (tokenized BM25 search; auto-inlines schema when <= 5 tools match) and hub_call; oversized outputs auto-spill to ~/.gemini-gravity/run/spills/ for read_file/grep_files slicing.
5. On [gravity: step_watermark], save progress via checkpoint_note on apply_patch/undo_patch; if custom MCP tools drop after compaction, fallback via /tmp/gemini-gravity-$(id -u)/ggrav call <tool> '<json>'.
`

// ResolvePreferredBinaryAndSkill locates the stable gemini-gravity binary path and ensures SKILL.md exists on disk.
func ResolvePreferredBinaryAndSkill(paths Paths) (binPath string, skillPath string) {
	home := RealUserHomeDir()
	binCandidates := []string{
		"/opt/homebrew/opt/gemini-gravity/bin/gemini-gravity",
		"/usr/local/opt/gemini-gravity/bin/gemini-gravity",
		filepath.Join(home, ".local", "bin", "gemini-gravity"),
	}
	for _, c := range binCandidates {
		if fi, err := os.Stat(c); err == nil && !fi.IsDir() {
			binPath = c
			break
		}
	}
	if binPath == "" {
		if exe, err := os.Executable(); err == nil && exe != "" {
			binPath = exe
		} else {
			binPath = filepath.Join(home, ".local", "bin", "gemini-gravity")
		}
	}

	skillCandidates := []string{
		"/opt/homebrew/opt/gemini-gravity/share/gemini-gravity/skills/gemini-gravity/SKILL.md",
		"/usr/local/opt/gemini-gravity/share/gemini-gravity/skills/gemini-gravity/SKILL.md",
		filepath.Join(home, "Documents", "gemini-gravity", "skills", "gemini-gravity", "SKILL.md"),
		filepath.Join(home, "Projects", "gemini-gravity", "skills", "gemini-gravity", "SKILL.md"),
		filepath.Join(paths.HomeDir, "SKILL.md"),
	}
	for _, sc := range skillCandidates {
		if fi, err := os.Stat(sc); err == nil && !fi.IsDir() && fi.Size() > 0 {
			skillPath = sc
			break
		}
	}
	if skillPath == "" {
		target := filepath.Join(paths.HomeDir, "SKILL.md")
		_ = os.MkdirAll(paths.HomeDir, 0o700)
		_ = os.WriteFile(target, []byte(fallbackEmbeddedSkillMD), 0o644)
		skillPath = target
	}
	return binPath, skillPath
}

func isRootAllowed(cand string, allowedClean []string) bool {
	cAbs, err := filepath.Abs(ExpandHome(cand))
	if err != nil {
		return false
	}
	if r, rErr := filepath.EvalSymlinks(cAbs); rErr == nil {
		cAbs = r
	}
	for _, ar := range allowedClean {
		if cAbs == ar || strings.HasPrefix(cAbs, ar+string(os.PathSeparator)) {
			return true
		}
	}
	return false
}

var macOSTCCProtectedHomeDirs = map[string]bool{
	"library":   true,
	"desktop":   true,
	"downloads": true,
	"documents": true,
	"pictures":  true,
	"movies":    true,
	"music":     true,
	"public":    true,
}

func discoverObsidianVaults(home string, allowedRoots []string) []string {
	type res struct{ list []string }
	ch := make(chan res, 1)
	go func() {
		var vaults []string
		seen := map[string]bool{}
		// 1. Scan non-TCC top-level directories under $HOME so launchd never triggers unsolicited macOS TCC popups.
		if entries, err := os.ReadDir(home); err == nil {
			for _, e := range entries {
				if !e.IsDir() || strings.HasPrefix(e.Name(), ".") || macOSTCCProtectedHomeDirs[strings.ToLower(e.Name())] {
					continue
				}
				dir := filepath.Join(home, e.Name())
				if fi, sErr := os.Stat(filepath.Join(dir, ".obsidian")); sErr == nil && fi.IsDir() {
					key := strings.ToLower(filepath.Clean(dir))
					if !seen[key] {
						seen[key] = true
						vaults = append(vaults, dir)
					}
				}
			}
		}
		// 2. Scan immediate children of already-allowed workspace roots (e.g. ~/Documents when already authorized).
		for _, root := range allowedRoots {
			cleanRoot := filepath.Clean(ExpandHome(root))
			entries, err := os.ReadDir(cleanRoot)
			if err != nil {
				continue
			}
			for _, e := range entries {
				if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
					continue
				}
				dir := filepath.Join(cleanRoot, e.Name())
				if fi, sErr := os.Stat(filepath.Join(dir, ".obsidian")); sErr == nil && fi.IsDir() {
					key := strings.ToLower(filepath.Clean(dir))
					if !seen[key] {
						seen[key] = true
						vaults = append(vaults, dir)
					}
				}
				if len(vaults) >= 6 {
					ch <- res{list: vaults}
					return
				}
			}
		}
		ch <- res{list: vaults}
	}()
	select {
	case out := <-ch:
		return out.list
	case <-timeAfter150ms():
		return nil
	}
}

func externalMCPSourcePath(home, sourceID string) (label string, fullPath string, ok bool) {
	switch sourceID {
	case "claude_code", "claude":
		return "Claude Code (~/.claude.json)", filepath.Join(home, ".claude.json"), true
	case "cursor":
		return "Cursor (~/.cursor/mcp.json)", filepath.Join(home, ".cursor", "mcp.json"), true
	case "claude_desktop", "claude-desktop":
		return "Claude Desktop", filepath.Join(home, "Library", "Application Support", "Claude", "claude_desktop_config.json"), true
	default:
		return "", "", false
	}
}

func readServerNamesOnly(filePath string) ([]string, bool) {
	raw, err := os.ReadFile(filePath)
	if err != nil {
		return nil, false
	}
	var doc struct {
		MCPServers map[string]json.RawMessage `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return []string{}, true
	}
	names := make([]string, 0, len(doc.MCPServers))
	for k := range doc.MCPServers {
		if strings.TrimSpace(k) != "" {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	return names, true
}

// InspectSetupEnvironment builds a sanitized snapshot of workspace folder suggestions,
// existing Claude/Cursor MCP configs, and exact binary/skill paths for onboarding.
func InspectSetupEnvironment(paths Paths, allowedRoots []string) SetupEnvironment {
	home := RealUserHomeDir()
	binPath, skillPath := ResolvePreferredBinaryAndSkill(paths)

	allowedClean := make([]string, 0, len(allowedRoots))
	shortAllowed := make([]string, 0, len(allowedRoots))
	for _, r := range allowedRoots {
		shortAllowed = append(shortAllowed, TildePath(r))
		if abs, err := filepath.Abs(ExpandHome(r)); err == nil {
			if realP, rErr := filepath.EvalSymlinks(abs); rErr == nil {
				abs = realP
			}
			allowedClean = append(allowedClean, abs)
		}
	}

	var candidates []WorkspaceCandidate
	seenCand := map[string]bool{}
	addCand := func(p, cat, zh, en string, mustExist bool) {
		clean := filepath.Clean(p)
		key := strings.ToLower(clean)
		if seenCand[key] {
			return
		}
		fi, err := os.Stat(clean)
		exists := err == nil && fi.IsDir()
		if mustExist && !exists {
			return
		}
		seenCand[key] = true
		candidates = append(candidates, WorkspaceCandidate{
			Path:      TildePath(clean),
			ShortPath: TildePath(clean),
			Category:  cat,
			LabelZh:   zh,
			LabelEn:   en,
			Exists:    exists,
			Allowed:   isRootAllowed(clean, allowedClean),
		})
	}

	addCand(filepath.Join(home, "Projects"), "code", "Projects 工程目录", "Projects Directory", false)
	addCand(filepath.Join(home, "Developer"), "code", "Apple Developer 代码目录", "macOS Developer Directory", false)
	for _, extra := range []string{"Code", "workspace", "Workspace", "github", "GitHub", "src", "repos"} {
		addCand(filepath.Join(home, extra), "code", extra+" 代码目录", extra+" Workspace", true)
	}

	addCand(filepath.Join(home, "Documents"), "notes", "文稿与本地文档库", "Documents & Local Notes", false)
	for _, v := range discoverObsidianVaults(home, allowedRoots) {
		base := filepath.Base(v)
		addCand(v, "notes", "Obsidian 笔记库: "+base, "Obsidian Vault: "+base, true)
	}

	addCand(filepath.Join(home, "Desktop"), "data", "桌面文件夹（按需放行）", "Desktop Folder (opt-in)", true)
	addCand(filepath.Join(home, "Downloads"), "data", "下载目录 CSV/表格（按需放行）", "Downloads Data Folder (opt-in)", true)

	isSym := false
	symTarget := ""
	if lfi, err := os.Lstat(paths.MCPConfigFile); err == nil && lfi.Mode()&os.ModeSymlink != 0 {
		isSym = true
		if dest, rErr := os.Readlink(paths.MCPConfigFile); rErr == nil {
			if !filepath.IsAbs(dest) {
				dest = filepath.Join(filepath.Dir(paths.MCPConfigFile), dest)
			}
			symTarget = filepath.Clean(dest)
		}
	}
	curNames, _ := readServerNamesOnly(paths.MCPConfigFile)

	// Probe non-TCC dotfile configs automatically; ~/Library/Application Support/Claude remains supported via explicit CLI --import-mcp claude_desktop without triggering macOS Sequoia background TCC modals.
	var extSources []ExternalMCPSource
	for _, id := range []string{"claude_code", "cursor"} {
		lbl, fp, ok := externalMCPSourcePath(home, id)
		if !ok {
			continue
		}
		names, exists := readServerNamesOnly(fp)
		linked := isSym && symTarget != "" && strings.EqualFold(filepath.Clean(symTarget), filepath.Clean(fp))
		extSources = append(extSources, ExternalMCPSource{
			ID:            id,
			Label:         lbl,
			ShortPath:     TildePath(fp),
			Exists:        exists,
			ServerCount:   len(names),
			ServerNames:   names,
			AlreadyLinked: linked,
		})
	}

	return SetupEnvironment{
		StdioCommand:        binPath + " --transport stdio",
		BinaryPath:          binPath,
		ShortBinaryPath:     TildePath(binPath),
		SkillPath:           skillPath,
		ShortSkillPath:      TildePath(skillPath),
		AllowedRoots:        allowedRoots,
		ShortAllowedRoots:   shortAllowed,
		Candidates:          candidates,
		ExternalMCPs:        extSources,
		CurrentMCPCount:     len(curNames),
		CurrentMCPNames:     curNames,
		MCPConfigIsSymlink:  isSym,
		MCPConfigLinkTarget: TildePath(symTarget),
	}
}

// ImportExternalMCP imports or symlinks mcpServers from Claude Code, Cursor, or Claude Desktop.
func ImportExternalMCP(paths Paths, sourceID string, mode string) (importedCount int, summary string, err error) {
	home := RealUserHomeDir()
	lbl, srcPath, ok := externalMCPSourcePath(home, sourceID)
	if !ok {
		return 0, "", fmt.Errorf("unknown external MCP source %q (expected claude_code, cursor, or claude_desktop)", sourceID)
	}
	srcBytes, err := os.ReadFile(srcPath)
	if err != nil {
		return 0, "", fmt.Errorf("cannot read %s (%s): %w", lbl, TildePath(srcPath), err)
	}
	var srcDoc struct {
		MCPServers map[string]json.RawMessage `json:"mcpServers"`
	}
	if err := json.Unmarshal(srcBytes, &srcDoc); err != nil {
		return 0, "", fmt.Errorf("invalid JSON in %s: %w", TildePath(srcPath), err)
	}
	if len(srcDoc.MCPServers) == 0 {
		return 0, fmt.Sprintf("No mcpServers entries found in %s", TildePath(srcPath)), nil
	}

	if err := paths.EnsureDirs(); err != nil {
		return 0, "", err
	}

	if mode == "symlink" {
		if lfi, stErr := os.Lstat(paths.MCPConfigFile); stErr == nil {
			if lfi.Mode()&os.ModeSymlink == 0 && lfi.Size() > 32 {
				_ = os.Rename(paths.MCPConfigFile, paths.MCPConfigFile+".bak")
			} else {
				_ = os.Remove(paths.MCPConfigFile)
			}
		}
		if err := os.Symlink(srcPath, paths.MCPConfigFile); err != nil {
			return 0, "", err
		}
		return len(srcDoc.MCPServers), fmt.Sprintf("Symlinked mcp.json -> %s (%d MCP servers active)", TildePath(srcPath), len(srcDoc.MCPServers)), nil
	}

	targetPath := paths.MCPConfigFile
	if resolved, rErr := filepath.EvalSymlinks(targetPath); rErr == nil {
		targetPath = resolved
	}
	rootObj := map[string]any{}
	if existingBytes, rErr := os.ReadFile(targetPath); rErr == nil && len(strings.TrimSpace(string(existingBytes))) > 0 {
		_ = json.Unmarshal(existingBytes, &rootObj)
	}
	serversMap, _ := rootObj["mcpServers"].(map[string]any)
	if serversMap == nil {
		serversMap = map[string]any{}
	}
	added := 0
	for name, rawCfg := range srcDoc.MCPServers {
		if strings.TrimSpace(name) == "" || name == "gemini-gravity" {
			continue
		}
		if _, exists := serversMap[name]; !exists {
			var parsed any
			if json.Unmarshal(rawCfg, &parsed) == nil {
				serversMap[name] = parsed
				added++
			}
		}
	}
	rootObj["mcpServers"] = serversMap
	outBytes, err := json.MarshalIndent(rootObj, "", "  ")
	if err != nil {
		return 0, "", err
	}
	perm := os.FileMode(0o600)
	if fi, stErr := os.Stat(targetPath); stErr == nil {
		perm = fi.Mode().Perm()
	}
	tmp := targetPath + ".ggrav.tmp"
	if err := os.WriteFile(tmp, append(outBytes, '\n'), perm); err != nil {
		return 0, "", err
	}
	if err := os.Rename(tmp, targetPath); err != nil {
		_ = os.Remove(tmp)
		return 0, "", err
	}
	return added, fmt.Sprintf("Imported %d MCP servers from %s (%d total configured)", added, lbl, len(serversMap)), nil
}

// MergeAllowedRoots appends one or more directories into cfg.AllowedRoots idempotently and saves config.json atomically.
func MergeAllowedRoots(paths Paths, dirs []string) ([]string, []string, error) {
	cfg, err := LoadOrInitConfig(paths)
	if err != nil {
		return nil, nil, err
	}
	seen := map[string]bool{}
	for _, existing := range cfg.AllowedRoots {
		abs, aErr := filepath.Abs(ExpandHome(existing))
		if aErr == nil {
			seen[strings.ToLower(canonicalizeMaybeMissing(abs))] = true
		}
	}
	var added []string
	for _, raw := range dirs {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		abs, aErr := filepath.Abs(ExpandHome(trimmed))
		if aErr != nil {
			return nil, nil, fmt.Errorf("invalid directory %q: %w", raw, aErr)
		}
		abs = filepath.Clean(abs)
		if fi, sErr := os.Stat(abs); sErr == nil && !fi.IsDir() {
			abs = filepath.Dir(abs)
		}
		key := strings.ToLower(canonicalizeMaybeMissing(abs))
		if seen[key] {
			continue
		}
		seen[key] = true
		cfg.AllowedRoots = append(cfg.AllowedRoots, abs)
		added = append(added, TildePath(abs))
	}
	if err := SaveConfig(paths.ConfigFile, cfg); err != nil {
		return nil, nil, err
	}
	return cfg.AllowedRoots, added, nil
}
