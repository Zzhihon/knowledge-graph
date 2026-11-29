"""Session-start L0 brief: confirmed core rules/facts + live project status.

    kg mcp brief [--harness agy|codex|claude] [--cwd DIR]

Runs once per session start (naturally acting as a Frozen Snapshot for Prompt Cache stability).
Uses zero model loads (<1s), strictly enforces trust boundaries (`personal` vs `work`), budgets
output to <= 25 lines / <= 2400 chars (~1200 tokens), and scrubs every string before emitting.

When active L0 memories exist for `cwd`, wraps output in `<kg-brief snapshot=<sha8> boundary=...>`
so capture pipelines can strip injected context cleanly and avoid recall feedback loops.
When no L0 memories exist, preserves the exact legacy project-only brief format (<= 20 lines).
"""

from __future__ import annotations

import hashlib
from typing import TYPE_CHECKING, Any

from kg.mcp import tools

if TYPE_CHECKING:
    from pathlib import Path

MAX_LINES = 20
MAX_L0_LINES = 25
MAX_L0_CHARS = 2400
MAX_L0_STATUS_LINES = 12


def _line(text: Any, limit: int) -> str:
    return " ".join(tools.cut(text, limit).split())


def project_for_cwd(vault: Path, cwd: Path) -> str | None:
    """The board's project name for a folder, by the same allow list the collector uses."""
    from kg.capture.scan import load_capture_config, project_for

    try:
        config = load_capture_config(vault)
    except (FileNotFoundError, ValueError):
        return None
    return project_for(str(cwd), config)


def brief(plane: tools.Plane, project: str, *, max_lines: int = MAX_LINES) -> list[str]:
    status = tools.project_status(plane, project)
    if "error" in status:
        return []
    lines = [f"## kg：{status['project']} 的现状（{status.get('collected_at') or '未采集'}）"]
    head = f"- 阶段：{status.get('stage_label') or '?'}，{status.get('reason') or ''}"
    lines.append(head.rstrip("，"))
    kb = status.get("kb") or {}
    if kb.get("state"):
        lines.append(f"- 项目页：{kb['state']}（{kb.get('path')}）")
    last = status.get("last_conclusion") or {}
    if last.get("text"):
        lines.append(f"- 上次结论（{last.get('ts')}）：{_line(last['text'], 240)}")
    for s in status.get("active_sessions") or []:
        if s.get("state") == "waiting":
            lines.append(f"- 有会话在等你回答：{_line(s.get('last_user'), 80)}"
                         f"（{s.get('resume') or s.get('id')}）")
    repos = [r for r in status.get("repos") or [] if r.get("dirty") or r.get("ahead")]
    for r in repos[:3]:
        lines.append(f"- 仓库 {r['name']}（{r.get('branch')}）：{r.get('dirty') or 0} 处未提交，"
                     f"领先 {r.get('ahead') or 0}、落后 {r.get('behind') or 0}")
    if status.get("open_prs"):
        titles = "；".join(f"#{p.get('number')} {p.get('title')}" for p in status["prs"][:3])
        lines.append(f"- 未合并 PR {status['open_prs']} 个：{titles}")
    health = tools.plane_health(plane)
    for inc in health["open_incidents"]:
        if inc["severity"] in ("critical", "warning"):
            lines.append(f"- 未关闭事故 #{inc['id']}（{inc['severity']}）：{inc['summary']}，"
                         f"已 {inc['minutes_open']} 分钟")
    if last.get("text"):
        past = tools.similar_incidents(plane, last["text"], 2, with_entries=False)
        for inc in past["incidents"]:
            if not inc["open"] and inc["score"] >= 3:
                retro = (inc.get("retro") or {}).get("path")
                lines.append(f"- 以前遇到过：#{inc['id']} {inc['summary']}"
                             + (f"，复盘 {retro}" if retro else ""))
    if status.get("warning"):
        lines.append(f"- 注意：{status['warning']}")
    lines.append("细节用 kg MCP 工具 project_status / memory_recall / similar_incidents 查。")
    return lines[:max_lines]


def _l0_memory_snapshot(vault: Path, cwd: Path, memory_db: Path | None) -> Any | None:
    """Return L0Snapshot if `cwd` matches a boundary with active L0 memories, else None."""
    from kg.memory.model import BoundaryViolationError
    from kg.memory.service import MemoryService

    try:
        svc = MemoryService(vault=vault, db_path=memory_db)
        snap = svc.l0_snapshot(cwd=cwd, max_global=8, max_project=8, max_chars=1400)
    except (BoundaryViolationError, FileNotFoundError, ValueError):
        return None
    return snap if snap.rendered_text else None


def _trim_lines_to_budget(lines: list[str], *, max_lines: int, max_chars: int) -> list[str]:
    kept: list[str] = []
    used = 0
    for line in lines:
        if len(kept) >= max_lines:
            break
        extra = len(line) + (1 if kept else 0)
        if used + extra > max_chars:
            remaining = max_chars - used - (1 if kept else 0)
            if remaining >= 16:
                kept.append(line[:remaining - 1].rstrip() + "…")
            break
        kept.append(line)
        used += extra
    return kept


def run(
    vault: Path,
    db: Path,
    cwd: Path,
    *,
    memory_db: Path | None = None,
) -> str:
    from kg.mcp.scrub import scrubber_for

    snap = _l0_memory_snapshot(vault, cwd, memory_db)
    status_lines: list[str] = []
    if db.exists():
        project = project_for_cwd(vault, cwd)
        if project:
            plane = tools.Plane(vault=vault, db=db, cwd=cwd, memory_db=memory_db)
            status_lines = brief(
                plane, project, max_lines=MAX_L0_STATUS_LINES if snap is not None else MAX_LINES,
            )

    if snap is None:
        if not status_lines:
            return ""
        return scrubber_for(vault).text("\n".join(status_lines))

    mem_lines = [ln for ln in snap.rendered_text.splitlines() if ln.strip()]
    body_lines = list(mem_lines)
    if status_lines:
        body_lines.extend(status_lines)

    # Reserve 2 lines + ~70 chars for the `<kg-brief ...>` / `</kg-brief>` wrapper tags.
    inner_lines = _trim_lines_to_budget(
        body_lines,
        max_lines=MAX_L0_LINES - 2,
        max_chars=MAX_L0_CHARS - 80,
    )
    inner = "\n".join(inner_lines)
    digest = hashlib.sha256(inner.encode("utf-8")).hexdigest()[:8]
    wrapped = f"<kg-brief snapshot={digest} boundary={snap.boundary}>\n{inner}\n</kg-brief>"
    return scrubber_for(vault).text(wrapped)
