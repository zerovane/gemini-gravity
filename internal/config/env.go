package config

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// BuildAugmentedEnv constructs a clean environment slice with common macOS developer
// binary directories prepended to PATH (solving launchd's minimal default PATH) and
// deduplicates environment variable keys.
func BuildAugmentedEnv(extra map[string]string) (string, []string) {
	home, _ := os.UserHomeDir()
	candidates := make([]string, 0, 16)
	if home != "" {
		candidates = append(candidates,
			filepath.Join(home, ".local", "bin"),
			filepath.Join(home, ".npm-global", "bin"),
			filepath.Join(home, "go", "bin"),
			filepath.Join(home, ".cargo", "bin"),
		)
	}
	candidates = append(candidates,
		"/opt/homebrew/bin",
		"/opt/homebrew/sbin",
		"/usr/local/bin",
		"/usr/local/sbin",
		"/usr/bin",
		"/bin",
		"/usr/sbin",
		"/sbin",
	)
	if extra != nil {
		if p, ok := extra["PATH"]; ok && p != "" {
			candidates = append(candidates, filepath.SplitList(p)...)
		}
	}
	if p := os.Getenv("PATH"); p != "" {
		candidates = append(candidates, filepath.SplitList(p)...)
	}

	seen := make(map[string]bool, len(candidates))
	dedup := make([]string, 0, len(candidates))
	for _, dir := range candidates {
		dir = strings.TrimSpace(dir)
		if dir == "" || seen[dir] {
			continue
		}
		seen[dir] = true
		dedup = append(dedup, dir)
	}
	fullPath := strings.Join(dedup, string(os.PathListSeparator))

	overrides := make(map[string]string, len(extra)+2)
	for k, v := range extra {
		if k != "PATH" {
			overrides[k] = v
		}
	}
	overrides["PATH"] = fullPath

	baseEnv := os.Environ()
	hasPyUnbuffered := false
	if _, ok := overrides["PYTHONUNBUFFERED"]; ok {
		hasPyUnbuffered = true
	}
	env := make([]string, 0, len(baseEnv)+len(overrides)+1)
	for _, kv := range baseEnv {
		eq := strings.IndexByte(kv, '=')
		if eq <= 0 {
			continue
		}
		key := kv[:eq]
		if key == "PYTHONUNBUFFERED" {
			hasPyUnbuffered = true
		}
		if _, exists := overrides[key]; exists {
			continue
		}
		env = append(env, kv)
	}
	if !hasPyUnbuffered {
		overrides["PYTHONUNBUFFERED"] = "1"
	}
	for k, v := range overrides {
		env = append(env, k+"="+v)
	}
	return fullPath, env
}

// ResolveExecutable resolves rawCmd against an augmented developer PATH so child
// processes can be spawned reliably even when the host daemon runs under launchd.
func ResolveExecutable(rawCmd string, extraEnv map[string]string) (string, []string, error) {
	fullPath, env := BuildAugmentedEnv(extraEnv)
	cmdPath := ExpandHome(strings.TrimSpace(rawCmd))
	if cmdPath == "" {
		return "", nil, fmt.Errorf("empty command")
	}
	if strings.Contains(cmdPath, "/") {
		if info, err := os.Stat(cmdPath); err != nil || info.IsDir() {
			return "", nil, fmt.Errorf("executable not found: %s", cmdPath)
		}
		return cmdPath, env, nil
	}
	for _, dir := range filepath.SplitList(fullPath) {
		full := filepath.Join(dir, cmdPath)
		if info, err := os.Stat(full); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return full, env, nil
		}
	}
	resolved, err := exec.LookPath(cmdPath)
	if err != nil {
		return "", nil, fmt.Errorf("executable %q not found in PATH", cmdPath)
	}
	return resolved, env, nil
}
