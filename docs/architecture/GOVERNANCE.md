# Knowledge Graph 架构治理台账（Governance Ledger）

> 本文档记录 `knowledge-graph` 仓库的架构边界、关键架构决策（ADR）、前后端与 Go 混合演进分波次重构进度以及待人拍板的产品决策，配合自动化架构门禁测试 `tests/test_architecture.py` 与 CI 持续防止架构退化。

---

## 1. 架构与依赖拓扑总览

### 1.1 目标分层（严格有向无环图 DAG）

```text
Layer 0 — 零内部依赖基础层 (kg/core/)
  ├── redact.py  (Wave 1 已落地: 唯一敏感检测/日志脱敏/MCP 过滤实现)
  └── vectors.py (Wave 2 已落地: 唯一 float32 LE BLOB 编解码与余弦相似度)

Layer 1 — 领域与存储引擎 (仅依赖 Layer 0)
  ├── kg/vault/      (Wave 2 已落地: 唯一递归 Markdown/frontmatter/wikilink/git-log 仓库)
  ├── kg/retrieval/  (Wave 2 已收口: 单引擎 SQLite WAL + FTS5 + float32 BLOB + entry_links)
  ├── kg/memory/     (原子操作记忆 L0/L1/L2, memory.db 引擎级 RO/RW 隔离)
  ├── kg/capture/    (Claude / Codex / AGY CLI / Orca AGY 会话扫描与日报采集)
  └── kg/plane/      (本地控制面: store / rules / collectors / queries / heal)

Layer 2 — 编排与评测 (依赖 Layer 0-1；生产代码严禁反向依赖 kg/eval/)
  ├── kg/plane/queries.py (Wave 1 已落地: HTTP 与 MCP 共享只读视图)
  ├── agents/ask.py       (后续迁入 kg/ask/ 或 Go G3)
  └── kg/eval/            (离线检索与后端评测工具)

Layer 3 — 交付适配层 (薄适配层，彼此严格解耦，互不导入)
  ├── CLI  (kg/interfaces/cli/ & agents/cli.py -> 演进至 Go 单二进制 + 薄 Python)
  ├── HTTP (agents/api.py & agents/api_routes/ -> 演进至 Go G3)
  └── MCP  (kg/mcp/ — 双 Profile: 只读 kg + opt-in 写 kg-memory -> 演进至 Go G1)
```

### 1.2 自动化强制门禁 (`tests/test_architecture.py` + `.github/workflows/ci.yml`)

| 门禁规则 | 检查范围 | 现状 |
|---|---|---|
| `kg/` 内 0 循环依赖 (Tarjan SCC == 1) | `kg/**/*.py` | Wave 1 已清零 |
| 生产代码 0 处导入 `kg.eval.*` | `kg/` + `agents/`（白名单仅含 `kg/eval/*`, `cli/commands/eval.py`, `mcp/evaluate.py`） | Wave 1 已清零 |
| `kg/mcp/` 0 处导入 `agents.api_routes` 或 `fastapi` | `kg/mcp/**/*.py` | Wave 1 已清零 |
| `agents/api_routes/` 0 处导入 CLI 模块 | `agents/api_routes/**/*.py` | Wave 1 已清零 |
| `kg/core/` 零内部跨包依赖 | `kg/core/**/*.py`（`redact.py`, `vectors.py`） | Wave 1 & Wave 2 持续生效 |
| 100% `/api/*` 路由受 `local_guard` 覆盖 | `agents.api.app.routes` | Wave 1 已全覆盖（100 路由） |
| 禁止导入已淘汰存储/SDK（`weaviate`/`surrealdb`/`lancedb`/`bm25s`/`openai`） | `agents/**/*.py` + `kg/**/*.py` | **Wave 2 已清零并门禁锁定** |
| `kg-distill/SKILL.md` `proposals.json` 契约校验 | `ProposalBatch.model_validate_json()` | **Wave 2 已落地门禁测试** |

### 1.3 不可破坏的线上运行契约

- **LaunchAgents**：`kg-web.plist`（`.venv/bin/kg serve`, `:8765`）、`local.kg-models-bridge.plist`（`127.0.0.1:8790 -> mac-air:8790`）、`com.kg.review-reminder.plist`、`com.kg.weekly-radar.plist`、`agent-autoloop.plist`。
- **`agent-autoloop` 12 条 CLI 契约**（均带 `--autoloop` 回执协议）：
  `capture scan`、`brief collect`、`plane collect {services,remote,egress,sessions,artifacts}`、`plane notify`、`plane incident link --pending`、`index update`、`memory worker --once --enqueue-inbox`、`memory dream --apply`。
- **双 Profile MCP 与 Host Hooks**：`kg mcp serve`（10 个只读工具）、`kg mcp serve --profile memory`（2 个写工具）、`SessionStart`（`kg mcp brief`）、`UserPromptSubmit`（`integrations/hooks/kg-prompt-hints.py` -> `GET http://127.0.0.1:8765/api/typeahead`）。

---

## 2. 架构决策记录（ADRs）

### ADR-001：统一采用单引擎 SQLite WAL 作为本地持久化底座
- 保留 3 个生命周期隔离的 SQLite WAL 库：`.kg/index/vault.db`（检索 + `entry_links`）、`.kg/memory/memory.db`（原子记忆 + L2 会话摘要）、`.kg/plane/state.db`（控制面遥测/资源/事故）。

### ADR-002：零依赖叶模块 `kg/core/redact.py` 统一敏感信息检测与脱敏
- 收口 `_SECRETISH`、`redact()`、`Scanner`/`summarize()`、`load_internal_domains()`、`Scrubber`/`scrubber_for()`，彻底打断 10 模块循环并隔离 `kg/eval/`。

### ADR-003：全部 `/api/*` 路由默认启用全局 `local_guard` 安全防护
- `agents/api.py` 通过 `api_router = APIRouter(prefix="/api", dependencies=[Depends(require_local_api)])` 全局强制回环 `Host` + 变更请求同源校验（JSON 端点追加 `application/json` 校验，multipart 上传与无 body 的 `DELETE` / `*/cancel` 走 `require_same_origin`）。

### ADR-004：以 `kg/` 为唯一 Python 包边界并逐步收敛历史遗留
- 按垂直能力域维护清晰分层，不再扩充废弃的 `agents/` 与空壳 DDD 目录；历史学习/内容工具待产品拍板后决定隔离或退场。

### ADR-005：控制面 `state.db` 按小时桶稳态心跳合并、噪声 launchd 过滤与安全 `VACUUM`
- `store.append_signals(..., coalesce=True)` 在同一小时桶内保留“状态切换锚点 + 加权滑动最新心跳点”（递增 `samples` 计数），精确保持可用率（`availability()`）、小时汇总（`compact()`）与 `service.flapping` 语义，同时削减 >93% 稳态遥测行数；`services.py` 默认过滤高频第三方噪声 launchd（可通过 `ignore.filter_noisy: false` 关闭）；提供事务外安全的 `store.vacuum(conn)`。

### ADR-006：单一 SQLite `vault.db` + 冻结 `entry_links` 契约，彻底移除多代检索与图库债务（Wave 2 已落地）
- **背景**：仓库同时存在 Weaviate、SurrealDB（9 个月未同步）、LanceDB、`bm25s`、`DiffStore` 以及 3 套向量编解码和 5 套 Vault 扫描器，且 `kg/application/services/search_service.py` 出现读 SQLite 却建 Weaviate 的脑裂。
- **决策**：
  - 在 `vault.db` 冻结并自动维护 `entry_links(src, dst, kind)` 表（主键 `(src, dst, kind)` + `idx_entry_links_dst`，与 Go G0 100% 契约一致），由 `kg index rebuild/update` 自动从 frontmatter `related`/`supersedes`/`prerequisites` 与正文 `[[wikilinks]]` 同步。
  - 抽取零依赖叶模块 `kg/core/vectors.py` 统一 float32 LE BLOB 与余弦相似度；抽取 `kg/vault/store.py` 统一递归扫描、条目查找（修复 `entries.py` 非递归 bug）与 `git log` 演化历史（替代 SurrealDB `DiffStore`）。
  - 将 `link`/`cross_domain`/`distill`/`prefilter`/`quality`/`backlinks`/`history`/`graph_viz`/`ask`/`sync` 及 `/api/graph/*`、`/api/sync` 全部迁至 SQLite `vault.db` + `git log`，彻底删除 `agents/{vector_store,graph_store,embeddings,diff_store,query}.py` 与 LanceDB/`bm25s` 分支；`pyproject.toml` 移除 5 个废弃依赖、显式声明 `numpy` 与 `pydantic`、将 `sentence-transformers` 移入可选 `[models]`。
- **影响**：净删 ~2,600 LOC，彻底消灭双库不一致，并由 `tests/test_architecture.py` 静态禁止重新引入已淘汰依赖。

### ADR-007：采纳 Path 2 混合架构 — Go 单二进制核心（G0–G3）+ `mac-air` 薄 Python `kg-models`
- **背景**：实测 18 GiB 本机常驻 84 个 Python `kg mcp serve` 进程（峰值 78.2 MB RSS/进程）、`agent-autoloop` 日均 ~2,789 次 Python CLI 冷启动（单次 250ms / 54.9 MB RSS）、`SessionStart` `kg mcp brief` 耗时 1.06s / 211 MB 峰值 RSS；而 70.2% 核心代码（控制面、记忆、SQLite 检索、捕获、MCP、HTTP API）不依赖任何 Python ML 库，嵌入与重排已通过 `mac-air:8790` HTTP 协议解耦（仅 71 LOC `model_server.py`）。
- **决策**：在 Stage 0（Python Wave 1–2）冻结 SQLite WAL Schema、脱敏与 `local_guard` 契约后，采用 **Strangler-Fig 渐进迁移** 落地 Path 2：
  - **G0（Foundation）**：纯 Go（`CGO_ENABLED=0` + `modernc.org/sqlite` + `gse`）搭建 `go/internal/core`、`go/internal/store/{plane,vault,memory}` 与 Go AST 架构门禁测试，与既有 `.kg/*.db` 100% 字节级兼容。
  - **G1（MCP + Brief + Prompt Hints）**：Go 单二进制双 Profile MCP（含 UDS 守护复用）+ `kg mcp brief` + `kg prompt-hints`（`SessionStart` 1.06s/211MB -> ~15ms/8MB）。
  - **G2（Control Plane Collectors + Rules + Notify）**：消除 2,784/2,789 日均 Python 采集进程冷启动，`agent-autoloop` 逐条无感切换。
  - **G3（HTTP/SSE Server + SQLite Retrieval + Capture + Ask）**：Go `kg serve` 承接前端静态资源、全局 `local_guard` 与核心读写链路，向量推理继续走 `mac-air:8790` Python `kg-models`。
  - **明确不迁移至 Go**：`kg/retrieval/model_server.py`（71L on `mac-air`）、`kg/eval/` 与历史低频 Study/PDF/RSS 模块。

---

## 3. 分波次重构进度与优化 Backlog

### 3.1 后端与 Go 混合演进波次

| 波次 | 范围与核心交付 | 门禁检查 | 状态 |
|---|---|---|---|
| **Stage 0 · Backend Wave 1** | 打断 10-模块与 2-模块循环；`kg/core/redact.py` + `kg/plane/queries.py`；MCP/API/CLI 解耦；线程安全 `_new_anthropic()`；全局 `local_guard`；`state.db` 按小时桶加权合并 + 噪声 launchd 过滤 + `vacuum()`；清理死跟踪文件；`tests/test_architecture.py` + 治理台账 | `mac-air` 全量 871 pytest PASS、`ruff` 0 回归、`@arch-backend` APPROVED | **已完成（已并入 `main` `141a408`）** |
| **Stage 0 · Backend Wave 2** | 单引擎 SQLite `vault.db` + 冻结 `entry_links`；`kg/core/vectors.py` + `kg/vault/store.py`（递归查找 + `git log` 演化）；全量迁移 12+ 调用方并删除 Weaviate/SurrealDB/LanceDB/`bm25s`/`diff_store`/`embeddings`/`query`；精简 `pyproject.toml`；修复 `kg-distill/SKILL.md` `batch_id` 契约；支持 Orca AGY 会话扫描；静态禁导旧依赖 + `.github/workflows/ci.yml` | `tests/test_architecture.py`、`tests/test_vault_sqlite_graph.py`、`tests/test_skill_proposals_contract.py`、全量 pytest + ruff + mypy | **已完成（当前波次待合入）** |
| **Path 2 · Go G0–G3** | G0 纯 Go 基础层与 3 SQLite Store（`CGO_ENABLED=0`）→ G1 MCP/Brief → G2 Control Plane → G3 HTTP/Retrieval/Capture/Ask（Strangler-Fig 零停机切换） | `CGO_ENABLED=0 go build/vet/test` + `go/internal/archtest` + CI 条件流水线 | **G0 并行推进中** |
| **Python 收尾（Wave 3–4）** | 按 Go G1–G3 切换节奏精简剩余 Python 入口；拆解 `kg/memory` 大文件；将 `.kg/plane/*.json` 游标迁入 `state.db` | 12 条 autoloop 契约 + 双 MCP 冒烟验证 | 待排期 |

### 3.2 前端波次（Frontend Waves 1–6，来自 `#11` 审计）

| 波次 | 范围与核心交付 | 门禁检查 | 状态 |
|---|---|---|---|
| **Web Wave 1–2** | 清理死视图/组件/类型；抽离 `Empty`；统一 HTTP `ApiError`、`api/sse.ts`、可见性感知 `usePoll.ts`、`lib/time.ts`；落地 `arch-check.mjs` + 15 Node 单测 | `typecheck` + `arch-check` + `npm test` + `build` PASS | **已完成（已并入 `main` `f105ba2`）** |
| **Web Wave 3–4** | 规范 Hash Router + `React.lazy()` 路由拆包 + 消除冗余请求；统一 Markdown / `<Chip>` / `Incident` 类型；拆分 `MemoryView` & `InterviewView` 上帝视图 | `typecheck` + 强化 `arch-check` + bundle 体积检查 | **并行推进中** |
| **Web Wave 5–6** | `lib/series.ts` 课程大纲外置至 vault `_series.yaml`；按产品拍板收口 Study 视图与 10 条未用路由 | 前后端契约对齐检查 | 待用户拍板 |

---

## 4. 待用户拍板的产品决策（汇总自 `#11`、`#13`、`#16`）

1. **历史 Study / Content-Lab 模块去留（前后端联动）**：隔离保留（方案 A，推荐） vs 激进裁剪下线对应 LaunchAgents/crontab（方案 B）。
2. **`scripts/post-write-hook.sh`（双重注册且仍调已删 Weaviate 模块）**：从两处 Claude hooks 移除（方案 A，推荐） vs 去重并重写为查询 `vault.db`（方案 B）。
3. **线上 `.kg/plane/state.db` 历史 778 MB 清理策略**：调整原始保留为 7 天 + 执行一次 `compact(raw_days=7, vacuum_after=True)` 压至 <20 MB（方案 A，推荐） vs 维持 30 天仅做 `VACUUM`（方案 B）。
4. **根目录 13 份 `*.example` 模板整理、RSS Cron 与 `sc/*.md`**：收纳至 `docs/examples/` + 明确 RSS cron 去留 + 清理 `sc/*.md`（方案 A，推荐） vs 保持原状（方案 B）。
5. **自动化沉淀执行渠道与白名单**：确认 `kg-agent` 新执行渠道，并将 `orca_agy: ~/Library/Application Support/orca/agy-sessions` 与个人/学术项目同步至本地 `.kg/capture/config.yaml`（继续显式排除公司仓与 `super-agent`）。
