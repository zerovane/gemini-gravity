package bridge

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sync"
)

var legacyToolAliases = map[string]string{
	"fs_tree":       "list_dir",
	"fs_search":     "grep_files",
	"fs_read":       "read_file",
	"writer_patch":  "apply_patch",
	"writer_revert": "undo_patch",
	"term_run":      "exec_command",
}

func canonicalToolName(name string) string {
	if mapped, ok := legacyToolAliases[name]; ok {
		return mapped
	}
	return name
}

// doomLoopGuard halts repetitive identical failing tool calls (3x same tool + identical args)
// so a stuck model pivots instead of burning the entire turn step budget.
type doomLoopGuard struct {
	mu       sync.Mutex
	lastTurn int
	lastSig  string
	lastErr  string
	streak   int
}

func computeCallSignature(canonicalTool string, args map[string]any) string {
	b, _ := json.Marshal(args)
	sum := sha256.Sum256(b)
	return canonicalTool + ":" + hex.EncodeToString(sum[:8])
}

func (g *doomLoopGuard) Reset() {
	g.mu.Lock()
	g.lastSig = ""
	g.lastErr = ""
	g.streak = 0
	g.mu.Unlock()
}

func (g *doomLoopGuard) CheckBeforeCall(turnNum int, canonicalTool string, args map[string]any) (blockedMsg string, blocked bool) {
	sig := computeCallSignature(canonicalTool, args)
	g.mu.Lock()
	defer g.mu.Unlock()
	if turnNum != g.lastTurn {
		g.lastTurn = turnNum
		g.lastSig = ""
		g.lastErr = ""
		g.streak = 0
		return "", false
	}
	if sig == g.lastSig && g.streak >= 2 {
		msg := fmt.Sprintf("[gravity doom_loop_guard: halted 3rd consecutive identical failing call to %q — repeating the exact same arguments will fail again (%s). Re-read target context with read_file or change arguments/strategy.]",
			canonicalTool, g.lastErr)
		return msg, true
	}
	return "", false
}

func (g *doomLoopGuard) RecordOutcome(turnNum int, canonicalTool string, args map[string]any, isErr bool, errMsg string) {
	sig := computeCallSignature(canonicalTool, args)
	g.mu.Lock()
	defer g.mu.Unlock()
	g.lastTurn = turnNum
	if !isErr {
		g.lastSig = ""
		g.lastErr = ""
		g.streak = 0
		return
	}
	shortErr := errMsg
	if len(shortErr) > 140 {
		shortErr = shortErr[:137] + "..."
	}
	if sig == g.lastSig {
		g.streak++
		g.lastErr = shortErr
		return
	}
	g.lastSig = sig
	g.lastErr = shortErr
	g.streak = 1
}
