"""One-way, strictly read-only importers from native Claude Code and Codex memory files.

Safety guarantees:
- NEVER modifies, creates, or deletes any file in Claude or Codex directories.
- Resolves Claude encoded project directory names safely against configured boundary roots
  (preserving hyphenated directory names like `knowledge-graph`).
- Default mode is `dry_run=True` (zero DB writes, does not even create `memory.db`).
- Applied imports ALWAYS enter as `source_kind='imported'`, `status='candidate'`, `tier='L1'`.
"""

from __future__ import annotations

import re
from pathlib import Path
from typing import TYPE_CHECKING

import frontmatter

from kg.memory.boundaries import BoundariesConfig, BoundaryMatch, default_scope, resolve_cwd
from kg.memory.model import (
    MAX_CONTENT_CHARS,
    BoundaryViolationError,
    ImportCandidate,
    ImportReport,
    MemoryKind,
    OriginRecord,
    SensitiveContentError,
    TombstoneBlockedError,
)
from kg.memory.service import (
    MemoryService,
    check_sensitive_content,
    compute_content_sha,
    find_blocking_tombstone,
)
from kg.memory.store import connect_ro

if TYPE_CHECKING:
    import sqlite3

_CLAUDE_TYPE_MAP: dict[str, MemoryKind] = {
    "feedback": "rule",
    "user": "preference",
    "project": "fact",
    "reference": "fact",
}
_BULLET_RE = re.compile(r"^\s*(?:[-*+]|\d+\.)\s+(.*)$")
_HEADING_RE = re.compile(r"^\s*#{1,6}\s+(.*)$")
_CODEX_FILES = ("MEMORY.md", "memory_summary.md")
_CODEX_ROLLOUT_RE = re.compile(r"(?:^|[\s`(/])rollout_summaries/[^\s`)]+\.md\b", re.IGNORECASE)
_CODEX_CWD_RE = re.compile(r"\bcwd=([^,\s)\]]+)")
_CODEX_SKIP_HEADINGS = ("keyword", "keywords", "tag", "tags", "rollout", "index", "关键词", "索引")
_SENTENCE_PUNCT_RE = re.compile(r"[。！？；.!?]|->|→")


def _is_codex_noise_bullet(heading: str, text: str) -> bool:
    """Filter ephemeral Codex rollout index pointers and bare keyword-list fragments."""
    cleaned = text.strip()
    if not cleaned:
        return True
    if _CODEX_ROLLOUT_RE.search(cleaned):
        return True
    lower_heading = heading.strip().lower()
    if any(token in lower_heading for token in _CODEX_SKIP_HEADINGS):
        return True
    # Bare comma-separated keyword lists (e.g. "foo, bar, baz, qux, quux") without sentence form.
    if not _SENTENCE_PUNCT_RE.search(cleaned):
        parts = [p.strip() for p in re.split(r"[,，、]", cleaned) if p.strip()]
        if len(parts) >= 4 and sum(len(p) for p in parts) / len(parts) <= 28:
            return True
    return False


def _codex_bullet_crosses_boundary(text: str, boundaries: BoundariesConfig) -> bool:
    """Return True if a Codex bullet references an embedded `cwd=` outside `personal`."""
    for match in _CODEX_CWD_RE.finditer(text):
        raw_cwd = match.group(1).strip("`\"'")
        if not raw_cwd:
            continue
        resolved = resolve_cwd(raw_cwd, boundaries)
        if resolved is None or resolved.boundary != "personal":
            return True
    return False


def _truncate_content(text: str, max_chars: int = MAX_CONTENT_CHARS) -> str:
    cleaned = "\n".join(line.rstrip() for line in text.strip().splitlines()).strip()
    cleaned = re.sub(r"\n{3,}", "\n\n", cleaned)
    if len(cleaned) <= max_chars:
        return cleaned
    compact = " ".join(cleaned.split())
    if len(compact) <= max_chars:
        return compact
    cut = compact[: max_chars - 3].rstrip()
    if " " in cut and len(cut) > 40:
        word_cut = cut.rsplit(" ", 1)[0].rstrip()
        if len(word_cut) >= max_chars // 2:
            cut = word_cut
    return cut + "..."


def _encode_path(path: Path, *, relaxed: bool = False) -> str:
    raw = str(path)
    if relaxed:
        return re.sub(r"[/._]", "-", raw)
    return raw.replace("/", "-")


def _encode_segment(name: str, *, relaxed: bool = False) -> str:
    if relaxed:
        return re.sub(r"[/._]", "-", name)
    return name.replace("/", "-")


def _path_variants(resolved: Path, raw: Path | None = None) -> list[Path]:
    variants: list[Path] = [resolved]
    if raw is not None and raw not in variants:
        variants.append(raw)
    as_str = str(resolved)
    for prefix in ("/private/var/", "/private/tmp"):
        if as_str.startswith(prefix):
            alias = Path(as_str[len("/private") :])
            if alias not in variants:
                variants.append(alias)
    return variants


def _walk_encoded_remainder(base_dir: Path, remainder: str, *, relaxed: bool) -> Path:
    """Resolve an encoded suffix under `base_dir` while preserving hyphenated folder names."""
    current = base_dir
    rem = remainder
    depth = 0
    while rem and current.is_dir() and depth < 16:
        depth += 1
        try:
            children = [entry for entry in current.iterdir() if entry.is_dir()]
        except OSError:
            break
        encoded_children = [
            (_encode_segment(child.name, relaxed=relaxed), child)
            for child in children
        ]
        # Longest encoded child name wins so `app-v2` is tried before `app`.
        encoded_children.sort(key=lambda item: len(item[0]), reverse=True)

        matched_child: Path | None = None
        next_rem = rem
        for enc_name, child in encoded_children:
            if not enc_name:
                continue
            if rem == enc_name:
                matched_child = child
                next_rem = ""
                break
            if rem.startswith(enc_name + "-"):
                matched_child = child
                next_rem = rem[len(enc_name) + 1 :]
                break

        if matched_child is None:
            break
        current = matched_child
        rem = next_rem

    if rem:
        return current / rem
    return current


def resolve_claude_project_dir(
    encoded_name: str,
    boundaries: BoundariesConfig,
) -> BoundaryMatch | None:
    """Safely map a Claude encoded project directory name to a `BoundaryMatch` (or `None`).

    Matches against configured boundary and deny roots rather than blindly replacing `-` with `/`.
    """
    if not encoded_name or not boundaries.boundaries:
        return None

    def _find_best(relaxed: bool) -> Path | None:
        # Track (prefix_length, is_exact_match, is_deny, recovered_path)
        candidates: list[tuple[int, int, int, Path]] = []

        # Collect deny root matches first so a more specific deny inside an allow root wins.
        deny_pairs: list[tuple[Path, Path | None]] = []
        for idx, denied in enumerate(boundaries.deny):
            raw_denied = boundaries.deny_raw[idx] if idx < len(boundaries.deny_raw) else None
            deny_pairs.append((denied, raw_denied))

        for denied, raw_denied in deny_pairs:
            for variant in _path_variants(denied, raw_denied):
                enc = _encode_path(variant, relaxed=relaxed)
                if encoded_name == enc:
                    candidates.append((len(enc), 1, 1, denied))
                elif encoded_name.startswith(enc + "-"):
                    rem = encoded_name[len(enc) + 1 :]
                    recovered = _walk_encoded_remainder(denied, rem, relaxed=relaxed)
                    candidates.append((len(enc), 0, 1, recovered))

        for policy in boundaries.boundaries.values():
            for root in policy.roots:
                for variant in _path_variants(root.path, root.raw_path):
                    enc = _encode_path(variant, relaxed=relaxed)
                    if encoded_name == enc:
                        candidates.append((len(enc), 1, 0, root.path))
                    elif not root.exact and encoded_name.startswith(enc + "-"):
                        rem = encoded_name[len(enc) + 1 :]
                        recovered = _walk_encoded_remainder(root.path, rem, relaxed=relaxed)
                        candidates.append((len(enc), 0, 0, recovered))

        if not candidates:
            return None

        # Longest matched prefix wins; ties favor exact match, then deny over allow (fail-closed).
        candidates.sort(key=lambda item: (item[0], item[1], item[2]), reverse=True)
        return candidates[0][3]

    recovered = _find_best(relaxed=False)
    if recovered is None:
        recovered = _find_best(relaxed=True)
    if recovered is None:
        return None
    return resolve_cwd(recovered, boundaries)


def _parse_claude_memory_file(md_file: Path) -> tuple[MemoryKind, str, str, str | None] | None:
    try:
        raw_text = md_file.read_text(encoding="utf-8")
    except OSError:
        return None
    if not raw_text.strip():
        return None

    meta: dict[str, object] = {}
    body = raw_text
    try:
        post = frontmatter.loads(raw_text)
        meta = dict(post.metadata or {})
        body = str(post.content or "")
    except Exception:  # noqa: BLE001 - malformed frontmatter still falls back to raw body
        meta = {}
        body = raw_text

    raw_type = str(meta.get("type", "")).strip().lower()
    kind: MemoryKind = _CLAUDE_TYPE_MAP.get(raw_type, "fact")

    title = str(meta.get("name") or md_file.stem).strip()
    description = str(meta.get("description") or "").strip()
    text = body.strip() or description
    if not text:
        return None

    content = _truncate_content(text)
    raw_key = meta.get("canonical_key")
    canonical_key = (
        str(raw_key).strip().lower()
        if isinstance(raw_key, str) and raw_key.strip()
        else None
    )
    return kind, content, title, canonical_key


def scan_claude_memories(
    claude_projects_dir: Path,
    boundaries: BoundariesConfig,
) -> list[ImportCandidate]:
    """Read-only scan of `<claude_projects_dir>/*/memory/*.md` (skipping `MEMORY.md` & dotfiles)."""
    root = Path(claude_projects_dir)
    if not root.is_dir():
        return []

    candidates: list[ImportCandidate] = []
    idx = 0
    for project_dir in sorted(root.iterdir()):
        if not project_dir.is_dir() or project_dir.name.startswith("."):
            continue
        mem_dir = project_dir / "memory"
        if not mem_dir.is_dir():
            continue

        match = resolve_claude_project_dir(project_dir.name, boundaries)
        for md_file in sorted(mem_dir.iterdir()):
            if not md_file.is_file():
                continue
            if md_file.name.startswith("."):
                continue
            if md_file.suffix.lower() != ".md":
                continue
            if md_file.name.lower() == "memory.md":
                continue

            parsed = _parse_claude_memory_file(md_file)
            if parsed is None:
                continue
            kind, content, title, canonical_key = parsed
            locator = f"{project_dir.name}/memory/{md_file.name}"

            if match is None or not match.allow_write:
                candidates.append(
                    ImportCandidate(
                        index=idx,
                        source="claude_memory",
                        locator=locator,
                        kind=kind,
                        content=content,
                        boundary=None,
                        scope=None,
                        project=None,
                        canonical_key=canonical_key,
                        title=title,
                        skip_reason="denied",
                    )
                )
            else:
                candidates.append(
                    ImportCandidate(
                        index=idx,
                        source="claude_memory",
                        locator=locator,
                        kind=kind,
                        content=content,
                        boundary=match.boundary,
                        scope=default_scope(match),
                        project=match.project,
                        canonical_key=canonical_key,
                        title=title,
                        skip_reason=None,
                    )
                )
            idx += 1

    return candidates


def _infer_codex_kind(heading: str) -> MemoryKind:
    lower = heading.lower()
    if any(word in lower for word in ("preference", "偏好", "style", "风格")):
        return "preference"
    if any(word in lower for word in ("rule", "feedback", "规则", "规范", "约束")):
        return "rule"
    return "fact"


def _extract_markdown_bullets(text: str) -> list[tuple[int, str, str]]:
    """Extract `(line_number, heading, bullet_text)` tuples from Markdown content."""
    bullets: list[tuple[int, str, str]] = []
    heading = ""
    current_line = 0
    current_heading = ""
    current_parts: list[str] = []

    def _flush() -> None:
        nonlocal current_line, current_heading, current_parts
        if current_parts:
            joined = " ".join(part.strip() for part in current_parts if part.strip()).strip()
            if joined:
                bullets.append((current_line, current_heading, joined))
        current_line = 0
        current_heading = ""
        current_parts = []

    for lineno, raw_line in enumerate(text.splitlines(), start=1):
        heading_match = _HEADING_RE.match(raw_line)
        if heading_match:
            _flush()
            heading = heading_match.group(1).strip()
            continue

        bullet_match = _BULLET_RE.match(raw_line)
        if bullet_match:
            _flush()
            body = bullet_match.group(1).strip()
            if body:
                current_line = lineno
                current_heading = heading
                current_parts = [body]
            continue

        # Continuation line for an active bullet (indented non-empty text).
        if current_parts and raw_line.strip() and (raw_line.startswith(("  ", "\t"))):
            current_parts.append(raw_line.strip())
            continue

        if not raw_line.strip():
            _flush()

    _flush()
    return bullets


def scan_codex_memories(
    codex_memories_dir: Path,
    boundaries: BoundariesConfig,
) -> list[ImportCandidate]:
    """Read-only scan of `MEMORY.md` and `memory_summary.md` under `codex_memories_dir`."""
    root = Path(codex_memories_dir)
    if not root.is_dir():
        return []

    personal_policy = boundaries.boundaries.get("personal")
    allowed = personal_policy is not None and personal_policy.allow_write

    candidates: list[ImportCandidate] = []
    idx = 0
    for filename in _CODEX_FILES:
        file_path = root / filename
        if not file_path.is_file():
            continue
        try:
            raw_text = file_path.read_text(encoding="utf-8")
        except OSError:
            continue

        for lineno, heading, bullet_text in _extract_markdown_bullets(raw_text):
            if _is_codex_noise_bullet(heading, bullet_text):
                continue
            content = _truncate_content(bullet_text)
            if not content:
                continue
            crosses_boundary = _codex_bullet_crosses_boundary(bullet_text, boundaries)
            bullet_allowed = allowed and not crosses_boundary
            kind = _infer_codex_kind(heading)
            locator = f"{filename}#L{lineno}"
            candidates.append(
                ImportCandidate(
                    index=idx,
                    source="codex_memory",
                    locator=locator,
                    kind=kind,
                    content=content,
                    boundary="personal" if bullet_allowed else None,
                    scope="boundary:personal" if bullet_allowed else None,
                    project=None,
                    canonical_key=None,
                    title=heading,
                    skip_reason=None if bullet_allowed else "denied",
                )
            )
            idx += 1

    return candidates


def _db_has_duplicate(
    conn: sqlite3.Connection,
    *,
    boundary: str,
    content_sha: str,
    source: str | None = None,
    locator: str | None = None,
) -> bool:
    """Return True if an identical memory already exists in `boundary` (even after re-scope)."""
    row = conn.execute(
        """
        SELECT 1 FROM memory_item
        WHERE boundary = ? AND content_sha = ?
          AND status IN ('active', 'candidate')
        LIMIT 1
        """,
        (boundary, content_sha),
    ).fetchone()
    if row is not None:
        return True
    if source and locator:
        superseded = conn.execute(
            """
            SELECT 1
            FROM memory_item m
            JOIN memory_origin o ON o.memory_id = m.id
            WHERE m.boundary = ?
              AND m.content_sha = ?
              AND m.status = 'superseded'
              AND o.source = ?
              AND o.locator = ?
              AND EXISTS (
                  SELECT 1 FROM memory_item live
                  WHERE live.lineage_id = m.lineage_id
                    AND live.status IN ('active', 'candidate')
              )
            LIMIT 1
            """,
            (boundary, content_sha, source, locator),
        ).fetchone()
        if superseded is not None:
            return True
    return False


def import_candidates(
    service: MemoryService,
    candidates: list[ImportCandidate],
    *,
    dry_run: bool = True,
    selected_indices: set[int] | None = None,
) -> ImportReport:
    """Preview (`dry_run=True`) or apply (`dry_run=False`) scanned memory candidates.

    When `dry_run=True`, performs ZERO database writes and does not create `memory.db`.
    When `dry_run=False`, inserts candidates as `source_kind='imported'`, `status='candidate'`,
    `tier='L1'`.
    """
    report = ImportReport(dry_run=dry_run)
    config = service.boundaries_config()
    scrubber = service.scrubber()

    if dry_run:
        ro_conn: sqlite3.Connection | None = None
        try:
            ro_conn = connect_ro(service.db_path)
        except FileNotFoundError:
            ro_conn = None

        seen_batch: set[tuple[str, str]] = set()
        try:
            for cand in candidates:
                if selected_indices is not None and cand.index not in selected_indices:
                    report.skipped_unselected.append(cand)
                    continue

                if cand.skip_reason == "denied" or not cand.boundary or not cand.scope:
                    report.skipped_denied.append(cand)
                    continue
                policy = config.boundaries.get(cand.boundary)
                if policy is None or not policy.allow_write:
                    report.skipped_denied.append(cand)
                    continue

                cleaned = cand.content.strip()
                if not cleaned or len(cleaned) > MAX_CONTENT_CHARS:
                    report.skipped_denied.append(cand)
                    continue
                if check_sensitive_content(cleaned, scrubber):
                    report.skipped_sensitive.append(cand)
                    continue

                content_sha = compute_content_sha(cleaned)
                origin = OriginRecord(
                    source=cand.source,
                    session_id="",
                    locator=cand.locator,
                    role="user",
                )

                if ro_conn is not None:
                    _, _, emb_vec = service._embed_single(cleaned)
                    if (
                        find_blocking_tombstone(
                            ro_conn,
                            boundary=cand.boundary,
                            content_sha=content_sha,
                            canonical_key=cand.canonical_key,
                            origins=(origin,),
                            embedding_vec=emb_vec,
                        )
                        is not None
                    ):
                        report.skipped_tombstoned.append(cand)
                        continue
                    if _db_has_duplicate(
                        ro_conn,
                        boundary=cand.boundary,
                        content_sha=content_sha,
                        source=cand.source,
                        locator=cand.locator,
                    ):
                        report.skipped_duplicate.append(cand)
                        continue

                batch_key = (cand.boundary, content_sha)
                if batch_key in seen_batch:
                    report.skipped_duplicate.append(cand)
                    continue
                seen_batch.add(batch_key)
                report.to_import.append(cand)
        finally:
            if ro_conn is not None:
                ro_conn.close()
        return report

    # Apply mode (`dry_run=False`)
    ro_apply_conn: sqlite3.Connection | None = None
    try:
        ro_apply_conn = connect_ro(service.db_path)
    except FileNotFoundError:
        ro_apply_conn = None

    try:
        for cand in candidates:
            if selected_indices is not None and cand.index not in selected_indices:
                report.skipped_unselected.append(cand)
                continue

            if cand.skip_reason == "denied" or not cand.boundary or not cand.scope:
                report.skipped_denied.append(cand)
                continue

            cleaned = cand.content.strip()
            if (
                ro_apply_conn is not None
                and cleaned
                and _db_has_duplicate(
                    ro_apply_conn,
                    boundary=cand.boundary,
                    content_sha=compute_content_sha(cleaned),
                    source=cand.source,
                    locator=cand.locator,
                )
            ):
                report.skipped_duplicate.append(cand)
                continue

            origin = OriginRecord(
                source=cand.source,
                session_id="",
                locator=cand.locator,
                role="user",
            )
            try:
                record, created = service.add_imported(
                    cand.content,
                    kind=cand.kind,
                    boundary=cand.boundary,
                    scope=cand.scope,
                    canonical_key=cand.canonical_key,
                    origins=(origin,),
                    actor="importer",
                )
            except TombstoneBlockedError:
                report.skipped_tombstoned.append(cand)
            except SensitiveContentError:
                report.skipped_sensitive.append(cand)
            except BoundaryViolationError:
                report.skipped_denied.append(cand)
            else:
                if created:
                    report.to_import.append(cand)
                    report.imported.append(record)
                else:
                    report.skipped_duplicate.append(cand)
    finally:
        if ro_apply_conn is not None:
            ro_apply_conn.close()

    return report
