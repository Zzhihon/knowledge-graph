"""Shared read-only plane query functions used by both HTTP routes and MCP tools.

Keeping these query projections inside `kg.plane` decouples `kg.mcp` from FastAPI HTTP route
modules (`agents.api_routes.*`) while guaranteeing that kg-web and MCP return identical views.
"""

from __future__ import annotations

import statistics
import time
from contextlib import contextmanager
from datetime import datetime
from typing import TYPE_CHECKING, Any

import yaml

from kg.plane.progress import WAITING_WINDOW
from kg.plane.store import connect_readonly, list_resources, list_signals

if TYPE_CHECKING:
    import sqlite3
    from collections.abc import Iterable, Iterator, Mapping, Sequence
    from pathlib import Path

DAY = 86400
DEFAULT_PERIOD = 300  # an unknown collector is assumed to run every 5 minutes
MIN_PERIOD = 60
STALE_PERIODS = 2
INDEX_MAX_AGE = 2 * DAY  # the index is updated nightly; two days without a success is 过期

SESSIONS_COLLECTOR = "sessions"
SESSIONS_PERIOD = 300  # the collector runs every 5 minutes
_STAGE_ORDER = {"waiting": 0, "active": 1, "stalled": 2, "idle": 3, "done": 4}

WORDS = {"up": "正常", "down": "异常", "asleep": "休眠", "unknown": "未知", "stale": "过期"}


@contextmanager
def _open_ro(path: Path) -> Iterator[sqlite3.Connection]:
    # Opened and closed inside one call, on one thread: avoids sqlite3 cross-thread close issues.
    conn = connect_readonly(path if path.exists() else ":memory:")
    try:
        yield conn
    finally:
        conn.close()


def _unix(value: Any) -> int:
    if isinstance(value, (int, float)):
        return int(value)
    if isinstance(value, str) and value:
        try:
            return int(datetime.fromisoformat(value.replace("Z", "+00:00")).timestamp())
        except ValueError:
            return 0
    return 0


# ── Projects & sessions board queries ───────────────────────────────────────────────────────────


def _session_row_item(row: dict[str, Any]) -> dict[str, Any]:
    return {
        **row["attrs"],
        "id": row["id"],
        "status": row["status"],
        "last_seen": row["last_seen"],
    }


def _freshness(rows: list[dict[str, Any]], now: int) -> dict[str, Any]:
    collected = max((r["last_seen"] for r in rows), default=None)
    return {
        "collected_at": collected,
        # Two missed runs: the board may no longer reflect the machine.
        "stale": collected is None or now - collected > 2 * SESSIONS_PERIOD + 60,
    }


def query_projects(db: Path, *, now: int | None = None) -> dict[str, Any]:
    """Projects in progress, with what needs you on top (waiting sessions, stalled projects)."""
    now = int(time.time()) if now is None else int(now)
    with _open_ro(db) as conn:
        projects = [
            _session_row_item(r)
            for r in list_resources(conn, kind="project", source=SESSIONS_COLLECTOR)
        ]
        sessions = [
            _session_row_item(r)
            for r in list_resources(conn, kind="session", source=SESSIONS_COLLECTOR)
        ]
    projects.sort(
        key=lambda p: (_STAGE_ORDER.get(p.get("stage", ""), 9), -(p.get("last_action") or 0))
    )
    waiting = sorted(
        (
            s
            for s in sessions
            if s.get("state") == "waiting" and now - (s.get("last_active") or 0) <= WAITING_WINDOW
        ),
        key=lambda s: -(s.get("last_active") or 0),
    )
    stalled = [p for p in projects if p.get("stage") == "stalled"]
    return {
        "items": projects,
        "count": len(projects),
        "attention": {
            "waiting": waiting,
            "stalled": stalled,
            "waiting_older": sum(1 for s in sessions if s.get("state") == "waiting")
            - len(waiting),
        },
        **_freshness(projects + sessions, now),
    }


def query_sessions(
    db: Path,
    *,
    project: str | None = None,
    state: str | None = None,
    limit: int = 200,
    now: int | None = None,
) -> dict[str, Any]:
    """Sessions of the last 7 days, most recent first."""
    now = int(time.time()) if now is None else int(now)
    with _open_ro(db) as conn:
        rows = [
            _session_row_item(r)
            for r in list_resources(conn, kind="session", source=SESSIONS_COLLECTOR)
        ]
    items = [
        s
        for s in rows
        if (project is None or s.get("project") == project)
        and (state is None or s.get("state") == state)
    ]
    items.sort(key=lambda s: -(s.get("last_active") or 0))
    return {"items": items[:limit], "count": len(items), **_freshness(rows, now)}


# ── Health pills & plane health projection ──────────────────────────────────────────────────────


def group_status(statuses: Iterable[str | None]) -> str:
    """Latest statuses of a group -> up / down / asleep / unknown for one pill.

    Any down or degraded member makes the pill 异常; all asleep is 休眠; otherwise any up is 正常.
    """
    seen = [s or "unknown" for s in statuses]
    if any(s in ("down", "degraded") for s in seen):
        return "down"
    if seen and all(s == "asleep" for s in seen):
        return "asleep"
    if any(s == "up" for s in seen):
        return "up"
    return "unknown"


def availability(signals: Iterable[Any]) -> float | None:
    """Share of up readings among readings that say up or not (asleep / unknown don't count).

    Hourly rollups count as `samples` readings. None when nothing in the window says either way.
    """
    up = total = 0
    for s in signals:
        weight = max(int(getattr(s, "samples", 0) or 0), 1)
        if s.status == "up":
            up += weight
            total += weight
        elif s.status in ("down", "degraded"):
            total += weight
    return round(up / total, 4) if total else None


def infer_period(timestamps: Iterable[int], default: int = DEFAULT_PERIOD) -> int:
    """How often a collector reports: the median gap between its distinct report times."""
    ts = sorted({int(t) for t in timestamps})
    gaps = [b - a for a, b in zip(ts, ts[1:], strict=False) if b > a]
    if not gaps:
        return default
    return max(int(statistics.median(gaps)), MIN_PERIOD)


def is_stale(last: int | None, period: int, now: int) -> bool:
    """True when the collector has missed more than two reports (or never reported)."""
    if not last:
        return True
    return now - last > STALE_PERIODS * period


def health_pill(
    pid: str,
    label: str,
    resources: Sequence[Mapping[str, Any]],
    signals: Mapping[str, list[Any]],
    now: int,
    *,
    planned: int | None = None,
) -> dict[str, Any]:
    """One pill from a group of resources and their last 24 hours of signals."""
    pill: dict[str, Any] = {"id": pid, "label": label, "count": len(resources)}
    if not resources:
        if planned:
            return {**pill, "status": "planned", "issue": planned, "text": f"规划中 #{planned}"}
        return {**pill, "status": "unknown", "text": "未知", "reason": "还没有采集数据"}
    status = group_status(r.get("status") for r in resources)
    bad = [r["name"] or r["id"] for r in resources if r.get("status") in ("down", "degraded")]
    flat = [s for r in resources for s in signals.get(r["id"], [])]
    last = max((int(r.get("status_ts") or r.get("last_seen") or 0) for r in resources), default=0)
    period = infer_period(s.ts for s in flat)
    return {
        **pill,
        "status": status,
        "text": WORDS[status],
        "down": bad[:5],
        "availability": availability(flat),
        "last": last or None,
        "period": period,
        "stale": is_stale(last, period, now),
    }


def _matches(rid: str, patterns: list[str]) -> bool:
    return any(rid == p or rid.startswith(p) for p in patterns)


def _plane_config(vault: Path) -> dict[str, Any]:
    file = vault / ".kg" / "plane" / "config.yaml"
    if not file.exists():
        return {}
    raw = yaml.safe_load(file.read_text(encoding="utf-8")) or {}
    return raw.get("overview") or {}


def index_pill(
    status: Mapping[str, Any],
    mark: Mapping[str, Any],
    pending: int | None,
    missing: str | None,
    now: int,
) -> dict[str, Any]:
    """正常 / 异常 / 过期 for the search index."""
    pill: dict[str, Any] = {
        "id": "index",
        "label": "索引",
        "availability": None,
        "stale": False,
        "pending": pending,
    }
    last = _unix(status.get("last_success")) or None
    pill["last"] = last
    error = status.get("error") if isinstance(status.get("error"), dict) else None
    if missing:
        return {**pill, "status": "down", "text": WORDS["down"], "reason": missing}
    if status.get("ok") is False:
        why = (error or {}).get("message") or "上次建索引失败"
        return {**pill, "status": "down", "text": WORDS["down"], "reason": str(why)[:200]}
    since = int(mark.get("since") or 0)
    if mark.get("stale") and (last is None or last < since):
        return {
            **pill,
            "status": "stale",
            "text": WORDS["stale"],
            "reason": str(mark.get("reason") or "事故把索引标成过期")[:200],
        }
    if last is None:
        return {
            **pill,
            "status": "unknown",
            "text": WORDS["unknown"],
            "reason": "还没有成功建过索引的记录",
        }
    if now - last > INDEX_MAX_AGE:
        return {
            **pill,
            "status": "stale",
            "text": WORDS["stale"],
            "reason": f"{(now - last) // DAY} 天没有成功更新",
        }
    return {**pill, "status": "up", "text": WORDS["up"]}


def read_index(vault: Path) -> tuple[dict[str, Any], dict[str, Any], int | None, str | None]:
    """What `kg index status --json` reads: status.json, the stale mark and the pending files."""
    from kg.plane.heal.index_status import read_index_status
    from kg.retrieval.errors import RetrievalError
    from kg.retrieval.index import Index

    index = Index(vault)
    status = index.status()
    mark = read_index_status(vault).__dict__
    try:
        pending: int | None = index.pending().count
        missing = None
    except RetrievalError as exc:
        pending, missing = None, str(exc)
    return status, mark, pending, missing


def index_pill_safe(vault: Path, now: int) -> dict[str, Any]:
    """The index pill; a broken status file turns only this pill red, not the health strip."""
    try:
        return index_pill(*read_index(vault), now)
    except Exception as exc:
        return {
            "id": "index",
            "label": "索引",
            "availability": None,
            "stale": False,
            "status": "down",
            "text": WORDS["down"],
            "reason": f"读不了索引状态：{type(exc).__name__}: {exc}"[:400],
        }


def plane_health(db: Path, vault: Path, now: int) -> list[dict[str, Any]]:
    """Egress, key local services and the index. The first two come from the state store."""
    cfg = _plane_config(vault)
    key = [str(p) for p in cfg.get("key_services") or []]
    with _open_ro(db) as conn:
        egress = list_resources(conn, kind="egress")
        services = list_resources(conn, kind="service")
        if key:
            services = [r for r in services if _matches(r["id"], key)]
        out = []
        for pid, label, res in (("egress", "出口", egress), ("services", "本地服务", services)):
            sig = {r["id"]: list_signals(conn, r["id"], since=now - DAY) for r in res}
            out.append(health_pill(pid, label, res, sig, now))
    out.append(index_pill_safe(vault, now))
    return out
