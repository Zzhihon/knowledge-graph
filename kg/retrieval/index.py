"""The local retrieval index: single-engine SQLite WAL + FTS5 + float32 BLOB + `entry_links`.

Layout under `<vault>/.kg/index/` (not in git):
  vault.db        SQLite WAL database: `chunks` + `chunks_fts`, `artifacts` + `artifacts_fts`,
                  and `entry_links(src, dst, kind)`
  manifest.json   backend, schema, model, granularity, per-file mtime / size / sha256, and
                  per-artifact content hash (`artifacts`, see `kg.retrieval.artifacts`)
  status.json     last attempt, last success, last error, counts (read by health checks)

`update()` only touches files whose mtime or size changed and whose content hash really
differs; `rebuild()` drops everything and indexes the whole vault. Both sync `entry_links` and
the `artifacts` table with the state store; an artifact failure is reported in `errors` and
does not undo the entry update. Both write status.json on success and on failure, and failures
raise, so a nightly run cannot fail silently.
"""

from __future__ import annotations

import json
import os
import time
from dataclasses import asdict, dataclass, field
from datetime import datetime
from pathlib import Path
from typing import TYPE_CHECKING, Any

from kg.retrieval import corpus, sqlite_store
from kg.retrieval.errors import IndexMissingError, RetrievalError
from kg.retrieval.text import add_terms, tokenize

if TYPE_CHECKING:
    from collections.abc import Callable

    from kg.retrieval.models import Embedder

TABLE = "chunks"
SCHEMA_VERSION = 2
BACKENDS = ("sqlite",)


def default_backend() -> str:
    raw = os.environ.get("KG_INDEX_BACKEND", "sqlite").strip().lower()
    if raw not in BACKENDS:
        raise RetrievalError(
            f"未知的检索后端：{raw!r}", hint="当前仅支持 sqlite（vault.db）"
        )
    return raw


def index_root(vault: Path) -> Path:
    override = os.environ.get("KG_INDEX_DIR")
    return Path(override) if override else vault / ".kg" / "index"


def _now() -> str:
    return datetime.now().astimezone().isoformat(timespec="seconds")


def _write_json(path: Path, data: Any) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    tmp = path.with_suffix(".tmp")
    tmp.write_text(json.dumps(data, ensure_ascii=False, indent=1), encoding="utf-8")
    tmp.replace(path)


@dataclass
class UpdateReport:
    mode: str
    added: int = 0
    modified: int = 0
    deleted: int = 0
    touched: int = 0  # mtime changed, content did not
    skipped: int = 0  # files without an entry id
    chunks_written: int = 0
    entries: int = 0
    chunks: int = 0
    links: int = 0
    seconds: float = 0.0
    embed_seconds: float = 0.0
    artifacts_added: int = 0
    artifacts_modified: int = 0
    artifacts_deleted: int = 0
    artifacts: int = 0  # artifact documents in the index after this run
    errors: list[str] = field(default_factory=list)


@dataclass
class Pending:
    added: list[str]
    modified: list[str]
    deleted: list[str]

    @property
    def count(self) -> int:
        return len(self.added) + len(self.modified) + len(self.deleted)


class Index:
    def __init__(
        self, vault: Path, root: Path | None = None, *, backend: str | None = None
    ) -> None:
        if backend is not None and backend not in BACKENDS:
            raise RetrievalError(
                f"未知的检索后端：{backend!r}", hint="当前仅支持 sqlite（vault.db）"
            )
        self.vault = vault
        self.root = root or index_root(vault)
        self._backend = backend or "sqlite"
        self.manifest_path = self.root / "manifest.json"
        self.status_path = self.root / "status.json"
        self.sqlite_path = self.root / sqlite_store.SQLITE_FILENAME

    def resolved_backend(self, manifest: dict[str, Any] | None = None) -> str:
        """Canonical storage backend (`sqlite`)."""
        return "sqlite"

    # ── state files ────────────────────────────────────────────────────

    def manifest(self) -> dict[str, Any] | None:
        if not self.manifest_path.exists():
            return None
        data: dict[str, Any] = json.loads(self.manifest_path.read_text(encoding="utf-8"))
        return data

    def status(self) -> dict[str, Any]:
        if not self.status_path.exists():
            return {}
        data: dict[str, Any] = json.loads(self.status_path.read_text(encoding="utf-8"))
        return data

    def _record(
        self,
        report: UpdateReport | None,
        error: RetrievalError | Exception | None,
        manifest: dict[str, Any] | None,
    ) -> None:
        status = self.status()
        status["last_attempt"] = _now()
        if error is None and report is not None:
            # A good build also clears a stale mark left by the heal action (kg.plane.heal).
            status.update(
                ok=True,
                last_success=status["last_attempt"],
                error=None,
                last_update=asdict(report),
                stale=False,
                since=None,
                reason="",
            )
        else:
            status["ok"] = False
            status["error"] = (
                error.to_dict()
                if isinstance(error, RetrievalError)
                else {"code": "index_failed", "message": f"{type(error).__name__}: {error}"}
            )
        if manifest:
            status.update(
                backend="sqlite",
                model=manifest["model"],
                granularity=manifest["granularity"],
                entries=len(
                    {f["entry_id"] for f in manifest["files"].values() if f.get("entry_id")}
                ),
                files=len(manifest["files"]),
            )
        _write_json(self.status_path, status)

    # ── change detection ───────────────────────────────────────────────

    def pending(self, stamps: dict[str, corpus.FileStamp] | None = None) -> Pending:
        """Files that differ from the manifest by mtime or size (no hashing, cheap)."""
        manifest = self.manifest()
        if manifest is None:
            raise IndexMissingError("检索索引还没建", hint="运行 kg index rebuild")
        stamps = corpus.scan(self.vault) if stamps is None else stamps
        files = manifest["files"]
        added = [p for p in stamps if p not in files]
        modified = [
            p
            for p, s in stamps.items()
            if p in files and (files[p]["mtime_ns"], files[p]["size"]) != (s.mtime_ns, s.size)
        ]
        deleted = [p for p in files if p not in stamps]
        return Pending(added, modified, deleted)

    # ── table inspection ───────────────────────────────────────────────

    def artifact_table(self) -> sqlite_store.SqliteTableView | None:
        from kg.retrieval import artifacts

        if not self.sqlite_path.exists():
            return None
        if sqlite_store.count_rows(self.sqlite_path, artifacts.TABLE) == 0:
            return None
        return sqlite_store.SqliteTableView(self.sqlite_path, artifacts.TABLE)

    def table(self) -> sqlite_store.SqliteTableView:
        if (
            not self.sqlite_path.exists()
            or sqlite_store.count_rows(self.sqlite_path, TABLE) == 0
        ):
            raise IndexMissingError("检索索引表不存在", hint="运行 kg index rebuild")
        return sqlite_store.SqliteTableView(self.sqlite_path, TABLE)

    # ── artifact sync ──────────────────────────────────────────────────

    def _sync_artifacts(
        self,
        embedder: Embedder,
        *,
        full: bool,
        old: dict[str, Any] | None,
        report: UpdateReport,
        say: Callable[[str], None],
    ) -> dict[str, Any]:
        """Bring the artifact table in line with the state store; returns the manifest part."""
        from kg.retrieval import artifacts

        known: dict[str, Any] = {} if full else dict((old or {}).get("artifacts") or {})
        try:
            docs = artifacts.load_docs(self.vault)
        except Exception as exc:  # a broken state store must not cost the entry update
            report.errors.append(f"工件：读状态库失败：{type(exc).__name__}: {exc}")
            report.artifacts = len(known)
            return known
        if docs is None:  # no store, or no artifact resources yet: leave everything as it is
            if full:
                sqlite_store.clear_artifacts(self.sqlite_path)
            report.artifacts = 0 if full else len(known)
            return {} if full else known
        try:
            if full:
                sqlite_store.clear_artifacts(self.sqlite_path)
                known = {}
            elif sqlite_store.count_rows(self.sqlite_path, artifacts.TABLE) == 0:
                known = {}

            by_id = {d.id: d for d in docs}
            hashes = {i: artifacts.doc_hash(d) for i, d in by_id.items()}
            changed = [i for i, h in hashes.items() if (known.get(i) or {}).get("sha") != h]
            gone = [i for i in known if i not in by_id]
            report.artifacts_added = sum(1 for i in changed if i not in known)
            report.artifacts_modified = len(changed) - report.artifacts_added
            report.artifacts_deleted = len(gone)
            if not (changed or gone):
                report.artifacts = len(known)
                return known
            todo = [c for i in changed for c in artifacts.chunks(by_id[i])]
            if todo:
                say(f"{len(changed)} 个工件 → {len(todo)} 块，计算向量……")
            vectors = embedder.documents([c.text for c in todo]) if todo else None
            art_rows = artifacts.rows(todo, vectors) if todo else []
            if full:
                sqlite_store.replace_artifacts(self.sqlite_path, art_rows)
            else:
                sqlite_store.update_artifacts(self.sqlite_path, gone + changed, art_rows)
            for i in gone:
                known.pop(i, None)
            for i in changed:
                known[i] = {"sha": hashes[i], "file": by_id[i].file}
            report.chunks_written += len(todo)
        except Exception as exc:
            report.errors.append(f"工件：更新失败：{type(exc).__name__}: {exc}")
            known = {} if full else dict((old or {}).get("artifacts") or {})
            if full:
                sqlite_store.clear_artifacts(self.sqlite_path)
        report.artifacts = len(known)
        return known

    # ── writing ────────────────────────────────────────────────────────

    @staticmethod
    def _rows(chunks: list[corpus.Chunk], vectors: Any) -> list[dict[str, Any]]:
        return [
            {
                "chunk_id": c.chunk_id,
                "entry_id": c.entry_id,
                "path": c.path,
                "title": c.title,
                "heading": c.heading,
                "type": c.meta.get("type", ""),
                "domain": list(c.meta.get("domain", [])),
                "status": str(c.meta.get("status") or ""),
                "confidence": (
                    float(c.meta["confidence"])
                    if c.meta.get("confidence") is not None
                    else -1.0
                ),
                "scope": str(c.meta.get("scope") or "personal"),
                "supersedes": str(c.meta.get("supersedes") or ""),
                "source_date": str(c.meta.get("source_date") or ""),
                "board_dir": c.path.split("/", 1)[0],
                "body": c.body,
                "text": c.text,
                "tokens": " ".join(tokenize(c.text)),
                "vector": vectors[i].astype("float32"),
            }
            for i, c in enumerate(chunks)
        ]

    def rebuild(
        self,
        embedder: Embedder,
        *,
        granularity: str = "entry",
        backend: str | None = None,
        progress: Callable[[str], None] | None = None,
    ) -> UpdateReport:
        if backend is not None and backend not in BACKENDS:
            raise RetrievalError(
                f"未知的检索后端：{backend!r}", hint="当前仅支持 sqlite（vault.db）"
            )
        return self._run(embedder, granularity=granularity, full=True, progress=progress)

    def update(
        self,
        embedder: Embedder,
        *,
        granularity: str | None = None,
        progress: Callable[[str], None] | None = None,
    ) -> UpdateReport:
        manifest = self.manifest()
        if manifest is None:
            raise IndexMissingError("检索索引还没建，不能增量更新", hint="运行 kg index rebuild")
        if manifest.get("schema") != SCHEMA_VERSION:
            raise RetrievalError(
                f"索引结构版本已升级（旧 v{manifest.get('schema')} → 新 v{SCHEMA_VERSION}），"
                "需要重建索引",
                hint="运行 kg index rebuild",
            )
        granularity = granularity or manifest["granularity"]
        if manifest["model"] != embedder.name or manifest["granularity"] != granularity:
            raise RetrievalError(
                f"索引用的是 {manifest['model']} / {manifest['granularity']}，"
                f"这次是 {embedder.name} / {granularity}，不能混着更新",
                hint="运行 kg index rebuild",
            )
        return self._run(embedder, granularity=granularity, full=False, progress=progress)

    def _run(
        self,
        embedder: Embedder,
        *,
        granularity: str,
        full: bool,
        progress: Callable[[str], None] | None,
    ) -> UpdateReport:
        say = progress or (lambda _msg: None)
        started = time.monotonic()
        report = UpdateReport("rebuild" if full else "update")
        manifest: dict[str, Any] | None = None
        try:
            if granularity not in corpus.GRANULARITIES:
                raise RetrievalError(f"未知的切块方式：{granularity}")
            stamps = corpus.scan(self.vault)
            if not stamps:
                raise RetrievalError(f"知识库里没有条目文件：{self.vault}")
            old = None if full else self.manifest()
            files: dict[str, Any] = dict(old["files"]) if old else {}

            if full:
                todo = sorted(stamps)
                report.added = len(todo)
                gone: list[str] = []
            else:
                pend = self.pending(stamps)
                gone = list(pend.deleted)
                todo = list(pend.added)
                for rel in pend.modified:
                    entry_sha = corpus.load(self.vault, rel)
                    sha = entry_sha.sha if entry_sha else None
                    if sha is not None and sha == files[rel].get("sha"):
                        s = stamps[rel]
                        files[rel].update(mtime_ns=s.mtime_ns, size=s.size)
                        report.touched += 1
                    else:
                        todo.append(rel)
                        gone.append(rel)
                        report.modified += 1
                report.added = len(pend.added)
                report.deleted = len(pend.deleted)

            entries: list[corpus.Entry] = []
            for rel in todo:
                try:
                    entry = corpus.load(self.vault, rel)
                except OSError as exc:
                    report.errors.append(f"{rel}: {exc}")
                    continue
                if entry is None:
                    report.skipped += 1
                    s = stamps[rel]
                    files[rel] = {
                        "mtime_ns": s.mtime_ns,
                        "size": s.size,
                        "sha": None,
                        "entry_id": None,
                    }
                    continue
                entries.append(entry)

            terms = sorted(
                set((old or {}).get("terms", [])) | {t for e in entries for t in e.tags}
            )
            add_terms(terms)
            chunks = [c for e in entries for c in corpus.chunks(e, granularity)]
            say(f"{len(entries)} 个条目 → {len(chunks)} 块，计算向量……")
            t0 = time.monotonic()
            vectors = embedder.documents([c.text for c in chunks]) if chunks else None
            report.embed_seconds = round(time.monotonic() - t0, 1)

            entry_links = [link for e in entries for link in e.links]
            if full:
                if not chunks:
                    raise RetrievalError("没有可索引的条目")
                chunk_count = sqlite_store.replace_chunks(
                    self.sqlite_path, self._rows(chunks, vectors)
                )
                link_count = sqlite_store.replace_entry_links(self.sqlite_path, entry_links)
            else:
                if not self.sqlite_path.exists():
                    raise IndexMissingError("检索索引表不存在", hint="运行 kg index rebuild")
                new_rows = self._rows(chunks, vectors) if chunks else []
                chunk_count = sqlite_store.update_chunks(self.sqlite_path, gone, new_rows)
                affected_ids = {
                    str(files[p]["entry_id"])
                    for p in gone
                    if p in files and files[p].get("entry_id")
                } | {e.entry_id for e in entries}
                link_count = sqlite_store.update_entry_links(
                    self.sqlite_path, affected_ids, entry_links
                )

            for p in gone:
                files.pop(p, None)
            for e in entries:
                s = stamps[e.path]
                files[e.path] = {
                    "mtime_ns": s.mtime_ns,
                    "size": s.size,
                    "sha": e.sha,
                    "entry_id": e.entry_id,
                }
            report.chunks_written = len(chunks)
            report.chunks = chunk_count
            report.links = link_count
            art_manifest = self._sync_artifacts(
                embedder, full=full, old=old, report=report, say=say
            )
            manifest = {
                "backend": "sqlite",
                "schema": SCHEMA_VERSION,
                "model": embedder.name,
                "dim": int(vectors.shape[1]) if vectors is not None else (old or {}).get("dim"),
                "granularity": granularity,
                "updated": _now(),
                "terms": terms,
                "files": files,
                "artifacts": art_manifest,
            }
            report.entries = len({f["entry_id"] for f in files.values() if f.get("entry_id")})
            report.seconds = round(time.monotonic() - started, 1)
            _write_json(self.manifest_path, manifest)
        except Exception as exc:
            self._record(None, exc, self.manifest())
            raise
        self._record(report, None, manifest)
        return report
