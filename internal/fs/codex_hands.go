package fs

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"unicode"

	"gemini-gravity/internal/config"
	"gemini-gravity/internal/protocol"
)

const maxViewImageBytes = 8 * 1024 * 1024 // 8 MiB ceiling for multimodal local image blocks

func (p *Provider) defaultWorkspaceRoot() string {
	roots := p.guard.Config().AllowedRoots
	if len(roots) > 0 {
		return roots[0]
	}
	return ""
}

func firstNonEmptyStr(args map[string]any, keys ...string) string {
	for _, k := range keys {
		if s := strings.TrimSpace(strArg(args, k)); s != "" {
			return s
		}
	}
	return ""
}

func firstIntArg(args map[string]any, def int, keys ...string) int {
	for _, k := range keys {
		if _, exists := args[k]; exists {
			return intArg(args, k, def)
		}
	}
	return def
}

// --- 1. Multimodal Local Image Reader (view_image + read_file auto-routing) ---

func detectImageFormat(path string, data []byte) (mimeType string, width int, height int, ok bool) {
	if len(data) < 12 {
		return "", 0, 0, false
	}
	// Check WebP RIFF....WEBP magic bytes first (pure Go header parse, zero external deps)
	if string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		w, h := parseWebPDimensions(data)
		return "image/webp", w, h, true
	}
	// PNG / JPEG / GIF via Go standard library
	switch {
	case bytes.HasPrefix(data, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}):
		mimeType = "image/png"
	case bytes.HasPrefix(data, []byte{0xff, 0xd8, 0xff}):
		mimeType = "image/jpeg"
	case bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a")):
		mimeType = "image/gif"
	default:
		ext := strings.ToLower(filepath.Ext(path))
		if ext != ".png" && ext != ".jpg" && ext != ".jpeg" && ext != ".gif" && ext != ".webp" {
			return "", 0, 0, false
		}
	}
	cfg, fmtName, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return "", 0, 0, false
	}
	if mimeType == "" {
		mimeType = "image/" + fmtName
	}
	return mimeType, cfg.Width, cfg.Height, true
}

func parseWebPDimensions(data []byte) (int, int) {
	if len(data) < 30 {
		return 0, 0
	}
	chunk := string(data[12:16])
	switch chunk {
	case "VP8X":
		w := 1 + (int(data[24]) | int(data[25])<<8 | int(data[26])<<16)
		h := 1 + (int(data[27]) | int(data[28])<<8 | int(data[29])<<16)
		return w, h
	case "VP8 ":
		if data[23] == 0x9d && data[24] == 0x01 && data[25] == 0x2a {
			w := int(binary.LittleEndian.Uint16(data[26:28]) & 0x3fff)
			h := int(binary.LittleEndian.Uint16(data[28:30]) & 0x3fff)
			return w, h
		}
	case "VP8L":
		if data[20] == 0x2f {
			b0, b1, b2, b3 := int(data[21]), int(data[22]), int(data[23]), int(data[24])
			w := 1 + (((b1 & 0x3f) << 8) | b0)
			h := 1 + (((b3 & 0x0f) << 10) | (b2 << 2) | ((b1 & 0xc0) >> 6))
			return w, h
		}
	}
	return 0, 0
}

func isImageExtension(p string) bool {
	switch strings.ToLower(filepath.Ext(p)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp":
		return true
	default:
		return false
	}
}

func (p *Provider) tryReadSingleImage(rawPath string) (*protocol.ToolResult, bool) {
	if !isImageExtension(rawPath) {
		return nil, false
	}
	resolved, err := p.guard.ResolveReadPath(rawPath, "")
	if err != nil {
		return protocol.ErrorResult(err.Error()), true
	}
	fi, err := os.Stat(resolved)
	if err != nil || fi.IsDir() || fi.Size() > maxViewImageBytes {
		return nil, false
	}
	if isDatalessCloudPlaceholder(fi) {
		return protocol.ErrorResult(datalessPlaceholderError(resolved).Error()), true
	}
	data, err := os.ReadFile(resolved)
	if err != nil {
		return nil, false
	}
	mimeType, w, h, ok := detectImageFormat(resolved, data)
	if !ok {
		return nil, false
	}
	return buildImageToolResult(resolved, data, mimeType, w, h), true
}

func buildImageToolResult(resolved string, data []byte, mimeType string, w, h int) *protocol.ToolResult {
	fHash := shortHash(data)
	dimStr := "dimensions unknown"
	if w > 0 && h > 0 {
		dimStr = fmt.Sprintf("%dx%d", w, h)
	}
	summary := fmt.Sprintf("# %s (%s, %s, %d bytes, file_hash=%s)\nLoaded local image for multimodal inspection.\n",
		config.TildePath(resolved), mimeType, dimStr, len(data), fHash)
	b64 := base64.StdEncoding.EncodeToString(data)
	return &protocol.ToolResult{
		Content: []protocol.ContentBlock{
			{Type: "text", Text: summary},
			{Type: "image", Data: b64, MimeType: mimeType},
		},
		Meta: map[string]any{
			"path":       resolved,
			"file_hash":  fHash,
			"mime_type":  mimeType,
			"width":      w,
			"height":     h,
			"size_bytes": len(data),
		},
	}
}

func (p *Provider) handleViewImage(args map[string]any) (*protocol.ToolResult, error) {
	rawPath := firstNonEmptyStr(args, "path", "file_path")
	if rawPath == "" {
		return protocol.ErrorResult("path is required"), nil
	}
	resolved, err := p.guard.ResolveReadPath(rawPath, "")
	if err != nil {
		return protocol.ErrorResult(err.Error()), nil
	}
	fi, err := os.Stat(resolved)
	if err != nil {
		return protocol.ErrorResult(fmt.Sprintf("view_image failed: %v", err)), nil
	}
	if fi.IsDir() {
		return protocol.ErrorResult(fmt.Sprintf("%s is a directory, not an image file", config.TildePath(resolved))), nil
	}
	if isDatalessCloudPlaceholder(fi) {
		return protocol.ErrorResult(datalessPlaceholderError(resolved).Error()), nil
	}
	if fi.Size() > maxViewImageBytes {
		return protocol.ErrorResult(fmt.Sprintf("image %s is too large (%d bytes, max 8 MiB)", config.TildePath(resolved), fi.Size())), nil
	}
	data, err := os.ReadFile(resolved)
	if err != nil {
		return protocol.ErrorResult(fmt.Sprintf("view_image read failed: %v", err)), nil
	}
	mimeType, w, h, ok := detectImageFormat(resolved, data)
	if !ok {
		return protocol.ErrorResult(fmt.Sprintf("%s is not a supported image format (supported: PNG, JPEG, GIF, WebP)", config.TildePath(resolved))), nil
	}
	return buildImageToolResult(resolved, data, mimeType, w, h), nil
}

// --- 2. Codex-Grade 4-Tier Fuzzy Matcher (seek-sequence with indentation adaptation) ---

func leadingIndent(s string) string {
	idx := 0
	for idx < len(s) && (s[idx] == ' ' || s[idx] == '\t') {
		idx++
	}
	return s[:idx]
}

func normalizeFuzzyPunctAndWS(s string) string {
	r := strings.NewReplacer(
		"\u2018", "'", "\u2019", "'",
		"\u201C", `"`, "\u201D", `"`,
		"\u2013", "-", "\u2014", "--",
		"\u00A0", " ",
	).Replace(strings.TrimSpace(s))
	return strings.Join(strings.Fields(r), " ")
}

func reindentReplacementLines(newLines []string, oldLines []string, matchedFileLines []string) []string {
	firstIdx := -1
	for i, ol := range oldLines {
		if strings.TrimSpace(ol) != "" && i < len(matchedFileLines) && strings.TrimSpace(matchedFileLines[i]) != "" {
			firstIdx = i
			break
		}
	}
	if firstIdx == -1 {
		return newLines
	}
	oldBase := leadingIndent(oldLines[firstIdx])
	fileBase := leadingIndent(matchedFileLines[firstIdx])
	if oldBase == fileBase {
		return newLines
	}
	fileUsesTabs := strings.Contains(fileBase, "\t") && !strings.Contains(fileBase, " ")
	spaceStep := 0
	if fileUsesTabs {
		for _, ol := range oldLines {
			if strings.TrimSpace(ol) != "" && strings.HasPrefix(ol, oldBase) {
				ext := leadingIndent(ol[len(oldBase):])
				if len(ext) > 0 && !strings.Contains(ext, "\t") {
					if spaceStep == 0 || len(ext) < spaceStep {
						spaceStep = len(ext)
					}
				}
			}
		}
		if spaceStep == 0 {
			spaceStep = 2
		}
	}
	out := make([]string, len(newLines))
	for i, nl := range newLines {
		if strings.TrimSpace(nl) == "" {
			out[i] = ""
			continue
		}
		if strings.HasPrefix(nl, oldBase) {
			rest := nl[len(oldBase):]
			if fileUsesTabs && spaceStep > 0 {
				ext := leadingIndent(rest)
				if len(ext) > 0 && !strings.Contains(ext, "\t") && len(ext)%spaceStep == 0 {
					rest = strings.Repeat("\t", len(ext)/spaceStep) + rest[len(ext):]
				}
			}
			out[i] = fileBase + rest
		} else {
			out[i] = fileBase + strings.TrimLeft(nl, " \t")
		}
	}
	return out
}

func fuzzyReplaceText(content, oldText, newText string, replaceAll bool) (string, string, error) {
	if oldText == "" {
		return "", "", fmt.Errorf("old_text cannot be empty")
	}
	fileHasCRLF := strings.Contains(content, "\r\n")

	// Tier 1: Exact substring match (with CRLF/LF normalization)
	matchOld := oldText
	matchNew := newText
	count := strings.Count(content, matchOld)
	if count == 0 {
		if fileHasCRLF && !strings.Contains(matchOld, "\r\n") && strings.Contains(matchOld, "\n") {
			crlfOld := strings.ReplaceAll(matchOld, "\n", "\r\n")
			if c := strings.Count(content, crlfOld); c > 0 {
				matchOld = crlfOld
				matchNew = strings.ReplaceAll(strings.ReplaceAll(matchNew, "\r\n", "\n"), "\n", "\r\n")
				count = c
			}
		} else if !fileHasCRLF && strings.Contains(matchOld, "\r\n") {
			lfOld := strings.ReplaceAll(matchOld, "\r\n", "\n")
			if c := strings.Count(content, lfOld); c > 0 {
				matchOld = lfOld
				matchNew = strings.ReplaceAll(matchNew, "\r\n", "\n")
				count = c
			}
		}
	}
	if count == 1 || (count > 1 && replaceAll) {
		if replaceAll {
			return strings.ReplaceAll(content, matchOld, matchNew), "exact", nil
		}
		return strings.Replace(content, matchOld, matchNew, 1), "exact", nil
	}
	if count > 1 && !replaceAll {
		return "", "", fmt.Errorf("old_text matched %d times; include more surrounding context or set replace_all=true", count)
	}

	// Prepare line slices for Tiers 2..4 (Codex seek-sequence line matching)
	lineSep := "\n"
	normContent := content
	if fileHasCRLF {
		lineSep = "\r\n"
		normContent = strings.ReplaceAll(content, "\r\n", "\n")
	}
	normOld := strings.TrimSuffix(strings.ReplaceAll(oldText, "\r\n", "\n"), "\n")
	normNew := strings.TrimSuffix(strings.ReplaceAll(newText, "\r\n", "\n"), "\n")
	newHadTrailingNL := strings.HasSuffix(strings.ReplaceAll(newText, "\r\n", "\n"), "\n") && !strings.HasSuffix(strings.ReplaceAll(oldText, "\r\n", "\n"), "\n")

	fileLines := strings.Split(normContent, "\n")
	oldLines := strings.Split(normOld, "\n")
	var newLines []string
	if normNew != "" || newText != "" {
		newLines = strings.Split(normNew, "\n")
		if newHadTrailingNL {
			newLines = append(newLines, "")
		}
	}
	if len(oldLines) == 0 || len(oldLines) > len(fileLines) {
		hint := closestLineHint(content, oldText)
		return "", "", fmt.Errorf("old_text not found in file%s", hint)
	}

	tiers := []struct {
		name string
		eq   func(a, b string) bool
	}{
		{
			name: "trim_trailing",
			eq: func(a, b string) bool {
				return strings.TrimRightFunc(a, unicode.IsSpace) == strings.TrimRightFunc(b, unicode.IsSpace)
			},
		},
		{
			name: "indent_adaptive",
			eq: func(a, b string) bool {
				return strings.TrimSpace(a) == strings.TrimSpace(b)
			},
		},
		{
			name: "normalized_ws",
			eq: func(a, b string) bool {
				return normalizeFuzzyPunctAndWS(a) == normalizeFuzzyPunctAndWS(b)
			},
		},
	}

	for _, tier := range tiers {
		var matchStarts []int
		limit := len(fileLines) - len(oldLines)
		for i := 0; i <= limit; i++ {
			ok := true
			for j := 0; j < len(oldLines); j++ {
				if !tier.eq(fileLines[i+j], oldLines[j]) {
					ok = false
					break
				}
			}
			if ok {
				matchStarts = append(matchStarts, i)
			}
		}
		if len(matchStarts) == 0 {
			continue
		}
		if len(matchStarts) > 1 && !replaceAll {
			lineNums := make([]string, 0, len(matchStarts))
			for _, ms := range matchStarts {
				lineNums = append(lineNums, fmt.Sprintf("%d", ms+1))
			}
			return "", "", fmt.Errorf("old_text fuzzy-matched %d locations (lines %s); include more surrounding context lines", len(matchStarts), strings.Join(lineNums, ", "))
		}

		// Apply matched line span(s) in reverse order so indices stay valid
		resultLines := append([]string(nil), fileLines...)
		for k := len(matchStarts) - 1; k >= 0; k-- {
			st := matchStarts[k]
			en := st + len(oldLines)
			adjNew := newLines
			if tier.name != "trim_trailing" && len(newLines) > 0 {
				adjNew = reindentReplacementLines(newLines, oldLines, resultLines[st:en])
			}
			updatedSlice := make([]string, 0, len(resultLines)-len(oldLines)+len(adjNew))
			updatedSlice = append(updatedSlice, resultLines[:st]...)
			updatedSlice = append(updatedSlice, adjNew...)
			updatedSlice = append(updatedSlice, resultLines[en:]...)
			resultLines = updatedSlice
			if !replaceAll {
				break
			}
		}
		return strings.Join(resultLines, lineSep), tier.name, nil
	}

	// Tier 5: Strip accidentally pasted read_file sequential line-number prefixes (e.g. "42: code")
	if strippedOld, okOld := stripSequentialLinePrefixes(oldLines); okOld {
		retryNew := newText
		if len(newLines) > 0 {
			if strippedNew, okNew := stripSequentialLinePrefixes(newLines); okNew {
				retryNew = strings.Join(strippedNew, lineSep)
			}
		}
		if out, _, retryErr := fuzzyReplaceText(content, strings.Join(strippedOld, lineSep), retryNew, replaceAll); retryErr == nil {
			return out, "line_num_stripped", nil
		}
	}

	hint := closestLineHint(content, oldText)
	return "", "", fmt.Errorf("old_text not found in file%s", hint)
}

// stripSequentialLinePrefixes detects and strips read_file "N: " prefixes ONLY when every
// non-empty line in lines carries a strictly consecutive (+1) positive integer line prefix.
func stripSequentialLinePrefixes(lines []string) ([]string, bool) {
	if len(lines) == 0 {
		return nil, false
	}
	out := make([]string, len(lines))
	expectedNum := -1
	nonEmptyCount := 0
	for i, ln := range lines {
		if strings.TrimSpace(ln) == "" {
			out[i] = ""
			if expectedNum > 0 {
				expectedNum++
			}
			continue
		}
		num, rest, ok := parseNumberedLinePrefix(ln)
		if !ok {
			return nil, false
		}
		if expectedNum > 0 && num != expectedNum {
			return nil, false
		}
		expectedNum = num + 1
		nonEmptyCount++
		out[i] = rest
	}
	if nonEmptyCount == 0 {
		return nil, false
	}
	return out, true
}

func parseNumberedLinePrefix(ln string) (int, string, bool) {
	trimmedLeft := strings.TrimLeft(ln, " 	")
	colonIdx := strings.IndexByte(trimmedLeft, ':')
	if colonIdx <= 0 || colonIdx > 7 {
		return 0, "", false
	}
	num := 0
	for i := 0; i < colonIdx; i++ {
		ch := trimmedLeft[i]
		if ch < '0' || ch > '9' {
			return 0, "", false
		}
		num = num*10 + int(ch-'0')
	}
	if num <= 0 {
		return 0, "", false
	}
	rest := trimmedLeft[colonIdx+1:]
	if rest == "" {
		return num, "", true
	}
	if rest[0] != ' ' && rest[0] != '	' {
		return 0, "", false
	}
	if rest[0] == ' ' {
		rest = rest[1:]
	}
	return num, rest, true
}

// --- 3. Codex Freeform '*** Begin Patch ... *** End Patch' Engine ---

type codexPatchHunk struct {
	header string
	lines  []string // each starts with ' ', '-', or '+'
}

type codexFileOp struct {
	kind     string // "add" | "update" | "delete"
	relPath  string
	movePath string
	addBody  string
	hunks    []codexPatchHunk
}

func stripOptionalCodeFence(s string) string {
	trimmed := strings.TrimSpace(s)
	if strings.HasPrefix(trimmed, "```") {
		if nl := strings.IndexByte(trimmed, '\n'); nl != -1 {
			trimmed = trimmed[nl+1:]
			if endFence := strings.LastIndex(trimmed, "```"); endFence != -1 {
				trimmed = trimmed[:endFence]
			}
		}
	}
	return strings.TrimSpace(trimmed)
}

func parseCodexFreeformPatch(raw string) ([]codexFileOp, error) {
	cleaned := strings.ReplaceAll(stripOptionalCodeFence(raw), "\r\n", "\n")
	lines := strings.Split(cleaned, "\n")

	beginIdx := -1
	endIdx := -1
	for i, ln := range lines {
		t := strings.TrimSpace(ln)
		if t == "*** Begin Patch" && beginIdx == -1 {
			beginIdx = i
		} else if t == "*** End Patch" {
			endIdx = i
			break
		}
	}
	if beginIdx == -1 {
		return nil, fmt.Errorf("invalid patch format: missing '*** Begin Patch' header")
	}
	if endIdx == -1 {
		endIdx = len(lines)
	}

	var ops []codexFileOp
	i := beginIdx + 1
	for i < endIdx {
		ln := lines[i]
		trimmed := strings.TrimSpace(ln)
		if trimmed == "" {
			i++
			continue
		}
		switch {
		case strings.HasPrefix(trimmed, "*** Add File:"):
			target := strings.TrimSpace(strings.TrimPrefix(trimmed, "*** Add File:"))
			if target == "" {
				return nil, fmt.Errorf("line %d: '*** Add File:' missing path", i+1)
			}
			i++
			var bodyLines []string
			for i < endIdx && !strings.HasPrefix(strings.TrimSpace(lines[i]), "*** ") {
				cl := lines[i]
				if strings.HasPrefix(cl, "+") {
					bodyLines = append(bodyLines, cl[1:])
				} else if cl == "" {
					bodyLines = append(bodyLines, "")
				} else {
					return nil, fmt.Errorf("line %d in Add File %s: expected '+' prefix, got %q", i+1, target, cl)
				}
				i++
			}
			body := strings.Join(bodyLines, "\n")
			if len(bodyLines) > 0 && !strings.HasSuffix(body, "\n") {
				body += "\n"
			}
			ops = append(ops, codexFileOp{kind: "add", relPath: target, addBody: body})

		case strings.HasPrefix(trimmed, "*** Delete File:"):
			target := strings.TrimSpace(strings.TrimPrefix(trimmed, "*** Delete File:"))
			if target == "" {
				return nil, fmt.Errorf("line %d: '*** Delete File:' missing path", i+1)
			}
			ops = append(ops, codexFileOp{kind: "delete", relPath: target})
			i++

		case strings.HasPrefix(trimmed, "*** Update File:"):
			target := strings.TrimSpace(strings.TrimPrefix(trimmed, "*** Update File:"))
			if target == "" {
				return nil, fmt.Errorf("line %d: '*** Update File:' missing path", i+1)
			}
			i++
			moveTo := ""
			if i < endIdx && strings.HasPrefix(strings.TrimSpace(lines[i]), "*** Move to:") {
				moveTo = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(lines[i]), "*** Move to:"))
				i++
			}
			var hunks []codexPatchHunk
			var cur *codexPatchHunk
			for i < endIdx && !strings.HasPrefix(strings.TrimSpace(lines[i]), "*** ") {
				cl := lines[i]
				if strings.TrimSpace(cl) == "*** End of File" {
					i++
					continue
				}
				if strings.HasPrefix(cl, "@@") {
					if cur != nil && len(cur.lines) > 0 {
						hunks = append(hunks, *cur)
					}
					h := codexPatchHunk{header: strings.TrimSpace(strings.TrimPrefix(cl, "@@"))}
					cur = &h
					i++
					continue
				}
				if cur == nil {
					cur = &codexPatchHunk{}
				}
				if cl == "" {
					cur.lines = append(cur.lines, " ")
				} else if cl[0] == ' ' || cl[0] == '+' || cl[0] == '-' {
					cur.lines = append(cur.lines, cl)
				} else {
					cur.lines = append(cur.lines, " "+cl)
				}
				i++
			}
			if cur != nil && len(cur.lines) > 0 {
				hunks = append(hunks, *cur)
			}
			ops = append(ops, codexFileOp{kind: "update", relPath: target, movePath: moveTo, hunks: hunks})

		default:
			return nil, fmt.Errorf("line %d: unexpected patch directive %q", i+1, trimmed)
		}
	}
	if len(ops) == 0 {
		return nil, fmt.Errorf("patch contains 0 file operations")
	}
	if len(ops) > maxBatchFiles {
		return nil, fmt.Errorf("patch exceeds max batch size (%d files)", maxBatchFiles)
	}
	return ops, nil
}

func seekSequenceFrom(fileLines, pattern []string, startFrom int) (int, string, error) {
	if len(pattern) == 0 {
		return startFrom, "exact", nil
	}
	if len(pattern) > len(fileLines) {
		return -1, "", fmt.Errorf("context block (%d lines) is longer than file (%d lines)", len(pattern), len(fileLines))
	}
	tiers := []struct {
		name string
		eq   func(a, b string) bool
	}{
		{"exact", func(a, b string) bool { return a == b }},
		{"trim_trailing", func(a, b string) bool {
			return strings.TrimRightFunc(a, unicode.IsSpace) == strings.TrimRightFunc(b, unicode.IsSpace)
		}},
		{"indent_adaptive", func(a, b string) bool {
			return strings.TrimSpace(a) == strings.TrimSpace(b)
		}},
		{"normalized_ws", func(a, b string) bool {
			return normalizeFuzzyPunctAndWS(a) == normalizeFuzzyPunctAndWS(b)
		}},
	}

	limit := len(fileLines) - len(pattern)
	for _, tier := range tiers {
		// 1. Prefer unique or forward match >= startFrom
		var forwardMatches []int
		for i := startFrom; i <= limit; i++ {
			ok := true
			for j := 0; j < len(pattern); j++ {
				if !tier.eq(fileLines[i+j], pattern[j]) {
					ok = false
					break
				}
			}
			if ok {
				forwardMatches = append(forwardMatches, i)
			}
		}
		if len(forwardMatches) == 1 {
			return forwardMatches[0], tier.name, nil
		}
		if len(forwardMatches) > 1 && tier.name == "exact" {
			return forwardMatches[0], tier.name, nil
		}
		// 2. Fallback scan across full file if hunk order was reversed
		var allMatches []int
		for i := 0; i <= limit; i++ {
			ok := true
			for j := 0; j < len(pattern); j++ {
				if !tier.eq(fileLines[i+j], pattern[j]) {
					ok = false
					break
				}
			}
			if ok {
				allMatches = append(allMatches, i)
			}
		}
		if len(allMatches) == 1 {
			return allMatches[0], tier.name, nil
		}
		if len(allMatches) > 1 {
			return -1, "", fmt.Errorf("hunk context matched %d ambiguous locations; include more surrounding context lines", len(allMatches))
		}
	}
	if strippedPat, ok := stripSequentialLinePrefixes(pattern); ok {
		if pos, _, retryErr := seekSequenceFrom(fileLines, strippedPat, startFrom); retryErr == nil {
			return pos, "line_num_stripped", nil
		}
	}
	hint := closestLineHint(strings.Join(fileLines, "\n"), strings.Join(pattern, "\n"))
	return -1, "", fmt.Errorf("hunk context not found in file (first line: %q)%s", pattern[0], hint)
}

func applyCodexHunksInMemory(original string, hunks []codexPatchHunk) (string, error) {
	if len(hunks) == 0 {
		return original, nil
	}
	hasCRLF := strings.Contains(original, "\r\n")
	norm := strings.ReplaceAll(original, "\r\n", "\n")
	hadTrailingNL := strings.HasSuffix(norm, "\n")
	trimmed := strings.TrimSuffix(norm, "\n")
	var fileLines []string
	if trimmed != "" || len(norm) > 0 {
		if trimmed == "" {
			fileLines = []string{}
		} else {
			fileLines = strings.Split(trimmed, "\n")
		}
	}

	cursor := 0
	for hIdx, hk := range hunks {
		var oldSeq []string
		var newSeq []string
		for _, hl := range hk.lines {
			if len(hl) == 0 {
				oldSeq = append(oldSeq, "")
				newSeq = append(newSeq, "")
				continue
			}
			switch hl[0] {
			case ' ':
				oldSeq = append(oldSeq, hl[1:])
				newSeq = append(newSeq, hl[1:])
			case '-':
				oldSeq = append(oldSeq, hl[1:])
			case '+':
				newSeq = append(newSeq, hl[1:])
			}
		}
		pos, tier, err := seekSequenceFrom(fileLines, oldSeq, cursor)
		if err != nil {
			return "", fmt.Errorf("hunk[%d]: %v", hIdx, err)
		}
		adjNew := newSeq
		if tier == "indent_adaptive" || tier == "normalized_ws" {
			adjNew = reindentReplacementLines(newSeq, oldSeq, fileLines[pos:pos+len(oldSeq)])
		}
		nextLines := make([]string, 0, len(fileLines)-len(oldSeq)+len(adjNew))
		nextLines = append(nextLines, fileLines[:pos]...)
		nextLines = append(nextLines, adjNew...)
		nextLines = append(nextLines, fileLines[pos+len(oldSeq):]...)
		fileLines = nextLines
		cursor = pos + len(adjNew)
	}

	sep := "\n"
	if hasCRLF {
		sep = "\r\n"
	}
	joined := strings.Join(fileLines, sep)
	if hadTrailingNL && len(fileLines) > 0 {
		joined += sep
	}
	return joined, nil
}

// tryLocalCodexApplyPatchOnTemp delegates a single Update File patch to the local `codex --codex-run-as-apply-patch`
// primitive inside an isolated /tmp staging directory if our pure-Go matcher misses an exotic hunk.
func tryLocalCodexApplyPatchOnTemp(originalBytes []byte, singlePatchText string, relName string) (string, bool) {
	home := config.RealUserHomeDir()
	candidates := []string{
		filepath.Join(home, ".npm-global", "bin", "codex"),
		"/opt/homebrew/bin/codex",
		"/usr/local/bin/codex",
	}
	codexBin := ""
	for _, c := range candidates {
		if fi, err := os.Stat(c); err == nil && !fi.IsDir() {
			codexBin = c
			break
		}
	}
	if codexBin == "" {
		if lp, err := exec.LookPath("codex"); err == nil {
			codexBin = lp
		}
	}
	if codexBin == "" {
		return "", false
	}
	tmpDir, err := os.MkdirTemp("", "ggrav-codex-patch-*")
	if err != nil {
		return "", false
	}
	defer os.RemoveAll(tmpDir)

	safeBase := filepath.Base(relName)
	stageFile := filepath.Join(tmpDir, safeBase)
	if err := os.WriteFile(stageFile, originalBytes, 0o600); err != nil {
		return "", false
	}
	rewritten := strings.Replace(singlePatchText, relName, safeBase, 1)
	cmd := exec.Command(codexBin, "--codex-run-as-apply-patch", rewritten)
	cmd.Dir = tmpDir
	if err := cmd.Run(); err != nil {
		return "", false
	}
	outBytes, err := os.ReadFile(stageFile)
	if err != nil {
		return "", false
	}
	return string(outBytes), true
}

func (p *Provider) handleCodexFreeformPatch(ctx context.Context, rawPatch string, outerArgs map[string]any) (*protocol.ToolResult, error) {
	ops, err := parseCodexFreeformPatch(rawPatch)
	if err != nil {
		return protocol.ErrorResult(err.Error()), nil
	}
	baseDirRaw := firstNonEmptyStr(outerArgs, "workdir", "cwd")
	baseDir := p.defaultWorkspaceRoot()
	if baseDirRaw != "" {
		bRes, bErr := p.guard.ResolvePath(baseDirRaw, "")
		if bErr != nil {
			return protocol.ErrorResult(bErr.Error()), nil
		}
		baseDir = bRes
	}

	// Resolve and deduplicate all touched target paths inside allowed_roots
	var lockTargets []string
	lockSeen := map[string]bool{}
	type resolvedOp struct {
		op          codexFileOp
		srcResolved string
		dstResolved string
	}
	resOps := make([]resolvedOp, len(ops))
	resolveAgainstBase := func(raw string) (string, error) {
		exp := config.ExpandHome(raw)
		if !filepath.IsAbs(exp) && baseDir != "" {
			exp = filepath.Join(baseDir, exp)
		}
		return p.guard.ResolvePath(exp, "")
	}
	for idx, op := range ops {
		src, sErr := resolveAgainstBase(op.relPath)
		if sErr != nil {
			return protocol.ErrorResult(fmt.Sprintf("patch op[%d] (%s): %v", idx, op.relPath, sErr)), nil
		}
		dst := src
		if op.movePath != "" {
			d, dErr := resolveAgainstBase(op.movePath)
			if dErr != nil {
				return protocol.ErrorResult(fmt.Sprintf("patch op[%d] move target (%s): %v", idx, op.movePath, dErr)), nil
			}
			dst = d
		}
		if !lockSeen[src] {
			lockSeen[src] = true
			lockTargets = append(lockTargets, src)
		}
		if !lockSeen[dst] {
			lockSeen[dst] = true
			lockTargets = append(lockTargets, dst)
		}
		resOps[idx] = resolvedOp{op: op, srcResolved: src, dstResolved: dst}
	}

	vSpec, vErr := p.prepareVerifySpec(outerArgs, filepath.Dir(lockTargets[0]))
	if vErr != nil {
		return protocol.ErrorResult(vErr.Error()), nil
	}
	checkpointNote := strings.TrimSpace(strArg(outerArgs, "checkpoint_note"))

	unlock := p.lockFilesSorted(lockTargets)
	unlocked := false
	releaseLocks := func() {
		if !unlocked {
			unlocked = true
			unlock()
		}
	}
	defer releaseLocks()

	// Phase 1: In-memory validation & preparation (0 disk writes if any file fails)
	var prepared []*preparedFilePatch
	for idx, ro := range resOps {
		switch ro.op.kind {
		case "add":
			if _, stErr := os.Stat(ro.srcResolved); stErr == nil {
				return protocol.ErrorResult(fmt.Sprintf("patch op[%d]: Add File target already exists: %s (use '*** Update File:' instead)", idx, config.TildePath(ro.srcResolved))), nil
			}
			prepared = append(prepared, &preparedFilePatch{
				rawPath:  ro.op.relPath,
				resolved: ro.srcResolved,
				existed:  false,
				updated:  ro.op.addBody,
				perm:     0o644,
			})

		case "delete":
			oldB, rErr := os.ReadFile(ro.srcResolved)
			if rErr != nil {
				return protocol.ErrorResult(fmt.Sprintf("patch op[%d]: Delete File target cannot be read (%s): %v", idx, config.TildePath(ro.srcResolved), rErr)), nil
			}
			perm := os.FileMode(0o644)
			if fi, stErr := os.Stat(ro.srcResolved); stErr == nil {
				perm = fi.Mode().Perm()
			}
			prepared = append(prepared, &preparedFilePatch{
				rawPath:    ro.op.relPath,
				resolved:   ro.srcResolved,
				existed:    true,
				deleteFile: true,
				oldBytes:   oldB,
				updated:    "",
				perm:       perm,
			})

		case "update":
			oldB, rErr := os.ReadFile(ro.srcResolved)
			if rErr != nil {
				return protocol.ErrorResult(fmt.Sprintf("patch op[%d]: Update File target does not exist (%s): %v", idx, config.TildePath(ro.srcResolved), rErr)), nil
			}
			perm := os.FileMode(0o644)
			if fi, stErr := os.Stat(ro.srcResolved); stErr == nil {
				perm = fi.Mode().Perm()
			}
			updatedStr, hErr := applyCodexHunksInMemory(string(oldB), ro.op.hunks)
			if hErr != nil {
				if len(ops) == 1 && ro.dstResolved == ro.srcResolved {
					if codexOut, ok := tryLocalCodexApplyPatchOnTemp(oldB, stripOptionalCodeFence(rawPatch), ro.op.relPath); ok {
						updatedStr = codexOut
						hErr = nil
					}
				}
			}
			if hErr != nil {
				return protocol.ErrorResult(fmt.Sprintf("patch op[%d] (%s): %v", idx, config.TildePath(ro.srcResolved), hErr)), nil
			}

			if ro.dstResolved != ro.srcResolved {
				if _, stErr := os.Stat(ro.dstResolved); stErr == nil {
					return protocol.ErrorResult(fmt.Sprintf("patch op[%d]: Move destination already exists: %s", idx, config.TildePath(ro.dstResolved))), nil
				}
				prepared = append(prepared,
					&preparedFilePatch{
						rawPath:    ro.op.relPath,
						resolved:   ro.srcResolved,
						existed:    true,
						deleteFile: true,
						oldBytes:   oldB,
						updated:    "",
						perm:       perm,
					},
					&preparedFilePatch{
						rawPath:  ro.op.movePath,
						resolved: ro.dstResolved,
						existed:  false,
						updated:  updatedStr,
						perm:     perm,
					},
				)
			} else {
				prepared = append(prepared, &preparedFilePatch{
					rawPath:  ro.op.relPath,
					resolved: ro.srcResolved,
					existed:  true,
					oldBytes: oldB,
					updated:  updatedStr,
					perm:     perm,
				})
			}
		}
	}

	if boolArg(outerArgs, "dry_run", false) {
		releaseLocks()
		return buildDryRunResult(prepared), nil
	}

	// Phase 2: Snapshot into Change Time Machine
	var snapID string
	if len(prepared) == 1 && !prepared[0].deleteFile {
		pf := prepared[0]
		a, r := countDiffLineStats(pf.oldBytes, []byte(pf.updated))
		snapID, err = p.createSnapshotWithStats(pf.resolved, pf.existed, pf.oldBytes, a, r)
	} else {
		snapID, err = p.createBatchSnapshot(prepared)
	}
	if err != nil {
		return protocol.ErrorResult(fmt.Sprintf("snapshot failed: %v", err)), nil
	}

	// Phase 3: Commit atomically
	for i, pf := range prepared {
		if pf.deleteFile {
			if rmErr := os.Remove(pf.resolved); rmErr != nil && !os.IsNotExist(rmErr) {
				p.rollbackPrepared(prepared[:i])
				return protocol.ErrorResult(fmt.Sprintf("delete failed (%s): %v", config.TildePath(pf.resolved), rmErr)), nil
			}
			continue
		}
		if !pf.existed {
			if mkErr := os.MkdirAll(filepath.Dir(pf.resolved), 0o755); mkErr != nil {
				p.rollbackPrepared(prepared[:i])
				return protocol.ErrorResult(fmt.Sprintf("mkdir failed: %v", mkErr)), nil
			}
		}
		if wErr := atomicWriteFile(pf.resolved, []byte(pf.updated), pf.perm); wErr != nil {
			p.rollbackPrepared(prepared[:i])
			return protocol.ErrorResult(fmt.Sprintf("atomic write failed: %v", wErr)), nil
		}
	}
	p.invalidateTreeCache()
	releaseLocks()

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Applied Codex patch across %d file(s)\nsnapshot_id: %s\n", len(prepared), snapID))
	fileMetas := make([]map[string]any, 0, len(prepared))
	touched := make([]string, 0, len(prepared))
	for _, pf := range prepared {
		if pf.deleteFile {
			sb.WriteString(fmt.Sprintf("\n## Deleted %s\n", config.TildePath(pf.resolved)))
			fileMetas = append(fileMetas, map[string]any{"path": pf.resolved, "deleted": true})
			touched = append(touched, fmt.Sprintf("%s (deleted)", pf.resolved))
			continue
		}
		nh := shortHash([]byte(pf.updated))
		sb.WriteString(fmt.Sprintf("\n## %s (new_file_hash: %s)\n%s", config.TildePath(pf.resolved), nh, buildSimpleDiff(pf.resolved, string(pf.oldBytes), pf.updated)))
		fileMetas = append(fileMetas, map[string]any{"path": pf.resolved, "new_file_hash": nh})
		touched = append(touched, fmt.Sprintf("%s (%s)", pf.resolved, nh))
	}
	stepsSaved := len(prepared) - 1
	if stepsSaved < 0 {
		stepsSaved = 0
	}
	res := protocol.TextResult(sb.String(), map[string]any{
		"batch_count": len(prepared),
		"steps_saved": stepsSaved,
		"snapshot_id": snapID,
		"files":       fileMetas,
	})
	return p.finalizePatchPostCommit(ctx, res, snapID, touched, vSpec, checkpointNote), nil
}
