---
name: gemini-gravity
description: Use gemini-gravity Codex-aligned local MCP tools for macOS workspace exploration, fuzzy/freeform apply_patch with Change Time Machine undo, Seatbelt-sandboxed PTY execution, multimodal image inspection, and downstream local MCP routing.
---

# Gemini Gravity Local Engineering & Workspace Workflow

When working on local codebases, notes, spreadsheets, or terminal tasks through `gemini-gravity`, follow this disciplined workflow:

## 1. High-Density Exploration, Batch Reads & Multimodal Vision
- **Keep ALL Local Workspace Tasks in Main Session (NEVER Delegate Local Paths to Subagents)**: Background subagents run in an isolated cloud environment with **zero** access to macOS `~` folders or `gemini-gravity` (and server-side subagent wakeup turns do not attach local desktop MCP handles). Never spawn background subagents to inspect, audit (e.g. multi-item `AGENTS.md` checks), or test local files — execute all local multi-file checks directly in the main conversation via `grep_files`, `read_file(paths_json)`, and `exec_command` (reserve subagents strictly for pure external web/cloud research).
- Start with `list_dir` (which also flags workspace `AGENTS.md` / `CLAUDE.md` rules) or `grep_files` (`context_lines: 3`, smart-case & hidden configs enabled). `grep_files` outputs an inline `[file_hashes]` block — pass that `file_hash` straight to `apply_patch` when context suffices.
- **Fast Zero-Index Symbol Outlines & 20-File Batch Reads**: Pass `outline: true` to `read_file` on large `.go`, `.py`, `.ts`, `.js`, `.swift`, `.rs`, `.java`, `.c`/`.cpp`, or `.md` files to inspect `[Lstart-Lend]` symbol skeletons + `file_hash` before slicing target lines, and pass `paths_json` (`'["a.go", {"path":"b.go","outline":true}]'`) to batch-read up to 20 files in 1 step.
- **Local Visual Inspection**: Call `view_image(path)` (or `read_file` on `.png`/`.jpg`/`.gif`/`.webp`) to inspect local UI screenshots, charts, or design mocks directly.
- Use `git_status_diff` (`stat_only: true` or `target: "path"`) to inspect Git working-tree state.

## 2. Plan Before Non-Trivial Edits
- For multi-file refactors or architecture changes, present a concise outcome-focused plan and confirm before calling `apply_patch`.

## 3. Codex-Grade Atomic Patching (`apply_patch`) + Time Machine (`undo_patch`)
- **Two flexible patch styles** (both automatically backed up in Change Time Machine before touching disk):
  1. **Codex Freeform Patch (`patch`)**: Pass `*** Begin Patch` ... `*** End Patch` (`*** Add File:`, `*** Update File:`, `*** Move to:`, `*** Delete File:`) with `@@` context hunks and `workdir`.
  2. **Hash-Verified Structured Patch**: Pass `file_path` (or `path`), `file_hash`, and `old_text`/`new_text` (or `edits_json` / `files_json` up to 20 files). Includes indentation-adaptive fuzzy matching so minor whitespace/tab differences resolve cleanly when unique.
- **Preflight, Patch + Test & Auto-Rollback**: Pass `dry_run: true` to validate patches without touching disk, or pass `verify_cmd` and `rollback_on_fail: true` on `apply_patch` to verify builds/tests inline and auto-revert on failure (misses automatically include the nearest 6-line file context window). Use `undo_patch` anytime to list or restore snapshots.
- **Oversized Output Spills**: When a large `exec_command` or `hub_call` output exceeds `16 KB`, the full redacted text is saved to `~/.gemini-gravity/run/spills/spill_*.txt` — pass that path directly to `read_file` (`start_line`/`end_line`) or `grep_files` to inspect middle lines.

## 4. Seatbelt-Protected PTY (`exec_command` & `write_stdin`)
- Run commands via `exec_command` (`cmd`, `workdir`, `yield_time_ms` default `18000`, max `20000`). Filesystem writes inside shell commands are kernel-locked by macOS Seatbelt (`sandbox-exec`) to allowed workspace folders + `/tmp`.
- When promoted to async (`status: "running"`), call `write_stdin` with `session_id` and `cursor`: pass `chars: ""` (or omit `chars`) to poll output up to 20s, pass text in `chars` to send interactive input, or pass `signal: "STOP"` to terminate the entire process group.

## 5. 2-Step Downstream Local & Remote MCP Hub
- `hub_list(query: "<keywords>")` runs zero-model tokenized BM25 search across cached local `stdio` and remote HTTP/SSE tool names, descriptions, and parameters in `<1ms` and **automatically inlines `inputSchema`** whenever `<= 5` tools match — go straight to `hub_call` (use `hub_schema` only when `> 5` tools match).

## 6. Turn-Step Watermark, Doom-Loop Guard & Compaction Fallback
- If a tool call fails twice with identical arguments, change strategy instead of repeating (a 3rd identical failing call triggers `doom_loop_guard`).
- On `[gravity: step_watermark ...]`, finish the current atomic edit and save progress via `checkpoint_note` on `apply_patch` or `undo_patch`.
- If custom MCP tools drop after context compaction, invoke the same daemon via `client:run_command` (`RequiresNetworkAccess: false`, `WaitMsBeforeAsync: 10000`):
  - `/tmp/gemini-gravity-$(id -u)/ggrav call <tool_name> '{"key":"value"}'` (legacy aliases `fs_read`, `writer_patch`, `term_run`, etc. also remain supported).
