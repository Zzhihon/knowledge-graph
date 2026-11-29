# MCP 与会话钩子示例

按需合并对应示例到客户端配置，保留已有设置，并将 `/path/to/knowledge-graph` 换成本地安装目录。
使用原子记忆与分域隔离前，先复制仓库根目录的 `boundaries.yaml.example` 到 `<vault>/.kg/memory/boundaries.yaml` 并按本机目录配置信任边界。

| 客户端 | 示例 | 用途 |
| --- | --- | --- |
| Antigravity | `agy-mcp-config.json.example` | 注册只读 `kg` MCP 服务 |
| Antigravity | `agy-hooks.json.example` | 会话开始时注入预算化 L0 记忆与项目简报 |
| Codex | `codex-config.toml.example`、`codex-hooks.json.example` | 注册只读服务、注入 L0 简报 |
| Claude Code | `claude-hooks.json.example` | 注入 L0 简报和相关知识标题提示 |
| 通用（独立启用） | `kg-memory-mcp.json.example` | 独立注册受控写入口 `kg-memory`（`--profile memory`） |

## 双 MCP 安全边界

- **`kg`（默认 `--profile readonly`）**：10 个纯只读工具（含 `memory_recall` / `memory_read` / `session_search`），SQLite 引擎级只读打开（`mode=ro` + `PRAGMA query_only=ON`），不修改任何库文件。
- **`kg-memory`（独立 opt-in `--profile memory`）**：仅暴露 `memory_propose`（永远写入待审 `candidate` / `L1`，不自动生效、不进 L0，命中敏感词直接拒写）与 `memory_forget`（30 天可逆隐藏，不可跨边界）。生效确认与永久删除仅在 CLI（`kg memory confirm/add/correct/forget/restore`）完成。
- 强烈建议在宿主配置中对 `kg-memory` 工具开启人工确认（如 Claude Code `permissions.ask` 覆盖 `mcp__kg-memory__*`，Codex 勿对其启用无确认自动批准），并可通过 `--cwd` 或环境变量 `KG_WORKSPACE_CWD` 将进程锁定到单一工作区信任边界。

提示钩子会将提示词发送给 `KG_API_URL` 的 `/api/typeahead` 接口。默认仅访问本机 `http://127.0.0.1:8765`；如需覆盖，只配置可信的知识库接口。
