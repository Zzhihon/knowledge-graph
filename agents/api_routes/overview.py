"""/api/overview: the first screen of kg-web in one request.

Each block reads its own source and fails on its own: when the hub is down, the incidents, the
health of local resources and today's daily brief still come back, and the hub's parts say why
they are empty. The ranking, the health pills and the staleness check are pure functions below,
so tests drive them with plain lists.

Sessions waiting for you and the in-progress cards come from the #5 board, recent artifacts
from #6, the index pill from the #7 index files plus the #9 stale mark. Each is read by calling
those modules' functions directly, never over HTTP. A block whose module is not built yet answers
`{"planned": <issue>}`; the page shows "规划中 #n".
"""

from __future__ import annotations

import re
import time
from datetime import datetime
from pathlib import Path  # noqa: TC003 - FastAPI resolves the annotations at runtime
from typing import TYPE_CHECKING, Annotated, Any

from fastapi import APIRouter, Depends

from agents.api_routes.hub import get_client
from agents.api_routes.plane import plane_db_path
from agents.autoloop import HubClient, HubError
from agents.local_guard import require_local
from kg.plane.queries import (
    DAY as DAY,
)
from kg.plane.queries import (
    DEFAULT_PERIOD as DEFAULT_PERIOD,
)
from kg.plane.queries import (
    INDEX_MAX_AGE as INDEX_MAX_AGE,
)
from kg.plane.queries import (
    MIN_PERIOD as MIN_PERIOD,
)
from kg.plane.queries import (
    STALE_PERIODS as STALE_PERIODS,
)
from kg.plane.queries import (
    WORDS as WORDS,
)
from kg.plane.queries import (
    _unix as _unix,
)
from kg.plane.queries import (
    availability as availability,
)
from kg.plane.queries import (
    group_status as group_status,
)
from kg.plane.queries import (
    health_pill as health_pill,
)
from kg.plane.queries import (
    index_pill as index_pill,
)
from kg.plane.queries import (
    index_pill_safe as index_pill_safe,
)
from kg.plane.queries import (
    infer_period as infer_period,
)
from kg.plane.queries import (
    is_stale as is_stale,
)
from kg.plane.queries import (
    plane_health as plane_health,
)
from kg.plane.queries import (
    query_projects,
)
from kg.plane.queries import (
    read_index as read_index,
)

if TYPE_CHECKING:
    from collections.abc import Callable, Iterable, Mapping

router = APIRouter(prefix="/overview", tags=["overview"], dependencies=[Depends(require_local)])

# ── Ranking what needs you ──────────────────────────────────────────────────────────────────────

# Lower comes first: a critical incident beats an open card, a card beats a warning, and a
# session waiting for an answer comes last (it waits for you, nothing is breaking).
URGENCY = {"critical": 0, "card": 1, "warning": 2, "info": 3, "session": 4}


def attention_items(cards: Iterable[Mapping[str, Any]], incidents: Iterable[Mapping[str, Any]],
                    sessions: Iterable[Mapping[str, Any]] = ()) -> list[dict[str, Any]]:
    """Open hub cards, open incidents and waiting sessions as one list, most urgent first.

    Within one urgency the oldest comes first: it has waited longest.
    """
    items: list[dict[str, Any]] = []
    for inc in incidents:
        if inc.get("closed_at"):
            continue
        sev = str(inc.get("severity") or "warning")
        items.append({
            "kind": "incident", "urgency": sev if sev in URGENCY else "warning",
            "id": inc.get("id"), "title": inc.get("summary") or inc.get("rule") or "未命名事故",
            "sub": f"{inc.get('resource_id', '')} · {inc.get('rule', '')}",
            "ts": int(inc.get("opened_at") or 0),
        })
    for card in cards:
        items.append({
            "kind": "card", "urgency": "card", "id": card.get("id"),
            "title": card.get("title") or f"卡片 #{card.get('id')}",
            "sub": card.get("rule") or "", "ask": card.get("kind") == "ask",
            "ts": _unix(card.get("createdAt")),
        })
    for s in sessions:
        items.append({
            "kind": "session", "urgency": "session", "id": s.get("id"),
            "title": s.get("title") or "等你回答的会话", "sub": s.get("project") or "",
            "ts": _unix(s.get("since")),
        })
    items.sort(key=lambda x: (URGENCY[x["urgency"]], x["ts"], str(x["id"])))
    return items


def hub_pill(state: Mapping[str, Any] | None, error: str | None) -> dict[str, Any]:
    pill: dict[str, Any] = {"id": "hub", "label": "自动化中台", "availability": None}
    if error is not None or state is None:
        return {**pill, "status": "down", "text": "异常", "reason": error or "没有返回"}
    agents = state.get("agents") or []
    off = [a.get("name") or a.get("id") for a in agents if not a.get("online")]
    status = "up" if not off else "down"
    note = (f"{len(agents)} 个 Agent 都在线" if not off
            else f"{len(off)}/{len(agents)} 个 Agent 离线")
    return {**pill, "status": status, "text": WORDS[status], "down": off[:5],
            "count": len(agents), "stale": False, "note": note}


# ── Today ───────────────────────────────────────────────────────────────────────────────────────

DAILY_DIR = Path("00-Index") / "Daily"
_LEAD = re.compile(r"^>\s*(?:一句话[：:]\s*)?(.+)$", re.M)
_CREATED = re.compile(r"^created:\s*['\"]?(\d{4}-\d{2}-\d{2})", re.M)


def daily_lead(vault: Path, today: str) -> dict[str, Any]:
    folder = vault / DAILY_DIR
    dates = sorted((f.stem for f in folder.glob("*.md")), reverse=True) if folder.is_dir() else []
    if not dates:
        return {"date": None, "today": False, "lead": ""}
    date = today if today in dates else dates[0]
    head = (folder / f"{date}.md").read_text(encoding="utf-8", errors="replace")[:4000]
    m = _LEAD.search(head)
    return {"date": date, "today": date == today, "lead": m.group(1).strip() if m else ""}


def fresh_today(vault: Path, today: str, start: float) -> int:
    """Entries created today. Only files touched today are opened, so this stays cheap."""
    from agents.utils import VAULT_ENTRY_DIRS

    n = 0
    for name in VAULT_ENTRY_DIRS:
        folder = vault / name
        if not folder.is_dir():
            continue
        for md in folder.rglob("*.md"):
            try:
                if md.stat().st_mtime < start:
                    continue
                with md.open(encoding="utf-8", errors="replace") as fh:
                    head = fh.read(3000)
            except OSError:
                continue
            m = _CREATED.search(head)
            if m and m.group(1) == today:
                n += 1
    return n


def automation_today(state: Mapping[str, Any]) -> dict[str, Any]:
    totals = state.get("totals") or {}
    today = (state.get("spending") or {}).get("today") or {}
    return {"rounds": totals.get("doneToday", 0), "running": totals.get("running", 0),
            "cost": today.get("cost", 0), "missingCost": today.get("missingCost", 0)}


# ── In progress (#5) and recent artifacts (#6) ──────────────────────────────────────────────────

INPROGRESS_LIMIT = 5
ARTIFACTS_LIMIT = 5
EXPIRING = 3 * DAY  # same window as the artifact center's "即将过期"
_MARKUP = re.compile(r"^[\s#>*\-`|]+|[*`]+")


def gist(text: str | None, limit: int = 120) -> str:
    """First non-empty line of an agent reply, without markdown marks: its conclusion."""
    for line in (text or "").splitlines():
        line = _MARKUP.sub("", line).strip()
        if line:
            return line if len(line) <= limit else line[: limit - 1] + "…"
    return ""


def waiting_sessions(board: Mapping[str, Any]) -> list[dict[str, Any]]:
    """The board's sessions waiting for an answer, shaped for `attention_items`."""
    out = []
    for s in (board.get("attention") or {}).get("waiting") or []:
        first = (s.get("last_user") or "").strip().splitlines()
        title = gist(first[0] if first else "", 60) or f"会话 {str(s.get('session_id', ''))[:8]}"
        sub = " · ".join(x for x in (s.get("project"), s.get("waiting_reason")) if x)
        out.append({"id": s.get("id"), "title": title, "project": sub,
                    "since": s.get("last_agent_ts") or s.get("last_active")})
    return out


def project_cards(board: Mapping[str, Any], limit: int = INPROGRESS_LIMIT) -> dict[str, Any]:
    """The most recently active projects of the board, newest first."""
    projects = sorted(board.get("items") or [], key=lambda p: -(p.get("last_action") or 0))
    cards = []
    for p in projects[:limit]:
        last = p.get("last_conclusion") or {}
        cards.append({
            "id": p.get("id"), "name": p.get("name"), "stage": p.get("stage"),
            "stage_label": p.get("stage_label"), "reason": p.get("reason") or "",
            "last_action": p.get("last_action"),
            "conclusion": gist(last.get("text")), "conclusion_ts": last.get("ts"),
            "dirty": int(p.get("dirty") or 0), "open_prs": p.get("open_prs"),
            "waiting": int((p.get("sessions") or {}).get("waiting") or 0),
        })
    return {"items": cards, "count": len(projects),
            "stale": bool(board.get("stale")), "collected_at": board.get("collected_at")}


def recent_artifacts(listing: Mapping[str, Any], now: int,
                     limit: int = ARTIFACTS_LIMIT) -> dict[str, Any]:
    """The newest artifacts with 已过期 / 即将过期 / 敏感 flags, and counts over all of them."""
    items = [a for a in listing.get("items") or [] if not a.get("gone_at")]

    def flags(a: Mapping[str, Any]) -> dict[str, Any]:
        attrs = a.get("attrs") or {}
        expires = attrs.get("expires_at")
        public = attrs.get("visibility") == "public"
        return {"expires_at": expires, "expired": bool(expires and expires <= now),
                "expiring": bool(expires and now < expires <= now + EXPIRING),
                "sensitive": a.get("sensitive"), "public_sensitive": bool(a.get("sensitive"))
                and public}

    out = []
    for a in items[:limit]:
        attrs = a.get("attrs") or {}
        out.append({
            "id": a.get("id"), "title": attrs.get("title") or a.get("name") or a.get("id"),
            "adapter": attrs.get("adapter"), "visibility": attrs.get("visibility"),
            "project": attrs.get("project"),
            "updated": attrs.get("updated_at") or a.get("first_seen"),
            "incidents": len(a.get("incidents") or []), **flags(a),
        })
    every = [flags(a) for a in items]
    return {"items": out, "count": len(items),
            "expired": sum(f["expired"] for f in every),
            "expiring": sum(f["expiring"] for f in every),
            "sensitive": sum(bool(f["sensitive"]) for f in every),
            "public_sensitive": sum(f["public_sensitive"] for f in every)}


def read_board(db: Path) -> dict[str, Any]:
    return query_projects(db)


def read_artifacts(db: Path, vault: Path) -> dict[str, Any]:
    from agents.api_routes.artifacts import get_artifacts
    from kg.plane.collectors.artifacts import load_artifacts_config

    return get_artifacts(db, load_artifacts_config(vault), gone=False)


# ── The endpoint ────────────────────────────────────────────────────────────────────────────────


def overview_vault() -> Path:
    from agents.config import load_config

    return load_config().vault_path


def _why(exc: Exception) -> str:
    return f"{type(exc).__name__}: {exc}"[:400]


def _block(fn: Callable[[], dict[str, Any]]) -> dict[str, Any]:
    try:
        return {"ok": True, **fn()}
    except Exception as exc:  # one block failing must not take the page down
        return {"ok": False, "error": _why(exc)}


def _fetch(fn: Callable[[], Any]) -> tuple[Any, str | None]:
    try:
        return fn(), None
    except Exception as exc:
        return None, _why(exc)


@router.get("")
def overview(
    client: Annotated[HubClient, Depends(get_client)],
    db: Annotated[Path, Depends(plane_db_path)],
    vault: Annotated[Path, Depends(overview_vault)],
) -> dict[str, Any]:
    now = int(time.time())
    local = datetime.now().astimezone()
    today = local.strftime("%Y-%m-%d")
    start = local.replace(hour=0, minute=0, second=0, microsecond=0).timestamp()

    hub_state: dict[str, Any] | None = None
    hub_error: str | None = None
    try:
        hub_state = client.call("GET", "/v1/state")
    except HubError as exc:
        hub_error = exc.message
    except Exception as exc:
        hub_error = _why(exc)

    incidents: list[dict[str, Any]] | None = None
    incident_error: str | None = None
    try:
        from kg.plane.store import connect_readonly, list_incidents

        conn = connect_readonly(db if db.exists() else ":memory:")
        try:
            incidents = list_incidents(conn, open_only=True, limit=200)
        finally:
            conn.close()
    except Exception as exc:
        incident_error = _why(exc)

    # Read once: waiting sessions go to "needs you", the projects to "in progress".
    board, board_error = _fetch(lambda: read_board(db))

    errors = {k: v for k, v in (("hub", hub_error), ("incidents", incident_error),
                                ("sessions", board_error)) if v}
    items = attention_items((hub_state or {}).get("cards") or [], incidents or [],
                            waiting_sessions(board) if board else [])
    attention = {"ok": not errors, "items": items[:20], "count": len(items), "errors": errors}

    health = _block(
        lambda: {"pills": [*plane_health(db, vault, now), hub_pill(hub_state, hub_error)]})

    def automation() -> dict[str, Any]:
        if hub_state is None:
            raise RuntimeError(f"读不到中台：{hub_error}")
        return automation_today(hub_state)

    return {
        "now": now,
        "today": today,
        "attention": attention,
        "health": health,
        "incidents": ({"ok": True, "open": len(incidents)} if incidents is not None
                      else {"ok": False, "error": incident_error}),
        "daily": _block(lambda: daily_lead(vault, today)),
        "automation": _block(automation),
        "fresh": _block(lambda: {"count": fresh_today(vault, today, start)}),
        "inprogress": ({"ok": True, **project_cards(board)} if board is not None
                       else {"ok": False, "error": board_error}),
        "artifacts": _block(lambda: recent_artifacts(read_artifacts(db, vault), now)),
    }
