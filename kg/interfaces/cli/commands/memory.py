"""`kg memory` handlers: human-trusted CLI for the unified atomic memory store.

Standalone Click group `memory_group` (name `"memory"`), ready for `cli.add_command(memory_group)`
and runnable directly as `python -m kg.interfaces.cli.commands.memory <command>`.
"""

from __future__ import annotations

import json
import os
from functools import wraps
from pathlib import Path
from typing import TYPE_CHECKING, Any, cast

import click

from kg.memory.importers import import_candidates, scan_claude_memories, scan_codex_memories
from kg.memory.model import (
    MEMORY_KINDS,
    MEMORY_STATUSES,
    MEMORY_TIERS,
    ImportCandidate,
    MemoryKind,
    MemoryRecord,
)
from kg.memory.model import (
    MemoryError as MemoryDomainError,
)
from kg.memory.service import _UNSET, MemoryService

if TYPE_CHECKING:
    from collections.abc import Callable


def _resolve_vault(vault: Path | None) -> Path:
    if vault is not None:
        return vault.resolve()
    from kg.infrastructure.config.loader import load_config

    return load_config().vault_path.resolve()


def _build_service(ctx: click.Context, vault: Path | None, db: Path | None) -> MemoryService:
    obj = ctx.obj if isinstance(ctx.obj, dict) else {}
    resolved_vault = _resolve_vault(vault or obj.get("vault"))
    resolved_db = db or obj.get("db")
    return MemoryService(resolved_vault, db_path=resolved_db)


def _vault_db_options(fn: Callable[..., Any]) -> Callable[..., Any]:
    @click.option(
        "--vault",
        type=click.Path(file_okay=False, path_type=Path),
        default=None,
        help="知识库根目录，默认读取配置",
    )
    @click.option(
        "--db",
        type=click.Path(dir_okay=False, path_type=Path),
        default=None,
        help="记忆库文件，默认 <vault>/.kg/memory/memory.db",
    )
    @wraps(fn)
    def wrapper(*args: Any, **kwargs: Any) -> Any:
        try:
            return fn(*args, **kwargs)
        except (MemoryDomainError, ValueError) as exc:
            click.echo(f"错误：{exc}", err=True)
            raise click.exceptions.Exit(1) from exc

    return wrapper


def _echo_json(payload: Any) -> None:
    click.echo(json.dumps(payload, ensure_ascii=False, indent=2))


def _format_record_line(rec: MemoryRecord) -> str:
    pin = " [pinned]" if rec.pinned else ""
    key = f" ({rec.canonical_key})" if rec.canonical_key else ""
    return (
        f"{rec.id} [{rec.status}/{rec.tier}/{rec.kind}]{pin} "
        f"<{rec.boundary} | {rec.scope}> v{rec.version}{key}: {rec.content}"
    )


@click.group(name="memory")
@click.option(
    "--vault",
    type=click.Path(file_okay=False, path_type=Path),
    default=None,
    help="知识库根目录，默认读取配置",
)
@click.option(
    "--db",
    type=click.Path(dir_okay=False, path_type=Path),
    default=None,
    help="记忆库文件，默认 <vault>/.kg/memory/memory.db",
)
@click.pass_context
def memory_group(ctx: click.Context, vault: Path | None, db: Path | None) -> None:
    """统一原子记忆管理：边界隔离、审核确认、修订回溯、召回与单向导入。"""
    ctx.ensure_object(dict)
    ctx.obj["vault"] = vault
    ctx.obj["db"] = db


@memory_group.command(name="add")
@click.argument("content")
@click.option(
    "--kind",
    type=click.Choice(MEMORY_KINDS),
    required=True,
    help="记忆类型：preference | rule | fact",
)
@click.option(
    "--cwd",
    type=click.Path(file_okay=False, path_type=Path),
    default=None,
    help="用于解析信任边界与项目的目录（默认当前目录）",
)
@click.option("--boundary", type=str, default=None, help="显式指定边界名")
@click.option(
    "--scope",
    type=str,
    default=None,
    help="作用域：boundary:<name> / project:<slug> / global",
)
@click.option("--key", "canonical_key", type=str, default=None, help="规范化键（canonical_key）")
@click.option("--l0", "promote_l0", is_flag=True, default=False, help="直接设为 L0 常驻层")
@click.option("--pinned", is_flag=True, default=False, help="在 L0 排序中置顶")
@click.option("--valid-from", type=str, default=None, help="生效起始日期/时间（ISO 格式）")
@click.option("--valid-until", type=str, default=None, help="生效截止日期/时间（ISO 格式）")
@click.option("--evidence-ref", type=str, default=None, help="关联知识库条目 ID（单向引用）")
@click.option("--allow-resurrect", is_flag=True, default=False, help="人工显式覆盖已有墓碑")
@click.option("--json", "as_json", is_flag=True, default=False, help="以 JSON 格式输出")
@_vault_db_options
@click.pass_context
def memory_add(
    ctx: click.Context,
    content: str,
    kind: str,
    cwd: Path | None,
    boundary: str | None,
    scope: str | None,
    canonical_key: str | None,
    promote_l0: bool,
    pinned: bool,
    valid_from: str | None,
    valid_until: str | None,
    evidence_ref: str | None,
    allow_resurrect: bool,
    as_json: bool,
    vault: Path | None,
    db: Path | None,
) -> None:
    """人工直接写入一条生效中的原子记忆（status=active, source_kind=user_explicit）。"""
    svc = _build_service(ctx, vault, db)
    effective_cwd = cwd if (cwd is not None or boundary is not None) else Path(".")
    record = svc.add(
        content,
        kind=cast("MemoryKind", kind),
        cwd=effective_cwd,
        boundary=boundary,
        scope=scope,
        canonical_key=canonical_key,
        promote_l0=promote_l0,
        pinned=pinned,
        evidence_ref=evidence_ref,
        valid_from=valid_from,
        valid_until=valid_until,
        allow_resurrect=allow_resurrect,
        actor="cli",
    )
    if as_json:
        _echo_json(record.to_dict())
    else:
        click.echo(f"已添加：{_format_record_line(record)}")


@memory_group.command(name="list")
@click.option("--boundary", type=str, default=None, help="按边界过滤")
@click.option("--status", type=click.Choice(MEMORY_STATUSES), default=None, help="按状态过滤")
@click.option("--tier", type=click.Choice(MEMORY_TIERS), default=None, help="按层级过滤")
@click.option("--kind", type=click.Choice(MEMORY_KINDS), default=None, help="按类型过滤")
@click.option("--limit", type=int, default=100, show_default=True, help="返回条数上限")
@click.option("--json", "as_json", is_flag=True, default=False, help="以 JSON 格式输出")
@_vault_db_options
@click.pass_context
def memory_list(
    ctx: click.Context,
    boundary: str | None,
    status: str | None,
    tier: str | None,
    kind: str | None,
    limit: int,
    as_json: bool,
    vault: Path | None,
    db: Path | None,
) -> None:
    """列出原子记忆记录。"""
    svc = _build_service(ctx, vault, db)
    items = svc.list_memories(
        boundary=boundary, status=status, tier=tier, kind=kind, limit=limit
    )
    if as_json:
        _echo_json([item.to_dict() for item in items])
        return
    if not items:
        click.echo("暂无匹配的记忆记录。")
        return
    for item in items:
        click.echo(_format_record_line(item))


@memory_group.command(name="review")
@click.option("--boundary", type=str, default=None, help="按边界过滤")
@click.option("--json", "as_json", is_flag=True, default=False, help="以 JSON 格式输出")
@_vault_db_options
@click.pass_context
def memory_review(
    ctx: click.Context,
    boundary: str | None,
    as_json: bool,
    vault: Path | None,
    db: Path | None,
) -> None:
    """列出所有待人工审核的 candidate / disputed 记忆。"""
    svc = _build_service(ctx, vault, db)
    items = svc.list_memories(boundary=boundary, status=("candidate", "disputed"), limit=200)
    if as_json:
        _echo_json([item.to_dict() for item in items])
        return
    if not items:
        click.echo("暂无待审核的 candidate / disputed 记忆。")
        return
    click.echo(f"待审核记忆（共 {len(items)} 条）：")
    for item in items:
        origin_hint = ""
        if item.origins:
            o = item.origins[0]
            origin_hint = f" [来源: {o.source}:{o.locator or o.session_id}]"
        click.echo(f"  {_format_record_line(item)}{origin_hint}")


@memory_group.command(name="confirm")
@click.argument("memory_id")
@click.option("--l0", "promote_l0", is_flag=True, default=False, help="确认同时提升至 L0")
@click.option(
    "--supersedes",
    "supersedes_id",
    type=str,
    default=None,
    help="同时替代指定的旧记忆 ID",
)
@click.option("--pinned", is_flag=True, default=None, help="置顶该记忆")
@click.option("--boundary", type=str, default=None, help="限定目标记忆所属边界")
@click.option("--json", "as_json", is_flag=True, default=False, help="以 JSON 格式输出")
@_vault_db_options
@click.pass_context
def memory_confirm(
    ctx: click.Context,
    memory_id: str,
    promote_l0: bool,
    supersedes_id: str | None,
    pinned: bool | None,
    boundary: str | None,
    as_json: bool,
    vault: Path | None,
    db: Path | None,
) -> None:
    """人工确认候选记忆（candidate/disputed -> active）。"""
    svc = _build_service(ctx, vault, db)
    record = svc.confirm(
        memory_id,
        promote_l0=promote_l0,
        supersedes_id=supersedes_id,
        pinned=pinned,
        boundary=boundary,
        actor="cli",
    )
    if as_json:
        _echo_json(record.to_dict())
    else:
        click.echo(f"已确认：{_format_record_line(record)}")


@memory_group.command(name="reject")
@click.argument("memory_id")
@click.option("--reason", type=str, default="", help="拒绝原因")
@click.option("--boundary", type=str, default=None, help="限定目标记忆所属边界")
@click.option("--json", "as_json", is_flag=True, default=False, help="以 JSON 格式输出")
@_vault_db_options
@click.pass_context
def memory_reject(
    ctx: click.Context,
    memory_id: str,
    reason: str,
    boundary: str | None,
    as_json: bool,
    vault: Path | None,
    db: Path | None,
) -> None:
    """拒绝候选记忆并记录墓碑，防止后续重复导入或复活。"""
    svc = _build_service(ctx, vault, db)
    record = svc.reject(memory_id, reason=reason, boundary=boundary, actor="cli")
    if as_json:
        _echo_json(record.to_dict())
    else:
        click.echo(f"已拒绝：{_format_record_line(record)}")


@memory_group.command(name="correct")
@click.argument("memory_id")
@click.argument("new_content")
@click.option("--expected-version", type=int, default=None, help="乐观锁 CAS 期望版本号")
@click.option("--valid-from", type=str, default=None, help="更新生效起始日期/时间")
@click.option("--valid-until", type=str, default=None, help="更新生效截止日期/时间")
@click.option("--boundary", type=str, default=None, help="限定目标记忆所属边界")
@click.option("--json", "as_json", is_flag=True, default=False, help="以 JSON 格式输出")
@_vault_db_options
@click.pass_context
def memory_correct(
    ctx: click.Context,
    memory_id: str,
    new_content: str,
    expected_version: int | None,
    valid_from: str | None,
    valid_until: str | None,
    boundary: str | None,
    as_json: bool,
    vault: Path | None,
    db: Path | None,
) -> None:
    """修订已生效记忆，生成新版本并原子标记旧版本为 superseded。"""
    svc = _build_service(ctx, vault, db)
    record = svc.correct(
        memory_id,
        new_content,
        expected_version=expected_version,
        valid_from=_UNSET if valid_from is None else valid_from,
        valid_until=_UNSET if valid_until is None else valid_until,
        boundary=boundary,
        actor="cli",
    )
    if as_json:
        _echo_json(record.to_dict())
    else:
        click.echo(f"已修订为新版本：{_format_record_line(record)}")


@memory_group.command(name="forget")
@click.argument("memory_id")
@click.option("--reason", type=str, default="", help="遗忘原因")
@click.option("--hard", is_flag=True, default=False, help="永久删除（tombstoned，不可恢复）")
@click.option("--boundary", type=str, default=None, help="限定目标记忆所属边界")
@click.option("--json", "as_json", is_flag=True, default=False, help="以 JSON 格式输出")
@_vault_db_options
@click.pass_context
def memory_forget(
    ctx: click.Context,
    memory_id: str,
    reason: str,
    hard: bool,
    boundary: str | None,
    as_json: bool,
    vault: Path | None,
    db: Path | None,
) -> None:
    """遗忘记忆（默认 30 天可恢复 suppressed；加 --hard 永久 tombstoned）。"""
    svc = _build_service(ctx, vault, db)
    record = svc.forget(
        memory_id, reason=reason, hard=hard, boundary=boundary, actor="cli"
    )
    if as_json:
        _echo_json(record.to_dict())
    else:
        mode = "永久墓碑" if hard else "可恢复隐藏（30 天内可 restore）"
        click.echo(f"已遗忘（{mode}）：{_format_record_line(record)}")


@memory_group.command(name="restore")
@click.argument("memory_id")
@click.option("--boundary", type=str, default=None, help="限定目标记忆所属边界")
@click.option("--json", "as_json", is_flag=True, default=False, help="以 JSON 格式输出")
@_vault_db_options
@click.pass_context
def memory_restore(
    ctx: click.Context,
    memory_id: str,
    boundary: str | None,
    as_json: bool,
    vault: Path | None,
    db: Path | None,
) -> None:
    """恢复仍处于可恢复窗口内的 suppressed 记忆。"""
    svc = _build_service(ctx, vault, db)
    record = svc.restore(memory_id, boundary=boundary, actor="cli")
    if as_json:
        _echo_json(record.to_dict())
    else:
        click.echo(f"已恢复：{_format_record_line(record)}")


@memory_group.command(name="recall")
@click.argument("query")
@click.option(
    "--cwd",
    type=click.Path(file_okay=False, path_type=Path),
    default=None,
    help="用于解析边界与项目的目录（默认当前目录）",
)
@click.option("--boundary", type=str, default=None, help="显式指定边界名")
@click.option("--project", type=str, default=None, help="显式指定项目 slug")
@click.option("--kind", type=click.Choice(MEMORY_KINDS), default=None, help="按类型过滤")
@click.option("--limit", type=int, default=8, show_default=True, help="返回条数上限")
@click.option("--include-candidates", is_flag=True, default=False, help="包含未确认候选")
@click.option("--include-history", is_flag=True, default=False, help="包含已替代的历史版本")
@click.option("--as-of", type=str, default=None, help="按时点过滤（YYYY-MM-DD 或 ISO 时间）")
@click.option("--json", "as_json", is_flag=True, default=False, help="以 JSON 格式输出")
@_vault_db_options
@click.pass_context
def memory_recall(
    ctx: click.Context,
    query: str,
    cwd: Path | None,
    boundary: str | None,
    project: str | None,
    kind: str | None,
    limit: int,
    include_candidates: bool,
    include_history: bool,
    as_of: str | None,
    as_json: bool,
    vault: Path | None,
    db: Path | None,
) -> None:
    """在当前信任边界内执行只读混合召回（FTS5 BM25 + 可选语义余弦）。"""
    svc = _build_service(ctx, vault, db)
    effective_cwd = cwd if (cwd is not None or boundary is not None) else Path(".")
    results = svc.recall(
        query,
        cwd=effective_cwd,
        boundary=boundary,
        project=project,
        kind=cast("MemoryKind | None", kind),
        limit=limit,
        include_candidates=include_candidates,
        include_history=include_history,
        as_of=as_of,
    )
    if as_json:
        _echo_json([r.to_dict() for r in results])
        return
    if not results:
        click.echo("未召回匹配的记忆。")
        return
    for idx, hit in enumerate(results, start=1):
        stale_tag = " [stale]" if hit.stale else ""
        via = ",".join(hit.matched_by)
        line = _format_record_line(hit.memory)
        click.echo(f"{idx}. ({hit.score:.4f} via {via}){stale_tag} {line}")


@memory_group.command(name="import")
@click.option(
    "--source",
    type=click.Choice(("claude", "codex", "all")),
    default="all",
    show_default=True,
    help="导入来源：claude | codex | all",
)
@click.option(
    "--apply",
    "apply_import",
    is_flag=True,
    default=False,
    help="实际写入候选记忆（默认仅 dry-run 预览，不写数据库）",
)
@click.option(
    "--claude-dir",
    type=click.Path(file_okay=False, path_type=Path),
    default=None,
    help="Claude projects 目录（默认 ~/.claude/projects）",
)
@click.option(
    "--codex-dir",
    type=click.Path(file_okay=False, path_type=Path),
    default=None,
    help="Codex memories 目录（默认 ~/.codex/memories）",
)
@click.option("--json", "as_json", is_flag=True, default=False, help="以 JSON 格式输出")
@_vault_db_options
@click.pass_context
def memory_import(
    ctx: click.Context,
    source: str,
    apply_import: bool,
    claude_dir: Path | None,
    codex_dir: Path | None,
    as_json: bool,
    vault: Path | None,
    db: Path | None,
) -> None:
    """单向只读扫描并导入 Claude Code / Codex 原生记忆（默认 dry-run 预览）。"""
    svc = _build_service(ctx, vault, db)
    boundaries = svc.boundaries_config()

    resolved_claude = (
        claude_dir.resolve()
        if claude_dir is not None
        else Path(os.path.expanduser("~/.claude/projects")).resolve()
    )
    resolved_codex = (
        codex_dir.resolve()
        if codex_dir is not None
        else Path(os.path.expanduser("~/.codex/memories")).resolve()
    )

    raw_candidates: list[ImportCandidate] = []
    if source in ("claude", "all"):
        raw_candidates.extend(scan_claude_memories(resolved_claude, boundaries))
    if source in ("codex", "all"):
        raw_candidates.extend(scan_codex_memories(resolved_codex, boundaries))

    # Re-index sequentially across combined sources.
    candidates = [
        ImportCandidate(
            index=i,
            source=c.source,
            locator=c.locator,
            kind=c.kind,
            content=c.content,
            boundary=c.boundary,
            scope=c.scope,
            project=c.project,
            canonical_key=c.canonical_key,
            title=c.title,
            skip_reason=c.skip_reason,
        )
        for i, c in enumerate(raw_candidates)
    ]

    report = import_candidates(svc, candidates, dry_run=not apply_import)
    if as_json:
        _echo_json(report.to_dict())
        return

    mode_label = (
        "已写入候选记忆"
        if apply_import
        else "预览模式（dry-run，未写入数据库；加 --apply 执行导入）"
    )
    click.echo(
        f"{mode_label}：可导入 {len(report.to_import)} 条，"
        f"重复跳过 {len(report.skipped_duplicate)} 条，"
        f"墓碑拦截 {len(report.skipped_tombstoned)} 条，"
        f"敏感拦截 {len(report.skipped_sensitive)} 条，"
        f"边界拒绝 {len(report.skipped_denied)} 条。"
    )
    for cand in report.to_import:
        click.echo(
            f"  [#{cand.index}] [{cand.kind}] <{cand.boundary} | {cand.scope}> "
            f"({cand.source}:{cand.locator}) {cand.content}"
        )


@memory_group.command(name="export-view")
@click.option(
    "--out",
    "out_dir",
    type=click.Path(file_okay=False, path_type=Path),
    default=None,
    help="导出目录（默认 <vault>/.kg/memory/view/，禁止指向 VAULT_ENTRY_DIRS）",
)
@click.option(
    "--include-non-exportable",
    is_flag=True,
    default=False,
    help="显式包含 exportable=false 的边界（如 work）",
)
@click.option("--json", "as_json", is_flag=True, default=False, help="以 JSON 格式输出")
@_vault_db_options
@click.pass_context
def memory_export_view(
    ctx: click.Context,
    out_dir: Path | None,
    include_non_exportable: bool,
    as_json: bool,
    vault: Path | None,
    db: Path | None,
) -> None:
    """导出只读 Markdown 记忆视图（默认跳过非导出边界如 work）。"""
    svc = _build_service(ctx, vault, db)
    files = svc.export_view(
        out_dir=out_dir,
        include_non_exportable=include_non_exportable,
    )
    if as_json:
        _echo_json({"files": [str(p) for p in files]})
        return
    if not files:
        click.echo("暂无可导出的活跃记忆。")
        return
    for path in files:
        click.echo(f"已导出：{path}")


@memory_group.command(name="l0-preview")
@click.option(
    "--cwd",
    type=click.Path(file_okay=False, path_type=Path),
    default=None,
    help="用于解析边界与项目的目录（默认当前目录）",
)
@click.option("--boundary", type=str, default=None, help="显式指定边界名")
@click.option("--project", type=str, default=None, help="显式指定项目 slug")
@click.option("--max-global", type=int, default=8, show_default=True, help="边界级最大条数")
@click.option("--max-project", type=int, default=8, show_default=True, help="项目级最大条数")
@click.option("--max-chars", type=int, default=2400, show_default=True, help="总字符预算")
@click.option("--json", "as_json", is_flag=True, default=False, help="以 JSON 格式输出")
@_vault_db_options
@click.pass_context
def memory_l0_preview(
    ctx: click.Context,
    cwd: Path | None,
    boundary: str | None,
    project: str | None,
    max_global: int,
    max_project: int,
    max_chars: int,
    as_json: bool,
    vault: Path | None,
    db: Path | None,
) -> None:
    """预览当前目录对应的 L0 开场常驻快照与预算哈希。"""
    svc = _build_service(ctx, vault, db)
    effective_cwd = cwd if (cwd is not None or boundary is not None) else Path(".")
    snap = svc.l0_snapshot(
        cwd=effective_cwd,
        boundary=boundary,
        project=project,
        max_global=max_global,
        max_project=max_project,
        max_chars=max_chars,
    )
    if as_json:
        _echo_json(snap.to_dict())
        return
    click.echo(
        f"L0 快照 <{snap.boundary} | project={snap.project or '-'}> "
        f"hash={snap.snapshot_hash} chars={snap.total_chars}/{max_chars}"
    )
    if snap.rendered_text:
        click.echo(snap.rendered_text)
    else:
        click.echo("（当前无生效中的 L0 记忆）")


@memory_group.command(name="audit")
@click.option("--boundary", type=str, default=None, help="按边界过滤")
@click.option("--limit", type=int, default=50, show_default=True, help="返回条数上限")
@click.option("--json", "as_json", is_flag=True, default=False, help="以 JSON 格式输出")
@_vault_db_options
@click.pass_context
def memory_audit(
    ctx: click.Context,
    boundary: str | None,
    limit: int,
    as_json: bool,
    vault: Path | None,
    db: Path | None,
) -> None:
    """查看原子记忆的不可变审计日志。"""
    svc = _build_service(ctx, vault, db)
    events = svc.audit_events(boundary=boundary, limit=limit)
    if as_json:
        _echo_json([ev.to_dict() for ev in events])
        return
    if not events:
        click.echo("暂无审计事件。")
        return
    for ev in events:
        detail = json.dumps(ev.detail, ensure_ascii=False, sort_keys=True)
        click.echo(
            f"#{ev.id} ts={ev.ts} actor={ev.actor} action={ev.action} "
            f"boundary={ev.boundary or '-'} memory={ev.memory_id or '-'} {detail}"
        )


if __name__ == "__main__":
    memory_group()
