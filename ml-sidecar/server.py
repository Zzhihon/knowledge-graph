"""Standalone ML inference sidecar for Knowledge Graph retrieval (mac-air:8790).

Self-contained FastAPI/uvicorn service exposing `/health`, `/embed`, and `/rerank`
over the little-endian float32 base64 wire protocol expected by `go/internal/retrieval`.
Zero imports from the main repository (`kg/` or `agents/`).

Models default to:
  - Embedding: `Qwen/Qwen3-Embedding-0.6B` (override via `KG_EMBED_MODEL`)
  - Reranker:  `BAAI/bge-reranker-v2-m3`   (override via `KG_RERANK_MODEL`)
"""

from __future__ import annotations

import argparse
import base64
import os
import threading
from typing import Any

import numpy as np
from fastapi import FastAPI, HTTPException
from pydantic import BaseModel, Field

DEFAULT_EMBED_MODEL = os.environ.get("KG_EMBED_MODEL", "Qwen/Qwen3-Embedding-0.6B")
DEFAULT_RERANK_MODEL = os.environ.get("KG_RERANK_MODEL", "BAAI/bge-reranker-v2-m3")

app = FastAPI(title="kg ml-sidecar", version="1.0.0")

_lock = threading.Lock()
_cache: dict[tuple[str, str], Any] = {}


class EmbedRequest(BaseModel):
    model: str = DEFAULT_EMBED_MODEL
    texts: list[str]
    prompt: str = ""
    max_tokens: int = Field(default=1024, ge=1)
    batch_size: int = Field(default=16, ge=1)


class RerankRequest(BaseModel):
    model: str = DEFAULT_RERANK_MODEL
    query: str
    passages: list[str]
    max_tokens: int = Field(default=512, ge=1)


def _allow_download() -> bool:
    return os.environ.get("KG_ALLOW_DOWNLOAD", "").strip().lower() in {"1", "true", "yes"}


def _device() -> str:
    forced = os.environ.get("KG_DEVICE", "").strip()
    if forced:
        return forced
    import torch

    if torch.backends.mps.is_available():
        return "mps"
    return "cuda" if torch.cuda.is_available() else "cpu"


def _load(kind: str, name: str, *, download: bool = False) -> Any:
    key = (kind, name)
    with _lock:
        if key in _cache:
            return _cache[key]
        allow_dl = download or _allow_download()
        if not allow_dl:
            # local_files_only alone can still trigger Hub metadata checks without HF_HUB_OFFLINE.
            os.environ.setdefault("HF_HUB_OFFLINE", "1")
        if kind == "embed":
            from sentence_transformers import SentenceTransformer

            model = SentenceTransformer(name, device=_device(), local_files_only=not allow_dl)
        else:
            from sentence_transformers import CrossEncoder

            model = CrossEncoder(name, device=_device(), local_files_only=not allow_dl)
        _cache[key] = model
        return model


def encode_array(vecs: np.ndarray) -> dict[str, Any]:
    """Encode an ndarray into JSON-safe `{shape, data}` (little-endian float32 base64)."""
    arr = np.ascontiguousarray(vecs, dtype="<f4")
    return {
        "shape": list(arr.shape),
        "data": base64.b64encode(arr.tobytes()).decode("ascii"),
    }


def _encode_texts(
    model_name: str,
    texts: list[str],
    *,
    prompt: str = "",
    max_tokens: int = 1024,
    batch_size: int = 16,
    download: bool = False,
) -> np.ndarray:
    if not texts:
        return np.empty((0, 0), dtype=np.float32)
    model = _load("embed", model_name, download=download)
    model.max_seq_length = max_tokens
    # Sort by length to minimize padding overhead on long-tailed batches, then restore order.
    order = sorted(range(len(texts)), key=lambda i: len(texts[i]))
    vecs = model.encode(
        [prompt + texts[i] for i in order],
        batch_size=batch_size,
        normalize_embeddings=True,
        convert_to_numpy=True,
        show_progress_bar=False,
    )
    out = np.asarray(vecs, dtype=np.float32).copy()
    out[order] = vecs
    return out


def _score_passages(
    model_name: str,
    query: str,
    passages: list[str],
    *,
    max_tokens: int = 512,
    download: bool = False,
) -> list[float]:
    if not passages:
        return []
    model = _load("rerank", model_name, download=download)
    model.max_length = max_tokens
    raw = model.predict(
        [(query, p) for p in passages],
        batch_size=16,
        show_progress_bar=False,
    )
    return [float(s) for s in raw]


@app.get("/health")
def health() -> dict[str, Any]:
    return {
        "ok": True,
        "device": _device(),
        "loaded": [f"{kind}:{name}" for kind, name in _cache],
    }


# Sync routes execute in FastAPI's worker thread pool; `_load` serializes model initialization.
@app.post("/embed")
def embed(req: EmbedRequest) -> dict[str, Any]:
    try:
        vecs = _encode_texts(
            req.model or DEFAULT_EMBED_MODEL,
            req.texts,
            prompt=req.prompt,
            max_tokens=req.max_tokens,
            batch_size=req.batch_size,
        )
    except Exception as exc:
        raise HTTPException(status_code=500, detail=f"embed failed: {exc}") from exc
    return encode_array(vecs)


@app.post("/rerank")
def rerank(req: RerankRequest) -> dict[str, Any]:
    try:
        scores = _score_passages(
            req.model or DEFAULT_RERANK_MODEL,
            req.query,
            req.passages,
            max_tokens=req.max_tokens,
        )
    except Exception as exc:
        raise HTTPException(status_code=500, detail=f"rerank failed: {exc}") from exc
    return {"scores": scores}


def run(
    host: str = "127.0.0.1",
    port: int = 8790,
    *,
    preload: bool = True,
    download: bool = False,
    embed_model: str = DEFAULT_EMBED_MODEL,
    rerank_model: str = DEFAULT_RERANK_MODEL,
) -> None:
    """Start uvicorn, optionally preloading embedding and reranker models before serving."""
    import uvicorn

    if preload:
        _encode_texts(embed_model, ["warm up"], prompt="", download=download)
        _score_passages(rerank_model, "warm up", ["warm up"], download=download)
    uvicorn.run(app, host=host, port=port)


def main() -> None:
    parser = argparse.ArgumentParser(description="Standalone Knowledge Graph ML inference sidecar")
    parser.add_argument("--host", default="127.0.0.1", help="Bind host (default: 127.0.0.1)")
    parser.add_argument("--port", type=int, default=8790, help="Listen port (default: 8790)")
    parser.add_argument("--no-preload", action="store_true", help="Skip preloading models on startup")
    parser.add_argument("--download", action="store_true", help="Allow Hugging Face Hub downloads")
    parser.add_argument("--embed-model", default=DEFAULT_EMBED_MODEL, help="Embedding model ID")
    parser.add_argument("--rerank-model", default=DEFAULT_RERANK_MODEL, help="Reranker model ID")
    args = parser.parse_args()

    run(
        host=args.host,
        port=args.port,
        preload=not args.no_preload,
        download=args.download,
        embed_model=args.embed_model,
        rerank_model=args.rerank_model,
    )


if __name__ == "__main__":
    main()
