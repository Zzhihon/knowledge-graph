# Knowledge Graph 架构治理台账（Governance Ledger）

> 本文档记录 `knowledge-graph` 仓库的架构边界、关键架构决策（ADR）、前后端分波次重构进度与待人拍板的产品决策，配合自动化架构门禁测试 `tests/test_architecture.py` 持续防止架构退化。

---

## 1. 架构与依赖拓扑总览

### 1.1 目标分层（严格有向无环图 DAG）

```text
Layer 0 — 零内部依赖基础层 (kg/core/)
  └── redact.py (Wave 1 已落地), 后续迁入 config / vectors / sqlite / llm / errors

Layer 1 — 领域与存储引擎 (仅依赖 Layer 0)
  ├── kg/vault/      (统一 Markdown 仓库与 frontmatter / wikilink 索引)
  ├── kg/retrieval/  (SQLite WAL + FTS5 + float32 BLOB + 远端 mac-air:8790 模型服务)
  ├── kg/memory/     (原子操作记忆 L0/L1/L2, memory.db 引擎级 RO/RW 隔离)
  ├── kg/capture/    (Claude/Codex/AGY 会话扫描与日报采集)
  └── kg/plane/      (本地控制面: store / rules / collectors / queries / heal)

Layer 2 — 编排与评测 (依赖 Layer 0-1；生产代码严禁反向依赖 kg/eval/)
  ├── kg/plane/queries.py (Wave 1 已落地，HTTP 与 MCP 共享只读视图)
  ├── agents/ask.py       (后续迁入 kg/ask/)
  └── kg/eval/            (离线检索与后端评测工具)

Layer 3 — 交付适配层 (薄适配层，彼此严格解耦，互不导入)
  ├── CLI  (kg/interfaces/cli/ & agents/cli.py -> 后续收口至 kg/cli/)
  ├── HTTP (agents/api.py & agents/api_routes/ -> 后续收口至 kg/api/)
  └── MCP  (kg/mcp/ — 双 Profile: 只读 kg + opt-in 写 kg-memory)
```

### 1.2 自动化强制门禁 (`tests/test_architecture.py`)

以下约束在每次验证时由 Python AST 与 FastAPI 路由检查自动强制执行：

| 门禁规则 | 检查范围 | 现状 |
|---|---|---|
| `kg/` 内 0 循环依赖 (Tarjan SCC == 1) | `kg/**/*.py` | Wave 1 已清零（原 10-模块循环 + 2-模块循环均已打断） |
| 生产代码 0 处导入 `kg.eval.*` | `kg/` + `agents/`（仅白名单允许 `kg/eval/*`, `cli/commands/eval.py`, `mcp/evaluate.py`） | Wave 1 已清零 |
| `kg/mcp/` 0 处导入 `agents.api_routes` 或 `fastapi` | `kg/mcp/**/*.py` | Wave 1 已清零（切换至 `kg/plane/queries.py`） |
| `agents/api_routes/` 0 处导入 CLI 模块 | `agents/api_routes/**/*.py` | Wave 1 已清零（`entry_view` 移入 `kg/plane/heal/audit.py`） |
| `kg/core/` 零内部跨包依赖 | `kg/core/**/*.py` | Wave 1 已生效 |
| 100% `/api/*` 路由受 `local_guard` 覆盖 | `agents.api.app.routes` | Wave 1 已覆盖全部 29 个路由组 / 100 条路由 |

### 1.3 不可破坏的线上运行契约

重构各波次必须保持以下线上外部契约完全向后兼容：

- **LaunchAgents**：`kg-web.plist`（`.venv/bin/kg serve`, `:8765`）、`local.kg-models-bridge.plist`（`127.0.0.1:8790 -> mac-air:8790`）、`com.kg.review-reminder.plist`、`com.kg.weekly-radar.plist`、`agent-autoloop.plist`。
- **`agent-autoloop` 12 条 CLI 契约**（均带 `--autoloop` 回执协议）：
  `capture scan`、`brief collect`、`plane collect {services,remote,egress,sessions,artifacts}`、`plane notify`、`plane incident link --pending`、`index update`、`memory worker --once --enqueue-inbox`、`memory dream --apply`。
- **双 Profile MCP 与 Host Hooks**：`kg mcp serve`（10 个只读工具）、`kg mcp serve --profile memory`（2 个写工具）、`SessionStart`（`kg mcp brief`）、`UserPromptSubmit`（`integrations/hooks/kg-prompt-hints.py` -> `GET http://127.0.0.1:8765/api/typeahead`）。

---

## 2. 架构决策记录（ADRs）

### ADR-001：统一采用单引擎 SQLite WAL 作为本地检索、链接图、记忆与控制面存储
- **背景**：仓库同时残留 4 代存储栈（已废弃的 `indexes/{chroma,qdrant}`、9 个月未同步的 Gen-1 `Weaviate + SurrealDB`、过渡期 Gen-2 `LanceDB + bm25s`，以及线上主力 Gen-3 SQLite WAL + FTS5 + float32 BLOB）。
- **决策**：确定 SQLite WAL 为唯一本地持久化引擎，保留 3 个生命周期隔离的库文件：
  1. `.kg/index/vault.db` — 可随时重建的检索索引 + `entry_links` 轻量链接表（替代 Weaviate/SurrealDB/LanceDB/`bm25s`）。
  2. `.kg/memory/memory.db` — 人工确认的原子操作记忆与 L2 会话摘要（引擎级 RO/RW 隔离）。
  3. `.kg/plane/state.db` — 本地控制面遥测、资源、事故与状态游标。
- **影响**：Wave 2 完成后可移除 4 个重型外部数据库/SDK 依赖并将 `sentence-transformers` 降级为可选依赖 `[models]`。

### ADR-002：抽取零依赖叶模块 `kg/core/redact.py` 统一敏感信息检测与脱敏
- **背景**：`_SECRETISH` 正则原定义在评测脚本 `kg/eval/retrieval.py` 中，被 `kg/plane/{redact,sensitive,progress}` 与 `kg/mcp/scrub` 层层引用，进而与 `kg/plane/collectors/artifacts`、`kg/capture/scan`、`kg/retrieval/*` 构成 10 模块循环依赖。
- **决策**：在 `kg/core/redact.py` 收口 `_SECRETISH`、日志脱敏 `redact()`、敏感内容扫描 `Scanner`/`summarize()`、本地 `internal_domains` 读取与 MCP 结构化脱敏 `Scrubber`/`scrubber_for()`；旧模块保留薄重导出以兼容现有调用方与测试。
- **影响**：一次性打断 10 模块循环，彻底隔离 `kg/eval/` 与生产运行时，确保全仓库“敏感凭据判定”只有单一事实来源。

### ADR-003：全部 `/api/*` 路由默认启用全局 `local_guard` 安全防护
- **背景**：原先仅 6/29 个路由挂载 `local_guard`，其余 23 个路由（含 18 个写文件/改库/消耗 LLM 额度的变更端点）暴露在 DNS Rebinding 与跨站 CSRF 风险下。
- **决策**：在 `agents/api.py` 通过 `api_router = APIRouter(prefix="/api", dependencies=[Depends(require_local_api)])` 全局强制执行：
  - 所有 `/api/*` 读请求必须满足回环 `Host`（`require_local`），兼容 `kg-web`、`localhost:5173` Vite 代理与 `kg-prompt-hints.py`。
  - 所有变更请求（`POST`/`PUT`/`PATCH`/`DELETE`）强制校验同源 `Origin`/`Referer` 与 `Sec-Fetch-Site`；其中 JSON 端点额外强制 `Content-Type: application/json`，multipart 上传（`/api/ingest*`）与无 body 的 `DELETE` / `*/cancel` 走 `require_same_origin`。
- **影响**：后续新增任何路由自动获得默认安全边界，并由 `tests/test_architecture.py` + `tests/test_api_security.py` 持续回归验证。

### ADR-004：以 `kg/` 为唯一目标包，逐步收口并删除 `agents/` 与半成品 DDD 转发层
- **背景**：历史迁移遗留 `agents/` 与 `kg/` 双向纠缠，以及空的 `kg/domain/`、`kg/agent/` 与 13 个薄转发壳 `kg/application/*`、`kg/infrastructure/config/loader.py`。
- **决策**：不再维护空洞 DDD 壳层，按垂直业务域将基础设施（`kg/core/`）、知识库（`kg/vault/`）、问答（`kg/ask/`）、接口（`kg/cli/`、`kg/api/`、`kg/mcp/`）与隔离的学习模块（`kg/study/`）逐步收口至 `kg/`，最终在 Wave 3 删除 `agents/` 及转发壳并将 `pyproject.toml` 收口为 `packages = ["kg"]`。
- **影响**：消除双向交叉依赖与“同名不同库”的兼容壳陷阱（如 `search_service.py` 读 SQLite 却建 Weaviate）。

### ADR-005：控制面 `state.db` 启用稳态心跳合并、噪声 launchd 过滤与安全 `VACUUM`
- **背景**：线上 `.kg/plane/state.db` 因每 2 分钟为 ~120 个 launchd 服务重复写入相同 `up` JSON 行（含 OneDrive/SyncReporter/arkaudiod 等第三方进程）且从未 `VACUUM`，30 天膨胀至 778 MB（230 万行）。
- **决策**：
  - `store.append_signals(..., coalesce=True)` 对同一小时桶内连续相同的无指标稳态信号（`status in {"up", "asleep"}` 且 `value is None`）保留“状态切换锚点 + 加权滑动最新心跳点”双行结构，原地推进最新心跳时间戳并累加 `samples` 计数，既精确保持可用率（`availability()`）、小时汇总（`compact()`）与 `service.flapping` 关闭语义，又将稳态 2 分钟遥测行数压缩 >93%。
  - `services.py` 默认过滤常见第三方高频噪声 launchd 进程（`DEFAULT_NOISY_LAUNCHD`，支持前缀与通配符），显式登记在 `services.yaml` 中的服务永远保留，且可通过 `ignore.filter_noisy: false` 关闭。
  - 新增事务外安全的 `store.vacuum(conn)` 及 `compact(..., vacuum_after=True)` 能力（不自动破坏线上库，待人工确认保留策略后择机清理）。

---

## 3. 分波次重构进度与优化 Backlog

### 3.1 后端波次（Backend Waves 1–4）

| 波次 | 范围与核心交付 | 门禁检查 | 状态 |
|---|---|---|---|
| **Wave 1** | 打断 10-模块与 2-模块循环依赖；抽取 `kg/core/redact.py` 与 `kg/plane/queries.py`；MCP 与 API 路由解耦；API 路由与 CLI 解耦；修复 `api_client.py` 线程不安全的 `os.environ.pop()`；全局 `local_guard`；`state.db` 稳态合并 + 噪声过滤 + 安全 `vacuum()`；删除已确认死跟踪文件；落地 `tests/test_architecture.py` 与本治理台账 | `tests/test_architecture.py`、`tests/test_api_security.py`、`tests/test_plane_coalescing.py`、全量 pytest + scoped `ruff`/`mypy` | **进行中（当前波次）** |
| **Wave 2** | 单一 SQLite 检索与链接图（`vault.db` 增 `entry_links` + `kg/vault/store.py` + `kg/core/vectors.py`）；迁移 `link`/`cross_domain`/`distill`/`backlinks`/`history`/`graph_viz`/`ask`/`sync` 至 `vault.db` + `git log`；删除 Weaviate/SurrealDB/LanceDB/`bm25s`/`openai` 依赖并显式声明 `numpy`/`pydantic`、将 `sentence-transformers` 移入可选 `[models]` | 禁止导入 legacy DB/SDK 的架构测试 + 检索/图谱契约测试 | 待排期 |
| **Wave 3** | 合并 `agents/` 至 `kg/`（`kg/core`、`kg/api` 统一错误响应且零直连 `sqlite3`、`kg/cli` 单 Click 根、`kg/ask`、`kg/study`）；删除 `agents/` 与废弃 DDD 壳层；更新 `scripts/{review-reminder,weekly-radar}.py` 与 `integrations/omx/kg_skill.py` | `packages = ["kg"]`、0 处 `agents` 导入、12 条 autoloop CLI + 双 MCP 冒烟测试 | 待排期 |
| **Wave 4** | 拆分超大文件（`kg/memory/service.py` 2,091L、`dreaming.py` 1,741L、`cli/commands/memory.py` 1,020L）；将 `.kg/plane/*.json` 游标与审计日志收口入 `state.db`；合并根目录 13 份 `*.example` 模板；HTTP 客户端统一至 `httpx` | 模块复杂度/行数守卫 + `kg/core` & `kg/memory` 严格 `mypy` | 待排期 |

### 3.2 前端波次（Frontend Waves 1–6，来自 `#11` 审计）

| 波次 | 范围与核心交付 | 门禁检查 | 状态 |
|---|---|---|---|
| **Wave 1** | 清理 365 MB 重复静态资源（`web/public/vault-assets/` 与 `agents/static/vault-assets/`）及死文件（`PlannedView`/`ArchitectureCard`/`StatCard`/冗余类型）；抽离 `DailyView.Empty` 至 `shared/ui`；补齐 `typecheck`、lint 规则与纯解析器 Vitest 单测 | `npm run typecheck` + lint（禁 view 间互引）+ Vitest | 待排期 |
| **Wave 2** | 统一 HTTP 客户端（解析结构化 `ApiError`）与 6 套手写 SSE 解析器（修复 `IngestModal` 闭包 bug）；合并 7 套轮询为页面可见性感知 `usePoll()` + `shared/lib/time.ts`；禁止 `shared/api/**` 外裸调 `fetch()` | lint 禁裸 `fetch()` + SSE/轮询单测 | 待排期 |
| **Wave 3** | 单一 `app/router.ts`（修复 `#artifacts&open=` 深链并支持 `#topics&domain=`）；`React.lazy()` 按路由拆包（908 KB -> <250 KB）；隔离 `WorkflowContext`；消除冗余 `/api/library/overview`、`domains` 及 `InterviewView` 每次按键 5 请求 | bundle 体积门禁 + 路由深链测试 | 待排期 |
| **Wave 4** | 统一 `<Chip>`/`<Modal>`/`<Drawer>` 与单一 `Markdown` 组件（迁移 `AskView`/`QuizView`，删 `.prose-chat`）；主题感知 `NetworkGraph` token | lint 禁直接导入 `react-markdown` | 待排期 |
| **Wave 5** | 拆分超大视图 `MemoryView`（2,012L）与 `InterviewView`（1,078L）为垂直 `features/` 切片；合并 5 份重复 `Incident` 类型 | `max-lines` 守卫 | 待排期 |
| **Wave 6** | 将 `lib/series.ts`（564L）课程大纲迁至 vault `_series.yaml` 清单；按产品拍板结果收口 Study 视图与 10 条未用后端路由 | 前后端契约对齐检查 | 待用户拍板 |

---

## 4. 待用户拍板的产品决策（汇总自 `#11` 与 `#13`）

以下事项涉及用户功能取舍、定时任务或个人本地数据清理，须等用户明确确认后才可执行：

1. **历史 Study / Content-Lab 模块去留（前后端联动）**
   - 涉及范围：`quiz`、`radar`、`review`、`export`、`rss`、`problems`、`exam_generator`、`interview`、`course_knowledge`、`distill`、`cross_domain`、`integrate`（约 6,500 LOC 后端代码 + 对应 10 条未用路由与 Study 视图；其中 `com.kg.review-reminder`、`com.kg.weekly-radar` LaunchAgents 与 `kg-pull-rss.sh` crontab 仍在调度）。
   - **方案 A（推荐 — 隔离保留）**：Wave 3 统一隔离迁入 `kg/study/`，保留仍在调度的定时任务，后续按前端实际使用频次逐项退场。
   - **方案 B（激进裁剪）**：直接下线低频 Study/Interview/Course/RSS 模块并停用对应 LaunchAgents/crontab，立即缩减维护面。
2. **`scripts/post-write-hook.sh`（当前在全局与仓库 Claude 配置中双重注册，且仍在调旧 Weaviate `agents.link`）**
   - **方案 A（推荐）**：从两处 Claude hooks 配置中移除该脚本（现有凌晨 `kg index update` + MCP `search_knowledge` 已覆盖发现能力，且消除每次写文件延迟）。
   - **方案 B**：去重保留单份注册，并在 Wave 2 重写为查询 `vault.db`。
3. **线上 `.kg/plane/state.db` 历史 778 MB 数据的清理策略**
   - **方案 A（推荐）**：将原始保留窗口从 30 天调为 7 天（保留 365 天小时汇总），结合 Wave 1 稳态心跳合并与默认噪声 launchd 过滤，对线上库执行一次 `compact(raw_days=7, vacuum_after=True)`，体积预计由 778 MB 降至 <20 MB。
   - **方案 B**：维持 30 天原始保留，仅执行一次 `VACUUM` 回收空闲页（体积仍约 150–250 MB）。
4. **根目录 13 份 `*.example` 配置模板整理、RSS Cron 与 `sc/*.md` 历史模板**
   - **方案 A（推荐）**：将控制面/记忆/采集/MCP 示例模板统一收纳至 `docs/examples/`（根目录仅保留 `config.yaml.example`）；确认是否保留每日 RSS cron（若保留则修正 `scripts/kg-pull-rss.sh` 显式调用 `.venv/bin/kg`）；删除已被 skills + MCP 取代的 `sc/*.md`。
   - **方案 B**：保持根目录模板与 `sc/*.md` 原状不动。
5. **前端课程大纲外置（`web/src/lib/series.ts`）**
   - 是否允许将 3 套硬编码中文课程大纲迁至 vault `_series.yaml` 清单，使知识内容彻底与前端代码解耦。
