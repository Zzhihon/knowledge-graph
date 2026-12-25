# Knowledge Graph 架构治理台账（Governance Ledger）

> 本文档记录 `knowledge-graph` 仓库的架构边界、关键架构决策（ADR）、Pure-Go 收敛最终指标、零停机切换手册，配合 `go/internal/archtest/arch_test.go`、`web/scripts/arch-check.mjs` 与 `.github/workflows/ci.yml` 持续防止架构退化。

---

## 1. 架构与依赖拓扑总览

### 1.1 Pure-Go 目标分层（严格有向无环图 DAG）

```text
Go 单二进制核心 (`go/`, CGO_ENABLED=0, bin/kg-go, 16 个包, 仅 4 个直接依赖):
  Layer 0 — 零内部依赖叶层 (`go/internal/core/`)
    └── config / redact / vectors / sqlite (OpenRW+OpenRO) / frontmatter / tokenize (gse)
  Layer 1 — 字节级兼容 SQLite WAL 存储层 (`go/internal/store/{plane,vault,memory}/`, 仅依赖 core)
    ├── state.db   (v1: resource / signal 按小时桶加权合并 / incident)
    ├── vault.db   (v0: chunks+FTS5 / artifacts+FTS5 / 冻结 entry_links)
    └── memory.db  (v3: memory_item+FTS5 / origin / tombstone / event / job / session_digest+FTS5)
  Layer 2 — 业务域、编排与独立工具层 (仅依赖 core + store)
    ├── go/internal/mcp/       (G1: 双 Profile MCP + UDS 守护复用 + brief + prompt-hints)
    ├── go/internal/plane/     (G2: 5 并发采集器 + 规则引擎 + notify + report + compact)
    ├── go/internal/retrieval/ (G3: 混合检索 + mac-air:8790 60s 熔断客户端 + 增量索引器)
    ├── go/internal/capture/   (G3: Claude/Codex/AGY CLI/Orca AGY 会话扫描 + 日报采集)
    ├── go/internal/ask/       (G3: Anthropic/OpenAI SSE 问答 + 回环免代理传输)
    ├── go/internal/memory/    (G4: 原子记忆服务 + 租约队列 Worker + Dreaming 归并 + 脱敏 Skill 草案)
    ├── go/internal/lint/      (R1: Vault frontmatter / 断链 / 重复 ID / 敏感词校验)
    ├── go/internal/ops/       (R1: 优先级复习提醒 remind + 周度知识雷达 radar + osascript 通知)
    └── go/internal/eval/      (R1: .kg/eval/retrieval.jsonl 离线检索评测 Hit@1/Recall@5/10/MRR@10/p50/p95)
  Layer 3 — 交付入口 (`go/cmd/kg/` + `go/internal/server/`)
    ├── Cobra 单二进制 CLI (`serve`, `mcp`, `prompt-hints`, `plane`, `memory`, `index`, `capture`, `brief`, `ask`, `query`, `sync`, `lint`, `remind`, `radar`, `eval`, `version`)
    └── HTTP/SSE API (`kg serve`: RO/RW 独立连接池 + 全局 local_guard + 安全 /vault-assets/ + `web/dist/` 托管)

Web 前端 (`web/`, React 19 + TS + Vite -> `web/dist/`):
  ├── 26 个活跃视图模块 / 64 源码文件 (~13.5K LOC, 主包 276.4 kB / 86.2 kB gz, 产物 3.4M)
  └── 100% 绑定原生 Go API，零 501 历史死视图 / 死弹窗 / 孤立模块

独立远端 ML Sidecar (`ml-sidecar/`, 仅部署于 mac-air:8790):
  ├── `ml-sidecar/server.py` (218 LOC，零主仓导入，HTTP `/health` `/embed` `/rerank`)
  ├── `ml-sidecar/pyproject.toml` (仅 fastapi / uvicorn / numpy / sentence-transformers)
  └── 承载 `Qwen/Qwen3-Embedding-0.6B` + `BAAI/bge-reranker-v2-m3` (PyTorch MPS)，本机经 Tailscale 桥接 `127.0.0.1:8790`，断连 60s 熔断降级纯 BM25
```

### 1.2 三项自动化强制门禁 (`.github/workflows/ci.yml`)

| 门禁 Job | 检查范围 | 现状 |
|---|---|---|
| **Go Core (`go`)** | `CGO_ENABLED=0 go build ./...`、`go vet ./...`、`go test -count=1 ./...`；`go/internal/archtest/arch_test.go` 5 项 AST 边界测试（禁 `"C"` / `mattn/go-sqlite3`、`core` 纯叶、`store/*` 仅依赖 `core`、`mcp` 永不依赖 `server`、`lint`/`ops`/`eval` 独立于 `server`/`mcp`） | **16/16 Go 包全绿（5/5 AST 门禁 PASS）** |
| **Web (`web`)** | `npm ci`、`npm run typecheck`、`npm run arch-check`（8 项规则：0 跨 view 导入、0 孤立 view/component/hook、0 `src/api/` 外裸 `fetch(`、0 `Markdown.tsx` 外裸 `react-markdown`、单 view ≤ 750 行、0 死 501 路由字符串、`vite.config.ts` `outDir` 必须位于 `web/` 内）、`npm test`、`npm run build` + 校验 `web/dist/index.html` | **0 违规 / 21/21 单测 PASS / 产物 3.4M** |
| **ML Sidecar & Scripts (`sidecar-and-scripts`)** | `python3 -m py_compile ml-sidecar/server.py`、`bash -n scripts/build-go.sh scripts/cutover-go.sh .claude/hooks/kg-algo-auto-load.sh` | **PASS** |

---

## 2. 架构决策记录（ADRs）

- **ADR-001**：统一 SQLite WAL 为唯一本地持久化引擎（`.kg/index/vault.db`、`.kg/memory/memory.db`、`.kg/plane/state.db` 生命周期隔离）。
- **ADR-002**：零依赖叶模块 `go/internal/core/redact.go` 统一敏感检测与脱敏，打断历史循环依赖。
- **ADR-003**：100% `/api/*` 路由全局启用 `local_guard`（`go/internal/server/guard.go`：回环 `Host`/`RemoteAddr` + 变更同源校验 + JSON `Content-Type`，放行无 body `DELETE`/`*/cancel`）。
- **ADR-004**：统一包边界并收敛历史 Study/RSS 工具（最终于 ADR-008 完成彻底裁剪）。
- **ADR-005**：`state.db` 按小时桶稳态心跳合并（`samples` 精确加权，忽略易变采集字段，削减 >93% 写入）、默认过滤第三方噪声 launchd、安全事务外 `VACUUM`。
- **ADR-006**：单一 SQLite `vault.db` + 冻结 `entry_links(src, dst, kind)` + `git log` 演化历史，彻底淘汰 Weaviate / SurrealDB / LanceDB / `bm25s` / `openai`。
- **ADR-007**：采纳 **Go 单二进制核心 + 独立 `mac-air:8790` ML Sidecar**，通过共享 SQLite WAL 与 Strangler-Fig 实现零停机渐进切流（G0–G4）。
- **ADR-008（Pure-Go Root Convergence & Legacy Python Retirement）**：
  - 在 G4（`go/internal/memory/`）和 R1（`query`/`sync`/`lint`/`remind`/`radar`/`eval` + 原生 `/api/eval/*` + `POST /api/memory/dream/run` + 独立 `ml-sidecar/`）全部上线，以及 R2（裁剪 Web 16 个已停摆 9 个月且后端全 501 的旧 Study/RSS/Ingest/Export 视图并将 Vite 产物迁至 `web/dist/`）合入后，彻底退役主仓全部旧 Python 代码（`agents/`、`kg/`、`tests/`、`benchmarks/`、`sc/`、`pyproject.toml`、`uv.lock`、`feeds.yaml.example`、11 个旧脚本、2 个 Python 集成脚本）。
  - 本机运行态零 Python、零 `.venv` 依赖，结构性杜绝旧钩子/MCP 意外拉起 Python 进程；`mac-air:8790` 保留 218 行零耦合 `ml-sidecar/server.py` 以 0 向量漂移、0 索引重建继续提供 `Qwen3-Embedding-0.6B` 与 `bge-reranker-v2-m3` 推理服务，未来可独立替换推理运行时。

---

## 3. 已完成交付与最终收敛指标

### 3.1 里程碑总览

| 阶段 | 核心交付 | 验证基线 (`mac-air` + 本机实测) | 状态 |
|---|---|---|---|
| **Stage 0 · 架构止血 & 知识库清洗** | 消除循环依赖、全局 `local_guard`、小时桶 coalescing、单 SQLite `vault.db` + `entry_links`、Web 路由懒加载与拆分、2,216 篇笔记全量清洗 | Web 主包 927 kB → 294.6 kB；0 YAML 错 / 0 重复 ID / 0 敏感泄漏 | **已完成** |
| **Go G0–G4 · 核心全量迁移** | G0 核心/3 Store → G1 双 Profile MCP + UDS 守护 + `brief` + `prompt-hints` → G2 5 并发采集器/规则/自愈 → G3 `kg serve` + 混合检索 + 捕获 + Ask SSE → G4 `kg memory` 完整 Worker / Dreaming / CLI + BM25-first RRF 优化 | `mac-air` `CGO_ENABLED=0` 全绿；12/12 autoloop、Claude/Codex/AGY MCP & Hooks、`kg-web.plist` 全量切至 `bin/kg-go` | **已完成** |
| **R1 · 最后工具吸收 & Sidecar 隔离** | Go 原生实现 `query`/`sync`/`lint`/`remind`（修复 1,154 告警疲劳）/`radar`（修复 `共 0 条目`）/`eval retrieval` + `/api/eval/*` + `POST /api/memory/dream/run`；抽离独立 `ml-sidecar/`；`cutover-go.sh --apply-launchagents` | `mac-air` **16/16 Go 包全绿**；`ml-sidecar` `py_compile` PASS | **已完成** |
| **R2 · Web 死视图裁剪 & `web/dist` 解耦** | 删除 16 个 501 旧 Study/RSS/Ingest/Export 视图/弹窗/Hooks（净减 5,652 LOC），保留 `SeriesView`/`DashboardView`/`EvalLabelView` 及全部 Vault Markdown；Vite 产物迁至 `web/dist/`；新增 `arch-check` Rules 6–8 | `mac-air` `typecheck` + `arch-check` (0 违规) + **21/21 单测** + `build` (**3.4M**，主包 **276.4 kB / 86.2 kB gz**) | **已完成** |
| **R3 · 主仓 Python 彻底退役** | 删除 **274 个文件 / 71,859 行** 遗留 Python、旧测试与历史脚本；移除根 `pyproject.toml`/`uv.lock`/`feeds.yaml.example`；CI 收敛为 Go + Web + Sidecar 3 Job；更新 MCP 示例、Hooks、Skills 与全部核心文档；切换 `com.kg.{review-reminder,weekly-radar}.plist` 并清理失效 RSS cron | 主仓根目录 0 Python 文件（仅隔离 `ml-sidecar/server.py` 218 LOC）；全量 Go+Web+Sidecar CI 绿灯 | **已完成** |

### 3.2 Pure-Go 收敛前后量化对比

| 指标 | 收敛前（Python + Go 双栈） | Pure-Go 终态 | 变化 |
|---|---:|---:|---|
| 仓库跟踪 Python 文件 / LOC | 258 文件 / 66,436 LOC（加锁文件/脚本共删 274 文件 / 71,859 行） | **1 文件 / 218 LOC**（隔离于 `ml-sidecar/server.py`） | **−99.7% Python LOC** |
| 根仓 Python 构建文件 | `pyproject.toml` + `uv.lock` | **0** | 根仓彻底去 Python 化 |
| Go 核心体量 (`go/`) | 79 文件 / 50,397 LOC（G0–G3） | **107 文件 / ~65.7K LOC**（16 包，4 直接依赖，`CGO_ENABLED=0`） | 唯一核心真相源 |
| Web 前端体量 (`web/src/`) | 80 文件 / 19,465 LOC / 产物 3.6M (`agents/static/`) | **64 文件 / ~13.5K LOC / 产物 3.4M (`web/dist/`)** | **−5,652 死代码 LOC，0 个 501 入口** |
| CI 校验栈 | Python (863 pytest + ruff) + Go + Web | **Go (16 包) + Web (21 tests + 8 规则) + Sidecar/Shell** | 消除双栈重复测试税 |
| 裸 CLI 冷启动 (`version`) | `0.25s` / `54.9 MB` (`.venv/bin/kg`) | **`<10ms` / `12.3 MB`** (`bin/kg-go`) | **>25× 提速，4.5× 省内存** |
| MCP 多会话内存 | 每会话独立 Python (~78 MB × N) | **单 UDS 守护 (`.kg/run/mcp.sock` `0600`) + 薄 shim** | 收敛多会话内存膨胀 |
| Web 服务 `kg serve` RSS | ~60–120 MB (uvicorn) | **`~15 MB`**（RO/RW 分离池 + 全局 `local_guard`） | 轻量且零依赖 `.venv` |

---

## 4. 零停机切换与运维手册 (`scripts/cutover-go.sh`)

所有宿主配置改动前均自动备份至 `.kg/backups/`，支持随时查看状态与一键回滚：

```bash
# 查看全量切流状态（autoloop / MCP / Hooks / kg-web / LaunchAgents）
./scripts/cutover-go.sh --status

# 分层切换（支持先加 --dry-run 预演）
./scripts/cutover-go.sh --apply-tier1          # autoloop 核心规则 + SessionStart brief
./scripts/cutover-go.sh --apply-tier2          # Claude / Antigravity / Codex MCP & prompt-hints
./scripts/cutover-go.sh --apply-tier3          # kg-web.plist -> ./bin/kg-go serve
./scripts/cutover-go.sh --apply-g4             # kg-memory-worker / kg-memory-dream autoloop 规则
./scripts/cutover-go.sh --apply-launchagents   # com.kg.review-reminder.plist & com.kg.weekly-radar.plist

# 如需回滚
./scripts/cutover-go.sh --rollback
```

> **唯一保留的独立推理服务**：`mac-air` 上运行 `ml-sidecar/server.py`（独立 venv `/Users/echo/kg-models`，详见 `ml-sidecar/README.md`），本机通过 `local.kg-models-bridge.plist` 映射 `127.0.0.1:8790`。
