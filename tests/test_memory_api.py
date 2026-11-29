"""API tests for `/api/memory/*` web triage & dispute review endpoints.

Uses `agents.api.app` with `app.dependency_overrides` on `memory_vault_path` and
`memory_db_override` so neither the real vault nor any real SQLite file is ever touched.
"""

from __future__ import annotations

import time
from typing import TYPE_CHECKING, Any

import pytest
import yaml
from fastapi.testclient import TestClient

from agents.api import app
from agents.api_routes.memory import memory_db_override, memory_vault_path
from kg.memory.boundaries import boundaries_config_path
from kg.memory.model import OriginRecord
from kg.memory.service import MemoryService

if TYPE_CHECKING:
    from collections.abc import Iterator
    from pathlib import Path

ORIGIN = "http://127.0.0.1:8765"
LOCAL_HEADERS = {"host": "127.0.0.1:8765"}
SAME_ORIGIN_JSON = {
    "host": "127.0.0.1:8765",
    "origin": ORIGIN,
    "content-type": "application/json",
}

# Built from fragments so secret scanners never flag this test file.
SYNTHETIC_API_KEY = "sk-" + "proj" + "A1b2C3d4E5f6G7h8I9j0"
SYNTHETIC_BEARER = "Authorization: Bearer " + "Kq8Zr2Lm5Np7Xw3Yt6"


def _write_boundaries(vault: Path, tmp_path: Path) -> dict[str, Path]:
    personal_dir = tmp_path / "personal-repos"
    work_dir = tmp_path / "work-repos"
    readonly_dir = tmp_path / "readonly-area"
    for folder in (personal_dir, work_dir, readonly_dir):
        folder.mkdir(parents=True, exist_ok=True)

    cfg = {
        "boundaries": {
            "personal": {
                "roots": [{"path": str(personal_dir), "container": True}],
                "exportable": True,
                "allow_write": True,
                "allow_l0": True,
            },
            "work": {
                "roots": [{"path": str(work_dir), "container": True}],
                "exportable": False,
                "allow_write": True,
                "allow_l0": True,
            },
            "readonly": {
                "roots": [{"path": str(readonly_dir), "container": True}],
                "exportable": False,
                "allow_write": False,
                "allow_l0": False,
            },
        },
        "deny": [],
    }
    cfg_path = boundaries_config_path(vault)
    cfg_path.parent.mkdir(parents=True, exist_ok=True)
    cfg_path.write_text(yaml.safe_dump(cfg, sort_keys=False), encoding="utf-8")
    return {"personal": personal_dir, "work": work_dir, "readonly": readonly_dir}


@pytest.fixture
def env(tmp_path: Path) -> Iterator[dict[str, Any]]:
    vault = tmp_path / "vault"
    vault.mkdir()
    db_file = vault / ".kg" / "memory" / "memory.db"
    dirs = _write_boundaries(vault, tmp_path)

    app.dependency_overrides[memory_vault_path] = lambda: vault
    app.dependency_overrides[memory_db_override] = lambda: db_file
    try:
        client = TestClient(app, base_url=ORIGIN)
        yield {
            "client": client,
            "vault": vault,
            "db": db_file,
            "dirs": dirs,
            "svc": MemoryService(vault, db_path=db_file),
        }
    finally:
        app.dependency_overrides.pop(memory_vault_path, None)
        app.dependency_overrides.pop(memory_db_override, None)


@pytest.fixture
def unconfigured_env(tmp_path: Path) -> Iterator[dict[str, Any]]:
    vault = tmp_path / "empty-vault"
    vault.mkdir()
    db_file = vault / ".kg" / "memory" / "memory.db"

    app.dependency_overrides[memory_vault_path] = lambda: vault
    app.dependency_overrides[memory_db_override] = lambda: db_file
    try:
        client = TestClient(app, base_url=ORIGIN)
        yield {"client": client, "vault": vault, "db": db_file}
    finally:
        app.dependency_overrides.pop(memory_vault_path, None)
        app.dependency_overrides.pop(memory_db_override, None)


# ── Empty state & read-only guarantees ────────────────────────────────────────────────────────


def test_empty_state_unconfigured_returns_200_and_never_creates_db(
    unconfigured_env: dict[str, Any],
) -> None:
    client: TestClient = unconfigured_env["client"]
    db: Path = unconfigured_env["db"]
    assert not db.exists()

    res = client.get("/api/memory/items", headers=LOCAL_HEADERS)
    assert res.status_code == 200
    data = res.json()
    assert data["items"] == []
    assert data["boundaries"] == []
    assert data["configured"] is False
    assert data["db_exists"] is False
    assert data["counts"] == {
        "candidate": 0,
        "disputed": 0,
        "active": 0,
        "l0": 0,
        "suppressed": 0,
        "tombstoned": 0,
        "stale": 0,
    }

    audit_res = client.get("/api/memory/audit", headers=LOCAL_HEADERS)
    assert audit_res.status_code == 200
    assert audit_res.json() == {"events": [], "count": 0}

    l0_res = client.get("/api/memory/l0-preview", headers=LOCAL_HEADERS)
    assert l0_res.status_code == 200
    l0 = l0_res.json()
    assert l0["rendered_text"] == ""
    assert l0["total_chars"] == 0
    assert l0["global_items"] == []
    assert l0["project_items"] == []

    # Even a missing-id mutation must not create memory.db.
    miss = client.post(
        "/api/memory/items/mem-missing/confirm",
        headers=SAME_ORIGIN_JSON,
        json={"promote_l0": False},
    )
    assert miss.status_code == 404
    assert not db.exists()


def test_empty_state_configured_returns_boundaries_and_never_creates_db(
    env: dict[str, Any],
) -> None:
    client: TestClient = env["client"]
    db: Path = env["db"]
    assert not db.exists()

    res = client.get("/api/memory/items", headers=LOCAL_HEADERS)
    assert res.status_code == 200
    data = res.json()
    assert data["items"] == []
    assert data["configured"] is True
    assert data["db_exists"] is False
    by_name = {b["name"]: b for b in data["boundaries"]}
    assert by_name["personal"] == {
        "name": "personal",
        "exportable": True,
        "allow_write": True,
        "allow_l0": True,
    }
    assert by_name["work"] == {
        "name": "work",
        "exportable": False,
        "allow_write": True,
        "allow_l0": True,
    }
    assert by_name["readonly"]["allow_write"] is False

    l0_res = client.get("/api/memory/l0-preview?boundary=personal", headers=LOCAL_HEADERS)
    assert l0_res.status_code == 200
    assert l0_res.json()["boundary"] == "personal"
    assert l0_res.json()["rendered_text"] == ""
    assert not db.exists()


# ── Local-only & same-origin JSON guard checks ────────────────────────────────────────────────


def test_require_local_blocks_non_loopback_host(env: dict[str, Any]) -> None:
    client: TestClient = env["client"]
    bad_host = {"host": "attacker.example.com"}

    for path in (
        "/api/memory/items",
        "/api/memory/audit",
        "/api/memory/l0-preview?boundary=personal",
    ):
        res = client.get(path, headers=bad_host)
        assert res.status_code == 403


def test_require_same_origin_json_blocks_cross_origin_and_non_json_posts(
    env: dict[str, Any],
) -> None:
    client: TestClient = env["client"]
    payload = {"content": "Prefer concise outputs", "kind": "preference", "boundary": "personal"}

    # Missing Origin/Referer -> 403
    res_no_origin = client.post(
        "/api/memory/items",
        headers={**LOCAL_HEADERS, "content-type": "application/json"},
        json=payload,
    )
    assert res_no_origin.status_code == 403

    # Foreign Origin -> 403
    res_foreign = client.post(
        "/api/memory/items",
        headers={
            **LOCAL_HEADERS,
            "origin": "https://evil.example.com",
            "content-type": "application/json",
        },
        json=payload,
    )
    assert res_foreign.status_code == 403

    # Cross-site Sec-Fetch-Site -> 403
    res_cross_site = client.post(
        "/api/memory/items",
        headers={**SAME_ORIGIN_JSON, "sec-fetch-site": "cross-site"},
        json=payload,
    )
    assert res_cross_site.status_code == 403

    # Non-JSON Content-Type -> 415
    res_plain = client.post(
        "/api/memory/items",
        headers={**LOCAL_HEADERS, "origin": ORIGIN, "content-type": "text/plain"},
        content="not json",
    )
    assert res_plain.status_code == 415

    # Every mutating item action endpoint also enforces same-origin JSON
    for suffix in ("confirm", "reject", "correct", "forget", "restore"):
        r_cross = client.post(
            f"/api/memory/items/mem-abc/{suffix}",
            headers={
                **LOCAL_HEADERS,
                "origin": "https://evil.example.com",
                "content-type": "application/json",
            },
            json={},
        )
        assert r_cross.status_code == 403

        r_type = client.post(
            f"/api/memory/items/mem-abc/{suffix}",
            headers={**LOCAL_HEADERS, "origin": ORIGIN, "content-type": "text/plain"},
            content="x",
        )
        assert r_type.status_code == 415


# ── Full web triage lifecycle ─────────────────────────────────────────────────────────────────


def test_full_web_triage_lifecycle(env: dict[str, Any]) -> None:
    client: TestClient = env["client"]
    svc: MemoryService = env["svc"]

    # 1. Untrusted candidate proposed via service (as MCP would)
    cand = svc.propose(
        "Prefer structured tables when comparing trade-offs",
        kind="preference",
        boundary="personal",
        scope="boundary:personal",
        canonical_key="style.tables",
        evidence_ref="01-Principles/concise.md",
        origins=[
            OriginRecord(
                source="claude",
                session_id="sess-1",
                locator="turn:3",
                role="user",
            )
        ],
    )
    assert cand.status == "candidate"

    # 2. GET /api/memory/items?status=candidate returns it with enriched metadata
    list_res = client.get("/api/memory/items?status=candidate", headers=LOCAL_HEADERS)
    assert list_res.status_code == 200
    body = list_res.json()
    assert len(body["items"]) == 1
    item = body["items"][0]
    assert item["id"] == cand.id
    assert item["status"] == "candidate"
    assert item["stale"] is False
    assert item["origins_count"] == 1
    assert item["created_at_iso"].endswith("Z")
    assert item["confirmed_at_iso"] is None
    assert item["review_after_iso"].endswith("Z")
    assert body["counts"]["candidate"] == 1
    assert body["counts"]["active"] == 0
    assert body["counts"]["l0"] == 0

    # 3. POST /confirm with promote_l0=True activates and promotes to L0
    confirm_res = client.post(
        f"/api/memory/items/{cand.id}/confirm",
        headers=SAME_ORIGIN_JSON,
        json={"promote_l0": True},
    )
    assert confirm_res.status_code == 200
    confirmed = confirm_res.json()["item"]
    assert confirmed["status"] == "active"
    assert confirmed["tier"] == "L0"
    assert confirmed["confirmed_at_iso"].endswith("Z")

    # 4. GET /api/memory/l0-preview shows the promoted memory
    l0_res = client.get("/api/memory/l0-preview?boundary=personal", headers=LOCAL_HEADERS)
    assert l0_res.status_code == 200
    l0 = l0_res.json()
    assert l0["boundary"] == "personal"
    assert len(l0["snapshot_hash"]) == 8
    assert l0["total_chars"] > 0
    assert "Prefer structured tables when comparing trade-offs" in l0["rendered_text"]
    assert [m["id"] for m in l0["global_items"]] == [cand.id]

    # 5. POST /correct with wrong expected_version returns 409
    bad_ver = client.post(
        f"/api/memory/items/{cand.id}/correct",
        headers=SAME_ORIGIN_JSON,
        json={"content": "Use crisp comparison tables for decisions", "expected_version": 99},
    )
    assert bad_ver.status_code == 409

    # 6. POST /correct with right expected_version returns 200 and creates v2
    good_ver = client.post(
        f"/api/memory/items/{cand.id}/correct",
        headers=SAME_ORIGIN_JSON,
        json={
            "content": "Use crisp comparison tables for engineering decisions",
            "expected_version": 1,
            "valid_from": "2026-01-01",
        },
    )
    assert good_ver.status_code == 200
    v2 = good_ver.json()["item"]
    assert v2["version"] == 2
    assert v2["id"] != cand.id
    assert v2["tier"] == "L0"
    assert v2["valid_from"] == "2026-01-01"

    # Correcting again without valid_from preserves the existing valid_from
    v3_res = client.post(
        f"/api/memory/items/{v2['id']}/correct",
        headers=SAME_ORIGIN_JSON,
        json={
            "content": "Use concise comparison tables for engineering decisions",
            "expected_version": 2,
        },
    )
    assert v3_res.status_code == 200
    v3 = v3_res.json()["item"]
    assert v3["version"] == 3
    assert v3["valid_from"] == "2026-01-01"

    # Correcting with sensitive content returns 422
    bad_secret_edit = client.post(
        f"/api/memory/items/{v3['id']}/correct",
        headers=SAME_ORIGIN_JSON,
        json={"content": f"Use token {SYNTHETIC_BEARER}", "expected_version": 3},
    )
    assert bad_secret_edit.status_code == 422

    # 7. POST /forget (soft) hides it for 30 days
    forget_res = client.post(
        f"/api/memory/items/{v3['id']}/forget",
        headers=SAME_ORIGIN_JSON,
        json={"reason": "testing reversible hide", "hard": False},
    )
    assert forget_res.status_code == 200
    suppressed = forget_res.json()["item"]
    assert suppressed["status"] == "suppressed"
    assert suppressed["restorable_until_iso"].endswith("Z")

    # Verify hidden in L0 preview and counted under suppressed
    l0_after_forget = client.get("/api/memory/l0-preview?boundary=personal", headers=LOCAL_HEADERS)
    assert l0_after_forget.json()["rendered_text"] == ""
    sup_list = client.get("/api/memory/items?status=suppressed,tombstoned", headers=LOCAL_HEADERS)
    assert [x["id"] for x in sup_list.json()["items"]] == [v3["id"]]
    assert sup_list.json()["counts"]["suppressed"] == 1

    # 8. POST /restore brings it back to active
    restore_res = client.post(
        f"/api/memory/items/{v3['id']}/restore",
        headers=SAME_ORIGIN_JSON,
        json={},
    )
    assert restore_res.status_code == 200
    restored = restore_res.json()["item"]
    assert restored["status"] == "active"
    assert restored["restorable_until"] is None

    # 9. POST /items rejects secrets with 422
    secret_res = client.post(
        "/api/memory/items",
        headers=SAME_ORIGIN_JSON,
        json={
            "content": f"Remember key {SYNTHETIC_API_KEY}",
            "kind": "fact",
            "boundary": "personal",
        },
    )
    assert secret_res.status_code == 422

    # Valid POST /items creates active user_explicit item
    add_res = client.post(
        "/api/memory/items",
        headers=SAME_ORIGIN_JSON,
        json={
            "content": "Always run ruff and pytest before committing",
            "kind": "rule",
            "boundary": "personal",
            "scope": "project:demo-app",
            "canonical_key": "ci.checks",
            "promote_l0": True,
            "pinned": True,
        },
    )
    assert add_res.status_code == 200
    added = add_res.json()["item"]
    assert added["status"] == "active"
    assert added["source_kind"] == "user_explicit"
    assert added["tier"] == "L0"
    assert added["pinned"] is True
    assert added["scope"] == "project:demo-app"

    # Project L0 preview includes both boundary-global and project items
    l0_proj = client.get(
        "/api/memory/l0-preview?boundary=personal&project=demo-app",
        headers=LOCAL_HEADERS,
    )
    assert l0_proj.status_code == 200
    assert [m["id"] for m in l0_proj.json()["project_items"]] == [added["id"]]

    # 10. Reject candidate + hard forget -> tombstoned and non-restorable
    cand2 = svc.propose("Noisy unwanted preference", kind="preference", boundary="personal")
    rej_res = client.post(
        f"/api/memory/items/{cand2.id}/reject",
        headers=SAME_ORIGIN_JSON,
        json={"reason": "not accurate"},
    )
    assert rej_res.status_code == 200
    assert rej_res.json()["item"]["status"] == "tombstoned"

    hard_res = client.post(
        f"/api/memory/items/{added['id']}/forget",
        headers=SAME_ORIGIN_JSON,
        json={"reason": "remove permanently", "hard": True},
    )
    assert hard_res.status_code == 200
    assert hard_res.json()["item"]["status"] == "tombstoned"

    cant_restore = client.post(
        f"/api/memory/items/{added['id']}/restore",
        headers=SAME_ORIGIN_JSON,
        json={},
    )
    assert cant_restore.status_code == 409

    # 11. GET /api/memory/audit shows complete trail with actor="web"
    audit_res = client.get("/api/memory/audit?limit=50", headers=LOCAL_HEADERS)
    assert audit_res.status_code == 200
    audit_data = audit_res.json()
    assert audit_data["count"] == len(audit_data["events"])
    actions = [ev["action"] for ev in audit_data["events"]]
    for expected in (
        "propose",
        "confirm",
        "correct",
        "forget_soft",
        "restore",
        "add",
        "reject",
        "forget_hard",
    ):
        assert expected in actions
    web_events = [ev for ev in audit_data["events"] if ev["actor"] == "web"]
    assert len(web_events) >= 7
    assert all(ev["ts_iso"].endswith("Z") for ev in audit_data["events"])


# ── Boundary isolation, stale detection & query filters ───────────────────────────────────────


def test_work_vs_personal_boundary_isolation(env: dict[str, Any]) -> None:
    client: TestClient = env["client"]
    svc: MemoryService = env["svc"]

    p_active = svc.add(
        "Personal preference: write commit messages in English",
        kind="preference",
        boundary="personal",
        promote_l0=True,
    )
    p_cand = svc.propose(
        "Personal candidate: use dark theme at night",
        kind="preference",
        boundary="personal",
    )
    w_active = svc.add(
        "Work rule: require design review before schema changes",
        kind="rule",
        boundary="work",
        promote_l0=True,
    )
    w_cand = svc.propose(
        "Work candidate: run migration dry-run first",
        kind="rule",
        boundary="work",
    )

    p_res = client.get("/api/memory/items?boundary=personal", headers=LOCAL_HEADERS)
    assert p_res.status_code == 200
    p_data = p_res.json()
    assert {item["id"] for item in p_data["items"]} == {p_active.id, p_cand.id}
    assert all(item["boundary"] == "personal" for item in p_data["items"])
    assert p_data["counts"]["active"] == 1
    assert p_data["counts"]["candidate"] == 1
    assert p_data["counts"]["l0"] == 1

    w_res = client.get("/api/memory/items?boundary=work", headers=LOCAL_HEADERS)
    assert w_res.status_code == 200
    w_data = w_res.json()
    assert {item["id"] for item in w_data["items"]} == {w_active.id, w_cand.id}
    assert all(item["boundary"] == "work" for item in w_data["items"])
    assert w_data["counts"]["active"] == 1
    assert w_data["counts"]["candidate"] == 1
    assert w_data["counts"]["l0"] == 1

    # L0 previews strictly isolated by boundary
    l0_p = client.get("/api/memory/l0-preview?boundary=personal", headers=LOCAL_HEADERS).json()
    assert "commit messages" in l0_p["rendered_text"]
    assert "schema changes" not in l0_p["rendered_text"]

    l0_w = client.get("/api/memory/l0-preview?boundary=work", headers=LOCAL_HEADERS).json()
    assert "schema changes" in l0_w["rendered_text"]
    assert "commit messages" not in l0_w["rendered_text"]

    # Unknown boundary fails closed with 403
    bad_l0 = client.get("/api/memory/l0-preview?boundary=nonexistent", headers=LOCAL_HEADERS)
    assert bad_l0.status_code == 403

    # Readonly boundary rejects writes with 403
    ro_add = client.post(
        "/api/memory/items",
        headers=SAME_ORIGIN_JSON,
        json={"content": "Should be blocked", "kind": "fact", "boundary": "readonly"},
    )
    assert ro_add.status_code == 403


def test_query_search_stale_flag_and_validation_errors(env: dict[str, Any]) -> None:
    client: TestClient = env["client"]
    svc: MemoryService = env["svc"]
    past_ts = int(time.time()) - 3600

    stale_rec = svc.add(
        "Temporary release freeze window ended",
        kind="fact",
        boundary="personal",
        review_after=past_ts,
    )
    fresh_rec = svc.add(
        "Keep documentation links relative inside repo",
        kind="rule",
        boundary="personal",
    )

    # Search with q
    q_res = client.get("/api/memory/items?q=release%20freeze", headers=LOCAL_HEADERS)
    assert q_res.status_code == 200
    q_data = q_res.json()
    assert [it["id"] for it in q_data["items"]] == [stale_rec.id]
    assert q_data["items"][0]["stale"] is True
    assert q_data["counts"]["stale"] == 1

    # Filter stale_only
    stale_res = client.get("/api/memory/items?status=active&stale_only=true", headers=LOCAL_HEADERS)
    assert stale_res.status_code == 200
    assert [it["id"] for it in stale_res.json()["items"]] == [stale_rec.id]

    # Filter kind
    rule_res = client.get("/api/memory/items?kind=rule", headers=LOCAL_HEADERS)
    assert rule_res.status_code == 200
    assert [it["id"] for it in rule_res.json()["items"]] == [fresh_rec.id]

    # Invalid filter params return 400
    bad_status = client.get("/api/memory/items?status=invalid_state", headers=LOCAL_HEADERS)
    assert bad_status.status_code == 400
    assert client.get("/api/memory/items?tier=L9", headers=LOCAL_HEADERS).status_code == 400
    assert client.get("/api/memory/items?kind=unknown", headers=LOCAL_HEADERS).status_code == 400


def test_disputed_confirm_supersedes_and_cwd_l0_preview(
    env: dict[str, Any],
    tmp_path: Path,
) -> None:
    from kg.memory.store import connect_rw

    client: TestClient = env["client"]
    svc: MemoryService = env["svc"]
    db: Path = env["db"]
    personal_dir: Path = env["dirs"]["personal"]
    proj_dir = personal_dir / "alpha-app"
    proj_dir.mkdir(parents=True, exist_ok=True)
    outside_dir = tmp_path / "unconfigured-outside"
    outside_dir.mkdir(parents=True, exist_ok=True)

    old_rec = svc.add(
        "Use npm for frontend scripts",
        kind="preference",
        boundary="personal",
        scope="project:alpha-app",
        promote_l0=True,
    )
    disputed_cand = svc.propose(
        "Use pnpm for frontend scripts",
        kind="preference",
        boundary="personal",
        scope="project:alpha-app",
    )
    # Mark candidate as disputed in SQLite to verify triage queue handles disputed items.
    conn = connect_rw(db)
    try:
        conn.execute(
            "UPDATE memory_item SET status = 'disputed' WHERE id = ?",
            (disputed_cand.id,),
        )
    finally:
        conn.close()

    triage = client.get("/api/memory/items?status=candidate,disputed", headers=LOCAL_HEADERS)
    assert triage.status_code == 200
    triage_data = triage.json()
    assert [it["id"] for it in triage_data["items"]] == [disputed_cand.id]
    assert triage_data["counts"]["disputed"] == 1

    # Self-supersede -> 400; missing supersedes_id -> 404
    self_sup = client.post(
        f"/api/memory/items/{disputed_cand.id}/confirm",
        headers=SAME_ORIGIN_JSON,
        json={"promote_l0": True, "supersedes_id": disputed_cand.id},
    )
    assert self_sup.status_code == 400

    miss_sup = client.post(
        f"/api/memory/items/{disputed_cand.id}/confirm",
        headers=SAME_ORIGIN_JSON,
        json={"promote_l0": True, "supersedes_id": "mem-does-not-exist"},
    )
    assert miss_sup.status_code == 404

    # Valid confirm with supersedes_id activates new and supersedes old
    ok_sup = client.post(
        f"/api/memory/items/{disputed_cand.id}/confirm",
        headers=SAME_ORIGIN_JSON,
        json={"promote_l0": True, "supersedes_id": old_rec.id},
    )
    assert ok_sup.status_code == 200
    assert ok_sup.json()["item"]["tier"] == "L0"

    # L0 preview by cwd resolves boundary=personal and project=alpha-app
    l0_cwd = client.get(f"/api/memory/l0-preview?cwd={proj_dir}", headers=LOCAL_HEADERS)
    assert l0_cwd.status_code == 200
    l0_data = l0_cwd.json()
    assert l0_data["boundary"] == "personal"
    assert l0_data["project"] == "alpha-app"
    assert [m["id"] for m in l0_data["project_items"]] == [disputed_cand.id]

    # Unconfigured cwd fails closed with 403
    denied_cwd = client.get(f"/api/memory/l0-preview?cwd={outside_dir}", headers=LOCAL_HEADERS)
    assert denied_cwd.status_code == 403


# ── Dreaming & Skill Proposals endpoints ──────────────────────────────────────────────────────


def test_dream_endpoints_security_guards_and_empty_state(env: dict[str, Any]) -> None:
    client: TestClient = env["client"]
    db: Path = env["db"]
    assert not db.exists()

    # Non-loopback host blocked with 403 on GET endpoints too.
    bad_host = {"host": "attacker.example.com"}
    assert client.get("/api/memory/dream/latest", headers=bad_host).status_code == 403
    assert client.get("/api/memory/skill-proposals", headers=bad_host).status_code == 403

    # Empty state returns clean 200 without creating memory.db.
    latest = client.get("/api/memory/dream/latest", headers=LOCAL_HEADERS)
    assert latest.status_code == 200
    assert latest.json() == {"report": None}

    skills = client.get("/api/memory/skill-proposals", headers=LOCAL_HEADERS)
    assert skills.status_code == 200
    assert skills.json() == {"proposals": [], "count": 0}
    assert not db.exists()

    # POST /api/memory/dream/run enforces require_same_origin_json (403/415).
    no_origin = client.post(
        "/api/memory/dream/run",
        headers={**LOCAL_HEADERS, "content-type": "application/json"},
        json={"apply": False},
    )
    assert no_origin.status_code == 403

    foreign_origin = client.post(
        "/api/memory/dream/run",
        headers={
            **LOCAL_HEADERS,
            "origin": "https://evil.example.com",
            "content-type": "application/json",
        },
        json={"apply": False},
    )
    assert foreign_origin.status_code == 403

    plain_ct = client.post(
        "/api/memory/dream/run",
        headers={**LOCAL_HEADERS, "origin": ORIGIN, "content-type": "text/plain"},
        content="apply=true",
    )
    assert plain_ct.status_code == 415

    # Dry-run POST succeeds without creating memory.db or latest.json.
    dry = client.post(
        "/api/memory/dream/run",
        headers=SAME_ORIGIN_JSON,
        json={"apply": False},
    )
    assert dry.status_code == 200
    dry_body = dry.json()
    assert dry_body["ok"] is True
    assert dry_body["report"]["dry_run"] is True
    assert not db.exists()
    assert client.get("/api/memory/dream/latest", headers=LOCAL_HEADERS).json() == {"report": None}


def test_dream_run_apply_latest_skill_proposals_and_one_click_l0_promotion(
    env: dict[str, Any],
) -> None:
    client: TestClient = env["client"]
    svc: MemoryService = env["svc"]
    vault: Path = env["vault"]
    past_ts = int(time.time()) - 3600

    # 1. Seed expired non-pinned L0 memory, conflict pair, and active pinned L1 promotion candidate.
    stale_l0 = svc.add(
        "Temporary migration freeze notice",
        kind="fact",
        boundary="personal",
        promote_l0=True,
        pinned=False,
        review_after=past_ts,
    )
    svc.add(
        "Use ruff for Python formatting",
        kind="rule",
        boundary="personal",
        canonical_key="py.formatter",
    )
    conflict_cand = svc.propose(
        "Use black for Python formatting",
        kind="rule",
        boundary="personal",
        canonical_key="py.formatter",
    )
    pinned_l1 = svc.add(
        "Keep API error messages actionable",
        kind="preference",
        boundary="personal",
        promote_l0=False,
        pinned=True,
    )

    # 2. Seed 3 experience/debug entries sharing a meaningful tag + a synthetic secret to scrub.
    for idx in range(3):
        entry_file = vault / "10-Experience" / f"xp-2026110{idx}-fastapi-guard.md"
        entry_file.parent.mkdir(parents=True, exist_ok=True)
        entry_meta = {
            "id": f"xp-2026110{idx}-fastapi-guard",
            "title": f"FastAPI 本地安全门禁实践 {idx}",
            "type": "experience",
            "tags": ["fastapi-guard", "experience"],
            "status": "validated",
        }
        secret_line = f"- 切勿泄露凭据：{'token'}={SYNTHETIC_API_KEY}\n"
        entry_body = (
            "## 做法\n"
            f"- 为所有写路由挂载 require_same_origin_json 依赖（案例 {idx}）。\n"
            f"{secret_line}"
        )
        entry_file.write_text(
            "---\n" + yaml.safe_dump(entry_meta, allow_unicode=True) + "---\n\n" + entry_body,
            encoding="utf-8",
        )

    # 3. Run Dreaming in apply mode via API.
    run_res = client.post(
        "/api/memory/dream/run",
        headers=SAME_ORIGIN_JSON,
        json={"apply": True, "min_cluster": 3},
    )
    assert run_res.status_code == 200
    report = run_res.json()["report"]
    assert report["dry_run"] is False
    assert [d["memory_id"] for d in report["demotions"]] == [stale_l0.id]
    assert report["demotions"][0]["applied"] is True
    assert [c["flagged_id"] for c in report["conflicts"]] == [conflict_cand.id]
    assert [p["memory_id"] for p in report["promotion_proposals"]] == [pinned_l1.id]
    assert len(report["skill_proposals"]) == 1
    assert report["skill_proposals"][0]["slug"] == "fastapi-guard"
    assert report["skill_proposals"][0]["written"] is True

    # Pinned L1 was NEVER auto-promoted by Dreaming!
    assert svc.get_memory(pinned_l1.id, boundary="personal").tier == "L1"

    # 4. GET /api/memory/dream/latest returns the saved report.
    latest_res = client.get("/api/memory/dream/latest", headers=LOCAL_HEADERS)
    assert latest_res.status_code == 200
    assert latest_res.json()["report"]["ran_at"] == report["ran_at"]
    assert latest_res.json()["report"]["counts"]["demotions"] == 1

    # 5. GET /api/memory/skill-proposals returns scrubbed SKILL.md metadata + body.
    skills_res = client.get("/api/memory/skill-proposals", headers=LOCAL_HEADERS)
    assert skills_res.status_code == 200
    skills_data = skills_res.json()
    assert skills_data["count"] == 1
    proposal = skills_data["proposals"][0]
    assert proposal["slug"] == "fastapi-guard"
    assert proposal["status"] == "proposal"
    assert proposal["path"] == ".kg/memory/skill-proposals/fastapi-guard/SKILL.md"
    assert SYNTHETIC_API_KEY not in proposal["content"]
    assert "## 适用场景" in proposal["content"]

    # 6. Human one-click L0 promotion via POST /api/memory/items/{id}/confirm works for active L1.
    promo_res = client.post(
        f"/api/memory/items/{pinned_l1.id}/confirm",
        headers=SAME_ORIGIN_JSON,
        json={"promote_l0": True},
    )
    assert promo_res.status_code == 200
    assert promo_res.json()["item"]["tier"] == "L0"
    assert svc.get_memory(pinned_l1.id, boundary="personal").tier == "L0"


def test_list_items_scope_filter_and_project_facets(env: dict[str, Any]) -> None:
    client: TestClient = env["client"]
    svc: MemoryService = env["svc"]

    m_global = svc.add(
        "全局个人规则：回复优先简洁中文",
        kind="rule",
        boundary="personal",
        scope="boundary:personal",
        promote_l0=True,
    )
    m_alpha1 = svc.add(
        "Alpha 项目使用 SQLite WAL",
        kind="fact",
        boundary="personal",
        scope="project:alpha-app",
    )
    m_alpha2 = svc.add(
        "Alpha 项目测试走远端构建机",
        kind="rule",
        boundary="personal",
        scope="project:alpha-app",
    )
    m_beta = svc.add(
        "Beta 项目需要开启严格类型检查",
        kind="fact",
        boundary="personal",
        scope="project:beta-app",
    )

    all_res = client.get(
        "/api/memory/items",
        params={"boundary": "personal", "status": "active"},
        headers=LOCAL_HEADERS,
    )
    assert all_res.status_code == 200
    body = all_res.json()
    assert len(body["items"]) == 4
    # Facets place boundary-global first, then projects ordered by count DESC, label ASC.
    assert body["scopes"] == [
        {"scope": "boundary:personal", "label": "全局", "project": None, "count": 1},
        {"scope": "project:alpha-app", "label": "alpha-app", "project": "alpha-app", "count": 2},
        {"scope": "project:beta-app", "label": "beta-app", "project": "beta-app", "count": 1},
    ]

    # Filtering by project scope returns only matching items and scoped counts, while keeping
    # all boundary scopes in `scopes` for quick switching.
    alpha_res = client.get(
        "/api/memory/items",
        params={"boundary": "personal", "status": "active", "scope": "project:alpha-app"},
        headers=LOCAL_HEADERS,
    )
    assert alpha_res.status_code == 200
    alpha_body = alpha_res.json()
    assert {item["id"] for item in alpha_body["items"]} == {m_alpha1.id, m_alpha2.id}
    assert alpha_body["counts"]["active"] == 2
    assert alpha_body["counts"]["l0"] == 0
    assert len(alpha_body["scopes"]) == 3

    global_res = client.get(
        "/api/memory/items",
        params={"boundary": "personal", "status": "active", "scope": "boundary:personal"},
        headers=LOCAL_HEADERS,
    )
    assert global_res.status_code == 200
    assert [item["id"] for item in global_res.json()["items"]] == [m_global.id]
    assert global_res.json()["counts"]["l0"] == 1
    assert m_beta.id not in {item["id"] for item in global_res.json()["items"]}



