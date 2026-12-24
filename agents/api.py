"""FastAPI application for the Knowledge Graph Web UI.

Wraps existing agents/ modules as REST endpoints and serves
the built frontend as static files in production mode.
"""

from __future__ import annotations

from pathlib import Path

from fastapi import APIRouter, Depends, FastAPI
from fastapi.middleware.cors import CORSMiddleware
from fastapi.staticfiles import StaticFiles

from agents.api_routes import (
    artifacts,
    conversations,
    course_knowledge,
    distill,
    domains,
    egress,
    entries,
    eval_label,
    export,
    graph,
    health,
    hub,
    incidents,
    ingest,
    integrate,
    interview,
    library,
    memory,
    overview,
    plane,
    problems,
    quiz,
    rss,
    search,
    services,
    sessions,
    stats,
    sync,
    url_ingest,
)
from agents.local_guard import require_local_api

app = FastAPI(title="Knowledge Graph API", version="0.1.0")

app.add_middleware(
    CORSMiddleware,
    allow_origins=["http://localhost:5173", "http://localhost:8765"],
    allow_credentials=True,
    allow_methods=["*"],
    allow_headers=["*"],
)

# Register all API routers behind the global loopback + same-origin guard.
api_router = APIRouter(prefix="/api", dependencies=[Depends(require_local_api)])
api_router.include_router(stats.router)
api_router.include_router(search.router)
api_router.include_router(quiz.router)
api_router.include_router(health.router)
api_router.include_router(graph.router)
api_router.include_router(export.router)
api_router.include_router(ingest.router)
api_router.include_router(sync.router)
api_router.include_router(conversations.router)
api_router.include_router(entries.router)
api_router.include_router(distill.router)
api_router.include_router(problems.router)
api_router.include_router(rss.router)
api_router.include_router(domains.router)
api_router.include_router(interview.router)
api_router.include_router(course_knowledge.router)
api_router.include_router(url_ingest.router)
api_router.include_router(integrate.router)
api_router.include_router(library.router)
api_router.include_router(plane.router)
api_router.include_router(hub.router)
api_router.include_router(eval_label.router)
api_router.include_router(artifacts.router)
api_router.include_router(egress.router)
api_router.include_router(services.router)
api_router.include_router(sessions.router)
api_router.include_router(overview.router)
api_router.include_router(incidents.router)
api_router.include_router(memory.router)
app.include_router(api_router)

# Serve vault Assets directly at /vault-assets (must precede frontend catch-all)
try:
    from agents.config import load_config as _load_config

    _vault_assets_dir = _load_config().vault_path / "Assets"
except Exception:
    _vault_assets_dir = Path(__file__).parent.parent / "Assets"
if _vault_assets_dir.is_dir():
    app.mount(
        "/vault-assets",
        StaticFiles(directory=str(_vault_assets_dir)),
        name="vault-assets",
    )

# Serve built frontend in production (must be last so /api and /vault-assets routes take priority)
_static_dir = Path(__file__).parent / "static"
if _static_dir.is_dir():
    app.mount("/", StaticFiles(directory=str(_static_dir), html=True), name="frontend")
