# gemini-gravity

[English](./README.md) · **简体中文** · [在线主页](https://zerovane.github.io/gemini-gravity/) · [下载最新版 Release](../../releases/latest) · [CI 状态](../../actions) · [MIT License](./LICENSE)

> **把云端飘着的 Gemini 拉回 Mac 本地重力场** —— 集哈希校验原子补丁、突破 25 秒超时的持久化 PTY 终端池、`<1ms` 本地与远程 HTTP/SSE MCP 聚合总机与长对话防掉线双通道于一体的 **~7 MB 零依赖 Go 单文件引擎**。

<p align="center">
  <img src="./assets/terminal-demo.zh-CN.svg" width="100%" alt="gemini-gravity macOS 终端动态演示：亚毫秒级本地与远程 MCP 总机、突破 25 秒超时持久化真终端、SHA-256 文件指纹原子补丁与秒级快照回滚">
</p>

**Gemini for macOS** 原生开放了本地 `stdio` MCP 通道，但真正拿它写代码、跑构建、调本地工具链时，很快就会撞上五堵墙：**App 沙盒权限报错（`Operation not permitted` / `status 126`）**、**约 25 秒单次调用硬超时掐断编译测试**、**超长对话触发上下文压缩后自定义 MCP 直接掉线**、**挂载多个 Node/Python MCP 冷启动慢且常驻吃内存**，以及**整文件盲写容易改坏代码**。

**`gemini-gravity`** 用一个无需任何运行时依赖的原生 Go 二进制 + `launchd` 用户态宿主守护进程一次性打通全部痛点 —— 无需公网隧道、无需 Docker、无需折腾权限弹窗。

## 30 秒快速上手

### 方式一：Homebrew 一键安装（推荐，无需安装 Go）

```bash
brew tap zerovane/tap && (brew trust zerovane/tap 2>/dev/null || true)
brew install zerovane/tap/gemini-gravity && brew services start gemini-gravity
```

### 方式二：源码一键编译安装（需 Go 1.23+）

```bash
git clone https://github.com/zerovane/gemini-gravity.git
cd gemini-gravity
./scripts/install.sh
```

### 方式三：下载免依赖预编译包（无需安装 Go）

1. 前往 **[Releases](../../releases/latest)** 下载 `gemini-gravity-<版本>-darwin-arm64.tar.gz`（Apple Silicon）或 `amd64`（Intel）并解压。
2. 双击运行 **`Install-Gemini-Gravity.command`**（或在终端执行）。脚本会自动安装 `~/.local/bin/gemini-gravity`（及短命令 `ggrav`）、完成 TCC 稳定签名、拉起 `launchd` 常驻守护进程（内置纯本地可视化控制台，可随时执行 `ggrav ui` 或双击 **`Open-Gravity-Console.command`** 查看）并输出 `doctor` 自检报告。

### 接入 Gemini for macOS（只需两步）

1. **Gemini 设置 → 连接器 → 自定义关联应用 → 本地 MCP**
   - **Name**：`gemini-gravity`
   - **Command**（Homebrew Apple Silicon）：`/opt/homebrew/opt/gemini-gravity/bin/gemini-gravity --transport stdio`（Intel 芯片 Homebrew 为 `/usr/local/opt/gemini-gravity/bin/gemini-gravity --transport stdio`；源码脚本或预编译包安装为 `~/.local/bin/gemini-gravity --transport stdio`）
2. **Gemini 设置 → Skills** → 导入 `SKILL.md`（Homebrew 安装位于 `/opt/homebrew/opt/gemini-gravity/share/gemini-gravity/skills/gemini-gravity/SKILL.md`；源码或预编译包位于 `skills/gemini-gravity/SKILL.md`），启用 **高密度探索 → 方案确认 → 多文件事务补丁 → 终端脱水验证（含跨轮断点防失忆）** 工作流。

## 接入前后对比

| Gemini for macOS 真实痛点 | 直接挂载普通 MCP / 关联文件夹 | 接入 `gemini-gravity` 后 |
| :--- | :--- | :--- |
| **macOS 沙盒受限（`status 126`）** | 子进程继承客户端沙盒限制，读写项目或调本地 CLI 频繁报权限错误 | 沙盒内极薄 `stdio` 转发器桥接沙盒外 `launchd` 守护进程；自动使用本机开发证书签名固定标识符，目录授权一次后升级重编译不再反复弹窗 |
| **~25 秒超时与频繁轮询** | `go test`、前端打包超 25 秒直接报错中断；短窗口轮询白白浪费单轮步数 | `18s` 宽同步窗口（`23s` 慢车道）让绝大多数编译一步跑完；超长任务转后台常驻 PTY，`term_wait`（20–21s）自动透出活跃子进程 `PID / CPU / 内存 / 命令` |
| **单轮步数墙与 Compact 失忆** | 单轮连续调用 ~25 步易触顶中断；长对话压缩后不仅自定义 MCP 掉线还会丢失进度 | 第 18 步自动注入水位预警，`checkpoint_note` 落盘本地断点账本并在下一轮第 1 步自动恢复记忆，配合 `0700` FIFO 副通道零外部 API Token 接力 |
| **本地与远程 MCP 割裂且繁琐** | 挂多个 Node/Python MCP 冷启动慢，每次先搜再查 Schema 多耗一步 | 软链复用 `~/.claude.json`：300+ 本地与远程 HTTP/SSE 工具 `<1ms` 秒搜，匹配 `<=5` 个自动内联 `inputSchema`，自动跟随 Mac 系统代理 |
| **串行读写改测耗尽步数** | 搜索后再读一遍拿指纹、逐个文件修改、改完再单跑测试，十几个步数瞬间耗尽 | `fs_search` 直出指纹，`fs_read` 单步批读 20 文件，`writer_patch` 支持跨文件原子事务（`files_json`）+ 同一步内联 `verify_cmd`（失败自动回滚） |
| **刷屏日志加速压缩与黑盒状态** | 几百行通过日志与进度条飞速撑爆上下文窗口；后台运行状态缺乏直观面板 | 智能日志脱水自动折叠成功刷屏行（100% 保留告警与失败报错块）；内置 `ggrav ui` 常驻本机回环纯本地实时审计与配置控制台 |

## 三个立竿见影的高频场景

### 1. 5 秒零成本复用 Claude Code / Cursor 现有全部本地与远程 MCP

如果你本机已经配好了 `~/.claude.json`（或其他兼容 `mcpServers` 的配置文件），一行软链即可全部接管：

```bash
ln -sf ~/.claude.json ~/.gemini-gravity/mcp.json
ggrav call hub_list '{"refresh":true}'
```

- **`<1ms` 零冷启动检索**：工具清单缓存于本地磁盘，即便聚合了 **8 个服务、270+ 个工具**，`hub_list` 也会自动折叠为紧凑摘要并支持 `query` 关键词秒搜，不消耗成千上万的 Schema Token。
- **本地与云端远程协议通吃**：同时支持本地 `stdio`、新版 Streamable HTTP（如 GitHub 官方远程 MCP）与传统 SSE 协议，自动识别协议、跟随 Mac 系统代理（`scutil --proxy`）、在 `launchd` 下自动继承终端环境变量并支持会话过期自愈。
- **全自动连接与进程生命周期**：用到哪个服务才按需连接；下游进程意外退出自动重拉起；空闲超时（默认 10 分钟）按 `-PGID` 整组清理或释放远端会话，绝不留僵尸进程。

### 2. 长编译、常驻开发服与网络卡死一眼看穿

18 秒内（最高可设 20 秒）结束的编译测试单步直接返回并自动完成刷屏日志脱水；超长任务无缝升级为后台持久 PTY 会话：

```text
session_id: pty_4 | status: running | exit_code: 0 | cursor: 1420
(promoted to async background PTY — call term_wait with session_id and cursor to continue)
```

遇到长时间无输出（例如走代理传大包卡死或重型编译），`term_wait` 超时会自动附上当前会话进程树的叶子子进程快照，1 轮就能分清是在密集计算还是网络挂起：

```text
session_id: pty_4 | status: running | exit_code: 0 | cursor: 1420
(no new output after 15s — active: pid=48210 cpu=0.2% mem=18.0MB elapsed=01:42 cmd="git-remote-https origin ...")
```

### 3. Hash 强校验多块原子补丁 + 秒级快照回滚

彻底告别「改一处坏三处」：每次修改强制核对 `fs_read` 返回的 12 位 `file_hash`，通过 `临时文件 -> fsync -> 保留原权限 -> 原子 rename` 落盘，支持 `edits_json` 单次修改多处不相邻代码并输出局部精准 Diff；不传 ID 调用 `writer_revert` 即可查看历史快照并随时一键回滚。

## 架构概览

```mermaid
flowchart TB
    G["Gemini for macOS (Local MCP + Custom Skill)"] -->|"主通道：并发 stdio JSON-RPC (零队头阻塞)"| S["gemini-gravity --transport stdio"]
    G -.->|"压缩降级副通道：沙盒 client:run_command"| F["/tmp/gemini-gravity-UID/ggrav call (0700 命名管道)"]
    S -->|"单长连接多路复用 Unix Socket (0600)"| D["gemini-gravity daemon (launchd 宿主守护进程)"]
    F -.->|"内核 FIFO 事件唤醒 (~1-2ms)"| D
    D --> P["安全策略与审计层 (软链解析白名单 / 高危命令拦截 / 10 MiB 自动轮转脱敏 audit.jsonl)"]
    P --> FS["代码探索与原子写入引擎 (tree / rg / read / Hash 校验补丁 / 快照回滚)"]
    P --> PTY["持久化 PTY 终端池 (2MB 环形缓冲 / PYTHONUNBUFFERED=1 / 静默子进程快照)"]
    P --> HUB["本地 stdio 与远程 HTTP/SSE MCP 聚合中心 (mcp.json / <1ms 缓存 / 系统代理穿透 / 空闲回收)"]
```

### Apple Silicon 实测资源开销

- **编译体积**：`~7 MB` 纯静态 Go 二进制（`CGO_ENABLED=0`，零外部依赖，内建完整 TLS/HTTP2 与 PTY 引擎）
- **`stdio` 转发器冷启动**：`< 10 ms`
- **快车道工具（`fs_tree` / `fs_read` / `hub_list`）**：`P99 < 20 ms`
- **原子补丁 + 快照（`writer_patch`）**：`P99 < 30 ms`
- **守护进程空闲占用**：`< 25 MB` 内存，`0%` CPU（纯内核 Socket / FIFO 事件阻塞唤醒）

## 为什么坚持只暴露 12 个扁平工具？

一次性把上百个嵌套 JSON Schema 塞给模型，既拖慢首字延迟、降低选工具准确率，又会成倍加速触发长对话压缩。`gemini-gravity` 将顶层工具严格收敛在 **12 个正交的扁平工具**，把无限扩展的下游生态统一收口在 `hub_*` 三件套之后：

| 工具名 | 车道 | 权限提示 | 功能说明 |
| :--- | :--- | :--- | :--- |
| `fs_tree` | Fast | 只读 | 输出跳过 `.git`、`node_modules` 与构建产物的紧凑目录树（含 5 秒缓存） |
| `fs_search` | Slow | 只读 | 高速代码检索（支持 `context_lines`），同时直接输出匹配文件的 `file_hash`，省去额外读取步数 |
| `fs_read` | Fast | 只读 | 单文件或 `paths_json` 多文件（最多 20 个）单步批量读取并返回 `file_hash` |
| `git_status_diff` | Fast | 只读 | 查看 `git status --short` 及全局统计（`stat_only`）、单文件（`target`）或 `--cached` Diff |
| `writer_patch` | Fast/Slow | 写入 | 单文件或跨文件原子事务补丁（`files_json`），支持同一步内跑 `verify_cmd`（失败自动回滚）与保存断点 |
| `writer_revert` | Fast | 写入 | 按 `snapshot_id` 一键回滚单文件或批量事务；支持保存、查看与清除抗 Compact 失忆的跨轮断点账本 |
| `term_run` | Slow | 执行 | `120x40` macOS PTY 执行命令（默认同步窗口 18 秒、上限 20 秒），退出自动对刷屏日志做智能脱水 |
| `term_wait` | Slow | 只读 | 按 `cursor` 增量等待输出（默认 20 秒、上限 21 秒；静默超时附带子进程诊断，退出自动日志脱水） |
| `term_input` | Fast | 执行 | 向活跃 PTY 发送标准输入、`CTRL_C` 或 `STOP`（按 `-PGID` 整组清理不留孤儿进程） |
| `hub_list` | Fast | 只读 | `<1ms` 搜索本地 `stdio` 与远程 HTTP/SSE 工具；匹配 `<=5` 个工具时自动内联 `inputSchema` |
| `hub_schema` | Fast | 只读 | 按需查看指定 `server.tool` 的完整入参 JSON Schema |
| `hub_call` | Slow | 执行 | 调用下游本地或远程 MCP 工具（入参校验失败时自动附带缓存的 `inputSchema`，省去反查步数） |

## 免重启热加载配置与 CLI

运行期数据位于 `~/.gemini-gravity/`（权限 `0700`）。**`config.json` 与 `mcp.json`（含软链目标）均支持保存即自动热重载**，无需手动重启服务：

- **`~/.gemini-gravity/config.json`**：配置 `allowed_roots`（默认放行 `~/Documents` 与 `~/Projects`）、敏感路径黑名单、高危命令拦截正则及超时预算。
- **`~/.gemini-gravity/mcp.json`**：兼容标准 `mcpServers` 格式挂载任意本地 `stdio` MCP：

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
ggrav ui                                       # 打开 127.0.0.1 常驻本地可视化实时日志与配置控制台
ggrav logs -f                                  # 终端实时追踪工具调用流、耗时与批处理节省步数
ggrav doctor                                   # 一键自检 Socket、FIFO 副通道、白名单目录与下游 MCP 状态
ggrav status                                   # 查看守护进程版本、运行时长、活跃 PTY 与运行中 MCP 数
ggrav tools                                    # 列出全部 12 个内置工具说明
ggrav call fs_tree '{"path":"~/Documents"}'    # 命令行直调或沙盒压缩降级调用任意工具
ggrav reload                                   # 强制立即重载配置并刷新 MCP 缓存
ggrav uninstall                                # 卸载守护进程与二进制（加 --purge 一并清空 ~/.gemini-gravity）
```

## 默认纵深安全模型

- **软链穿透白名单校验**：所有路径先经 `EvalSymlinks` 解析真实物理路径再核对 `allowed_roots`，主通道与 FIFO 副通道执行完全一致的策略。
- **敏感凭证默认屏蔽**：默认拒绝读写 `.env*`、`.ssh`、`.aws`、`.gnupg`、`*.pem`、`*.key`、`id_rsa`、`id_ed25519`。
- **高危命令硬拦截**：策略层直接拦截 `sudo`、`rm -rf /`、`git push --force`、`curl | sh`、`mkfs` 等破坏性指令。
- **`/tmp` 副通道防劫持加固**：`/tmp/gemini-gravity-<uid>` 强制执行 `Lstat` 非软链校验、当前 `UID` 归属核验与 `0700` 权限锁死（对齐 `tmux` 安全模型），每 30 秒自动巡检自愈。
- **自动轮转脱敏审计**：所有调用记录至 `~/.gemini-gravity/logs/audit.jsonl`（满 `10 MiB` 自动单备份轮转），自动掩码 Bearer Token、API Key、GitHub PAT（`ghp_*` / `github_pat_*`）及 URL Basic Auth 密码。

## 社区与致谢

感谢 [LINUX DO](https://linux.do/) 社区佬友的交流反馈与开源支持。

## 开源协议与免责声明

本项目基于 [MIT License](./LICENSE) 开源。

`gemini-gravity` 为独立的社区开源项目，与 Google LLC 不存在隶属、赞助或官方背书关系。Gemini 与 macOS 均为各自权利人的商标。
