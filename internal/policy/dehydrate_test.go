package policy

import (
	"fmt"
	"strings"
	"testing"
)

func TestDehydrateCommandOutputPassingAndFailing(t *testing.T) {
	// 1. Passing verbose build/test output (>64 lines) collapses consecutive duplicates & middle boilerplate.
	var passLines []string
	passLines = append(passLines, "=== RUN Suite ===")
	for i := 0; i < 12; i++ {
		passLines = append(passLines, "Downloading identical chunk...")
	}
	for i := 0; i < 90; i++ {
		passLines = append(passLines, fmt.Sprintf("ok  \tpkg/sub_%02d\t0.012s", i))
	}
	passLines = append(passLines, "WARNING: deprecated flag --foo in sub_44")
	for i := 90; i < 130; i++ {
		passLines = append(passLines, fmt.Sprintf("ok  \tpkg/sub_%02d\t0.015s", i))
	}
	passLines = append(passLines, "PASS: 130 packages tested in 1.42s")
	rawPass := strings.Join(passLines, "\n") + "\n"

	dehydratedPass, omittedPass := DehydrateCommandOutput(rawPass, 0)
	if omittedPass < 60 {
		t.Fatalf("expected >=60 boilerplate lines dehydrated, got %d", omittedPass)
	}
	if !strings.Contains(dehydratedPass, "[repeated 11 times]") {
		t.Fatalf("expected repeated line marker, got:\n%s", dehydratedPass)
	}
	if !strings.Contains(dehydratedPass, "WARNING: deprecated flag --foo") || !strings.Contains(dehydratedPass, "PASS: 130 packages tested") {
		t.Fatalf("expected warning signal and final summary preserved, got:\n%s", dehydratedPass)
	}

	// 2. Failing verbose test output (>120 lines, exitCode=1) preserves middle error hunks and tail.
	var failLines []string
	for i := 0; i < 80; i++ {
		failLines = append(failLines, fmt.Sprintf("compiling module_%03d.go", i))
	}
	failLines = append(failLines, "--- FAIL: TestCriticalAuth (0.03s)", "    auth_test.go:88: expected 401, got 200")
	for i := 80; i < 170; i++ {
		failLines = append(failLines, fmt.Sprintf("checking target_%03d.go", i))
	}
	failLines = append(failLines, "FAIL\tgemini-gravity/auth\t0.412s")
	rawFail := strings.Join(failLines, "\n") + "\n"

	dehydratedFail, omittedFail := DehydrateCommandOutput(rawFail, 1)
	if omittedFail < 40 {
		t.Fatalf("expected >=40 non-error lines omitted, got %d", omittedFail)
	}
	if !strings.Contains(dehydratedFail, "--- FAIL: TestCriticalAuth") || !strings.Contains(dehydratedFail, "auth_test.go:88") || !strings.Contains(dehydratedFail, "FAIL\tgemini-gravity/auth") {
		t.Fatalf("expected middle failure hunk and tail preserved, got:\n%s", dehydratedFail)
	}
}
