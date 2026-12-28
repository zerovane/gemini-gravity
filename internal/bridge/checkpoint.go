package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gemini-gravity/internal/protocol"
)

type internalUICtxKey struct{}

// WithInternalUIContext marks internal Web Console polling calls so they neither
// increment Gemini's per-turn step counter nor pollute audit.jsonl.
func WithInternalUIContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, internalUICtxKey{}, true)
}

// IsInternalUIContext reports whether ctx originated from internal UI dashboard polling.
func IsInternalUIContext(ctx context.Context) bool {
	v, _ := ctx.Value(internalUICtxKey{}).(bool)
	return v
}

const checkpointMaxAge = 12 * time.Hour

// StepTracker tracks single-turn tool step watermarks and persists compaction-proof task checkpoints.
type StepTracker struct {
	mu             sync.Mutex
	checkpointFile string

	turnNumber       int
	turnSteps        int
	totalStepsSaved  int64
	lastCallEnd      time.Time
	pendingTurnReset bool

	active       *protocol.TaskCheckpoint
	savedTurn    int
	injectedTurn int
	recentFiles  []string
	lastSnapID   string
}

func NewStepTracker(checkpointFile string) *StepTracker {
	t := &StepTracker{
		checkpointFile: checkpointFile,
		turnNumber:     1,
	}
	t.loadFromDiskLocked()
	return t
}

func (t *StepTracker) loadFromDiskLocked() {
	if t.checkpointFile == "" {
		return
	}
	data, err := os.ReadFile(t.checkpointFile)
	if err != nil {
		return
	}
	var cp protocol.TaskCheckpoint
	if err := json.Unmarshal(data, &cp); err != nil || strings.TrimSpace(cp.Note) == "" {
		return
	}
	if ts, err := time.Parse(time.RFC3339, cp.UpdatedAt); err == nil {
		if time.Since(ts) > checkpointMaxAge {
			_ = os.Remove(t.checkpointFile)
			return
		}
	}
	t.active = &cp
	t.recentFiles = append([]string(nil), cp.RecentFiles...)
	t.lastSnapID = cp.LastSnapID
	// Allow injection on turn 1 after a fresh daemon restart.
	t.savedTurn = 0
}

// SetNowForTest allows deterministic gap testing without sleeping.
func (t *StepTracker) ForceIdleGap() {
	t.mu.Lock()
	t.lastCallEnd = time.Now().Add(-10 * time.Minute)
	t.mu.Unlock()
}

func (t *StepTracker) BeginStep(turnGapSec int) (int, int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.lastCallEnd.IsZero() {
		gap := time.Duration(turnGapSec) * time.Second
		if gap <= 0 {
			gap = 45 * time.Second
		}
		if t.pendingTurnReset || time.Since(t.lastCallEnd) >= gap {
			t.turnNumber++
			t.turnSteps = 0
			t.pendingTurnReset = false
		}
	}
	t.turnSteps++
	return t.turnNumber, t.turnSteps
}

func (t *StepTracker) FinishStep(turnNum, stepNum, warnThreshold, stepsSaved int) (string, string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.lastCallEnd = time.Now()
	if stepsSaved > 0 {
		t.totalStepsSaved += int64(stepsSaved)
	}

	var prependCP string
	if t.active != nil && t.injectedTurn != turnNum && t.savedTurn != turnNum {
		expired := false
		if ts, err := time.Parse(time.RFC3339, t.active.UpdatedAt); err == nil && time.Since(ts) > checkpointMaxAge {
			expired = true
			t.active = nil
			if t.checkpointFile != "" {
				_ = os.Remove(t.checkpointFile)
			}
		}
		if !expired {
			t.injectedTurn = turnNum
			var sb strings.Builder
			sb.WriteString(fmt.Sprintf("[gravity: active_checkpoint | updated=%s", t.active.UpdatedAt))
			if t.active.LastSnapID != "" {
				sb.WriteString(fmt.Sprintf(" | last_snapshot=%s", t.active.LastSnapID))
			}
			sb.WriteString("]\n")
			sb.WriteString(t.active.Note)
			if len(t.active.RecentFiles) > 0 {
				sb.WriteString("\nrecent_files: " + strings.Join(t.active.RecentFiles, ", "))
			}
			sb.WriteString("\n========================================\n\n")
			prependCP = sb.String()
		}
	}

	var appendWarn string
	warned := false
	if warnThreshold > 0 && stepNum >= warnThreshold && !t.pendingTurnReset {
		warned = true
		appendWarn = fmt.Sprintf(
			"\n\n[gravity: step_watermark turn_step=%d/%d — approaching Gemini single-turn tool limit (~25-30). Finish current atomic edit, persist progress via writer_patch or writer_revert checkpoint_note=\"...\", and ask user to tap Continue to reset turn budget.]",
			stepNum, warnThreshold,
		)
	}
	return prependCP, appendWarn, warned
}

func (t *StepTracker) RecordPatch(files []string, snapID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if snapID != "" {
		t.lastSnapID = snapID
	}
	for _, f := range files {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		base := f
		if idx := strings.Index(f, " ("); idx > 0 {
			base = f[:idx]
		}
		next := make([]string, 0, len(t.recentFiles)+1)
		for _, existing := range t.recentFiles {
			if existing != f && !strings.HasPrefix(existing, base+" (") {
				next = append(next, existing)
			}
		}
		next = append(next, f)
		if len(next) > 8 {
			next = next[len(next)-8:]
		}
		t.recentFiles = next
	}
}

func (t *StepTracker) SaveCheckpoint(note string) (*protocol.TaskCheckpoint, error) {
	note = strings.TrimSpace(note)
	if note == "" {
		return nil, fmt.Errorf("checkpoint_note cannot be empty")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	cp := &protocol.TaskCheckpoint{
		Note:        note,
		UpdatedAt:   time.Now().UTC().Format(time.RFC3339),
		TurnNumber:  t.turnNumber,
		RecentFiles: append([]string(nil), t.recentFiles...),
		LastSnapID:  t.lastSnapID,
	}
	if t.checkpointFile != "" {
		if err := os.MkdirAll(filepath.Dir(t.checkpointFile), 0o700); err != nil {
			return nil, err
		}
		b, err := json.MarshalIndent(cp, "", "  ")
		if err != nil {
			return nil, err
		}
		tmp := t.checkpointFile + ".tmp"
		if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
			return nil, err
		}
		if err := os.Rename(tmp, t.checkpointFile); err != nil {
			return nil, err
		}
	}
	t.active = cp
	t.savedTurn = t.turnNumber
	t.pendingTurnReset = true
	copyCP := *cp
	copyCP.RecentFiles = append([]string(nil), cp.RecentFiles...)
	return &copyCP, nil
}

func (t *StepTracker) GetCheckpoint() *protocol.TaskCheckpoint {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.active == nil {
		return nil
	}
	if ts, err := time.Parse(time.RFC3339, t.active.UpdatedAt); err == nil && time.Since(ts) > checkpointMaxAge {
		t.active = nil
		if t.checkpointFile != "" {
			_ = os.Remove(t.checkpointFile)
		}
		return nil
	}
	copyCP := *t.active
	copyCP.RecentFiles = append([]string(nil), t.active.RecentFiles...)
	return &copyCP
}

func (t *StepTracker) ClearCheckpoint() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.active = nil
	t.recentFiles = nil
	t.pendingTurnReset = false
	if t.checkpointFile != "" {
		if err := os.Remove(t.checkpointFile); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func (t *StepTracker) ResetTurn() {
	t.mu.Lock()
	t.turnNumber++
	t.turnSteps = 0
	t.pendingTurnReset = false
	t.mu.Unlock()
}

func (t *StepTracker) SnapshotStats(warnThreshold int) map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := map[string]any{
		"turn_number":         t.turnNumber,
		"turn_step":           t.turnSteps,
		"step_warn_threshold": warnThreshold,
		"total_steps_saved":   t.totalStepsSaved,
		"pending_turn_reset":  t.pendingTurnReset,
	}
	if t.active != nil {
		copyCP := *t.active
		copyCP.RecentFiles = append([]string(nil), t.active.RecentFiles...)
		out["active_checkpoint"] = &copyCP
	}
	return out
}
