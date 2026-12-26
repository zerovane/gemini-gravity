---
name: gemini-gravity
description: Use gemini-gravity local MCP tools for macOS local code exploration, safe atomic patching with snapshots, persistent PTY terminal execution, and downstream local MCP routing.
---

# Gemini Gravity Local Engineering Workflow

When working on local codebases or running local tasks through `gemini-gravity`, follow this disciplined workflow:

## 1. Explore First (Fast Lane, Read-Only)
- Start with `fs_tree` or `fs_search` to locate relevant files before reading code.
- Use `fs_read` with focused line ranges; always capture the returned `file_hash` before editing.
- Use `git_status_diff` to inspect current repo state before making changes.

## 2. Plan Before Non-Trivial Edits
- For multi-file refactors or architecture changes, present a concise plan (target files, key changes, verification steps) and wait for user confirmation before calling `writer_patch`.

## 3. Safe Atomic Patching & Rollback
- Always use `writer_patch` with the latest `file_hash` from `fs_read` and a unique `old_text` block (or `edits_json` to apply multiple non-contiguous edits to the same file atomically in one call).
- Keep track of the returned `snapshot_id` for each edited file so you can immediately call `writer_revert` if the user wants to undo a step.

## 4. Persistent PTY & Long-Running Commands (No 25s Timeouts)
- Run builds, tests, or scripts with `term_run` (common developer CLI paths and `PYTHONUNBUFFERED=1` are injected automatically).
- If a command promotes to async (`status: "running"`), continue polling with `term_wait` using the returned `session_id` and `cursor` (with `wait_seconds: 15`) instead of re-running the command. On silent timeouts, `term_wait` reports the active subprocess (`pid`, `cpu`, `mem`, `elapsed`, `cmd`) so you can immediately distinguish active progress from a network/IO hang.
- For dev servers or watchers, pass `background: true`, inspect logs with `term_wait`, and stop cleanly with `term_input(signal: "STOP")` when done.

## 5. Downstream Local MCP Hub
- Call `hub_list` first to see available local MCP servers and tools (cached, `<1ms`). When many tools are registered, pass `server: "<name>"` or `query: "<keyword>"` to inspect specific tools without hitting payload limits.
- Call `hub_schema` for a specific `server.tool` before invoking `hub_call`.

## 6. Compaction Fallback (Zero-Drop FIFO Bridge)
- If long-conversation context compaction drops `custom_local_mcp__*` tool declarations (`not-found`), route calls seamlessly to the same running `launchd` host-bridge daemon via `client:run_command` (`RequiresNetworkAccess: false`, `WaitMsBeforeAsync: 10000`):
  - Single-line JSON: `/tmp/gemini-gravity-$(id -u)/ggrav call <tool_name> '{"key":"value"}'`
  - Multi-line patches (`writer_patch` / `hub_call`): `/tmp/gemini-gravity-$(id -u)/ggrav call writer_patch --stdin << 'EOF'`
  - For `term_wait` via `client:run_command`, pass `"wait_seconds": 8` so each poll returns synchronously within the 10s command window.

## 7. Clean Handoff
- Summarize modified files, test/command results, and available `snapshot_id` values concisely without dumping full file contents.
