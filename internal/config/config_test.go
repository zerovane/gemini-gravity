package config

import (
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
)

func TestRealUserHomeDirAndReadOnlyLoad(t *testing.T) {
	// 1. Standard unit-test HOME override (non-sandbox) must be preserved.
	customHome := t.TempDir()
	t.Setenv("GEMINI_GRAVITY_HOME", "")
	t.Setenv("HOME", customHome)

	if IsSandboxedHome(customHome) {
		t.Fatalf("temp dir %q should not be detected as sandboxed home", customHome)
	}
	if got := RealUserHomeDir(); got != customHome {
		t.Fatalf("expected custom HOME %q, got %q", customHome, got)
	}

	// ReadOnly loaders must NOT create directories or default config files on disk.
	paths := ResolvePaths()
	if _, err := ReadConfigReadOnly(paths); !os.IsNotExist(err) {
		t.Fatalf("expected ErrNotExist from ReadConfigReadOnly, got %v", err)
	}
	if _, err := ReadMCPConfigReadOnly(paths); !os.IsNotExist(err) {
		t.Fatalf("expected ErrNotExist from ReadMCPConfigReadOnly, got %v", err)
	}
	if _, err := os.Stat(paths.HomeDir); !os.IsNotExist(err) {
		t.Fatalf("ReadOnly loaders must never create %s on disk", paths.HomeDir)
	}

	// 2. Sandboxed ~/.gemini/users/user1 HOME must resolve back to os/user.Current().HomeDir.
	sandboxHome := filepath.Join(customHome, ".gemini", "users", "user1")
	t.Setenv("HOME", sandboxHome)
	if !IsSandboxedHome(sandboxHome) {
		t.Fatalf("expected %q to be detected as sandboxed home", sandboxHome)
	}
	if u, err := user.Current(); err == nil && u.HomeDir != "" {
		if got := RealUserHomeDir(); got != u.HomeDir {
			t.Fatalf("expected real host home %q under sandbox HOME, got %q", u.HomeDir, got)
		}
	}
}

func TestAugmentedEnvVersionManagersAndNVM(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)

	for _, ver := range []string{"v18.19.0", "v22.11.0", "v20.18.1"} {
		binDir := filepath.Join(fakeHome, ".nvm", "versions", "node", ver, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	fullPath, _ := BuildAugmentedEnv(nil)
	wantNVMBin := filepath.Join(fakeHome, ".nvm", "versions", "node", "v22.11.0", "bin")
	if !strings.Contains(fullPath, wantNVMBin) {
		t.Fatalf("expected highest nvm node bin %q in PATH, got: %s", wantNVMBin, fullPath)
	}
	for _, sub := range []string{".local/share/mise/shims", ".pyenv/shims", ".bun/bin"} {
		want := filepath.Join(fakeHome, filepath.FromSlash(sub))
		if !strings.Contains(fullPath, want) {
			t.Fatalf("expected %q in augmented PATH, got: %s", want, fullPath)
		}
	}
}

func TestParseSentinelEnvZeroAndExpandEnvVars(t *testing.T) {
	raw := []byte("welcome banner\n__GGRAV_ENV_START__\x00FOO=bar\x00MULTI=line1\nline2\x00")
	parsed := parseSentinelEnvZero(raw)
	if parsed["FOO"] != "bar" || parsed["MULTI"] != "line1\nline2" {
		t.Fatalf("unexpected sentinel env parse result: %+v", parsed)
	}
	if got := ExpandEnvVars("Bearer ${GGRAV_DEFINITELY_UNSET_VAR:-fallback_tok}", nil); got != "Bearer fallback_tok" {
		t.Fatalf("expected fallback_tok, got %q", got)
	}
}
