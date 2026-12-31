package policy

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"gemini-gravity/internal/config"
)

const defaultMaxAuditLogBytes int64 = 10 * 1024 * 1024 // 10 MiB per rotated audit file

var (
	reBearerSecret    = regexp.MustCompile(`(?i)(bearer\s+)[a-z0-9\-._~+/]+=*`)
	reKeyValueSecret  = regexp.MustCompile(`(?i)((?:api[_-]?key|token|secret|password|passwd|auth)\s*[:=]\s*["']?)([^\s"',;]+)`)
	reURLBasicAuth    = regexp.MustCompile(`(https?://[^/\s:@]+:)([^/\s@]+)(@)`)
	reStandaloneToken = []*regexp.Regexp{
		regexp.MustCompile(`\bsk-[A-Za-z0-9]{16,}\b`),
		regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{16,}\b`),
		regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}\b`),
		regexp.MustCompile(`\bAIza[0-9A-Za-z\-_]{20,}\b`),
	}
)

// Guard enforces workspace roots, sensitive path blocking, command denylist, and sanitized auditing.
type Guard struct {
	mu            sync.RWMutex
	cfg           *config.Config
	auditFile     string
	denyCmdRegex  []*regexp.Regexp
	readOnlyRoots []string
	auditMu       sync.Mutex
}

// AddReadOnlyRoot registers an internal read-only scratch directory (such as ~/.gemini-gravity/run/spills)
// that read_file and grep_files may inspect via ResolveReadPath without granting write access in ResolvePath.
func (g *Guard) AddReadOnlyRoot(dir string) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, existing := range g.readOnlyRoots {
		if existing == dir {
			return
		}
	}
	g.readOnlyRoots = append(g.readOnlyRoots, dir)
}

func NewGuard(cfg *config.Config, auditFile string) *Guard {
	g := &Guard{auditFile: auditFile}
	g.UpdateConfig(cfg)
	return g
}

func (g *Guard) UpdateConfig(cfg *config.Config) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.cfg = cfg
	g.denyCmdRegex = g.denyCmdRegex[:0]
	for _, pat := range cfg.DenyCommandPatterns {
		if re, err := regexp.Compile(pat); err == nil {
			g.denyCmdRegex = append(g.denyCmdRegex, re)
		}
	}
}

func (g *Guard) Config() *config.Config {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.cfg
}

// ResolvePath resolves symlinks safely (including non-existent leaf files) and enforces writable allowed_roots + denylist.
func (g *Guard) ResolvePath(rawPath string, profile string) (string, error) {
	return g.resolvePathInternal(rawPath, profile, false)
}

// ResolveReadPath resolves symlinks safely and permits reading from allowed_roots as well as
// internal read-only scratch directories registered via AddReadOnlyRoot (e.g. spilled tool outputs).
func (g *Guard) ResolveReadPath(rawPath string, profile string) (string, error) {
	return g.resolvePathInternal(rawPath, profile, true)
}

func (g *Guard) resolvePathInternal(rawPath string, profile string, includeReadOnly bool) (string, error) {
	if strings.TrimSpace(rawPath) == "" {
		return "", fmt.Errorf("path is required")
	}
	expanded := config.ExpandHome(rawPath)
	absPath, err := filepath.Abs(expanded)
	if err != nil {
		return "", fmt.Errorf("invalid path: %w", err)
	}
	resolved, err := resolveWithMissingTail(absPath)
	if err != nil {
		return "", fmt.Errorf("cannot resolve path: %w", err)
	}

	g.mu.RLock()
	cfg := g.cfg
	roExtra := append([]string(nil), g.readOnlyRoots...)
	g.mu.RUnlock()

	roots := cfg.AllowedRoots
	if profile != "" && cfg.Profiles != nil {
		if p, ok := cfg.Profiles[profile]; ok && len(p.AllowedRoots) > 0 {
			roots = p.AllowedRoots
		}
	}

	candidates := roots
	if includeReadOnly && len(roExtra) > 0 {
		candidates = make([]string, 0, len(roots)+len(roExtra))
		candidates = append(candidates, roots...)
		candidates = append(candidates, roExtra...)
	}

	allowed := false
	for _, r := range candidates {
		rAbs, err := filepath.Abs(config.ExpandHome(r))
		if err != nil {
			continue
		}
		rReal, err := resolveWithMissingTail(rAbs)
		if err != nil {
			rReal = rAbs
		}
		if isSubPath(resolved, rReal) {
			allowed = true
			break
		}
	}
	if !allowed {
		hintDir := config.SuggestAllowTarget(resolved)
		return "", fmt.Errorf("access denied: path %q is outside allowed_roots (run 'ggrav allow %s' in Terminal or click '+ Allow' in 'ggrav ui' to grant access immediately)", rawPath, hintDir)
	}

	if isDeniedPath(resolved, cfg.DenyPathPatterns) {
		return "", fmt.Errorf("access denied: path %q matches sensitive deny_path_patterns", rawPath)
	}

	return resolved, nil
}

// CheckCommand validates both the full command string and every quote-aware pipeline / subshell
// segment (';', '&&', '||', '|', '$(...)', backticks, '(...)') against DenyCommandPatterns.
func (g *Guard) CheckCommand(cmd string) error {
	g.mu.RLock()
	regexes := g.denyCmdRegex
	g.mu.RUnlock()
	segments := extractShellCheckTargets(cmd)
	for _, seg := range segments {
		for _, re := range regexes {
			if re.MatchString(seg) {
				return fmt.Errorf("command blocked by security policy (matches %q)", re.String())
			}
		}
	}
	return nil
}

// AuditLogFile returns the configured JSONL audit log file path.
func (g *Guard) AuditLogFile() string {
	return g.auditFile
}

// Audit writes a sanitized JSONL entry to the audit log with size-capped single-backup rotation.
func (g *Guard) Audit(tool string, args map[string]any, status string, latencyMS int64, errMsg string) {
	g.auditWithLimitAndSteps(tool, args, status, latencyMS, errMsg, 0, defaultMaxAuditLogBytes)
}

// AuditWithSteps writes a sanitized JSONL entry including optional batch steps_saved telemetry.
func (g *Guard) AuditWithSteps(tool string, args map[string]any, status string, latencyMS int64, errMsg string, stepsSaved int) {
	g.auditWithLimitAndSteps(tool, args, status, latencyMS, errMsg, stepsSaved, defaultMaxAuditLogBytes)
}

func (g *Guard) auditWithLimit(tool string, args map[string]any, status string, latencyMS int64, errMsg string, maxBytes int64) {
	g.auditWithLimitAndSteps(tool, args, status, latencyMS, errMsg, 0, maxBytes)
}

func (g *Guard) auditWithLimitAndSteps(tool string, args map[string]any, status string, latencyMS int64, errMsg string, stepsSaved int, maxBytes int64) {
	if g.auditFile == "" {
		return
	}
	rawArgs, _ := json.Marshal(args)
	entry := map[string]any{
		"ts":         time.Now().UTC().Format(time.RFC3339Nano),
		"tool":       tool,
		"args":       SanitizeText(string(rawArgs)),
		"status":     status,
		"latency_ms": latencyMS,
	}
	if stepsSaved > 0 {
		entry["steps_saved"] = stepsSaved
	}
	if errMsg != "" {
		entry["error"] = SanitizeText(errMsg)
	}
	line, err := json.Marshal(entry)
	if err != nil {
		return
	}
	g.auditMu.Lock()
	defer g.auditMu.Unlock()
	if maxBytes > 0 {
		if fi, statErr := os.Stat(g.auditFile); statErr == nil && fi.Size()+int64(len(line))+1 > maxBytes {
			_ = os.Rename(g.auditFile, g.auditFile+".1")
		}
	}
	f, err := os.OpenFile(g.auditFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(line, '\n'))
}

// SanitizeText masks common secrets/tokens before logging or diagnostic display.
func SanitizeText(s string) string {
	out := reBearerSecret.ReplaceAllString(s, "${1}[REDACTED]")
	out = reKeyValueSecret.ReplaceAllString(out, "${1}[REDACTED]")
	out = reURLBasicAuth.ReplaceAllString(out, "${1}[REDACTED]${3}")
	for _, re := range reStandaloneToken {
		out = re.ReplaceAllString(out, "[REDACTED]")
	}
	return out
}

// TruncatePayload keeps head and tail within maxBytes while preserving valid UTF-8.
func TruncatePayload(text string, maxBytes int) (string, bool) {
	if maxBytes <= 0 || len(text) <= maxBytes {
		return text, false
	}
	headBudget := (maxBytes * 65) / 100
	tailBudget := maxBytes - headBudget - 128
	if tailBudget < 256 {
		tailBudget = 256
		headBudget = maxBytes - tailBudget - 128
	}
	if headBudget < 256 {
		return trimUTF8Right(text, maxBytes), true
	}
	head := trimUTF8Right(text, headBudget)
	tail := trimUTF8Left(text, tailBudget)
	omitted := len(text) - len(head) - len(tail)
	notice := fmt.Sprintf("\n... [truncated %d bytes; total %d bytes — narrow range or use cursor] ...\n", omitted, len(text))
	return head + notice + tail, true
}

func resolveWithMissingTail(absPath string) (string, error) {
	clean := filepath.Clean(absPath)
	var tail []string
	cur := clean
	for {
		if _, err := os.Lstat(cur); err == nil {
			realBase, err := filepath.EvalSymlinks(cur)
			if err != nil {
				return "", err
			}
			for i := len(tail) - 1; i >= 0; i-- {
				realBase = filepath.Join(realBase, tail[i])
			}
			return filepath.Clean(realBase), nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean, nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func isSubPath(target, root string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)))
}

func isDeniedPath(resolved string, patterns []string) bool {
	parts := strings.Split(filepath.ToSlash(resolved), "/")
	for _, pat := range patterns {
		for _, part := range parts {
			if part == "" {
				continue
			}
			if matched, err := filepath.Match(pat, part); err == nil && matched {
				return true
			}
		}
	}
	return false
}

func trimUTF8Right(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	b := s[:limit]
	for len(b) > 0 && !utf8.ValidString(b) {
		b = b[:len(b)-1]
	}
	return b
}

func trimUTF8Left(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	b := s[len(s)-limit:]
	for len(b) > 0 && !utf8.ValidString(b) {
		b = b[1:]
	}
	return b
}
