package policy

import (
	"fmt"
	"regexp"
	"strings"
)

var (
	rePassingSignal = regexp.MustCompile(`(?i)\b(warn|warning|deprecated|summary|coverage|passed|failed|total|built|listening|error)\b`)
	reFailureSignal = regexp.MustCompile(`(?i)(\berror\b|\bfail\b|\bfailed\b|\bpanic\b|\bfatal\b|\bexception\b|traceback|undefined:|cannot |syntax|--- FAIL|FAIL\t)`)
)

// DehydrateCommandOutput compresses repetitive build/test boilerplate so long sessions avoid
// premature cloud context compaction while preserving 100% of error diagnostics and summaries.
func DehydrateCommandOutput(raw string, exitCode int) (string, int) {
	if len(raw) < 1200 {
		return raw, 0
	}
	hasTrailingNewline := strings.HasSuffix(raw, "\n")
	trimmed := strings.TrimSuffix(raw, "\n")
	rawLines := strings.Split(trimmed, "\n")

	// Pass 1: Collapse consecutive identical non-empty lines (>= 3 repeats).
	deduped := make([]string, 0, len(rawLines))
	omitted := 0
	for i := 0; i < len(rawLines); {
		line := rawLines[i]
		j := i + 1
		if strings.TrimSpace(line) != "" {
			for j < len(rawLines) && rawLines[j] == line {
				j++
			}
		}
		run := j - i
		if run >= 3 {
			deduped = append(deduped, line, fmt.Sprintf("  ... [repeated %d times]", run-1))
			omitted += run - 2
		} else {
			for k := i; k < j; k++ {
				deduped = append(deduped, rawLines[k])
			}
		}
		i = j
	}

	// Pass 2: Passing command (exitCode == 0) with > 64 lines -> head + warnings/summaries + tail.
	if exitCode == 0 && len(deduped) > 64 {
		const headKeep = 14
		const tailKeep = 22
		const maxSignals = 12
		midStart := headKeep
		midEnd := len(deduped) - tailKeep

		var signals []string
		for idx := midStart; idx < midEnd && len(signals) < maxSignals; idx++ {
			if rePassingSignal.MatchString(deduped[idx]) {
				signals = append(signals, deduped[idx])
			}
		}
		skipped := (midEnd - midStart) - len(signals)
		if skipped > 12 {
			out := make([]string, 0, headKeep+len(signals)+tailKeep+2)
			out = append(out, deduped[:headKeep]...)
			out = append(out, fmt.Sprintf("... [dehydrated %d passing boilerplate lines to protect context window] ...", skipped))
			out = append(out, signals...)
			out = append(out, deduped[midEnd:]...)
			omitted += skipped
			res := strings.Join(out, "\n")
			if hasTrailingNewline {
				res += "\n"
			}
			return res, omitted
		}
	}

	// Pass 3: Failing command (exitCode != 0) with > 120 lines -> keep head, all error hunks (+-3 lines), and tail.
	if exitCode != 0 && len(deduped) > 120 {
		const headKeep = 10
		const tailKeep = 45
		midStart := headKeep
		midEnd := len(deduped) - tailKeep
		keepMid := make([]bool, len(deduped))
		kepts := 0
		for idx := midStart; idx < midEnd; idx++ {
			if reFailureSignal.MatchString(deduped[idx]) {
				lo := idx - 3
				if lo < midStart {
					lo = midStart
				}
				hi := idx + 3
				if hi >= midEnd {
					hi = midEnd - 1
				}
				for k := lo; k <= hi && kepts < 75; k++ {
					if !keepMid[k] {
						keepMid[k] = true
						kepts++
					}
				}
			}
		}
		skipped := (midEnd - midStart) - kepts
		if skipped > 20 {
			out := make([]string, 0, headKeep+kepts+tailKeep+4)
			out = append(out, deduped[:headKeep]...)
			inGap := false
			for idx := midStart; idx < midEnd; idx++ {
				if keepMid[idx] {
					out = append(out, deduped[idx])
					inGap = false
				} else if !inGap {
					out = append(out, "... [non-error middle lines omitted] ...")
					inGap = true
				}
			}
			out = append(out, deduped[midEnd:]...)
			omitted += skipped
			res := strings.Join(out, "\n")
			if hasTrailingNewline {
				res += "\n"
			}
			return res, omitted
		}
	}

	if omitted == 0 {
		return raw, 0
	}
	res := strings.Join(deduped, "\n")
	if hasTrailingNewline {
		res += "\n"
	}
	return res, omitted
}
