#!/usr/bin/env python3
"""Offer title-only KG hints once per Claude Code session, failing silently."""

from __future__ import annotations

import hashlib
import json
import os
import sys
from pathlib import Path
from urllib.parse import urlencode
from urllib.request import urlopen


def _matching_entries(prompt: str, results: list[object]) -> list[tuple[str, str]]:
    """Match titles using an in-memory tokenizer without jieba's cache or logs."""
    import jieba  # type: ignore[import-untyped]

    tokenizer = jieba.Tokenizer()
    with tokenizer.get_dict_file() as dictionary:
        tokenizer.FREQ, tokenizer.total = tokenizer.gen_pfdict(dictionary)
    tokenizer.initialized = True

    def tokens(text: str) -> set[str]:
        return {
            word.casefold()
            for word in tokenizer.cut(text, HMM=False)
            if len(word) >= 2 and any(char.isalnum() for char in word)
        }

    prompt_tokens = tokens(prompt)
    matches = []
    for result in results[:5]:
        if not isinstance(result, dict):
            continue
        entry_id, title = result.get("id"), result.get("title")
        if not isinstance(entry_id, str) or not entry_id.strip():
            continue
        if not isinstance(title, str) or not title.strip():
            continue
        if prompt_tokens & tokens(title):
            matches.append((entry_id, " ".join(title.split())))
    return matches


def main() -> int:
    try:
        payload = json.load(sys.stdin)
        if not isinstance(payload, dict):
            return 0
        prompt, session_id = payload.get("prompt"), payload.get("session_id")
        if not isinstance(prompt, str) or not prompt.strip():
            return 0
        if not isinstance(session_id, str) or not session_id.strip():
            return 0

        cache_dir = Path(
            os.environ.get("KG_PROMPT_HINTS_CACHE_DIR", "~/.cache/kg-prompt-hints")
        ).expanduser()
        marker = cache_dir / (hashlib.sha256(session_id.encode("utf-8")).hexdigest() + ".seen")
        if marker.exists():
            return 0

        base_url = os.environ.get("KG_API_URL", "http://127.0.0.1:8765").rstrip("/")
        query = urlencode({"limit": 5, "q": prompt})
        with urlopen(f"{base_url}/api/typeahead?{query}", timeout=2) as response:
            data = json.load(response)
        if not isinstance(data, dict) or data.get("error"):
            return 0
        results = data.get("results")
        if not isinstance(results, list) or not results:
            return 0
        matches = _matching_entries(prompt, results)
        if not matches:
            return 0

        context = "Related knowledge graph entries (retrieve them if useful):\n" + "\n".join(
            f"- {title} (id: {entry_id})" for entry_id, title in matches
        )
        output = json.dumps({"hookSpecificOutput": {
            "hookEventName": "UserPromptSubmit", "additionalContext": context,
        }}, ensure_ascii=False)

        cache_dir.mkdir(mode=0o700, parents=True, exist_ok=True)
        descriptor = os.open(marker, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
        os.close(descriptor)
        try:
            print(output)
        except Exception:
            marker.unlink(missing_ok=True)
            raise
    except Exception:
        pass
    return 0


if __name__ == "__main__":
    sys.exit(main())
