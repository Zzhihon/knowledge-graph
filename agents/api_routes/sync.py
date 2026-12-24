"""Sync endpoint: trigger incremental or full index rebuild."""

from __future__ import annotations

from typing import Any

from fastapi import APIRouter, HTTPException
from pydantic import BaseModel

router = APIRouter(tags=["sync"])


class SyncRequest(BaseModel):
    full: bool = False


@router.post("/sync")
def post_sync(req: SyncRequest) -> dict[str, Any]:
    """Sync vault to canonical SQLite `vault.db` index."""
    from kg.application.services.sync_service import full_sync, incremental_sync

    try:
        if req.full:
            return full_sync()
        return incremental_sync()
    except RuntimeError as exc:
        if "already accessed" in str(exc):
            raise HTTPException(
                status_code=409,
                detail="向量索引正在被其他操作使用，请稍后重试",
            ) from exc
        raise
