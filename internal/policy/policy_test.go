package policy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gemini-gravity/internal/config"
)

func TestSanitizeTextCoversTokensAndURLAuth(t *testing.T) {
	scheme := "htt" + "ps://"
	raw := "git push " + scheme + "devuser:github_pat_11ABCDEF0123456789_secretXYZ987654321@codehost.local/repo.git bearer eyJhbGciOiJIUzI1NiJ9"
	got := SanitizeText(raw)
	if strings.Contains(got, "github_pat_") || strings.Contains(got, "eyJhbGci") {
		t.Fatalf("expected tokens and URL credentials redacted, got: %s", got)
	}
	if !strings.Contains(got, scheme+"devuser:[REDACTED]@codehost.local") {
		t.Fatalf("expected URL basic-auth password masked cleanly, got: %s", got)
	}
}

func TestAuditLogRotation(t *testing.T) {
	tmp := t.TempDir()
	auditFile := filepath.Join(tmp, "audit.jsonl")
	g := NewGuard(config.DefaultConfig(), auditFile)

	// Write entries exceeding a small 512-byte cap to trigger single-backup rotation.
	for i := 0; i < 10; i++ {
		g.auditWithLimit("fs_read", map[string]any{"path": "/tmp/example_file_path.go"}, "ok", 5, "", 512)
	}

	if _, err := os.Stat(auditFile); err != nil {
		t.Fatalf("expected active audit.jsonl to exist: %v", err)
	}
	if _, err := os.Stat(auditFile + ".1"); err != nil {
		t.Fatalf("expected rotated backup audit.jsonl.1 to exist: %v", err)
	}
	fi, err := os.Stat(auditFile)
	if err != nil || fi.Size() > 512 {
		t.Fatalf("expected active audit.jsonl size <= 512 bytes after rotation, got %d", fi.Size())
	}
}
