"""FastAPI application for the Knowledge Graph Web UI.

Wraps existing agents/ modules as REST endpoints and serves
the built frontend as static files in production mode.
"""

from __future__ import annotations

from pathlib import Path

from fastapi import FastAPI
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

app = FastAPI(title="Knowledge Graph API", version="0.1.0")

app.add_middleware(
    CORSMiddleware,
    allow_origins=["http://localhost:5173", "http://localhost:8765"],
    allow_credentials=True,
    allow_methods=["*"],
    allow_headers=["*"],
)

# Register API routers
app.include_router(stats.router, prefix="/api")
app.include_router(search.router, prefix="/api")
app.include_router(quiz.router, prefix="/api")
app.include_router(health.router, prefix="/api")
app.include_router(graph.router, prefix="/api")
app.include_router(export.router, prefix="/api")
app.include_router(ingest.router, prefix="/api")
app.include_router(sync.router, prefix="/api")
app.include_router(conversations.router, prefix="/api")
app.include_router(entries.router, prefix="/api")
app.include_router(distill.router, prefix="/api")
app.include_router(problems.router, prefix="/api")
app.include_router(rss.router, prefix="/api")
app.include_router(domains.router, prefix="/api")
app.include_router(interview.router, prefix="/api")
app.include_router(course_knowledge.router, prefix="/api")
app.include_router(url_ingest.router, prefix="/api")
app.include_router(integrate.router, prefix="/api")
app.include_router(library.router, prefix="/api")
app.include_router(plane.router, prefix="/api")
app.include_router(hub.router, prefix="/api")
app.include_router(eval_label.router, prefix="/api")
app.include_router(artifacts.router, prefix="/api")
app.include_router(egress.router, prefix="/api")
app.include_router(services.router, prefix="/api")
app.include_router(sessions.router, prefix="/api")
app.include_router(overview.router, prefix="/api")
app.include_router(incidents.router, prefix="/api")
app.include_router(memory.router, prefix="/api")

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
