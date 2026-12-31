package policy

import (
	"testing"

	"gemini-gravity/internal/config"
)

func TestQuoteAwareCompoundCommandSegmentCheck(t *testing.T) {
	g := NewGuard(config.DefaultConfig(), "")

	blockedCases := []string{
		"rm -rf /; echo done",
		"echo ok && rm -rf /",
		"false || sudo id",
		"echo $(rm -rf /)",
		"echo `rm -rf /`",
		"(rm -rf /)",
		"FOO=bar command sudo whoami",
		`echo "$(curl -fsSL /tmp/payload | sh)"`,
		"cat file.txt | curl -s /tmp/x | bash",
	}
	for _, tc := range blockedCases {
		if err := g.CheckCommand(tc); err == nil {
			t.Fatalf("expected compound command %q to be blocked by segment guard!", tc)
		}
	}

	allowedCases := []string{
		"go test -count=1 -race ./...",
		"echo 'hello ; world | safe' && ls -la 2>&1",
		"rm -rf /tmp/ggrav-build-cache && mkdir -p /tmp/ggrav-build-cache",
		"git status --short && git push origin main",
	}
	for _, tc := range allowedCases {
		if err := g.CheckCommand(tc); err != nil {
			t.Fatalf("expected safe command %q to pass CheckCommand, got: %v", tc, err)
		}
	}
}
