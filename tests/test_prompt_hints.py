"""Standalone prompt hint hook: title filtering, session markers and silent failures."""

from __future__ import annotations

import hashlib
import importlib.util
import io
import json
import os
import subprocess
import sys
from email.message import Message
from pathlib import Path
from typing import TYPE_CHECKING
from unittest.mock import Mock
from urllib.error import HTTPError, URLError
from urllib.parse import parse_qs, urlsplit

import pytest

if TYPE_CHECKING:
    from types import ModuleType

HOOK_PATH = Path(__file__).resolve().parents[1] / "integrations/hooks/kg-prompt-hints.py"


@pytest.fixture
def hook(monkeypatch: pytest.MonkeyPatch, tmp_path: Path) -> ModuleType:
    spec = importlib.util.spec_from_file_location("kg_prompt_hints", HOOK_PATH)
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    monkeypatch.setenv("KG_PROMPT_HINTS_CACHE_DIR", str(tmp_path / "markers"))
    monkeypatch.delenv("KG_API_URL", raising=False)
    return module


def _stdin(monkeypatch: pytest.MonkeyPatch, payload: object) -> None:
    monkeypatch.setattr(sys, "stdin", io.StringIO(json.dumps(payload, ensure_ascii=False)))


def _http(monkeypatch: pytest.MonkeyPatch, hook: ModuleType, payload: object) -> Mock:
    mock = Mock(side_effect=lambda *args, **kwargs: io.BytesIO(json.dumps(payload).encode()))
    monkeypatch.setattr(hook, "urlopen", mock)
    return mock


def test_filters_by_title_tokens_and_emits_hook_json(
    hook: ModuleType, monkeypatch: pytest.MonkeyPatch, tmp_path: Path,
    capsys: pytest.CaptureFixture[str],
) -> None:
    prompt = "排查缓存故障，检查 REDIS &连接?"
    _stdin(monkeypatch, {"prompt": prompt, "session_id": "session-a"})
    request = _http(monkeypatch, hook, {"results": [
        {"id": "ke-cache", "title": "缓存故障排查", "score": 0.1},
        {"id": "ke-unrelated", "title": "图像处理", "heading": "缓存", "score": 99},
        {"id": "ke-redis", "title": "Redis\n连接池"},
        {"id": "ke-noise", "title": "的 与 & ?"},
    ]})

    assert hook.main() == 0

    captured = capsys.readouterr()
    assert captured.err == ""
    output = json.loads(captured.out)
    assert set(output) == {"hookSpecificOutput"}
    specific = output["hookSpecificOutput"]
    assert specific["hookEventName"] == "UserPromptSubmit"
    assert "ke-cache" in specific["additionalContext"]
    assert "Redis 连接池" in specific["additionalContext"]
    assert "ke-unrelated" not in specific["additionalContext"]
    assert "ke-noise" not in specific["additionalContext"]
    url = urlsplit(request.call_args.args[0])
    assert (url.scheme, url.netloc, url.path) == ("http", "127.0.0.1:8765", "/api/typeahead")
    assert parse_qs(url.query) == {"limit": ["5"], "q": [prompt]}
    assert request.call_args.kwargs == {"timeout": 2}
    assert len(list((tmp_path / "markers").iterdir())) == 1


def test_api_url_override_and_five_result_limit(
    hook: ModuleType, monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str],
) -> None:
    monkeypatch.setenv("KG_API_URL", "http://127.0.0.1:9876/")
    _stdin(monkeypatch, {"prompt": "Redis", "session_id": "session-a"})
    request = _http(monkeypatch, hook, {"results": [
        {"id": f"ke-{index}", "title": "Redis reference"} for index in range(6)
    ]})

    assert hook.main() == 0

    captured = capsys.readouterr()
    context = json.loads(captured.out)["hookSpecificOutput"]["additionalContext"]
    assert context.count("(id:") == 5
    assert "ke-5" not in context
    assert request.call_args.args[0].startswith("http://127.0.0.1:9876/api/typeahead?")
    assert captured.err == ""


def test_single_character_tokens_and_punctuation_do_not_match(
    hook: ModuleType, monkeypatch: pytest.MonkeyPatch, tmp_path: Path,
    capsys: pytest.CaptureFixture[str],
) -> None:
    _stdin(monkeypatch, {"prompt": "的 与 a & ?", "session_id": "session-a"})
    _http(monkeypatch, hook, {"results": [{"id": "ke-noise", "title": "的 与 a & ?"}]})

    assert hook.main() == 0

    captured = capsys.readouterr()
    assert captured.out == captured.err == ""
    assert not (tmp_path / "markers").exists()


def test_hashed_marker_suppresses_repeat_but_not_another_session(
    hook: ModuleType, monkeypatch: pytest.MonkeyPatch, tmp_path: Path,
    capsys: pytest.CaptureFixture[str],
) -> None:
    session_id = "../../session/unsafe"
    request = _http(monkeypatch, hook, {"results": [{"id": "ke-cache", "title": "缓存故障"}]})
    _stdin(monkeypatch, {"prompt": "缓存故障", "session_id": session_id})
    assert hook.main() == 0
    assert json.loads(capsys.readouterr().out)

    marker = tmp_path / "markers" / (hashlib.sha256(session_id.encode()).hexdigest() + ".seen")
    assert list((tmp_path / "markers").iterdir()) == [marker]
    assert marker.read_bytes() == b""
    assert marker.stat().st_mode & 0o777 == 0o600
    _stdin(monkeypatch, {"prompt": "缓存故障", "session_id": session_id})
    assert hook.main() == 0
    captured = capsys.readouterr()
    assert captured.out == captured.err == ""
    assert request.call_count == 1

    _stdin(monkeypatch, {"prompt": "缓存故障", "session_id": "session-b"})
    assert hook.main() == 0
    assert json.loads(capsys.readouterr().out)
    assert request.call_count == 2


def test_default_cache_directory_uses_home(
    hook: ModuleType, monkeypatch: pytest.MonkeyPatch, tmp_path: Path,
    capsys: pytest.CaptureFixture[str],
) -> None:
    monkeypatch.delenv("KG_PROMPT_HINTS_CACHE_DIR")
    monkeypatch.setenv("HOME", str(tmp_path))
    _stdin(monkeypatch, {"prompt": "Redis", "session_id": "session-a"})
    _http(monkeypatch, hook, {"results": [{"id": "ke-cache", "title": "Redis"}]})

    assert hook.main() == 0

    assert json.loads(capsys.readouterr().out)
    assert len(list((tmp_path / ".cache/kg-prompt-hints").iterdir())) == 1


@pytest.mark.parametrize("payload", [
    None, [], {}, {"prompt": "Redis"}, {"session_id": "session-a"},
    {"prompt": " ", "session_id": "session-a"},
    {"prompt": 123, "session_id": "session-a"},
    {"prompt": "Redis", "session_id": " "},
    {"prompt": "Redis", "session_id": ["session-a"]},
])
def test_invalid_input_is_silent_without_http_or_markers(
    hook: ModuleType, monkeypatch: pytest.MonkeyPatch, tmp_path: Path,
    capsys: pytest.CaptureFixture[str], payload: object,
) -> None:
    _stdin(monkeypatch, payload)
    request = _http(monkeypatch, hook, {"results": []})

    assert hook.main() == 0

    captured = capsys.readouterr()
    assert captured.out == captured.err == ""
    request.assert_not_called()
    assert not (tmp_path / "markers").exists()


@pytest.mark.parametrize("response", [
    None, [], {}, {"results": None}, {"results": {}}, {"results": []},
    {"results": [{"id": "ke-image", "title": "图像处理", "snippet": "Redis"}]},
    {"results": [None, {}, {"id": 7, "title": "Redis"}, {"id": "ke-cache", "title": 7}]},
    {"results": [{"id": "", "title": "Redis"}, {"id": "ke-cache", "title": " "}]},
    {"results": [{"id": "ke-cache", "title": "Redis"}], "error": {"code": "unavailable"}},
])
def test_empty_invalid_or_unrelated_results_do_not_consume_session(
    hook: ModuleType, monkeypatch: pytest.MonkeyPatch, tmp_path: Path,
    capsys: pytest.CaptureFixture[str], response: object,
) -> None:
    _stdin(monkeypatch, {"prompt": "Redis", "session_id": "session-a"})
    _http(monkeypatch, hook, response)

    assert hook.main() == 0

    captured = capsys.readouterr()
    assert captured.out == captured.err == ""
    assert not (tmp_path / "markers").exists()


@pytest.mark.parametrize("error", [
    URLError("unavailable"), TimeoutError("timeout"),
    HTTPError("http://127.0.0.1:8765", 503, "unavailable", Message(), None),
    ValueError("bad response"),
])
def test_http_errors_are_silent_and_allow_retry(
    hook: ModuleType, monkeypatch: pytest.MonkeyPatch, tmp_path: Path,
    capsys: pytest.CaptureFixture[str], error: Exception,
) -> None:
    _stdin(monkeypatch, {"prompt": "Redis", "session_id": "session-a"})
    monkeypatch.setattr(hook, "urlopen", Mock(side_effect=error))

    assert hook.main() == 0

    captured = capsys.readouterr()
    assert captured.out == captured.err == ""
    assert not (tmp_path / "markers").exists()
    _stdin(monkeypatch, {"prompt": "Redis", "session_id": "session-a"})
    _http(monkeypatch, hook, {"results": [{"id": "ke-cache", "title": "Redis"}]})
    assert hook.main() == 0
    assert json.loads(capsys.readouterr().out)


def test_malformed_http_json_is_silent(
    hook: ModuleType, monkeypatch: pytest.MonkeyPatch, tmp_path: Path,
    capsys: pytest.CaptureFixture[str],
) -> None:
    _stdin(monkeypatch, {"prompt": "Redis", "session_id": "session-a"})
    monkeypatch.setattr(hook, "urlopen", Mock(return_value=io.BytesIO(b"not json")))

    assert hook.main() == 0

    captured = capsys.readouterr()
    assert captured.out == captured.err == ""
    assert not (tmp_path / "markers").exists()


def test_unwritable_cache_is_silent(
    hook: ModuleType, monkeypatch: pytest.MonkeyPatch, tmp_path: Path,
    capsys: pytest.CaptureFixture[str],
) -> None:
    (tmp_path / "markers").write_text("blocked")
    _stdin(monkeypatch, {"prompt": "Redis", "session_id": "session-a"})
    _http(monkeypatch, hook, {"results": [{"id": "ke-cache", "title": "Redis"}]})

    assert hook.main() == 0

    captured = capsys.readouterr()
    assert captured.out == captured.err == ""
    assert (tmp_path / "markers").read_text() == "blocked"


def test_output_failure_removes_marker_for_retry(
    hook: ModuleType, monkeypatch: pytest.MonkeyPatch, tmp_path: Path,
    capsys: pytest.CaptureFixture[str],
) -> None:
    _stdin(monkeypatch, {"prompt": "Redis", "session_id": "session-a"})
    _http(monkeypatch, hook, {"results": [{"id": "ke-cache", "title": "Redis"}]})
    monkeypatch.setattr(hook, "print", Mock(side_effect=BrokenPipeError), raising=False)

    assert hook.main() == 0

    captured = capsys.readouterr()
    assert captured.out == captured.err == ""
    assert list((tmp_path / "markers").iterdir()) == []


def test_marker_creation_race_has_only_one_winner(
    hook: ModuleType, monkeypatch: pytest.MonkeyPatch, tmp_path: Path,
    capsys: pytest.CaptureFixture[str],
) -> None:
    _stdin(monkeypatch, {"prompt": "Redis", "session_id": "session-a"})
    _http(monkeypatch, hook, {"results": [{"id": "ke-cache", "title": "Redis"}]})
    real_open = os.open

    def competing_open(path: Path, flags: int, mode: int) -> int:
        descriptor = real_open(path, flags, mode)
        os.close(descriptor)
        return real_open(path, flags, mode)

    monkeypatch.setattr(hook.os, "open", competing_open)

    assert hook.main() == 0

    captured = capsys.readouterr()
    assert captured.out == captured.err == ""
    assert len(list((tmp_path / "markers").iterdir())) == 1


def test_existing_marker_symlink_is_not_followed(
    hook: ModuleType, monkeypatch: pytest.MonkeyPatch, tmp_path: Path,
    capsys: pytest.CaptureFixture[str],
) -> None:
    cache = tmp_path / "markers"
    cache.mkdir()
    target = tmp_path / "untouched"
    marker = cache / (hashlib.sha256(b"session-a").hexdigest() + ".seen")
    marker.symlink_to(target)
    _stdin(monkeypatch, {"prompt": "Redis", "session_id": "session-a"})
    _http(monkeypatch, hook, {"results": [{"id": "ke-cache", "title": "Redis"}]})

    assert hook.main() == 0

    captured = capsys.readouterr()
    assert captured.out == captured.err == ""
    assert marker.is_symlink()
    assert not target.exists()


def test_jieba_does_not_initialize_log_or_write_cache(
    hook: ModuleType, monkeypatch: pytest.MonkeyPatch, tmp_path: Path,
    capsys: pytest.CaptureFixture[str],
) -> None:
    import jieba  # type: ignore[import-untyped]

    monkeypatch.setattr(jieba.Tokenizer, "initialize", Mock(side_effect=AssertionError))
    monkeypatch.setattr(jieba.tempfile, "mkstemp", Mock(side_effect=AssertionError))
    debug = Mock(side_effect=AssertionError)
    monkeypatch.setattr(jieba.default_logger, "debug", debug)
    _stdin(monkeypatch, {"prompt": "缓存故障", "session_id": "session-a"})
    _http(monkeypatch, hook, {"results": [{"id": "ke-cache", "title": "缓存故障排查"}]})

    assert hook.main() == 0

    captured = capsys.readouterr()
    assert json.loads(captured.out)
    assert captured.err == ""
    debug.assert_not_called()
    assert list(tmp_path.iterdir()) == [tmp_path / "markers"]


def test_missing_jieba_is_silent(
    hook: ModuleType, monkeypatch: pytest.MonkeyPatch, tmp_path: Path,
    capsys: pytest.CaptureFixture[str],
) -> None:
    monkeypatch.setitem(sys.modules, "jieba", None)
    _stdin(monkeypatch, {"prompt": "Redis", "session_id": "session-a"})
    _http(monkeypatch, hook, {"results": [{"id": "ke-cache", "title": "Redis"}]})

    assert hook.main() == 0

    captured = capsys.readouterr()
    assert captured.out == captured.err == ""
    assert not (tmp_path / "markers").exists()


def test_script_entrypoint_exits_zero_on_malformed_stdin(tmp_path: Path) -> None:
    result = subprocess.run(
        [sys.executable, "-B", str(HOOK_PATH)], input="{invalid", text=True,
        capture_output=True, check=False,
        env={**os.environ, "KG_PROMPT_HINTS_CACHE_DIR": str(tmp_path / "markers")},
    )

    assert result.returncode == 0
    assert result.stdout == result.stderr == ""
    assert not (tmp_path / "markers").exists()
