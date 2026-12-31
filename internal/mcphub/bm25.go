package mcphub

import (
	"math"
	"sort"
	"strings"
	"unicode"
)

var bm25Stopwords = map[string]bool{
	"a": true, "an": true, "and": true, "are": true, "as": true, "at": true,
	"be": true, "by": true, "for": true, "from": true, "in": true, "into": true,
	"is": true, "it": true, "of": true, "on": true, "or": true, "that": true,
	"the": true, "this": true, "to": true, "use": true, "using": true, "via": true, "with": true,
}

// ScoredServerTool pairs a downstream tool with its server and BM25 relevance score.
type ScoredServerTool struct {
	Server       string
	Tool         DownstreamTool
	Score        float64
	MatchedTerms int
}

// tokenizeIdentifierAndText splits camelCase, PascalCase, snake_case, kebab-case, and prose into
// normalized lowercase tokens (e.g. "createPRComment" -> ["create", "pr", "comment"]).
func tokenizeIdentifierAndText(s string) []string {
	if s == "" {
		return nil
	}
	runes := []rune(s)
	var tokens []string
	var cur []rune
	flush := func() {
		if len(cur) == 0 {
			return
		}
		tok := strings.ToLower(string(cur))
		cur = cur[:0]
		if len(tok) >= 2 || (len(tok) == 1 && tok[0] >= '0' && tok[0] <= '9') {
			tokens = append(tokens, tok)
		}
	}

	for i, r := range runes {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			continue
		}
		if i > 0 && unicode.IsUpper(r) && len(cur) > 0 {
			prev := runes[i-1]
			nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
			if unicode.IsLower(prev) || unicode.IsDigit(prev) || (unicode.IsUpper(prev) && nextLower) {
				flush()
			}
		}
		cur = append(cur, r)
	}
	flush()
	return tokens
}

func tokenizeQueryBM25(q string) []string {
	raw := tokenizeIdentifierAndText(q)
	if len(raw) <= 1 {
		return raw
	}
	var filtered []string
	seen := make(map[string]bool, len(raw))
	for _, tok := range raw {
		if bm25Stopwords[tok] {
			continue
		}
		if !seen[tok] {
			seen[tok] = true
			filtered = append(filtered, tok)
		}
	}
	if len(filtered) > 0 {
		return filtered
	}
	seen = make(map[string]bool, len(raw))
	for _, tok := range raw {
		if !seen[tok] {
			seen[tok] = true
			filtered = append(filtered, tok)
		}
	}
	return filtered
}

func extractSchemaTokens(schema map[string]any) []string {
	if len(schema) == 0 {
		return nil
	}
	props, ok := schema["properties"].(map[string]any)
	if !ok || len(props) == 0 {
		return nil
	}
	var out []string
	for propName, raw := range props {
		nameToks := tokenizeIdentifierAndText(propName)
		// Weight parameter names 2x so searching parameter concepts ranks high.
		out = append(out, nameToks...)
		out = append(out, nameToks...)
		if pm, ok := raw.(map[string]any); ok {
			if desc, ok := pm["description"].(string); ok && desc != "" {
				out = append(out, tokenizeIdentifierAndText(desc)...)
			}
		}
	}
	return out
}

// rankToolsBM25 ranks candidate downstream tools across all servers in <1ms with zero external models.
func rankToolsBM25(candidates []ScoredServerTool, query string, maxResults int) []ScoredServerTool {
	qTrim := strings.TrimSpace(query)
	if qTrim == "" || len(candidates) == 0 {
		return nil
	}
	qLower := strings.ToLower(qTrim)
	qTerms := tokenizeQueryBM25(qTrim)

	nDocs := len(candidates)
	type docEntry struct {
		tf       map[string]int
		nameToks []string
		docLen   int
		fullID   string
		fullHay  string
	}
	docs := make([]docEntry, nDocs)
	df := make(map[string]int, len(qTerms)*2)
	totalLen := 0

	for i, c := range candidates {
		tf := make(map[string]int, 24)
		srvToks := tokenizeIdentifierAndText(c.Server)
		nameToks := tokenizeIdentifierAndText(c.Tool.Name)
		descToks := tokenizeIdentifierAndText(c.Tool.Description)
		schemaToks := extractSchemaTokens(c.Tool.InputSchema)

		// Weight server & tool name 3x for strong identifier affinity.
		docLen := 0
		addWeighted := func(toks []string, w int) {
			for _, tk := range toks {
				tf[tk] += w
				docLen += w
			}
		}
		addWeighted(srvToks, 3)
		addWeighted(nameToks, 3)
		addWeighted(descToks, 1)
		addWeighted(schemaToks, 1)

		if docLen == 0 {
			docLen = 1
		}
		totalLen += docLen
		fullID := strings.ToLower(c.Server + "." + c.Tool.Name)
		docs[i] = docEntry{
			tf:       tf,
			nameToks: append(append([]string(nil), srvToks...), nameToks...),
			docLen:   docLen,
			fullID:   fullID,
			fullHay:  fullID + " " + strings.ToLower(c.Tool.Description),
		}

		for _, qt := range qTerms {
			if tf[qt] > 0 || hasPrefixMatch(tf, qt) {
				df[qt]++
			}
		}
	}

	avgDL := float64(totalLen) / float64(nDocs)
	if avgDL < 1 {
		avgDL = 1
	}
	const (
		k1 = 1.2
		b  = 0.75
	)

	var scored []ScoredServerTool
	maxMatchedTerms := 0

	for i, c := range candidates {
		d := docs[i]
		score := 0.0
		matchedTerms := 0

		for _, qt := range qTerms {
			freq := float64(d.tf[qt])
			if freq == 0 {
				// Prefix / stem tolerance (e.g. "issue" <-> "issues", "screen" <-> "screenshot")
				if prefFreq := bestPrefixFreq(d.tf, qt); prefFreq > 0 {
					freq = float64(prefFreq) * 0.65
				}
			}
			if freq <= 0 {
				continue
			}
			matchedTerms++
			docFreq := float64(df[qt])
			idf := math.Log(1.0 + (float64(nDocs)-docFreq+0.5)/(docFreq+0.5))
			denom := freq + k1*(1.0-b+b*(float64(d.docLen)/avgDL))
			score += idf * ((freq * (k1 + 1.0)) / denom)
		}

		// Preserve deterministic exact/contiguous substring bonus (also covers CJK / punctuation queries).
		if strings.EqualFold(c.Tool.Name, qTrim) || d.fullID == qLower {
			score += 8.0
			if matchedTerms == 0 {
				matchedTerms = len(qTerms) + 1
			}
		} else if strings.Contains(d.fullID, qLower) {
			score += 4.0
			if matchedTerms == 0 {
				matchedTerms = 1
			}
		} else if strings.Contains(d.fullHay, qLower) {
			score += 2.0
			if matchedTerms == 0 {
				matchedTerms = 1
			}
		}

		if score <= 0 {
			continue
		}
		if matchedTerms > maxMatchedTerms {
			maxMatchedTerms = matchedTerms
		}
		scored = append(scored, ScoredServerTool{
			Server:       c.Server,
			Tool:         c.Tool,
			Score:        score,
			MatchedTerms: matchedTerms,
		})
	}

	if len(scored) == 0 {
		return nil
	}

	// If query had >=2 meaningful terms and at least one tool matched >=2 terms, drop noisy 1-term tail hits.
	if len(qTerms) >= 2 && maxMatchedTerms >= 2 {
		minTerms := 2
		if len(qTerms) >= 4 && maxMatchedTerms >= 3 {
			minTerms = 2
		}
		filtered := scored[:0]
		for _, item := range scored {
			if item.MatchedTerms >= minTerms {
				filtered = append(filtered, item)
			}
		}
		scored = filtered
	}

	sort.Slice(scored, func(i, j int) bool {
		if scored[i].MatchedTerms != scored[j].MatchedTerms {
			return scored[i].MatchedTerms > scored[j].MatchedTerms
		}
		if math.Abs(scored[i].Score-scored[j].Score) > 1e-6 {
			return scored[i].Score > scored[j].Score
		}
		if scored[i].Server != scored[j].Server {
			return scored[i].Server < scored[j].Server
		}
		return scored[i].Tool.Name < scored[j].Tool.Name
	})

	if maxResults > 0 && len(scored) > maxResults {
		scored = scored[:maxResults]
	}
	return scored
}

func hasPrefixMatch(tf map[string]int, qt string) bool {
	return bestPrefixFreq(tf, qt) > 0
}

func bestPrefixFreq(tf map[string]int, qt string) int {
	if len(qt) < 3 {
		return 0
	}
	best := 0
	for k, v := range tf {
		if len(k) < 3 {
			continue
		}
		if strings.HasPrefix(k, qt) || strings.HasPrefix(qt, k) {
			if v > best {
				best = v
			}
		}
	}
	return best
}
