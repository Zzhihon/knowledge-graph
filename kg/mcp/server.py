"""`kg mcp serve`: dual-profile local MCP server over stdio for Claude Code / Codex / AGY.

Two strictly separated profiles:
- `readonly` (default, server name `kg`): 10 engine-level read-only tools over the control plane,
  knowledge vault, atomic memory, and L2 session digests (`connect_ro` / `connect_readonly`).
- `memory` (opt-in, server name `kg-memory`): ONLY `memory_propose` (always creates `candidate` /
  `L1`, never auto-activates or promotes to L0) and `memory_forget` (reversible 30-day `suppressed`,
  never hard-deletes). Human confirmation (`kg memory confirm`) is NEVER exposed over MCP.

Every return value passes through `kg.mcp.scrub` before leaving the process.
"""

from __future__ import annotations

from typing import TYPE_CHECKING, Annotated, Any

from pydantic import Field

if TYPE_CHECKING:
    from pathlib import Path

    from kg.mcp.tools import Plane

NAME = "kg"
MEMORY_NAME = "kg-memory"
MAX_MEMORY_WRITES_PER_PROCESS = 10

INSTRUCTIONS = """本机知识库、原子记忆与管控面（纯只读）。
- 用户问某个项目做到哪了、上次停在哪、有没有未提交改动或未合并 PR：调 project_status。
- 问最近做了什么、哪些会话在等回答：recent_sessions。
- 查用户偏好、规则或项目短事实（带信任边界隔离）：调 memory_recall，看详情调 memory_read。
- 回溯历史会话摘录证据（L2 脱敏索引，带字符预算与边界隔离）：调 session_search。
- 查长文知识条目（原理/排障/架构/经验）：调 search_knowledge（核对 status/confidence）和 get_entry。
- 问代理出口、本地服务通不通、有没有事故：plane_health。
- 找某份方案页 / 报告 / 分享链接：find_artifact。
- 遇到报错或故障，先看以前有没有类似的：similar_incidents。
返回里带 error 时，把 error.message 和 hint 原样告诉用户，不要当成"没有结果"。
返回里带 warning 时，回答里要提到数据可能过时或非现行版本。"""

MEMORY_INSTRUCTIONS = """受控记忆写入口（独立 opt-in 服务 kg-memory）。
- 仅在用户明确要求“记住/更正/忘掉某条规则、偏好或事实”时调用。
- memory_propose 只写待审候选（candidate / L1），不自动生效也不进 L0；生效须在 CLI 或 kg-web 确认。
- memory_forget 仅执行 30 天可逆隐藏（suppressed），立即阻断召回；永久删除或恢复只能在 CLI 完成。
- 严禁写入密钥、token、密码、私网 IP 或凭据；命中敏感词会直接拒写。"""

BOARD_HELP = ("板块：项目 / 通识 / 经验 / 实验 / 排障，或目录名（03-Debug）、条目类型（debug）；"
              "工件：只搜 Agent 产出的工件页正文")


def build_server(plane: Plane) -> Any:
    from mcp.server.mcpserver import MCPServer
    from mcp_types import ToolAnnotations

    from kg.mcp import tools
    from kg.mcp.scrub import scrubber_for

    scrubber = scrubber_for(plane.vault)
    server = MCPServer(NAME, instructions=INSTRUCTIONS, version="0.2.0")
    ro = ToolAnnotations(read_only_hint=True, destructive_hint=False, idempotent_hint=True,
                         open_world_hint=False)

    def out(value: dict[str, Any]) -> dict[str, Any]:
        return scrubber.scrub(value)

    @server.tool(annotations=ro)
    def search_knowledge(
        query: Annotated[str, Field(description="要找的内容，中英文都行")],
        board: Annotated[str | None, Field(description=BOARD_HELP)] = None,
        limit: Annotated[int, Field(ge=1, le=20, description="返回几条")] = 5,
        rerank: Annotated[bool, Field(
            description="本地重排：更准但慢（十几秒），默认只做 BM25 + 向量融合")] = False,
        include_inactive: Annotated[bool, Field(
            description="是否包含 superseded / outdated 历史条目，默认排除")] = False,
    ) -> dict[str, Any]:
        """检索知识库条目（BM25 + 向量前置过滤融合），返回标题、摘要、路径、状态和置信度。"""
        return out(tools.search_knowledge(
            plane, query, board, limit, rerank, include_inactive=include_inactive,
        ))

    @server.tool(annotations=ro)
    def get_entry(
        id: Annotated[str, Field(description="条目 id（ke-…、proj-…）或库内相对路径")],  # noqa: A002
    ) -> dict[str, Any]:
        """取一条知识的全文和元数据（若为 superseded / outdated 会附带提醒）。"""
        return out(tools.get_entry(plane, id))

    @server.tool(annotations=ro)
    def memory_recall(
        query: Annotated[str, Field(description="要检索的偏好、规则或项目短事实关键词")],
        cwd: Annotated[str | None, Field(
            description="当前工作区目录，用于解析信任边界")] = None,
        kind: Annotated[str | None, Field(description="可选过滤：preference / rule / fact")] = None,
        limit: Annotated[int, Field(ge=1, le=20, description="返回几条")] = 8,
        include_candidates: Annotated[bool, Field(
            description="是否包含待确认 candidate，默认仅返回 active")] = False,
        as_of: Annotated[str | None, Field(
            description="可选有效时间点（YYYY-MM-DD）")] = None,
    ) -> dict[str, Any]:
        """在当前信任边界内检索原子记忆（SQLite 只读连接 + FTS5/向量，已遗忘与跨边界不可见）。"""
        return out(tools.memory_recall(
            plane, query, cwd=cwd, kind=kind, limit=limit,
            include_candidates=include_candidates, as_of=as_of,
        ))

    @server.tool(annotations=ro)
    def memory_read(
        id: Annotated[str, Field(description="原子记忆 id（mem-…）")],  # noqa: A002
        cwd: Annotated[str | None, Field(description="当前工作区目录，用于校验信任边界")] = None,
    ) -> dict[str, Any]:
        """读取单条原子记忆的完整元数据与内容（受当前信任边界与遗忘状态约束）。"""
        return out(tools.memory_read(plane, id, cwd=cwd))

    @server.tool(annotations=ro)
    def session_search(
        query: Annotated[str, Field(description="要回溯的历史会话关键词")],
        cwd: Annotated[str | None, Field(
            description="当前工作区目录，用于解析信任边界")] = None,
        project: Annotated[str | None, Field(description="可选项目名过滤")] = None,
        source: Annotated[str | None, Field(
            description="可选来源过滤：claude / codex / agy")] = None,
        limit: Annotated[int, Field(ge=1, le=20, description="最多返回几条")] = 8,
        max_chars: Annotated[int, Field(
            ge=200, le=6000, description="返回片段总字符预算")] = 2400,
    ) -> dict[str, Any]:
        """在当前信任边界内检索脱敏后的历史会话摘录（L2 证据回溯，已遗忘来源自动排除）。"""
        return out(tools.session_search(
            plane, query, cwd=cwd, project=project, source=source,
            limit=limit, max_chars=max_chars,
        ))

    @server.tool(annotations=ro)
    def project_status(
        project: Annotated[str, Field(description="项目名（看板上的名字、仓库名或项目页 id）")],
    ) -> dict[str, Any]:
        """项目当前状态，和"进行中"看板同一份数据：阶段和原因、知识库项目页摘要、最后结论、
        活跃会话、未提交改动、未合并 PR。"""
        return out(tools.project_status(plane, project))

    @server.tool(annotations=ro)
    def recent_sessions(
        project: Annotated[str | None, Field(description="只看这个项目；不填看全部")] = None,
        hours: Annotated[float, Field(gt=0, le=168, description="最近多少小时")] = 24,
    ) -> dict[str, Any]:
        """最近的 Claude Code / Codex 会话，每个会话的状态、最后一句话和最后的结论。"""
        return out(tools.recent_sessions(plane, project, hours))

    @server.tool(annotations=ro)
    def plane_health() -> dict[str, Any]:
        """本地服务、代理出口线路的当前状态，未关闭的事故，检索索引是否落后。"""
        return out(tools.plane_health(plane))

    @server.tool(annotations=ro)
    def find_artifact(
        query: Annotated[str, Field(description="标题或正文里的词")],
    ) -> dict[str, Any]:
        """按标题 / 正文找 Agent 产出的工件（Orca 分享、本地页面等）。

        返回链接、本地文件和过期时间。"""
        return out(tools.find_artifact(plane, query))

    @server.tool(annotations=ro)
    def similar_incidents(
        text: Annotated[str, Field(description="现象、报错或事故描述")],
    ) -> dict[str, Any]:
        """找相似的历史事故（规则、资源、时长、自愈动作、复盘条目）和知识库里的排障条目。"""
        return out(tools.similar_incidents(plane, text))

    return server


def build_memory_server(
    plane: Plane, *, max_writes: int = MAX_MEMORY_WRITES_PER_PROCESS,
) -> Any:
    """Separate opt-in MCP server (`kg-memory`) for candidate proposals & reversible forgets."""
    from mcp.server.mcpserver import MCPServer
    from mcp_types import ToolAnnotations

    from kg.mcp import tools
    from kg.mcp.scrub import scrubber_for

    scrubber = scrubber_for(plane.vault)
    server = MCPServer(MEMORY_NAME, instructions=MEMORY_INSTRUCTIONS, version="0.2.0")
    propose_ann = ToolAnnotations(read_only_hint=False, destructive_hint=False,
                                  idempotent_hint=True, open_world_hint=False)
    forget_ann = ToolAnnotations(read_only_hint=False, destructive_hint=True,
                                 idempotent_hint=False, open_world_hint=False)
    writes_used = 0

    def _consume_write_budget() -> dict[str, Any] | None:
        nonlocal writes_used
        if writes_used >= max_writes:
            return {"error": {
                "code": "rate_limited",
                "message": f"单进程记忆写操作已达上限（{max_writes} 次）",
                "hint": "批量整理请改用 CLI：kg memory",
            }}
        writes_used += 1
        return None

    def out(value: dict[str, Any]) -> dict[str, Any]:
        return scrubber.scrub(value)

    @server.tool(annotations=propose_ann)
    def memory_propose(
        content: Annotated[str, Field(
            description="简短原子记忆内容（≤600 字，不得含密钥或私网地址）")],
        kind: Annotated[str, Field(
            description="类型：preference（偏好）/ rule（规则）/ fact（短事实）")],
        cwd: Annotated[str | None, Field(description="当前工作区目录")] = None,
        scope: Annotated[str | None, Field(
            description="可选作用域：boundary:<域> 或 project:<项目>，不得跨当前边界")] = None,
        canonical_key: Annotated[str | None, Field(
            description="可选规范键，例如 pref.git.merge_policy")] = None,
        evidence_ref: Annotated[str | None, Field(
            description="可选知识库条目单向引用，例如 ke-20261105-...")] = None,
        valid_from: Annotated[str | None, Field(
            description="仅在明确提及时填写（YYYY-MM-DD）")] = None,
        valid_until: Annotated[str | None, Field(
            description="仅在明确提及时填写（YYYY-MM-DD）")] = None,
        idempotency_key: Annotated[str | None, Field(
            description="可选幂等键，防止重复提交")] = None,
        source_agent: Annotated[str | None, Field(
            description="来源宿主标识，如 claude / codex / agy")] = None,
        session_id: Annotated[str | None, Field(description="来源会话 ID")] = None,
    ) -> dict[str, Any]:
        """提交一条待审候选记忆（永远为 candidate / L1，不会自动生效或进 L0）。"""
        blocked = _consume_write_budget()
        if blocked is not None:
            return out(blocked)
        return out(tools.memory_propose(
            plane, content, kind, cwd=cwd, scope=scope, canonical_key=canonical_key,
            evidence_ref=evidence_ref, valid_from=valid_from, valid_until=valid_until,
            idempotency_key=idempotency_key, source_agent=source_agent, session_id=session_id,
        ))

    @server.tool(annotations=forget_ann)
    def memory_forget(
        id: Annotated[str, Field(description="要遗忘的原子记忆 id（mem-…）")],  # noqa: A002
        reason: Annotated[str, Field(description="遗忘原因")] = "",
        cwd: Annotated[str | None, Field(description="当前工作区目录，必须与记忆边界一致")] = None,
    ) -> dict[str, Any]:
        """立即隐藏指定原子记忆（30 天内可经 CLI 恢复，不可跨边界遗忘）。"""
        blocked = _consume_write_budget()
        if blocked is not None:
            return out(blocked)
        return out(tools.memory_forget(plane, id, reason=reason, cwd=cwd))

    return server


def serve(
    vault: Path,
    db: Path,
    *,
    profile: str = "readonly",
    cwd: Path | None = None,
    memory_db: Path | None = None,
) -> None:
    from kg.mcp.tools import Plane

    plane = Plane(
        vault=vault,
        db=db,
        cwd=cwd,
        pinned_cwd=cwd,
        memory_db=memory_db,
    )
    if profile == "memory":
        build_memory_server(plane).run("stdio")
        return
    if profile == "readonly":
        build_server(plane).run("stdio")
        return
    raise ValueError(f"未知的 MCP profile：{profile!r}（可选 readonly / memory）")
