# gemini-gravity

English | [简体中文](./README.zh-CN.md)

> **Give Gemini for macOS local gravity** — native atomic file writer, persistent macOS PTY terminal pool, and local `stdio` MCP hub in one zero-dependency Go binary.

**gemini-gravity** turns **Gemini for macOS** into a stateful local engineering console via its native **Local MCP (`stdio`)** channel. Instead of wrestling with sandbox permission errors, 25-second hard tool timeouts, context-compaction MCP drops, or configuring dozens of separate local MCP servers, you connect **one** lightweight binary backed by a `launchd` host-bridge daemon.

## Why `gemini-gravity`?

| Gemini for macOS Local MCP Friction | How `gemini-gravity` Solves It |
| :--- | :--- |
| **macOS Sandbox Isolation (`status 126`)** | Splits a tiny sandbox-safe `stdio` shim (`~/.local/bin/gemini-gravity`) from a user-managed `launchd` host-bridge daemon over a `0600` Unix Domain Socket. |
| **Long-Chat Compaction Dropping MCP** | Maintains a UID-owned `0700` named-pipe fallback bridge (`/tmp/gemini-gravity-<uid>/ggrav call ...`) so the Custom Skill seamlessly continues stateful PTY & MCP Hub work even if context compaction drops MCP tool declarations. |
| **~25s Hard Tool Call Timeout** | Fast/Slow lane scheduler + automatic 10s sync-to-async PTY promotion. Long builds/tests stream via `term_wait` (capped at 18s) with active subprocess diagnostics on silent timeouts. |
| **Unsafe Blind File Overwrites** | `fs_read` issues a 12-char `file_hash`; `writer_patch` enforces hash verification, writes atomically (`fsync` + `rename`), and saves single-file snapshots for 1-step `writer_revert`. |
| **Local `stdio` MCP Sprawl** | Aggregates your local `stdio` MCP servers (`~/.gemini-gravity/mcp.json`) with `<1ms` cached tool discovery, lazy spawning, sanitized `stderr` crash diagnostics, idle TTL eviction, and `-PGID` cleanup. |

## Architecture

```mermaid
flowchart TB
    G["Gemini for macOS (Local MCP + Custom Skill)"] -->|"Primary: Concurrent stdio JSON-RPC"| S["gemini-gravity --transport stdio"]
    G -.->|"Compaction Fallback: client:run_command"| F["/tmp/gemini-gravity-UID/ggrav call (0700 Named Pipe)"]
    S -->|"Multiplexed Unix Socket (0600)"| D["gemini-gravity daemon (launchd Host Bridge)"]
    F -.->|"Kernel FIFO IPC (~1-2ms)"| D
    D --> P["Policy Guard (Workspace Allowlist / Command Denylist / 10MB Rotated audit.jsonl)"]
    P --> FS["Explorer & Atomic Writer (tree / rg / read / hash-checked patch / snapshot revert)"]
    P --> PTY["Persistent PTY Pool (2MB Ring Buffer / PYTHONUNBUFFERED=1 / Active Process Snapshot)"]
    P --> HUB["Downstream Local MCP Hub (mcp.json / Schema Cache / Sanitized stderr Tail / Idle TTL)"]
```

## Performance Baseline (Apple Silicon)

- **Cold start (`stdio` shim)**: `< 10ms` (zero external runtime dependencies, ~3.8MB binary)
- **Fast-lane tools (`fs_read`, `fs_tree`, `hub_list`)**: `P99 < 20ms`
- **Atomic patch + snapshot (`writer_patch`)**: `P99 < 30ms`
- **Idle daemon footprint**: `< 25MB` RAM, `~0%` CPU (event-driven, downstream MCPs auto-evict on idle TTL)

## Quick Start

### Option A: Prebuilt Release Bundle (No Go Required)

1. Download `gemini-gravity-v0.1.1-darwin-arm64.tar.gz` (Apple Silicon) or `amd64` from **Releases** and extract it.
2. Double-click **`Install-Gemini-Gravity.command`** (or run it in Terminal). It installs `~/.local/bin/gemini-gravity` (`ggrav`), clears quarantine attributes, registers/kickstarts the `launchd` host-bridge daemon, and runs `gemini-gravity doctor`.

### Option B: Build from Source

```bash
git clone https://github.com/zerovane/gemini-gravity.git
cd gemini-gravity
./scripts/install.sh
```

### Connect to Gemini for macOS

1. Open **Gemini Settings → Connectors → Custom Apps → Local MCP**:
   - **Name**: `gemini-gravity`
   - **Command**: `~/.local/bin/gemini-gravity --transport stdio`
2. Open **Gemini Settings → Skills** and import `skills/gemini-gravity/SKILL.md` to enable the structured **Explore → Plan → Patch → Verify** workflow (including automatic FIFO fallback across context compaction).

## 12 Flat-Schema MCP Tools

| Tool | Lane | Hint | Description |
| :--- | :--- | :--- | :--- |
| `fs_tree` | Fast | `readOnly` | Compact directory tree skipping `.git`, `node_modules`, and build artifacts (5s cache) |
| `fs_search` | Slow | `readOnly` | Ripgrep-backed code search with native pure-Go fallback |
| `fs_read` | Fast | `readOnly` | 1-indexed line-range reader returning numbered lines + `file_hash` |
| `git_status_diff` | Fast | `readOnly` | Concise `git status --short` and unified working-tree or staged diff |
| `writer_patch` | Fast | Write | Atomic create or single/multi-hunk (`edits_json`) patch with `file_hash` check + auto snapshot |
| `writer_revert` | Fast | Write | Instant file rollback using `snapshot_id` |
| `term_run` | Slow | Exec | Execute command in macOS PTY (`PYTHONUNBUFFERED=1`); promotes to async background session after 10s |
| `term_wait` | Slow | `readOnly` | Wait up to 18s for incremental output (`cursor`) or exit; reports active subprocess diagnostics on silent timeouts |
| `term_input` | Fast | Exec | Send stdin text, `CTRL_C`, or `STOP` (kills full `-PGID` process group) |
| `hub_list` | Fast | `readOnly` | List/search (`query`) downstream local MCP servers & cached tools (`<1ms`, auto compact summary for large hubs) |
| `hub_schema` | Fast | `readOnly` | Inspect full JSON input schema for `server.tool` |
| `hub_call` | Slow | Exec | Call downstream local `stdio` MCP tool (lazy spawn, auto-respawn, sanitized `stderr` tail, idle TTL eviction) |

## Configuration & CLI

Runtime files live in `~/.gemini-gravity/` (`0700` permissions). Both `config.json` and `mcp.json` (including symlink targets) are **auto-reloaded on `mtime` changes** without restarting the daemon:

- `~/.gemini-gravity/config.json`: Workspace `allowed_roots` (default `~/Documents` and `~/Projects`), `deny_path_patterns` (`.env`, `.ssh`, `*.pem`, `*.key`), `deny_command_patterns`, payload budgets, and timeouts.
- `~/.gemini-gravity/mcp.json`: Standard `mcpServers` config for aggregating local `stdio` MCP servers:

```json
{
  "mcpServers": {
    "playwright": {
      "command": "npx",
      "args": ["@playwright/mcp@latest"],
      "idleTimeoutSec": 300
    }
  }
}
```

CLI subcommands (`~/.local/bin/ggrav` or `/tmp/gemini-gravity-$(id -u)/ggrav`):

```bash
ggrav status
ggrav doctor
ggrav tools
ggrav call fs_tree '{"path":"~/Documents"}'
ggrav reload
ggrav uninstall          # keeps ~/.gemini-gravity config & snapshots (add --purge to remove all)
```

## Packaging a Release

```bash
./scripts/package.sh v0.1.1
```

Produces `darwin-arm64` and `darwin-amd64` bundles plus `checksums.txt` under `dist/`. Pushing a `v*` Git tag automatically triggers GitHub Actions to test, package, and publish a GitHub Release.

## Security Model

- **Strict Root Containment**: Every path is symlink-resolved (`EvalSymlinks`) and checked against `allowed_roots` before read/write/exec across both Unix Socket and FIFO transports.
- **Hardened `/tmp` Fallback Ownership**: `/tmp/gemini-gravity-<uid>` enforces `Lstat` non-symlink verification, strict current-UID ownership, and `0700` permissions.
- **Sensitive File Shield**: `.env*`, `.ssh`, `.aws`, `.gnupg`, `*.pem`, `*.key`, `id_rsa`, and `id_ed25519` are blocked by default.
- **Destructive Command Guard**: `sudo`, `rm -rf /`, `git push --force`, `curl | sh`, and `mkfs` are rejected at the policy layer.
- **Redacted & Bounded Audit Trail**: Every call is recorded to `~/.gemini-gravity/logs/audit.jsonl` (auto-rotated at 10 MiB) with automatic token, PAT, and URL basic-auth masking.

## License & Disclaimer

Released under the [MIT License](./LICENSE).

This is an independent, unofficial community open-source project and is not affiliated with, endorsed by, or sponsored by Google LLC. Gemini is a trademark of Google LLC.
