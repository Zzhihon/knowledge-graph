"""Single-entry detail endpoint for the preview panel."""

from __future__ import annotations

from typing import TYPE_CHECKING, Any

from fastapi import APIRouter, HTTPException

from kg.vault.store import find_entry

if TYPE_CHECKING:
    from pathlib import Path

router = APIRouter(tags=["entries"])


def _find_entry(vault_path: Path, entry_id: str) -> dict[str, Any] | None:
    """Recursively locate a knowledge entry by frontmatter `id` via `kg.vault.store`."""
    return find_entry(vault_path, entry_id)


@router.get("/entries/{entry_id}")
def get_entry(entry_id: str) -> dict[str, Any]:
    from agents.config import load_config

    config = load_config()
    entry = _find_entry(config.vault_path, entry_id)
    if entry is None:
        raise HTTPException(status_code=404, detail="Entry not found")

    meta = entry["metadata"]
    return {
        "id": meta.get("id", entry_id),
        "title": meta.get("title", ""),
        "domain": meta.get("domain", ""),
        "type": meta.get("type", ""),
        "depth": meta.get("depth", ""),
        "status": meta.get("status", ""),
        "confidence": meta.get("confidence"),
        "tags": meta.get("tags", []),
        "created": meta.get("created", ""),
        "updated": meta.get("updated", ""),
        "review_date": meta.get("review_date", ""),
        "related": meta.get("related", []),
        "difficulty": meta.get("difficulty"),
        "content": entry["content"],
        "file_path": entry["file_path"],
        "relative_path": entry["relative_path"],
        "vault_name": config.vault_path.name,
    }
