"""Canonical recursive vault Markdown reader, link extractor and git-log history helper.

Consolidates vault scanning (`rglob("*.md")` across all `VAULT_ENTRY_DIRS`), entry lookup by ID
or relative path, Obsidian `[[wikilink]]` / frontmatter link extraction for `vault.db`
`entry_links`, and entry evolution history via `git log` (replacing legacy SurrealDB DiffStore).
"""

from __future__ import annotations

import re
import subprocess
from pathlib import Path
from typing import TYPE_CHECKING, Any

import frontmatter

if TYPE_CHECKING:
    from collections.abc import Iterator, Mapping

VAULT_ENTRY_DIRS: tuple[str, ...] = (
    "01-Principles",
    "02-Patterns",
    "03-Debug",
    "04-Architecture",
    "05-Research",
    "06-Team",
    "07-Projects",
    "08-Problems",
    "09-Interview",
    "10-Experience",
    "11-Experiments",
)

# Matches the date-based prefix shared by IDs and human-friendly filenames, e.g.
# "iq-20260406-hfq-07" from "iq-20260406-hfq-07-workflow-engine-details".
_PREFIX_RE = re.compile(r"^[a-z]+-\d{8}-[a-z]+-\d+")
_WIKI_LINK_RE = re.compile(r"\[\[([^\[\]\n]+)\]\]")
_FENCE_RE = re.compile(r"^\s*(```|~~~)")
_COMMIT_MARKER = "---KG-GIT-COMMIT---"


def _clean_link_target(raw: str) -> str:
    """Normalize `[[target|alias]]` / `[[target#heading]]` / bare ID to canonical target stem."""
    text = raw.strip()
    if text.startswith("[[") and text.endswith("]]"):
        text = text[2:-2].strip()
    if "|" in text:
        text = text.split("|", 1)[0].strip()
    if "#" in text:
        text = text.split("#", 1)[0].strip()
    if text.endswith(".md"):
        text = text[:-3]
    if "/" in text:
        text = text.rsplit("/", 1)[-1].strip()
    return text


def extract_wikilinks(content: str) -> list[str]:
    """Extract deduplicated Obsidian `[[wikilink]]` targets from markdown outside code fences."""
    targets: list[str] = []
    seen: set[str] = set()
    in_fence = False
    for line in content.splitlines():
        if _FENCE_RE.match(line):
            in_fence = not in_fence
            continue
        if in_fence:
            continue
        for m in _WIKI_LINK_RE.finditer(line):
            target = _clean_link_target(m.group(1))
            if target and target not in seen:
                seen.add(target)
                targets.append(target)
    return targets


def _iter_str_values(raw: Any) -> Iterator[str]:
    if raw is None:
        return
    if isinstance(raw, str):
        if raw.strip():
            yield raw.strip()
    elif isinstance(raw, (list, tuple, set)):
        for item in raw:
            if isinstance(item, str) and item.strip():
                yield item.strip()


def extract_entry_links(
    entry_id: str,
    metadata: Mapping[str, Any],
    content: str,
) -> list[tuple[str, str, str]]:
    """Extract deduplicated `(src, dst, kind)` tuples for `vault.db` `entry_links`.

    Kinds:
    - `related`: from frontmatter `related` (or legacy `related_topics`)
    - `supersedes`: from frontmatter `supersedes`
    - `prerequisite`: from frontmatter `prerequisites`
    - `wikilink`: from markdown body `[[...]]` links
    """
    src = entry_id.strip()
    if not src:
        return []
    links: list[tuple[str, str, str]] = []
    seen: set[tuple[str, str, str]] = set()

    def _add(dst_raw: str, kind: str) -> None:
        dst = _clean_link_target(dst_raw)
        if not dst or dst == src:
            return
        key = (src, dst, kind)
        if key not in seen:
            seen.add(key)
            links.append(key)

    for raw in _iter_str_values(metadata.get("related")):
        _add(raw, "related")
    for raw in _iter_str_values(metadata.get("supersedes")):
        _add(raw, "supersedes")
    for raw in _iter_str_values(metadata.get("prerequisites")):
        _add(raw, "prerequisite")
    for target in extract_wikilinks(content):
        _add(target, "wikilink")

    return links


def iter_entry_files(vault: Path) -> Iterator[Path]:
    """Yield every markdown entry file recursively under `VAULT_ENTRY_DIRS`."""
    for name in VAULT_ENTRY_DIRS:
        folder = vault / name
        if not folder.is_dir():
            continue
        yield from sorted(folder.rglob("*.md"))


def load_entries(vault: Path) -> list[dict[str, Any]]:
    """Load all markdown entries recursively under `VAULT_ENTRY_DIRS`."""
    entries: list[dict[str, Any]] = []
    for md in iter_entry_files(vault):
        try:
            post = frontmatter.load(str(md))
            entries.append({
                "path": md,
                "relative_path": md.relative_to(vault).as_posix(),
                "metadata": dict(post.metadata),
                "content": post.content,
            })
        except Exception:  # noqa: BLE001, S112 - skip malformed files safely
            continue
    return entries


def find_entry_file(vault: Path, ref: str) -> Path | None:
    """Recursively locate an entry file by vault-relative `.md` path or frontmatter `id`.

    Strategy (fast -> slow):
    1. Vault-relative `.md` path inside `VAULT_ENTRY_DIRS`.
    2. Direct filename `<dir>/<ref>.md` or recursive stem/substring match whose frontmatter
       `id` equals `ref` (or stem == `ref` when no `id` is set).
    3. Structured ID prefix match (e.g. `iq-20260406-hfq-07`) for human-friendly filenames.
    4. Full recursive frontmatter scan.
    """
    ref = ref.strip()
    if not ref or ref.startswith("."):
        return None
    root = vault.resolve()

    if ref.endswith(".md") and "/" in ref:
        candidate = (vault / ref).resolve()
        top = candidate.relative_to(root).parts[0] if root in candidate.parents else ""
        return candidate if top in VAULT_ENTRY_DIRS and candidate.is_file() else None

    if "/" in ref:
        return None

    for name in VAULT_ENTRY_DIRS:
        direct = vault / name / f"{ref}.md"
        if direct.is_file():
            return direct

    all_files = list(iter_entry_files(vault))

    # Pass 1: exact or substring stem match
    for md in all_files:
        if md.stem == ref or ref in md.stem:
            try:
                meta_id = str(frontmatter.load(str(md)).metadata.get("id") or "").strip()
            except Exception:  # noqa: BLE001
                continue
            if meta_id == ref or (not meta_id and md.stem == ref):
                return md

    # Pass 2: structured prefix match (covers Chinese-named files sharing an ID prefix)
    m = _PREFIX_RE.match(ref)
    if m:
        prefix = m.group(0)
        for md in all_files:
            if md.stem.startswith(prefix):
                try:
                    meta_id = str(frontmatter.load(str(md)).metadata.get("id") or "").strip()
                except Exception:  # noqa: BLE001
                    continue
                if meta_id == ref:
                    return md

    # Pass 3: full recursive frontmatter scan
    for md in all_files:
        try:
            meta_id = str(frontmatter.load(str(md)).metadata.get("id") or "").strip()
        except Exception:  # noqa: BLE001
            continue
        if meta_id == ref:
            return md

    return None


def find_entry(vault: Path, entry_id: str) -> dict[str, Any] | None:
    """Locate and load a single entry by frontmatter `id` (or relative `.md` path)."""
    md = find_entry_file(vault, entry_id)
    if md is None:
        return None
    post = frontmatter.load(str(md))
    return {
        "metadata": dict(post.metadata),
        "content": post.content,
        "file_path": str(md),
        "relative_path": md.relative_to(vault).as_posix(),
    }


# ── Git-backed entry diff history (replaces legacy SurrealDB DiffStore) ─────────────────────────


def _diff_stats(diff_text: str) -> dict[str, int]:
    additions = 0
    deletions = 0
    for line in diff_text.splitlines():
        if line.startswith("+++") or line.startswith("---"):
            continue
        if line.startswith("+"):
            additions += 1
        elif line.startswith("-"):
            deletions += 1
    return {"additions": additions, "deletions": deletions}


def git_entry_history(
    vault: Path,
    entry_id: str,
    *,
    limit: int = 10,
) -> list[dict[str, Any]]:
    """Return content evolution diff records for `entry_id` from `git log -p --follow`."""
    md = find_entry_file(vault, entry_id)
    if md is None:
        return []
    try:
        rel = md.resolve().relative_to(vault.resolve()).as_posix()
    except ValueError:
        return []

    fmt = f"{_COMMIT_MARKER}%H%x1f%aI%x1f%s"
    cmd = [
        "git",
        "-C",
        str(vault),
        "log",
        f"-n{max(int(limit), 1)}",
        "--follow",
        "--name-status",
        "-p",
        f"--format={fmt}",
        "--",
        rel,
    ]
    try:
        proc = subprocess.run(cmd, capture_output=True, text=True, timeout=15, check=False)
    except (OSError, subprocess.TimeoutExpired):
        return []
    if proc.returncode != 0 or not proc.stdout.strip():
        return []

    records: list[dict[str, Any]] = []
    chunks = proc.stdout.split(_COMMIT_MARKER)
    for chunk in chunks:
        if not chunk.strip():
            continue
        lines = chunk.splitlines()
        header = lines[0].split("\x1f", 2)
        if len(header) < 3:
            continue
        commit_sha, timestamp, subject = header
        rest = lines[1:]

        status_code = "M"
        diff_start = 0
        for i, line in enumerate(rest):
            if line.startswith("diff --git "):
                diff_start = i
                break
            stripped = line.strip()
            if stripped and stripped[0] in ("A", "M", "D", "R") and "\t" in stripped:
                status_code = stripped[0]
        else:
            diff_start = len(rest)

        diff_text = "\n".join(rest[diff_start:]).strip()
        change_type = {"A": "created", "D": "deleted"}.get(status_code, "modified")
        records.append({
            "entry_id": entry_id,
            "change_type": change_type,
            "timestamp": timestamp,
            "commit": commit_sha[:12],
            "message": subject,
            "diff_text": diff_text,
            "stats": _diff_stats(diff_text),
        })
    return records


def git_entry_stats(vault: Path, entry_id: str) -> dict[str, Any]:
    """Return aggregated evolution stats for `entry_id` from `git log`."""
    history = git_entry_history(vault, entry_id, limit=200)
    if not history:
        return {
            "total_changes": 0,
            "last_modified": None,
            "total_additions": 0,
            "total_deletions": 0,
        }
    return {
        "total_changes": len(history),
        "last_modified": history[0]["timestamp"],
        "total_additions": sum(r["stats"]["additions"] for r in history),
        "total_deletions": sum(r["stats"]["deletions"] for r in history),
    }
