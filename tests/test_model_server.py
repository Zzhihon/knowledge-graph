"""Retrieval models behind `kg models serve`: wire format, and falling back when it is down."""

from __future__ import annotations

import socket

import numpy as np
import pytest

from kg.retrieval import models
from kg.retrieval.models import Embedder, Reranker, decode_array, encode_array


def test_vectors_survive_the_wire_exactly() -> None:
    vecs = np.random.default_rng(0).standard_normal((3, 1024)).astype(np.float32)
    assert np.array_equal(decode_array(encode_array(vecs)), vecs)


@pytest.fixture
def dead_server(monkeypatch) -> str:
    """A loopback port nothing listens on, and a fresh down-timer."""
    monkeypatch.setattr(models, "_server_down_until", 0.0)
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        port = s.getsockname()[1]
    return f"http://127.0.0.1:{port}"


def test_embedder_runs_here_when_the_server_is_down(monkeypatch, dead_server) -> None:
    calls = []

    def here(self, texts, *, prompt, batch_size):
        calls.append(prompt)
        return np.ones((len(texts), 4), dtype=np.float32)

    monkeypatch.setattr(Embedder, "_encode_here", here)
    embedder = Embedder("m", server=dead_server)

    assert embedder.query("q").shape == (4,)
    assert embedder.documents(["a", "b"]).shape == (2, 4)
    assert calls == ["", ""]  # model "m" has no query instruction


def test_a_down_server_is_not_retried_on_every_call(monkeypatch, dead_server) -> None:
    import httpx

    tried = []
    real_post = httpx.post
    monkeypatch.setattr(httpx, "post", lambda *a, **kw: tried.append(1) or real_post(*a, **kw))
    monkeypatch.setattr(Embedder, "_encode_here",
                        lambda self, texts, **kw: np.ones((len(texts), 4), dtype=np.float32))

    embedder = Embedder("m", server=dead_server)
    embedder.query("one")
    embedder.query("two")
    assert len(tried) == 1


def test_empty_server_means_in_process(monkeypatch) -> None:
    monkeypatch.setenv("KG_MODEL_SERVER", "")
    assert Embedder("m").server == ""
    assert Reranker().server == ""
    monkeypatch.setenv("KG_MODEL_SERVER", "http://100.64.0.8:8790/")
    assert Embedder("m").server == "http://100.64.0.8:8790"
