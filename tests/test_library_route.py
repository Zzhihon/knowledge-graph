"""Timeline grouping must follow the note's content date, not the file's mtime.

Failure this guards: a project page distilled on 11-06 for work done in October is
shown under 11-06, leaving a fake gap in the timeline. Search and other consumers
still read the file mtime, so the old field is kept for them.
"""

from __future__ import annotations

import os
from types import SimpleNamespace
from typing import TYPE_CHECKING
from unittest.mock import patch

from fastapi.testclient import TestClient

from agents.api import app

if TYPE_CHECKING:
    from pathlib import Path


def _write_markdown(path: Path, content: str, mtime: float) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(content, encoding="utf-8")
    os.utime(path, (mtime, mtime))


def _cards(tmp_path: Path) -> list[dict]:
    client = TestClient(app, base_url="http://127.0.0.1:8765")
    config = SimpleNamespace(vault_path=tmp_path)
    with patch("agents.config.load_config", return_value=config):
        response = client.get("/api/library/entries", params={"board": "07-Projects"})
    assert response.status_code == 200
    return response.json()


def test_content_date_drives_order_and_is_exposed(tmp_path: Path) -> None:
    # Written on 11-06 but describing work from 10-26 (the auto-distilled case).
    _write_markdown(
        tmp_path / "07-Projects" / "proj-oct.md",
        "---\nid: proj-oct\ntitle: 十月工作\ntype: project\n"
        "source:\n  type: agent-session\n  date: '2026-10-26'\n"
        "created: '2026-11-06'\nupdated: '2026-11-06'\n---\n\n正文\n",
        1793900000.0,
    )
    # Written on 11-06 as well, no source date: falls back to `updated`.
    _write_markdown(
        tmp_path / "07-Projects" / "proj-nov.md",
        "---\nid: proj-nov\ntitle: 十一月工作\ntype: project\n"
        "created: '2026-11-06'\nupdated: '2026-11-06'\n---\n\n正文\n",
        1793900001.0,
    )
    cards = _cards(tmp_path)
    assert [c["id"] for c in cards] == ["proj-nov", "proj-oct"]
    oct_card = cards[1]
    assert oct_card["date"] == "2026-10-26"
    assert oct_card["dateSource"] == "source.date"
    assert oct_card["mtime"] == 1793900000.0  # unchanged for other consumers


def test_falls_back_to_updated_then_created_then_mtime(tmp_path: Path) -> None:
    _write_markdown(
        tmp_path / "07-Projects" / "a.md",
        "---\nid: a\ntitle: 有 updated\ncreated: '2026-03-01'\n"
        "updated: '2026-07-14'\n---\n\n正文\n",
        1793900000.0,
    )
    _write_markdown(
        tmp_path / "07-Projects" / "b.md",
        "---\nid: b\ntitle: 只有 created\ncreated: '2026-04-10'\n---\n\n正文\n",
        1793900001.0,
    )
    _write_markdown(
        tmp_path / "07-Projects" / "c.md",
        "---\nid: c\ntitle: 没有日期\n---\n\n正文\n",
        1793900002.0,
    )
    cards = {c["id"]: c for c in _cards(tmp_path)}
    assert cards["a"]["date"] == "2026-07-14" and cards["a"]["dateSource"] == "updated"
    assert cards["b"]["date"] == "2026-04-10" and cards["b"]["dateSource"] == "created"
    assert cards["c"]["date"] == "2026-11-06" and cards["c"]["dateSource"] == "mtime"
    assert cards["c"]["updated"] == ""  # empty frontmatter must not be faked
    # Newest content date first: c's mtime fallback (11-06) beats a (07-14) and b (04-10).
    assert [c["id"] for c in _cards(tmp_path)] == ["c", "a", "b"]


def test_invalid_dates_are_ignored_not_crashing(tmp_path: Path) -> None:
    _write_markdown(
        tmp_path / "07-Projects" / "bad.md",
        "---\nid: bad\ntitle: 坏日期\nsource:\n  date: '不是日期'\n"
        "created: '2026-13-45'\nupdated: '2026-05-04'\n---\n\n正文\n",
        1793900000.0,
    )
    card = _cards(tmp_path)[0]
    assert card["date"] == "2026-05-04" and card["dateSource"] == "updated"
