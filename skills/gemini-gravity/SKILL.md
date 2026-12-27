---
name: gemini-gravity
description: Use gemini-gravity local MCP tools for macOS local code exploration, safe atomic patching with snapshots, persistent PTY terminal execution, and downstream local MCP routing.
---

# Gemini Gravity Local Engineering Workflow

When working on local codebases or running local tasks through `gemini-gravity`, follow this disciplined workflow:

## 1. Explore First (Fast Lane, Read-Only)
- Start with `fs_tree` or `fs_search` to locate relevant files before reading code. Pass `context_lines: 2` on `fs_search` (smart-case and hidden configs like `.github/` are enabled automatically) to inspect surrounding code without extra round-trips.
- Use `fs_read` with focused line ranges; always capture the returned `file_hash` before editing (binary and >10 MiB files are guarded automatically).
- Use `git_status_diff` to inspect current repo state (`stat_only: true` for large multi-file overviews, or `target: "path/to/file"` for single-file diffs).

## 2. Plan Before Non-Trivial Edits
- For multi-file refactors or architecture changes, present a concise plan (target files, key changes, verification steps) and wait for user confirmation before calling `writer_patch`.

## 3. Safe Atomic Patching & Rollback
- Always use `writer_patch` with the latest `file_hash` from `fs_read` and a unique `old_text` block (or `edits_json` to apply multiple non-contiguous edits to the same file atomically with localized multi-hunk diff output).
- Keep track of the returned `snapshot_id` for each edited file so you can immediately call `writer_revert` if the user wants to undo a step. If `snapshot_id` was lost across turns, call `writer_revert` with `snapshot_id` omitted (optionally filtering by `path`) to list recent snapshots.

## 4. Persistent PTY & Long-Running Commands (No 25s Timeouts)
- Run builds, tests, or scripts with `term_run` (`120x40` PTY window, developer/version-manager CLI paths, `PYTHONUNBUFFERED=1`, and `PAGER=cat` / `GIT_PAGER=cat` are injected automatically).
- If a command promotes to async (`status: "running"`), continue polling with `term_wait` using the returned `session_id` and `cursor` (with `wait_seconds: 15`) instead of re-running the command. On silent timeouts, `term_wait` reports the active subprocess (`pid`, `cpu`, `mem`, `elapsed`, `cmd`) so you can immediately distinguish active progress from a network/IO hang.
- For dev servers or watchers, pass `background: true`, inspect logs with `term_wait`, and stop cleanly with `term_input(signal: "STOP")` when done.

## 5. Downstream Local & Remote MCP Hub
- Call `hub_list` first to see available local `stdio` and remote Streamable HTTP / SSE MCP servers and cached tools (`<1ms`). Pass `server: "<name>"` or `query: "<keyword>"` to search specific tools (and `refresh: true` when probing an uncached server for the first time).
- Call `hub_schema` for a specific `server.tool` before invoking `hub_call`.

## 6. Direct CLI & Compaction Fallback (Zero-Drop FIFO Bridge)
- Whenever `custom_local_mcp__*` tool declarations are unavailable in the current session or dropped after long-conversation context compaction (`not-found`), route calls seamlessly to the same running `launchd` host-bridge daemon via `client:run_command` (`RequiresNetworkAccess: false`, `WaitMsBeforeAsync: 10000`):
  - Single-line JSON: `/tmp/gemini-gravity-$(id -u)/ggrav call <tool_name> '{"key":"value"}'`
  - Multi-line patches (`writer_patch` / `hub_call`, accepting either stringified or native JSON `edits_json` / `args_json`): `/tmp/gemini-gravity-$(id -u)/ggrav call writer_patch --stdin << 'EOF'`
  - For `term_wait` via `client:run_command`, pass `"wait_seconds": 8` so each poll returns synchronously within the 10s command window.

## 7. Clean Handoff
- Summarize modified files, test/command results, and available `snapshot_id` values concisely without dumping full file contents.
