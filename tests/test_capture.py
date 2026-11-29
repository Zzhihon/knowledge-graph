"""Behavior of session capture: what gets read, what is skipped, and resuming."""

from __future__ import annotations

import json
import os
import time
from datetime import date, datetime, timedelta
from pathlib import Path

import pytest
from rich.console import Console

from kg.capture.scan import (
    TZ,
    AllowRoot,
    Budget,
    CaptureConfig,
    pending_batches,
    project_for,
    scan,
)
from kg.capture.sessions import AUTOLOOP_PROMPT_PREFIX, SessionInfo, iter_blocks
from kg.interfaces.cli.commands import capture


def _at(minute: int) -> datetime:
    """Distinct scan times (batch ids are per second), all after the files were written."""
    return datetime.now(TZ) + timedelta(minutes=minute)


def _claude_line(kind: str, content: object, cwd: str, **extra: object) -> str:
    record = {"type": kind, "cwd": cwd, "sessionId": "s-" + Path(cwd).name, "gitBranch": "main",
              "timestamp": "2026-11-04T02:00:00Z", "entrypoint": "cli",
              "message": {"role": kind, "content": content}, **extra}
    return json.dumps(record, ensure_ascii=False) + "\n"


def _session(folder: Path, name: str, lines: list[str], *, age: float = 3600) -> Path:
    folder.mkdir(parents=True, exist_ok=True)
    file = folder / f"{name}.jsonl"
    file.write_text("".join(lines), encoding="utf-8")
    stamp = time.time() - age
    os.utime(file, (stamp, stamp))
    return file


def _config(tmp_path: Path, **budget: int) -> CaptureConfig:
    return CaptureConfig(
        root=tmp_path / "vault" / ".kg" / "capture",
        sources={"claude": tmp_path / "claude", "codex": tmp_path / "codex"},
        allow=(AllowRoot(tmp_path / "work", container=True, exact=False),),
        deny=(tmp_path / "work" / "company",),
        start_date=date(2026, 1, 1),
        budget=Budget(**{"min_user_chars": 5, **budget}),
    )


def _talk(cwd: Path, question: str = "为什么 goroutine 会泄漏？") -> list[str]:
    return [
        _claude_line("user", question, str(cwd)),
        _claude_line("assistant", [
            {"type": "text", "text": "因为 channel 没有接收方，发送方会一直阻塞。"},
            {"type": "tool_use", "name": "Bash", "input": {"command": "go test ./..."}},
        ], str(cwd)),
        _claude_line("user", [{"type": "tool_result", "is_error": True,
                               "content": "FAIL leak_test.go:12"}], str(cwd)),
        _claude_line("user", "<system-reminder>ignore me</system-reminder>好的修一下", str(cwd)),
    ]


def test_project_names_follow_allow_and_deny(tmp_path: Path) -> None:
    config = _config(tmp_path)
    assert project_for(str(tmp_path / "work" / "app" / "sub"), config) == "app"
    assert project_for(str(tmp_path / "work" / "company" / "x"), config) is None
    assert project_for(str(tmp_path / "elsewhere"), config) is None
    exact = CaptureConfig(**{**vars(config), "allow": (AllowRoot(tmp_path, False, True),)})
    assert project_for(str(tmp_path), exact) == tmp_path.name
    assert project_for(str(tmp_path / "child"), exact) is None


def test_scan_writes_readable_digest_and_skips_what_it_must(tmp_path: Path) -> None:
    config = _config(tmp_path)
    claude = tmp_path / "claude"
    _session(claude / "p1", "good", _talk(tmp_path / "work" / "app"))
    _session(claude / "p2", "company", _talk(tmp_path / "work" / "company"))
    _session(claude / "p3", "ours", [_claude_line(
        "user", AUTOLOOP_PROMPT_PREFIX + "「整理」把这件活派给你", str(tmp_path / "work" / "kg"))])
    _session(claude / "p4", "fresh", _talk(tmp_path / "work" / "busy"), age=60)
    _session(claude / "p1" / "subagents", "helper", _talk(tmp_path / "work" / "app"))

    result = scan(config)

    assert [p.project for p in result.parts] == ["app"]
    assert result.skipped == {"autoloop": 1, "not-allowed": 1}
    batch = config.inbox / str(result.batch_id)
    manifest = json.loads((batch / "manifest.json").read_text())
    digest = (batch / manifest["parts"][0]["digest"]).read_text()
    assert "[用户 11-04 10:00] 为什么 goroutine 会泄漏？" in digest
    assert "[操作] 跑了 1 条命令（如 go test ./...）" in digest
    assert "[报错] FAIL leak_test.go:12" in digest
    assert "ignore me" not in digest and "好的修一下" in digest
    assert pending_batches(config) == [result.batch_id]
    assert json.loads((batch / "dispatch.json").read_text()) == {
        "attempts": 1, "last_emitted_at": manifest["created"], "status": "pending",
    }


def test_scan_resumes_where_it_stopped_and_reads_only_new_lines(tmp_path: Path) -> None:
    config = _config(tmp_path, max_pending_batches=5)
    cwd = tmp_path / "work" / "app"
    file = _session(tmp_path / "claude" / "p1", "s", _talk(cwd))
    first = scan(config, now=_at(0))
    assert len(first.parts) == 1

    again = scan(config, now=_at(1))
    assert again.parts == []

    with file.open("a", encoding="utf-8") as handle:
        handle.write(_claude_line("user", "再补一个问题：context 取消怎么传？", str(cwd)))
        handle.write('{"type": "user", "partial')  # still being written: must wait
    stamp = time.time() - 3600
    os.utime(file, (stamp, stamp))
    later = scan(config, now=_at(2))
    assert len(later.parts) == 1
    text = later.parts[0].text
    assert "context 取消怎么传" in text and "goroutine" not in text
    assert later.parts[0].end == file.stat().st_size - len('{"type": "user", "partial')


def test_budget_splits_a_long_session_across_batches(tmp_path: Path) -> None:
    config = _config(tmp_path, max_chars_per_session=200, max_pending_batches=10)
    cwd = str(tmp_path / "work" / "app")
    lines = [_claude_line("user", f"第 {i} 个问题：" + "细节" * 40, cwd) for i in range(6)]
    file = _session(tmp_path / "claude" / "p1", "long", lines)
    seen: list[str] = []
    for minute in range(10):
        result = scan(config, now=_at(minute))
        if not result.parts:
            break
        assert len(result.parts[0].text) < 400
        seen.append(result.parts[0].text)
    assert len(seen) >= 3
    assert all(f"第 {i} 个问题" in "".join(seen) for i in range(6))
    state = json.loads((config.root / "state.json").read_text())["files"][str(file)]
    assert state["offset"] == file.stat().st_size


def test_pending_batches_stop_new_reads(tmp_path: Path) -> None:
    config = _config(tmp_path, max_pending_batches=1)
    _session(tmp_path / "claude" / "p1", "a", _talk(tmp_path / "work" / "app"))
    first = scan(config, now=_at(0))
    _session(tmp_path / "claude" / "p2", "b", _talk(tmp_path / "work" / "other"))
    blocked = scan(config, now=_at(1))
    assert blocked.parts == [] and blocked.pending == [first.batch_id]

    (config.inbox / str(first.batch_id) / "result.md").write_text("done")
    resumed = scan(config, now=_at(2))
    assert [p.project for p in resumed.parts] == ["other"]


def _backlog_batch(config: CaptureConfig, batch_id: str, age_minutes: int) -> Path:
    folder = config.inbox / batch_id
    folder.mkdir(parents=True)
    created = _at(-age_minutes).isoformat()
    (folder / "manifest.json").write_text(json.dumps({"batch": batch_id, "created": created}))
    return folder


def _run_scan(
    config: CaptureConfig, monkeypatch: pytest.MonkeyPatch, *, dry_run: bool = False
) -> None:
    vault = config.root.parents[1]
    monkeypatch.setattr(capture, "_capture_config", lambda console: (vault, config))
    capture.run_capture_scan_command(dry_run=dry_run, autoloop=True, console=Console())


@pytest.mark.parametrize("legacy_created", [True, False])
def test_capture_retries_oldest_legacy_batch(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str],
    legacy_created: bool,
) -> None:
    config = _config(tmp_path)
    oldest = _backlog_batch(config, "20261104-090000", 60)
    newest = _backlog_batch(config, "20261104-100000", 50)
    if not legacy_created:
        (oldest / "manifest.json").write_text("{}")
        timestamp = _at(-60).timestamp()
        os.utime(oldest, (timestamp, timestamp))

    _run_scan(config, monkeypatch)

    output = capsys.readouterr().out
    assert output.startswith(f"重派待整理批次 {oldest.name}（第 2/3 次）")
    [event] = json.loads(output.split("```agent-autoloop\n")[1].splitlines()[0])["events"]
    assert event["id"] == f"capture-{oldest.name}-r2"
    assert event["type"] == "capture.ready"
    assert event["subject"] == f"capture:{oldest.name}"
    dispatch = json.loads((oldest / "dispatch.json").read_text())
    assert dispatch["attempts"] == 2 and dispatch["status"] == "pending"
    assert _at(-1) < datetime.fromisoformat(dispatch["last_emitted_at"]) <= _at(0)
    assert not (newest / "dispatch.json").exists()

    _run_scan(config, monkeypatch)

    output = capsys.readouterr().out
    assert output.startswith("没事可做：还有 2 批没整理完")
    assert "重试冷却中" in output and "capture.ready" not in output
    assert json.loads((oldest / "dispatch.json").read_text()) == dispatch


def test_capture_dead_letter_releases_backlog_and_is_collected(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str],
) -> None:
    from kg.capture.brief import collect_brief

    config = _config(tmp_path, max_pending_batches=1, max_dispatch_attempts=2,
                     retry_cooldown_minutes=0)
    batch = _backlog_batch(config, "20261104-090000", 60)
    _session(tmp_path / "claude" / "p1", "a", _talk(tmp_path / "work" / "app"))
    _run_scan(config, monkeypatch)
    dispatch_file = batch / "dispatch.json"
    dispatch = json.loads(dispatch_file.read_text())
    assert dispatch["attempts"] == 2
    capsys.readouterr()

    _run_scan(config, monkeypatch)

    output = capsys.readouterr().out
    assert output.startswith(f"死信批次 {batch.name}：超过最大重试次数")
    assert "capture.ready" not in output
    assert json.loads(dispatch_file.read_text()) == {**dispatch, "status": "dead_letter"}
    result = (batch / "result.md").read_text()
    assert result.splitlines()[0] == f"# 批次 {batch.name} 整理失败（超过重试上限）"
    assert pending_batches(config) == []
    vault = config.root.parents[1]
    _, brief_file = collect_brief(vault, config, fetch=False)
    assert json.loads(brief_file.read_text())["batches"] == [
        f".kg/capture/inbox/{batch.name}/result.md",
    ]

    _run_scan(config, monkeypatch)

    assert "capture.ready" in capsys.readouterr().out
    assert len(pending_batches(config)) == 1
    assert batch.name not in pending_batches(config)


def test_capture_recovers_dead_letter_without_result(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str],
) -> None:
    config = _config(tmp_path, max_pending_batches=1)
    batch = _backlog_batch(config, "20261104-090000", 0)
    dispatch = {"attempts": 3, "last_emitted_at": _at(0).isoformat(), "status": "dead_letter"}
    (batch / "dispatch.json").write_text(json.dumps(dispatch))

    _run_scan(config, monkeypatch)

    assert capsys.readouterr().out.startswith("死信批次")
    assert (batch / "result.md").exists()
    assert pending_batches(config) == []


@pytest.mark.parametrize(("age", "maximum", "preview"), [
    (60, 3, "重派待整理批次"), (60, 1, "死信批次"), (0, 1, "重试冷却中"),
])
def test_capture_backlog_dry_run_does_not_write(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str],
    age: int, maximum: int, preview: str,
) -> None:
    config = _config(tmp_path, max_pending_batches=1, max_dispatch_attempts=maximum)
    batch = _backlog_batch(config, "20261104-090000", age)
    hidden = _backlog_batch(config, ".unpublished.tmp", 60)
    assert pending_batches(config) == [batch.name]

    _run_scan(config, monkeypatch, dry_run=True)

    output = capsys.readouterr().out
    assert output.startswith("预览，不写入：") and preview in output
    assert "capture.ready" not in output
    assert sorted(config.root.rglob("*")) == sorted([
        config.inbox, batch, hidden, batch / "manifest.json", hidden / "manifest.json",
    ])


def test_codex_sessions_skip_preambles_and_subagents(tmp_path: Path) -> None:
    config = _config(tmp_path)
    cwd = str(tmp_path / "work" / "app")

    def line(kind: str, payload: dict[str, object]) -> str:
        return json.dumps({"type": kind, "timestamp": "2026-11-04T02:00:00Z", "payload": payload},
                          ensure_ascii=False) + "\n"

    def message(role: str, text: str) -> str:
        part = "input_text" if role == "user" else "output_text"
        return line("response_item", {"type": "message", "role": role,
                                      "content": [{"type": part, "text": text}]})

    meta = {"id": "c1", "cwd": cwd, "thread_source": "user"}
    _session(tmp_path / "codex", "main", [
        line("session_meta", meta),
        message("user", "# AGENTS.md instructions\n<INSTRUCTIONS>…"),
        message("user", "<pasted_content id=\"a\">" + "mixed-port: 7890\n" * 50
                + "</pasted_content>\n帮我看看 Tailscale 为什么慢"),
        line("response_item", {"type": "custom_tool_call", "name": "apply_patch",
                               "input": "*** Begin Patch\n*** Update File: net.go\n"}),
        message("assistant", "Clash TUN 让流量绕路了，关掉后 RTT 从 80ms 降到 12ms。"),
    ])
    _session(tmp_path / "codex", "sub", [
        line("session_meta", {**meta, "id": "c2", "thread_source": "subagent"}),
        message("user", "子任务"),
    ])
    result = scan(config)
    assert len(result.parts) == 1
    text = result.parts[0].text
    assert "AGENTS.md" not in text
    assert "〔粘贴 849 字：mixed-port: 7890" in text and text.count("mixed-port") < 15
    assert "帮我看看 Tailscale 为什么慢" in text
    assert "[操作] 改了 net.go" in text and "RTT 从 80ms" in text
    assert result.skipped == {"subagent": 1}


def test_brief_collects_finished_batches_and_inlines_extra_files(tmp_path: Path) -> None:
    from kg.capture.brief import collect_brief

    vault = tmp_path / "vault"
    extra = tmp_path / "digest-{date}.md"
    config = CaptureConfig(**{**vars(_config(tmp_path)),
                              "brief": {"aihot": False, "extra": [str(extra)]}})
    _session(tmp_path / "claude" / "p1", "a", _talk(tmp_path / "work" / "app"))
    done = scan(config)
    (config.inbox / str(done.batch_id) / "result.md").write_text("# 整理结果")
    scan(config, now=_at(1))  # nothing new; no unfinished batch should be listed either
    today = datetime.now(TZ).date().isoformat()
    Path(str(extra).replace("{date}", today)).write_text("GitHub 汇总正文")
    (vault / "11-Experiments").mkdir(parents=True)
    (vault / "11-Experiments" / "lab-x.md").write_text("---\nid: lab-x\nstatus: trying\n---\n")

    brief_id, file = collect_brief(vault, config, fetch=False)
    data = json.loads(file.read_text())

    assert data["id"] == brief_id and brief_id.startswith(today)
    assert data["batches"] == [f".kg/capture/inbox/{done.batch_id}/result.md"]
    assert data["extra"][0]["content"] == "GitHub 汇总正文"
    assert data["experiments"][0]["status"] == "trying"
    assert "aihot" not in data
    again_id, _ = collect_brief(vault, config, fetch=False)
    assert json.loads(file.read_text())["batches"] == []  # the window moved on
    assert again_id != brief_id


def test_iter_blocks_rejects_unknown_source() -> None:
    with pytest.raises(ValueError, match="未知的会话来源"):
        iter_blocks("unknown", b"{}\n", 0, SessionInfo("unknown"))


def test_kg_brief_stripped_in_claude_and_codex(tmp_path: Path) -> None:
    config = _config(tmp_path)
    cwd = tmp_path / "work" / "app"
    brief = "<kg-brief snapshot=deadbeef boundary=personal>\n- 秘密提示规则\n</kg-brief>"

    _session(tmp_path / "claude" / "p1", "briefed", [
        _claude_line("user", f"{brief}\n请问为什么构建失败了？", str(cwd)),
        _claude_line("assistant", f"{brief}\n缺少环境变量导致编译报错。", str(cwd)),
        _claude_line("user", brief, str(cwd)),
    ])

    def codex_line(kind: str, payload: dict[str, object]) -> str:
        return json.dumps(
            {"type": kind, "timestamp": "2026-11-04T02:00:00Z", "payload": payload},
            ensure_ascii=False,
        ) + "\n"

    _session(tmp_path / "codex", "briefed", [
        codex_line("session_meta", {"id": "c-brief", "cwd": str(cwd), "thread_source": "user"}),
        codex_line("response_item", {
            "type": "message",
            "role": "user",
            "content": [{"type": "input_text", "text": f"{brief}\n排查数据库连接超时"}],
        }),
        codex_line("response_item", {
            "type": "message",
            "role": "assistant",
            "content": [{"type": "output_text", "text": f"{brief}\n连接池上限过小。"}],
        }),
    ])

    result = scan(config)
    assert len(result.parts) == 2
    batch = config.inbox / str(result.batch_id)
    for part in result.parts:
        assert "<kg-brief" not in part.text
        assert "秘密提示规则" not in part.text
    combined = "\n".join(p.read_text(encoding="utf-8") for p in batch.glob("*.md"))
    assert "<kg-brief" not in combined
    assert "秘密提示规则" not in combined
    assert "请问为什么构建失败了？" in combined
    assert "缺少环境变量导致编译报错。" in combined
    assert "排查数据库连接超时" in combined
    assert "连接池上限过小。" in combined


def test_capture_time_scrubbing_blocks_secrets_in_claude_and_codex(tmp_path: Path) -> None:
    config = _config(tmp_path)
    cwd = tmp_path / "work" / "app"
    openai_key = "sk-" + "proj" + "A1b2C3d4E5f6G7h8I9j0"
    gh_token = "ghp_" + "Z" * 30
    bearer_tok = "Kq8Zr2Lm5Np7Xw3Yt6V4"
    private_ip = "10.42.88.19"
    secret_pw = "SuperSecretPass99!"

    _session(tmp_path / "claude" / "p1", "leaks", [
        _claude_line(
            "user",
            f"连接 {private_ip} 失败，password: {secret_pw}，用了 {openai_key}",
            str(cwd),
        ),
        _claude_line(
            "assistant",
            f"请轮换 {gh_token} 以及 Authorization: Bearer {bearer_tok}。",
            str(cwd),
        ),
    ])

    def codex_line(kind: str, payload: dict[str, object]) -> str:
        return json.dumps(
            {"type": kind, "timestamp": "2026-11-04T02:00:00Z", "payload": payload},
            ensure_ascii=False,
        ) + "\n"

    _session(tmp_path / "codex", "leaks", [
        codex_line("session_meta", {"id": "c-leak", "cwd": str(cwd), "thread_source": "user"}),
        codex_line("response_item", {
            "type": "message",
            "role": "user",
            "content": [{
                "type": "input_text",
                "text": f"测试 {private_ip} 携带 Bearer {bearer_tok} 和 {openai_key}",
            }],
        }),
        codex_line("response_item", {
            "type": "message",
            "role": "assistant",
            "content": [{
                "type": "output_text",
                "text": f"已撤销 {gh_token}，password: {secret_pw}",
            }],
        }),
    ])

    result = scan(config)
    assert len(result.parts) == 2
    batch = config.inbox / str(result.batch_id)
    manifest = json.loads((batch / "manifest.json").read_text(encoding="utf-8"))
    secrets = [openai_key, gh_token, bearer_tok, private_ip, secret_pw]

    for entry in manifest["parts"]:
        assert entry["cwd"] == str(cwd)
        assert Path(entry["file"]).exists()
        digest = (batch / entry["digest"]).read_text(encoding="utf-8")
        for secret in secrets:
            assert secret not in digest
        assert "‹已遮›" in digest

    for part in result.parts:
        for secret in secrets:
            assert secret not in part.text
