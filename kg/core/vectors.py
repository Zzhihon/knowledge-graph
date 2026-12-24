"""Canonical zero-dependency float32 vector BLOB codec and cosine similarity helpers.

Leaf module under `kg.core` (no imports from any other `kg.*` or `agents.*` package).
Consolidates little-endian float32 BLOB encoding/decoding (`vault.db` and `memory.db`),
row-normalized cosine matrices, and base64 HTTP array codecs for `kg models serve`.
"""

from __future__ import annotations

import base64
from typing import Any

import numpy as np


def encode_vector(vec: Any) -> tuple[bytes, int]:
    """Encode a 1D (or single-row `(1, D)`) float vector as little-endian float32 bytes."""
    arr = np.asarray(vec, dtype="<f4")
    if arr.ndim == 2 and arr.shape[0] == 1:
        arr = arr[0]
    if arr.ndim != 1 or arr.shape[0] == 0:
        raise ValueError(f"invalid embedding vector shape: {arr.shape}")
    return arr.tobytes(), int(arr.shape[0])


def decode_vector(blob: bytes | None, dim: int | None = None) -> np.ndarray | None:
    """Decode little-endian float32 bytes into a 1D float32 numpy array."""
    if not blob:
        return None
    arr = np.frombuffer(blob, dtype="<f4").copy()
    if dim is not None and arr.shape[0] != dim:
        return None
    return arr


def cosine_similarity(a: np.ndarray, b: np.ndarray) -> float:
    """Exact cosine similarity between two 1D vectors (returns 0.0 for zero/mismatched vectors)."""
    if a.shape != b.shape or a.size == 0:
        return 0.0
    norm_a = float(np.linalg.norm(a))
    norm_b = float(np.linalg.norm(b))
    if norm_a == 0.0 or norm_b == 0.0:
        return 0.0
    return float(np.dot(a, b) / (norm_a * norm_b))


def normalize_matrix(vecs: list[np.ndarray], dim: int) -> np.ndarray:
    """Stack vectors into an L2-normalized contiguous `(N, dim)` float32 matrix."""
    if not vecs or dim <= 0:
        return np.empty((0, max(dim, 0)), dtype=np.float32)
    mat = np.vstack(vecs).astype(np.float32, copy=False)
    norms = np.linalg.norm(mat, axis=1, keepdims=True)
    norms = np.where(norms == 0.0, 1.0, norms)
    return mat / norms


def encode_array(vecs: np.ndarray) -> dict[str, Any]:
    """Encode an ndarray into JSON-safe `{shape, data}` (little-endian float32 base64)."""
    arr = np.ascontiguousarray(vecs, dtype="<f4")
    return {"shape": list(arr.shape), "data": base64.b64encode(arr.tobytes()).decode()}


def decode_array(payload: dict[str, Any]) -> np.ndarray:
    """Decode a `{shape, data}` payload produced by `encode_array`."""
    raw = base64.b64decode(payload["data"])
    return np.frombuffer(raw, dtype="<f4").reshape(payload["shape"]).copy()
