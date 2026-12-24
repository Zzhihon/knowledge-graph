package memory

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
)

// Parity constants matching kg/memory/model.py and kg/memory/store.py.
const (
	SchemaVersion            = 3
	MaxContentChars          = 600
	DefaultReversibleTTLDays = 30
	TombstoneCosineThreshold = 0.90
)

// Sentinel domain errors matching kg/memory/model.py.
var (
	ErrBoundaryViolation   = errors.New("boundary violation")
	ErrSensitiveContent    = errors.New("sensitive content")
	ErrIdempotencyConflict = errors.New("idempotency conflict")
	ErrVersionConflict     = errors.New("version conflict")
	ErrTombstoneBlocked    = errors.New("tombstone blocked")
	ErrNotFound            = errors.New("memory not found")
)

var (
	validMemoryKinds = map[string]struct{}{"preference": {}, "rule": {}, "fact": {}}
	validSourceKinds = map[string]struct{}{"user_explicit": {}, "user_claimed": {}, "imported": {}, "extracted": {}}
	validStatuses    = map[string]struct{}{
		"candidate": {}, "active": {}, "disputed": {},
		"suppressed": {}, "superseded": {}, "tombstoned": {},
	}
	validTiers         = map[string]struct{}{"L0": {}, "L1": {}}
	validJobTypes      = map[string]struct{}{"ingest_proposals": {}, "index_digests": {}, "flag_stale": {}, "dream": {}}
	validProposalRoles = map[string]struct{}{"user": {}, "assistant": {}, "tool": {}, "system": {}}
)

// DefaultReviewDays matches kg/memory/model.py::DEFAULT_REVIEW_DAYS.
var DefaultReviewDays = map[string]int{
	"fact":       30,
	"preference": 180,
	"rule":       365,
}

// Exact migrations 1..3 matching kg/memory/store.py::_MIGRATIONS.
var migrations = [][]string{
	{
		`CREATE TABLE memory_item (
			id TEXT PRIMARY KEY,
			lineage_id TEXT NOT NULL,
			version INTEGER NOT NULL DEFAULT 1,
			kind TEXT NOT NULL CHECK (kind IN ('preference', 'rule', 'fact')),
			content TEXT NOT NULL CHECK (length(content) <= 600),
			canonical_key TEXT,
			boundary TEXT NOT NULL,
			scope TEXT NOT NULL,
			source_kind TEXT NOT NULL CHECK (source_kind IN ('user_explicit', 'user_claimed', 'imported', 'extracted')),
			status TEXT NOT NULL CHECK (status IN ('candidate', 'active', 'disputed', 'suppressed', 'superseded', 'tombstoned')),
			tier TEXT NOT NULL DEFAULT 'L1' CHECK (tier IN ('L0', 'L1')),
			pinned INTEGER NOT NULL DEFAULT 0,
			evidence_ref TEXT,
			valid_from TEXT,
			valid_until TEXT,
			review_after INTEGER,
			created_at INTEGER NOT NULL,
			confirmed_at INTEGER,
			superseded_at INTEGER,
			superseded_by TEXT,
			restorable_until INTEGER,
			idempotency_key TEXT UNIQUE,
			request_hash TEXT,
			content_sha TEXT NOT NULL,
			tokens TEXT NOT NULL DEFAULT '',
			embedding BLOB,
			embedding_dim INTEGER,
			embedding_model TEXT
		)`,
		`CREATE INDEX idx_memory_item_boundary_status_tier ON memory_item(boundary, status, tier)`,
		`CREATE INDEX idx_memory_item_lineage_version ON memory_item(lineage_id, version)`,
		`CREATE INDEX idx_memory_item_boundary_key ON memory_item(boundary, canonical_key)`,
		`CREATE INDEX idx_memory_item_boundary_sha ON memory_item(boundary, content_sha)`,
		`CREATE VIRTUAL TABLE memory_fts USING fts5(
			tokens,
			canonical_key,
			scope,
			content='memory_item',
			content_rowid='rowid'
		)`,
		`CREATE TRIGGER memory_item_ai AFTER INSERT ON memory_item BEGIN
			INSERT INTO memory_fts(rowid, tokens, canonical_key, scope)
			VALUES (new.rowid, new.tokens, new.canonical_key, new.scope);
		END`,
		`CREATE TRIGGER memory_item_ad AFTER DELETE ON memory_item BEGIN
			INSERT INTO memory_fts(memory_fts, rowid, tokens, canonical_key, scope)
			VALUES ('delete', old.rowid, old.tokens, old.canonical_key, old.scope);
		END`,
		`CREATE TRIGGER memory_item_au AFTER UPDATE ON memory_item BEGIN
			INSERT INTO memory_fts(memory_fts, rowid, tokens, canonical_key, scope)
			VALUES ('delete', old.rowid, old.tokens, old.canonical_key, old.scope);
			INSERT INTO memory_fts(rowid, tokens, canonical_key, scope)
			VALUES (new.rowid, new.tokens, new.canonical_key, new.scope);
		END`,
		`CREATE TABLE memory_origin (
			id INTEGER PRIMARY KEY,
			memory_id TEXT NOT NULL REFERENCES memory_item(id) ON DELETE CASCADE,
			source TEXT NOT NULL,
			session_id TEXT NOT NULL DEFAULT '',
			locator TEXT NOT NULL DEFAULT '',
			role TEXT NOT NULL DEFAULT 'user',
			quote_sha TEXT NOT NULL DEFAULT '',
			verified INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL
		)`,
		`CREATE INDEX idx_memory_origin_lookup ON memory_origin(source, session_id, locator)`,
		`CREATE INDEX idx_memory_origin_memory ON memory_origin(memory_id)`,
		`CREATE TABLE memory_tombstone (
			id INTEGER PRIMARY KEY,
			lineage_id TEXT NOT NULL,
			memory_id TEXT NOT NULL,
			boundary TEXT NOT NULL,
			canonical_key TEXT,
			content_sha TEXT NOT NULL,
			embedding BLOB,
			embedding_dim INTEGER,
			excluded_origins TEXT NOT NULL DEFAULT '[]',
			reason TEXT NOT NULL DEFAULT '',
			hard INTEGER NOT NULL DEFAULT 0,
			restorable_until INTEGER,
			active INTEGER NOT NULL DEFAULT 1,
			created_at INTEGER NOT NULL
		)`,
		`CREATE INDEX idx_memory_tombstone_key ON memory_tombstone(boundary, canonical_key)`,
		`CREATE INDEX idx_memory_tombstone_sha ON memory_tombstone(boundary, content_sha)`,
		`CREATE INDEX idx_memory_tombstone_lineage ON memory_tombstone(lineage_id)`,
		`CREATE TABLE memory_event (
			id INTEGER PRIMARY KEY,
			ts INTEGER NOT NULL,
			actor TEXT NOT NULL,
			action TEXT NOT NULL,
			memory_id TEXT,
			lineage_id TEXT,
			boundary TEXT,
			detail TEXT NOT NULL DEFAULT '{}'
		)`,
		`CREATE INDEX idx_memory_event_ts ON memory_event(ts DESC, id DESC)`,
	},
	{
		`CREATE TABLE memory_job (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			job_type TEXT NOT NULL CHECK (job_type IN ('ingest_proposals', 'index_digests', 'flag_stale', 'dream')),
			payload TEXT NOT NULL DEFAULT '{}',
			idempotency_key TEXT UNIQUE,
			status TEXT NOT NULL DEFAULT 'queued' CHECK (status IN ('queued', 'leased', 'done', 'dead_letter')),
			lease_owner TEXT,
			lease_generation INTEGER NOT NULL DEFAULT 0,
			lease_until INTEGER,
			attempts INTEGER NOT NULL DEFAULT 0,
			max_attempts INTEGER NOT NULL DEFAULT 3,
			available_at INTEGER NOT NULL,
			last_error TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL
		)`,
		`CREATE INDEX idx_memory_job_status_available ON memory_job(status, available_at)`,
		`CREATE INDEX idx_memory_job_status_lease ON memory_job(status, lease_until)`,
		`CREATE TABLE session_digest (
			id TEXT PRIMARY KEY,
			source TEXT NOT NULL,
			session_id TEXT NOT NULL,
			boundary TEXT NOT NULL,
			project TEXT NOT NULL,
			cwd TEXT NOT NULL DEFAULT '',
			branch TEXT NOT NULL DEFAULT '',
			started_at TEXT NOT NULL DEFAULT '',
			ended_at TEXT NOT NULL DEFAULT '',
			batch_id TEXT NOT NULL DEFAULT '',
			digest_path TEXT NOT NULL DEFAULT '',
			byte_range TEXT NOT NULL DEFAULT '',
			content TEXT NOT NULL,
			tokens TEXT NOT NULL DEFAULT '',
			content_sha TEXT NOT NULL,
			created_at INTEGER NOT NULL
		)`,
		`CREATE UNIQUE INDEX idx_session_digest_source_session_range ON session_digest(source, session_id, byte_range)`,
		`CREATE INDEX idx_session_digest_boundary_project ON session_digest(boundary, project)`,
		`CREATE INDEX idx_session_digest_session ON session_digest(session_id)`,
		`CREATE VIRTUAL TABLE session_digest_fts USING fts5(
			tokens,
			project,
			source,
			session_id,
			content='session_digest',
			content_rowid='rowid'
		)`,
		`CREATE TRIGGER session_digest_ai AFTER INSERT ON session_digest BEGIN
			INSERT INTO session_digest_fts(rowid, tokens, project, source, session_id)
			VALUES (new.rowid, new.tokens, new.project, new.source, new.session_id);
		END`,
		`CREATE TRIGGER session_digest_ad AFTER DELETE ON session_digest BEGIN
			INSERT INTO session_digest_fts(session_digest_fts, rowid, tokens, project, source, session_id)
			VALUES ('delete', old.rowid, old.tokens, old.project, old.source, old.session_id);
		END`,
		`CREATE TRIGGER session_digest_au AFTER UPDATE ON session_digest BEGIN
			INSERT INTO session_digest_fts(session_digest_fts, rowid, tokens, project, source, session_id)
			VALUES ('delete', old.rowid, old.tokens, old.project, old.source, old.session_id);
			INSERT INTO session_digest_fts(rowid, tokens, project, source, session_id)
			VALUES (new.rowid, new.tokens, new.project, new.source, new.session_id);
		END`,
	},
	{
		`CREATE TABLE memory_job_v3 (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			job_type TEXT NOT NULL CHECK (
				job_type IN ('ingest_proposals', 'index_digests', 'flag_stale', 'dream')
			),
			payload TEXT NOT NULL DEFAULT '{}',
			idempotency_key TEXT UNIQUE,
			status TEXT NOT NULL DEFAULT 'queued' CHECK (
				status IN ('queued', 'leased', 'done', 'dead_letter')
			),
			lease_owner TEXT,
			lease_generation INTEGER NOT NULL DEFAULT 0,
			lease_until INTEGER,
			attempts INTEGER NOT NULL DEFAULT 0,
			max_attempts INTEGER NOT NULL DEFAULT 3,
			available_at INTEGER NOT NULL,
			last_error TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL
		)`,
		`INSERT INTO memory_job_v3 (
			id, job_type, payload, idempotency_key, status,
			lease_owner, lease_generation, lease_until,
			attempts, max_attempts, available_at,
			last_error, created_at, updated_at
		)
		SELECT
			id, job_type, payload, idempotency_key, status,
			lease_owner, lease_generation, lease_until,
			attempts, max_attempts, available_at,
			last_error, created_at, updated_at
		FROM memory_job`,
		`DROP TABLE memory_job`,
		`ALTER TABLE memory_job_v3 RENAME TO memory_job`,
		`CREATE INDEX idx_memory_job_status_available ON memory_job(status, available_at)`,
		`CREATE INDEX idx_memory_job_status_lease ON memory_job(status, lease_until)`,
	},
}

// ── Domain Records ────────────────────────────────────────────────────────────

type OriginRecord struct {
	ID        int64  `json:"id,omitempty"`
	MemoryID  string `json:"memory_id"`
	Source    string `json:"source"`
	SessionID string `json:"session_id"`
	Locator   string `json:"locator"`
	Role      string `json:"role"`
	QuoteSHA  string `json:"quote_sha"`
	Verified  bool   `json:"verified"`
	CreatedAt int64  `json:"created_at"`
}

type MemoryRecord struct {
	ID              string         `json:"id"`
	LineageID       string         `json:"lineage_id"`
	Version         int            `json:"version"`
	Kind            string         `json:"kind"`
	Content         string         `json:"content"`
	CanonicalKey    *string        `json:"canonical_key"`
	Boundary        string         `json:"boundary"`
	Scope           string         `json:"scope"`
	SourceKind      string         `json:"source_kind"`
	Status          string         `json:"status"`
	Tier            string         `json:"tier"`
	Pinned          bool           `json:"pinned"`
	EvidenceRef     *string        `json:"evidence_ref"`
	ValidFrom       *string        `json:"valid_from"`
	ValidUntil      *string        `json:"valid_until"`
	ReviewAfter     *int64         `json:"review_after"`
	CreatedAt       int64          `json:"created_at"`
	ConfirmedAt     *int64         `json:"confirmed_at"`
	SupersededAt    *int64         `json:"superseded_at"`
	SupersededBy    *string        `json:"superseded_by"`
	RestorableUntil *int64         `json:"restorable_until"`
	IdempotencyKey  *string        `json:"idempotency_key"`
	RequestHash     *string        `json:"request_hash"`
	ContentSHA      string         `json:"content_sha"`
	Tokens          string         `json:"-"`
	Embedding       []float32      `json:"-"`
	EmbeddingDim    *int           `json:"embedding_dim"`
	EmbeddingModel  *string        `json:"embedding_model"`
	Origins         []OriginRecord `json:"origins"`
}

type TombstoneRecord struct {
	ID              int64               `json:"id"`
	LineageID       string              `json:"lineage_id"`
	MemoryID        string              `json:"memory_id"`
	Boundary        string              `json:"boundary"`
	CanonicalKey    *string             `json:"canonical_key"`
	ContentSHA      string              `json:"content_sha"`
	Embedding       []float32           `json:"-"`
	EmbeddingDim    *int                `json:"embedding_dim"`
	ExcludedOrigins []map[string]string `json:"excluded_origins"`
	Reason          string              `json:"reason"`
	Hard            bool                `json:"hard"`
	RestorableUntil *int64              `json:"restorable_until"`
	Active          bool                `json:"active"`
	CreatedAt       int64               `json:"created_at"`
}

type AuditEvent struct {
	ID        int64          `json:"id"`
	TS        int64          `json:"ts"`
	Actor     string         `json:"actor"`
	Action    string         `json:"action"`
	MemoryID  *string        `json:"memory_id"`
	LineageID *string        `json:"lineage_id"`
	Boundary  *string        `json:"boundary"`
	Detail    map[string]any `json:"detail"`
}

type JobRecord struct {
	ID              int64          `json:"id"`
	JobType         string         `json:"job_type"`
	Payload         map[string]any `json:"payload"`
	IdempotencyKey  *string        `json:"idempotency_key"`
	Status          string         `json:"status"`
	LeaseOwner      *string        `json:"lease_owner"`
	LeaseGeneration int            `json:"lease_generation"`
	LeaseUntil      *int64         `json:"lease_until"`
	Attempts        int            `json:"attempts"`
	MaxAttempts     int            `json:"max_attempts"`
	AvailableAt     int64          `json:"available_at"`
	LastError       string         `json:"last_error"`
	CreatedAt       int64          `json:"created_at"`
	UpdatedAt       int64          `json:"updated_at"`
}

type SessionDigest struct {
	ID         string `json:"id"`
	Source     string `json:"source"`
	SessionID  string `json:"session_id"`
	Boundary   string `json:"boundary"`
	Project    string `json:"project"`
	CWD        string `json:"cwd"`
	Branch     string `json:"branch"`
	StartedAt  string `json:"started_at"`
	EndedAt    string `json:"ended_at"`
	BatchID    string `json:"batch_id"`
	DigestPath string `json:"digest_path"`
	ByteRange  string `json:"byte_range"`
	Content    string `json:"content"`
	Tokens     string `json:"-"`
	ContentSHA string `json:"content_sha"`
	CreatedAt  int64  `json:"created_at"`
}

type SessionDigestHit struct {
	Digest SessionDigest `json:"digest"`
	Score  float64       `json:"score"`
}

type RecallResult struct {
	Memory    MemoryRecord `json:"memory"`
	Score     float64      `json:"score"`
	Stale     bool         `json:"stale"`
	MatchedBy []string     `json:"matched_by"`
}

type L0Snapshot struct {
	Boundary     string         `json:"boundary"`
	Project      string         `json:"project,omitempty"`
	GlobalItems  []MemoryRecord `json:"global_items"`
	ProjectItems []MemoryRecord `json:"project_items"`
	RenderedText string         `json:"rendered_text"`
	SnapshotHash string         `json:"snapshot_hash"`
	TotalChars   int            `json:"total_chars"`
}

// ── Shadow Proposals Contract (`proposals.json`, strict `batch_id`) ───────────

type ProposalOrigin struct {
	Source    string `json:"source"`
	SessionID string `json:"session_id"`
	Locator   string `json:"locator,omitempty"`
	Role      string `json:"role,omitempty"`
	Headless  bool   `json:"headless,omitempty"`
	Quote     string `json:"quote,omitempty"`
}

type MemoryProposal struct {
	Content        string           `json:"content"`
	Kind           string           `json:"kind"`
	CWD            *string          `json:"cwd,omitempty"`
	Project        *string          `json:"project,omitempty"`
	Scope          *string          `json:"scope,omitempty"`
	CanonicalKey   *string          `json:"canonical_key,omitempty"`
	EvidenceRef    *string          `json:"evidence_ref,omitempty"`
	ValidFrom      *string          `json:"valid_from,omitempty"`
	ValidUntil     *string          `json:"valid_until,omitempty"`
	Origins        []ProposalOrigin `json:"origins,omitempty"`
	IdempotencyKey *string          `json:"idempotency_key,omitempty"`
}

type ProposalBatch struct {
	BatchID   string           `json:"batch_id"`
	Proposals []MemoryProposal `json:"proposals"`
}

// ParseProposalBatch decodes and strictly validates a proposals.json payload
// (DisallowUnknownFields matches Pydantic `extra="forbid"`, requiring `batch_id`).
func ParseProposalBatch(raw []byte) (*ProposalBatch, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var batch ProposalBatch
	if err := dec.Decode(&batch); err != nil {
		return nil, fmt.Errorf("parse proposal batch: %w", err)
	}
	batch.BatchID = strings.TrimSpace(batch.BatchID)
	if batch.BatchID == "" {
		return nil, errors.New("batch_id 不能为空")
	}
	for i := range batch.Proposals {
		p := &batch.Proposals[i]
		p.Content = strings.TrimSpace(p.Content)
		if p.Content == "" {
			return nil, fmt.Errorf("proposals[%d].content 不能为空", i)
		}
		if n := utf8.RuneCountInString(p.Content); n > MaxContentChars {
			return nil, fmt.Errorf("proposals[%d].content 超过上限（%d > %d 字符）", i, n, MaxContentChars)
		}
		if _, ok := validMemoryKinds[p.Kind]; !ok {
			return nil, fmt.Errorf("proposals[%d].kind 无效：%q", i, p.Kind)
		}
		for j := range p.Origins {
			o := &p.Origins[j]
			o.Source = strings.TrimSpace(o.Source)
			if o.Source == "" {
				return nil, fmt.Errorf("proposals[%d].origins[%d].source 不能为空", i, j)
			}
			o.SessionID = strings.TrimSpace(o.SessionID)
			o.Locator = strings.TrimSpace(o.Locator)
			o.Quote = strings.TrimSpace(o.Quote)
			if o.Role == "" {
				o.Role = "user"
			}
			if _, ok := validProposalRoles[o.Role]; !ok {
				return nil, fmt.Errorf("proposals[%d].origins[%d].role 无效：%q", i, j, o.Role)
			}
		}
	}
	return &batch, nil
}

// ── Text & SHA helpers ────────────────────────────────────────────────────────

// NormalizeContent collapses runs of whitespace and trims edges.
func NormalizeContent(text string) string {
	return strings.Join(strings.Fields(strings.TrimSpace(text)), " ")
}

// ComputeContentSHA computes deterministic SHA-256 over normalized lower-cased content.
func ComputeContentSHA(text string) string {
	norm := strings.ToLower(NormalizeContent(text))
	sum := sha256.Sum256([]byte(norm))
	return hex.EncodeToString(sum[:])
}

// ── Store Lifecycle ───────────────────────────────────────────────────────────

// Store provides wire-compatible access to `<vault>/.kg/memory/memory.db`.
type Store struct {
	db       *sql.DB
	readOnly bool
}

// Open opens (creating and migrating if needed) memory.db in WAL read-write mode.
func Open(ctx context.Context, path string) (*Store, error) {
	db, err := core.OpenRW(ctx, path)
	if err != nil {
		return nil, err
	}
	s := &Store{db: db, readOnly: false}
	if err := s.Migrate(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// OpenReadOnly opens an existing memory.db in strict engine-level read-only mode
// (`mode=ro`, `query_only=ON`). Never creates files or runs migrations.
func OpenReadOnly(ctx context.Context, path string) (*Store, error) {
	db, err := core.OpenRO(ctx, path)
	if err != nil {
		return nil, err
	}
	ver, err := core.UserVersion(ctx, db)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	if ver > SchemaVersion {
		_ = db.Close()
		return nil, fmt.Errorf("记忆库版本 %d 比代码支持的版本 %d 更新，请先升级 kg", ver, SchemaVersion)
	}
	return &Store{db: db, readOnly: true}, nil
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

// Migrate applies pending migrations atomically inside BEGIN IMMEDIATE.
func (s *Store) Migrate(ctx context.Context) error {
	ver, err := core.UserVersion(ctx, s.db)
	if err != nil {
		return err
	}
	if ver > SchemaVersion {
		return fmt.Errorf("记忆库版本 %d 比代码支持的版本 %d 更新，请先升级 kg", ver, SchemaVersion)
	}
	if ver == SchemaVersion {
		return nil
	}
	return core.WithImmediateTx(ctx, s.db, func(ctx context.Context, conn *sql.Conn) error {
		cur, err := core.UserVersion(ctx, conn)
		if err != nil {
			return err
		}
		if cur > SchemaVersion {
			return fmt.Errorf("记忆库版本 %d 比代码支持的版本 %d 更新，请先升级 kg", cur, SchemaVersion)
		}
		for target := cur + 1; target <= SchemaVersion; target++ {
			for _, stmt := range migrations[target-1] {
				if _, err := conn.ExecContext(ctx, stmt); err != nil {
					return fmt.Errorf("memory migrate v%d: %w", target, err)
				}
			}
			if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", target)); err != nil {
				return fmt.Errorf("set memory user_version=%d: %w", target, err)
			}
		}
		return nil
	})
}

func nowOr(ts int64) int64 {
	if ts <= 0 {
		return time.Now().Unix()
	}
	return ts
}

// ── Memory Items & Origins ────────────────────────────────────────────────────

const memoryItemSelectCols = `
	id, lineage_id, version, kind, content, canonical_key, boundary, scope,
	source_kind, status, tier, pinned, evidence_ref, valid_from, valid_until,
	review_after, created_at, confirmed_at, superseded_at, superseded_by,
	restorable_until, idempotency_key, request_hash, content_sha, tokens,
	embedding, embedding_dim, embedding_model`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanMemoryRow(sc rowScanner) (MemoryRecord, error) {
	var (
		rec             MemoryRecord
		canonicalKey    sql.NullString
		pinned          int
		evidenceRef     sql.NullString
		validFrom       sql.NullString
		validUntil      sql.NullString
		reviewAfter     sql.NullInt64
		confirmedAt     sql.NullInt64
		supersededAt    sql.NullInt64
		supersededBy    sql.NullString
		restorableUntil sql.NullInt64
		idempotencyKey  sql.NullString
		requestHash     sql.NullString
		embBlob         []byte
		embDim          sql.NullInt64
		embModel        sql.NullString
	)
	if err := sc.Scan(
		&rec.ID, &rec.LineageID, &rec.Version, &rec.Kind, &rec.Content,
		&canonicalKey, &rec.Boundary, &rec.Scope, &rec.SourceKind, &rec.Status,
		&rec.Tier, &pinned, &evidenceRef, &validFrom, &validUntil,
		&reviewAfter, &rec.CreatedAt, &confirmedAt, &supersededAt, &supersededBy,
		&restorableUntil, &idempotencyKey, &requestHash, &rec.ContentSHA, &rec.Tokens,
		&embBlob, &embDim, &embModel,
	); err != nil {
		return MemoryRecord{}, err
	}
	rec.Pinned = pinned != 0
	rec.CanonicalKey = nullStrPtr(canonicalKey)
	rec.EvidenceRef = nullStrPtr(evidenceRef)
	rec.ValidFrom = nullStrPtr(validFrom)
	rec.ValidUntil = nullStrPtr(validUntil)
	rec.ReviewAfter = nullInt64Ptr(reviewAfter)
	rec.ConfirmedAt = nullInt64Ptr(confirmedAt)
	rec.SupersededAt = nullInt64Ptr(supersededAt)
	rec.SupersededBy = nullStrPtr(supersededBy)
	rec.RestorableUntil = nullInt64Ptr(restorableUntil)
	rec.IdempotencyKey = nullStrPtr(idempotencyKey)
	rec.RequestHash = nullStrPtr(requestHash)
	rec.EmbeddingModel = nullStrPtr(embModel)
	if embDim.Valid {
		d := int(embDim.Int64)
		rec.EmbeddingDim = &d
	}
	if len(embBlob) > 0 {
		expected := 0
		if rec.EmbeddingDim != nil {
			expected = *rec.EmbeddingDim
		}
		if vec, err := core.DecodeVectorDim(embBlob, expected); err == nil {
			rec.Embedding = vec
		}
	}
	return rec, nil
}

func nullStrPtr(ns sql.NullString) *string {
	if !ns.Valid {
		return nil
	}
	v := ns.String
	return &v
}

func nullInt64Ptr(ni sql.NullInt64) *int64 {
	if !ni.Valid {
		return nil
	}
	v := ni.Int64
	return &v
}

// InsertMemory atomically inserts a memory_item row and its origins.
func (s *Store) InsertMemory(ctx context.Context, rec MemoryRecord, origins []OriginRecord) error {
	if s.readOnly {
		return errors.New("memory store opened read-only")
	}
	if _, ok := validMemoryKinds[rec.Kind]; !ok {
		return fmt.Errorf("invalid memory kind %q", rec.Kind)
	}
	if _, ok := validSourceKinds[rec.SourceKind]; !ok {
		return fmt.Errorf("invalid source_kind %q", rec.SourceKind)
	}
	if _, ok := validStatuses[rec.Status]; !ok {
		return fmt.Errorf("invalid status %q", rec.Status)
	}
	if rec.Tier == "" {
		rec.Tier = "L1"
	}
	if _, ok := validTiers[rec.Tier]; !ok {
		return fmt.Errorf("invalid tier %q", rec.Tier)
	}
	if rec.Version <= 0 {
		rec.Version = 1
	}
	if rec.ContentSHA == "" {
		rec.ContentSHA = ComputeContentSHA(rec.Content)
	}
	if rec.Tokens == "" {
		rec.Tokens = core.ComputeMemoryTokens(rec.Content)
	}
	rec.CreatedAt = nowOr(rec.CreatedAt)

	var (
		embBlob any
		embDim  any
	)
	if len(rec.Embedding) > 0 {
		b, err := core.EncodeVector(rec.Embedding)
		if err != nil {
			return err
		}
		embBlob = b
		embDim = len(rec.Embedding)
	}
	pinned := 0
	if rec.Pinned {
		pinned = 1
	}

	return core.WithImmediateTx(ctx, s.db, func(ctx context.Context, conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `
			INSERT INTO memory_item (
				id, lineage_id, version, kind, content, canonical_key, boundary, scope,
				source_kind, status, tier, pinned, evidence_ref, valid_from, valid_until,
				review_after, created_at, confirmed_at, superseded_at, superseded_by,
				restorable_until, idempotency_key, request_hash, content_sha, tokens,
				embedding, embedding_dim, embedding_model
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			rec.ID, rec.LineageID, rec.Version, rec.Kind, rec.Content, rec.CanonicalKey,
			rec.Boundary, rec.Scope, rec.SourceKind, rec.Status, rec.Tier, pinned,
			rec.EvidenceRef, rec.ValidFrom, rec.ValidUntil, rec.ReviewAfter,
			rec.CreatedAt, rec.ConfirmedAt, rec.SupersededAt, rec.SupersededBy,
			rec.RestorableUntil, rec.IdempotencyKey, rec.RequestHash, rec.ContentSHA,
			rec.Tokens, embBlob, embDim, rec.EmbeddingModel,
		)
		if err != nil {
			return err
		}
		for _, o := range origins {
			ver := 0
			if o.Verified {
				ver = 1
			}
			role := o.Role
			if role == "" {
				role = "user"
			}
			_, err := conn.ExecContext(ctx, `
				INSERT INTO memory_origin (
					memory_id, source, session_id, locator, role, quote_sha, verified, created_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			`, rec.ID, o.Source, o.SessionID, o.Locator, role, o.QuoteSHA, ver, nowOr(o.CreatedAt))
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// FetchOrigins returns provenance rows for a single memory_id.
func (s *Store) FetchOrigins(ctx context.Context, memoryID string) ([]OriginRecord, error) {
	rows, err := s.db.QueryContext(
		ctx,
		"SELECT id, memory_id, source, session_id, locator, role, quote_sha, verified, created_at FROM memory_origin WHERE memory_id = ? ORDER BY id ASC",
		memoryID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OriginRecord
	for rows.Next() {
		var o OriginRecord
		var verified int
		if err := rows.Scan(&o.ID, &o.MemoryID, &o.Source, &o.SessionID, &o.Locator, &o.Role, &o.QuoteSHA, &verified, &o.CreatedAt); err != nil {
			return nil, err
		}
		o.Verified = verified != 0
		out = append(out, o)
	}
	return out, rows.Err()
}

// FetchOriginsMap batch-loads provenance rows keyed by memory_id.
func (s *Store) FetchOriginsMap(ctx context.Context, memoryIDs []string) (map[string][]OriginRecord, error) {
	out := make(map[string][]OriginRecord, len(memoryIDs))
	if len(memoryIDs) == 0 {
		return out, nil
	}
	seen := make(map[string]struct{}, len(memoryIDs))
	uniq := make([]string, 0, len(memoryIDs))
	for _, id := range memoryIDs {
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			uniq = append(uniq, id)
		}
	}
	for i := 0; i < len(uniq); i += 200 {
		end := i + 200
		if end > len(uniq) {
			end = len(uniq)
		}
		batch := uniq[i:end]
		ph := strings.Repeat("?,", len(batch))
		ph = ph[:len(ph)-1]
		args := make([]any, len(batch))
		for idx, id := range batch {
			args[idx] = id
		}
		rows, err := s.db.QueryContext(
			ctx,
			"SELECT id, memory_id, source, session_id, locator, role, quote_sha, verified, created_at FROM memory_origin WHERE memory_id IN ("+ph+") ORDER BY id ASC",
			args...,
		)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var o OriginRecord
			var verified int
			if err := rows.Scan(&o.ID, &o.MemoryID, &o.Source, &o.SessionID, &o.Locator, &o.Role, &o.QuoteSHA, &verified, &o.CreatedAt); err != nil {
				_ = rows.Close()
				return nil, err
			}
			o.Verified = verified != 0
			out[o.MemoryID] = append(out[o.MemoryID], o)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}
	return out, nil
}

// GetMemory loads one visible memory strictly within boundary (when non-empty).
// Hidden statuses ("suppressed", "tombstoned") return ErrNotFound.
func (s *Store) GetMemory(ctx context.Context, id, boundary string) (*MemoryRecord, error) {
	row := s.db.QueryRowContext(
		ctx,
		"SELECT "+memoryItemSelectCols+" FROM memory_item WHERE id = ?",
		id,
	)
	rec, err := scanMemoryRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	if err != nil {
		return nil, err
	}
	if boundary != "" && rec.Boundary != boundary {
		return nil, fmt.Errorf("%w: 当前边界 %q 无权访问属于 %q 的记忆", ErrBoundaryViolation, boundary, rec.Boundary)
	}
	if rec.Status == "suppressed" || rec.Status == "tombstoned" {
		return nil, fmt.Errorf("%w: 记忆 %s 已遗忘或不可见", ErrNotFound, id)
	}
	origins, err := s.FetchOrigins(ctx, rec.ID)
	if err != nil {
		return nil, err
	}
	rec.Origins = origins
	return &rec, nil
}

// RecallOptions configures hybrid FTS5 + optional cosine memory recall.
type RecallOptions struct {
	Query             string
	Boundary          string
	Project           string
	Kind              string
	Limit             int
	IncludeCandidates bool
	IncludeHistory    bool
	AsOf              string
	QueryEmbedding    []float32
	Now               int64
}

// Recall runs strict boundary-isolated FTS5 BM25 + substring fallback + optional
// exact cosine recall fused with Reciprocal Rank Fusion (k=60), matching
// kg/memory/service.py::MemoryService.recall.
func (s *Store) Recall(ctx context.Context, opts RecallOptions) ([]RecallResult, error) {
	if opts.Boundary == "" {
		return nil, fmt.Errorf("%w: boundary 不能为空", ErrBoundaryViolation)
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 8
	}
	if opts.Kind != "" {
		if _, ok := validMemoryKinds[opts.Kind]; !ok {
			return nil, fmt.Errorf("invalid kind %q", opts.Kind)
		}
	}

	now := nowOr(opts.Now)

	where := []string{"m.boundary = ?"}
	params := []any{opts.Boundary}

	if opts.Project != "" {
		where = append(where, "(m.scope = ? OR m.scope = ?)")
		params = append(params, "boundary:"+opts.Boundary, "project:"+opts.Project)
	} else {
		where = append(where, "m.scope = ?")
		params = append(params, "boundary:"+opts.Boundary)
	}

	statuses := []string{"active"}
	if opts.IncludeCandidates {
		statuses = append(statuses, "candidate")
	}
	if opts.IncludeHistory {
		statuses = append(statuses, "superseded")
	}
	stPH := strings.Repeat("?,", len(statuses))
	stPH = stPH[:len(stPH)-1]
	where = append(where, "m.status IN ("+stPH+")")
	for _, st := range statuses {
		params = append(params, st)
	}

	if opts.Kind != "" {
		where = append(where, "m.kind = ?")
		params = append(params, opts.Kind)
	}

	if asOf := strings.TrimSpace(opts.AsOf); asOf != "" {
		if len(asOf) == 10 {
			where = append(where, "(m.valid_from IS NULL OR substr(m.valid_from, 1, 10) <= ?)")
			where = append(where, "(m.valid_until IS NULL OR substr(m.valid_until, 1, 10) >= ?)")
			params = append(params, asOf, asOf)
		} else {
			where = append(where, "(m.valid_from IS NULL OR m.valid_from <= ?)")
			where = append(where, "(m.valid_until IS NULL OR (CASE WHEN length(m.valid_until) = 10 THEN m.valid_until || 'T23:59:59Z' ELSE m.valid_until END) >= ?)")
			params = append(params, asOf, asOf)
		}
	}

	whereSQL := strings.Join(where, " AND ")
	authRows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT m.id, m.lineage_id, m.version, m.kind, m.content, m.canonical_key, m.boundary, m.scope,
		       m.source_kind, m.status, m.tier, m.pinned, m.evidence_ref, m.valid_from, m.valid_until,
		       m.review_after, m.created_at, m.confirmed_at, m.superseded_at, m.superseded_by,
		       m.restorable_until, m.idempotency_key, m.request_hash, m.content_sha, m.tokens,
		       m.embedding, m.embedding_dim, m.embedding_model
		FROM memory_item m
		WHERE %s
		ORDER BY m.pinned DESC, COALESCE(m.confirmed_at, 0) DESC, m.created_at DESC, m.id ASC
	`, whereSQL), params...)
	if err != nil {
		return nil, err
	}
	defer authRows.Close()

	var authorized []MemoryRecord
	byID := make(map[string]MemoryRecord)
	ids := make([]string, 0)
	for authRows.Next() {
		rec, err := scanMemoryRow(authRows)
		if err != nil {
			return nil, err
		}
		authorized = append(authorized, rec)
		byID[rec.ID] = rec
		ids = append(ids, rec.ID)
	}
	if err := authRows.Err(); err != nil {
		return nil, err
	}
	if len(authorized) == 0 {
		return nil, nil
	}

	originsMap, err := s.FetchOriginsMap(ctx, ids)
	if err != nil {
		return nil, err
	}
	makeRecord := func(mid string) MemoryRecord {
		rec := byID[mid]
		rec.Origins = originsMap[mid]
		return rec
	}
	isStale := func(rec MemoryRecord) bool {
		return rec.ReviewAfter != nil && now > *rec.ReviewAfter
	}

	cleanedQuery := strings.TrimSpace(opts.Query)
	if cleanedQuery == "" {
		n := limit
		if n > len(authorized) {
			n = len(authorized)
		}
		out := make([]RecallResult, 0, n)
		for i := range n {
			rec := makeRecord(authorized[i].ID)
			out = append(out, RecallResult{
				Memory:    rec,
				Score:     1.0,
				Stale:     isStale(rec),
				MatchedBy: []string{"recent"},
			})
		}
		return out, nil
	}

	// 1. Lexical ranking via FTS5 BM25 under identical authorization predicates.
	var lexicalIDs []string
	lexicalSource := "fts"
	toks := strings.Fields(core.ComputeMemoryTokens(cleanedQuery))
	if ftsQuery := core.BuildFTSQuery(toks); ftsQuery != "" {
		ftsParams := make([]any, 0, len(params)+1)
		ftsParams = append(ftsParams, ftsQuery)
		ftsParams = append(ftsParams, params...)
		fRows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
			SELECT m.id, bm25(memory_fts) AS rank
			FROM memory_fts
			JOIN memory_item m ON memory_fts.rowid = m.rowid
			WHERE memory_fts MATCH ? AND %s
			ORDER BY rank ASC, m.pinned DESC, m.id ASC
		`, whereSQL), ftsParams...)
		if err == nil {
			for fRows.Next() {
				var mid string
				var rank float64
				if scanErr := fRows.Scan(&mid, &rank); scanErr == nil {
					if _, ok := byID[mid]; ok {
						lexicalIDs = append(lexicalIDs, mid)
					}
				}
			}
			_ = fRows.Close()
		}
	}

	if len(lexicalIDs) == 0 {
		qLower := strings.ToLower(cleanedQuery)
		for _, rec := range authorized {
			matchContent := strings.Contains(strings.ToLower(rec.Content), qLower)
			matchKey := rec.CanonicalKey != nil && strings.Contains(strings.ToLower(*rec.CanonicalKey), qLower)
			if matchContent || matchKey {
				lexicalIDs = append(lexicalIDs, rec.ID)
			}
		}
		if len(lexicalIDs) > 0 {
			lexicalSource = "substring"
		}
	}

	// 2. Optional exact semantic cosine similarity strictly over authorized rows.
	semanticScores := make(map[string]float64)
	var semanticIDs []string
	if len(opts.QueryEmbedding) > 0 {
		type semPair struct {
			score float64
			id    string
		}
		var pairs []semPair
		for _, rec := range authorized {
			if len(rec.Embedding) == len(opts.QueryEmbedding) {
				sim := core.CosineSimilarity(opts.QueryEmbedding, rec.Embedding)
				if sim > 0 {
					pairs = append(pairs, semPair{score: sim, id: rec.ID})
				}
			}
		}
		sort.Slice(pairs, func(i, j int) bool {
			if pairs[i].score != pairs[j].score {
				return pairs[i].score > pairs[j].score
			}
			return pairs[i].id < pairs[j].id
		})
		for _, p := range pairs {
			semanticScores[p.id] = p.score
			semanticIDs = append(semanticIDs, p.id)
		}
	}

	if len(lexicalIDs) == 0 && len(semanticIDs) == 0 {
		return nil, nil
	}

	// 3. Reciprocal Rank Fusion (k=60).
	lexRank := make(map[string]int, len(lexicalIDs))
	for idx, mid := range lexicalIDs {
		lexRank[mid] = idx + 1
	}
	semRank := make(map[string]int, len(semanticIDs))
	for idx, mid := range semanticIDs {
		semRank[mid] = idx + 1
	}

	seenCand := make(map[string]struct{}, len(lexicalIDs)+len(semanticIDs))
	cands := make([]string, 0, len(lexicalIDs)+len(semanticIDs))
	for _, mid := range append(append([]string{}, lexicalIDs...), semanticIDs...) {
		if _, ok := seenCand[mid]; !ok {
			seenCand[mid] = struct{}{}
			cands = append(cands, mid)
		}
	}

	type rankedItem struct {
		score     float64
		pinned    int
		id        string
		matchedBy []string
	}
	bothSignals := len(lexicalIDs) > 0 && len(semanticIDs) > 0
	ranked := make([]rankedItem, 0, len(cands))
	for _, mid := range cands {
		var (
			score     float64
			matchedBy []string
		)
		if bothSignals {
			if r, ok := lexRank[mid]; ok {
				score += 1.0 / (60.0 + float64(r))
				matchedBy = append(matchedBy, lexicalSource)
			}
			if r, ok := semRank[mid]; ok {
				score += 1.0 / (60.0 + float64(r))
				matchedBy = append(matchedBy, "semantic")
			}
		} else if len(lexicalIDs) > 0 {
			score = 1.0 / (60.0 + float64(lexRank[mid]))
			matchedBy = []string{lexicalSource}
		} else {
			score = semanticScores[mid]
			matchedBy = []string{"semantic"}
		}
		pinned := 0
		if byID[mid].Pinned {
			pinned = 1
		}
		ranked = append(ranked, rankedItem{
			score:     score,
			pinned:    pinned,
			id:        mid,
			matchedBy: matchedBy,
		})
	}

	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].score != ranked[j].score {
			return ranked[i].score > ranked[j].score
		}
		if ranked[i].pinned != ranked[j].pinned {
			return ranked[i].pinned > ranked[j].pinned
		}
		return ranked[i].id < ranked[j].id
	})

	if len(ranked) > limit {
		ranked = ranked[:limit]
	}
	out := make([]RecallResult, 0, len(ranked))
	for _, item := range ranked {
		rec := makeRecord(item.id)
		out = append(out, RecallResult{
			Memory:    rec,
			Score:     item.score,
			Stale:     isStale(rec),
			MatchedBy: item.matchedBy,
		})
	}
	return out, nil
}

// BuildL0Snapshot returns a deterministic, budgeted L0 memory snapshot for
// boundary/project, hiding stale items (`review_after < now`).
func (s *Store) BuildL0Snapshot(
	ctx context.Context,
	boundary, project string,
	maxGlobal, maxProject, maxChars int,
	now int64,
) (L0Snapshot, error) {
	if maxGlobal <= 0 {
		maxGlobal = 8
	}
	if maxProject <= 0 {
		maxProject = 8
	}
	if maxChars <= 0 {
		maxChars = 2400
	}
	ts := nowOr(now)

	emptyHash := sha256.Sum256(nil)
	empty := L0Snapshot{
		Boundary:     boundary,
		Project:      project,
		SnapshotHash: hex.EncodeToString(emptyHash[:])[:8],
	}

	globalScope := "boundary:" + boundary
	scopes := []string{globalScope}
	projectScope := ""
	if project != "" {
		projectScope = "project:" + project
		scopes = append(scopes, projectScope)
	}
	ph := strings.Repeat("?,", len(scopes))
	ph = ph[:len(ph)-1]
	args := make([]any, 0, len(scopes)+2)
	args = append(args, boundary)
	for _, sc := range scopes {
		args = append(args, sc)
	}
	args = append(args, ts)

	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT %s FROM memory_item
		WHERE boundary = ?
		  AND status = 'active'
		  AND tier = 'L0'
		  AND scope IN (%s)
		  AND (review_after IS NULL OR review_after >= ?)
		ORDER BY pinned DESC, COALESCE(confirmed_at, 0) DESC, id ASC
	`, memoryItemSelectCols, ph), args...)
	if err != nil {
		return empty, err
	}
	defer rows.Close()

	var all []MemoryRecord
	ids := make([]string, 0)
	for rows.Next() {
		rec, err := scanMemoryRow(rows)
		if err != nil {
			return empty, err
		}
		all = append(all, rec)
		ids = append(ids, rec.ID)
	}
	if err := rows.Err(); err != nil {
		return empty, err
	}
	if len(all) == 0 {
		return empty, nil
	}

	originsMap, err := s.FetchOriginsMap(ctx, ids)
	if err != nil {
		return empty, err
	}
	var globalPool, projectPool []MemoryRecord
	for _, rec := range all {
		rec.Origins = originsMap[rec.ID]
		if rec.Scope == globalScope && len(globalPool) < maxGlobal {
			globalPool = append(globalPool, rec)
		} else if projectScope != "" && rec.Scope == projectScope && len(projectPool) < maxProject {
			projectPool = append(projectPool, rec)
		}
	}

	var selGlobal, selProject []MemoryRecord
	for _, item := range globalPool {
		trial := append(append([]MemoryRecord{}, selGlobal...), item)
		if utf8.RuneCountInString(renderL0Text(boundary, project, trial, selProject)) <= maxChars {
			selGlobal = trial
		}
	}
	for _, item := range projectPool {
		trial := append(append([]MemoryRecord{}, selProject...), item)
		if utf8.RuneCountInString(renderL0Text(boundary, project, selGlobal, trial)) <= maxChars {
			selProject = trial
		}
	}

	rendered := renderL0Text(boundary, project, selGlobal, selProject)
	sum := sha256.Sum256([]byte(rendered))
	return L0Snapshot{
		Boundary:     boundary,
		Project:      project,
		GlobalItems:  selGlobal,
		ProjectItems: selProject,
		RenderedText: rendered,
		SnapshotHash: hex.EncodeToString(sum[:])[:8],
		TotalChars:   utf8.RuneCountInString(rendered),
	}, nil
}

func renderL0Text(boundary, project string, globalItems, projectItems []MemoryRecord) string {
	var lines []string
	if len(globalItems) > 0 {
		lines = append(lines, fmt.Sprintf("## Boundary (%s)", boundary))
		for _, m := range globalItems {
			lines = append(lines, fmt.Sprintf("- [%s] %s", m.Kind, m.Content))
		}
	}
	if len(projectItems) > 0 && project != "" {
		lines = append(lines, fmt.Sprintf("## Project (%s)", project))
		for _, m := range projectItems {
			lines = append(lines, fmt.Sprintf("- [%s] %s", m.Kind, m.Content))
		}
	}
	return strings.Join(lines, "\n")
}

// ── Tombstones & Audit Events ─────────────────────────────────────────────────

// InsertTombstone inserts a tombstone record and returns its row id.
func (s *Store) InsertTombstone(ctx context.Context, t TombstoneRecord) (int64, error) {
	if s.readOnly {
		return 0, errors.New("memory store opened read-only")
	}
	excl := t.ExcludedOrigins
	if excl == nil {
		excl = []map[string]string{}
	}
	exclJSON, err := json.Marshal(excl)
	if err != nil {
		return 0, err
	}
	var embBlob, embDim any
	if len(t.Embedding) > 0 {
		b, err := core.EncodeVector(t.Embedding)
		if err != nil {
			return 0, err
		}
		embBlob = b
		embDim = len(t.Embedding)
	}
	hard, active := 0, 0
	if t.Hard {
		hard = 1
	}
	if t.Active {
		active = 1
	}

	var id int64
	err = core.WithImmediateTx(ctx, s.db, func(ctx context.Context, conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `
			INSERT INTO memory_tombstone (
				lineage_id, memory_id, boundary, canonical_key, content_sha,
				embedding, embedding_dim, excluded_origins, reason,
				hard, restorable_until, active, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			t.LineageID, t.MemoryID, t.Boundary, t.CanonicalKey, t.ContentSHA,
			embBlob, embDim, string(exclJSON), t.Reason, hard, t.RestorableUntil,
			active, nowOr(t.CreatedAt),
		)
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	return id, err
}

// ListActiveTombstones returns all active tombstones in boundary.
func (s *Store) ListActiveTombstones(ctx context.Context, boundary string) ([]TombstoneRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, lineage_id, memory_id, boundary, canonical_key, content_sha,
		       embedding, embedding_dim, excluded_origins, reason,
		       hard, restorable_until, active, created_at
		FROM memory_tombstone
		WHERE boundary = ? AND active = 1
		ORDER BY id ASC
	`, boundary)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []TombstoneRecord
	for rows.Next() {
		var (
			t          TombstoneRecord
			canonKey   sql.NullString
			embBlob    []byte
			embDim     sql.NullInt64
			exclRaw    string
			hard       int
			restorable sql.NullInt64
			active     int
		)
		if err := rows.Scan(
			&t.ID, &t.LineageID, &t.MemoryID, &t.Boundary, &canonKey, &t.ContentSHA,
			&embBlob, &embDim, &exclRaw, &t.Reason, &hard, &restorable, &active, &t.CreatedAt,
		); err != nil {
			return nil, err
		}
		t.CanonicalKey = nullStrPtr(canonKey)
		t.RestorableUntil = nullInt64Ptr(restorable)
		t.Hard = hard != 0
		t.Active = active != 0
		if embDim.Valid {
			d := int(embDim.Int64)
			t.EmbeddingDim = &d
		}
		if len(embBlob) > 0 {
			exp := 0
			if t.EmbeddingDim != nil {
				exp = *t.EmbeddingDim
			}
			if vec, err := core.DecodeVectorDim(embBlob, exp); err == nil {
				t.Embedding = vec
			}
		}
		if strings.TrimSpace(exclRaw) != "" {
			_ = json.Unmarshal([]byte(exclRaw), &t.ExcludedOrigins)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// FindBlockingTombstone checks whether an active tombstone blocks inserting a memory
// by canonical_key, content_sha, excluded origin, or cosine similarity >= 0.90.
func (s *Store) FindBlockingTombstone(
	ctx context.Context,
	boundary, contentSHA string,
	canonicalKey *string,
	origins []OriginRecord,
	embedding []float32,
) (*TombstoneRecord, string, error) {
	tombstones, err := s.ListActiveTombstones(ctx, boundary)
	if err != nil {
		return nil, "", err
	}
	for i := range tombstones {
		t := &tombstones[i]
		if canonicalKey != nil && *canonicalKey != "" && t.CanonicalKey != nil && *t.CanonicalKey == *canonicalKey {
			return t, "canonical_key", nil
		}
		if contentSHA != "" && t.ContentSHA == contentSHA {
			return t, "content_sha", nil
		}
		for _, o := range origins {
			for _, ex := range t.ExcludedOrigins {
				if ex["source"] == o.Source && ex["session_id"] == o.SessionID && ex["locator"] == o.Locator {
					return t, "origin", nil
				}
			}
		}
		if len(embedding) > 0 && len(t.Embedding) == len(embedding) {
			if core.CosineSimilarity(embedding, t.Embedding) >= TombstoneCosineThreshold {
				return t, "embedding", nil
			}
		}
	}
	return nil, "", nil
}

// AppendEvent writes an immutable audit event to `memory_event`.
func (s *Store) AppendEvent(ctx context.Context, ev AuditEvent) (int64, error) {
	if s.readOnly {
		return 0, errors.New("memory store opened read-only")
	}
	detail := ev.Detail
	if detail == nil {
		detail = map[string]any{}
	}
	rawDetail, err := json.Marshal(detail)
	if err != nil {
		return 0, err
	}
	var id int64
	err = core.WithImmediateTx(ctx, s.db, func(ctx context.Context, conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `
			INSERT INTO memory_event (ts, actor, action, memory_id, lineage_id, boundary, detail)
			VALUES (?, ?, ?, ?, ?, ?, ?)
		`, nowOr(ev.TS), ev.Actor, ev.Action, ev.MemoryID, ev.LineageID, ev.Boundary, string(rawDetail))
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	return id, err
}

// ── Background Jobs Queue (Lease Fencing) ─────────────────────────────────────

func scanJobRow(sc rowScanner) (JobRecord, error) {
	var (
		j          JobRecord
		rawPayload string
		idemKey    sql.NullString
		leaseOwner sql.NullString
		leaseUntil sql.NullInt64
	)
	if err := sc.Scan(
		&j.ID, &j.JobType, &rawPayload, &idemKey, &j.Status,
		&leaseOwner, &j.LeaseGeneration, &leaseUntil,
		&j.Attempts, &j.MaxAttempts, &j.AvailableAt,
		&j.LastError, &j.CreatedAt, &j.UpdatedAt,
	); err != nil {
		return JobRecord{}, err
	}
	j.IdempotencyKey = nullStrPtr(idemKey)
	j.LeaseOwner = nullStrPtr(leaseOwner)
	j.LeaseUntil = nullInt64Ptr(leaseUntil)
	j.Payload = make(map[string]any)
	if strings.TrimSpace(rawPayload) != "" {
		_ = json.Unmarshal([]byte(rawPayload), &j.Payload)
	}
	return j, nil
}

// EnqueueJob idempotently inserts a queued background job.
// Returns (jobID, created, err).
func (s *Store) EnqueueJob(
	ctx context.Context,
	jobType string,
	payload map[string]any,
	idempotencyKey *string,
	maxAttempts int,
	availableAt, now int64,
) (int64, bool, error) {
	if s.readOnly {
		return 0, false, errors.New("memory store opened read-only")
	}
	if _, ok := validJobTypes[jobType]; !ok {
		return 0, false, fmt.Errorf("无效的任务类型：%q", jobType)
	}
	if maxAttempts <= 0 {
		maxAttempts = 3
	}
	nowTS := nowOr(now)
	availTS := availableAt
	if availTS <= 0 {
		availTS = nowTS
	}
	if payload == nil {
		payload = map[string]any{}
	}
	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		return 0, false, err
	}

	var (
		jobID   int64
		created bool
	)
	err = core.WithImmediateTx(ctx, s.db, func(ctx context.Context, conn *sql.Conn) error {
		if idempotencyKey != nil && *idempotencyKey != "" {
			var existing int64
			err := conn.QueryRowContext(
				ctx,
				"SELECT id FROM memory_job WHERE idempotency_key = ?",
				*idempotencyKey,
			).Scan(&existing)
			if err == nil {
				jobID = existing
				created = false
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		res, err := conn.ExecContext(ctx, `
			INSERT INTO memory_job (
				job_type, payload, idempotency_key, status,
				lease_owner, lease_generation, lease_until,
				attempts, max_attempts, available_at,
				last_error, created_at, updated_at
			) VALUES (?, ?, ?, 'queued', NULL, 0, NULL, 0, ?, ?, '', ?, ?)
		`, jobType, string(payloadJSON), idempotencyKey, maxAttempts, availTS, nowTS, nowTS)
		if err != nil {
			return err
		}
		jobID, err = res.LastInsertId()
		created = true
		return err
	})
	return jobID, created, err
}

// LeaseNextJob atomically claims the next ready or expired-lease job, incrementing
// lease_generation and attempts, and dead-lettering expired leases past max_attempts.
func (s *Store) LeaseNextJob(ctx context.Context, owner string, leaseSeconds int64, now int64) (*JobRecord, error) {
	if s.readOnly {
		return nil, errors.New("memory store opened read-only")
	}
	cleanedOwner := strings.TrimSpace(owner)
	if cleanedOwner == "" {
		return nil, errors.New("lease owner 不能为空")
	}
	if leaseSeconds <= 0 {
		leaseSeconds = 300
	}
	nowTS := nowOr(now)
	leaseUntil := nowTS + leaseSeconds

	var claimed *JobRecord
	err := core.WithImmediateTx(ctx, s.db, func(ctx context.Context, conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `
			UPDATE memory_job
			SET status = 'dead_letter',
			    lease_owner = NULL,
			    lease_until = NULL,
			    last_error = CASE WHEN last_error = '' THEN 'lease expired after max attempts' ELSE last_error END,
			    updated_at = ?
			WHERE status = 'leased'
			  AND lease_until IS NOT NULL
			  AND lease_until < ?
			  AND attempts >= max_attempts
		`, nowTS, nowTS)
		if err != nil {
			return err
		}

		row := conn.QueryRowContext(ctx, `
			SELECT id, job_type, payload, idempotency_key, status,
			       lease_owner, lease_generation, lease_until,
			       attempts, max_attempts, available_at,
			       last_error, created_at, updated_at
			FROM memory_job
			WHERE ((status = 'queued' AND available_at <= ?)
			    OR (status = 'leased' AND lease_until IS NOT NULL AND lease_until < ?))
			  AND attempts < max_attempts
			ORDER BY available_at ASC, id ASC
			LIMIT 1
		`, nowTS, nowTS)
		cand, err := scanJobRow(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}

		res, err := conn.ExecContext(ctx, `
			UPDATE memory_job
			SET status = 'leased',
			    lease_owner = ?,
			    lease_generation = ?,
			    lease_until = ?,
			    attempts = ?,
			    updated_at = ?
			WHERE id = ? AND lease_generation = ?
		`, cleanedOwner, cand.LeaseGeneration+1, leaseUntil, cand.Attempts+1, nowTS, cand.ID, cand.LeaseGeneration)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return nil
		}

		updatedRow := conn.QueryRowContext(ctx, `
			SELECT id, job_type, payload, idempotency_key, status,
			       lease_owner, lease_generation, lease_until,
			       attempts, max_attempts, available_at,
			       last_error, created_at, updated_at
			FROM memory_job WHERE id = ?
		`, cand.ID)
		job, err := scanJobRow(updatedRow)
		if err != nil {
			return err
		}
		claimed = &job
		return nil
	})
	return claimed, err
}

// VerifyLease reports whether (jobID, leaseOwner, leaseGeneration) still holds an active lease.
func (s *Store) VerifyLease(ctx context.Context, jobID int64, leaseOwner string, leaseGeneration int) (bool, error) {
	var ok int
	err := s.db.QueryRowContext(ctx, `
		SELECT 1 FROM memory_job
		WHERE id = ? AND status = 'leased' AND lease_owner = ? AND lease_generation = ?
	`, jobID, leaseOwner, leaseGeneration).Scan(&ok)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// CompleteJob marks a leased job done if and only if the lease generation still matches.
func (s *Store) CompleteJob(ctx context.Context, jobID int64, leaseOwner string, leaseGeneration int, now int64) error {
	if s.readOnly {
		return errors.New("memory store opened read-only")
	}
	nowTS := nowOr(now)
	return core.WithImmediateTx(ctx, s.db, func(ctx context.Context, conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `
			UPDATE memory_job
			SET status = 'done', lease_until = NULL, last_error = '', updated_at = ?
			WHERE id = ? AND status = 'leased' AND lease_owner = ? AND lease_generation = ?
		`, nowTS, jobID, leaseOwner, leaseGeneration)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return fmt.Errorf("%w: 任务 #%d 租约已失效或已被接管", ErrVersionConflict, jobID)
		}
		return nil
	})
}

// FailJob re-queues a failed job with backoff or dead-letters it when attempts >= max_attempts.
func (s *Store) FailJob(ctx context.Context, jobID int64, leaseOwner string, leaseGeneration int, errMsg string, backoffSeconds, now int64) (string, error) {
	if s.readOnly {
		return "", errors.New("memory store opened read-only")
	}
	nowTS := nowOr(now)
	if backoffSeconds < 0 {
		backoffSeconds = 0
	}
	trimmedErr := strings.TrimSpace(errMsg)
	if len(trimmedErr) > 2000 {
		trimmedErr = trimmedErr[:2000]
	}

	var newStatus string
	err := core.WithImmediateTx(ctx, s.db, func(ctx context.Context, conn *sql.Conn) error {
		var (
			attempts, maxAttempts, curGen int
			status                        string
			curOwner                      sql.NullString
		)
		err := conn.QueryRowContext(ctx, `
			SELECT attempts, max_attempts, status, lease_owner, lease_generation
			FROM memory_job WHERE id = ?
		`, jobID).Scan(&attempts, &maxAttempts, &status, &curOwner, &curGen)
		if errors.Is(err, sql.ErrNoRows) || status != "leased" || !curOwner.Valid || curOwner.String != leaseOwner || curGen != leaseGeneration {
			return fmt.Errorf("%w: 任务 #%d 租约已失效或已被接管", ErrVersionConflict, jobID)
		}
		if err != nil {
			return err
		}

		nextAvail := nowTS
		if attempts >= maxAttempts {
			newStatus = "dead_letter"
		} else {
			newStatus = "queued"
			nextAvail = nowTS + backoffSeconds
		}

		res, err := conn.ExecContext(ctx, `
			UPDATE memory_job
			SET status = ?, lease_owner = NULL, lease_until = NULL,
			    available_at = ?, last_error = ?, updated_at = ?
			WHERE id = ? AND status = 'leased' AND lease_owner = ? AND lease_generation = ?
		`, newStatus, nextAvail, trimmedErr, nowTS, jobID, leaseOwner, leaseGeneration)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return fmt.Errorf("%w: 任务 #%d 租约并发变更", ErrVersionConflict, jobID)
		}
		return nil
	})
	return newStatus, err
}

// ── Session Digests & Independent Source Counts ───────────────────────────────

// UpsertSessionDigest inserts or updates a scrubbed session digest row.
func (s *Store) UpsertSessionDigest(ctx context.Context, d SessionDigest) error {
	if s.readOnly {
		return errors.New("memory store opened read-only")
	}
	if d.Tokens == "" {
		d.Tokens = core.ComputeMemoryTokens(d.Content)
	}
	if d.ContentSHA == "" {
		sum := sha256.Sum256([]byte(d.Content))
		d.ContentSHA = hex.EncodeToString(sum[:])
	}
	d.CreatedAt = nowOr(d.CreatedAt)

	return core.WithImmediateTx(ctx, s.db, func(ctx context.Context, conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `
			INSERT INTO session_digest (
				id, source, session_id, boundary, project, cwd, branch,
				started_at, ended_at, batch_id, digest_path, byte_range,
				content, tokens, content_sha, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				project = excluded.project,
				cwd = excluded.cwd,
				branch = excluded.branch,
				started_at = excluded.started_at,
				ended_at = excluded.ended_at,
				batch_id = excluded.batch_id,
				digest_path = excluded.digest_path,
				content = excluded.content,
				tokens = excluded.tokens,
				content_sha = excluded.content_sha,
				created_at = excluded.created_at
		`,
			d.ID, d.Source, d.SessionID, d.Boundary, d.Project, d.CWD, d.Branch,
			d.StartedAt, d.EndedAt, d.BatchID, d.DigestPath, d.ByteRange,
			d.Content, d.Tokens, d.ContentSHA, d.CreatedAt,
		)
		return err
	})
}

// SearchSessionDigests searches L2 scrubbed session digests strictly within boundary.
func (s *Store) SearchSessionDigests(ctx context.Context, query, boundary, project, source string, limit int) ([]SessionDigestHit, error) {
	if boundary == "" {
		return nil, fmt.Errorf("%w: boundary 不能为空", ErrBoundaryViolation)
	}
	if limit <= 0 {
		limit = 8
	}
	hasTable, err := core.TableExists(ctx, s.db, "session_digest")
	if err != nil || !hasTable {
		return nil, err
	}

	where := []string{"d.boundary = ?"}
	params := []any{boundary}
	if project != "" {
		where = append(where, "d.project = ?")
		params = append(params, project)
	}
	if source != "" {
		where = append(where, "d.source = ?")
		params = append(params, source)
	}
	whereSQL := strings.Join(where, " AND ")

	toks := strings.Fields(core.ComputeMemoryTokens(query))
	ftsQuery := core.BuildFTSQuery(toks)
	if ftsQuery == "" {
		return nil, nil
	}

	args := make([]any, 0, len(params)+2)
	args = append(args, ftsQuery)
	args = append(args, params...)
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`
		SELECT d.id, d.source, d.session_id, d.boundary, d.project, d.cwd, d.branch,
		       d.started_at, d.ended_at, d.batch_id, d.digest_path, d.byte_range,
		       d.content, d.tokens, d.content_sha, d.created_at,
		       bm25(session_digest_fts) AS rank
		FROM session_digest_fts
		JOIN session_digest d ON session_digest_fts.rowid = d.rowid
		WHERE session_digest_fts MATCH ? AND %s
		ORDER BY rank ASC, d.created_at DESC, d.id ASC
		LIMIT ?
	`, whereSQL), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var hits []SessionDigestHit
	for rows.Next() {
		var (
			d    SessionDigest
			rank float64
		)
		if err := rows.Scan(
			&d.ID, &d.Source, &d.SessionID, &d.Boundary, &d.Project, &d.CWD, &d.Branch,
			&d.StartedAt, &d.EndedAt, &d.BatchID, &d.DigestPath, &d.ByteRange,
			&d.Content, &d.Tokens, &d.ContentSHA, &d.CreatedAt, &rank,
		); err != nil {
			return nil, err
		}
		hits = append(hits, SessionDigestHit{Digest: d, Score: -rank})
	}
	return hits, rows.Err()
}

// CountIndependentSources counts distinct non-empty user session_ids across a lineage.
func (s *Store) CountIndependentSources(ctx context.Context, lineageID string) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(DISTINCT TRIM(mo.session_id))
		FROM memory_origin mo
		JOIN memory_item mi ON mo.memory_id = mi.id
		WHERE mi.lineage_id = ?
		  AND mo.role = 'user'
		  AND TRIM(mo.session_id) != ''
	`, lineageID).Scan(&count)
	return count, err
}
