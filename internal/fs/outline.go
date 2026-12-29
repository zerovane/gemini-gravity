package fs

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"strings"
)

// BuildSymbolOutline extracts a zero-index structural outline with [Lstart-Lend] line spans.
// Go files use stdlib go/parser + go/ast for compiler-exact AST declarations; Python, Markdown,
// and brace-scoped languages (.ts/.tsx/.js/.jsx/.swift/.rs/.java/.kt/.c/.cpp/.h/.cs/.zig) use
// comment- and string-aware structural scanners in < 1ms with zero external dependencies.
func BuildSymbolOutline(filePath string, data []byte) ([]string, string) {
	ext := strings.ToLower(filepath.Ext(filePath))
	switch ext {
	case ".go":
		return outlineGo(filePath, data), "go"
	case ".md", ".mdx", ".markdown":
		return outlineMarkdown(splitNormalizedLines(data)), "markdown"
	case ".py", ".pyi":
		return outlinePython(splitNormalizedLines(data)), "python"
	case ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs":
		return outlineBraceLanguage("ts", splitNormalizedLines(data)), "typescript"
	case ".swift":
		return outlineBraceLanguage("swift", splitNormalizedLines(data)), "swift"
	case ".rs":
		return outlineBraceLanguage("rust", splitNormalizedLines(data)), "rust"
	case ".java":
		return outlineBraceLanguage("java", splitNormalizedLines(data)), "java"
	case ".kt", ".kts":
		return outlineBraceLanguage("kotlin", splitNormalizedLines(data)), "kotlin"
	case ".c", ".cc", ".cpp", ".cxx", ".h", ".hh", ".hpp", ".cs", ".zig":
		return outlineBraceLanguage("c", splitNormalizedLines(data)), "c_family"
	default:
		return nil, ""
	}
}

func splitNormalizedLines(data []byte) []string {
	s := strings.ReplaceAll(string(data), "\r\n", "\n")
	return strings.Split(s, "\n")
}

func outlineGo(filePath string, data []byte) []string {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filePath, data, parser.AllErrors)
	if file == nil {
		_ = err
		return nil
	}
	var out []string
	if file.Name != nil && file.Name.Name != "" {
		pkgLine := fset.Position(file.Package).Line
		if pkgLine < 1 {
			pkgLine = 1
		}
		out = append(out, fmt.Sprintf("[L%d-L%d] package %s", pkgLine, pkgLine, file.Name.Name))
	}

	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.GenDecl:
			switch d.Tok {
			case token.TYPE:
				for _, spec := range d.Specs {
					ts, ok := spec.(*ast.TypeSpec)
					if !ok || ts.Name == nil {
						continue
					}
					startL := fset.Position(ts.Pos()).Line
					endL := fset.Position(ts.End()).Line
					if len(d.Specs) == 1 {
						startL = fset.Position(d.Pos()).Line
						endL = fset.Position(d.End()).Line
					}
					tp := ""
					if ts.TypeParams != nil && len(ts.TypeParams.List) > 0 {
						tp = "[" + formatFieldListCompact(fset, ts.TypeParams) + "]"
					}
					switch t := ts.Type.(type) {
					case *ast.StructType:
						out = append(out, fmt.Sprintf("[L%d-L%d] type %s%s struct", startL, endL, ts.Name.Name, tp))
					case *ast.InterfaceType:
						out = append(out, fmt.Sprintf("[L%d-L%d] type %s%s interface", startL, endL, ts.Name.Name, tp))
						if t.Methods != nil && len(t.Methods.List) <= 24 {
							for _, m := range t.Methods.List {
								mStart := fset.Position(m.Pos()).Line
								mEnd := fset.Position(m.End()).Line
								if len(m.Names) > 0 {
									sig := formatASTSingleLine(fset, m.Type)
									sig = strings.TrimPrefix(sig, "func")
									out = append(out, fmt.Sprintf("[L%d-L%d]   %s%s", mStart, mEnd, m.Names[0].Name, sig))
								} else {
									out = append(out, fmt.Sprintf("[L%d-L%d]   %s", mStart, mEnd, formatASTSingleLine(fset, m.Type)))
								}
							}
						}
					default:
						sep := " "
						if ts.Assign.IsValid() {
							sep = " = "
						}
						rhs := truncateClean(formatASTSingleLine(fset, ts.Type), 88)
						out = append(out, fmt.Sprintf("[L%d-L%d] type %s%s%s%s", startL, endL, ts.Name.Name, tp, sep, rhs))
					}
				}
			case token.CONST, token.VAR:
				var names []string
				for _, spec := range d.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for _, ident := range vs.Names {
						if ident != nil && ident.Name != "_" && ident.Name != "" {
							names = append(names, ident.Name)
						}
					}
				}
				if len(names) == 0 {
					continue
				}
				kw := "var"
				if d.Tok == token.CONST {
					kw = "const"
				}
				startL := fset.Position(d.Pos()).Line
				endL := fset.Position(d.End()).Line
				summary := strings.Join(names, ", ")
				if len(names) > 6 {
					summary = strings.Join(names[:6], ", ") + fmt.Sprintf(", ... (+%d)", len(names)-6)
				}
				out = append(out, fmt.Sprintf("[L%d-L%d] %s %s", startL, endL, kw, summary))
			}
		case *ast.FuncDecl:
			if d.Name == nil {
				continue
			}
			startL := fset.Position(d.Pos()).Line
			endL := fset.Position(d.End()).Line
			sigCopy := &ast.FuncDecl{
				Recv: d.Recv,
				Name: d.Name,
				Type: d.Type,
				Body: nil,
			}
			sig := formatASTSingleLine(fset, sigCopy)
			if sig == "" {
				sig = "func " + d.Name.Name + "()"
			}
			out = append(out, fmt.Sprintf("[L%d-L%d] %s", startL, endL, truncateClean(sig, 140)))
		}
	}
	return out
}

func formatFieldListCompact(fset *token.FileSet, fl *ast.FieldList) string {
	if fl == nil || len(fl.List) == 0 {
		return ""
	}
	var parts []string
	for _, f := range fl.List {
		typeStr := formatASTSingleLine(fset, f.Type)
		if len(f.Names) == 0 {
			parts = append(parts, typeStr)
			continue
		}
		var names []string
		for _, n := range f.Names {
			names = append(names, n.Name)
		}
		parts = append(parts, strings.Join(names, ", ")+" "+typeStr)
	}
	return strings.Join(parts, ", ")
}

func formatASTSingleLine(fset *token.FileSet, node any) string {
	if node == nil {
		return ""
	}
	var buf bytes.Buffer
	if err := format.Node(&buf, fset, node); err != nil {
		return ""
	}
	return collapseWhitespace(buf.String())
}

func collapseWhitespace(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	s = strings.ReplaceAll(s, "( ", "(")
	s = strings.ReplaceAll(s, ", )", ")")
	s = strings.ReplaceAll(s, " )", ")")
	return s
}

func truncateClean(s string, maxLen int) string {
	if maxLen <= 0 || len(s) <= maxLen {
		return s
	}
	return strings.TrimSpace(s[:maxLen-3]) + "..."
}

type mdHeading struct {
	level     int
	startLine int
	text      string
}

func outlineMarkdown(lines []string) []string {
	var headings []mdHeading
	inFence := false
	var fenceChar byte
	fenceLen := 0

	for idx, raw := range lines {
		trimmed := strings.TrimSpace(raw)
		if len(trimmed) >= 3 && (trimmed[0] == '`' || trimmed[0] == '~') {
			ch := trimmed[0]
			cnt := 0
			for cnt < len(trimmed) && trimmed[cnt] == ch {
				cnt++
			}
			if cnt >= 3 {
				if !inFence {
					inFence = true
					fenceChar = ch
					fenceLen = cnt
					continue
				} else if ch == fenceChar && cnt >= fenceLen && strings.TrimSpace(trimmed[cnt:]) == "" {
					inFence = false
					continue
				}
			}
		}
		if inFence || !strings.HasPrefix(trimmed, "#") {
			continue
		}
		lvl := 0
		for lvl < len(trimmed) && trimmed[lvl] == '#' {
			lvl++
		}
		if lvl >= 1 && lvl <= 6 && lvl < len(trimmed) && (trimmed[lvl] == ' ' || trimmed[lvl] == '\t') {
			title := strings.TrimSpace(trimmed)
			headings = append(headings, mdHeading{
				level:     lvl,
				startLine: idx + 1,
				text:      truncateClean(title, 120),
			})
		}
	}
	if len(headings) == 0 {
		return nil
	}
	totalLines := len(lines)
	out := make([]string, 0, len(headings))
	for i, h := range headings {
		endLine := totalLines
		for j := i + 1; j < len(headings); j++ {
			if headings[j].level <= h.level {
				endLine = headings[j].startLine - 1
				break
			}
		}
		if endLine < h.startLine {
			endLine = h.startLine
		}
		indent := strings.Repeat("  ", h.level-1)
		out = append(out, fmt.Sprintf("[L%d-L%d] %s%s", h.startLine, endLine, indent, h.text))
	}
	return out
}

var rePyDecl = regexp.MustCompile(`^(async\s+def|def|class)\s+([A-Za-z_][A-Za-z0-9_]*.*)$`)

type pySym struct {
	startLine  int
	defLine    int
	sigEndLine int
	indentCols int
	sig        string
}

func outlinePython(lines []string) []string {
	total := len(lines)
	inTriple := make([]bool, total+1)
	curTriple := ""
	for i, line := range lines {
		inTriple[i] = curTriple != ""
		curTriple = advancePyTripleQuote(line, curTriple)
	}

	var syms []pySym
	decoratorStart := 0
	decoratorIndent := -1

	for i := 0; i < total; i++ {
		if inTriple[i] {
			continue
		}
		raw := lines[i]
		trimmed := strings.TrimSpace(stripPyComment(raw))
		if trimmed == "" {
			continue
		}
		ind := countIndentCols(raw)
		if strings.HasPrefix(trimmed, "@") {
			if decoratorStart == 0 || ind != decoratorIndent {
				decoratorStart = i + 1
				decoratorIndent = ind
			}
			continue
		}
		if m := rePyDecl.FindStringSubmatch(trimmed); m != nil {
			startL := i + 1
			if decoratorStart > 0 && decoratorIndent == ind {
				startL = decoratorStart
			}
			decoratorStart = 0
			decoratorIndent = -1

			sigParts := []string{trimmed}
			sigEnd := i
			parenDepth := countParenDelta(trimmed)
			for parenDepth > 0 && sigEnd+1 < total && sigEnd-i < 8 {
				sigEnd++
				nextClean := strings.TrimSpace(stripPyComment(lines[sigEnd]))
				if nextClean != "" {
					sigParts = append(sigParts, nextClean)
					parenDepth += countParenDelta(nextClean)
				}
			}
			fullSig := collapseWhitespace(strings.Join(sigParts, " "))
			fullSig = strings.TrimSuffix(fullSig, ":")
			syms = append(syms, pySym{
				startLine:  startL,
				defLine:    i + 1,
				sigEndLine: sigEnd + 1,
				indentCols: ind,
				sig:        truncateClean(fullSig, 130),
			})
			continue
		}
		decoratorStart = 0
		decoratorIndent = -1
	}

	if len(syms) == 0 {
		return nil
	}

	out := make([]string, 0, len(syms))
	var indentStack []int
	for idx, s := range syms {
		lastContent := s.sigEndLine
		for k := s.sigEndLine; k < total; k++ {
			if inTriple[k] {
				lastContent = k + 1
				continue
			}
			raw := lines[k]
			clean := strings.TrimSpace(stripPyComment(raw))
			if clean == "" {
				continue
			}
			ind := countIndentCols(raw)
			if ind <= s.indentCols {
				break
			}
			lastContent = k + 1
		}
		if idx+1 < len(syms) && lastContent >= syms[idx+1].startLine && syms[idx+1].indentCols <= s.indentCols {
			lastContent = syms[idx+1].startLine - 1
		}
		if lastContent < s.startLine {
			lastContent = s.startLine
		}

		for len(indentStack) > 0 && indentStack[len(indentStack)-1] >= s.indentCols {
			indentStack = indentStack[:len(indentStack)-1]
		}
		depth := len(indentStack)
		indentStack = append(indentStack, s.indentCols)
		if depth > 4 {
			depth = 4
		}
		prefix := strings.Repeat("  ", depth)
		out = append(out, fmt.Sprintf("[L%d-L%d] %s%s", s.startLine, lastContent, prefix, s.sig))
	}
	return out
}

func advancePyTripleQuote(line string, active string) string {
	const dq3 = "\"\"\""
	const sq3 = "'''"
	i := 0
	for i < len(line) {
		if active != "" {
			if line[i] == '\\' {
				i += 2
				continue
			}
			if strings.HasPrefix(line[i:], active) {
				active = ""
				i += 3
				continue
			}
			i++
			continue
		}
		ch := line[i]
		if ch == '#' {
			break
		}
		if strings.HasPrefix(line[i:], dq3) || strings.HasPrefix(line[i:], sq3) {
			active = line[i : i+3]
			i += 3
			continue
		}
		if ch == '"' || ch == '\'' {
			q := ch
			i++
			for i < len(line) {
				if line[i] == '\\' {
					i += 2
					continue
				}
				if line[i] == q {
					i++
					break
				}
				i++
			}
			continue
		}
		i++
	}
	return active
}

func stripPyComment(line string) string {
	inQuote := byte(0)
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if inQuote != 0 {
			if ch == '\\' {
				i++
				continue
			}
			if ch == inQuote {
				inQuote = 0
			}
			continue
		}
		if ch == '"' || ch == '\'' {
			inQuote = ch
			continue
		}
		if ch == '#' {
			return line[:i]
		}
	}
	return line
}

func countIndentCols(s string) int {
	cols := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ':
			cols++
		case '\t':
			cols += 4
		default:
			return cols
		}
	}
	return cols
}

func countParenDelta(s string) int {
	d := 0
	inQuote := byte(0)
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inQuote != 0 {
			if ch == '\\' {
				i++
				continue
			}
			if ch == inQuote {
				inQuote = 0
			}
			continue
		}
		if ch == '"' || ch == '\'' {
			inQuote = ch
			continue
		}
		switch ch {
		case '(', '[', '{':
			d++
		case ')', ']', '}':
			d--
		}
	}
	return d
}

type braceLineInfo struct {
	clean       string
	depthBefore int
	depthAfter  int
	hasOpen     bool
	firstOpenAt int
	minAfter    int
}

type braceLexState struct {
	inBlockComment bool
	inBacktick     bool
	inTripleQuote  bool
	depth          int
}

func scanBraceLines(lines []string) []braceLineInfo {
	const dq3 = "\"\"\""
	infos := make([]braceLineInfo, len(lines))
	var st braceLexState
	for idx, line := range lines {
		before := st.depth
		minDepth := st.depth
		hasOpen := false
		firstOpenDepth := st.depth
		var clean bytes.Buffer

		i := 0
		for i < len(line) {
			if st.inBlockComment {
				if i+1 < len(line) && line[i] == '*' && line[i+1] == '/' {
					st.inBlockComment = false
					clean.WriteByte(' ')
					i += 2
					continue
				}
				i++
				continue
			}
			if st.inTripleQuote {
				if strings.HasPrefix(line[i:], dq3) {
					st.inTripleQuote = false
					clean.WriteString(`""`)
					i += 3
					continue
				}
				if line[i] == '\\' {
					i += 2
					continue
				}
				i++
				continue
			}
			if st.inBacktick {
				if line[i] == '\\' {
					i += 2
					continue
				}
				if line[i] == '`' {
					st.inBacktick = false
					clean.WriteByte('`')
				}
				i++
				continue
			}

			ch := line[i]
			if i+1 < len(line) && ch == '/' && line[i+1] == '/' {
				break
			}
			if i+1 < len(line) && ch == '/' && line[i+1] == '*' {
				st.inBlockComment = true
				clean.WriteByte(' ')
				i += 2
				continue
			}
			if strings.HasPrefix(line[i:], dq3) {
				st.inTripleQuote = true
				clean.WriteString(`""`)
				i += 3
				continue
			}
			if ch == '`' {
				st.inBacktick = true
				clean.WriteByte('`')
				i++
				continue
			}
			if ch == '"' || ch == '\'' {
				q := ch
				clean.WriteByte(q)
				i++
				for i < len(line) {
					if line[i] == '\\' {
						i += 2
						continue
					}
					if line[i] == q {
						clean.WriteByte(q)
						i++
						break
					}
					i++
				}
				continue
			}
			if ch == '{' {
				if !hasOpen {
					hasOpen = true
					firstOpenDepth = st.depth
				}
				st.depth++
			} else if ch == '}' {
				st.depth--
				if st.depth < 0 {
					st.depth = 0
				}
				if st.depth < minDepth {
					minDepth = st.depth
				}
			}
			clean.WriteByte(ch)
			i++
		}

		infos[idx] = braceLineInfo{
			clean:       strings.TrimSpace(clean.String()),
			depthBefore: before,
			depthAfter:  st.depth,
			hasOpen:     hasOpen,
			firstOpenAt: firstOpenDepth,
			minAfter:    minDepth,
		}
	}
	return infos
}

var (
	reBracePrimaryDecl = regexp.MustCompile(`^(?:(?:@[A-Za-z_][A-Za-z0-9_]*(?:\([^)]*\))?\s+)|(?:export|default|declare|public|private|protected|internal|fileprivate|open|static|final|abstract|override|virtual|inline|extern|async|const|unsafe|mutating|nonmutating|convenience|required|lazy|pub(?:\([^)]*\))?)\s+)*(class|struct|interface|enum|protocol|extension|trait|impl|mod|namespace|object|actor|type|typealias|function|fn|func|fun|init|deinit|subscript|macro_rules!)\b`)
	reTSArrowDecl      = regexp.MustCompile(`^(?:export\s+)?(?:const|let|var)\s+([A-Za-z_$][A-Za-z0-9_$]*)\s*(?::[^=]+)?=\s*(?:async\s*)?(?:\([^)]*\)|[A-Za-z_$][A-Za-z0-9_$]*)\s*(?::[^=]+)?=>`)
	reMethodOrCFunc    = regexp.MustCompile(`^(?:(?:@[A-Za-z_][A-Za-z0-9_]*(?:\([^)]*\))?\s+)|(?:public|private|protected|static|final|synchronized|abstract|override|virtual|inline|extern|constexpr|async|get|set)\s+)*(?:[A-Za-z_~][A-Za-z0-9_<>,:\[\]*&\s.?]*\s+)?([A-Za-z_~][A-Za-z0-9_]*)\s*\([^;]*\)\s*(?:const\s*)?(?:noexcept\s*)?(?:throws\b[^{;]*)?(?:->\s*[^{;]+)?(?:\s*:\s*[^{;]+)?\s*[{;]?$`)
)

var nonSymbolControlKeywords = map[string]bool{
	"if": true, "else": true, "for": true, "while": true, "switch": true,
	"case": true, "catch": true, "return": true, "throw": true, "try": true,
	"do": true, "guard": true, "defer": true, "repeat": true, "match": true,
	"loop": true, "synchronized": true, "sizeof": true, "typeof": true,
	"delete": true, "new": true, "super": true, "this": true, "self": true,
}

func isStandaloneAttributeLine(clean string) bool {
	if strings.HasPrefix(clean, "#[") && strings.HasSuffix(clean, "]") {
		return true
	}
	if strings.HasPrefix(clean, "@") && !strings.Contains(clean, "{") && !strings.HasSuffix(clean, ";") {
		rest := strings.TrimSpace(clean[1:])
		// Standalone annotation like @MainActor, @Observable, @Override, @Component(...)
		return rest != "" && !strings.Contains(rest, " class ") && !strings.Contains(rest, " struct ") && !strings.Contains(rest, " func ")
	}
	return false
}

func outlineBraceLanguage(lang string, lines []string) []string {
	infos := scanBraceLines(lines)
	total := len(lines)
	var out []string
	attrStart := -1
	attrPrefix := ""
	attrDepth := -1

	for i := 0; i < total; i++ {
		info := infos[i]
		if info.clean == "" {
			attrStart = -1
			attrPrefix = ""
			continue
		}
		if info.depthBefore > 2 || strings.HasPrefix(info.clean, "}") {
			attrStart = -1
			attrPrefix = ""
			continue
		}
		if isStandaloneAttributeLine(info.clean) {
			if attrStart < 0 || attrDepth != info.depthBefore {
				attrStart = i
				attrPrefix = info.clean
				attrDepth = info.depthBefore
			} else if len(attrPrefix) < 48 {
				attrPrefix += " " + info.clean
			}
			continue
		}

		matched := false
		if reBracePrimaryDecl.MatchString(info.clean) {
			matched = true
		} else if lang == "ts" && info.depthBefore <= 1 && reTSArrowDecl.MatchString(info.clean) {
			matched = true
		} else if (info.depthBefore == 1 && (lang == "ts" || lang == "java" || lang == "kotlin" || lang == "c")) || (info.depthBefore == 0 && lang == "c") {
			joined := info.clean
			hasBlockBrace := info.hasOpen
			for look := 1; !hasBlockBrace && !strings.HasSuffix(joined, ";") && look <= 2 && i+look < total; look++ {
				if infos[i+look].clean == "" {
					break
				}
				joined += " " + infos[i+look].clean
				if infos[i+look].hasOpen {
					hasBlockBrace = true
				}
			}
			if m := reMethodOrCFunc.FindStringSubmatch(joined); m != nil {
				fnName := m[1]
				firstTok := leadingIdentifier(joined)
				if !nonSymbolControlKeywords[fnName] && !nonSymbolControlKeywords[firstTok] && !strings.Contains(joined, "=") {
					if hasBlockBrace || (lang == "ts" && info.depthBefore == 1) || (lang == "c" && strings.HasSuffix(joined, ";")) {
						matched = true
					}
				}
			}
		}

		if !matched {
			attrStart = -1
			attrPrefix = ""
			continue
		}

		declStartLine := i + 1
		baseDepth := info.depthBefore
		var sigParts []string
		if attrStart >= 0 && attrDepth == info.depthBefore && attrPrefix != "" {
			declStartLine = attrStart + 1
			sigParts = append(sigParts, attrPrefix)
		}
		attrStart = -1
		attrPrefix = ""
		sigParts = append(sigParts, info.clean)
		openLine := -1
		if info.hasOpen {
			openLine = i
			baseDepth = info.firstOpenAt
		}
		headerEnd := i
		for openLine == -1 && !strings.HasSuffix(strings.TrimSpace(sigParts[len(sigParts)-1]), ";") && headerEnd+1 < total && headerEnd-i < 3 {
			next := infos[headerEnd+1]
			if next.clean == "" {
				break
			}
			headerEnd++
			sigParts = append(sigParts, next.clean)
			if next.hasOpen {
				openLine = headerEnd
				baseDepth = next.firstOpenAt
				break
			}
		}

		rawSig := collapseWhitespace(strings.Join(sigParts, " "))
		if braceIdx := strings.IndexByte(rawSig, '{'); braceIdx >= 0 {
			rawSig = strings.TrimSpace(rawSig[:braceIdx])
		}
		rawSig = strings.TrimSuffix(rawSig, ";")
		rawSig = strings.TrimSpace(rawSig)
		if rawSig == "" {
			continue
		}

		endLine := headerEnd + 1
		if openLine >= 0 {
			if infos[openLine].depthAfter <= baseDepth {
				endLine = openLine + 1
			} else {
				endLine = total
				for k := openLine + 1; k < total; k++ {
					if infos[k].minAfter <= baseDepth || infos[k].depthAfter <= baseDepth {
						endLine = k + 1
						break
					}
				}
			}
		}

		indentLvl := baseDepth
		if indentLvl < 0 {
			indentLvl = 0
		}
		if indentLvl > 3 {
			indentLvl = 3
		}
		prefix := strings.Repeat("  ", indentLvl)
		out = append(out, fmt.Sprintf("[L%d-L%d] %s%s", declStartLine, endLine, prefix, truncateClean(rawSig, 136)))
	}
	return out
}

func leadingIdentifier(s string) string {
	s = strings.TrimSpace(s)
	end := 0
	for end < len(s) && ((s[end] >= 'a' && s[end] <= 'z') || (s[end] >= 'A' && s[end] <= 'Z') || s[end] == '_') {
		end++
	}
	return s[:end]
}
