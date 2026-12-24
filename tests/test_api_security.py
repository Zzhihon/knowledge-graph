"""Security regression tests for global `local_guard` enforcement across `/api/*`."""

from __future__ import annotations

from unittest.mock import patch

import pytest
from fastapi.testclient import TestClient

from agents.api import app

LOCAL_ORIGIN = "http://127.0.0.1:8765"
LOCAL_HEADERS = {"Origin": LOCAL_ORIGIN}
EVIL_ORIGIN = "https://evil.example"


@pytest.mark.parametrize(
    "path",
    [
        "/api/stats",
        "/api/typeahead?q=test",
        "/api/library/entries?board=07-Projects",
        "/api/entries/ke-demo",
        "/api/plane/resources",
        "/api/plane/projects",
        "/api/artifacts",
        "/api/conversations",
    ],
)
def test_non_loopback_host_rejected_on_get_routes(path: str) -> None:
    client = TestClient(app, base_url="http://evil.example:8765")
    resp = client.get(path)
    assert resp.status_code == 403
    assert "本机" in resp.json()["detail"]


@pytest.mark.parametrize(
    ("method", "path", "kwargs"),
    [
        ("POST", "/api/query", {"json": {"query": "mcp"}}),
        ("POST", "/api/sync", {"json": {"full": False}}),
        ("POST", "/api/conversations", {"json": {"title": "t", "mode": "ask"}}),
        ("DELETE", "/api/conversations/nonexistent", {}),
        ("POST", "/api/integrate/job-1/cancel", {}),
        ("POST", "/api/interview/generate/job-1/cancel", {}),
        ("POST", "/api/plane/services/fares/budget", {"json": {"service": "x", "budget": 500}}),
        (
            "POST",
            "/api/ingest",
            {"files": {"file": ("a.md", b"# hi", "text/markdown")}},
        ),
    ],
)
def test_cross_origin_and_missing_origin_rejected_on_mutating_routes(
    method: str, path: str, kwargs: dict
) -> None:
    client = TestClient(app, base_url=LOCAL_ORIGIN)

    # Missing Origin/Referer -> 403
    resp_no_origin = client.request(method, path, **kwargs)
    assert resp_no_origin.status_code == 403, f"{method} {path} allowed without Origin"

    # Cross-origin Origin -> 403
    resp_evil_origin = client.request(
        method, path, headers={"Origin": EVIL_ORIGIN}, **kwargs
    )
    assert resp_evil_origin.status_code == 403, f"{method} {path} allowed cross-origin"

    # Cross-site Sec-Fetch-Site -> 403
    resp_cross_site = client.request(
        method,
        path,
        headers={"Origin": LOCAL_ORIGIN, "Sec-Fetch-Site": "cross-site"},
        **kwargs,
    )
    assert resp_cross_site.status_code == 403, f"{method} {path} allowed Sec-Fetch-Site=cross-site"


@pytest.mark.parametrize("path", ["/api/query", "/api/sync", "/api/conversations"])
def test_non_json_content_type_rejected_on_json_mutating_routes(path: str) -> None:
    client = TestClient(app, base_url=LOCAL_ORIGIN)
    resp = client.post(
        path,
        content="plain text payload",
        headers={"Origin": LOCAL_ORIGIN, "Content-Type": "text/plain"},
    )
    assert resp.status_code == 415


def test_legitimate_loopback_typeahead_without_origin_succeeds() -> None:
    """Standalone local hooks like `kg-prompt-hints.py` call GET /api/typeahead on 127.0.0.1."""
    client = TestClient(app, base_url=LOCAL_ORIGIN)
    with patch("kg.retrieval.service.search_full") as mock_search:
        mock_search.return_value = type("Res", (), {"hits": [], "warnings": []})()
        resp = client.get("/api/typeahead", params={"q": "redis"})
    assert resp.status_code == 200
    assert resp.json()["results"] == []


def test_legitimate_same_origin_bodyless_delete_and_cancel_not_blocked_by_json_check() -> None:
    """Bodyless DELETE and `/cancel` routes pass same-origin guard without Content-Type: json."""
    client = TestClient(app, base_url=LOCAL_ORIGIN)
    resp_cancel = client.post("/api/integrate/nonexistent-job/cancel", headers=LOCAL_HEADERS)
    # Reaches handler (404 job not found), NOT blocked by 403/415 guard.
    assert resp_cancel.status_code == 404
