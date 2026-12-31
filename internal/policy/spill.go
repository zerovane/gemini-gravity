package policy

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultMaxSpillFiles = 32
	defaultMaxSpillBytes = 32 * 1024 * 1024 // 32 MiB bounded ring
)

var reSafeToolSlug = regexp.MustCompile(`[^a-zA-Z0-9_-]+`)

// SpillManager persists full sanitized text outputs when responses exceed MaxPayloadBytes,
// maintaining a size- and count-bounded 0600 ring buffer readable via read_file / grep_files.
type SpillManager struct {
	dir      string
	maxFiles int
	maxBytes int64
	seq      atomic.Uint64
	pruneMu  sync.Mutex
}

func NewSpillManager(dir string, maxFiles int, maxBytes int64) *SpillManager {
	if maxFiles <= 0 {
		maxFiles = defaultMaxSpillFiles
	}
	if maxBytes <= 0 {
		maxBytes = defaultMaxSpillBytes
	}
	return &SpillManager{
		dir:      strings.TrimSpace(dir),
		maxFiles: maxFiles,
		maxBytes: maxBytes,
	}
}

// TruncateAndSpill returns text unchanged when within maxBytes. When text exceeds maxBytes,
// it writes the secret-redacted full text to an owner-only 0600 spill file (unless writing fails,
// in which case it degrades cleanly to TruncatePayload) and embeds the spill file path & line count.
func (m *SpillManager) TruncateAndSpill(toolName, text string, maxBytes int) (trimmed string, truncated bool, spillPath string, totalLines int) {
	if maxBytes <= 0 || len(text) <= maxBytes {
		return text, false, "", 0
	}
	if m == nil || m.dir == "" {
		out, tr := TruncatePayload(text, maxBytes)
		return out, tr, "", 0
	}

	sanitizedFull := SanitizeText(text)
	totalLines = strings.Count(sanitizedFull, "\n") + 1
	if err := os.MkdirAll(m.dir, 0o700); err != nil {
		out, tr := TruncatePayload(text, maxBytes)
		return out, tr, "", 0
	}

	slug := reSafeToolSlug.ReplaceAllString(strings.ToLower(strings.TrimSpace(toolName)), "_")
	if slug == "" {
		slug = "tool"
	}
	if len(slug) > 24 {
		slug = slug[:24]
	}
	id := m.seq.Add(1)
	fname := fmt.Sprintf("spill_%d_%d_%s.txt", time.Now().UTC().UnixMilli(), id, slug)
	fullPath := filepath.Join(m.dir, fname)
	tmpPath := fullPath + ".tmp"
	if err := os.WriteFile(tmpPath, []byte(sanitizedFull), 0o600); err != nil {
		_ = os.Remove(tmpPath)
		out, tr := TruncatePayload(text, maxBytes)
		return out, tr, "", 0
	}
	if err := os.Rename(tmpPath, fullPath); err != nil {
		_ = os.Remove(tmpPath)
		out, tr := TruncatePayload(text, maxBytes)
		return out, tr, "", 0
	}
	m.pruneLocked()

	omittedApprox := len(text) - maxBytes
	if omittedApprox < 0 {
		omittedApprox = 0
	}
	noticeFmt := "\n... [truncated %d bytes; full %d lines (%d bytes) saved to %s — call read_file (start_line/end_line) or grep_files on this path to inspect middle lines] ...\n"
	probeNotice := fmt.Sprintf(noticeFmt, omittedApprox, totalLines, len(sanitizedFull), fullPath)
	reserve := len(probeNotice) + 32

	headBudget := ((maxBytes - reserve) * 65) / 100
	tailBudget := (maxBytes - reserve) - headBudget
	if tailBudget < 256 {
		tailBudget = 256
		headBudget = (maxBytes - reserve) - tailBudget
	}
	if headBudget < 256 {
		return trimUTF8Right(text, maxBytes), true, fullPath, totalLines
	}
	head := trimUTF8Right(text, headBudget)
	tail := trimUTF8Left(text, tailBudget)
	omitted := len(text) - len(head) - len(tail)
	if omitted < 0 {
		omitted = 0
	}
	finalNotice := fmt.Sprintf(noticeFmt, omitted, totalLines, len(sanitizedFull), fullPath)
	return head + finalNotice + tail, true, fullPath, totalLines
}

func (m *SpillManager) pruneLocked() {
	m.pruneMu.Lock()
	defer m.pruneMu.Unlock()

	entries, err := os.ReadDir(m.dir)
	if err != nil {
		return
	}
	type fileRec struct {
		name    string
		modTime time.Time
		size    int64
	}
	var files []fileRec
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), "spill_") || !strings.HasSuffix(e.Name(), ".txt") {
			continue
		}
		info, iErr := e.Info()
		if iErr != nil {
			continue
		}
		files = append(files, fileRec{name: e.Name(), modTime: info.ModTime(), size: info.Size()})
	}
	sort.Slice(files, func(i, j int) bool {
		if !files[i].modTime.Equal(files[j].modTime) {
			return files[i].modTime.After(files[j].modTime)
		}
		return files[i].name > files[j].name
	})

	var cumulative int64
	for idx, f := range files {
		cumulative += f.size
		if idx >= m.maxFiles || cumulative > m.maxBytes {
			_ = os.Remove(filepath.Join(m.dir, f.name))
		}
	}
}
