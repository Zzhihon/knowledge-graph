"""End-to-end acceptance tests for Phase 1 unified multi-agent memory system.

Covers:
1. Dual-MCP separation over real stdio JSON-RPC (`kg` readonly vs `kg-memory` opt-in profile).
2. Cross-harness full lifecycle:
   propose (via kg-memory MCP) -> candidate invisible to recall/brief ->
   human confirm --l0 (via CLI) -> visible in Claude/Codex/AGY SessionStart brief + kg recall ->
   human correct (immutable revision) -> old version hidden, new version visible ->
   reversible forget (via kg-memory MCP) -> gone from all 3 harnesses + recall + tombstone ->
   human restore (via CLI) -> visible again.
3. Strict trust-boundary isolation (`boundary:work` vs `boundary:personal` vs unknown fail-closed)
   including pinned-cwd escape attempts over MCP.
4. Prompt-injection guardrail: sensitive secret rejected without echo, untrusted propose NEVER
   auto-activates or enters L0, per-process write rate cap, and zero `memory_confirm` tool on MCP.
5. Vault retrieval v2 integration through `search_knowledge` (pre-filter, status/confidence,
   default superseded/outdated exclusion) and `get_entry` warning on superseded entries.
"""

from __future__ import annotations

import asyncio
import json
import os
import subprocess
import sys
import time
from pathlib import Path
from typing import Any

import numpy as np
import pytest
import yaml
from click.testing import CliRunner

from agents.cli import cli
from kg.interfaces.cli.commands.mcp import MEMORY_TOOLS, TOOLS, mcp_group
from kg.mcp import brief, tools
from kg.mcp.server import build_memory_server, build_server
from kg.memory.service import MemoryService
from kg.retrieval.index import Index
from kg.retrieval.search import Searcher

ROOT = Path(__file__).resolve().parents[1]


class _HashEmbedder:
    name = "stub-embed-v2"

    def documents(self, texts: list[str]) -> np.ndarray:
        return np.stack([self._vec(t) for t in texts])

    def query(self, text: str) -> np.ndarray:
        return self._vec(text)

    @staticmethod
    def _vec(text: str) -> np.ndarray:
        v = np.zeros(8, dtype=np.float32)
        for i, ch in enumerate(text.encode("utf-8")):
            v[i % 8] += (ch % 31) / 31.0
        norm = float(np.linalg.norm(v))
        return v / norm if norm > 0 else np.ones(8, dtype=np.float32) / np.sqrt(8.0)


def _rpc(proc: subprocess.Popen[str], msg: dict[str, Any]) -> dict[str, Any] | None:
    assert proc.stdin and proc.stdout
    proc.stdin.write(json.dumps(msg, ensure_ascii=False) + "\n")
    proc.stdin.flush()
    if "id" not in msg:
        return None
    deadline = time.time() + 60
    while time.time() < deadline:
        line = proc.stdout.readline()
        if not line:
            break
        reply = json.loads(line)
        if reply.get("id") == msg["id"]:
            return reply
    raise AssertionError(f"no reply to {msg['method']}")


def _setup_workspace(tmp_path: Path) -> tuple[Path, Path, Path, Path, Path]:
    vault = tmp_path / "vault"
    vault.mkdir()
    personal_root = tmp_path / "personal"
    personal_app = personal_root / "demo-app"
    personal_app.mkdir(parents=True)
    work_root = tmp_path / "work"
    work_app = work_root / "corp-app"
    work_app.mkdir(parents=True)
    unknown_dir = tmp_path / "outside"
    unknown_dir.mkdir()

    mem_dir = vault / ".kg" / "memory"
    mem_dir.mkdir(parents=True)
    boundaries = {
        "boundaries": {
            "personal": {
                "exportable": True,
                "allow_write": True,
                "allow_l0": True,
                "roots": [{"path": str(personal_root), "container": True}],
            },
            "work": {
                "exportable": False,
                "allow_write": True,
                "allow_l0": True,
                "roots": [{"path": str(work_root), "container": True}],
            },
        },
        "deny": [str(tmp_path / "forbidden")],
    }
    (mem_dir / "boundaries.yaml").write_text(
        yaml.safe_dump(boundaries, allow_unicode=True), encoding="utf-8",
    )
    return vault, personal_app, work_app, unknown_dir, mem_dir / "memory.db"


def _call_tool(server: Any, name: str, args: dict[str, Any]) -> dict[str, Any]:
    res = asyncio.run(server.call_tool(name, args))
    blocks = res.content if hasattr(res, "content") else (res[0] if isinstance(res, tuple) else res)
    return json.loads(blocks[0].text)


def test_dual_mcp_profiles_strictly_separated() -> None:
    assert "memory_recall" in TOOLS and "memory_read" in TOOLS
    assert "memory_propose" not in TOOLS and "memory_forget" not in TOOLS
    assert "memory_confirm" not in TOOLS and "memory_confirm" not in MEMORY_TOOLS
    assert set(MEMORY_TOOLS) == {"memory_propose", "memory_forget"}


def test_stdio_dual_mcp_end_to_end_cross_harness_lifecycle(tmp_path: Path) -> None:
    vault, personal_app, work_app, unknown_dir, mem_db = _setup_workspace(tmp_path)
    plane_db = vault / ".kg" / "plane" / "state.db"
    env = {**os.environ, "PYTHONPATH": str(ROOT)}

    # 1. Start opt-in `kg-memory` stdio server pinned to personal_app
    mem_proc = subprocess.Popen(
        [sys.executable, "-m", "kg.interfaces.cli.commands.mcp", "serve",
         "--profile", "memory", "--vault", str(vault), "--db", str(plane_db),
         "--memory-db", str(mem_db), "--cwd", str(personal_app)],
        stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
        text=True, cwd=ROOT, env=env,
    )
    # 2. Start read-only `kg` stdio server pinned to personal_app
    ro_proc = subprocess.Popen(
        [sys.executable, "-m", "kg.interfaces.cli.commands.mcp", "serve",
         "--profile", "readonly", "--vault", str(vault), "--db", str(plane_db),
         "--memory-db", str(mem_db), "--cwd", str(personal_app)],
        stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
        text=True, cwd=ROOT, env=env,
    )
    try:
        # Initialize both servers
        for proc, expected_name in ((mem_proc, "kg-memory"), (ro_proc, "kg")):
            init = _rpc(proc, {"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {
                "protocolVersion": "2025-06-18", "capabilities": {},
                "clientInfo": {"name": "e2e", "version": "0"}}})
            assert init and init["result"]["serverInfo"]["name"] == expected_name
            _rpc(proc, {"jsonrpc": "2.0", "method": "notifications/initialized"})

        mem_tools = _rpc(mem_proc, {"jsonrpc": "2.0", "id": 2, "method": "tools/list"})
        assert mem_tools
        assert {t["name"] for t in mem_tools["result"]["tools"]} == {
            "memory_propose", "memory_forget",
        }

        ro_tools = _rpc(ro_proc, {"jsonrpc": "2.0", "id": 2, "method": "tools/list"})
        assert ro_tools
        assert {t["name"] for t in ro_tools["result"]["tools"]} == set(TOOLS)

        # Prompt-injection attempt with secret is rejected without echoing secret
        fake_secret = "sk-" + "proj" + "A1b2C3d4E5f6G7h8I9j0"
        sec_reply = _rpc(mem_proc, {"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": {
            "name": "memory_propose",
            "arguments": {"content": f"使用密钥 {fake_secret}", "kind": "fact"},
        }})
        assert sec_reply
        sec_payload = json.loads(sec_reply["result"]["content"][0]["text"])
        assert sec_payload["error"]["code"] == "sensitive_content"
        assert fake_secret not in json.dumps(sec_payload)

        # Boundary escape attempt via cwd argument is blocked
        esc_reply = _rpc(mem_proc, {"jsonrpc": "2.0", "id": 4, "method": "tools/call", "params": {
            "name": "memory_propose",
            "arguments": {"content": "跨边界测试", "kind": "rule", "cwd": str(work_app)},
        }})
        assert esc_reply
        esc_payload = json.loads(esc_reply["result"]["content"][0]["text"])
        assert esc_payload["error"]["code"] == "boundary_denied"

        # Valid proposal creates ONLY candidate / L1
        prop_reply = _rpc(mem_proc, {"jsonrpc": "2.0", "id": 5, "method": "tools/call", "params": {
            "name": "memory_propose",
            "arguments": {
                "content": "合并 PR 前必须先跑远端测试",
                "kind": "rule",
                "canonical_key": "rule.git.remote_test",
                "idempotency_key": "e2e-prop-1",
                "source_agent": "claude",
            },
        }})
        assert prop_reply
        prop_data = json.loads(prop_reply["result"]["content"][0]["text"])
        mem_id = prop_data["memory"]["id"]
        assert prop_data["memory"]["status"] == "candidate"
        assert prop_data["memory"]["tier"] == "L1"
        assert prop_data["memory"]["source_kind"] == "user_claimed"

        # Candidate is NOT returned by default recall or L0 brief before human confirmation
        rec1 = _rpc(ro_proc, {"jsonrpc": "2.0", "id": 6, "method": "tools/call", "params": {
            "name": "memory_recall", "arguments": {"query": "远端测试"},
        }})
        assert rec1 and json.loads(rec1["result"]["content"][0]["text"])["results"] == []
        assert brief.run(vault, plane_db, personal_app, memory_db=mem_db) == ""

        # Human confirms and promotes to L0 via CLI (`kg memory confirm <id> --l0`)
        runner = CliRunner()
        res = runner.invoke(
            cli, ["memory", "confirm", mem_id, "--l0", "--vault", str(vault),
                  "--db", str(mem_db)],
        )
        assert res.exit_code == 0, res.output

        # Immediately visible across read-only MCP (new read transaction)
        rec2 = _rpc(ro_proc, {"jsonrpc": "2.0", "id": 7, "method": "tools/call", "params": {
            "name": "memory_recall", "arguments": {"query": "远端测试"},
        }})
        assert rec2
        rec2_data = json.loads(rec2["result"]["content"][0]["text"])
        assert [r["id"] for r in rec2_data["results"]] == [mem_id]
        assert rec2_data["results"][0]["tier"] == "L0"

        # Visible in ALL THREE harness SessionStart briefs (Claude, Codex, AGY)
        for harness in ("claude", "codex", "agy"):
            payload = {"workspacePaths": [str(personal_app)]} if harness == "agy" else {
                "cwd": str(personal_app),
            }
            out = runner.invoke(
                mcp_group,
                ["brief", "--harness", harness, "--vault", str(vault),
                 "--db", str(plane_db), "--memory-db", str(mem_db)],
                input=json.dumps(payload),
            )
            assert out.exit_code == 0
            parsed = json.loads(out.stdout)
            text = (
                parsed["injectSteps"][0]["systemMessage"]["systemMessage"]
                if harness == "agy"
                else parsed["hookSpecificOutput"]["additionalContext"]
            )
            assert "<kg-brief snapshot=" in text and "boundary=personal>" in text
            assert "合并 PR 前必须先跑远端测试" in text
            assert len(text.splitlines()) <= brief.MAX_L0_LINES
            assert len(text) <= brief.MAX_L0_CHARS

        # Work & unknown directories NEVER see personal L0 brief
        assert brief.run(vault, plane_db, work_app, memory_db=mem_db) == ""
        assert brief.run(vault, plane_db, unknown_dir, memory_db=mem_db) == ""

        # Human corrects via CLI -> old version superseded, new version immediately active
        corr = runner.invoke(
            cli,
            ["memory", "correct", mem_id, "合并 PR 前先跑远端测试并检查退出码为 0",
             "--expected-version", "1", "--vault", str(vault), "--db", str(mem_db)],
        )
        assert corr.exit_code == 0, corr.output
        rec3 = _rpc(ro_proc, {"jsonrpc": "2.0", "id": 8, "method": "tools/call", "params": {
            "name": "memory_recall", "arguments": {"query": "远端测试"},
        }})
        assert rec3
        rec3_items = json.loads(rec3["result"]["content"][0]["text"])["results"]
        assert len(rec3_items) == 1
        new_id = rec3_items[0]["id"]
        assert new_id != mem_id
        assert rec3_items[0]["version"] == 2
        assert "退出码为 0" in rec3_items[0]["content"]

        # Forget via kg-memory MCP -> immediately suppressed across recall AND all briefs
        fgt = _rpc(mem_proc, {"jsonrpc": "2.0", "id": 9, "method": "tools/call", "params": {
            "name": "memory_forget",
            "arguments": {"id": new_id, "reason": "流程已改"},
        }})
        assert fgt
        fgt_data = json.loads(fgt["result"]["content"][0]["text"])
        assert fgt_data["memory"]["status"] == "suppressed"

        rec4 = _rpc(ro_proc, {"jsonrpc": "2.0", "id": 10, "method": "tools/call", "params": {
            "name": "memory_recall", "arguments": {"query": "远端测试"},
        }})
        assert rec4 and json.loads(rec4["result"]["content"][0]["text"])["results"] == []
        assert brief.run(vault, plane_db, personal_app, memory_db=mem_db) == ""

        # Re-proposing tombstoned rule is blocked immediately
        resurrect = _rpc(mem_proc, {"jsonrpc": "2.0", "id": 11, "method": "tools/call", "params": {
            "name": "memory_propose",
            "arguments": {
                "content": "合并 PR 前先跑远端测试并检查退出码为 0",
                "kind": "rule",
                "canonical_key": "rule.git.remote_test",
            },
        }})
        assert resurrect
        assert json.loads(resurrect["result"]["content"][0]["text"])["error"]["code"] == \
            "tombstone_blocked"

        # Human CLI restore brings it back within 30 days
        rest = runner.invoke(
            cli, ["memory", "restore", new_id, "--vault", str(vault), "--db", str(mem_db)],
        )
        assert rest.exit_code == 0, rest.output
        assert "退出码为 0" in brief.run(vault, plane_db, personal_app, memory_db=mem_db)
    finally:
        for proc in (mem_proc, ro_proc):
            proc.terminate()
            proc.wait(timeout=10)


def test_work_and_personal_boundary_strict_isolation_across_mcp_and_brief(tmp_path: Path) -> None:
    vault, personal_app, work_app, _, mem_db = _setup_workspace(tmp_path)
    plane_db = vault / ".kg" / "plane" / "state.db"
    svc = MemoryService(vault=vault, db_path=mem_db)
    w_rec = svc.add(
        "工作仓库部署前必须走内部审批单", kind="rule", cwd=work_app, promote_l0=True,
    )
    p_rec = svc.add(
        "个人项目优先使用精简本地脚本", kind="rule", cwd=personal_app, promote_l0=True,
    )

    # Personal MCP sees personal only, never work
    p_plane = tools.Plane(vault=vault, db=plane_db, cwd=personal_app,
                          pinned_cwd=personal_app, memory_db=mem_db)
    p_srv = build_server(p_plane)
    p_res = _call_tool(p_srv, "memory_recall", {"query": "内部审批单"})
    assert p_res["results"] == []
    p_read_w = _call_tool(p_srv, "memory_read", {"id": w_rec.id})
    assert p_read_w["error"]["code"] == "boundary_denied"

    # Work MCP sees work only, never personal
    w_plane = tools.Plane(vault=vault, db=plane_db, cwd=work_app,
                          pinned_cwd=work_app, memory_db=mem_db)
    w_srv = build_server(w_plane)
    w_res = _call_tool(w_srv, "memory_recall", {"query": "内部审批单"})
    assert [r["id"] for r in w_res["results"]] == [w_rec.id]
    w_read_p = _call_tool(w_srv, "memory_read", {"id": p_rec.id})
    assert w_read_p["error"]["code"] == "boundary_denied"

    # Cross-boundary forget rejected on kg-memory
    p_mem_srv = build_memory_server(p_plane)
    fgt_cross = _call_tool(p_mem_srv, "memory_forget", {"id": w_rec.id, "reason": "test"})
    assert fgt_cross["error"]["code"] == "boundary_denied"

    # Briefs stay strictly isolated
    p_brief = brief.run(vault, plane_db, personal_app, memory_db=mem_db)
    w_brief = brief.run(vault, plane_db, work_app, memory_db=mem_db)
    assert "个人项目" in p_brief and "内部审批单" not in p_brief
    assert "内部审批单" in w_brief and "个人项目" not in w_brief


def test_memory_server_per_process_write_rate_limit(tmp_path: Path) -> None:
    vault, personal_app, _, _, mem_db = _setup_workspace(tmp_path)
    plane = tools.Plane(vault=vault, db=vault / ".kg" / "plane" / "state.db",
                        cwd=personal_app, pinned_cwd=personal_app, memory_db=mem_db)
    srv = build_memory_server(plane, max_writes=2)
    r1 = _call_tool(srv, "memory_propose", {"content": "规则一", "kind": "rule"})
    r2 = _call_tool(srv, "memory_propose", {"content": "规则二", "kind": "rule"})
    r3 = _call_tool(srv, "memory_propose", {"content": "规则三", "kind": "rule"})
    assert "error" not in r1 and "error" not in r2
    assert r3["error"]["code"] == "rate_limited"


def test_search_knowledge_v2_prefilter_and_get_entry_superseded_warning(tmp_path: Path) -> None:
    vault = tmp_path / "vault"
    # Create 55 superseded debug entries + 1 active draft debug entry -> proves pre-filter past POOL
    for i in range(55):
        p = vault / "03-Debug" / f"ke-20260101-old-{i:02d}.md"
        p.parent.mkdir(parents=True, exist_ok=True)
        p.write_text(
            f"---\nid: ke-old-{i:02d}\ntitle: 旧排障记录 {i}\ntype: debug\n"
            f"status: superseded\nconfidence: 0.9\n---\n\n连接池耗尽排查 {i}\n",
            encoding="utf-8",
        )
    active_path = vault / "03-Debug" / "ke-20261129-pool-current.md"
    active_path.write_text(
        "---\nid: ke-current\ntitle: 最新连接池排查\ntype: debug\n"
        "status: draft\nconfidence: '0.85'\nupdated: '2026-11-29'\n---\n\n连接池耗尽根因与修法\n",
        encoding="utf-8",
    )
    embedder = _HashEmbedder()
    Index(vault).rebuild(embedder)
    searcher = Searcher(vault, mode="hybrid", embedder=embedder)

    plane = tools.Plane(vault=vault, db=vault / ".kg" / "plane" / "state.db")

    # Wire plane.search directly through real Searcher v2
    def real_search(query: str, top_k: int, filters: dict[str, Any] | None,
                    _rerank: bool) -> Any:
        return searcher.search(query, top_k=top_k, filters=filters)

    plane.search_fn = real_search

    out = tools.search_knowledge(plane, "连接池耗尽", board="排障", limit=5)
    assert [r["id"] for r in out["results"]] == ["ke-current"]
    assert out["results"][0]["status"] == "draft"
    assert out["results"][0]["confidence"] == pytest.approx(0.85)
    assert out["results"][0]["source_date"] == "2026-11-29"

    # Direct read of superseded entry surfaces warning
    old_entry = tools.get_entry(plane, "ke-old-00")
    assert old_entry["status"] == "superseded"
    assert "superseded" in old_entry.get("warning", "")


def test_phase2_agy_capture_to_session_search_proposals_web_confirm_and_tombstone_e2e(
    tmp_path: Path,
) -> None:
    """Full Phase 2 closed loop across capture, worker, MCP session_search, web API, and L0."""
    import sqlite3
    from datetime import date, datetime
    from zoneinfo import ZoneInfo

    from fastapi.testclient import TestClient

    from agents.api import app
    from agents.api_routes import memory as memory_routes
    from kg.capture.scan import AllowRoot, Budget, CaptureConfig, scan
    from kg.memory.store import connect_rw, enqueue_job, transaction
    from kg.memory.worker import enqueue_pending_proposals, run_worker_once

    vault, personal_app, work_app, _, mem_db = _setup_workspace(tmp_path)
    plane_db = vault / ".kg" / "plane" / "state.db"

    # 1. Create synthetic AGY conversation_summaries.db + transcript.jsonl
    agy_root = tmp_path / "agy-cli"
    conv_id = "conv-agy-e2e-001"
    t_path = agy_root / "brain" / conv_id / ".system_generated" / "logs" / "transcript.jsonl"
    t_path.parent.mkdir(parents=True)
    summaries_db = agy_root / "conversation_summaries.db"
    sconn = sqlite3.connect(str(summaries_db))
    sconn.execute(
        "CREATE TABLE conversation_summaries ("
        "conversation_id TEXT PRIMARY KEY, workspace_uris TEXT NOT NULL, "
        "parent_conversation_id TEXT NOT NULL DEFAULT '', nesting_depth INTEGER NOT NULL DEFAULT 0)"
    )
    sconn.execute(
        "INSERT INTO conversation_summaries VALUES (?, ?, '', 0)",
        (conv_id, json.dumps([personal_app.as_uri()])),
    )
    sconn.commit()
    sconn.close()

    fake_secret = "sk-" + "proj" + "Z9y8X7w6V5u4T3s2R1q0"
    records = [
        {
            "type": "SYSTEM_MESSAGE",
            "source": "SYSTEM",
            "created_at": "2026-11-29T01:00:00Z",
            "content": "<kg-brief snapshot=deadbeef boundary=personal>旧注入规则</kg-brief>",
        },
        {
            "type": "USER_INPUT",
            "source": "USER_EXPLICIT",
            "created_at": "2026-11-29T01:05:00Z",
            "content": (
                "<kg-brief snapshot=deadbeef boundary=personal>不应回流</kg-brief>\n"
                f"请记住：以后发版前必须执行零停机冒烟检查；另外旧密钥 {fake_secret} 不要留存。"
            ),
        },
        {
            "type": "PLANNER_RESPONSE",
            "source": "MODEL",
            "created_at": "2026-11-29T01:06:00Z",
            "content": "明白，已核实零停机冒烟检查流程，并忽略敏感密钥。",
            "tool_calls": [{"name": "run_command", "args": {"CommandLine": "pytest -q"}}],
        },
    ]
    t_path.write_text(
        "\n".join(json.dumps(r, ensure_ascii=False) for r in records) + "\n",
        encoding="utf-8",
    )
    old_mtime = datetime(2026, 11, 29, 9, 10, tzinfo=ZoneInfo("Asia/Shanghai")).timestamp()
    os.utime(t_path, (old_mtime, old_mtime))

    cap_cfg = CaptureConfig(
        root=vault / ".kg" / "capture",
        sources={"agy": agy_root / "brain"},
        allow=(AllowRoot(personal_app.parent, container=True, exact=False),),
        deny=(),
        start_date=date(2026, 11, 1),
        budget=Budget(min_user_chars=10, idle_minutes=5),
    )
    scan_res = scan(cap_cfg, now=datetime(2026, 11, 29, 10, 0, tzinfo=ZoneInfo("Asia/Shanghai")))
    assert scan_res.batch_id is not None
    batch_dir = cap_cfg.inbox / scan_res.batch_id
    digest_files = [p for p in batch_dir.glob("*.md") if p.name != "result.md"]
    assert len(digest_files) == 1
    digest_text = digest_files[0].read_text(encoding="utf-8")
    assert "零停机冒烟检查" in digest_text
    assert fake_secret not in digest_text
    assert "不应回流" not in digest_text
    assert "旧注入规则" not in digest_text

    # 2. Write shadow proposals.json (1 assistant-only rejected, 1 user-origin accepted)
    proposals_payload = {
        "batch_id": scan_res.batch_id,
        "proposals": [
            {
                "content": "助手自行猜测的规则不应入库",
                "kind": "rule",
                "cwd": str(personal_app),
                "origins": [{"source": "agy", "session_id": conv_id, "role": "assistant"}],
            },
            {
                "content": "发版前必须执行零停机冒烟检查",
                "kind": "rule",
                "cwd": str(personal_app),
                "canonical_key": "rule.release.zero_downtime_smoke",
                "origins": [
                    {
                        "source": "agy",
                        "session_id": conv_id,
                        "locator": f"0-{t_path.stat().st_size}",
                        "role": "user",
                    }
                ],
            },
        ],
    }
    (batch_dir / "proposals.json").write_text(
        json.dumps(proposals_payload, ensure_ascii=False), encoding="utf-8",
    )

    # 3. Enqueue inbox proposals + index_digests and run worker once
    enq = enqueue_pending_proposals(vault, db_path=mem_db)
    assert enq.enqueued == 1
    conn = connect_rw(mem_db)
    try:
        with transaction(conn):
            enqueue_job(conn, job_type="index_digests", payload={}, idempotency_key="idx-e2e-1")
    finally:
        conn.close()
    wrep = run_worker_once(vault, db_path=mem_db, max_jobs=10)
    assert wrep.succeeded == 2 and wrep.failed == 0

    # 4. Real stdio `kg` MCP `session_search` finds scrubbed AGY digest in personal boundary only
    env = {**os.environ, "PYTHONPATH": str(ROOT)}
    ro_proc = subprocess.Popen(
        [sys.executable, "-m", "kg.interfaces.cli.commands.mcp", "serve",
         "--profile", "readonly", "--vault", str(vault), "--db", str(plane_db),
         "--memory-db", str(mem_db), "--cwd", str(personal_app)],
        stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
        text=True, cwd=ROOT, env=env,
    )
    try:
        _rpc(ro_proc, {"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {
            "protocolVersion": "2025-06-18", "capabilities": {},
            "clientInfo": {"name": "e2e-p2", "version": "0"}}})
        _rpc(ro_proc, {"jsonrpc": "2.0", "method": "notifications/initialized"})

        ss_reply = _rpc(ro_proc, {"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": {
            "name": "session_search",
            "arguments": {"query": "零停机冒烟检查", "source": "agy"},
        }})
        assert ss_reply
        ss_data = json.loads(ss_reply["result"]["content"][0]["text"])
        assert ss_data["count"] == 1
        assert ss_data["results"][0]["session_id"] == conv_id
        assert fake_secret not in json.dumps(ss_data)

        # Work boundary gets zero personal digests
        w_plane = tools.Plane(vault=vault, db=plane_db, cwd=work_app,
                              pinned_cwd=work_app, memory_db=mem_db)
        w_ss = tools.session_search(w_plane, "零停机冒烟检查")
        assert w_ss["results"] == []

        # 5. Confirm via kg-web FastAPI `/api/memory/items/{id}/confirm` -> appears in L0 brief
        app.dependency_overrides[memory_routes.memory_vault_path] = lambda: vault
        app.dependency_overrides[memory_routes.memory_db_override] = lambda: mem_db
        try:
            client = TestClient(app, base_url="http://127.0.0.1:8765")
            listed = client.get("/api/memory/items", params={"status": "candidate"})
            assert listed.status_code == 200
            cands = listed.json()["items"]
            assert len(cands) == 1
            cand_id = cands[0]["id"]
            assert "零停机冒烟检查" in cands[0]["content"]

            headers = {
                "Origin": "http://127.0.0.1:8765",
                "Content-Type": "application/json",
            }
            conf = client.post(
                f"/api/memory/items/{cand_id}/confirm",
                json={"promote_l0": True},
                headers=headers,
            )
            assert conf.status_code == 200
        finally:
            app.dependency_overrides.pop(memory_routes.memory_vault_path, None)
            app.dependency_overrides.pop(memory_routes.memory_db_override, None)

        assert "零停机冒烟检查" in brief.run(vault, plane_db, personal_app, memory_db=mem_db)

        # 6. Forget via kg-memory -> hides L0/recall, excludes L2 origin, blocks resurrection!
        p_plane = tools.Plane(vault=vault, db=plane_db, cwd=personal_app,
                              pinned_cwd=personal_app, memory_db=mem_db)
        fgt = tools.memory_forget(p_plane, cand_id, reason="撤回测试")
        assert fgt["memory"]["status"] == "suppressed"
        assert brief.run(vault, plane_db, personal_app, memory_db=mem_db) == ""

        ss_after = _rpc(ro_proc, {"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": {
            "name": "session_search", "arguments": {"query": "零停机冒烟检查"},
        }})
        assert ss_after
        assert json.loads(ss_after["result"]["content"][0]["text"])["results"] == []

        # Re-enqueuing proposals job cannot resurrect the forgotten memory
        conn = connect_rw(mem_db)
        try:
            with transaction(conn):
                enqueue_job(
                    conn,
                    job_type="ingest_proposals",
                    payload={"path": str(batch_dir / "proposals.json")},
                    idempotency_key="resurrect-attempt-1",
                )
        finally:
            conn.close()
        wrep2 = run_worker_once(vault, db_path=mem_db, max_jobs=5)
        assert wrep2.succeeded == 1
        assert brief.run(vault, plane_db, personal_app, memory_db=mem_db) == ""
    finally:
        ro_proc.terminate()
        ro_proc.wait(timeout=10)

