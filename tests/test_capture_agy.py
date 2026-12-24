"""Tests for Antigravity (AGY) session capture, metadata lookup, brief stripping and redaction."""

from __future__ import annotations

import json
import os
import sqlite3
import time
from datetime import date, datetime, timedelta
from pathlib import Path
from typing import Any
from urllib.parse import quote

import pytest

from kg.capture.scan import (
    TZ,
    AllowRoot,
    Budget,
    CaptureConfig,
    _load_agy_metadata,
    scan,
)
from kg.capture.sessions import (
    AUTOLOOP_PROMPT_PREFIX,
    SessionInfo,
    agy_blocks,
    iter_blocks,
)


def _at(minute: int) -> datetime:
    return datetime.now(TZ) + timedelta(minutes=minute)


def _agy_record(
    kind: str,
    source: str,
    *,
    content: Any = None,
    tool_calls: Any = None,
    created_at: str = "2026-11-04T02:00:00Z",
    **extra: Any,
) -> str:
    rec: dict[str, Any] = {
        "type": kind,
        "source": source,
        "created_at": created_at,
        "status": "DONE",
        **extra,
    }
    if content is not None:
        rec["content"] = content
    if tool_calls is not None:
        rec["tool_calls"] = tool_calls
    return json.dumps(rec, ensure_ascii=False) + "\n"


def _write_transcript(
    brain: Path,
    conv_id: str,
    lines: list[str],
    *,
    filename: str = "transcript.jsonl",
    age: float = 3600,
) -> Path:
    log_dir = brain / conv_id / ".system_generated" / "logs"
    log_dir.mkdir(parents=True, exist_ok=True)
    file = log_dir / filename
    file.write_text("".join(lines), encoding="utf-8")
    stamp = time.time() - age
    os.utime(file, (stamp, stamp))
    return file


def _init_summaries_db(
    db_path: Path,
    summaries: list[tuple[str, str, str, int]],
    *,
    parents: list[tuple[str, str]] | None = None,
    with_parents_table: bool = True,
) -> None:
    db_path.parent.mkdir(parents=True, exist_ok=True)
    conn = sqlite3.connect(db_path)
    conn.execute(
        "CREATE TABLE conversation_summaries ("
        "conversation_id TEXT PRIMARY KEY, "
        "workspace_uris TEXT NOT NULL DEFAULT '', "
        "parent_conversation_id TEXT NOT NULL DEFAULT '', "
        "nesting_depth INTEGER NOT NULL DEFAULT 0"
        ")"
    )
    conn.executemany(
        "INSERT INTO conversation_summaries "
        "(conversation_id, workspace_uris, parent_conversation_id, nesting_depth) "
        "VALUES (?, ?, ?, ?)",
        summaries,
    )
    if with_parents_table:
        conn.execute(
            "CREATE TABLE conversation_parents ("
            "conversation_id TEXT PRIMARY KEY, "
            "parent_id TEXT NOT NULL"
            ") WITHOUT ROWID"
        )
        if parents:
            conn.executemany(
                "INSERT INTO conversation_parents (conversation_id, parent_id) VALUES (?, ?)",
                parents,
            )
    conn.commit()
    conn.close()


def _file_uri(path: Path) -> str:
    return "file://" + quote(str(path), safe="/")


def _agy_config(
    tmp_path: Path, agy_source: Path, **budget: int
) -> CaptureConfig:
    return CaptureConfig(
        root=tmp_path / "vault" / ".kg" / "capture",
        sources={"agy": agy_source},
        allow=(AllowRoot(tmp_path / "work", container=True, exact=False),),
        deny=(tmp_path / "work" / "company",),
        start_date=date(2026, 1, 1),
        budget=Budget(**{"min_user_chars": 5, **budget}),
    )


def test_agy_blocks_parses_turns_tools_errors_and_skips_noise() -> None:
    info = SessionInfo("agy", session_id="conv-1", cwd="/tmp/repo")
    brief = "<kg-brief snapshot=1234abcd boundary=personal>\n- 不应回流的旧规则\n</kg-brief>"

    lines = [
        _agy_record("SYSTEM_MESSAGE", "SYSTEM", content=f"{brief}\n系统提醒"),
        _agy_record("CHECKPOINT", "SYSTEM", content="checkpoint payload"),
        _agy_record("GENERIC", "MODEL", content="raw tool stdout blob"),
        _agy_record("USER_INPUT", "USER_EXPLICIT", content=f"{brief}\n帮我排查 SQLite 锁定问题"),
        _agy_record("USER_INPUT", "USER_EXPLICIT", content=brief),
        _agy_record("USER_INPUT", "SYSTEM", content="should be ignored"),
        _agy_record(
            "PLANNER_RESPONSE",
            "MODEL",
            content=f"{brief}\n先把连接改成只读 URI 再跑测试。",
            tool_calls=[
                {"name": "read_file", "args": {"Path": "/repo/store.py"}},
                {"name": "edit_file", "args": {"Path": "/repo/store.py", "Target": "a"}},
                {"name": "write_file", "args": {"Path": "/repo/new_test.py", "Content": "x"}},
                {"name": "run_command", "args": {"CommandLine": "pytest -q tests/test_store.py"}},
                {"name": "search_web", "args": {"query": "sqlite uri mode ro"}},
            ],
        ),
        _agy_record(
            "ERROR_MESSAGE", "SYSTEM", error="sqlite3.OperationalError: database is locked"
        ),
        _agy_record("ERROR_MESSAGE", "MODEL", content="tool timeout after 10s"),
        _agy_record("ERROR_MESSAGE", "SYSTEM", message="rate limit exceeded"),
        _agy_record("UNKNOWN_TYPE", "MODEL", content="ignored safely"),
        json.dumps({"type": "PLANNER_RESPONSE", "source": "MODEL", "tool_calls": "not-a-list"})
        + "\n",
    ]

    blocks = [
        b for b in iter_blocks("agy", "".join(lines).encode("utf-8"), 0, info) if b.role
    ]
    assert info.skip == ""
    assert [(b.role, b.text) for b in blocks] == [
        ("user", "帮我排查 SQLite 锁定问题"),
        ("assistant", "先把连接改成只读 URI 再跑测试。"),
        ("tool", "read_file: /repo/store.py"),
        ("tool", "edit_file: /repo/store.py"),
        ("tool", "write_file: /repo/new_test.py"),
        ("tool", "run_command: pytest -q tests/test_store.py"),
        ("tool", "search_web: sqlite uri mode ro"),
        ("error", "sqlite3.OperationalError: database is locked"),
        ("error", "tool timeout after 10s"),
        ("error", "rate limit exceeded"),
    ]


def test_agy_blocks_marks_autoloop_and_cospan_and_folds_pastes() -> None:
    cospan_info = SessionInfo("agy")
    rec = json.loads(
        _agy_record(
            "USER_INPUT",
            "USER_EXPLICIT",
            content="前缀说明\n[cospan delegation context]\n请评审这段代码",
        )
    )
    agy_blocks(rec, 100, cospan_info)
    assert cospan_info.skip == "cospan"

    autoloop_info = SessionInfo("agy")
    rec_auto = json.loads(
        _agy_record(
            "USER_INPUT",
            "USER_EXPLICIT",
            content=AUTOLOOP_PROMPT_PREFIX + "「整理」处理批次",
        )
    )
    agy_blocks(rec_auto, 100, autoloop_info)
    assert autoloop_info.skip == "autoloop"

    paste_info = SessionInfo("agy")
    rec_paste = json.loads(
        _agy_record(
            "USER_INPUT",
            "USER_EXPLICIT",
            content=(
                '<pasted_content id="p1">'
                + "line=value\n" * 40
                + "</pasted_content>\n帮我看看"
            ),
        )
    )
    [block] = agy_blocks(rec_paste, 100, paste_info)
    assert "〔粘贴" in block.text and "帮我看看" in block.text


def test_agy_iter_blocks_unknown_source_raises_value_error() -> None:
    with pytest.raises(ValueError, match="未知的会话来源"):
        iter_blocks("antigravity", b"{}\n", 0, SessionInfo("antigravity"))


@pytest.mark.parametrize("point_to_brain", [True, False])
def test_agy_scan_discovers_only_transcript_jsonl_and_renders_operations(
    tmp_path: Path, point_to_brain: bool
) -> None:
    agy_root = tmp_path / "antigravity"
    brain = agy_root / "brain"
    app_dir = tmp_path / "work" / "my app"
    app_dir.mkdir(parents=True)

    _init_summaries_db(
        agy_root / "conversation_summaries.db",
        [("conv-main-001", json.dumps([_file_uri(app_dir)]), "", 0)],
    )

    lines = [
        _agy_record("SYSTEM_MESSAGE", "SYSTEM", content="internal system prompt"),
        _agy_record(
            "USER_INPUT",
            "USER_EXPLICIT",
            content="<kg-brief snapshot=aaaa1111 boundary=personal>\n- 注入规则\n</kg-brief>\n"
            "修复配置解析并补测",
        ),
        _agy_record(
            "PLANNER_RESPONSE",
            "MODEL",
            content="已更新解析器并通过全部单测。",
            tool_calls=[
                {"name": "read_file", "args": {"Path": str(app_dir / "parser.py")}},
                {"name": "edit_file", "args": {"Path": str(app_dir / "parser.py")}},
                {"name": "write_file", "args": {"Path": str(app_dir / "test_parser.py")}},
                {"name": "run_command", "args": {"CommandLine": "pytest -q"}},
                {"name": "search_web", "args": {"query": "python urlsplit unquote"}},
            ],
        ),
        _agy_record("GENERIC", "MODEL", content="HUGE_TOOL_STDOUT_SHOULD_BE_SKIPPED"),
        _agy_record("ERROR_MESSAGE", "SYSTEM", error="AssertionError: expected 1"),
    ]
    _write_transcript(brain, "conv-main-001", lines, filename="transcript.jsonl")
    # Must be strictly ignored!
    _write_transcript(brain, "conv-main-001", lines, filename="transcript_full.jsonl")
    other = brain / "conv-main-001" / "extra.jsonl"
    other.write_text("".join(lines), encoding="utf-8")
    os.utime(other, (time.time() - 3600, time.time() - 3600))

    source_path = brain if point_to_brain else agy_root
    config = _agy_config(tmp_path, source_path)
    result = scan(config)

    assert len(result.parts) == 1
    part = result.parts[0]
    assert part.source == "agy"
    assert part.info.session_id == "conv-main-001"
    assert part.info.cwd == str(app_dir)
    assert part.project == "my app"
    assert "修复配置解析并补测" in part.text
    assert "已更新解析器并通过全部单测。" in part.text
    assert "改了 parser.py、test_parser.py" in part.text
    assert "跑了 1 条命令（如 pytest -q）" in part.text
    assert "查了" in part.text and "python urlsplit unquote" in part.text
    assert "[报错] AssertionError: expected 1" in part.text
    assert "注入规则" not in part.text
    assert "<kg-brief" not in part.text
    assert "internal system prompt" not in part.text
    assert "HUGE_TOOL_STDOUT_SHOULD_BE_SKIPPED" not in part.text

    batch = config.inbox / str(result.batch_id)
    manifest = json.loads((batch / "manifest.json").read_text(encoding="utf-8"))
    assert len(manifest["parts"]) == 1
    assert manifest["parts"][0]["file"].endswith("/transcript.jsonl")
    assert manifest["parts"][0]["session"] == "conv-main-001"


def test_agy_skips_subagents_denied_cospan_and_no_workspace_without_reading(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    agy_root = tmp_path / "antigravity"
    brain = agy_root / "brain"
    allowed = tmp_path / "work" / "proj-ok"
    denied = tmp_path / "work" / "company"
    unlisted = tmp_path / "elsewhere" / "other"
    for p in (allowed, denied, unlisted):
        p.mkdir(parents=True)

    _init_summaries_db(
        agy_root / "conversation_summaries.db",
        [
            ("conv-ok", json.dumps([_file_uri(allowed)]), "", 0),
            ("conv-sub-parent", json.dumps([_file_uri(allowed)]), "conv-ok", 0),
            ("conv-sub-depth", json.dumps([_file_uri(allowed)]), "", 2),
            ("conv-sub-table", json.dumps([_file_uri(allowed)]), "", 0),
            ("conv-denied", json.dumps([_file_uri(denied)]), "", 0),
            ("conv-unlisted", json.dumps([_file_uri(unlisted)]), "", 0),
            ("conv-empty-ws", "[]", "", 0),
            ("conv-cospan", json.dumps([_file_uri(allowed)]), "", 0),
        ],
        parents=[("conv-sub-table", "conv-ok")],
    )

    sample = [
        _agy_record("USER_INPUT", "USER_EXPLICIT", content="这是一个正常的测试会话问题"),
        _agy_record("PLANNER_RESPONSE", "MODEL", content="已定位问题并完成修复。"),
    ]
    cospan_sample = [
        _agy_record(
            "USER_INPUT",
            "USER_EXPLICIT",
            content="[cospan delegation context]\n委派的子任务内容",
        ),
    ]

    files: dict[str, Path] = {}
    for cid in (
        "conv-ok",
        "conv-sub-parent",
        "conv-sub-depth",
        "conv-sub-table",
        "conv-denied",
        "conv-unlisted",
        "conv-empty-ws",
        "conv-missing-meta",
    ):
        files[cid] = _write_transcript(brain, cid, sample)
    files["conv-cospan"] = _write_transcript(brain, "conv-cospan", cospan_sample)

    opened_transcripts: set[Path] = set()
    real_open = Path.open

    def tracking_open(self: Path, *args: Any, **kwargs: Any) -> Any:
        if self.name == "transcript.jsonl":
            opened_transcripts.add(self)
        return real_open(self, *args, **kwargs)

    monkeypatch.setattr(Path, "open", tracking_open)

    config = _agy_config(tmp_path, brain)
    result = scan(config)

    assert [p.info.session_id for p in result.parts] == ["conv-ok"]
    assert result.skipped == {
        "subagent": 3,
        "not-allowed": 2,
        "no-workspace": 2,
        "cospan": 1,
    }
    # Subagents, denied/unlisted workspaces, and missing workspaces must NEVER be opened/read!
    assert opened_transcripts == {files["conv-ok"], files["conv-cospan"]}


def test_agy_missing_and_corrupt_db_fail_closed_and_ro_db_works(tmp_path: Path) -> None:
    # 1. Missing DB -> no-workspace (fail-closed)
    missing_root = tmp_path / "missing_agy"
    _write_transcript(
        missing_root / "brain",
        "conv-no-db",
        [_agy_record("USER_INPUT", "USER_EXPLICIT", content="数据库不存在时必须拒绝放行")],
    )
    res_missing = scan(_agy_config(tmp_path / "m", missing_root / "brain"))
    assert res_missing.parts == []
    assert res_missing.skipped == {"no-workspace": 1}

    # 2. Corrupt DB -> logs warning, returns {}, fails closed without crashing
    corrupt_root = tmp_path / "corrupt_agy"
    corrupt_root.mkdir(parents=True)
    (corrupt_root / "conversation_summaries.db").write_bytes(b"not a sqlite database")
    _write_transcript(
        corrupt_root / "brain",
        "conv-corrupt",
        [_agy_record("USER_INPUT", "USER_EXPLICIT", content="损坏数据库也不能崩溃")],
    )
    assert _load_agy_metadata(corrupt_root) == {}
    res_corrupt = scan(_agy_config(tmp_path / "c", corrupt_root / "brain"))
    assert res_corrupt.parts == []
    assert res_corrupt.skipped == {"no-workspace": 1}

    # 3. Legacy DB without conversation_parents table + read-only filesystem permissions
    ro_root = tmp_path / "ro_agy"
    app_dir = tmp_path / "work" / "ro-app"
    app_dir.mkdir(parents=True)
    db_file = ro_root / "conversation_summaries.db"
    _init_summaries_db(
        db_file,
        [("conv-ro", str(app_dir), "", 0)],  # plain path string fallback
        with_parents_table=False,
    )
    _write_transcript(
        ro_root / "brain",
        "conv-ro",
        [_agy_record("USER_INPUT", "USER_EXPLICIT", content="验证只读模式打开数据库")],
    )
    os.chmod(db_file, 0o444)
    try:
        meta = _load_agy_metadata(ro_root / "brain")
        assert meta["conv-ro"].cwd == str(app_dir)
        assert not meta["conv-ro"].is_subagent
        res_ro = scan(_agy_config(tmp_path, ro_root / "brain"))
        assert [p.info.session_id for p in res_ro.parts] == ["conv-ro"]
    finally:
        os.chmod(db_file, 0o644)


def test_agy_capture_time_scrubbing_redacts_secrets_from_digest(tmp_path: Path) -> None:
    agy_root = tmp_path / "antigravity"
    brain = agy_root / "brain"
    app_dir = tmp_path / "work" / "sec-app"
    app_dir.mkdir(parents=True)

    _init_summaries_db(
        agy_root / "conversation_summaries.db",
        [("conv-sec", json.dumps([_file_uri(app_dir)]), "", 0)],
    )

    openai_key = "sk-" + "proj" + "Q7w8E9r0T1y2U3i4O5p6"
    gh_token = "ghp_" + "A" * 30
    bearer_tok = "Ab9Cd8Ef7Gh6Ij5Kl4Mn"
    private_ip = "10.128.4.55"
    secret_pw = "MySecretPwd42!"

    lines = [
        _agy_record(
            "USER_INPUT",
            "USER_EXPLICIT",
            content=f"排查 {private_ip} 认证报错，password: {secret_pw}，key={openai_key}",
        ),
        _agy_record(
            "PLANNER_RESPONSE",
            "MODEL",
            content=f"收到，请立刻吊销 {gh_token} 和 Bearer {bearer_tok}。",
            tool_calls=[
                {
                    "name": "run_command",
                    "args": {
                        "CommandLine": f"curl -H 'Authorization: Bearer {bearer_tok}' "
                        f"http://{private_ip}:8080/health"
                    },
                }
            ],
        ),
    ]
    _write_transcript(brain, "conv-sec", lines)

    config = _agy_config(tmp_path, brain)
    result = scan(config)
    assert len(result.parts) == 1

    batch = config.inbox / str(result.batch_id)
    manifest = json.loads((batch / "manifest.json").read_text(encoding="utf-8"))
    digest = (batch / manifest["parts"][0]["digest"]).read_text(encoding="utf-8")

    for secret in (openai_key, gh_token, bearer_tok, private_ip, secret_pw):
        assert secret not in digest
        assert secret not in result.parts[0].text
    assert "‹已遮›" in digest
    assert manifest["parts"][0]["cwd"] == str(app_dir)


def test_agy_incremental_byte_offset_resume(tmp_path: Path) -> None:
    agy_root = tmp_path / "antigravity"
    brain = agy_root / "brain"
    app_dir = tmp_path / "work" / "inc-app"
    app_dir.mkdir(parents=True)

    _init_summaries_db(
        agy_root / "conversation_summaries.db",
        [("conv-inc", json.dumps([_file_uri(app_dir)]), "", 0)],
    )

    file = _write_transcript(
        brain,
        "conv-inc",
        [
            _agy_record("USER_INPUT", "USER_EXPLICIT", content="第一轮：排查内存占用升高"),
            _agy_record("PLANNER_RESPONSE", "MODEL", content="第一轮结论：缓存没有设置上限。"),
        ],
    )

    config = _agy_config(tmp_path, brain, max_pending_batches=5)
    first = scan(config, now=_at(0))
    assert len(first.parts) == 1
    assert "第一轮：排查内存占用升高" in first.parts[0].text

    # No new bytes -> empty scan
    idle = scan(config, now=_at(1))
    assert idle.parts == []

    # Append a new complete turn + a trailing partial line (session still writing)
    partial = '{"type": "USER_INPUT", "source": "USER_EXPLICIT", "content": "未写完'
    with file.open("a", encoding="utf-8") as handle:
        handle.write(
            _agy_record(
                "USER_INPUT",
                "USER_EXPLICIT",
                content="第二轮：加上 LRU 上限后如何验证？",
                created_at="2026-11-04T03:00:00Z",
            )
        )
        handle.write(
            _agy_record(
                "PLANNER_RESPONSE",
                "MODEL",
                content="第二轮结论：压测 10 万条后 RSS 稳定在 120MB。",
                created_at="2026-11-04T03:01:00Z",
            )
        )
        handle.write(partial)
    stamp = time.time() - 3600
    os.utime(file, (stamp, stamp))

    second = scan(config, now=_at(2))
    assert len(second.parts) == 1
    part = second.parts[0]
    assert part.info.session_id == "conv-inc"
    assert part.info.cwd == str(app_dir)
    assert part.project == "inc-app"
    assert "第二轮：加上 LRU 上限后如何验证？" in part.text
    assert "RSS 稳定在 120MB" in part.text
    assert "第一轮" not in part.text
    assert part.end == file.stat().st_size - len(partial.encode("utf-8"))


@pytest.mark.parametrize("use_glob", [False, True])
def test_orca_agy_sessions_parent_dir_and_glob_capture(tmp_path: Path, use_glob: bool) -> None:
    """Orca AGY layout (`orca/agy-sessions/<hash>/brain` + per-session `conversation_summaries.db`)
    is discovered via either parent dir or glob pattern while keeping subagent & deny guards."""
    orca_root = tmp_path / "orca" / "agy-sessions"
    proj_a = (tmp_path / "code" / "schedNautix").resolve()
    proj_denied = (tmp_path / "work" / "company").resolve()
    proj_a.mkdir(parents=True)
    proj_denied.mkdir(parents=True)

    # Session 1: allowed top-level + a subagent that must be skipped.
    sess1 = orca_root / "aaaa1111"
    _init_summaries_db(
        sess1 / "conversation_summaries.db",
        [
            ("conv-orca-top", json.dumps([f"file://{quote(str(proj_a))}"]), "", 0),
            ("conv-orca-sub", json.dumps([f"file://{quote(str(proj_a))}"]), "conv-orca-top", 1),
        ],
    )
    _write_transcript(
        sess1 / "brain",
        "conv-orca-top",
        [
            _agy_record("USER_INPUT", "USER_EXPLICIT", content="请整理 Orca AGY 会话扫描的设计方案"),
            _agy_record("PLANNER_RESPONSE", "MODEL", content="按会话目录展开 brain 和 summaries db。"),
        ],
    )
    _write_transcript(
        sess1 / "brain",
        "conv-orca-sub",
        [
            _agy_record("USER_INPUT", "USER_EXPLICIT", content="子代理任务不应被捕获进入收件箱"),
            _agy_record("PLANNER_RESPONSE", "MODEL", content="subagent reply"),
        ],
    )

    # Session 2: denied company workspace must be skipped.
    sess2 = orca_root / "bbbb2222"
    _init_summaries_db(
        sess2 / "conversation_summaries.db",
        [("conv-orca-deny", json.dumps([f"file://{quote(str(proj_denied))}"]), "", 0)],
    )
    _write_transcript(
        sess2 / "brain",
        "conv-orca-deny",
        [
            _agy_record("USER_INPUT", "USER_EXPLICIT", content="公司内网仓库排查不应被自动沉淀"),
            _agy_record("PLANNER_RESPONSE", "MODEL", content="denied reply"),
        ],
    )

    source_path = (orca_root / "*" / "brain") if use_glob else orca_root
    config = CaptureConfig(
        root=tmp_path / "vault" / ".kg" / "capture",
        sources={"orca_agy": source_path},
        allow=(AllowRoot(proj_a, container=False, exact=False),),
        deny=(proj_denied,),
        start_date=date(2026, 1, 1),
        budget=Budget(min_user_chars=5),
    )

    res = scan(config, now=_at(1))
    assert len(res.parts) == 1
    part = res.parts[0]
    assert part.source == "agy"
    assert part.info.session_id == "conv-orca-top"
    assert part.project == "schedNautix"
    assert "Orca AGY 会话扫描" in part.text
    assert res.skipped.get("subagent") == 1
    assert res.skipped.get("not-allowed") == 1
