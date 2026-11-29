# MCP 与会话钩子示例

按需合并对应示例到客户端配置，保留已有设置，并将 `/path/to/knowledge-graph` 换成本地安装目录。

| 客户端 | 示例 | 用途 |
| --- | --- | --- |
| Antigravity | `agy-mcp-config.json.example` | 注册只读 `kg` MCP 服务 |
| Antigravity | `agy-hooks.json.example` | 会话开始时注入项目简报 |
| Codex | `codex-config.toml.example`、`codex-hooks.json.example` | 注册只读服务、注入项目简报 |
| Claude Code | `claude-hooks.json.example` | 注入项目简报和相关知识标题提示 |

`kg-memory` 是预留的独立配置名，不在示例中注册。只有单独选择启用后才应配置；这不改变现有 `kg` 服务的只读边界。

提示钩子会将提示词发送给 `KG_API_URL` 的 `/api/typeahead` 接口。默认仅访问本机 `http://127.0.0.1:8765`；如需覆盖，只配置可信的知识库接口。
