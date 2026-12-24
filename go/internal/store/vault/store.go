package vault

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
)

// Frozen DDL matching kg/retrieval/sqlite_store.py + Stage 0 Wave 2 `entry_links`.
var schemaStatements = []string{
	`CREATE TABLE IF NOT EXISTS chunks (
		chunk_id TEXT PRIMARY KEY,
		entry_id TEXT NOT NULL,
		path TEXT NOT NULL,
		title TEXT NOT NULL,
		heading TEXT NOT NULL DEFAULT '',
		type TEXT NOT NULL DEFAULT '',
		domain TEXT NOT NULL DEFAULT '[]',
		status TEXT NOT NULL DEFAULT '',
		confidence REAL NOT NULL DEFAULT -1.0,
		scope TEXT NOT NULL DEFAULT 'personal',
		supersedes TEXT NOT NULL DEFAULT '',
		source_date TEXT NOT NULL DEFAULT '',
		board_dir TEXT NOT NULL DEFAULT '',
		body TEXT NOT NULL DEFAULT '',
		text TEXT NOT NULL DEFAULT '',
		tokens TEXT NOT NULL DEFAULT '',
		vector BLOB NOT NULL,
		vector_dim INTEGER NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_chunks_status_scope_board ON chunks(status, scope, board_dir)`,
	`CREATE INDEX IF NOT EXISTS idx_chunks_type ON chunks(type)`,
	`CREATE INDEX IF NOT EXISTS idx_chunks_entry_id ON chunks(entry_id)`,
	`CREATE INDEX IF NOT EXISTS idx_chunks_path ON chunks(path)`,
	`CREATE VIRTUAL TABLE IF NOT EXISTS chunks_fts USING fts5(
		tokens,
		content='chunks',
		content_rowid='rowid',
		tokenize='unicode61'
	)`,
	`CREATE TRIGGER IF NOT EXISTS chunks_ai AFTER INSERT ON chunks BEGIN
		INSERT INTO chunks_fts(rowid, tokens) VALUES (new.rowid, new.tokens);
	END`,
	`CREATE TRIGGER IF NOT EXISTS chunks_ad AFTER DELETE ON chunks BEGIN
		INSERT INTO chunks_fts(chunks_fts, rowid, tokens) VALUES ('delete', old.rowid, old.tokens);
	END`,
	`CREATE TRIGGER IF NOT EXISTS chunks_au AFTER UPDATE ON chunks BEGIN
		INSERT INTO chunks_fts(chunks_fts, rowid, tokens) VALUES ('delete', old.rowid, old.tokens);
		INSERT INTO chunks_fts(rowid, tokens) VALUES (new.rowid, new.tokens);
	END`,
	`CREATE TABLE IF NOT EXISTS artifacts (
		chunk_id TEXT PRIMARY KEY,
		entry_id TEXT NOT NULL,
		path TEXT NOT NULL,
		title TEXT NOT NULL,
		heading TEXT NOT NULL DEFAULT '',
		type TEXT NOT NULL DEFAULT 'artifact',
		body TEXT NOT NULL DEFAULT '',
		text TEXT NOT NULL DEFAULT '',
		tokens TEXT NOT NULL DEFAULT '',
		url TEXT NOT NULL DEFAULT '',
		source TEXT NOT NULL DEFAULT '',
		project TEXT NOT NULL DEFAULT '',
		sensitive INTEGER NOT NULL DEFAULT 0,
		vector BLOB NOT NULL,
		vector_dim INTEGER NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_artifacts_entry_id ON artifacts(entry_id)`,
	`CREATE VIRTUAL TABLE IF NOT EXISTS artifacts_fts USING fts5(
		tokens,
		content='artifacts',
		content_rowid='rowid',
		tokenize='unicode61'
	)`,
	`CREATE TRIGGER IF NOT EXISTS artifacts_ai AFTER INSERT ON artifacts BEGIN
		INSERT INTO artifacts_fts(rowid, tokens) VALUES (new.rowid, new.tokens);
	END`,
	`CREATE TRIGGER IF NOT EXISTS artifacts_ad AFTER DELETE ON artifacts BEGIN
		INSERT INTO artifacts_fts(artifacts_fts, rowid, tokens) VALUES ('delete', old.rowid, old.tokens);
	END`,
	`CREATE TRIGGER IF NOT EXISTS artifacts_au AFTER UPDATE ON artifacts BEGIN
		INSERT INTO artifacts_fts(artifacts_fts, rowid, tokens) VALUES ('delete', old.rowid, old.tokens);
		INSERT INTO artifacts_fts(rowid, tokens) VALUES (new.rowid, new.tokens);
	END`,
	`CREATE TABLE IF NOT EXISTS entry_links (
		src  TEXT NOT NULL,
		dst  TEXT NOT NULL,
		kind TEXT NOT NULL DEFAULT 'wikilink',
		PRIMARY KEY (src, dst, kind)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_entry_links_dst ON entry_links(dst)`,
}

// Chunk mirrors a row in `vault.db::chunks` (Retrieval Schema v2).
type Chunk struct {
	ChunkID    string    `json:"chunk_id"`
	EntryID    string    `json:"entry_id"`
	Path       string    `json:"path"`
	Title      string    `json:"title"`
	Heading    string    `json:"heading"`
	Type       string    `json:"type"`
	Domain     []string  `json:"domain"`
	Status     string    `json:"status"`
	Confidence float64   `json:"confidence"`
	Scope      string    `json:"scope"`
	Supersedes string    `json:"supersedes"`
	SourceDate string    `json:"source_date"`
	BoardDir   string    `json:"board_dir"`
	Body       string    `json:"body"`
	Text       string    `json:"text"`
	Tokens     string    `json:"tokens"`
	Vector     []float32 `json:"-"`
	VectorDim  int       `json:"vector_dim"`
}

// ArtifactChunk mirrors a row in `vault.db::artifacts`.
type ArtifactChunk struct {
	ChunkID   string    `json:"chunk_id"`
	EntryID   string    `json:"entry_id"`
	Path      string    `json:"path"`
	Title     string    `json:"title"`
	Heading   string    `json:"heading"`
	Type      string    `json:"type"`
	Body      string    `json:"body"`
	Text      string    `json:"text"`
	Tokens    string    `json:"tokens"`
	URL       string    `json:"url"`
	Source    string    `json:"source"`
	Project   string    `json:"project"`
	Sensitive bool      `json:"sensitive"`
	Vector    []float32 `json:"-"`
	VectorDim int       `json:"vector_dim"`
}

// EntryLink mirrors a row in the frozen `vault.db::entry_links` table.
type EntryLink struct {
	Src  string `json:"src"`
	Dst  string `json:"dst"`
	Kind string `json:"kind"` // default "wikilink"; also "related"
}

// BM25Hit pairs a chunk_id with its positive higher-is-better BM25 score.
type BM25Hit struct {
	ChunkID string  `json:"chunk_id"`
	Score   float64 `json:"score"`
}

// ScoredChunk pairs a Chunk with a similarity/retrieval score.
type ScoredChunk struct {
	Chunk Chunk   `json:"chunk"`
	Score float64 `json:"score"`
}

// ChunkFilter optionally constrains vector/BM25 chunk queries.
type ChunkFilter struct {
	BoardDirs       []string
	Type            string
	Scope           string
	IncludeInactive bool
}

// SchemaInfo describes the tables detected in an opened vault.db via introspection.
type SchemaInfo struct {
	HasChunks     bool
	HasChunksFTS  bool
	HasArtifacts  bool
	HasArtFTS     bool
	HasEntryLinks bool
}

// Store provides schema-introspection-safe read/write access to `.kg/index/vault.db`.
type Store struct {
	db       *sql.DB
	readOnly bool
	schema   SchemaInfo
}

// Open opens (or initializes) vault.db in WAL read-write mode, preserving any
// existing Python-built tables and adding `entry_links` non-destructively.
func Open(ctx context.Context, path string) (*Store, error) {
	db, err := core.OpenRW(ctx, path)
	if err != nil {
		return nil, err
	}
	s := &Store{db: db, readOnly: false}
	if err := s.ensureSchema(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	info, err := introspectSchema(ctx, db)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	s.schema = info
	return s, nil
}

// OpenReadOnly opens an existing vault.db strictly read-only (`mode=ro`, `query_only=ON`).
// It inspects sqlite_master without running any DDL so it safely reads pre-Wave-2
// databases that do not yet contain `entry_links` or `artifacts`.
func OpenReadOnly(ctx context.Context, path string) (*Store, error) {
	db, err := core.OpenRO(ctx, path)
	if err != nil {
		return nil, err
	}
	info, err := introspectSchema(ctx, db)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Store{db: db, readOnly: true, schema: info}, nil
}

// Close closes the database handle.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// DB exposes the underlying *sql.DB handle.
func (s *Store) DB() *sql.DB { return s.db }

// Schema returns the introspected table inventory of this vault.db.
func (s *Store) Schema() SchemaInfo { return s.schema }

func introspectSchema(ctx context.Context, db *sql.DB) (SchemaInfo, error) {
	var info SchemaInfo
	var err error
	if info.HasChunks, err = core.TableExists(ctx, db, "chunks"); err != nil {
		return info, err
	}
	if info.HasChunksFTS, err = core.TableExists(ctx, db, "chunks_fts"); err != nil {
		return info, err
	}
	if info.HasArtifacts, err = core.TableExists(ctx, db, "artifacts"); err != nil {
		return info, err
	}
	if info.HasArtFTS, err = core.TableExists(ctx, db, "artifacts_fts"); err != nil {
		return info, err
	}
	if info.HasEntryLinks, err = core.TableExists(ctx, db, "entry_links"); err != nil {
		return info, err
	}
	return info, nil
}

func (s *Store) ensureSchema(ctx context.Context) error {
	// Verify any existing `chunks` table has expected core columns before touching it.
	if exists, err := core.TableExists(ctx, s.db, "chunks"); err != nil {
		return err
	} else if exists {
		cols, err := core.TableColumns(ctx, s.db, "chunks")
		if err != nil {
			return err
		}
		for _, required := range []string{"chunk_id", "entry_id", "path", "title", "tokens", "vector", "vector_dim"} {
			if !cols[required] {
				return fmt.Errorf("existing vault.db chunks table missing required column %q", required)
			}
		}
	}

	for _, stmt := range schemaStatements {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("ensure vault schema: %w", err)
		}
	}
	return nil
}

// ── Chunks ────────────────────────────────────────────────────────────────────

func insertChunksConn(ctx context.Context, conn *sql.Conn, rows []Chunk) error {
	if len(rows) == 0 {
		return nil
	}
	// Deduplicate by chunk_id (last-wins), matching kg/retrieval/sqlite_store.py.
	order := make([]string, 0, len(rows))
	dedup := make(map[string]Chunk, len(rows))
	for _, r := range rows {
		if _, ok := dedup[r.ChunkID]; !ok {
			order = append(order, r.ChunkID)
		}
		dedup[r.ChunkID] = r
	}

	stmt, err := conn.PrepareContext(ctx, `
		INSERT OR REPLACE INTO chunks (
			chunk_id, entry_id, path, title, heading, type, domain, status,
			confidence, scope, supersedes, source_date, board_dir,
			body, text, tokens, vector, vector_dim
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for _, id := range order {
		c := dedup[id]
		blob, err := core.EncodeVector(c.Vector)
		if err != nil {
			return fmt.Errorf("encode chunk %q vector: %w", c.ChunkID, err)
		}
		domains := c.Domain
		if domains == nil {
			domains = []string{}
		}
		domainJSON, err := json.Marshal(domains)
		if err != nil {
			return err
		}
		scope := c.Scope
		if scope == "" {
			scope = "personal"
		}
		boardDir := c.BoardDir
		if boardDir == "" {
			boardDir, _, _ = strings.Cut(c.Path, "/")
		}
		_, err = stmt.ExecContext(
			ctx,
			c.ChunkID, c.EntryID, c.Path, c.Title, c.Heading, c.Type,
			string(domainJSON), c.Status, c.Confidence, scope, c.Supersedes,
			c.SourceDate, boardDir, c.Body, c.Text, c.Tokens,
			blob, len(c.Vector),
		)
		if err != nil {
			return err
		}
	}
	return nil
}

// ReplaceChunks atomically replaces all rows in `chunks` and returns the new row count.
func (s *Store) ReplaceChunks(ctx context.Context, rows []Chunk) (int, error) {
	if s.readOnly {
		return 0, errors.New("vault store opened read-only")
	}
	var count int
	err := core.WithImmediateTx(ctx, s.db, func(ctx context.Context, conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, "DELETE FROM chunks"); err != nil {
			return err
		}
		if err := insertChunksConn(ctx, conn, rows); err != nil {
			return err
		}
		return conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM chunks").Scan(&count)
	})
	return count, err
}

// UpdateChunks atomically deletes chunks for deletePaths and upserts newRows.
func (s *Store) UpdateChunks(ctx context.Context, deletePaths []string, newRows []Chunk) (int, error) {
	if s.readOnly {
		return 0, errors.New("vault store opened read-only")
	}
	var count int
	err := core.WithImmediateTx(ctx, s.db, func(ctx context.Context, conn *sql.Conn) error {
		for i := 0; i < len(deletePaths); i += 200 {
			end := i + 200
			if end > len(deletePaths) {
				end = len(deletePaths)
			}
			batch := deletePaths[i:end]
			ph := strings.Repeat("?,", len(batch))
			ph = ph[:len(ph)-1]
			args := make([]any, len(batch))
			for idx, p := range batch {
				args[idx] = p
			}
			if _, err := conn.ExecContext(ctx, "DELETE FROM chunks WHERE path IN ("+ph+")", args...); err != nil {
				return err
			}
		}
		if err := insertChunksConn(ctx, conn, newRows); err != nil {
			return err
		}
		return conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM chunks").Scan(&count)
	})
	return count, err
}

// CountChunks returns the row count of `chunks` (0 if the table does not exist).
func (s *Store) CountChunks(ctx context.Context) (int, error) {
	if !s.schema.HasChunks {
		return 0, nil
	}
	var n int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM chunks").Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// LoadChunksWithVectors reads all rows from `chunks` in rowid order, decoding float32 vectors.
func (s *Store) LoadChunksWithVectors(ctx context.Context) ([]Chunk, error) {
	if !s.schema.HasChunks {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT chunk_id, entry_id, path, title, heading, type, domain, status,
		       confidence, scope, supersedes, source_date, board_dir,
		       body, text, tokens, vector, vector_dim
		FROM chunks ORDER BY rowid ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Chunk
	for rows.Next() {
		var (
			c          Chunk
			rawDomain  string
			vectorBlob []byte
		)
		if err := rows.Scan(
			&c.ChunkID, &c.EntryID, &c.Path, &c.Title, &c.Heading, &c.Type,
			&rawDomain, &c.Status, &c.Confidence, &c.Scope, &c.Supersedes,
			&c.SourceDate, &c.BoardDir, &c.Body, &c.Text, &c.Tokens,
			&vectorBlob, &c.VectorDim,
		); err != nil {
			return nil, err
		}
		c.Domain = decodeDomainJSON(rawDomain)
		if c.Scope == "" {
			c.Scope = "personal"
		}
		if c.BoardDir == "" {
			c.BoardDir, _, _ = strings.Cut(c.Path, "/")
		}
		vec, err := core.DecodeVectorDim(vectorBlob, c.VectorDim)
		if err != nil {
			return nil, fmt.Errorf("decode chunk %q vector: %w", c.ChunkID, err)
		}
		c.Vector = vec
		out = append(out, c)
	}
	return out, rows.Err()
}

func decodeDomainJSON(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	var list []string
	if err := json.Unmarshal([]byte(trimmed), &list); err == nil {
		return list
	}
	var single string
	if err := json.Unmarshal([]byte(trimmed), &single); err == nil && single != "" {
		return []string{single}
	}
	return []string{trimmed}
}

// BM25Chunks runs FTS5 BM25 search over `chunks_fts`, returning positive higher-is-better scores.
func (s *Store) BM25Chunks(ctx context.Context, tokens []string, limit int, filter ChunkFilter) ([]BM25Hit, error) {
	if !s.schema.HasChunks || !s.schema.HasChunksFTS || limit <= 0 {
		return nil, nil
	}
	ftsQuery := core.BuildFTSQuery(tokens)
	if ftsQuery == "" {
		return nil, nil
	}

	where := []string{"chunks_fts MATCH ?"}
	args := []any{ftsQuery}

	if !filter.IncludeInactive {
		where = append(where, "c.status NOT IN ('superseded', 'outdated')")
	}
	if filter.Scope != "" {
		where = append(where, "c.scope = ?")
		args = append(args, filter.Scope)
	}
	if filter.Type != "" {
		where = append(where, "c.type = ?")
		args = append(args, filter.Type)
	}
	if len(filter.BoardDirs) > 0 {
		ph := strings.Repeat("?,", len(filter.BoardDirs))
		ph = ph[:len(ph)-1]
		where = append(where, "c.board_dir IN ("+ph+")")
		for _, d := range filter.BoardDirs {
			args = append(args, d)
		}
	}
	args = append(args, limit)

	query := fmt.Sprintf(`
		SELECT c.chunk_id, bm25(chunks_fts) AS rank
		FROM chunks_fts
		JOIN chunks c ON chunks_fts.rowid = c.rowid
		WHERE %s
		ORDER BY rank ASC, c.rowid ASC
		LIMIT ?
	`, strings.Join(where, " AND "))

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var hits []BM25Hit
	for rows.Next() {
		var h BM25Hit
		var rank float64
		if err := rows.Scan(&h.ChunkID, &rank); err != nil {
			return nil, err
		}
		h.Score = -rank
		hits = append(hits, h)
	}
	return hits, rows.Err()
}

// VectorSearchChunks computes exact cosine similarity over chunks matching filter.
func (s *Store) VectorSearchChunks(ctx context.Context, queryVec []float32, topK int, filter ChunkFilter) ([]ScoredChunk, error) {
	if len(queryVec) == 0 || topK <= 0 || !s.schema.HasChunks {
		return nil, nil
	}
	chunks, err := s.LoadChunksWithVectors(ctx)
	if err != nil {
		return nil, err
	}
	qNorm := core.Normalize(queryVec)

	boardSet := make(map[string]struct{}, len(filter.BoardDirs))
	for _, d := range filter.BoardDirs {
		boardSet[d] = struct{}{}
	}

	var scored []ScoredChunk
	for _, c := range chunks {
		if !filter.IncludeInactive && (c.Status == "superseded" || c.Status == "outdated") {
			continue
		}
		if filter.Scope != "" && c.Scope != filter.Scope {
			continue
		}
		if filter.Type != "" && c.Type != filter.Type {
			continue
		}
		if len(boardSet) > 0 {
			if _, ok := boardSet[c.BoardDir]; !ok {
				continue
			}
		}
		if len(c.Vector) != len(qNorm) {
			continue
		}
		sim := core.CosineSimilarity(qNorm, c.Vector)
		scored = append(scored, ScoredChunk{Chunk: c, Score: sim})
	}

	sort.SliceStable(scored, func(i, j int) bool {
		if scored[i].Score != scored[j].Score {
			return scored[i].Score > scored[j].Score
		}
		return scored[i].Chunk.ChunkID < scored[j].Chunk.ChunkID
	})
	if len(scored) > topK {
		scored = scored[:topK]
	}
	return scored, nil
}

// ── Artifacts ─────────────────────────────────────────────────────────────────

func insertArtifactsConn(ctx context.Context, conn *sql.Conn, rows []ArtifactChunk) error {
	if len(rows) == 0 {
		return nil
	}
	order := make([]string, 0, len(rows))
	dedup := make(map[string]ArtifactChunk, len(rows))
	for _, r := range rows {
		if _, ok := dedup[r.ChunkID]; !ok {
			order = append(order, r.ChunkID)
		}
		dedup[r.ChunkID] = r
	}

	stmt, err := conn.PrepareContext(ctx, `
		INSERT OR REPLACE INTO artifacts (
			chunk_id, entry_id, path, title, heading, type,
			body, text, tokens, url, source, project, sensitive, vector, vector_dim
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for _, id := range order {
		a := dedup[id]
		blob, err := core.EncodeVector(a.Vector)
		if err != nil {
			return fmt.Errorf("encode artifact %q vector: %w", a.ChunkID, err)
		}
		typ := a.Type
		if typ == "" {
			typ = "artifact"
		}
		sens := 0
		if a.Sensitive {
			sens = 1
		}
		_, err = stmt.ExecContext(
			ctx,
			a.ChunkID, a.EntryID, a.Path, a.Title, a.Heading, typ,
			a.Body, a.Text, a.Tokens, a.URL, a.Source, a.Project, sens,
			blob, len(a.Vector),
		)
		if err != nil {
			return err
		}
	}
	return nil
}

// ReplaceArtifacts atomically replaces all rows in `artifacts`.
func (s *Store) ReplaceArtifacts(ctx context.Context, rows []ArtifactChunk) (int, error) {
	if s.readOnly {
		return 0, errors.New("vault store opened read-only")
	}
	var count int
	err := core.WithImmediateTx(ctx, s.db, func(ctx context.Context, conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, "DELETE FROM artifacts"); err != nil {
			return err
		}
		if err := insertArtifactsConn(ctx, conn, rows); err != nil {
			return err
		}
		return conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM artifacts").Scan(&count)
	})
	return count, err
}

// CountArtifacts returns the row count of `artifacts` (0 if absent).
func (s *Store) CountArtifacts(ctx context.Context) (int, error) {
	if !s.schema.HasArtifacts {
		return 0, nil
	}
	var n int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM artifacts").Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// LoadArtifactsWithVectors reads all rows from `artifacts` with decoded float32 vectors.
func (s *Store) LoadArtifactsWithVectors(ctx context.Context) ([]ArtifactChunk, error) {
	if !s.schema.HasArtifacts {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT chunk_id, entry_id, path, title, heading, type,
		       body, text, tokens, url, source, project, sensitive, vector, vector_dim
		FROM artifacts ORDER BY rowid ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []ArtifactChunk
	for rows.Next() {
		var (
			a          ArtifactChunk
			sens       int
			vectorBlob []byte
		)
		if err := rows.Scan(
			&a.ChunkID, &a.EntryID, &a.Path, &a.Title, &a.Heading, &a.Type,
			&a.Body, &a.Text, &a.Tokens, &a.URL, &a.Source, &a.Project, &sens,
			&vectorBlob, &a.VectorDim,
		); err != nil {
			return nil, err
		}
		a.Sensitive = sens != 0
		vec, err := core.DecodeVectorDim(vectorBlob, a.VectorDim)
		if err != nil {
			return nil, fmt.Errorf("decode artifact %q vector: %w", a.ChunkID, err)
		}
		a.Vector = vec
		out = append(out, a)
	}
	return out, rows.Err()
}

// BM25Artifacts runs FTS5 BM25 search over `artifacts_fts`.
func (s *Store) BM25Artifacts(ctx context.Context, tokens []string, limit int) ([]BM25Hit, error) {
	if !s.schema.HasArtifacts || !s.schema.HasArtFTS || limit <= 0 {
		return nil, nil
	}
	ftsQuery := core.BuildFTSQuery(tokens)
	if ftsQuery == "" {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT a.chunk_id, bm25(artifacts_fts) AS rank
		FROM artifacts_fts
		JOIN artifacts a ON artifacts_fts.rowid = a.rowid
		WHERE artifacts_fts MATCH ?
		ORDER BY rank ASC, a.rowid ASC
		LIMIT ?
	`, ftsQuery, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var hits []BM25Hit
	for rows.Next() {
		var h BM25Hit
		var rank float64
		if err := rows.Scan(&h.ChunkID, &rank); err != nil {
			return nil, err
		}
		h.Score = -rank
		hits = append(hits, h)
	}
	return hits, rows.Err()
}

// ── Entry Link Graph (`entry_links`, shared with Python Wave 2) ───────────────

func normalizeLinkKind(kind string) string {
	k := strings.TrimSpace(kind)
	if k == "" {
		return "wikilink"
	}
	return k
}

// ReplaceEntryLinks atomically replaces the entire `entry_links` graph table.
func (s *Store) ReplaceEntryLinks(ctx context.Context, links []EntryLink) (int, error) {
	if s.readOnly {
		return 0, errors.New("vault store opened read-only")
	}
	var count int
	err := core.WithImmediateTx(ctx, s.db, func(ctx context.Context, conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, "DELETE FROM entry_links"); err != nil {
			return err
		}
		stmt, err := conn.PrepareContext(
			ctx,
			"INSERT OR IGNORE INTO entry_links(src, dst, kind) VALUES (?, ?, ?)",
		)
		if err != nil {
			return err
		}
		defer stmt.Close()

		for _, l := range links {
			if l.Src == "" || l.Dst == "" {
				continue
			}
			if _, err := stmt.ExecContext(ctx, l.Src, l.Dst, normalizeLinkKind(l.Kind)); err != nil {
				return err
			}
		}
		return conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM entry_links").Scan(&count)
	})
	return count, err
}

// UpdateEntryLinksForSrc atomically replaces all outgoing links for a single src entry.
func (s *Store) UpdateEntryLinksForSrc(ctx context.Context, src string, links []EntryLink) error {
	if s.readOnly {
		return errors.New("vault store opened read-only")
	}
	return core.WithImmediateTx(ctx, s.db, func(ctx context.Context, conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, "DELETE FROM entry_links WHERE src = ?", src); err != nil {
			return err
		}
		stmt, err := conn.PrepareContext(
			ctx,
			"INSERT OR IGNORE INTO entry_links(src, dst, kind) VALUES (?, ?, ?)",
		)
		if err != nil {
			return err
		}
		defer stmt.Close()

		for _, l := range links {
			dst := strings.TrimSpace(l.Dst)
			if dst == "" {
				continue
			}
			if _, err := stmt.ExecContext(ctx, src, dst, normalizeLinkKind(l.Kind)); err != nil {
				return err
			}
		}
		return nil
	})
}

// DeleteEntryLinksBySrc removes all outgoing links for the specified src entries.
func (s *Store) DeleteEntryLinksBySrc(ctx context.Context, srcs []string) error {
	if s.readOnly {
		return errors.New("vault store opened read-only")
	}
	if len(srcs) == 0 {
		return nil
	}
	return core.WithImmediateTx(ctx, s.db, func(ctx context.Context, conn *sql.Conn) error {
		for i := 0; i < len(srcs); i += 200 {
			end := i + 200
			if end > len(srcs) {
				end = len(srcs)
			}
			batch := srcs[i:end]
			ph := strings.Repeat("?,", len(batch))
			ph = ph[:len(ph)-1]
			args := make([]any, len(batch))
			for idx, src := range batch {
				args[idx] = src
			}
			if _, err := conn.ExecContext(ctx, "DELETE FROM entry_links WHERE src IN ("+ph+")", args...); err != nil {
				return err
			}
		}
		return nil
	})
}

// OutgoingLinks returns all links originating from src (returns nil safely when
// `entry_links` does not exist yet on an older read-only vault.db).
func (s *Store) OutgoingLinks(ctx context.Context, src string) ([]EntryLink, error) {
	if !s.schema.HasEntryLinks {
		return nil, nil
	}
	rows, err := s.db.QueryContext(
		ctx,
		"SELECT src, dst, kind FROM entry_links WHERE src = ? ORDER BY dst ASC, kind ASC",
		src,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanEntryLinks(rows)
}

// IncomingLinks returns all backlinks pointing to dst using `idx_entry_links_dst`.
func (s *Store) IncomingLinks(ctx context.Context, dst string) ([]EntryLink, error) {
	if !s.schema.HasEntryLinks {
		return nil, nil
	}
	rows, err := s.db.QueryContext(
		ctx,
		"SELECT src, dst, kind FROM entry_links WHERE dst = ? ORDER BY src ASC, kind ASC",
		dst,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanEntryLinks(rows)
}

// AllLinks returns all edges in `entry_links`.
func (s *Store) AllLinks(ctx context.Context) ([]EntryLink, error) {
	if !s.schema.HasEntryLinks {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, "SELECT src, dst, kind FROM entry_links ORDER BY src ASC, dst ASC, kind ASC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanEntryLinks(rows)
}

func scanEntryLinks(rows *sql.Rows) ([]EntryLink, error) {
	var out []EntryLink
	for rows.Next() {
		var l EntryLink
		if err := rows.Scan(&l.Src, &l.Dst, &l.Kind); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}
