"""The local retrieval index: SQLite WAL + FTS5 + float32 BLOB (default) or LanceDB (legacy).

Layout under `<vault>/.kg/index/` (not in git):
  vault.db        SQLite WAL database: tables `chunks` + `chunks_fts`, `artifacts` + `artifacts_fts`
  lancedb/        Legacy LanceDB database (read-compatible; migrate via `kg index migrate-sqlite`)
  manifest.json   backend, schema, model, granularity, per-file mtime / size / sha256, and
                  per-artifact content hash (`artifacts`, see `kg.retrieval.artifacts`)
  status.json     last attempt, last success, last error, counts (read by health checks)

`update()` only touches files whose mtime or size changed and whose content hash really
differs; `rebuild()` drops everything and indexes the whole vault. Both then sync the artifact
table with the state store's artifacts (only changed ones are embedded); an artifact failure is
reported in `errors` and does not undo the entry update. Both write status.json on
success and on failure, and failures raise, so a nightly run cannot fail silently.
"""

from __future__ import annotations

import json
import os
import shutil
import time
from dataclasses import asdict, dataclass, field
from datetime import datetime
from pathlib import Path
from typing import TYPE_CHECKING, Any

import numpy as np

from kg.retrieval import corpus, sqlite_store
from kg.retrieval.errors import IndexMissingError, RetrievalError
from kg.retrieval.text import add_terms, tokenize

if TYPE_CHECKING:
    from collections.abc import Callable

    from kg.retrieval.models import Embedder

TABLE = "chunks"
SCHEMA_VERSION = 2
BACKENDS = ("sqlite", "lancedb")


def default_backend() -> str:
    raw = os.environ.get("KG_INDEX_BACKEND", "sqlite").strip().lower()
    if raw not in BACKENDS:
        raise RetrievalError(
            f"未知的检索后端：{raw!r}", hint=f"KG_INDEX_BACKEND 仅支持 {', '.join(BACKENDS)}"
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


@dataclass
class MigrationReport:
    backend_from: str
    backend_to: str
    chunks: int
    artifacts: int
    vector_dim: int
    lancedb_bytes: int
    sqlite_bytes: int
    seconds: float
    pruned_lancedb: bool = False


def _extract_arrow_vectors(vec_col: Any) -> np.ndarray:
    if len(vec_col) == 0:
        return np.empty((0, 0), dtype="<f4")
    combined = vec_col.combine_chunks()
    list_size = getattr(combined.type, "list_size", None)
    if list_size is not None and hasattr(combined, "values"):
        flat = combined.values.to_numpy(zero_copy_only=False)
        return np.asarray(flat, dtype="<f4").reshape(len(combined), int(list_size))
    return np.asarray(vec_col.to_pylist(), dtype="<f4")


def _tree_bytes(path: Path) -> int:
    if not path.exists():
        return 0
    if path.is_file():
        return path.stat().st_size
    return sum(p.stat().st_size for p in path.rglob("*") if p.is_file())


def _sqlite_bytes(db_path: Path) -> int:
    return sum(
        p.stat().st_size
        for p in (db_path, Path(f"{db_path}-wal"), Path(f"{db_path}-shm"))
        if p.exists() and p.is_file()
    )


class Index:
    def __init__(
        self, vault: Path, root: Path | None = None, *, backend: str | None = None
    ) -> None:
        if backend is not None and backend not in BACKENDS:
            raise RetrievalError(
                f"未知的检索后端：{backend!r}", hint=f"仅支持 {', '.join(BACKENDS)}"
            )
        self.vault = vault
        self.root = root or index_root(vault)
        self._backend = backend
        self.manifest_path = self.root / "manifest.json"
        self.status_path = self.root / "status.json"
        self.sqlite_path = self.root / sqlite_store.SQLITE_FILENAME

    def resolved_backend(self, manifest: dict[str, Any] | None = None) -> str:
        """Backend for reading/updating an existing index (defaults to manifest, else sqlite)."""
        if self._backend is not None:
            return self._backend
        m = self.manifest() if manifest is None else manifest
        if m is not None:
            raw = str(m.get("backend") or "lancedb").strip().lower()
            if raw in BACKENDS:
                return raw
        return default_backend()

    # ── state files ────────────────────────────────────────────────────

    def manifest(self) -> dict[str, Any] | None:
        if not self.manifest_path.exists():
            return None
        return json.loads(self.manifest_path.read_text(encoding="utf-8"))

    def status(self) -> dict[str, Any]:
        if not self.status_path.exists():
            return {}
        return json.loads(self.status_path.read_text(encoding="utf-8"))

    def _record(self, report: UpdateReport | None, error: RetrievalError | Exception | None,
                manifest: dict[str, Any] | None) -> None:
        status = self.status()
        status["last_attempt"] = _now()
        if error is None and report is not None:
            # A good build also clears a stale mark left by the heal action (kg.plane.heal).
            status.update(ok=True, last_success=status["last_attempt"], error=None,
                          last_update=asdict(report), stale=False, since=None, reason="")
        else:
            status["ok"] = False
            status["error"] = (
                error.to_dict() if isinstance(error, RetrievalError)
                else {"code": "index_failed", "message": f"{type(error).__name__}: {error}"}
            )
        if manifest:
            status.update(
                backend=manifest.get("backend", "lancedb"),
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
            p for p, s in stamps.items()
            if p in files and (files[p]["mtime_ns"], files[p]["size"]) != (s.mtime_ns, s.size)
        ]
        deleted = [p for p in files if p not in stamps]
        return Pending(added, modified, deleted)

    # ── writing ────────────────────────────────────────────────────────

    def artifact_table(self) -> Any | None:
        from kg.retrieval import artifacts

        if self.resolved_backend() == "sqlite":
            if not self.sqlite_path.exists():
                return None
            if sqlite_store.count_rows(self.sqlite_path, artifacts.TABLE) == 0:
                return None
            return sqlite_store.SqliteTableView(self.sqlite_path, artifacts.TABLE)

        db = self._db()
        if artifacts.TABLE not in db.list_tables().tables:
            return None
        return db.open_table(artifacts.TABLE)

    def _sync_artifacts(
        self,
        embedder: Embedder,
        *,
        backend: str,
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
                if backend == "sqlite":
                    sqlite_store.clear_artifacts(self.sqlite_path)
                elif self._lancedb_artifact_table() is not None:
                    self._db().drop_table(artifacts.TABLE)
            report.artifacts = 0 if full else len(known)
            return {} if full else known
        try:
            if backend == "sqlite":
                if full:
                    sqlite_store.clear_artifacts(self.sqlite_path)
                    known = {}
                elif sqlite_store.count_rows(self.sqlite_path, artifacts.TABLE) == 0:
                    known = {}
                table: Any = None
            else:
                if full and self._lancedb_artifact_table() is not None:
                    self._db().drop_table(artifacts.TABLE)
                table = None if full else self._lancedb_artifact_table()
                if table is None:  # first artifact sync, rebuild, or the table went missing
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
            if backend == "sqlite":
                art_rows = artifacts.rows(todo, vectors) if todo else []
                if full:
                    sqlite_store.replace_artifacts(self.sqlite_path, art_rows)
                else:
                    sqlite_store.update_artifacts(self.sqlite_path, gone + changed, art_rows)
            else:
                if table is None:
                    table = self._db().create_table(
                        artifacts.TABLE, data=artifacts.rows(todo, vectors), mode="overwrite"
                    )
                else:
                    # Changed ids are deleted too, whatever the manifest says: never two copies.
                    stale = gone + changed
                    for i in range(0, len(stale), 200):
                        batch = ", ".join(
                            "'" + x.replace("'", "''") + "'" for x in stale[i : i + 200]
                        )
                        table.delete(f"entry_id IN ({batch})")
                    if todo:
                        table.add(artifacts.rows(todo, vectors))
                if table.count_rows():
                    from lancedb.index import FTS

                    table.create_index(
                        "tokens",
                        replace=True,
                        config=FTS(
                            base_tokenizer="whitespace",
                            lower_case=False,
                            stem=False,
                            remove_stop_words=False,
                            ascii_folding=False,
                            max_token_length=None,
                        ),
                    )
                    if not full:
                        table.optimize()
            for i in gone:
                known.pop(i, None)
            for i in changed:
                known[i] = {"sha": hashes[i], "file": by_id[i].file}
            report.chunks_written += len(todo)
        except Exception as exc:
            report.errors.append(f"工件：更新失败：{type(exc).__name__}: {exc}")
            # The table may be half written: keep the old hashes, so the next run redoes the
            # changed ids (they are deleted before they are added again).
            known = {} if full else dict((old or {}).get("artifacts") or {})
            if full:
                if backend == "sqlite":
                    sqlite_store.clear_artifacts(self.sqlite_path)
                elif self._lancedb_artifact_table() is not None:
                    self._db().drop_table(artifacts.TABLE)
        report.artifacts = len(known)
        return known

    def _db(self) -> Any:
        import lancedb

        return lancedb.connect(str(self.root / "lancedb"))

    def _lancedb_artifact_table(self) -> Any | None:
        from kg.retrieval import artifacts

        db = self._db()
        if artifacts.TABLE not in db.list_tables().tables:
            return None
        return db.open_table(artifacts.TABLE)

    def _lancedb_table(self) -> Any:
        db = self._db()
        if TABLE not in db.list_tables().tables:
            raise IndexMissingError("检索索引表不存在", hint="运行 kg index rebuild")
        return db.open_table(TABLE)

    def table(self) -> Any:
        if self.resolved_backend() == "sqlite":
            if (
                not self.sqlite_path.exists()
                or sqlite_store.count_rows(self.sqlite_path, TABLE) == 0
            ):
                raise IndexMissingError("检索索引表不存在", hint="运行 kg index rebuild")
            return sqlite_store.SqliteTableView(self.sqlite_path, TABLE)
        return self._lancedb_table()

    def migrate_to_sqlite(self, *, prune_lancedb: bool = False) -> MigrationReport:
        """Zero-reembed migration of an existing LanceDB index into `vault.db`."""
        from kg.retrieval import artifacts

        started = time.monotonic()
        manifest = self.manifest()
        if manifest is None:
            raise IndexMissingError("检索索引还没建，无法迁移", hint="运行 kg index rebuild")
        prev_backend = str(manifest.get("backend") or "lancedb").strip().lower()
        lancedb_dir = self.root / "lancedb"
        lancedb_bytes = _tree_bytes(lancedb_dir)

        if prev_backend == "sqlite" and self.sqlite_path.exists():
            chunk_count = sqlite_store.count_rows(self.sqlite_path, TABLE)
            art_count = sqlite_store.count_rows(self.sqlite_path, artifacts.TABLE)
            pruned = False
            if prune_lancedb and lancedb_dir.exists():
                shutil.rmtree(lancedb_dir)
                pruned = True
            return MigrationReport(
                backend_from="sqlite",
                backend_to="sqlite",
                chunks=chunk_count,
                artifacts=art_count,
                vector_dim=int(manifest.get("dim") or 0),
                lancedb_bytes=lancedb_bytes,
                sqlite_bytes=_sqlite_bytes(self.sqlite_path),
                seconds=round(time.monotonic() - started, 3),
                pruned_lancedb=pruned,
            )

        chunk_table = self._lancedb_table()
        arrow = chunk_table.to_arrow()
        vecs = _extract_arrow_vectors(arrow.column("vector"))
        meta_cols = [name for name in arrow.schema.names if name != "vector"]
        meta_rows = arrow.select(meta_cols).to_pylist()
        chunk_rows: list[dict[str, Any]] = []
        for idx_i, meta in enumerate(meta_rows):
            row = dict(meta)
            row["vector"] = vecs[idx_i]
            chunk_rows.append(row)

        art_rows: list[dict[str, Any]] = []
        art_table = self._lancedb_artifact_table()
        if art_table is not None and art_table.count_rows():
            art_arrow = art_table.to_arrow()
            art_vecs = _extract_arrow_vectors(art_arrow.column("vector"))
            art_meta_cols = [name for name in art_arrow.schema.names if name != "vector"]
            for idx_i, meta in enumerate(art_arrow.select(art_meta_cols).to_pylist()):
                row = dict(meta)
                row["vector"] = art_vecs[idx_i]
                art_rows.append(row)

        tmp_db = self.root / f"{sqlite_store.SQLITE_FILENAME}.migrating"
        for leftover in (tmp_db, Path(f"{tmp_db}-wal"), Path(f"{tmp_db}-shm")):
            if leftover.exists():
                leftover.unlink()

        chunk_count = sqlite_store.replace_chunks(tmp_db, chunk_rows)
        art_count = sqlite_store.replace_artifacts(tmp_db, art_rows) if art_rows else 0

        # Checkpoint and move atomically onto `vault.db`.
        for sidecar in (Path(f"{self.sqlite_path}-wal"), Path(f"{self.sqlite_path}-shm")):
            if sidecar.exists():
                sidecar.unlink()
        for sidecar in (Path(f"{tmp_db}-wal"), Path(f"{tmp_db}-shm")):
            if sidecar.exists():
                sidecar.unlink()
        tmp_db.replace(self.sqlite_path)

        new_manifest = dict(manifest)
        new_manifest["backend"] = "sqlite"
        new_manifest["schema"] = int(manifest.get("schema") or SCHEMA_VERSION)
        if vecs.ndim == 2 and vecs.shape[1] > 0:
            new_manifest["dim"] = int(vecs.shape[1])
        new_manifest["updated"] = _now()
        _write_json(self.manifest_path, new_manifest)

        status = self.status()
        status["backend"] = "sqlite"
        _write_json(self.status_path, status)

        pruned = False
        if prune_lancedb and lancedb_dir.exists():
            shutil.rmtree(lancedb_dir)
            pruned = True

        return MigrationReport(
            backend_from=prev_backend,
            backend_to="sqlite",
            chunks=chunk_count,
            artifacts=art_count,
            vector_dim=int(vecs.shape[1]) if vecs.ndim == 2 else int(manifest.get("dim") or 0),
            lancedb_bytes=lancedb_bytes,
            sqlite_bytes=_sqlite_bytes(self.sqlite_path),
            seconds=round(time.monotonic() - started, 3),
            pruned_lancedb=pruned,
        )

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
        chosen = backend or self._backend or default_backend()
        if chosen not in BACKENDS:
            raise RetrievalError(
                f"未知的检索后端：{chosen!r}", hint=f"仅支持 {', '.join(BACKENDS)}"
            )
        return self._run(
            embedder, granularity=granularity, backend=chosen, full=True, progress=progress
        )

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
        chosen = self.resolved_backend(manifest)
        return self._run(
            embedder, granularity=granularity, backend=chosen, full=False, progress=progress
        )

    def _run(
        self,
        embedder: Embedder,
        *,
        granularity: str,
        backend: str,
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

            terms = sorted(set((old or {}).get("terms", [])) | {t for e in entries for t in e.tags})
            add_terms(terms)
            chunks = [c for e in entries for c in corpus.chunks(e, granularity)]
            say(f"{len(entries)} 个条目 → {len(chunks)} 块，计算向量……")
            t0 = time.monotonic()
            vectors = embedder.documents([c.text for c in chunks]) if chunks else None
            report.embed_seconds = round(time.monotonic() - t0, 1)

            if backend == "sqlite":
                if full:
                    if not chunks:
                        raise RetrievalError("没有可索引的条目")
                    chunk_count = sqlite_store.replace_chunks(
                        self.sqlite_path, self._rows(chunks, vectors)
                    )
                else:
                    if not self.sqlite_path.exists():
                        raise IndexMissingError("检索索引表不存在", hint="运行 kg index rebuild")
                    new_rows = self._rows(chunks, vectors) if chunks else []
                    chunk_count = sqlite_store.update_chunks(self.sqlite_path, gone, new_rows)
            else:
                db = self._db()
                if full:
                    if not chunks:
                        raise RetrievalError("没有可索引的条目")
                    table = db.create_table(
                        TABLE, data=self._rows(chunks, vectors), mode="overwrite"
                    )
                else:
                    table = self._lancedb_table()
                    for i in range(0, len(gone), 200):
                        batch = ", ".join(
                            "'" + p.replace("'", "''") + "'" for p in gone[i : i + 200]
                        )
                        table.delete(f"path IN ({batch})")
                    if chunks:
                        table.add(self._rows(chunks, vectors))
                if full or todo or gone:
                    from lancedb.index import FTS

                    # Tokens are already jieba-cut and lower-cased: split on spaces, nothing else.
                    table.create_index(
                        "tokens",
                        replace=True,
                        config=FTS(
                            base_tokenizer="whitespace",
                            lower_case=False,
                            stem=False,
                            remove_stop_words=False,
                            ascii_folding=False,
                            max_token_length=None,
                        ),
                    )
                    if not full:
                        table.optimize()
                chunk_count = table.count_rows()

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
            art_manifest = self._sync_artifacts(
                embedder, backend=backend, full=full, old=old, report=report, say=say
            )
            manifest = {
                "backend": backend,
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
