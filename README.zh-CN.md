# gemini-gravity

[English](./README.md) | 简体中文

> **把云端飘着的 Gemini 拉回 Mac 本地重力场** —— 集原子级代码补丁写入、持久化 PTY 终端池与本地 `stdio` MCP 聚合总机于一体的零依赖 Go 单文件引擎。

**gemini-gravity** 专为 **Gemini for macOS 的本地 MCP（`stdio`）** 扩展通道设计。无需公网隧道，只需挂载一个 ~3.8MB 的原生二进制并配合 `launchd` 宿主守护进程，就能把 Gemini Mac 客户端升级为有状态、可回滚、不断连的本地工程控制台。

## 核心解决的五大痛点

| Gemini for macOS 本地使用痛点 | `gemini-gravity` 的架构解法 |
| :--- | :--- |
| **macOS 沙盒权限受限（`status 126`）** | 拆分为沙盒内极薄 `stdio` 转发器（`~/.local/bin/gemini-gravity`）+ 沙盒外 `launchd` 宿主桥接守护进程，通过 `0600` Unix Socket 多路复用通信。 |
| **单次调用约 25 秒硬超时断连** | 快慢车道（Fast/Slow Lane）隔离调度；超过 10 秒的长命令自动升级为后台持久 PTY 会话，通过 `term_wait`（上限 18 秒）分段增量拉取直至完成。 |
| **终端日志与大文件撑爆上下文** | 每会话 2MB 环形缓冲区（Ring Buffer），自动剥离 ANSI 颜色码并折叠 `\r` 进度条刷屏，所有工具回包强制 16KB 预算封顶。 |
| **整文件盲写易覆盖或改坏代码** | `fs_read` 返回 12 位 `file_hash`；`writer_patch` 强制校验哈希并采用原子写（`fsync` + `rename`），每次修改自动留单文件快照，支持 `writer_revert` 秒级无损回滚。 |
| **多个本地 `stdio` MCP 配置繁琐且吃内存** | 统一读取 `~/.gemini-gravity/mcp.json`，工具清单本地静态缓存（`<1ms` 零冷启动），首次调用懒启动，空闲超时（TTL）自动按 `-PGID` 整组回收内存。 |

## 架构概览

```mermaid
flowchart TB
    G["Gemini for macOS (Local MCP + Custom Skill)"] -->|"并发 stdio JSON-RPC (无队头阻塞)"| S["gemini-gravity --transport stdio (App 沙盒内)"]
    S -->|"单长连接多路复用 Unix Socket (0600)"| D["gemini-gravity daemon (launchd 宿主守护进程)"]
    D --> P["安全策略与审计层 (白名单根目录 / 高危命令拦截 / 脱敏 audit.jsonl)"]
    P --> FS["代码探索与原子写入引擎 (tree / rg / read / Hash 校验补丁 / 快照回滚)"]
    P --> PTY["持久化 PTY 终端池 (2MB 环形缓冲 / 10s 自动转后台 / -PGID 进程组清理)"]
    P --> HUB["下游本地 MCP 聚合中心 (mcp.json / Schema 缓存 / 懒启动 + 空闲 TTL 回收)"]
```

## 快速上手

### 方式一：下载预编译 Release 发行包（无需安装 Go）

1. 在 GitHub **Releases** 下载 `gemini-gravity-v0.1.0-darwin-arm64.tar.gz`（Apple Silicon）或 `amd64` 版本并解压。
2. 双击运行 **`Install-Gemini-Gravity.command`**（或在终端执行）。脚本会自动安装 `~/.local/bin/gemini-gravity`（及短命令 `ggrav`）、清除 `xattr` 隔离属性、注册启动 `launchd` 后台桥接服务并执行 `doctor` 自检。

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
2. 打开 **Gemini 设置 → Skills**，导入项目中的 `skills/gemini-gravity/SKILL.md`，启用 **探索 → 方案确认 → 精确补丁 → 终端/MCP 验证** 的类 IDE 工作流。

## 12 个扁平化内置 MCP 工具

| 工具名 | 车道 | 权限提示 | 功能说明 |
| :--- | :--- | :--- | :--- |
| `fs_tree` | Fast | 只读 | 输出跳过 `.git`、`node_modules` 与构建产物的紧凑目录树（含 5 秒缓存） |
| `fs_search` | Slow | 只读 | 基于 `ripgrep`（无 `rg` 时自动降级原生搜索）的代码检索 |
| `fs_read` | Fast | 只读 | 按行号范围分页读取文件，返回带行号文本与 12 位 `file_hash` |
| `git_status_diff` | Fast | 只读 | 查看工作区 `git status --short` 与精简 Diff |
| `writer_patch` | Fast | 写入 | 创建文件或校验 `file_hash` 执行单块/多块（`edits_json`）原子补丁，自动生成回滚快照 `snapshot_id` |
| `writer_revert` | Fast | 写入 | 根据 `snapshot_id` 一键无损恢复文件 |
| `term_run` | Slow | 执行 | 在 macOS PTY 中执行命令；10 秒内结束直接返回，超时或 `background=true` 自动转常驻后台会话 |
| `term_wait` | Slow | 只读 | 按 `cursor` 增量拉取终端输出或等待退出（单次最多等待 18 秒，彻底避开 25 秒超时） |
| `term_input` | Fast | 执行 | 向活跃 PTY 发送标准输入、`CTRL_C` 或 `STOP`（整组 `-PGID` 清理不留僵尸进程） |
| `hub_list` | Fast | 只读 | 毫秒级列出或按 `query` 搜索 `mcp.json` 中缓存的下游 MCP 工具（大规模工具集自动紧凑概览防截断） |
| `hub_schema` | Fast | 只读 | 按需查看指定 `server.tool` 的完整入参 JSON Schema |
| `hub_call` | Slow | 执行 | 路由调用下游本地 `stdio` MCP 工具（按需懒启动 + 空闲自动回收） |

## 配置与热重载

运行期数据位于 `~/.gemini-gravity/`（权限 `0700`）：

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

`mcp.json`（含软连接目标文件）发生变更后会在下一次 `hub_*` 调用时自动热加载，也可手动执行重载、自检或一键卸载：

```bash
~/.local/bin/ggrav reload
~/.local/bin/ggrav status
~/.local/bin/ggrav uninstall          # 默认保留 ~/.gemini-gravity 配置与快照（加 --purge 彻底清空）
```

## 打包与发布

```bash
./scripts/package.sh v0.1.0
```

脚本会在 `dist/` 下生成双架构（`darwin-arm64` / `darwin-amd64`）免依赖压缩包与 `checksums.txt`（开启 `-trimpath` 自动剔除编译机本地路径）。推送 `v*` 标签到 GitHub 时，GitHub Actions 会自动跑完测试并创建 GitHub Release。

## 开源协议与免责声明

本项目基于 [MIT License](./LICENSE) 开源。

本项目为独立的非官方社区开源项目，与 Google LLC 不存在隶属、赞助或官方背书关系。Gemini 是 Google LLC 的商标。
