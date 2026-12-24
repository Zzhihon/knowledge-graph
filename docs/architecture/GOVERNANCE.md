# Knowledge Graph 架构治理台账（Governance Ledger）

> 本文档记录 `knowledge-graph` 仓库的架构边界、关键架构决策（ADR）、前后端与 Go 混合演进分波次完成状态、实测基准、零停机切换手册及待拍板产品决策，配合 `tests/test_architecture.py`、`web/scripts/arch-check.mjs`、`go/internal/archtest/arch_test.go` 与 `.github/workflows/ci.yml` 持续防止架构退化。

---

## 1. 架构与依赖拓扑总览

### 1.1 目标分层（严格有向无环图 DAG）

```text
Go 单二进制核心 (`go/`, CGO_ENABLED=0, bin/kg-go, ~46 MB 静态 arm64 二进制):
  Layer 0 — 零内部依赖叶层 (`go/internal/core/`)
    └── config / redact / vectors / sqlite (OpenRW+OpenRO) / frontmatter / tokenize (gse)
  Layer 1 — 字节级兼容 SQLite 存储层 (`go/internal/store/{plane,vault,memory}/`, 仅依赖 core)
    ├── state.db   (v1: resource / signal 按小时桶加权合并 / incident)
    ├── vault.db   (v0: chunks+FTS5 / artifacts+FTS5 / 冻结 entry_links)
    └── memory.db  (v3: memory_item+FTS5 / origin / tombstone / event / job / session_digest+FTS5)
  Layer 2 — 业务域与编排层 (仅依赖 core + store)
    ├── go/internal/mcp/       (G1: 双 Profile MCP + UDS 守护复用 + brief + prompt-hints)
    ├── go/internal/plane/     (G2: 5 并发采集器 + 规则引擎 + notify + report + compact)
    ├── go/internal/retrieval/ (G3: 混合检索 + mac-air:8790 60s 熔断客户端 + 增量索引器)
    ├── go/internal/capture/   (G3: Claude/Codex/AGY CLI/Orca AGY 会话扫描 + 日报采集)
    └── go/internal/ask/       (G3: Anthropic/OpenAI SSE 问答 + 回环免代理传输)
  Layer 3 — 交付入口 (`go/cmd/kg/` + `go/internal/server/`)
    ├── Cobra 单二进制 CLI (`mcp`, `prompt-hints`, `plane`, `serve`, `index`, `capture`, `brief`, `ask`)
    └── HTTP/SSE API (`kg serve`: RO/RW 独立连接池 + 全局 local_guard + 安全 /vault-assets/ + 可选 --legacy-upstream)

Python 保留边界 (`kg/` + `agents/`, uv.lock 83 包，无 Weaviate/SurrealDB/LanceDB/bm25s/openai):
  ├── `kg/retrieval/model_server.py` (71 LOC，常驻 mac-air:8790，承载 Qwen3-Embedding + bge-reranker-v2-m3)
  ├── `kg/memory/` worker / dreaming (Phase G4 迁入 Go 前由 `.venv/bin/kg` 定时运行)
  ├── `kg/eval/` 离线检索评测与回归基线
  └── 历史 Study/RSS/Interview/Course 工具（待产品拍板隔离或裁剪）
```

### 1.2 三栈自动化强制门禁 (`.github/workflows/ci.yml`)

| 门禁 | 检查范围 | 现状 |
|---|---|---|
| **Python AST + 路由门禁** (`tests/test_architecture.py`) | 0 循环依赖、0 生产→`kg.eval`、0 `mcp`→API/FastAPI、0 API→CLI、`kg/core` 纯叶、100% `/api/*` `local_guard`、禁导 `weaviate`/`surrealdb`/`lancedb`/`bm25s`/`openai` | **7/7 PASS**（全套 863 pytest PASS） |
| **Skill Proposal 契约** (`tests/test_skill_proposals_contract.py`) | `kg-distill/SKILL.md` JSON 示例实时校验 `ProposalBatch(extra="forbid")`（`batch_id`） | **PASS** |
| **Web 架构与构建门禁** (`web/scripts/arch-check.mjs`) | 0 跨 view 导入、0 孤立 view、0 `src/api/` 外裸 `fetch(`、0 `Markdown.tsx` 外裸 `react-markdown`、单 view ≤ 750 行 | **0 违规 / 20 单测 PASS / 主包 294.6 kB** |
| **Go AST 纯净门禁** (`go/internal/archtest/arch_test.go`) | 禁止 `"C"` / `mattn/go-sqlite3`、`internal/core` 纯叶、`internal/store/*` 仅依赖 `core`、`internal/mcp` 永不依赖 `internal/server` | **4/4 PASS**（全套 12/12 Go 包 PASS） |

---

## 2. 架构决策记录（ADRs）

- **ADR-001**：统一 SQLite WAL 为唯一本地持久化引擎（`.kg/index/vault.db`、`.kg/memory/memory.db`、`.kg/plane/state.db` 生命周期隔离）。
- **ADR-002**：零依赖叶模块 `kg/core/redact.py`（及 Go `go/internal/core/redact.go` 100% 镜像）统一敏感检测与脱敏，打断 10 模块循环。
- **ADR-003**：100% `/api/*` 路由全局启用 `local_guard`（回环 `Host`/`RemoteAddr` + 变更同源校验 + JSON `Content-Type`，放行 multipart `/api/ingest*` 与无 body `DELETE`/`*/cancel`），Go `server/guard.go` 100% 对齐。
- **ADR-004**：以 `kg/` 收敛 Python 包边界，历史 Study 工具按产品决策隔离或裁剪。
- **ADR-005**：`state.db` 按小时桶稳态心跳合并（`samples` 精确加权，保真可用率与 `compact()` 汇总，削减 >93% 写入）、默认过滤第三方噪声 launchd、安全事务外 `VACUUM`。
- **ADR-006**：单一 SQLite `vault.db` + 冻结 `entry_links(src, dst, kind)` + `git log` 演化历史，彻底删除 Weaviate/SurrealDB/LanceDB/`bm25s`/`diff_store`/`embeddings`/`query`（Python 净减 2,600+ LOC、45 个遗留依赖）。
- **ADR-007**：采纳 **Path 2 混合架构**（Go 单二进制核心 G0–G3 + `mac-air:8790` 71 LOC Python `kg-models`），通过共享 SQLite WAL 与 Strangler-Fig 实现零停机渐进切换。

---

## 3. 已完成交付总览（2026-12-24）

| 工作流 / 波次 | 核心交付 | 验证基线 (`mac-air` + 本机实测) | 状态 |
|---|---|---|---|
| **Task 1 · Git & Worktree 清理** | 合并 56 个有效改动、删除 3 个垃圾项（含 207MB 重复 `web/public/vault-assets`）、清理 19 个冗余本地分支与 3 个旧 worktree | `main` 唯一分支、干净工作树 | **已完成** |
| **Task 2 · Stage 0 Backend Waves 1–2** | 打断全部循环依赖、全局 `local_guard`、小时桶加权 coalescing、单 SQLite `vault.db` + `entry_links`、删 5 个旧库/SDK、修 `batch_id` 契约、支持 Orca AGY、CI 流水线 | `mac-air` `pytest` **863 PASS / 0 FAIL**、`ruff` 160→150、`uv.lock` 83 包 | **已完成** |
| **Task 2 · Frontend Waves 1–4** | 删死视图/组件、统一 `ApiError` / `api/sse.ts` / `usePoll.ts` / `lib/time.ts` / `router.ts` / `Markdown` / `Chip`、路由级 `React.lazy()`、拆分 `MemoryView` & `InterviewView` | `mac-air` `typecheck` / `arch-check` / 20 单测 / `build` 全绿；主包 **927 kB → 294.6 kB (−68.2%)**；`agents/static/` **158M → 3.6M** | **已完成** |
| **Task 3 · 知识库清洗 & 2 个月沉淀** | C1–C4 清洗 2,216 篇笔记（0 YAML 错 / 0 公司域名 / 0 重复 ID / 0 `related_topics` / 4 超大项目页无损归档）、重放 14 批死信提案、清空 7 批积压 + 新增 26 篇高信噪比条目 + 10 项目页更新 | `@distill-scout` 全项复核 APPROVED；全量备份 `.kg/backups/clean-20261224/` | **已完成** |
| **Path 2 · Go G0–G3 + Polish** | G0 纯 Go 基础层与 3 Store → G1 双 Profile MCP + UDS 守护 + `brief` + `prompt-hints` → G2 5 并发采集器/规则/告警/报告/压缩 → G3 `kg serve` + 混合检索 + 索引器 + 捕获 + Ask SSE → `brief`/`prompt-hints` 延迟优化 + `scripts/cutover-go.sh` | `mac-air` `CGO_ENABLED=0` **12/12 Go 包全绿**；本机真实库全项只读校验通过 | **已完成** |

---

## 4. Go vs Python 实测对比（本机 18 GiB Mac 真实生产库）

| 指标 | Python `.venv/bin/kg` | Go `./bin/kg-go` | 收益 |
|---|---:|---:|---|
| 裸 CLI 冷启动 (`version`) | `0.25s` / `54.9 MB` | **`<10ms` / `12.3 MB`** | **>25× 提速，4.5× 省内存** |
| `SessionStart` (`kg mcp brief`) | `1.06s` / `211.0 MB` | **已优化免扫 75K 信号行**（见切流报告实测值） | 消除每次会话启动阻塞 |
| `UserPromptSubmit` (`prompt-hints`) | 依赖 `:8765` + `jieba` | **优先 300ms 热查 `:8765/api/typeahead`（零 `gse` 拆包），离线自动回退直连 `OpenRO`** | 兼顾低内存与离线可用 |
| MCP 常驻进程（84 会话） | 84 × 78.2 MB (~6.5 GB 虚拟工作集) | **1 个 UDS 守护 (`.kg/run/mcp.sock` `0600`) + 薄 shim** | 彻底收敛多会话内存膨胀 |
| 采集器 `services --dry-run` | ~0.8–1.5s / 54 MB | **`0.21s`** (97 资源) | **~5× 提速**，覆盖 2,787/2,789 日常调度 |
| Web API `kg serve` 冷启动 RSS | ~60–120 MB | **`15.1 MB`**（RO/RW 分离池 + 全局 `local_guard` + 防穿越 `/vault-assets/`） | 轻量且零依赖 `.venv` |

---

## 5. 零停机分层切流指南 (`scripts/cutover-go.sh`)

所有修改前自动将原文件一次性备份至 `.kg/backups/pre-go-cutover-20261224/`，随时可 `--rollback` 还原。

```bash
# 查看当前三层切流状态
./scripts/cutover-go.sh --status

# 预演 Tier 1 + Tier 2
./scripts/cutover-go.sh --dry-run --apply-tier1 --apply-tier2

# Tier 1（零重启，下一轮 cron / 新会话生效）：10/12 autoloop 规则 + Claude/Codex SessionStart brief
./scripts/cutover-go.sh --apply-tier1

# Tier 2（零重启，新开 IDE/Agent 会话生效）：Claude / Antigravity / Codex 的 kg & kg-memory MCP 服务
./scripts/cutover-go.sh --apply-tier2

# Tier 3（需用户拍板重启 kg-web.plist）：切换常驻 HTTP/UI 服务
./scripts/cutover-go.sh --apply-tier3   # 如需透传旧 Study 接口可加 --legacy-upstream http://127.0.0.1:8766

# 一键回滚全部已切换配置
./scripts/cutover-go.sh --rollback
```

**明确保持 Python 不切流**：`local.kg-models-bridge.plist`（`mac-air:8790` ML 桥）、`kg-memory-worker` / `kg-memory-dream`（Phase G4 前）、`com.kg.review-reminder.plist`、`com.kg.weekly-radar.plist`。

---

## 6. 待用户拍板事项（汇总）

1. **Tier 3 `kg-web.plist` 切流重启**：是否切换常驻 `kg-web` 到 `./bin/kg-go serve`（纯 Go 核心，或带 `--legacy-upstream` 透传旧 Study 页）。
2. **线上 `.kg/plane/state.db`（778 MB）一次性瘦身**：是否执行 `kg-go plane compact --days 7 --vacuum` 将 778 MB 压至 <20 MB。
3. **历史 Study / Content-Lab 模块与 `scripts/post-write-hook.sh`、`sc/*.md`、RSS Cron**：隔离保留 vs 裁剪，以及移除双重注册的旧 Weaviate `post-write-hook.sh`。
4. **自动沉淀渠道与白名单对齐**：为后台 `kg-agent` 切换可用渠道，并将 `orca_agy` 与个人/学术目录写入 `.kg/capture/config.yaml`（显式排除公司仓与 `super-agent`）。
5. **远端 Git 推送**：本地 `main` 领先 `origin/main`，确认何时推送及是否清理 8 个已合并远端分支（保留 `origin/screenshots`）。
