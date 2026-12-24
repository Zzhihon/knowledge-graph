"""In-progress board endpoints: projects and sessions the `sessions` collector wrote.

Reads the same state store as `agents/api_routes/plane.py` (and honours its `plane_db_path`
override). Never creates the store: before the first collect every list is empty.
"""

from __future__ import annotations

import time
from pathlib import Path  # noqa: TC003 - FastAPI resolves the annotations at runtime
from typing import Annotated, Any

from fastapi import APIRouter, Depends, Query

from agents.api_routes.plane import plane_db_path
from kg.plane.queries import (
    SESSIONS_COLLECTOR as COLLECTOR,
)
from kg.plane.queries import (
    SESSIONS_PERIOD as PERIOD,
)
from kg.plane.queries import (
    query_projects,
    query_sessions,
)

__all__ = ["COLLECTOR", "PERIOD", "DbPath", "get_projects", "get_sessions", "router"]

router = APIRouter(prefix="/plane", tags=["plane"])

DbPath = Annotated[Path, Depends(plane_db_path)]


@router.get("/projects")
def get_projects(path: DbPath) -> dict[str, Any]:
    """Projects in progress, with what needs you on top (waiting sessions, stalled projects)."""
    return query_projects(path, now=int(time.time()))


@router.get("/sessions")
def get_sessions(
    path: DbPath,
    project: str | None = Query(None, description="项目名"),
    state: str | None = Query(None, description="working/waiting/done/interrupted"),
    limit: int = Query(200, ge=1, le=2000),
) -> dict[str, Any]:
    """Sessions of the last 7 days, most recent first."""
    return query_sessions(path, project=project, state=state, limit=limit, now=int(time.time()))
