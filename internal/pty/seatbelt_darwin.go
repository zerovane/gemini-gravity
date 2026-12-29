package pty

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gemini-gravity/internal/config"
)

const (
	sandboxExecBin = "/usr/bin/sandbox-exec"
	getconfBin     = "/usr/bin/getconf"
)

var (
	seatbeltOnce      sync.Once
	seatbeltSupported bool

	darwinDirsOnce sync.Once
	darwinDirs     []string
)

// SeatbeltAvailable probes once whether macOS /usr/bin/sandbox-exec can initialize a profile
// (returns false inside an outer restrictive sandbox that forbids nested sandbox_apply).
func SeatbeltAvailable() bool {
	seatbeltOnce.Do(func() {
		if _, err := os.Stat(sandboxExecBin); err != nil {
			seatbeltSupported = false
			return
		}
		cmd := exec.Command(sandboxExecBin, "-p", "(version 1)(allow default)", "/usr/bin/true")
		seatbeltSupported = cmd.Run() == nil
	})
	return seatbeltSupported
}

// isSafeDarwinScratchDir validates that a temp/cache directory resolved from getconf or os.TempDir()
// resides strictly inside macOS system scratch hierarchies (/var/folders or /tmp), preventing a
// modified $TMPDIR from widening write access into arbitrary user home directories.
func isSafeDarwinScratchDir(p string) bool {
	p = strings.TrimSpace(p)
	if p == "" {
		return false
	}
	clean := filepath.ToSlash(filepath.Clean(p))
	return clean == "/tmp" ||
		clean == "/private/tmp" ||
		strings.HasPrefix(clean, "/tmp/") ||
		strings.HasPrefix(clean, "/private/tmp/") ||
		strings.HasPrefix(clean, "/var/folders/") ||
		strings.HasPrefix(clean, "/private/var/folders/")
}

func resolveDarwinUserScratchDirs() []string {
	darwinDirsOnce.Do(func() {
		var dirs []string
		if td := os.TempDir(); isSafeDarwinScratchDir(td) {
			dirs = append(dirs, filepath.Clean(td))
		}
		if _, err := os.Stat(getconfBin); err == nil {
			for _, key := range []string{"DARWIN_USER_TEMP_DIR", "DARWIN_USER_CACHE_DIR"} {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				out, runErr := exec.CommandContext(ctx, getconfBin, key).Output()
				cancel()
				if runErr != nil {
					continue
				}
				val := strings.TrimSpace(string(out))
				if isSafeDarwinScratchDir(val) {
					dirs = append(dirs, filepath.Clean(val))
				}
			}
		}
		darwinDirs = dirs
	})
	return darwinDirs
}

func escapeSeatbeltString(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return s
}

// buildSeatbeltWriteFenceProfile constructs a macOS Seatbelt profile that permits normal
// process execution and reads while restricting filesystem writes strictly to allowedRoots,
// PTY character devices, /tmp, per-user Darwin compiler temp/cache dirs, and standard package caches.
func buildSeatbeltWriteFenceProfile(allowedRoots []string) string {
	var sb strings.Builder
	sb.WriteString("(version 1)\n")
	sb.WriteString("(allow default)\n")
	sb.WriteString("(deny file-write* (subpath \"/\"))\n")
	sb.WriteString("(allow file-write*\n")
	sb.WriteString("  (literal \"/dev/null\")\n")
	sb.WriteString("  (literal \"/dev/zero\")\n")
	sb.WriteString("  (literal \"/dev/random\")\n")
	sb.WriteString("  (literal \"/dev/urandom\")\n")
	sb.WriteString("  (literal \"/dev/tty\")\n")
	sb.WriteString("  (literal \"/dev/ptmx\")\n")
	sb.WriteString("  (literal \"/dev/dtracehelper\")\n")
	sb.WriteString("  (regex #\"^/dev/ttys[0-9]+$\")\n")
	sb.WriteString("  (regex #\"^/dev/pty[a-z0-9]+$\")\n")
	sb.WriteString("  (subpath \"/tmp\")\n")
	sb.WriteString("  (subpath \"/private/tmp\")\n")

	seen := map[string]bool{
		"/tmp":         true,
		"/private/tmp": true,
	}
	addSubpath := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" || p == "/" {
			return
		}
		clean := filepath.Clean(config.ExpandHome(p))
		for _, variant := range []string{clean, resolveSymlinkOrSelf(clean)} {
			if variant == "" || variant == "/" || seen[variant] {
				continue
			}
			seen[variant] = true
			sb.WriteString("  (subpath \"" + escapeSeatbeltString(variant) + "\")\n")
		}
	}

	for _, d := range resolveDarwinUserScratchDirs() {
		addSubpath(d)
	}

	home := config.RealUserHomeDir()
	if home != "" && home != "/" {
		addSubpath(filepath.Join(home, "Library", "Caches"))
		addSubpath(filepath.Join(home, "Library", "org.swift.swiftpm"))
		addSubpath(filepath.Join(home, ".cache"))
		addSubpath(filepath.Join(home, "go", "pkg", "mod", "cache"))
	}
	for _, r := range allowedRoots {
		addSubpath(r)
	}
	sb.WriteString(")\n")
	return sb.String()
}

func resolveSymlinkOrSelf(p string) string {
	cur := p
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
			return p
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func buildSandboxedShellCommand(shell, command string, allowedRoots []string) (*exec.Cmd, bool) {
	if SeatbeltAvailable() && len(allowedRoots) > 0 {
		profile := buildSeatbeltWriteFenceProfile(allowedRoots)
		return exec.Command(sandboxExecBin, "-p", profile, shell, "-lc", command), true
	}
	return exec.Command(shell, "-lc", command), false
}
