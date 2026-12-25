# Knowledge Graph

本地优先的个人知识图谱、原子记忆系统与本地管控面 —— 基于 **Obsidian Vault (Markdown 唯一信源) + Pure-Go 单二进制核心 (`bin/kg-go`) + React 19 Web 面板 (`web/dist/`) + 独立 ML Sidecar (`ml-sidecar/`)** 构建。

## 核心架构

```text
┌────────────────────────────────────────────────────────────────────────────┐
│                     本机 Mac（Pure Go + React SPA，零本地 Python）           │
│                                                                            │
│  Obsidian Vault (Markdown + YAML frontmatter — 唯一信源)                    │
│        │                                                                   │
│        ▼                                                                   │
│  bin/kg-go（CGO_ENABLED=0 单二进制，4 个直接依赖，~47 MB）                    │
│   ├── 检索与索引：gse 分词 + SQLite FTS5 + 向量 RRF 混合检索 (`vault.db`)     │
│   ├── 原子记忆：三层 L0/L1/L2 + 信任边界隔离 + 队列 Worker + Dreaming       │
│   ├── 本地管控面：5 并发采集器 + 规则引擎 + 事故自愈 + 简报 (`state.db`)     │
│   ├── 双 Profile MCP：只读 `kg` + 受控 `kg-memory` + UDS 守护复用           │
│   ├── Web HTTP/SSE 服务：`kg serve` + 全局 local_guard + `web/dist/` SPA   │
│   └── 运维工具：`query` / `sync` / `lint` / `remind` / `radar` / `eval`    │
│        │                                                                   │
│        │ HTTP JSON (127.0.0.1:8790, 60s 熔断降级)                           │
└────────┼───────────────────────────────────────────────────────────────────┘
         ▼
┌────────────────────────────────────────────────────────────────────────────┐
│                远端推理节点 mac-air（独立隔离 `ml-sidecar/`）                │
│  ml-sidecar/server.py (FastAPI + PyTorch MPS)                              │
│  Qwen/Qwen3-Embedding-0.6B (/embed) + BAAI/bge-reranker-v2-m3 (/rerank)    │
└────────────────────────────────────────────────────────────────────────────┘
```

## 技术栈

| 层 | 选型 | 说明 |
|---|---|---|
| 知识源文件 | **Obsidian Vault** (`00-Index/` .. `11-Experiments/`) | Markdown + YAML frontmatter，人类可读、可随时重建索引 |
| 核心引擎 & CLI | **Go (`go/`)**，`CGO_ENABLED=0` | 16 个包，仅 4 个直接依赖 (`cobra`, `modernc.org/sqlite`, `gse`, `yaml.v3`)，零 CGo |
| 本地存储 | **SQLite WAL** (`vault.db`, `memory.db`, `state.db`, `chat.db`) | 生命周期隔离、RO/RW 分离连接池、原子替换 |
| Web 面板 | **React 19 + TypeScript + Vite (`web/`)** | 构建至 `web/dist/`，路由级懒加载，由 `bin/kg-go serve` 托管 |
| 向量 / 重排服务 | **独立 `ml-sidecar/`**（部署于 `mac-air:8790`） | 仅 218 行 FastAPI 胶水，与主仓零代码耦合，断连时自动降级纯 BM25 |
| 自动沉淀 | **agent-autoloop Skills (`integrations/autoloop/skills/`)** | `kg-distill`（会话沉淀）、`kg-daily`（每日简报）、`kg-retro`（事故复盘） |

## 项目结构

```text
.
├── go/                         # Pure-Go 单二进制核心（16 包，CGO_ENABLED=0）
│   ├── cmd/kg/                 # Cobra CLI（serve/mcp/plane/memory/index/capture/brief/ask/query/sync/lint/remind/radar/eval）
│   └── internal/
│       ├── core/               # 零内部依赖叶层（配置、脱敏、向量、SQLite、Frontmatter、gse 分词）
│       ├── store/              # SQLite WAL 存储层（vault / memory / plane）
│       ├── retrieval/          # 混合检索、mac-air:8790 60s 熔断客户端、增量索引器
│       ├── memory/             # 原子记忆服务、后台 Worker、Dreaming 归并与 Skill 草案
│       ├── plane/              # 5 并发采集器、规则引擎、通知、周报、压缩
│       ├── mcp/                # 双 Profile MCP（readonly / memory）、UDS 守护复用、SessionStart brief
│       ├── capture/            # Claude / Codex / AGY / Orca AGY 会话扫描与日报资料收集
│       ├── ask/                # Anthropic / OpenAI SSE RAG 问答
│       ├── server/             # 本地 HTTP/SSE API + 全局 local_guard + web/dist 静态托管
│       ├── lint/               # Vault Schema、链接与敏感词校验
│       ├── ops/                # 复习提醒（remind）与周度知识雷达（radar）
│       ├── eval/               # 离线检索评测（Hit@1 / Recall@5 / Recall@10 / MRR@10 / p50 / p95）
│       └── archtest/           # 5 项 AST 架构边界强制门禁
├── web/                        # React 19 + TS + Vite Web 控制台（产物输出至 web/dist/）
│   ├── src/                    # 26 个活跃视图模块（管控面、知识库、专题阅读器、原子记忆、评测标注等）
│   ├── scripts/arch-check.mjs  # 8 项前端架构门禁
│   └── tests/                  # 21 项前端路由与行为单测
├── ml-sidecar/                 # 独立隔离的模型推理服务（仅部署于 mac-air:8790）
├── scripts/
│   ├── build-go.sh             # CGO_ENABLED=0 构建 bin/kg-go
│   └── cutover-go.sh           # 本机 MCP / Hooks / autoloop / LaunchAgents 切换与回滚工具
├── integrations/
│   ├── autoloop/skills/        # kg-distill / kg-daily / kg-retro 自动化技能
│   └── mcp/                    # Claude / Codex / AGY MCP 与会话钩子配置示例
├── docs/                       # 架构治理台账（GOVERNANCE.md）、知识规范与运维文档
└── *.yaml.example / *.json.example  # 各项配置文件模板
```

## 快速构建与验证

### 1. 构建 Go 二进制 (`bin/kg-go`)

```bash
./scripts/build-go.sh
./bin/kg-go version --json
```

测试（16 个 Go 包，零 CGo）：

```bash
cd go && CGO_ENABLED=0 go build ./... && CGO_ENABLED=0 go vet ./... && CGO_ENABLED=0 go test -count=1 ./...
```

### 2. 构建与校验 Web 前端 (`web/dist/`)

```bash
cd web && npm ci && npm run typecheck && npm run arch-check && npm test && npm run build
```

### 3. 启动本地 Web 服务与 MCP

```bash
# 启动本地 Web UI + HTTP/SSE API（默认监听 127.0.0.1:8765，自动托管 web/dist/）
./bin/kg-go serve

# 启动只读 MCP（通过共享 UDS 守护多会话复用）
./bin/kg-go mcp serve

# 启动受控写入 MCP（独立 opt-in）
./bin/kg-go mcp serve --profile memory
```

## 常用 CLI 命令

| 命令 | 功能 | 示例 |
|------|------|------|
| `bin/kg-go query <q>` | 混合检索知识库（`bm25`/`vector`/`hybrid`/`hybrid-rerank`） | `./bin/kg-go query "Raft 选举机制" --top-k 5 --json` |
| `bin/kg-go ask <q>` | 基于知识库的流式 RAG 问答 | `./bin/kg-go ask "SQLite WAL 为什么需要 checkpoint" --no-fallback` |
| `bin/kg-go sync` | 增量同步 Markdown 条目与 `entry_links` 到 `vault.db` | `./bin/kg-go sync`（全量重建加 `--full`） |
| `bin/kg-go index status` | 查看 `vault.db` 索引状态与待同步变更 | `./bin/kg-go index status` |
| `bin/kg-go lint` | 校验 frontmatter 规范、断链、重复 ID 与敏感词 | `./bin/kg-go lint --json` |
| `bin/kg-go remind` | 优先级排序的待复习提醒（支持 `--notify` 桌面通知） | `./bin/kg-go remind --dry-run --limit 10` |
| `bin/kg-go radar` | 近 N 天活跃度、知识域强度、项目进展与管控面周报 | `./bin/kg-go radar --days 7 --dry-run` |
| `bin/kg-go eval retrieval` | 运行 `.kg/eval/retrieval.jsonl` 离线检索评测 | `./bin/kg-go eval retrieval --mode all` |
| `bin/kg-go memory <subcmd>` | 原子记忆管理（`status`/`add`/`propose`/`review`/`confirm`/`recall`/`worker`/`dream`） | `./bin/kg-go memory status` |
| `bin/kg-go plane <subcmd>` | 本地管控面采集、规则评估、告警通知与数据库压缩 | `./bin/kg-go plane report --days 7` |
| `bin/kg-go capture scan` | 扫描允许目录的 Agent 会话生成脱敏摘录批次 | `./bin/kg-go capture status` |
| `bin/kg-go brief collect` | 汇总当日批次、项目、实验与管控面资料供日报生成 | `./bin/kg-go brief collect` |
| `bin/kg-go mcp brief` | 生成会话启动时的预算化 L0 记忆与项目简报 | `./bin/kg-go mcp brief --harness claude` |
| `bin/kg-go prompt-hints` | 极速本地 `UserPromptSubmit` 标题提示钩子 | `./bin/kg-go prompt-hints` |

## 架构治理与 CI 门禁

所有架构边界、ADR 演进记录（ADR-001 至 ADR-008）与零停机切换手册维护在 [`docs/architecture/GOVERNANCE.md`](docs/architecture/GOVERNANCE.md)。`.github/workflows/ci.yml` 强制执行三项门禁：

1. **Go Core (`go`)**：`CGO_ENABLED=0 go build ./...` + `go vet ./...` + `go test -count=1 ./...`（含 5 项 AST 边界测试）。
2. **Web (`web`)**：`typecheck` + `arch-check`（8 项架构规则）+ 21 项单测 + `vite build`（校验 `web/dist/index.html`）。
3. **ML Sidecar & Shell Scripts (`sidecar-and-scripts`)**：`python3 -m py_compile ml-sidecar/server.py` + `bash -n` 校验构建/切流/钩子脚本。

## 许可

MIT
