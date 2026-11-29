"""L2 scrubbed session digest indexer and read-only `search_sessions` retrieval.

Security & isolation guarantees:
- Fail-closed boundary resolution: digests whose `cwd` is unknown or denied are skipped and
  never indexed into any shared pool.
- Defensive scrubbing (`scrubber_for(vault)`) runs both before writing to `session_digest` and
  before returning any snippet from `search_sessions`.
- `search_sessions()` opens SQLite strictly via `connect_ro()` (handles missing DB or pre-v2
  databases gracefully by returning an empty report).
- SQL pre-filtering enforces `d.boundary = ?` BEFORE FTS5 Top-K ranking.
- Active `memory_tombstone.excluded_origins` in the caller's boundary exclude matching L2
  session digests so forgotten evidence cannot resurface through session search.
- Strict character budget enforcement (`total_chars <= max_chars`, `len(snippet) <= snippet_chars`).
"""

from __future__ import annotations

import hashlib
import json
import re
import time
from dataclasses import dataclass
from pathlib import Path
from typing import TYPE_CHECKING, Any

import frontmatter  # type: ignore[import-untyped]

from kg.mcp.scrub import Scrubber, scrubber_for
from kg.memory.boundaries import load_boundaries_config, resolve_cwd
from kg.memory.model import BoundaryViolationError, VersionConflictError
from kg.memory.service import build_fts_query, compute_tokens, extract_query_terms
from kg.memory.store import connect_ro, connect_rw, memory_db_path, transaction, verify_lease

if TYPE_CHECKING:
    import sqlite3

_BYTE_RANGE_RE = re.compile(r"^\d+-\d+$")
_IGNORED_FILENAMES: frozenset[str] = frozenset({"result.md"})


@dataclass
class SessionIndexReport:
    """Outcome summary for `index_capture_inbox`."""

    dry_run: bool
    scanned: int = 0
    indexed: int = 0
    updated: int = 0
    skipped_unchanged: int = 0
    skipped_boundary: int = 0
    skipped_invalid: int = 0

    def to_dict(self) -> dict[str, Any]:
        return {
            "dry_run": self.dry_run,
            "scanned": self.scanned,
            "indexed": self.indexed,
            "updated": self.updated,
            "skipped_unchanged": self.skipped_unchanged,
            "skipped_boundary": self.skipped_boundary,
            "skipped_invalid": self.skipped_invalid,
        }


@dataclass(frozen=True)
class SessionSearchHit:
    """Single budgeted L2 session digest hit returned by `search_sessions`."""

    id: str
    source: str
    session_id: str
    boundary: str
    project: str
    cwd: str
    branch: str
    started_at: str
    ended_at: str
    batch_id: str
    digest_path: str
    byte_range: str
    snippet: str
    score: float

    def to_dict(self) -> dict[str, Any]:
        return {
            "id": self.id,
            "source": self.source,
            "session_id": self.session_id,
            "boundary": self.boundary,
            "project": self.project,
            "cwd": self.cwd,
            "branch": self.branch,
            "started_at": self.started_at,
            "ended_at": self.ended_at,
            "batch_id": self.batch_id,
            "digest_path": self.digest_path,
            "byte_range": self.byte_range,
            "snippet": self.snippet,
            "score": round(self.score, 6),
        }


@dataclass
class SessionSearchReport:
    """Budgeted L2 search response from `search_sessions`."""

    query: str
    boundary: str
    project: str | None
    source: str | None
    hits: list[SessionSearchHit]
    total_chars: int
    max_chars: int
    truncated: bool = False

    def to_dict(self) -> dict[str, Any]:
        return {
            "query": self.query,
            "boundary": self.boundary,
            "project": self.project,
            "source": self.source,
            "hits": [h.to_dict() for h in self.hits],
            "total_chars": self.total_chars,
            "max_chars": self.max_chars,
            "truncated": self.truncated,
        }


@dataclass(frozen=True)
class _ParsedDigest:
    digest_id: str
    source: str
    session_id: str
    boundary: str
    project: str
    cwd: str
    branch: str
    started_at: str
    ended_at: str
    batch_id: str
    digest_path: str
    byte_range: str
    content: str
    tokens: str
    content_sha: str


def digest_id_for(source: str, session_id: str, byte_range: str) -> str:
    """Deterministic primary key for `(source, session_id, byte_range)`."""
    raw = f"{source}\x00{session_id}\x00{byte_range}".encode()
    return hashlib.sha256(raw).hexdigest()[:32]


def _has_table(conn: sqlite3.Connection, name: str) -> bool:
    row = conn.execute(
        "SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?",
        (name,),
    ).fetchone()
    return row is not None


def _meta_str(meta: dict[str, Any], *keys: str) -> str:
    for key in keys:
        val = meta.get(key)
        if val is not None:
            cleaned = str(val).strip()
            if cleaned:
                return cleaned
    return ""


def _parse_digest_file(
    md_file: Path,
    *,
    batch_id: str,
    inbox_root: Path,
    scrubber: Scrubber,
    boundaries: Any,
) -> tuple[_ParsedDigest | None, str]:
    """Parse, boundary-check, and scrub one inbox markdown digest file.

    Returns `(parsed, skip_reason)` where `skip_reason` is `""` on success,
    `"boundary"` when cwd fails closed, or `"invalid"` on malformed/empty files.
    """
    try:
        raw_text = md_file.read_text(encoding="utf-8")
    except OSError:
        return None, "invalid"

    if not raw_text.lstrip().startswith("---"):
        return None, "invalid"

    try:
        post = frontmatter.loads(raw_text)
    except Exception:  # noqa: BLE001 - malformed YAML frontmatter is skipped safely
        return None, "invalid"

    meta = dict(post.metadata or {})
    source = _meta_str(meta, "source").lower()
    session_id = _meta_str(meta, "session", "session_id")
    raw_cwd = _meta_str(meta, "cwd")
    raw_project = _meta_str(meta, "project")
    raw_branch = _meta_str(meta, "branch")
    started_at = _meta_str(meta, "from", "started_at")
    ended_at = _meta_str(meta, "to", "ended_at")
    byte_range = _meta_str(meta, "bytes", "byte_range")

    if not source or not session_id:
        return None, "invalid"

    match = resolve_cwd(raw_cwd, boundaries) if raw_cwd else None
    if match is None:
        return None, "boundary"

    scrubbed_body = scrubber.text(str(post.content or "")).strip()
    if not scrubbed_body:
        return None, "invalid"

    scrubbed_cwd = scrubber.text(raw_cwd)
    scrubbed_branch = scrubber.text(raw_branch)
    project = raw_project or match.project or ""
    content_sha = hashlib.sha256(scrubbed_body.encode("utf-8")).hexdigest()
    tokens = compute_tokens(scrubbed_body)
    rel_path = md_file.relative_to(inbox_root).as_posix()

    parsed = _ParsedDigest(
        digest_id=digest_id_for(source, session_id, byte_range),
        source=source,
        session_id=session_id,
        boundary=match.boundary,
        project=project,
        cwd=scrubbed_cwd,
        branch=scrubbed_branch,
        started_at=started_at,
        ended_at=ended_at,
        batch_id=batch_id,
        digest_path=rel_path,
        byte_range=byte_range,
        content=scrubbed_body,
        tokens=tokens,
        content_sha=content_sha,
    )
    return parsed, ""


def _iter_inbox_digest_files(inbox_root: Path) -> list[tuple[str, Path]]:
    if not inbox_root.is_dir():
        return []
    found: list[tuple[str, Path]] = []
    for batch_dir in sorted(inbox_root.iterdir()):
        if not batch_dir.is_dir() or batch_dir.name.startswith("."):
            continue
        for md_file in sorted(batch_dir.iterdir()):
            if not md_file.is_file():
                continue
            if md_file.name.startswith("."):
                continue
            if md_file.suffix.lower() != ".md":
                continue
            if md_file.name.lower() in _IGNORED_FILENAMES:
                continue
            found.append((batch_dir.name, md_file))
    return found


def index_capture_inbox(
    vault: Path,
    *,
    db_path: Path | None = None,
    inbox_dir: Path | None = None,
    dry_run: bool = False,
    lease: tuple[int, str, int] | None = None,
) -> SessionIndexReport:
    """Incrementally index scrubbed capture digests into `session_digest` + `session_digest_fts`."""
    resolved_vault = Path(vault).resolve()
    resolved_db = Path(db_path) if db_path is not None else memory_db_path(resolved_vault)
    resolved_inbox = (
        Path(inbox_dir).resolve()
        if inbox_dir is not None
        else (resolved_vault / ".kg" / "capture" / "inbox")
    )

    report = SessionIndexReport(dry_run=dry_run)
    files = _iter_inbox_digest_files(resolved_inbox)
    if not files:
        return report

    boundaries = load_boundaries_config(resolved_vault)
    scrubber = scrubber_for(resolved_vault)

    parsed_items: list[_ParsedDigest] = []
    for batch_id, md_file in files:
        report.scanned += 1
        parsed, skip_reason = _parse_digest_file(
            md_file,
            batch_id=batch_id,
            inbox_root=resolved_inbox,
            scrubber=scrubber,
            boundaries=boundaries,
        )
        if parsed is None:
            if skip_reason == "boundary":
                report.skipped_boundary += 1
            else:
                report.skipped_invalid += 1
            continue
        parsed_items.append(parsed)

    if not parsed_items:
        return report

    if dry_run:
        existing_shas: dict[tuple[str, str, str], str] = {}
        try:
            ro_conn = connect_ro(resolved_db)
        except FileNotFoundError:
            ro_conn = None
        if ro_conn is not None:
            try:
                if _has_table(ro_conn, "session_digest"):
                    rows = ro_conn.execute(
                        "SELECT source, session_id, byte_range, content_sha FROM session_digest"
                    ).fetchall()
                    for row in rows:
                        existing_shas[
                            (str(row["source"]), str(row["session_id"]), str(row["byte_range"]))
                        ] = str(row["content_sha"])
            finally:
                ro_conn.close()

        for item in parsed_items:
            key = (item.source, item.session_id, item.byte_range)
            prev_sha = existing_shas.get(key)
            if prev_sha == item.content_sha:
                report.skipped_unchanged += 1
            elif prev_sha is not None:
                existing_shas[key] = item.content_sha
                report.updated += 1
            else:
                existing_shas[key] = item.content_sha
                report.indexed += 1
        return report

    now_ts = int(time.time())
    conn = connect_rw(resolved_db)
    try:
        with transaction(conn):
            if lease is not None:
                job_id, lease_owner, lease_generation = lease
                if not verify_lease(conn, job_id, lease_owner, lease_generation):
                    raise VersionConflictError(
                        f"任务 #{job_id} 租约已失效或已被接管，拒绝写入 session_digest"
                    )

            for item in parsed_items:
                existing = conn.execute(
                    """
                    SELECT id, content_sha FROM session_digest
                    WHERE source = ? AND session_id = ? AND byte_range = ?
                    """,
                    (item.source, item.session_id, item.byte_range),
                ).fetchone()
                if existing is not None:
                    if str(existing["content_sha"]) == item.content_sha:
                        report.skipped_unchanged += 1
                        continue
                    conn.execute(
                        """
                        UPDATE session_digest
                        SET boundary = ?, project = ?, cwd = ?, branch = ?,
                            started_at = ?, ended_at = ?, batch_id = ?, digest_path = ?,
                            content = ?, tokens = ?, content_sha = ?, created_at = ?
                        WHERE id = ?
                        """,
                        (
                            item.boundary,
                            item.project,
                            item.cwd,
                            item.branch,
                            item.started_at,
                            item.ended_at,
                            item.batch_id,
                            item.digest_path,
                            item.content,
                            item.tokens,
                            item.content_sha,
                            now_ts,
                            str(existing["id"]),
                        ),
                    )
                    report.updated += 1
                else:
                    conn.execute(
                        """
                        INSERT INTO session_digest (
                            id, source, session_id, boundary, project,
                            cwd, branch, started_at, ended_at, batch_id,
                            digest_path, byte_range, content, tokens,
                            content_sha, created_at
                        ) VALUES (
                            ?, ?, ?, ?, ?,
                            ?, ?, ?, ?, ?,
                            ?, ?, ?, ?,
                            ?, ?
                        )
                        """,
                        (
                            item.digest_id,
                            item.source,
                            item.session_id,
                            item.boundary,
                            item.project,
                            item.cwd,
                            item.branch,
                            item.started_at,
                            item.ended_at,
                            item.batch_id,
                            item.digest_path,
                            item.byte_range,
                            item.content,
                            item.tokens,
                            item.content_sha,
                            now_ts,
                        ),
                    )
                    report.indexed += 1
    finally:
        conn.close()

    return report


def _resolve_search_boundary(
    vault: Path,
    *,
    cwd: Path | str | None,
    boundary: str | None,
) -> str:
    config = load_boundaries_config(vault)
    if cwd is not None:
        match = resolve_cwd(cwd, config)
        if match is None:
            raise BoundaryViolationError(
                f"目录 {cwd} 未命中任何已配置边界或位于 deny 列表，已拒绝检索（fail-closed）"
            )
        if boundary is not None and boundary != match.boundary:
            raise BoundaryViolationError(
                f"跨边界检索被拒绝：boundary={boundary!r} 与目录边界 {match.boundary!r} 不一致"
            )
        return match.boundary
    if boundary is not None:
        if boundary not in config.boundaries:
            raise BoundaryViolationError(
                f"边界 {boundary!r} 未在 boundaries.yaml 中配置，已拒绝检索（fail-closed）"
            )
        return boundary
    raise BoundaryViolationError("必须提供 cwd 或 boundary 才能检索会话摘要（fail-closed）")


def _load_tombstoned_origin_filters(
    conn: sqlite3.Connection,
    boundary: str,
) -> tuple[set[tuple[str, str]], set[tuple[str, str, str]], set[tuple[str, str]]]:
    """Return `(excluded_sessions, excluded_ranges, sessions_with_any_excluded_range)`."""
    excluded_sessions: set[tuple[str, str]] = set()
    excluded_ranges: set[tuple[str, str, str]] = set()
    sessions_with_ranges: set[tuple[str, str]] = set()

    if not _has_table(conn, "memory_tombstone"):
        return excluded_sessions, excluded_ranges, sessions_with_ranges

    rows = conn.execute(
        """
        SELECT excluded_origins FROM memory_tombstone
        WHERE boundary = ? AND active = 1
        """,
        (boundary,),
    ).fetchall()
    for row in rows:
        try:
            items = json.loads(row["excluded_origins"] or "[]")
        except (TypeError, ValueError):
            continue
        if not isinstance(items, list):
            continue
        for item in items:
            if not isinstance(item, dict):
                continue
            src = str(item.get("source") or "").strip().lower()
            sid = str(item.get("session_id") or "").strip()
            loc = str(item.get("locator") or item.get("byte_range") or "").strip()
            if not src or not sid:
                continue
            if not loc or not _BYTE_RANGE_RE.match(loc):
                excluded_sessions.add((src, sid))
            else:
                excluded_ranges.add((src, sid, loc))
                sessions_with_ranges.add((src, sid))

    return excluded_sessions, excluded_ranges, sessions_with_ranges


def _is_digest_excluded(
    source: str,
    session_id: str,
    byte_range: str,
    excluded_sessions: set[tuple[str, str]],
    excluded_ranges: set[tuple[str, str, str]],
    sessions_with_ranges: set[tuple[str, str]],
) -> bool:
    src = source.strip().lower()
    sid = session_id.strip()
    br = byte_range.strip()
    if (src, sid) in excluded_sessions:
        return True
    if br and (src, sid, br) in excluded_ranges:
        return True
    return not br and (src, sid) in sessions_with_ranges


def _extract_snippet(
    content: str,
    *,
    raw_query: str,
    terms: list[str],
    max_len: int,
    scrubber: Scrubber,
) -> str:
    clean = scrubber.text(content).strip()
    if max_len <= 0 or not clean:
        return ""
    if len(clean) <= max_len:
        return clean

    lower = clean.lower()
    match_pos = -1
    candidates = [raw_query.strip().lower(), *(t.lower() for t in terms if t.strip())]
    for needle in candidates:
        if not needle:
            continue
        idx = lower.find(needle)
        if idx != -1 and (match_pos == -1 or idx < match_pos):
            match_pos = idx

    if match_pos == -1:
        snippet = clean[:max_len] if max_len <= 3 else clean[: max_len - 3].rstrip() + "..."
    else:
        lead = max(0, (max_len - 6) // 3)
        start = max(0, match_pos - lead)
        prefix = "..." if start > 0 else ""
        avail = max_len - len(prefix)
        if avail <= 0:
            snippet = clean[match_pos : match_pos + max_len]
        elif start + avail < len(clean):
            body_len = max(0, avail - 3)
            end = start + body_len
            snippet = prefix + clean[start:end].strip() + "..."
        else:
            # Shift window left when near the end to use available budget cleanly.
            end = len(clean)
            start = max(0, end - avail)
            prefix = "..." if start > 0 else ""
            if start > 0:
                start = min(end, start + len(prefix))
            snippet = prefix + clean[start:end].strip()

    snippet = scrubber.text(snippet).strip()
    if len(snippet) > max_len:
        snippet = snippet[:max_len] if max_len <= 3 else snippet[: max_len - 3].rstrip() + "..."
    return snippet


def _bm25_to_score(rank: float) -> float:
    if rank < 0:
        return round(-rank, 6)
    return round(1.0 / (1.0 + rank), 6)


def search_sessions(
    query: str,
    *,
    vault: Path,
    cwd: Path | str | None = None,
    boundary: str | None = None,
    project: str | None = None,
    source: str | None = None,
    limit: int = 8,
    max_chars: int = 2400,
    snippet_chars: int = 320,
    db_path: Path | None = None,
) -> SessionSearchReport:
    """Read-only FTS5 BM25 search over scrubbed L2 session digests within one trust boundary."""
    resolved_vault = Path(vault).resolve()
    resolved_boundary = _resolve_search_boundary(resolved_vault, cwd=cwd, boundary=boundary)
    cleaned_query = query.strip() if isinstance(query, str) else ""
    cleaned_project = project.strip() if isinstance(project, str) and project.strip() else None
    cleaned_source = source.strip().lower() if isinstance(source, str) and source.strip() else None

    def _empty() -> SessionSearchReport:
        return SessionSearchReport(
            query=cleaned_query,
            boundary=resolved_boundary,
            project=cleaned_project,
            source=cleaned_source,
            hits=[],
            total_chars=0,
            max_chars=max_chars,
            truncated=False,
        )

    if limit <= 0 or max_chars <= 0 or snippet_chars <= 0:
        return _empty()

    resolved_db = Path(db_path) if db_path is not None else memory_db_path(resolved_vault)
    try:
        conn = connect_ro(resolved_db)
    except FileNotFoundError:
        return _empty()

    scrubber = scrubber_for(resolved_vault)
    try:
        if not _has_table(conn, "session_digest") or not _has_table(conn, "session_digest_fts"):
            return _empty()

        where_clauses = ["d.boundary = ?"]
        params: list[Any] = [resolved_boundary]
        if cleaned_project is not None:
            where_clauses.append("d.project = ?")
            params.append(cleaned_project)
        if cleaned_source is not None:
            where_clauses.append("d.source = ?")
            params.append(cleaned_source)
        where_sql = " AND ".join(where_clauses)

        ranked_rows: list[tuple[sqlite3.Row, float]] = []
        terms = extract_query_terms(cleaned_query) if cleaned_query else []

        if not cleaned_query:
            rows = conn.execute(
                f"""
                SELECT d.* FROM session_digest d
                WHERE {where_sql}
                ORDER BY d.ended_at DESC, d.created_at DESC, d.id ASC
                """,
                params,
            ).fetchall()
            ranked_rows = [(r, 1.0) for r in rows]
        else:
            fts_query = build_fts_query(cleaned_query)
            if fts_query:
                rows = conn.execute(
                    f"""
                    SELECT d.*, bm25(session_digest_fts) AS rank
                    FROM session_digest_fts
                    JOIN session_digest d ON session_digest_fts.rowid = d.rowid
                    WHERE session_digest_fts MATCH ? AND {where_sql}
                    ORDER BY rank ASC, d.created_at DESC, d.id ASC
                    """,
                    [fts_query, *params],
                ).fetchall()
                ranked_rows = [(r, _bm25_to_score(float(r["rank"]))) for r in rows]

            if not ranked_rows:
                q_lower = cleaned_query.lower()
                all_scoped = conn.execute(
                    f"""
                    SELECT d.* FROM session_digest d
                    WHERE {where_sql}
                    ORDER BY d.ended_at DESC, d.created_at DESC, d.id ASC
                    """,
                    params,
                ).fetchall()
                ranked_rows = [
                    (r, 0.5)
                    for r in all_scoped
                    if q_lower in str(r["content"]).lower()
                    or q_lower in str(r["project"]).lower()
                    or q_lower in str(r["session_id"]).lower()
                ]

        if not ranked_rows:
            return _empty()

        excl_sessions, excl_ranges, sess_with_ranges = _load_tombstoned_origin_filters(
            conn, resolved_boundary
        )

        hits: list[SessionSearchHit] = []
        total_chars = 0
        truncated = False
        min_tail_budget = min(20, max_chars)

        for row, score in ranked_rows:
            if _is_digest_excluded(
                str(row["source"]),
                str(row["session_id"]),
                str(row["byte_range"]),
                excl_sessions,
                excl_ranges,
                sess_with_ranges,
            ):
                continue

            if len(hits) >= limit:
                truncated = True
                break

            remaining = max_chars - total_chars
            if remaining <= 0 or (hits and remaining < min_tail_budget):
                truncated = True
                break

            effective_snippet_limit = min(snippet_chars, remaining)
            snippet = _extract_snippet(
                str(row["content"]),
                raw_query=cleaned_query,
                terms=terms,
                max_len=effective_snippet_limit,
                scrubber=scrubber,
            )
            if not snippet:
                continue

            if total_chars + len(snippet) > max_chars:
                truncated = True
                break

            hits.append(
                SessionSearchHit(
                    id=str(row["id"]),
                    source=scrubber.text(str(row["source"])),
                    session_id=str(row["session_id"]),
                    boundary=str(row["boundary"]),
                    project=scrubber.text(str(row["project"])),
                    cwd=scrubber.text(str(row["cwd"])),
                    branch=scrubber.text(str(row["branch"])),
                    started_at=str(row["started_at"]),
                    ended_at=str(row["ended_at"]),
                    batch_id=str(row["batch_id"]),
                    digest_path=str(row["digest_path"]),
                    byte_range=str(row["byte_range"]),
                    snippet=snippet,
                    score=score,
                )
            )
            total_chars += len(snippet)

        return SessionSearchReport(
            query=cleaned_query,
            boundary=resolved_boundary,
            project=cleaned_project,
            source=cleaned_source,
            hits=hits,
            total_chars=total_chars,
            max_chars=max_chars,
            truncated=truncated,
        )
    finally:
        conn.close()
