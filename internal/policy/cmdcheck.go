package policy

import "strings"

var shellPrefixWrappers = map[string]bool{
	"command": true,
	"builtin": true,
	"nohup":   true,
	"time":    true,
	"env":     true,
	"exec":    true,
}

func extractShellCheckTargets(cmd string) []string {
	seen := make(map[string]bool, 8)
	var targets []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			return
		}
		seen[s] = true
		targets = append(targets, s)
		if stripped := stripShellWrapperPrefixes(s); stripped != "" && !seen[stripped] {
			seen[stripped] = true
			targets = append(targets, stripped)
		}
	}
	add(cmd)
	var walk func(input string, depth int)
	walk = func(input string, depth int) {
		if depth > 6 || strings.TrimSpace(input) == "" {
			return
		}
		segs, subs := splitShellTopSegments(input)
		for _, sg := range segs {
			add(sg)
		}
		for _, sb := range subs {
			add(sb)
			walk(sb, depth+1)
		}
	}
	walk(cmd, 0)
	return targets
}

func stripShellWrapperPrefixes(seg string) string {
	cur := strings.TrimSpace(seg)
	for i := 0; i < 6 && cur != ""; i++ {
		fields := strings.Fields(cur)
		if len(fields) <= 1 {
			break
		}
		head := fields[0]
		if eq := strings.IndexByte(head, '='); eq > 0 && isValidShellIdent(head[:eq]) {
			idx := strings.Index(cur, head)
			cur = strings.TrimSpace(cur[idx+len(head):])
			continue
		}
		if shellPrefixWrappers[strings.ToLower(head)] {
			idx := strings.Index(cur, head)
			cur = strings.TrimSpace(cur[idx+len(head):])
			continue
		}
		break
	}
	return cur
}

func isValidShellIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || (i > 0 && c >= '0' && c <= '9')) {
			return false
		}
	}
	return true
}

func splitShellTopSegments(s string) (segments []string, subshells []string) {
	var cur strings.Builder
	inSingle := false
	inDouble := false
	flush := func() {
		t := strings.TrimSpace(cur.String())
		cur.Reset()
		if t != "" {
			segments = append(segments, t)
		}
	}

	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inSingle {
			cur.WriteByte(ch)
			if ch == '\'' {
				inSingle = false
			}
			continue
		}
		if ch == '\\' && i+1 < len(s) {
			cur.WriteByte(ch)
			cur.WriteByte(s[i+1])
			i++
			continue
		}
		if ch == '\'' && !inDouble {
			inSingle = true
			cur.WriteByte(ch)
			continue
		}
		if ch == '"' {
			inDouble = !inDouble
			cur.WriteByte(ch)
			continue
		}
		if ch == '$' && i+1 < len(s) && s[i+1] == '(' {
			inner, endIdx := extractBalancedParens(s, i+1)
			if endIdx > i+1 {
				subshells = append(subshells, inner)
				cur.WriteString(s[i : endIdx+1])
				i = endIdx
				continue
			}
		}
		if ch == '`' {
			inner, endIdx := extractBacktickBody(s, i)
			if endIdx > i {
				subshells = append(subshells, inner)
				cur.WriteString(s[i : endIdx+1])
				i = endIdx
				continue
			}
		}
		if inDouble {
			cur.WriteByte(ch)
			continue
		}
		if ch == '(' && strings.TrimSpace(cur.String()) == "" {
			inner, endIdx := extractBalancedParens(s, i)
			if endIdx > i {
				subshells = append(subshells, inner)
				cur.WriteString(s[i : endIdx+1])
				i = endIdx
				continue
			}
		}
		if ch == ';' || ch == '\n' {
			flush()
			continue
		}
		if ch == '|' {
			flush()
			if i+1 < len(s) && s[i+1] == '|' {
				i++
			}
			continue
		}
		if ch == '&' {
			if i > 0 && (s[i-1] == '>' || s[i-1] == '<') {
				cur.WriteByte(ch)
				continue
			}
			if i+1 < len(s) && s[i+1] == '>' {
				cur.WriteByte(ch)
				continue
			}
			flush()
			if i+1 < len(s) && s[i+1] == '&' {
				i++
			}
			continue
		}
		cur.WriteByte(ch)
	}
	flush()
	return segments, subshells
}

func extractBalancedParens(s string, openIdx int) (string, int) {
	depth := 0
	inS := false
	inD := false
	for i := openIdx; i < len(s); i++ {
		ch := s[i]
		if inS {
			if ch == '\'' {
				inS = false
			}
			continue
		}
		if ch == '\\' && i+1 < len(s) {
			i++
			continue
		}
		if ch == '\'' && !inD {
			inS = true
			continue
		}
		if ch == '"' {
			inD = !inD
			continue
		}
		if inD {
			continue
		}
		if ch == '(' {
			depth++
		} else if ch == ')' {
			depth--
			if depth == 0 {
				return s[openIdx+1 : i], i
			}
		}
	}
	return "", -1
}

func extractBacktickBody(s string, openIdx int) (string, int) {
	for i := openIdx + 1; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			continue
		}
		if s[i] == '`' {
			return s[openIdx+1 : i], i
		}
	}
	return "", -1
}
