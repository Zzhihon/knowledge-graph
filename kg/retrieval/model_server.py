"""`kg models serve`: one process that holds the retrieval models for every kg process.

Runs on the owner's machine (tailnet only) so the laptop running the web UI and the MCP servers
does not keep its own copies. Clients are `Embedder` / `Reranker` in kg.retrieval.models.
"""

from __future__ import annotations

from typing import Any

from fastapi import FastAPI, HTTPException
from pydantic import BaseModel

from kg.retrieval.errors import RetrievalError
from kg.retrieval.models import Embedder, Reranker, encode_array

app = FastAPI(title="kg model server")


class EmbedRequest(BaseModel):
    model: str
    texts: list[str]
    prompt: str = ""
    max_tokens: int = 1024
    batch_size: int = 16


class RerankRequest(BaseModel):
    model: str
    query: str
    passages: list[str]
    max_tokens: int = 512


@app.get("/health")
def health() -> dict[str, Any]:
    from kg.retrieval.models import _cache, _device

    return {"ok": True, "device": _device(), "loaded": [f"{k}:{n}" for k, n in _cache]}


# Plain `def` routes run in FastAPI's thread pool; `_load` holds a lock, so each model loads once.
@app.post("/embed")
def embed(req: EmbedRequest) -> dict[str, Any]:
    embedder = Embedder(req.model, max_tokens=req.max_tokens, server="")
    try:
        vecs = embedder.encode(req.texts, prompt=req.prompt, batch_size=req.batch_size)
    except RetrievalError as exc:
        raise HTTPException(status_code=500, detail=str(exc)) from exc
    return encode_array(vecs)


@app.post("/rerank")
def rerank(req: RerankRequest) -> dict[str, Any]:
    reranker = Reranker(req.model, max_tokens=req.max_tokens, server="")
    try:
        return {"scores": reranker.scores(req.query, req.passages)}
    except RetrievalError as exc:
        raise HTTPException(status_code=500, detail=str(exc)) from exc


def run(host: str = "127.0.0.1", port: int = 8790, preload: bool = True) -> None:
    """Serve; with preload, load the default models first so the first query does not wait."""
    import uvicorn

    if preload:
        from kg.retrieval.models import DEFAULT_EMBED_MODEL

        Embedder(DEFAULT_EMBED_MODEL, server="").encode(["warm up"], prompt="")
        Reranker(server="").scores("warm up", ["warm up"])
    uvicorn.run(app, host=host, port=port)
