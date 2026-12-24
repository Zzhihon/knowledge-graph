"""Canonical sync engine delegating directly to SQLite `vault.db` (`kg.retrieval.index.Index`).

Replaces the legacy Weaviate + SurrealDB dual-sync engine so `kg sync`, `POST /api/sync`,
`kg ask` fallback writes, and `agents/integrate.py` all update the single canonical SQLite
index (`chunks`, `chunks_fts`, `artifacts`, `entry_links`).
"""

from __future__ import annotations

from typing import Any

from agents.config import ProjectConfig, load_config
from agents.utils import compute_content_hash


def prepare_entries(entries: list[dict[str, Any]]) -> list[dict[str, Any]]:
    """Filter valid entries and inject `file_path` + `content_hash`."""
    valid: list[dict[str, Any]] = []
    for entry in entries:
        meta = entry["metadata"]
        entry_id = meta.get("id", "")
        if not entry_id:
            continue
        entry_copy = dict(entry)
        entry_copy["metadata"] = dict(meta)
        entry_copy["metadata"]["file_path"] = str(entry["path"])
        entry_copy["metadata"]["content_hash"] = compute_content_hash(entry["path"])
        valid.append(entry_copy)
    return valid


def full_sync(config: ProjectConfig | None = None) -> dict[str, Any]:
    """Rebuild the canonical SQLite `vault.db` index (chunks + FTS5 + vectors + `entry_links`)."""
    from kg.retrieval.index import Index
    from kg.retrieval.models import Embedder

    cfg = config or load_config()
    report = Index(cfg.vault_path).rebuild(Embedder())
    return {
        "mode": "full",
        "backend": "sqlite",
        "new": report.added,
        "changed": report.modified,
        "deleted": report.deleted,
        "unchanged": 0,
        "entries": report.entries,
        "chunks": report.chunks,
        "links": report.links,
        "seconds": report.seconds,
    }


def incremental_sync(config: ProjectConfig | None = None) -> dict[str, Any]:
    """Incrementally update `vault.db` (or rebuild on first run)."""
    from kg.retrieval.index import Index
    from kg.retrieval.models import Embedder

    cfg = config or load_config()
    index = Index(cfg.vault_path)
    embedder = Embedder()
    if index.manifest() is None or not index.sqlite_path.exists():
        report = index.rebuild(embedder)
        return {
            "mode": "full",
            "backend": "sqlite",
            "new": report.added,
            "changed": 0,
            "deleted": 0,
            "unchanged": 0,
            "entries": report.entries,
            "chunks": report.chunks,
            "links": report.links,
            "seconds": report.seconds,
        }
    report = index.update(embedder)
    unchanged = max(report.entries - report.added - report.modified, 0)
    return {
        "mode": "incremental",
        "backend": "sqlite",
        "new": report.added,
        "changed": report.modified,
        "deleted": report.deleted,
        "unchanged": unchanged,
        "entries": report.entries,
        "chunks": report.chunks,
        "links": report.links,
        "seconds": report.seconds,
    }
