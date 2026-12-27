# gemini-gravity

**English** · [简体中文](./README.zh-CN.md) · [Website](https://zerovane.github.io/gemini-gravity/) · [Latest Release](../../releases/latest) · [CI Runs](../../actions) · [MIT License](./LICENSE)

> **Give Gemini for macOS real local gravity** — hash-verified atomic file patching, persistent PTY sessions past the 25-second timeout, a `<1ms` local `stdio` & remote HTTP/SSE MCP hub, and a compaction-proof dual bridge in one **~7 MB zero-dependency Go binary**.

<p align="center">
  <img src="./assets/terminal-demo.svg" width="100%" alt="gemini-gravity macOS terminal workflow demo — sub-millisecond local and remote MCP hub, persistent PTY past 25s timeout, and SHA-256 hash-verified atomic patch and undo">
</p>

**Gemini for macOS** supports local `stdio` MCP servers, which makes it tantalizingly close to a native coding agent. In real engineering sessions, however, five walls hit fast: **App Sandbox `Operation not permitted` errors (`status 126`)**, a **~25-second hard tool timeout** that kills builds and tests, **long-chat Context Compaction** silently dropping custom MCP tools, **cold-start & RAM bloat** when mounting multiple Node/Python MCP servers, and **blind full-file overwrites**.

**`gemini-gravity`** solves all five with one lightweight binary and a user-level `launchd` host-bridge daemon — no public tunnels, no Docker, no Node/Python runtime required.

## Try It in 30 Seconds

### Option 1: Build & Install from Source (Go 1.23+)

```bash
git clone https://github.com/zerovane/gemini-gravity.git
cd gemini-gravity
./scripts/install.sh
```

### Option 2: Prebuilt Release Bundle (No Go Required)

1. Download `gemini-gravity-<version>-darwin-arm64.tar.gz` (Apple Silicon) or `amd64` (Intel) from **[Releases](../../releases/latest)** and extract it.
2. Double-click **`Install-Gemini-Gravity.command`** (or run it in Terminal). It installs `~/.local/bin/gemini-gravity` (`ggrav`), signs the binary for stable macOS TCC permissions, starts the `launchd` daemon, and runs `ggrav doctor`.

### Connect to Gemini for macOS

1. **Gemini Settings → Connectors → Custom Apps → Local MCP**
   - **Name**: `gemini-gravity`
   - **Command**: `~/.local/bin/gemini-gravity --transport stdio`
2. **Gemini Settings → Skills** → Import `skills/gemini-gravity/SKILL.md` to enable the structured **Explore → Plan → Atomic Patch → PTY Verify** workflow (with automatic fallback across context compaction).

## Before vs. After

| Real Pain in Gemini for macOS | Raw Local MCP / Connected Folders | With `gemini-gravity` |
| :--- | :--- | :--- |
| **macOS Sandbox (`status 126`)** | Child MCP processes inherit App Sandbox restrictions and fail on developer paths | Thin sandbox-safe `stdio` shim bridges to a user-owned `launchd` daemon; TCC-stable code signing remembers `~/Documents` access across upgrades |
| **~25s Hard Tool Timeout** | `go test`, `npm run build`, or slow `git` calls get severed mid-flight | Fast/Slow lane scheduler auto-promotes commands `>10s` to persistent background PTYs; `term_wait` streams output and diagnoses silent hangs |
| **Long-Chat Compaction Drops MCP** | After context compaction, custom MCP tools disappear until you open a new chat | Automatic `/tmp/gemini-gravity-<uid>` (`0700`) kernel FIFO secondary bridge continues active PTY sessions & MCP Hub calls with zero popups |
| **Local & Remote MCP Sprawl** | Mounting 7–10 `stdio` MCPs cold-spawns runtimes; remote HTTP/SSE MCPs aren't supported natively | Point `~/.gemini-gravity/mcp.json` at your existing `~/.claude.json`: `<1ms` cached search across 300+ local & remote HTTP/SSE tools, macOS system proxy & shell `${VAR}` auto-inheritance, idle eviction |
| **File Edits & Rollbacks** | Full-file overwrites or per-turn Connected Folder backup banners | `fs_read` issues a 12-char `file_hash`; `writer_patch` applies atomic single or multi-hunk (`edits_json`) edits with instant `writer_revert` snapshots |
| **Noisy Logs & Silent Hangs** | ANSI color codes, `\r` progress bars, and buffered Python stdout flood or stall context | 2 MB ring buffer strips ANSI/`\r`, injects `PYTHONUNBUFFERED=1`, caps responses at 16 KB, and surfaces sanitized 4 KB `stderr` tails on MCP crashes |

## Three Workflows That Change Daily Use

### 1. Reuse Your Existing Claude Code / Cursor MCP Ecosystem in `<1ms`

Already have local `stdio` and remote Streamable HTTP / SSE MCP servers (like `github`) configured in `~/.claude.json` or `mcp.json`? Symlink it once:

```bash
ln -sf ~/.claude.json ~/.gemini-gravity/mcp.json
ggrav call hub_list '{"refresh":true}'
```

- **Zero cold-start tax**: Tool schemas are cached on disk (`~/.gemini-gravity/cache/mcp_tools.json`). Even with **200+ tools across 8+ servers**, `hub_list` returns a compact overview or keyword `query` match in **`< 1ms`** without spawning a single child process.
- **Unified local & remote transports**: Supports local `stdio`, modern Streamable HTTP (`2025-03-26`+), and Legacy HTTP+SSE (`2024-11-05`) with automatic protocol negotiation, `Mcp-Session-Id` 404 recovery, macOS system proxy (`scutil --proxy`) awareness, and automatic login-shell `${ENV_VAR}` resolution under `launchd`.
- **Self-cleaning lifecycle**: Servers connect lazily on first `hub_call`, auto-respawn if a process crashes, surface sanitized `[stderr]` tracebacks on startup failures, and clean up (`-PGID` / `HTTP DELETE`) after idle TTL (default 10 min).

### 2. Run Long Builds, Dev Servers & Slow Network Tasks Past the 25s Wall

Commands that finish within 10 seconds return synchronously in one turn. Longer builds, test suites, or dev servers seamlessly promote to stateful background PTY sessions:

```text
session_id: pty_4 | status: running | exit_code: 0 | cursor: 1420
(promoted to async background PTY — call term_wait with session_id and cursor to continue)
```

If a command goes silent (for example, a stalled proxy upload or a slow compile), `term_wait` automatically attaches a live subprocess snapshot on timeout instead of leaving the agent guessing:

```text
session_id: pty_4 | status: running | exit_code: 0 | cursor: 1420
(no new output after 15s — active: pid=48210 cpu=0.2% mem=18.0MB elapsed=01:42 cmd="git-remote-https origin ...")
```

### 3. Atomic Multi-Hunk Patching with Instant Snapshot Rollback

Every edit verifies the exact 12-character SHA-256 prefix (`file_hash`) from `fs_read`, writes via `temp -> fsync -> chmod -> rename`, and records a lightweight single-file snapshot:

- **Never clobber concurrent edits**: Stale `file_hash` values fail fast before touching disk.
- **Multi-hunk in one round-trip**: Pass `edits_json` to update multiple non-contiguous blocks atomically.
- **One-step undo & snapshot history**: `writer_revert` restores the exact prior bytes by `snapshot_id`, or lists recent snapshots when `snapshot_id` is omitted.

## Architecture

```mermaid
flowchart TB
    G["Gemini for macOS (Local MCP + Custom Skill)"] -->|"Primary: Concurrent stdio JSON-RPC (Zero HOL Blocking)"| S["gemini-gravity --transport stdio"]
    G -.->|"Compaction Fallback: Sandboxed client:run_command"| F["/tmp/gemini-gravity-UID/ggrav call (0700 Named Pipe)"]
    S -->|"Multiplexed Unix Socket (0600)"| D["gemini-gravity daemon (launchd Host Bridge)"]
    F -.->|"Kernel FIFO Event Wakeup (~1-2ms)"| D
    D --> P["Policy Guard (Symlink-Resolved Roots / Command Denylist / 10 MiB Rotated audit.jsonl)"]
    P --> FS["Explorer & Atomic Writer (tree / rg / read / hash-checked patch / snapshot revert)"]
    P --> PTY["Persistent PTY Pool (2MB Ring Buffer / PYTHONUNBUFFERED=1 / Active Subprocess Snapshot)"]
    P --> HUB["Unified Local stdio & Remote HTTP/SSE MCP Hub (mcp.json / <1ms Schema Cache / System Proxy / Idle Reap)"]
```

### Measured Footprint on Apple Silicon

- **Binary size**: `~7 MB` static Go binary (`CGO_ENABLED=0`, zero external dependencies, full TLS/HTTP2 + PTY stack)
- **Cold start (`stdio` shim)**: `< 10 ms`
- **Fast-lane tools (`fs_tree`, `fs_read`, `hub_list`)**: `P99 < 20 ms`
- **Atomic patch + snapshot (`writer_patch`)**: `P99 < 30 ms`
- **Idle daemon footprint**: `< 25 MB` RAM, `0%` CPU (pure kernel event/pipe waits)

## Why Exactly 12 Flat-Schema Tools?

Dumping dozens of deeply nested schemas into an LLM context degrades tool-selection accuracy and accelerates context compaction. `gemini-gravity` keeps its top-level surface fixed at **12 flat, orthogonal tools** while routing unlimited downstream MCP tools behind `hub_list` / `hub_schema` / `hub_call`:

| Tool | Lane | Hint | Purpose |
| :--- | :--- | :--- | :--- |
| `fs_tree` | Fast | `readOnly` | Compact directory tree skipping `.git`, `node_modules`, and build folders (5s cache) |
| `fs_search` | Slow | `readOnly` | Ripgrep search (`context_lines`, smart-case, hidden configs, literal fallback) + pure-Go fallback |
| `fs_read` | Fast | `readOnly` | 1-indexed line-range reader returning numbered lines and `file_hash` (10 MiB & binary guards) |
| `git_status_diff` | Fast | `readOnly` | Concise `git status --short` plus working-tree, `--cached`, `stat_only`, or single-file `target` diff |
| `writer_patch` | Fast | Write | Atomic create or single/multi-hunk (`edits_json`) patch with localized Myers diff, CRLF guard + snapshot |
| `writer_revert` | Fast | Write | Instant rollback by `snapshot_id`, or omit `snapshot_id` to list recent snapshots |
| `term_run` | Slow | Exec | Run commands in a `120x40` macOS PTY (`PYTHONUNBUFFERED=1`, `PAGER=cat`); auto-promotes after 10s |
| `term_wait` | Slow | `readOnly` | Incremental `cursor` polling (up to 18s) with active subprocess diagnostics on silent timeouts |
| `term_input` | Fast | Exec | Send stdin text, `CTRL_C`, or `STOP` (terminates full `-PGID` process tree) |
| `hub_list` | Fast | `readOnly` | Browse or `query`-search downstream local `stdio` & remote HTTP/SSE MCP tools in `<1ms` |
| `hub_schema` | Fast | `readOnly` | Fetch full JSON input schema on demand for a single `server.tool` |
| `hub_call` | Slow | Exec | Invoke downstream local `stdio` or remote HTTP/SSE MCP tools (lazy connect, session self-heal, idle eviction) |

## Zero-Restart Configuration & CLI

All runtime state lives under `~/.gemini-gravity/` (`0700`). Both **`config.json`** and **`mcp.json`** (including symlinked files) **auto-reload on `mtime` changes** — edit and save without restarting the daemon:

- **`~/.gemini-gravity/config.json`**: `allowed_roots` (defaults to `~/Documents` and `~/Projects`), `deny_path_patterns`, `deny_command_patterns`, payload caps, and lane timeouts.
- **`~/.gemini-gravity/mcp.json`**: Standard `mcpServers` format:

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

Handy CLI commands (`~/.local/bin/ggrav` or `/tmp/gemini-gravity-$(id -u)/ggrav`):

```bash
ggrav doctor                                   # Health check for socket, FIFO bridge, roots & hub
ggrav status                                   # Live daemon uptime, active PTYs & running MCP count
ggrav tools                                    # List all 12 built-in tools
ggrav call fs_tree '{"path":"~/Documents"}'    # Direct CLI / sandbox-fallback tool invocation
ggrav reload                                   # Force immediate config & hub cache reload
ggrav uninstall                                # Remove daemon & binaries (add --purge to delete ~/.gemini-gravity)
```

## Security & Privacy by Default

- **Symlink-Resolved Root Containment**: Every path passes through `EvalSymlinks` (including missing leaf paths) and must reside inside `allowed_roots` across both Unix Socket and FIFO transports.
- **Sensitive Credential Shield**: `.env*`, `.ssh`, `.aws`, `.gnupg`, `*.pem`, `*.key`, `id_rsa`, and `id_ed25519` are blocked by default.
- **Destructive Command Guard**: Rejects `sudo`, `rm -rf /`, `git push --force`, `curl | sh`, `mkfs`, and `dd if=` at the policy layer.
- **Hardened `/tmp` Fallback Directory**: `/tmp/gemini-gravity-<uid>` enforces `Lstat` non-symlink checks, strict current-UID ownership, and `0700` permissions (the `tmux` security model).
- **Redacted, Size-Bounded Audit Log**: Tool calls are logged to `~/.gemini-gravity/logs/audit.jsonl` with automatic 10 MiB rotation and regex masking for Bearer tokens, API keys, GitHub PATs (`ghp_*`, `github_pat_*`), and URL basic-auth credentials.

## Community & Acknowledgments

Thanks to the [LINUX DO](https://linux.do/) community for feedback, discussions, and open-source support.

## License & Disclaimer

Released under the [MIT License](./LICENSE).

`gemini-gravity` is an independent community open-source project and is not affiliated with, endorsed by, or sponsored by Google LLC. Gemini and macOS are trademarks of their respective owners.
