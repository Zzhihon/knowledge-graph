"""Embedding and reranking models, run on this machine or on the owner's model server.

Models are read from the local Hugging Face cache only (`local_files_only`); downloading is a
separate, explicit step (`kg index rebuild --download`), so a query never waits on the network.
Loaded models are kept per process, so the API server pays the load time once.

With a model server (`agent.model_server` in config.yaml, or KG_MODEL_SERVER) every process
sends texts to one `kg models serve` instead of loading its own copy of the models. That server
is the owner's own machine on the tailnet; text never goes to a third party. When it does not
answer, calls fall back to loading the model here and retry the server after a pause.
"""

from __future__ import annotations

import base64
import logging
import os
import threading
import time
from typing import TYPE_CHECKING, Any

from kg.retrieval.errors import EmbeddingError, RerankError

if TYPE_CHECKING:
    import numpy as np

DEFAULT_EMBED_MODEL = os.environ.get("KG_EMBED_MODEL", "BAAI/bge-m3")
DEFAULT_RERANK_MODEL = os.environ.get("KG_RERANK_MODEL", "BAAI/bge-reranker-v2-m3")

# Query-side instructions for models trained with one; bge-m3 uses none, documents get none.
# Qwen3-Embedding wants `Instruct: <task>\nQuery:<query>` and its model card advises writing the
# task in English even for other languages (most training instructions were English).
# KG_QUERY_INSTRUCT replaces the task for the model in use ("" = no instruction), for experiments.
_QUERY_TASKS = {
    "Qwen/Qwen3-Embedding-0.6B":
        "Given a question, retrieve personal knowledge-base notes that answer it",
}


def query_prompt(model: str) -> str:
    task = os.environ.get("KG_QUERY_INSTRUCT", _QUERY_TASKS.get(model))
    return f"Instruct: {task}\nQuery:" if task else ""

_lock = threading.Lock()
_cache: dict[tuple[str, str], Any] = {}
logger = logging.getLogger(__name__)

# A sleeping server costs one connect timeout, then local models until the pause ends.
_CONNECT_TIMEOUT = 2.0
_RETRY_AFTER = 60.0
_server_down_until = 0.0


def model_server() -> str:
    """The model server URL, or "" to run models in this process."""
    url = os.environ.get("KG_MODEL_SERVER")
    if url is None:
        from agents.config import load_config

        try:
            url = load_config().agent.model_server
        except FileNotFoundError:
            url = ""
    return url.rstrip("/")


def _remote(path: str, body: dict[str, Any], server: str) -> dict[str, Any] | None:
    """POST to the model server; None when it is down, so the caller runs the model here."""
    global _server_down_until
    if not server or time.monotonic() < _server_down_until:
        return None
    import httpx

    try:
        res = httpx.post(
            f"{server}{path}", json=body, trust_env=False,
            timeout=httpx.Timeout(120.0, connect=_CONNECT_TIMEOUT),
        )
        res.raise_for_status()
        return res.json()
    except httpx.HTTPError as exc:
        _server_down_until = time.monotonic() + _RETRY_AFTER
        logger.warning("model server %s failed (%s); using local models for %.0fs",
                       server, exc, _RETRY_AFTER)
        return None


def encode_array(vecs: np.ndarray) -> dict[str, Any]:
    import numpy as np

    vecs = np.ascontiguousarray(vecs, dtype=np.float32)
    return {"shape": list(vecs.shape), "data": base64.b64encode(vecs.tobytes()).decode()}


def decode_array(payload: dict[str, Any]) -> np.ndarray:
    import numpy as np

    raw = base64.b64decode(payload["data"])
    return np.frombuffer(raw, dtype=np.float32).reshape(payload["shape"]).copy()


def _device() -> str:
    forced = os.environ.get("KG_DEVICE")
    if forced:
        return forced
    import torch

    if torch.backends.mps.is_available():
        return "mps"
    return "cuda" if torch.cuda.is_available() else "cpu"


def _load(kind: str, name: str, download: bool) -> Any:
    key = (kind, name)
    with _lock:
        if key in _cache:
            return _cache[key]
        if not download:
            # local_files_only alone still lets the hub client look up model metadata online.
            os.environ.setdefault("HF_HUB_OFFLINE", "1")
        if kind == "embed":
            from sentence_transformers import SentenceTransformer

            model = SentenceTransformer(name, device=_device(), local_files_only=not download)
        else:
            from sentence_transformers import CrossEncoder

            model = CrossEncoder(name, device=_device(), local_files_only=not download)
        _cache[key] = model
        return model


class Embedder:
    def __init__(
        self, name: str = DEFAULT_EMBED_MODEL, *, max_tokens: int = 1024, download: bool = False,
        server: str | None = None,
    ) -> None:
        self.name = name
        self.max_tokens = max_tokens
        self.download = download
        # None: use the configured model server; "": always run here (the server itself).
        self.server = model_server() if server is None else server

    def _model(self) -> Any:
        try:
            model = _load("embed", self.name, self.download)
        except Exception as exc:
            raise EmbeddingError(
                f"本地向量模型 {self.name} 加载失败：{exc}",
                hint="模型不在本机缓存时先运行 kg index rebuild --download",
            ) from exc
        model.max_seq_length = self.max_tokens
        return model

    @property
    def dim(self) -> int:
        if self.server:
            return int(self.encode(["dim"], prompt="").shape[1])
        return int(self._model().get_sentence_embedding_dimension())

    def encode(self, texts: list[str], *, prompt: str, batch_size: int = 16) -> np.ndarray:
        """Normalized vectors for `prompt + text`, in input order."""
        body = {"model": self.name, "texts": texts, "prompt": prompt,
                "max_tokens": self.max_tokens, "batch_size": batch_size}
        got = _remote("/embed", body, self.server)
        if got is not None:
            return decode_array(got)
        return self._encode_here(texts, prompt=prompt, batch_size=batch_size)

    def _encode_here(self, texts: list[str], *, prompt: str, batch_size: int) -> np.ndarray:
        model = self._model()
        # Sorting by length keeps padding (and memory) down on long-tailed batches.
        order = sorted(range(len(texts)), key=lambda i: len(texts[i]))
        try:
            vecs = model.encode(
                [prompt + texts[i] for i in order],
                batch_size=batch_size,
                normalize_embeddings=True,
                convert_to_numpy=True,
                show_progress_bar=False,
            )
        except Exception as exc:
            raise EmbeddingError(f"向量计算失败：{exc}") from exc
        out = vecs.copy()
        out[order] = vecs
        return out

    def documents(self, texts: list[str], batch_size: int = 16) -> np.ndarray:
        return self.encode(texts, prompt="", batch_size=batch_size)

    def query(self, text: str) -> np.ndarray:
        return self.encode([text], prompt=query_prompt(self.name))[0]


class Reranker:
    def __init__(
        self, name: str = DEFAULT_RERANK_MODEL, *, max_tokens: int = 512, download: bool = False,
        server: str | None = None,
    ) -> None:
        self.name = name
        self.max_tokens = max_tokens
        self.download = download
        self.server = model_server() if server is None else server

    def scores(self, query: str, passages: list[str]) -> list[float]:
        body = {"model": self.name, "query": query, "passages": passages,
                "max_tokens": self.max_tokens}
        got = _remote("/rerank", body, self.server)
        if got is not None:
            return [float(x) for x in got["scores"]]
        try:
            model = _load("rerank", self.name, self.download)
            model.max_length = self.max_tokens
            raw = model.predict([(query, p) for p in passages], batch_size=16,
                                show_progress_bar=False)
        except Exception as exc:
            raise RerankError(f"本地重排模型 {self.name} 失败：{exc}") from exc
        return [float(s) for s in raw]
