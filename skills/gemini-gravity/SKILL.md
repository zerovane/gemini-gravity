---
name: gemini-gravity
description: Use gemini-gravity local MCP tools for macOS local code exploration, safe atomic patching with snapshots, persistent PTY terminal execution, and downstream local MCP routing.
---

# Gemini Gravity Local Engineering Workflow

When working on local codebases or running local tasks through `gemini-gravity`, follow this disciplined workflow:

## 1. High-Density Exploration & Zero-Waste Reads (Fast Lane)
- Start with `fs_tree` or `fs_search` (`context_lines: 3`, smart-case & hidden configs enabled). `fs_search` outputs an inline `[file_hashes]` block — when the matched snippet gives sufficient context, pass that `file_hash` straight to `writer_patch` and skip a redundant `fs_read` step.
- **Batch multiple file reads into 1 step**: Whenever inspecting 2+ files (up to 20), pass `paths_json` (`'["a.go", {"path":"b.go","start_line":1,"end_line":120}]'`) to `fs_read`.
- Offload external web/documentation research that doesn't edit local files to Gemini's native built-in subagents (zero external API tokens, independent step pool), reserving main-turn steps for local code actions.
- Use `git_status_diff` (`stat_only: true` or `target: "path"`) to check working-tree state.

## 2. Plan Before Non-Trivial Edits
- For multi-file refactors or architecture changes, present a concise outcome-focused plan and confirm before calling `writer_patch`.

## 3. Atomic Patching + Inline Verification (`verify_cmd`) in 1 Step
- Always pass the latest 12-char `file_hash` (from `fs_search` or `fs_read`) to `writer_patch` with `old_text`/`new_text` or `edits_json`.
- **Batch multi-file edits**: Pass `files_json` to validate and commit up to 20 files all-or-nothing under one `snap_batch_...` snapshot.
- **Patch + Test + Auto-Rollback in 1 step**: Pass `verify_cmd` (e.g. `"go test ./internal/fs/..."`) and `rollback_on_fail: true` directly on `writer_patch` so build/test verification runs immediately without a separate `term_run` step (and auto-reverts cleanly if verification fails).

## 4. Persistent PTY & Anti-Compaction Output Dehydration
- Run builds or scripts via `term_run` (`sync_wait_sec` default `18s`, max `20s`; `PYTHONUNBUFFERED=1` & `PAGER=cat` auto-injected; passing boilerplate logs are smartly dehydrated unless `raw_output: true`).
- When promoted to async (`status: "running"`), poll via `term_wait` (`wait_seconds` default `20s`, max `21s`) with `session_id` and `cursor`. Stop background servers cleanly via `term_input(signal: "STOP")`.

## 5. 2-Step Downstream Local & Remote MCP Hub
- `hub_list(query: "<keyword>")` searches cached local `stdio` and remote HTTP/SSE tools in `<1ms` and **automatically inlines `inputSchema`** whenever `<= 5` tools match — go straight to `hub_call` without calling `hub_schema` (call `hub_schema` only when `> 5` tools matched). If `hub_call` fails validation, its error automatically includes the cached `inputSchema`.

## 6. Turn-Step Watermark & Compaction-Proof Checkpoints
- When `[gravity: step_watermark ...]` appears (default step 18), do not rush into Google's ~25–30 single-turn step wall: finish the current atomic edit, save progress via `checkpoint_note` on `writer_patch` or `writer_revert`, and present a 1-tap continuation prompt to the user. The daemon automatically resets the turn step counter and re-injects `[gravity: active_checkpoint]` on Step 1 of the next turn (surviving cloud context compaction). Pass `clear_checkpoint: true` to `writer_revert` once the multi-turn task finishes.

## 7. Compaction Fallback Bridge & 24/7 Resident Local Console
- If `custom_local_mcp__*` tools are dropped after context compaction, invoke the same daemon via `client:run_command` (`RequiresNetworkAccess: false`, `WaitMsBeforeAsync: 10000`):
  - `/tmp/gemini-gravity-$(id -u)/ggrav call <tool_name> '{"key":"value"}'` (or `--stdin << 'EOF'`; pass `"wait_seconds": 8` for `term_wait`).
- `ggrav ui` opens the resident 24/7 local visual console (`127.0.0.1:19820`, persistent `0600` session token, zero web MCP exposure) hosted directly inside the `launchd` daemon; `ggrav logs -f` streams live calls in Terminal.

## 8. Clean Handoff
- Summarize modified files, test/command results, and available `snapshot_id` values concisely without dumping full file contents.
