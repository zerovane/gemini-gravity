# gemini-gravity

[English](./README.md) | 简体中文

> **把云端飘着的 Gemini 拉回 Mac 本地重力场** —— 集原子级代码补丁写入、持久化 PTY 终端池与本地 `stdio` MCP 聚合总机于一体的零依赖 Go 单文件引擎。

**gemini-gravity** 专为 **Gemini for macOS 的本地 MCP（`stdio`）** 扩展通道设计。无需公网隧道，只需挂载一个 ~3.8MB 的原生二进制并配合 `launchd` 宿主守护进程，就能把 Gemini Mac 客户端升级为有状态、可回滚、跨压缩不断连的本地工程控制台。

## 核心解决的痛点

| Gemini for macOS 本地使用痛点 | `gemini-gravity` 的架构解法 |
| :--- | :--- |
| **macOS 沙盒权限受限（`status 126`）** | 拆分为沙盒内极薄 `stdio` 转发器（`~/.local/bin/gemini-gravity`）+ 沙盒外 `launchd` 宿主桥接守护进程，通过 `0600` Unix Socket 多路复用通信。 |
| **超长对话压缩后自定义 MCP 掉线** | 守护进程同步维护 `0700` 命名管道降级副通道（`/tmp/gemini-gravity-<uid>/ggrav call ...`），即使触发上下文压缩丢掉 MCP 声明，Skill 也能零弹窗原地续接同一套 PTY 与 MCP Hub。 |
| **单次调用约 25 秒硬超时断连** | 快慢车道隔离调度；超过 10 秒的长命令自动转后台持久 PTY 会话，通过 `term_wait`（上限 18 秒）增量拉取，静默超时自动附带活跃子进程诊断快照。 |
| **整文件盲写易覆盖或改坏代码** | `fs_read` 返回 12 位 `file_hash`；`writer_patch` 强制校验哈希并采用原子写（`fsync` + `rename`），自动留单文件快照，支持 `writer_revert` 秒级无损回滚。 |
| **多个本地 `stdio` MCP 繁琐且难排错** | 统一读取 `~/.gemini-gravity/mcp.json`，`<1ms` 缓存发现、懒启动、崩溃自动重拉起、4KB 脱敏 `stderr` 错误尾部捕获，空闲超时按 `-PGID` 整组回收。 |

## 架构概览

```mermaid
flowchart TB
    G["Gemini for macOS (Local MCP + Custom Skill)"] -->|"主通道：并发 stdio JSON-RPC"| S["gemini-gravity --transport stdio"]
    G -.->|"压缩降级副通道：client:run_command"| F["/tmp/gemini-gravity-UID/ggrav call (0700 命名管道)"]
    S -->|"单长连接多路复用 Unix Socket (0600)"| D["gemini-gravity daemon (launchd 宿主守护进程)"]
    F -.->|"内核 FIFO 事件唤醒 (~1-2ms)"| D
    D --> P["安全策略与审计层 (白名单根目录 / 高危命令拦截 / 10MB 轮转脱敏 audit.jsonl)"]
    P --> FS["代码探索与原子写入引擎 (tree / rg / read / Hash 校验补丁 / 快照回滚)"]
    P --> PTY["持久化 PTY 终端池 (2MB 环形缓冲 / PYTHONUNBUFFERED=1 / 静默子进程快照)"]
    P --> HUB["下游本地 MCP 聚合中心 (mcp.json / Schema 缓存 / 脱敏 stderr 捕获 / 空闲 TTL)"]
```

## 快速上手

### 方式一：下载预编译 Release 发行包（无需安装 Go）

1. 在 GitHub **Releases** 下载 `gemini-gravity-v0.1.1-darwin-arm64.tar.gz`（Apple Silicon）或 `amd64` 版本并解压。
2. 双击运行 **`Install-Gemini-Gravity.command`**（或在终端执行）。脚本会自动安装 `~/.local/bin/gemini-gravity`（及短命令 `ggrav`）、完成代码签名、`launchctl kickstart -k` 防自杀热启动后台桥接服务并执行 `doctor` 自检。

### 方式二：从源码编译安装

```bash
git clone https://github.com/zerovane/gemini-gravity.git
cd gemini-gravity
./scripts/install.sh
```

### 接入 Gemini for macOS

1. 打开 **Gemini 设置 → 连接器 → 自定义关联应用 → 本地 MCP**：
   - **Name**：`gemini-gravity`
   - **Command**：`~/.local/bin/gemini-gravity --transport stdio`
2. 打开 **Gemini 设置 → Skills**，导入项目中的 `skills/gemini-gravity/SKILL.md`，启用 **探索 → 方案确认 → 精确补丁 → 终端/MCP 验证（含压缩后 FIFO 自动降级）** 工作流。

## 12 个扁平化内置 MCP 工具

| 工具名 | 车道 | 权限提示 | 功能说明 |
| :--- | :--- | :--- | :--- |
| `fs_tree` | Fast | 只读 | 输出跳过 `.git`、`node_modules` 与构建产物的紧凑目录树（含 5 秒缓存） |
| `fs_search` | Slow | 只读 | 基于 `ripgrep`（无 `rg` 时自动降级原生搜索）的代码检索 |
| `fs_read` | Fast | 只读 | 按行号范围分页读取文件，返回带行号文本与 12 位 `file_hash` |
| `git_status_diff` | Fast | 只读 | 查看工作区 `git status --short` 与精简 Diff |
| `writer_patch` | Fast | 写入 | 创建文件或校验 `file_hash` 执行单块/多块（`edits_json`）原子补丁，自动生成回滚快照 `snapshot_id` |
| `writer_revert` | Fast | 写入 | 根据 `snapshot_id` 一键无损恢复文件 |
| `term_run` | Slow | 执行 | 在 macOS PTY 中执行命令（默认注入 `PYTHONUNBUFFERED=1`）；10 秒内结束直接返回，超时或 `background=true` 自动转常驻后台会话 |
| `term_wait` | Slow | 只读 | 按 `cursor` 增量拉取终端输出或等待退出（上限 18 秒；静默超时自动附带活跃子进程 PID/CPU/内存/命令快照） |
| `term_input` | Fast | 执行 | 向活跃 PTY 发送标准输入、`CTRL_C` 或 `STOP`（整组 `-PGID` 清理不留僵尸进程） |
| `hub_list` | Fast | 只读 | 毫秒级列出或按 `query` 搜索 `mcp.json` 中缓存的下游 MCP 工具（大规模工具集自动紧凑概览防截断） |
| `hub_schema` | Fast | 只读 | 按需查看指定 `server.tool` 的完整入参 JSON Schema |
| `hub_call` | Slow | 执行 | 路由调用下游本地 `stdio` MCP 工具（懒启动、退出自动重拉起、4KB 脱敏 `stderr` 诊断、空闲自动回收） |

## 配置、自动热重载与 CLI

运行期数据位于 `~/.gemini-gravity/`（权限 `0700`）。`config.json` 与 `mcp.json`（含软连接目标文件）在磁盘修改后均会按 `mtime` **自动热重载**，无需重启守护进程：

- `~/.gemini-gravity/config.json`：管理 `allowed_roots`（默认放行 `~/Documents` 与 `~/Projects`）、敏感路径黑名单 `deny_path_patterns`、高危命令拦截正则及回包预算。
- `~/.gemini-gravity/mcp.json`：兼容主流 `mcpServers` 格式挂载其他本地 `stdio` MCP 服务：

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

常用 CLI 子命令（`~/.local/bin/ggrav` 或沙盒降级入口 `/tmp/gemini-gravity-$(id -u)/ggrav`）：

```bash
ggrav status
ggrav doctor
ggrav tools
ggrav call fs_tree '{"path":"~/Documents"}'
ggrav reload
ggrav uninstall          # 默认保留 ~/.gemini-gravity 配置与快照（加 --purge 彻底清空）
```

## 打包与发布

```bash
./scripts/package.sh v0.1.1
```

脚本会在 `dist/` 下生成双架构（`darwin-arm64` / `darwin-amd64`）免依赖压缩包与 `checksums.txt`（开启 `-trimpath` 自动剔除编译机本地路径）。推送 `v*` 标签到 GitHub 时，GitHub Actions 会自动跑完测试并创建 GitHub Release。

## 开源协议与免责声明

本项目基于 [MIT License](./LICENSE) 开源。

本项目为独立的非官方社区开源项目，与 Google LLC 不存在隶属、赞助或官方背书关系。Gemini 是 Google LLC 的商标。
