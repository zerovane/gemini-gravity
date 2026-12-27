package config

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// BuildAugmentedEnv constructs a clean environment slice with common macOS developer
// binary directories prepended to PATH (solving launchd's minimal default PATH) and
// deduplicates environment variable keys.
func BuildAugmentedEnv(extra map[string]string) (string, []string) {
	home := RealUserHomeDir()
	candidates := make([]string, 0, 24)
	if home != "" {
		candidates = append(candidates,
			filepath.Join(home, ".local", "bin"),
			filepath.Join(home, ".local", "share", "mise", "shims"),
			filepath.Join(home, ".pyenv", "shims"),
			filepath.Join(home, ".bun", "bin"),
			filepath.Join(home, ".fnm", "aliases", "default", "bin"),
		)
		if nvmBin := latestNVMNodeBin(home); nvmBin != "" {
			candidates = append(candidates, nvmBin)
		}
		candidates = append(candidates,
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
			overrides[k] = ExpandEnvVars(v, nil)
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

// latestNVMNodeBin scans ~/.nvm/versions/node without spawning a shell and returns
// the bin directory of the highest installed Node semver if present.
func latestNVMNodeBin(home string) string {
	nodesDir := filepath.Join(home, ".nvm", "versions", "node")
	entries, err := os.ReadDir(nodesDir)
	if err != nil {
		return ""
	}
	var bestName string
	var bestVer [3]int
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		v, ok := parseNodeSemver(e.Name())
		if !ok {
			continue
		}
		if bestName == "" || compareSemver(v, bestVer) > 0 {
			bestName = e.Name()
			bestVer = v
		}
	}
	if bestName == "" {
		return ""
	}
	binDir := filepath.Join(nodesDir, bestName, "bin")
	if info, err := os.Stat(binDir); err == nil && info.IsDir() {
		return binDir
	}
	return ""
}

func parseNodeSemver(name string) ([3]int, bool) {
	s := strings.TrimPrefix(strings.TrimSpace(name), "v")
	parts := strings.Split(s, ".")
	if len(parts) < 1 {
		return [3]int{}, false
	}
	var out [3]int
	for i := 0; i < 3 && i < len(parts); i++ {
		n, err := strconv.Atoi(parts[i])
		if err != nil {
			return [3]int{}, false
		}
		out[i] = n
	}
	return out, true
}

func compareSemver(a, b [3]int) int {
	for i := 0; i < 3; i++ {
		if a[i] != b[i] {
			if a[i] > b[i] {
				return 1
			}
			return -1
		}
	}
	return 0
}

const shellEnvSentinel = "__GGRAV_ENV_START__\x00"

var (
	loginEnvOnce sync.Once
	loginEnvMap  map[string]string

	interEnvOnce sync.Once
	interEnvMap  map[string]string

	ghTokenOnce sync.Once
	ghTokenVal  string
)

// LookupUserEnv resolves an environment variable under launchd by checking:
// (1) current process environment, (2) user's login shell (-lc), (3) interactive shell (-lic),
// and (4) `gh auth token` fallback for GITHUB_PERSONAL_ACCESS_TOKEN / GITHUB_TOKEN.
func LookupUserEnv(key string) (string, bool) {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v, true
	}
	if m := getLoginShellEnv(); m != nil {
		if v, ok := m[key]; ok && v != "" {
			return v, true
		}
	}
	if m := getInteractiveShellEnv(); m != nil {
		if v, ok := m[key]; ok && v != "" {
			return v, true
		}
	}
	if key == "GITHUB_PERSONAL_ACCESS_TOKEN" || key == "GITHUB_TOKEN" {
		if tok := getGHCLIToken(); tok != "" {
			return tok, true
		}
	}
	if v, ok := os.LookupEnv(key); ok {
		return v, true
	}
	return "", false
}

func getLoginShellEnv() map[string]string {
	loginEnvOnce.Do(func() {
		loginEnvMap = captureShellEnv("-lc")
	})
	return loginEnvMap
}

func getInteractiveShellEnv() map[string]string {
	interEnvOnce.Do(func() {
		interEnvMap = captureShellEnv("-lic")
	})
	return interEnvMap
}

func captureShellEnv(flagMode string) map[string]string {
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/zsh"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()

	cmd := exec.CommandContext(ctx, shell, flagMode, `printf '__GGRAV_ENV_START__\0'; /usr/bin/env -0`)
	home := RealUserHomeDir()
	if home != "" {
		cmd.Env = append(os.Environ(), "HOME="+home)
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil && out.Len() == 0 {
		return nil
	}
	return parseSentinelEnvZero(out.Bytes())
}

func parseSentinelEnvZero(raw []byte) map[string]string {
	if idx := bytes.Index(raw, []byte(shellEnvSentinel)); idx >= 0 {
		raw = raw[idx+len(shellEnvSentinel):]
	}
	entries := bytes.Split(raw, []byte{0})
	out := make(map[string]string, len(entries))
	for _, entry := range entries {
		if len(entry) == 0 {
			continue
		}
		eq := bytes.IndexByte(entry, '=')
		if eq <= 0 {
			continue
		}
		k := string(entry[:eq])
		v := string(entry[eq+1:])
		out[k] = v
	}
	return out
}

func getGHCLIToken() string {
	ghTokenOnce.Do(func() {
		for _, candidate := range []string{"/opt/homebrew/bin/gh", "/usr/local/bin/gh"} {
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
				ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
				cmd := exec.CommandContext(ctx, candidate, "auth", "token")
				home := RealUserHomeDir()
				if home != "" {
					cmd.Env = append(os.Environ(), "HOME="+home)
				}
				if b, runErr := cmd.Output(); runErr == nil {
					ghTokenVal = strings.TrimSpace(string(b))
				}
				cancel()
				if ghTokenVal != "" {
					return
				}
			}
		}
	})
	return ghTokenVal
}
