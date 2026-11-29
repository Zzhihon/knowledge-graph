"""`kg eval` handlers: mine candidate questions, score retrievers, benchmark backends & MCP RSS."""

from __future__ import annotations

import json
import sys
from dataclasses import asdict
from datetime import datetime, timedelta
from typing import TYPE_CHECKING

import click
from rich.table import Table

from kg.capture.scan import TZ, load_capture_config
from kg.eval.retrieval import (
    LOCAL_RETRIEVERS,
    RETRIEVERS,
    bm25_retriever,
    current_retriever,
    eval_dir,
    load_cases,
    local_retriever,
    mine,
    score,
)
from kg.eval.vault_backend_eval import compare_vault_backends, measure_mcp_rss
from kg.infrastructure.config.loader import load_config
from kg.plane.store import db_path
from kg.retrieval.errors import RetrievalError

if TYPE_CHECKING:
    from pathlib import Path

    from rich.console import Console


def run_eval_mine_command(*, days: int, limit: int, console: Console) -> None:
    vault = load_config().vault_path
    config = load_capture_config(vault)
    since = datetime.now(TZ) - timedelta(days=days)
    found = mine(config, since=since, limit=limit)
    out = eval_dir(vault) / "candidates.jsonl"
    with out.open("w", encoding="utf-8") as f:
        for c in found:
            f.write(json.dumps(asdict(c), ensure_ascii=False) + "\n")
    by_project: dict[str, int] = {}
    for c in found:
        by_project[c.project] = by_project.get(c.project, 0) + 1
    console.print(f"挖到 {len(found)} 个候选问题（最近 {days} 天），写到 {out}")
    console.print(
        "按项目："
        + "，".join(f"{p} {n}" for p, n in sorted(by_project.items(), key=lambda x: -x[1]))
    )


def run_eval_run_command(*, retriever: str, console: Console, tag: str = "") -> None:
    """Score one retriever (or "all") and write `report-<time>-<name>[-<tag>].json`.

    An index that cannot be opened (missing, stale, model not cached) is reported as every
    case erroring, with the reason, rather than aborting the run.
    """
    vault = load_config().vault_path
    path = eval_dir(vault) / "retrieval.jsonl"
    if not path.exists():
        console.print(f"[red]还没有评测集：{path}[/]（先 kg eval mine，再标注应命中的条目）")
        sys.exit(1)
    cases = load_cases(path)
    names = RETRIEVERS if retriever == "all" else (retriever,)
    stamp = datetime.now(TZ).strftime("%Y%m%d-%H%M%S")
    for name in names:
        closer = None
        if name == "bm25":
            run, closer = bm25_retriever()
        elif name in LOCAL_RETRIEVERS:
            try:
                run, closer = local_retriever(name)
            except Exception as exc:  # the reason shows up once per case in the report
                run = _failing(exc)
        else:
            run = current_retriever()
        try:
            result = score(name, run, cases)
        finally:
            if closer:
                closer()
        suffix = f"-{tag}" if tag else ""
        report = eval_dir(vault) / f"report-{stamp}-{name}{suffix}.json"
        report.write_text(
            json.dumps(asdict(result), ensure_ascii=False, indent=1), encoding="utf-8"
        )
        console.print(
            f"{name + suffix:14s} 题数 {result.cases}  hit@1 {result.hit1:.2f}  "
            f"recall@5 {result.recall5:.2f}  "
            f"recall@10 {result.recall10:.2f}  MRR@10 {result.mrr10:.2f}  出错 {result.errors}  "
            f"{result.seconds}s  p50 {result.p50_ms}ms  p95 {result.p95_ms}ms  → {report.name}"
        )


def _failing(exc: Exception):  # type: ignore[no-untyped-def]
    def run(q: str, k: int) -> list[str]:
        raise exc

    return run


def _fmt_ms(val: float | None) -> str:
    return "-" if val is None else f"{val:.1f} ms"


def _fmt_rss(val: float | None) -> str:
    return "-" if val is None else f"{val:+.2f} MB"


def run_eval_backends_command(
    *,
    dataset: Path | None = None,
    out: Path | None = None,
    as_json: bool = False,
    console: Console,
) -> None:
    """Compare LanceDB vs SQLite FTS5 + float32 BLOB + numpy on the same corpus and dataset."""
    vault = load_config().vault_path
    dataset_path = dataset or (eval_dir(vault) / "retrieval.jsonl")
    if not dataset_path.exists():
        console.print(
            f"[red]还没有评测集：{dataset_path}[/]（先 kg eval mine，再标注应命中的条目）"
        )
        sys.exit(1)

    cases = load_cases(dataset_path)
    try:
        report = compare_vault_backends(vault, cases=cases)
    except RetrievalError as exc:
        console.print(f"[red]{exc.message}[/]")
        if exc.hint:
            console.print(f"[dim]提示：{exc.hint}[/]")
        sys.exit(1)

    payload = json.dumps(report.to_dict(), ensure_ascii=False, indent=2)
    stamp = datetime.now(TZ).strftime("%Y%m%d-%H%M%S")
    saved_path: Path | None = out
    if saved_path is None and not as_json:
        saved_path = eval_dir(vault) / f"backend-compare-{stamp}.json"
    if saved_path is not None:
        saved_path.parent.mkdir(parents=True, exist_ok=True)
        saved_path.write_text(payload, encoding="utf-8")

    if as_json:
        click.echo(payload)
        return

    table = Table(
        title=f"Vault 检索后端对比（{report.cases} 题 · {report.chunk_count} 块 · "
        f"{report.vector_dim}d · {report.model}）",
        show_lines=True,
    )
    table.add_column("指标", style="cyan")
    table.add_column("LanceDB", justify="right")
    table.add_column("SQLite + numpy", justify="right")

    ld = report.lancedb
    sq = report.sqlite_numpy
    table.add_row("hit@1", f"{ld.hit1:.3f}", f"{sq.hit1:.3f}")
    table.add_row("recall@5", f"{ld.recall5:.3f}", f"{sq.recall5:.3f}")
    table.add_row("recall@10", f"{ld.recall10:.3f}", f"{sq.recall10:.3f}")
    table.add_row("MRR@10", f"{ld.mrr10:.3f}", f"{sq.mrr10:.3f}")
    table.add_row("报错数", str(ld.errors), str(sq.errors))
    table.add_row("冷启动首查", _fmt_ms(ld.cold_ms), _fmt_ms(sq.cold_ms))
    table.add_row("后端 p50 / p95", f"{_fmt_ms(ld.p50_ms)} / {_fmt_ms(ld.p95_ms)}",
                  f"{_fmt_ms(sq.p50_ms)} / {_fmt_ms(sq.p95_ms)}")
    table.add_row("端到端 p50 / p95", f"{_fmt_ms(ld.e2e_p50_ms)} / {_fmt_ms(ld.e2e_p95_ms)}",
                  f"{_fmt_ms(sq.e2e_p50_ms)} / {_fmt_ms(sq.e2e_p95_ms)}")
    table.add_row("磁盘占用", f"{ld.disk_mb:.2f} MB ({ld.disk_bytes:,} B)",
                  f"{sq.disk_mb:.2f} MB ({sq.disk_bytes:,} B)")
    table.add_row("建库耗时", "-", f"{sq.build_seconds:.3f} s" if sq.build_seconds is not None
                  else "-")
    table.add_row("RSS 增量", _fmt_rss(ld.rss_delta_mb), _fmt_rss(sq.rss_delta_mb))
    console.print(table)

    verdict_style = "green" if report.verdict.migrate_recommended else "yellow"
    console.print(f"[{verdict_style}]结论：{report.verdict.rationale}[/]")
    if saved_path is not None:
        console.print(f"[dim]完整报告已保存：{saved_path}[/]")


def run_eval_mcp_rss_command(
    *,
    query: str | None = None,
    out: Path | None = None,
    as_json: bool = False,
    console: Console,
) -> None:
    """Spawn a real `kg mcp serve --profile readonly` stdio child and measure stage RSS."""
    vault = load_config().vault_path
    state_db = db_path(vault)
    try:
        report = measure_mcp_rss(vault, state_db, query=query)
    except Exception as exc:  # noqa: BLE001
        console.print(f"[red]MCP RSS 探测失败：{exc}[/]")
        sys.exit(1)

    payload = json.dumps(report.to_dict(), ensure_ascii=False, indent=2)
    stamp = datetime.now(TZ).strftime("%Y%m%d-%H%M%S")
    saved_path: Path | None = out
    if saved_path is None and not as_json:
        saved_path = eval_dir(vault) / f"mcp-rss-{stamp}.json"
    if saved_path is not None:
        saved_path.parent.mkdir(parents=True, exist_ok=True)
        saved_path.write_text(payload, encoding="utf-8")

    if as_json:
        click.echo(payload)
        return

    table = Table(
        title=f"MCP stdio 子进程实测 RSS（profile={report.profile} · pid={report.pid}）",
        show_lines=True,
    )
    table.add_column("阶段", style="cyan")
    table.add_column("RSS (MB)", justify="right")
    table.add_column("耗时 (ms)", justify="right")
    table.add_column("状态", justify="center")
    for stage in report.stages.values():
        status = "[green]ok[/]" if stage.ok else f"[red]{stage.tool_error or 'error'}[/]"
        if stage.ok and stage.tool_error:
            status = f"[yellow]{stage.tool_error}[/]"
        table.add_row(stage.stage, f"{stage.rss_mb:.2f}", f"{stage.latency_ms:.1f}", status)
    console.print(table)

    verdict_style = "yellow" if report.proxy_recommended else "green"
    console.print(f"[{verdict_style}]结论：{report.rationale}[/]")
    if saved_path is not None:
        console.print(f"[dim]完整报告已保存：{saved_path}[/]")
