package memory

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	storemem "github.com/Zzhihon/knowledge-graph/go/internal/store/memory"
)

// EmbedFn computes float32 document embeddings for a batch of input texts (no query prompt).
type EmbedFn func(ctx context.Context, texts []string) ([][]float32, error)

// QueryEmbedFn computes a float32 query embedding (may apply model query instruction prefix).
type QueryEmbedFn func(ctx context.Context, query string) ([]float32, error)

// LeaseSpec identifies a claimed memory_job lease checked inside BEGIN IMMEDIATE
// transactions for fencing against stale workers.
type LeaseSpec struct {
	JobID      int64
	Owner      string
	Generation int
}

// Sentinel domain errors re-exported from store/memory plus validation errors.
var (
	ErrBoundaryViolation   = storemem.ErrBoundaryViolation
	ErrSensitiveContent    = storemem.ErrSensitiveContent
	ErrIdempotencyConflict = storemem.ErrIdempotencyConflict
	ErrVersionConflict     = storemem.ErrVersionConflict
	ErrTombstoneBlocked    = storemem.ErrTombstoneBlocked
	ErrNotFound            = storemem.ErrNotFound
	ErrSchemaValidation    = errors.New("schema validation failed")
)

// SensitiveError wraps ErrSensitiveContent with safe reason codes (never echoing secrets).
type SensitiveError struct {
	Reasons []string
}

func (e *SensitiveError) Error() string {
	return fmt.Sprintf("%s: 内容命中敏感信息拦截规则（%s），已拒绝写入", ErrSensitiveContent.Error(), strings.Join(e.Reasons, ", "))
}

func (e *SensitiveError) Unwrap() error { return ErrSensitiveContent }

// TombstoneError wraps ErrTombstoneBlocked with tombstone metadata.
type TombstoneError struct {
	TombstoneID int64
	MatchType   string
}

func (e *TombstoneError) Error() string {
	return fmt.Sprintf("%s: 记忆命中墓碑 #%d（%s），已阻止复活", ErrTombstoneBlocked.Error(), e.TombstoneID, e.MatchType)
}

func (e *TombstoneError) Unwrap() error { return ErrTombstoneBlocked }

var (
	canonicalKeyRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,127}$`)
	validKinds     = map[string]struct{}{"preference": {}, "rule": {}, "fact": {}}
	validStatuses  = map[string]struct{}{
		"candidate": {}, "active": {}, "disputed": {},
		"suppressed": {}, "superseded": {}, "tombstoned": {},
	}
	validTiers    = map[string]struct{}{"L0": {}, "L1": {}}
	validJobStats = map[string]struct{}{
		"queued": {}, "leased": {}, "done": {}, "dead_letter": {},
	}
	validJobTypes = map[string]struct{}{
		"ingest_proposals": {}, "index_digests": {}, "flag_stale": {}, "dream": {},
	}
)

const memoryItemSelectCols = `
	id, lineage_id, version, kind, content, canonical_key, boundary, scope,
	source_kind, status, tier, pinned, evidence_ref, valid_from, valid_until,
	review_after, created_at, confirmed_at, superseded_at, superseded_by,
	restorable_until, idempotency_key, request_hash, content_sha, tokens,
	embedding, embedding_dim, embedding_model`

// ServiceOption customizes a Memory Service instance.
type ServiceOption func(*Service)

// WithDBPath overrides `<vault>/.kg/memory/memory.db`.
func WithDBPath(path string) ServiceOption {
	return func(s *Service) {
		if strings.TrimSpace(path) != "" {
			s.dbPath = path
		}
	}
}

// WithEmbedder configures optional semantic document embedding computation.
func WithEmbedder(fn EmbedFn, model string) ServiceOption {
	return func(s *Service) {
		s.embedFn = fn
		s.embeddingModel = strings.TrimSpace(model)
	}
}

// WithQueryEmbedder configures optional query-side embedding computation for Recall
// (distinct from document embeddings so asymmetric models like Qwen3-Embedding apply
// instruction prefixes ONLY to queries, never to stored document vectors).
func WithQueryEmbedder(fn QueryEmbedFn) ServiceOption {
	return func(s *Service) {
		s.queryEmbedFn = fn
	}
}

// WithClock overrides the unix timestamp clock for deterministic tests.
func WithClock(fn func() int64) ServiceOption {
	return func(s *Service) {
		if fn != nil {
			s.clock = fn
		}
	}
}

// WithBoundaries injects an explicit BoundariesConfig instead of loading from disk.
func WithBoundaries(cfg *core.BoundariesConfig) ServiceOption {
	return func(s *Service) {
		s.explicitBoundaries = cfg
	}
}

// Service implements transactional business logic for atomic operational memories
// with 100% contract parity to kg/memory/service.py::MemoryService.
type Service struct {
	vault              string
	dbPath             string
	embedFn            EmbedFn
	queryEmbedFn       QueryEmbedFn
	embeddingModel     string
	clock              func() int64
	explicitBoundaries *core.BoundariesConfig
	scrubber           *core.Scrubber
}

// NewService constructs a Service bound to vault.
func NewService(vault string, opts ...ServiceOption) *Service {
	absVault := core.ExpandUser(vault)
	if abs, err := filepath.Abs(absVault); err == nil {
		absVault = abs
	}
	if realVault, err := filepath.EvalSymlinks(absVault); err == nil {
		absVault = filepath.Clean(realVault)
	}
	s := &Service{
		vault:  absVault,
		dbPath: core.VaultPaths(absVault).MemoryDB,
		clock:  func() int64 { return time.Now().Unix() },
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// Vault returns the resolved vault root path.
func (s *Service) Vault() string { return s.vault }

// DBPath returns the resolved memory.db path.
func (s *Service) DBPath() string { return s.dbPath }

// Now returns the current unix timestamp from the configured clock.
func (s *Service) Now() int64 { return s.clock() }

// BoundariesConfig loads (or returns the injected) trust-boundary configuration.
func (s *Service) BoundariesConfig() (*core.BoundariesConfig, error) {
	if s.explicitBoundaries != nil {
		return s.explicitBoundaries, nil
	}
	return core.LoadBoundariesConfig(s.vault)
}

// Scrubber returns the vault-configured sensitive content scrubber.
func (s *Service) Scrubber() *core.Scrubber {
	if s.scrubber == nil {
		s.scrubber = core.ScrubberFor(s.vault)
	}
	return s.scrubber
}

// ── Validation & Formatting Helpers ───────────────────────────────────────────

// ValidateKind validates memory kind (`preference`, `rule`, or `fact`).
func ValidateKind(kind string) (string, error) {
	cleaned := strings.TrimSpace(kind)
	if _, ok := validKinds[cleaned]; !ok {
		return "", fmt.Errorf("无效的记忆类型：%q，仅允许 preference, rule, fact", kind)
	}
	return cleaned, nil
}

// ValidateContentText validates and strips content (1..600 Unicode runes).
func ValidateContentText(content string) (string, error) {
	cleaned := strings.TrimSpace(content)
	if cleaned == "" {
		return "", errors.New("记忆内容不能为空")
	}
	if n := utf8.RuneCountInString(cleaned); n > storemem.MaxContentChars {
		return "", fmt.Errorf("记忆内容超过上限（%d > %d 字符）", n, storemem.MaxContentChars)
	}
	return cleaned, nil
}

// ValidateCanonicalKey normalizes and validates an optional canonical_key.
func ValidateCanonicalKey(raw *string) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	cleaned := strings.ToLower(strings.TrimSpace(*raw))
	if cleaned == "" {
		return nil, nil
	}
	if !canonicalKeyRE.MatchString(cleaned) {
		return nil, fmt.Errorf("无效的 canonical_key：%q", *raw)
	}
	return &cleaned, nil
}

// ValidateISOTemporal validates an optional ISO date (`YYYY-MM-DD`) or ISO datetime.
func ValidateISOTemporal(raw *string, fieldName string) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	cleaned := strings.TrimSpace(*raw)
	if cleaned == "" {
		return nil, nil
	}
	if len(cleaned) == 10 {
		if _, err := time.Parse("2006-01-02", cleaned); err != nil {
			return nil, fmt.Errorf("%s 不是合法的 ISO 日期/时间：%q", fieldName, *raw)
		}
		return &cleaned, nil
	}
	norm := cleaned
	if strings.HasSuffix(norm, "Z") {
		norm = strings.TrimSuffix(norm, "Z") + "+00:00"
	}
	for _, layout := range []string{
		time.RFC3339,
		time.RFC3339Nano,
		"2006-01-02T15:04:05",
		"2006-01-02T15:04",
		"2006-01-02 15:04:05",
	} {
		if _, err := time.Parse(layout, norm); err == nil {
			return &cleaned, nil
		}
	}
	return nil, fmt.Errorf("%s 不是合法的 ISO 日期/时间：%q", fieldName, *raw)
}

// ValidateTemporalRange ensures valid_from <= valid_until when both are present.
func ValidateTemporalRange(validFrom, validUntil *string) error {
	if validFrom == nil || validUntil == nil {
		return nil
	}
	lhs, rhs := *validFrom, *validUntil
	if len(lhs) != len(rhs) {
		if len(lhs) > 10 {
			lhs = lhs[:10]
		}
		if len(rhs) > 10 {
			rhs = rhs[:10]
		}
	}
	if lhs > rhs {
		return fmt.Errorf("时间范围无效：valid_from (%s) 晚于 valid_until (%s)", *validFrom, *validUntil)
	}
	return nil
}

// NewID generates a `<prefix>-<12 hex chars>` identifier matching Python's `secrets.token_hex(6)`.
func NewID(prefix string) string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return prefix + "-" + hex.EncodeToString(b[:])
}

func marshalNoEscape(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return strings.TrimRight(buf.String(), "\n")
}

// ComputeRequestHash reproduces Python's `json.dumps(payload, ensure_ascii=False, sort_keys=True)`
// SHA-256 hash so idempotency keys replay identically across Python and Go.
func ComputeRequestHash(op, boundary, scope, kind, contentSHA string, canonicalKey *string) string {
	var ck any
	if canonicalKey != nil {
		ck = *canonicalKey
	}
	// Alphabetical key order: boundary, canonical_key, content_sha, kind, op, scope.
	serialized := fmt.Sprintf(
		`{"boundary": %s, "canonical_key": %s, "content_sha": %s, "kind": %s, "op": %s, "scope": %s}`,
		marshalNoEscape(boundary),
		marshalNoEscape(ck),
		marshalNoEscape(contentSHA),
		marshalNoEscape(kind),
		marshalNoEscape(op),
		marshalNoEscape(scope),
	)
	sum := sha256.Sum256([]byte(serialized))
	return hex.EncodeToString(sum[:])
}

func tsToISO(ts *int64) *string {
	if ts == nil {
		return nil
	}
	s := time.Unix(*ts, 0).UTC().Format(time.RFC3339)
	return &s
}

func (s *Service) assertNotSensitive(content string) error {
	reasons := core.CheckSensitiveContent(content, s.Scrubber())
	if len(reasons) > 0 {
		return &SensitiveError{Reasons: reasons}
	}
	return nil
}

func (s *Service) embedSingle(ctx context.Context, text string) ([]byte, *int, []float32) {
	if s.embedFn == nil {
		return nil, nil, nil
	}
	vecs, err := s.embedFn(ctx, []string{text})
	if err != nil || len(vecs) == 0 || len(vecs[0]) == 0 {
		return nil, nil, nil
	}
	vec := vecs[0]
	blob, err := core.EncodeVector(vec)
	if err != nil {
		return nil, nil, nil
	}
	dim := len(vec)
	return blob, &dim, vec
}

func (s *Service) resolveContext(cwd, boundary string, scope *string, requireWrite bool) (*core.BoundaryMatch, string, error) {
	cfg, err := s.BoundariesConfig()
	if err != nil {
		return nil, "", fmt.Errorf("%w: %v", ErrBoundaryViolation, err)
	}
	var match *core.BoundaryMatch
	trimmedCWD := strings.TrimSpace(cwd)
	trimmedBoundary := strings.TrimSpace(boundary)

	if trimmedCWD != "" {
		match = storemem.ResolveCWD(trimmedCWD, cfg)
		if match == nil {
			return nil, "", fmt.Errorf(
				"%w: 目录 %s 未命中任何已配置边界或位于 deny 列表，已拒绝访问（fail-closed）",
				ErrBoundaryViolation, trimmedCWD,
			)
		}
		if trimmedBoundary != "" && trimmedBoundary != match.Boundary {
			return nil, "", fmt.Errorf(
				"%w: 跨边界请求被拒绝：boundary=%q 与目录边界 %q 不一致",
				ErrBoundaryViolation, trimmedBoundary, match.Boundary,
			)
		}
	} else if trimmedBoundary != "" {
		policy, ok := cfg.Boundaries[trimmedBoundary]
		if !ok {
			return nil, "", fmt.Errorf(
				"%w: 边界 %q 未在 boundaries.yaml 中配置，已拒绝访问（fail-closed）",
				ErrBoundaryViolation, trimmedBoundary,
			)
		}
		match = &core.BoundaryMatch{
			Boundary:   policy.Name,
			Project:    "",
			Exportable: policy.Exportable,
			AllowWrite: policy.AllowWrite,
			AllowL0:    policy.AllowL0,
		}
	} else {
		return nil, "", fmt.Errorf("%w: 必须提供 cwd 或 boundary 才能访问记忆（fail-closed）", ErrBoundaryViolation)
	}

	if requireWrite && !match.AllowWrite {
		return nil, "", fmt.Errorf("%w: 边界 %q 禁止写入记忆", ErrBoundaryViolation, match.Boundary)
	}

	rawScope := storemem.DefaultScope(match)
	if scope != nil && strings.TrimSpace(*scope) != "" {
		rawScope = strings.TrimSpace(*scope)
	}
	canonScope, _, err := storemem.ValidateScope(rawScope, match)
	if err != nil {
		return nil, "", err
	}
	return match, canonScope, nil
}

func (s *Service) resolveReadTarget(cwd, boundary, project string) (string, string, core.BoundaryPolicy, error) {
	cfg, err := s.BoundariesConfig()
	if err != nil {
		return "", "", core.BoundaryPolicy{}, fmt.Errorf("%w: %v", ErrBoundaryViolation, err)
	}
	trimmedCWD := strings.TrimSpace(cwd)
	trimmedBoundary := strings.TrimSpace(boundary)
	trimmedProject := strings.TrimSpace(project)

	if trimmedCWD != "" {
		match := storemem.ResolveCWD(trimmedCWD, cfg)
		if match == nil {
			return "", "", core.BoundaryPolicy{}, fmt.Errorf(
				"%w: 目录 %s 未命中任何已配置边界或位于 deny 列表，已拒绝读取（fail-closed）",
				ErrBoundaryViolation, trimmedCWD,
			)
		}
		if trimmedBoundary != "" && trimmedBoundary != match.Boundary {
			return "", "", core.BoundaryPolicy{}, fmt.Errorf(
				"%w: 跨边界读取被拒绝：boundary=%q 与目录边界 %q 不一致",
				ErrBoundaryViolation, trimmedBoundary, match.Boundary,
			)
		}
		effProj := trimmedProject
		if effProj == "" {
			effProj = match.Project
		}
		return match.Boundary, effProj, cfg.Boundaries[match.Boundary], nil
	}
	if trimmedBoundary != "" {
		pol, ok := cfg.Boundaries[trimmedBoundary]
		if !ok {
			return "", "", core.BoundaryPolicy{}, fmt.Errorf(
				"%w: 边界 %q 未在 boundaries.yaml 中配置，已拒绝访问（fail-closed）",
				ErrBoundaryViolation, trimmedBoundary,
			)
		}
		return pol.Name, trimmedProject, pol, nil
	}
	return "", "", core.BoundaryPolicy{}, fmt.Errorf("%w: 必须提供 cwd 或 boundary 才能读取记忆（fail-closed）", ErrBoundaryViolation)
}

// ── Internal SQL Helpers (Safe inside BEGIN IMMEDIATE) ────────────────────────

type rowScanner interface {
	Scan(dest ...any) error
}

type sqlQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func scanMemoryRow(sc rowScanner) (storemem.MemoryRecord, error) {
	var (
		rec             storemem.MemoryRecord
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
		return storemem.MemoryRecord{}, err
	}
	rec.Pinned = pinned != 0
	rec.CanonicalKey = nullStr(canonicalKey)
	rec.EvidenceRef = nullStr(evidenceRef)
	rec.ValidFrom = nullStr(validFrom)
	rec.ValidUntil = nullStr(validUntil)
	rec.ReviewAfter = nullI64(reviewAfter)
	rec.ConfirmedAt = nullI64(confirmedAt)
	rec.SupersededAt = nullI64(supersededAt)
	rec.SupersededBy = nullStr(supersededBy)
	rec.RestorableUntil = nullI64(restorableUntil)
	rec.IdempotencyKey = nullStr(idempotencyKey)
	rec.RequestHash = nullStr(requestHash)
	rec.EmbeddingModel = nullStr(embModel)
	if embDim.Valid {
		d := int(embDim.Int64)
		rec.EmbeddingDim = &d
	}
	if len(embBlob) > 0 {
		exp := 0
		if rec.EmbeddingDim != nil {
			exp = *rec.EmbeddingDim
		}
		if vec, err := core.DecodeVectorDim(embBlob, exp); err == nil {
			rec.Embedding = vec
		}
	}
	return rec, nil
}

func nullStr(ns sql.NullString) *string {
	if !ns.Valid {
		return nil
	}
	v := ns.String
	return &v
}

func nullI64(ni sql.NullInt64) *int64 {
	if !ni.Valid {
		return nil
	}
	v := ni.Int64
	return &v
}

func cleanOptStr(p *string) *string {
	if p == nil {
		return nil
	}
	t := strings.TrimSpace(*p)
	if t == "" {
		return nil
	}
	return &t
}

func fetchOriginsQ(ctx context.Context, q sqlQuerier, memoryID string) ([]storemem.OriginRecord, error) {
	rows, err := q.QueryContext(
		ctx,
		"SELECT id, memory_id, source, session_id, locator, role, quote_sha, verified, created_at FROM memory_origin WHERE memory_id = ? ORDER BY id ASC",
		memoryID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]storemem.OriginRecord, 0)
	for rows.Next() {
		var o storemem.OriginRecord
		var ver int
		if err := rows.Scan(&o.ID, &o.MemoryID, &o.Source, &o.SessionID, &o.Locator, &o.Role, &o.QuoteSHA, &ver, &o.CreatedAt); err != nil {
			return nil, err
		}
		o.Verified = ver != 0
		out = append(out, o)
	}
	return out, rows.Err()
}

func countIndependentSourcesQ(ctx context.Context, q sqlQuerier, lineageID string) (int, error) {
	var count int
	err := q.QueryRowContext(ctx, `
		SELECT COUNT(DISTINCT TRIM(mo.session_id))
		FROM memory_origin mo
		JOIN memory_item mi ON mo.memory_id = mi.id
		WHERE mi.lineage_id = ?
		  AND mo.role = 'user'
		  AND TRIM(mo.session_id) != ''
	`, lineageID).Scan(&count)
	return count, err
}

func verifyLeaseQ(ctx context.Context, q sqlQuerier, lease *LeaseSpec) (bool, error) {
	if lease == nil {
		return true, nil
	}
	var ok int
	err := q.QueryRowContext(ctx, `
		SELECT 1 FROM memory_job
		WHERE id = ? AND status = 'leased' AND lease_owner = ? AND lease_generation = ?
	`, lease.JobID, lease.Owner, lease.Generation).Scan(&ok)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func appendEventTx(
	ctx context.Context,
	conn *sql.Conn,
	ts int64,
	actor, action string,
	memoryID, lineageID, boundary *string,
	detail map[string]any,
) error {
	if detail == nil {
		detail = map[string]any{}
	}
	raw, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, `
		INSERT INTO memory_event (ts, actor, action, memory_id, lineage_id, boundary, detail)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, ts, actor, action, memoryID, lineageID, boundary, string(raw))
	return err
}

func originIsSpecific(source, sessionID, locator string) bool {
	return source != "" && (sessionID != "" || locator != "")
}

type originTriple struct {
	source    string
	sessionID string
	locator   string
}

type originQuad struct {
	source    string
	sessionID string
	locator   string
	role      string
}

func findBlockingTombstoneQ(
	ctx context.Context,
	q sqlQuerier,
	boundary, contentSHA string,
	canonicalKey *string,
	origins []storemem.OriginRecord,
	embedding []float32,
) (*storemem.TombstoneRecord, string, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT id, lineage_id, memory_id, boundary, canonical_key, content_sha,
		       embedding, embedding_dim, excluded_origins, reason,
		       hard, restorable_until, active, created_at
		FROM memory_tombstone
		WHERE boundary = ? AND active = 1
		ORDER BY id DESC
	`, boundary)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()

	incomingOrigins := make(map[originTriple]struct{}, len(origins))
	for _, o := range origins {
		if originIsSpecific(o.Source, o.SessionID, o.Locator) {
			incomingOrigins[originTriple{source: o.Source, sessionID: o.SessionID, locator: o.Locator}] = struct{}{}
		}
	}

	for rows.Next() {
		var (
			t          storemem.TombstoneRecord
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
			return nil, "", err
		}
		t.CanonicalKey = nullStr(canonKey)
		t.RestorableUntil = nullI64(restorable)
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

		// 1. Excluded origins
		if len(incomingOrigins) > 0 && len(t.ExcludedOrigins) > 0 {
			for _, ex := range t.ExcludedOrigins {
				k := originTriple{source: ex["source"], sessionID: ex["session_id"], locator: ex["locator"]}
				if originIsSpecific(k.source, k.sessionID, k.locator) {
					if _, hit := incomingOrigins[k]; hit {
						tCopy := t
						return &tCopy, "origin", nil
					}
				}
			}
		}
		// 2. Canonical key
		if canonicalKey != nil && *canonicalKey != "" && t.CanonicalKey != nil && *t.CanonicalKey == *canonicalKey {
			tCopy := t
			return &tCopy, "canonical_key", nil
		}
		// 3. Content SHA
		if contentSHA != "" && t.ContentSHA == contentSHA {
			tCopy := t
			return &tCopy, "content_sha", nil
		}
		// 4. Cosine similarity >= 0.90
		if len(embedding) > 0 && len(t.Embedding) == len(embedding) {
			sim := core.CosineSimilarity(embedding, t.Embedding)
			if sim >= storemem.TombstoneCosineThreshold {
				tCopy := t
				return &tCopy, fmt.Sprintf("cosine:%.3f", sim), nil
			}
		}
	}
	return nil, "", rows.Err()
}

func insertOriginsTx(ctx context.Context, conn *sql.Conn, memoryID string, origins []storemem.OriginRecord, now int64) error {
	for _, o := range origins {
		role := o.Role
		if role == "" {
			role = "user"
		}
		ver := 0
		if o.Verified {
			ver = 1
		}
		createdAt := o.CreatedAt
		if createdAt <= 0 {
			createdAt = now
		}
		if _, err := conn.ExecContext(ctx, `
			INSERT INTO memory_origin (
				memory_id, source, session_id, locator, role, quote_sha, verified, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		`, memoryID, o.Source, o.SessionID, o.Locator, role, o.QuoteSHA, ver, createdAt); err != nil {
			return err
		}
	}
	return nil
}

func attachUniqueOriginsTx(ctx context.Context, conn *sql.Conn, memoryID, lineageID string, origins []storemem.OriginRecord, now int64) (int, error) {
	rows, err := conn.QueryContext(ctx, `
		SELECT mo.source, mo.session_id, mo.locator, mo.role
		FROM memory_origin mo
		JOIN memory_item mi ON mo.memory_id = mi.id
		WHERE mi.lineage_id = ?
	`, lineageID)
	if err != nil {
		return 0, err
	}
	existing := make(map[originQuad]struct{})
	for rows.Next() {
		var q originQuad
		if err := rows.Scan(&q.source, &q.sessionID, &q.locator, &q.role); err != nil {
			_ = rows.Close()
			return 0, err
		}
		existing[q] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, err
	}
	_ = rows.Close()

	var toInsert []storemem.OriginRecord
	for _, o := range origins {
		role := o.Role
		if role == "" {
			role = "user"
		}
		k := originQuad{source: o.Source, sessionID: o.SessionID, locator: o.Locator, role: role}
		if _, dup := existing[k]; dup {
			continue
		}
		existing[k] = struct{}{}
		o.Role = role
		toInsert = append(toInsert, o)
	}
	if len(toInsert) > 0 {
		if err := insertOriginsTx(ctx, conn, memoryID, toInsert, now); err != nil {
			return 0, err
		}
	}
	return len(toInsert), nil
}

func collectLineageOriginsJSONTx(ctx context.Context, conn *sql.Conn, lineageID string) (string, error) {
	rows, err := conn.QueryContext(ctx, `
		SELECT DISTINCT mo.source, mo.session_id, mo.locator
		FROM memory_origin mo
		JOIN memory_item mi ON mo.memory_id = mi.id
		WHERE mi.lineage_id = ?
		ORDER BY mo.source, mo.session_id, mo.locator
	`, lineageID)
	if err != nil {
		return "[]", err
	}
	defer rows.Close()

	list := make([]map[string]string, 0)
	for rows.Next() {
		var src, sid, loc string
		if err := rows.Scan(&src, &sid, &loc); err != nil {
			return "[]", err
		}
		list = append(list, map[string]string{
			"source":     src,
			"session_id": sid,
			"locator":    loc,
		})
	}
	if err := rows.Err(); err != nil {
		return "[]", err
	}
	raw, err := json.Marshal(list)
	if err != nil {
		return "[]", err
	}
	return string(raw), nil
}

// ── Core Write Engine ─────────────────────────────────────────────────────────

type writeItemParams struct {
	op                   string
	content              string
	kind                 string
	cwd                  string
	boundary             string
	scope                *string
	canonicalKey         *string
	sourceKind           string
	status               string
	tier                 string
	pinned               bool
	evidenceRef          *string
	validFrom            *string
	validUntil           *string
	reviewAfterSet       bool
	reviewAfter          *int64
	idempotencyKey       *string
	origins              []storemem.OriginRecord
	allowResurrect       bool
	dedupExisting        bool
	attachOriginsOnDedup bool
	actor                string
	lease                *LeaseSpec
}

type writeMeta struct {
	record             storemem.MemoryRecord
	created            bool
	independentSources int
	originsAdded       int
}

func (s *Service) writeItemWithMeta(ctx context.Context, p writeItemParams) (*writeMeta, error) {
	cleanedKind, err := ValidateKind(p.kind)
	if err != nil {
		return nil, err
	}
	cleanedContent, err := ValidateContentText(p.content)
	if err != nil {
		return nil, err
	}
	if err := s.assertNotSensitive(cleanedContent); err != nil {
		return nil, err
	}
	cleanedKey, err := ValidateCanonicalKey(p.canonicalKey)
	if err != nil {
		return nil, err
	}
	cleanedFrom, err := ValidateISOTemporal(p.validFrom, "valid_from")
	if err != nil {
		return nil, err
	}
	cleanedUntil, err := ValidateISOTemporal(p.validUntil, "valid_until")
	if err != nil {
		return nil, err
	}
	if err := ValidateTemporalRange(cleanedFrom, cleanedUntil); err != nil {
		return nil, err
	}

	match, canonScope, err := s.resolveContext(p.cwd, p.boundary, p.scope, true)
	if err != nil {
		return nil, err
	}
	if p.tier == "L0" && !match.AllowL0 {
		return nil, fmt.Errorf("%w: 边界 %q 禁止提升到 L0", ErrBoundaryViolation, match.Boundary)
	}

	now := s.Now()
	contentSHA := storemem.ComputeContentSHA(cleanedContent)
	tokens := core.ComputeMemoryTokens(cleanedContent)
	embBlob, embDim, embVec := s.embedSingle(ctx, cleanedContent)
	idemKey := cleanOptStr(p.idempotencyKey)
	reqHash := ComputeRequestHash(p.op, match.Boundary, canonScope, cleanedKind, contentSHA, cleanedKey)

	var reviewAfter *int64
	if p.reviewAfterSet {
		reviewAfter = p.reviewAfter
	} else {
		v := now + int64(storemem.DefaultReviewDays[cleanedKind])*86400
		reviewAfter = &v
	}

	st, err := storemem.Open(ctx, s.dbPath)
	if err != nil {
		return nil, err
	}
	defer st.Close()

	var (
		result     *writeMeta
		blockedErr *TombstoneError
	)

	txErr := core.WithImmediateTx(ctx, st.DB(), func(ctx context.Context, conn *sql.Conn) error {
		if p.lease != nil {
			ok, err := verifyLeaseQ(ctx, conn, p.lease)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("%w: 任务 #%d 租约已失效或已被接管，拒绝写入记忆", ErrVersionConflict, p.lease.JobID)
			}
		}

		if idemKey != nil {
			row := conn.QueryRowContext(ctx, "SELECT "+memoryItemSelectCols+" FROM memory_item WHERE idempotency_key = ?", *idemKey)
			existing, scanErr := scanMemoryRow(row)
			if scanErr == nil {
				if existing.RequestHash != nil && *existing.RequestHash == reqHash && existing.Boundary == match.Boundary {
					origins, err := fetchOriginsQ(ctx, conn, existing.ID)
					if err != nil {
						return err
					}
					existing.Origins = origins
					ind, err := countIndependentSourcesQ(ctx, conn, existing.LineageID)
					if err != nil {
						return err
					}
					result = &writeMeta{
						record:             existing,
						created:            false,
						independentSources: ind,
						originsAdded:       0,
					}
					return nil
				}
				return fmt.Errorf("%w: 幂等键 %q 已被不同内容或边界使用", ErrIdempotencyConflict, *idemKey)
			}
			if !errors.Is(scanErr, sql.ErrNoRows) {
				return scanErr
			}
		}

		tomb, matchType, err := findBlockingTombstoneQ(ctx, conn, match.Boundary, contentSHA, cleanedKey, p.origins, embVec)
		if err != nil {
			return err
		}
		if tomb != nil && !p.allowResurrect {
			bnd := match.Boundary
			lin := tomb.LineageID
			if err := appendEventTx(ctx, conn, now, p.actor, "resurrection_blocked", nil, &lin, &bnd, map[string]any{
				"tombstone_id": tomb.ID,
				"match_type":   matchType,
				"op":           p.op,
				"scope":        canonScope,
			}); err != nil {
				return err
			}
			blockedErr = &TombstoneError{TombstoneID: tomb.ID, MatchType: matchType}
			return nil // commit audit event before surfacing ErrTombstoneBlocked!
		}

		if p.dedupExisting {
			dupRow := conn.QueryRowContext(ctx, `
				SELECT `+memoryItemSelectCols+` FROM memory_item
				WHERE boundary = ? AND scope = ? AND content_sha = ?
				  AND status IN ('active', 'candidate')
				ORDER BY created_at ASC, id ASC
				LIMIT 1
			`, match.Boundary, canonScope, contentSHA)
			dup, scanErr := scanMemoryRow(dupRow)
			if scanErr == nil {
				addedOrigins := 0
				if p.attachOriginsOnDedup && len(p.origins) > 0 {
					addedOrigins, err = attachUniqueOriginsTx(ctx, conn, dup.ID, dup.LineageID, p.origins, now)
					if err != nil {
						return err
					}
				}
				ind, err := countIndependentSourcesQ(ctx, conn, dup.LineageID)
				if err != nil {
					return err
				}
				if addedOrigins > 0 {
					mid, lid, bnd := dup.ID, dup.LineageID, match.Boundary
					if err := appendEventTx(ctx, conn, now, p.actor, p.op+"_origin_attached", &mid, &lid, &bnd, map[string]any{
						"origins_added":       addedOrigins,
						"independent_sources": ind,
					}); err != nil {
						return err
					}
				}
				origins, err := fetchOriginsQ(ctx, conn, dup.ID)
				if err != nil {
					return err
				}
				dup.Origins = origins
				result = &writeMeta{
					record:             dup,
					created:            false,
					independentSources: ind,
					originsAdded:       addedOrigins,
				}
				return nil
			}
			if !errors.Is(scanErr, sql.ErrNoRows) {
				return scanErr
			}
		}

		memID := NewID("mem")
		lineageID := NewID("lin")
		var confirmedAt *int64
		if p.status == "active" {
			c := now
			confirmedAt = &c
		}
		var reqHashPtr *string
		if idemKey != nil {
			rh := reqHash
			reqHashPtr = &rh
		}
		var embModelPtr *string
		if len(embBlob) > 0 && s.embeddingModel != "" {
			m := s.embeddingModel
			embModelPtr = &m
		}
		pinnedInt := 0
		if p.pinned {
			pinnedInt = 1
		}

		var embBlobArg, embDimArg any
		if len(embBlob) > 0 {
			embBlobArg = embBlob
			embDimArg = *embDim
		}

		if _, err := conn.ExecContext(ctx, `
			INSERT INTO memory_item (
				id, lineage_id, version, kind, content, canonical_key,
				boundary, scope, source_kind, status, tier, pinned,
				evidence_ref, valid_from, valid_until, review_after,
				created_at, confirmed_at, superseded_at, superseded_by,
				restorable_until, idempotency_key, request_hash,
				content_sha, tokens, embedding, embedding_dim, embedding_model
			) VALUES (
				?, ?, 1, ?, ?, ?,
				?, ?, ?, ?, ?, ?,
				?, ?, ?, ?,
				?, ?, NULL, NULL,
				NULL, ?, ?,
				?, ?, ?, ?, ?
			)
		`,
			memID, lineageID, cleanedKind, cleanedContent, cleanedKey,
			match.Boundary, canonScope, p.sourceKind, p.status, p.tier, pinnedInt,
			cleanOptStr(p.evidenceRef), cleanedFrom, cleanedUntil, reviewAfter,
			now, confirmedAt, idemKey, reqHashPtr,
			contentSHA, tokens, embBlobArg, embDimArg, embModelPtr,
		); err != nil {
			return err
		}

		var addedOrigins int
		if p.attachOriginsOnDedup {
			addedOrigins, err = attachUniqueOriginsTx(ctx, conn, memID, lineageID, p.origins, now)
			if err != nil {
				return err
			}
		} else {
			if err := insertOriginsTx(ctx, conn, memID, p.origins, now); err != nil {
				return err
			}
			addedOrigins = len(p.origins)
		}

		ind, err := countIndependentSourcesQ(ctx, conn, lineageID)
		if err != nil {
			return err
		}

		detail := map[string]any{
			"kind":        cleanedKind,
			"scope":       canonScope,
			"status":      p.status,
			"tier":        p.tier,
			"source_kind": p.sourceKind,
		}
		if p.attachOriginsOnDedup {
			detail["independent_sources"] = ind
		}
		if tomb != nil && p.allowResurrect {
			detail["resurrected_over_tombstone"] = tomb.ID
		}
		bnd := match.Boundary
		if err := appendEventTx(ctx, conn, now, p.actor, p.op, &memID, &lineageID, &bnd, detail); err != nil {
			return err
		}

		row := conn.QueryRowContext(ctx, "SELECT "+memoryItemSelectCols+" FROM memory_item WHERE id = ?", memID)
		rec, err := scanMemoryRow(row)
		if err != nil {
			return err
		}
		origins, err := fetchOriginsQ(ctx, conn, memID)
		if err != nil {
			return err
		}
		rec.Origins = origins
		result = &writeMeta{
			record:             rec,
			created:            true,
			independentSources: ind,
			originsAdded:       addedOrigins,
		}
		return nil
	})
	if txErr != nil {
		return nil, txErr
	}
	if blockedErr != nil {
		return nil, blockedErr
	}
	return result, nil
}

// ── Public Mutation Operations ────────────────────────────────────────────────

type AddOptions struct {
	Kind           string
	CWD            string
	Boundary       string
	Scope          *string
	CanonicalKey   *string
	PromoteL0      bool
	Pinned         bool
	EvidenceRef    *string
	ValidFrom      *string
	ValidUntil     *string
	ReviewAfterSet bool
	ReviewAfter    *int64
	IdempotencyKey *string
	Origins        []storemem.OriginRecord
	AllowResurrect bool
	Actor          string
}

// Add writes a human-trusted active memory (`source_kind="user_explicit"`, `status="active"`).
func (s *Service) Add(ctx context.Context, content string, opts AddOptions) (*storemem.MemoryRecord, error) {
	tier := "L1"
	if opts.PromoteL0 {
		tier = "L0"
	}
	actor := opts.Actor
	if actor == "" {
		actor = "cli"
	}
	meta, err := s.writeItemWithMeta(ctx, writeItemParams{
		op:             "add",
		content:        content,
		kind:           opts.Kind,
		cwd:            opts.CWD,
		boundary:       opts.Boundary,
		scope:          opts.Scope,
		canonicalKey:   opts.CanonicalKey,
		sourceKind:     "user_explicit",
		status:         "active",
		tier:           tier,
		pinned:         opts.Pinned,
		evidenceRef:    opts.EvidenceRef,
		validFrom:      opts.ValidFrom,
		validUntil:     opts.ValidUntil,
		reviewAfterSet: opts.ReviewAfterSet,
		reviewAfter:    opts.ReviewAfter,
		idempotencyKey: opts.IdempotencyKey,
		origins:        opts.Origins,
		allowResurrect: opts.AllowResurrect,
		dedupExisting:  false,
		actor:          actor,
	})
	if err != nil {
		return nil, err
	}
	return &meta.record, nil
}

type ProposeOptions struct {
	Kind           string
	CWD            string
	Boundary       string
	Scope          *string
	CanonicalKey   *string
	EvidenceRef    *string
	ValidFrom      *string
	ValidUntil     *string
	ReviewAfterSet bool
	ReviewAfter    *int64
	IdempotencyKey *string
	Origins        []storemem.OriginRecord
	Actor          string
}

// Propose writes an untrusted candidate proposal (`status="candidate"`, `tier="L1"`, `source_kind="user_claimed"`).
func (s *Service) Propose(ctx context.Context, content string, opts ProposeOptions) (*storemem.MemoryRecord, error) {
	actor := opts.Actor
	if actor == "" {
		actor = "cli"
	}
	meta, err := s.writeItemWithMeta(ctx, writeItemParams{
		op:             "propose",
		content:        content,
		kind:           opts.Kind,
		cwd:            opts.CWD,
		boundary:       opts.Boundary,
		scope:          opts.Scope,
		canonicalKey:   opts.CanonicalKey,
		sourceKind:     "user_claimed",
		status:         "candidate",
		tier:           "L1",
		pinned:         false,
		evidenceRef:    opts.EvidenceRef,
		validFrom:      opts.ValidFrom,
		validUntil:     opts.ValidUntil,
		reviewAfterSet: opts.ReviewAfterSet,
		reviewAfter:    opts.ReviewAfter,
		idempotencyKey: opts.IdempotencyKey,
		origins:        opts.Origins,
		allowResurrect: false,
		dedupExisting:  true,
		actor:          actor,
	})
	if err != nil {
		return nil, err
	}
	return &meta.record, nil
}

type ImportedOptions struct {
	Kind         string
	Boundary     string
	Scope        string
	CanonicalKey *string
	Origins      []storemem.OriginRecord
	Actor        string
}

// AddImported writes an imported candidate memory (`source_kind="imported"`, `status="candidate"`, `tier="L1"`).
func (s *Service) AddImported(ctx context.Context, content string, opts ImportedOptions) (*storemem.MemoryRecord, bool, error) {
	actor := opts.Actor
	if actor == "" {
		actor = "importer"
	}
	sc := opts.Scope
	meta, err := s.writeItemWithMeta(ctx, writeItemParams{
		op:             "import",
		content:        content,
		kind:           opts.Kind,
		boundary:       opts.Boundary,
		scope:          &sc,
		canonicalKey:   opts.CanonicalKey,
		sourceKind:     "imported",
		status:         "candidate",
		tier:           "L1",
		pinned:         false,
		origins:        opts.Origins,
		allowResurrect: false,
		dedupExisting:  true,
		actor:          actor,
	})
	if err != nil {
		return nil, false, err
	}
	return &meta.record, meta.created, nil
}

type ExtractedOptions struct {
	Kind           string
	Boundary       string
	CWD            string
	Scope          *string
	CanonicalKey   *string
	EvidenceRef    *string
	ValidFrom      *string
	ValidUntil     *string
	IdempotencyKey *string
	Origins        []storemem.OriginRecord
	Actor          string
	Lease          *LeaseSpec
}

// AddExtracted writes a shadow-extracted candidate memory (`source_kind="extracted"`, `status="candidate"`, `tier="L1"`).
func (s *Service) AddExtracted(ctx context.Context, content string, opts ExtractedOptions) (*storemem.MemoryRecord, bool, int, error) {
	meta, err := s.addExtractedWithMeta(ctx, content, opts)
	if err != nil {
		return nil, false, 0, err
	}
	return &meta.record, meta.created, meta.independentSources, nil
}

func (s *Service) addExtractedWithMeta(ctx context.Context, content string, opts ExtractedOptions) (*writeMeta, error) {
	actor := opts.Actor
	if actor == "" {
		actor = "extractor"
	}
	return s.writeItemWithMeta(ctx, writeItemParams{
		op:                   "extract",
		content:              content,
		kind:                 opts.Kind,
		cwd:                  opts.CWD,
		boundary:             opts.Boundary,
		scope:                opts.Scope,
		canonicalKey:         opts.CanonicalKey,
		sourceKind:           "extracted",
		status:               "candidate",
		tier:                 "L1",
		pinned:               false,
		evidenceRef:          opts.EvidenceRef,
		validFrom:            opts.ValidFrom,
		validUntil:           opts.ValidUntil,
		idempotencyKey:       opts.IdempotencyKey,
		origins:              opts.Origins,
		allowResurrect:       false,
		dedupExisting:        true,
		attachOriginsOnDedup: true,
		actor:                actor,
		lease:                opts.Lease,
	})
}

type ConfirmOptions struct {
	PromoteL0    bool
	SupersedesID *string
	Pinned       *bool
	Scope        *string
	Boundary     string
	Actor        string
}

// Confirm transitions a `candidate` or `disputed` memory to `active`.
func (s *Service) Confirm(ctx context.Context, memoryID string, opts ConfirmOptions) (*storemem.MemoryRecord, error) {
	actor := opts.Actor
	if actor == "" {
		actor = "cli"
	}
	now := s.Now()
	cfg, err := s.BoundariesConfig()
	if err != nil {
		return nil, err
	}

	st, err := storemem.Open(ctx, s.dbPath)
	if err != nil {
		return nil, err
	}
	defer st.Close()

	var updated storemem.MemoryRecord
	txErr := core.WithImmediateTx(ctx, st.DB(), func(ctx context.Context, conn *sql.Conn) error {
		row := conn.QueryRowContext(ctx, "SELECT "+memoryItemSelectCols+" FROM memory_item WHERE id = ?", memoryID)
		cur, scanErr := scanMemoryRow(row)
		if errors.Is(scanErr, sql.ErrNoRows) {
			return fmt.Errorf("%w: 未找到记忆：%s", ErrNotFound, memoryID)
		}
		if scanErr != nil {
			return scanErr
		}
		if opts.Boundary != "" && cur.Boundary != opts.Boundary {
			return fmt.Errorf("%w: 跨边界确认被拒绝：记忆属于 %q，当前边界为 %q", ErrBoundaryViolation, cur.Boundary, opts.Boundary)
		}
		if cur.Status != "candidate" && cur.Status != "disputed" {
			return fmt.Errorf("%w: 仅 candidate/disputed 状态可确认，当前状态为 %q", ErrVersionConflict, cur.Status)
		}

		policy, hasPolicy := cfg.Boundaries[cur.Boundary]
		newTier := cur.Tier
		if opts.PromoteL0 {
			if hasPolicy && !policy.AllowL0 {
				return fmt.Errorf("%w: 边界 %q 禁止提升到 L0", ErrBoundaryViolation, cur.Boundary)
			}
			newTier = "L0"
		}

		oldScope := cur.Scope
		newScope := oldScope
		if opts.Scope != nil && strings.TrimSpace(*opts.Scope) != "" {
			if !hasPolicy {
				return fmt.Errorf("%w: 未知边界：%q", ErrBoundaryViolation, cur.Boundary)
			}
			scopeMatch := &core.BoundaryMatch{
				Boundary:   policy.Name,
				Exportable: policy.Exportable,
				AllowWrite: policy.AllowWrite,
				AllowL0:    policy.AllowL0,
			}
			validated, _, err := storemem.ValidateScope(*opts.Scope, scopeMatch)
			if err != nil {
				return err
			}
			newScope = validated
		}

		newPinned := cur.Pinned
		if opts.Pinned != nil {
			newPinned = *opts.Pinned
		}

		supID := cleanOptStr(opts.SupersedesID)
		if supID != nil {
			if *supID == memoryID {
				return errors.New("supersedes_id 不能指向自身")
			}
			var oldBnd string
			err := conn.QueryRowContext(ctx, "SELECT boundary FROM memory_item WHERE id = ?", *supID).Scan(&oldBnd)
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: 未找到被替代的旧记忆：%s", ErrNotFound, *supID)
			}
			if err != nil {
				return err
			}
			if oldBnd != cur.Boundary {
				return fmt.Errorf("%w: 禁止跨边界替代：%q != %q", ErrBoundaryViolation, oldBnd, cur.Boundary)
			}
			if _, err := conn.ExecContext(ctx, `
				UPDATE memory_item
				SET status = 'superseded', superseded_at = ?, superseded_by = ?
				WHERE id = ?
			`, now, memoryID, *supID); err != nil {
				return err
			}
		}

		pinnedInt := 0
		if newPinned {
			pinnedInt = 1
		}
		if _, err := conn.ExecContext(ctx, `
			UPDATE memory_item
			SET status = 'active', confirmed_at = ?, tier = ?, pinned = ?, scope = ?
			WHERE id = ?
		`, now, newTier, pinnedInt, newScope, memoryID); err != nil {
			return err
		}

		detail := map[string]any{
			"promote_l0":    opts.PromoteL0,
			"tier":          newTier,
			"supersedes_id": supID,
		}
		if newScope != oldScope {
			detail["old_scope"] = oldScope
			detail["scope"] = newScope
		}
		mid, lid, bnd := memoryID, cur.LineageID, cur.Boundary
		if err := appendEventTx(ctx, conn, now, actor, "confirm", &mid, &lid, &bnd, detail); err != nil {
			return err
		}

		updRow := conn.QueryRowContext(ctx, "SELECT "+memoryItemSelectCols+" FROM memory_item WHERE id = ?", memoryID)
		rec, err := scanMemoryRow(updRow)
		if err != nil {
			return err
		}
		rec.Origins, err = fetchOriginsQ(ctx, conn, memoryID)
		if err != nil {
			return err
		}
		updated = rec
		return nil
	})
	if txErr != nil {
		return nil, txErr
	}
	return &updated, nil
}

type RejectOptions struct {
	Reason   string
	Boundary string
	Actor    string
}

// Reject rejects a `candidate` or `disputed` memory and records an active hard tombstone.
func (s *Service) Reject(ctx context.Context, memoryID string, opts RejectOptions) (*storemem.MemoryRecord, error) {
	actor := opts.Actor
	if actor == "" {
		actor = "cli"
	}
	now := s.Now()
	st, err := storemem.Open(ctx, s.dbPath)
	if err != nil {
		return nil, err
	}
	defer st.Close()

	var updated storemem.MemoryRecord
	txErr := core.WithImmediateTx(ctx, st.DB(), func(ctx context.Context, conn *sql.Conn) error {
		row := conn.QueryRowContext(ctx, "SELECT "+memoryItemSelectCols+" FROM memory_item WHERE id = ?", memoryID)
		cur, scanErr := scanMemoryRow(row)
		if errors.Is(scanErr, sql.ErrNoRows) {
			return fmt.Errorf("%w: 未找到记忆：%s", ErrNotFound, memoryID)
		}
		if scanErr != nil {
			return scanErr
		}
		if opts.Boundary != "" && cur.Boundary != opts.Boundary {
			return fmt.Errorf("%w: 跨边界拒绝被拒绝：记忆属于 %q，当前边界为 %q", ErrBoundaryViolation, cur.Boundary, opts.Boundary)
		}
		if cur.Status != "candidate" && cur.Status != "disputed" {
			return fmt.Errorf("%w: 仅 candidate/disputed 状态可执行 reject，当前状态为 %q", ErrVersionConflict, cur.Status)
		}

		exclJSON, err := collectLineageOriginsJSONTx(ctx, conn, cur.LineageID)
		if err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, "UPDATE memory_item SET status = 'tombstoned', restorable_until = NULL WHERE id = ?", memoryID); err != nil {
			return err
		}

		var embBlobArg, embDimArg any
		if len(cur.Embedding) > 0 {
			if b, encErr := core.EncodeVector(cur.Embedding); encErr == nil {
				embBlobArg = b
				embDimArg = len(cur.Embedding)
			}
		}
		if _, err := conn.ExecContext(ctx, `
			INSERT INTO memory_tombstone (
				lineage_id, memory_id, boundary, canonical_key, content_sha,
				embedding, embedding_dim, excluded_origins, reason,
				hard, restorable_until, active, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 1, NULL, 1, ?)
		`, cur.LineageID, memoryID, cur.Boundary, cur.CanonicalKey, cur.ContentSHA,
			embBlobArg, embDimArg, exclJSON, opts.Reason, now); err != nil {
			return err
		}

		mid, lid, bnd := memoryID, cur.LineageID, cur.Boundary
		if err := appendEventTx(ctx, conn, now, actor, "reject", &mid, &lid, &bnd, map[string]any{"reason": opts.Reason}); err != nil {
			return err
		}

		updRow := conn.QueryRowContext(ctx, "SELECT "+memoryItemSelectCols+" FROM memory_item WHERE id = ?", memoryID)
		rec, err := scanMemoryRow(updRow)
		if err != nil {
			return err
		}
		rec.Origins, err = fetchOriginsQ(ctx, conn, memoryID)
		if err != nil {
			return err
		}
		updated = rec
		return nil
	})
	if txErr != nil {
		return nil, txErr
	}
	return &updated, nil
}

type CorrectOptions struct {
	ExpectedVersion *int
	ValidFromSet    bool
	ValidFrom       *string
	ValidUntilSet   bool
	ValidUntil      *string
	Boundary        string
	Actor           string
}

// Correct creates a new immutable revision superseding memoryID with optional optimistic CAS.
func (s *Service) Correct(ctx context.Context, memoryID, newContent string, opts CorrectOptions) (*storemem.MemoryRecord, error) {
	cleanedContent, err := ValidateContentText(newContent)
	if err != nil {
		return nil, err
	}
	if err := s.assertNotSensitive(cleanedContent); err != nil {
		return nil, err
	}
	var cleanedFrom, cleanedUntil *string
	if opts.ValidFromSet {
		cleanedFrom, err = ValidateISOTemporal(opts.ValidFrom, "valid_from")
		if err != nil {
			return nil, err
		}
	}
	if opts.ValidUntilSet {
		cleanedUntil, err = ValidateISOTemporal(opts.ValidUntil, "valid_until")
		if err != nil {
			return nil, err
		}
	}

	actor := opts.Actor
	if actor == "" {
		actor = "cli"
	}
	now := s.Now()
	contentSHA := storemem.ComputeContentSHA(cleanedContent)
	tokens := core.ComputeMemoryTokens(cleanedContent)
	embBlob, embDim, _ := s.embedSingle(ctx, cleanedContent)

	st, err := storemem.Open(ctx, s.dbPath)
	if err != nil {
		return nil, err
	}
	defer st.Close()

	var created storemem.MemoryRecord
	txErr := core.WithImmediateTx(ctx, st.DB(), func(ctx context.Context, conn *sql.Conn) error {
		row := conn.QueryRowContext(ctx, "SELECT "+memoryItemSelectCols+" FROM memory_item WHERE id = ?", memoryID)
		cur, scanErr := scanMemoryRow(row)
		if errors.Is(scanErr, sql.ErrNoRows) {
			return fmt.Errorf("%w: 未找到记忆：%s", ErrNotFound, memoryID)
		}
		if scanErr != nil {
			return scanErr
		}
		if opts.Boundary != "" && cur.Boundary != opts.Boundary {
			return fmt.Errorf("%w: 跨边界修订被拒绝：记忆属于 %q，当前边界为 %q", ErrBoundaryViolation, cur.Boundary, opts.Boundary)
		}
		if cur.Status != "active" {
			return fmt.Errorf("%w: 仅 active 状态可修订，记忆 %s 当前状态为 %q", ErrVersionConflict, memoryID, cur.Status)
		}
		if opts.ExpectedVersion != nil && cur.Version != *opts.ExpectedVersion {
			return fmt.Errorf("%w: 版本冲突：期望版本 %d，当前版本为 %d", ErrVersionConflict, *opts.ExpectedVersion, cur.Version)
		}

		nextFrom := cur.ValidFrom
		if opts.ValidFromSet {
			nextFrom = cleanedFrom
		}
		nextUntil := cur.ValidUntil
		if opts.ValidUntilSet {
			nextUntil = cleanedUntil
		}
		if err := ValidateTemporalRange(nextFrom, nextUntil); err != nil {
			return err
		}

		newID := NewID("mem")
		newVersion := cur.Version + 1
		nextReviewAfter := now + int64(storemem.DefaultReviewDays[cur.Kind])*86400

		res, err := conn.ExecContext(ctx, `
			UPDATE memory_item
			SET status = 'superseded', superseded_at = ?, superseded_by = ?
			WHERE id = ? AND status = 'active' AND version = ?
		`, now, newID, memoryID, cur.Version)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return fmt.Errorf("%w: 并发修订冲突：记忆 %s 已被其他操作更新", ErrVersionConflict, memoryID)
		}

		pinnedInt := 0
		if cur.Pinned {
			pinnedInt = 1
		}
		var embBlobArg, embDimArg, embModelArg any
		if len(embBlob) > 0 {
			embBlobArg = embBlob
			embDimArg = *embDim
			if s.embeddingModel != "" {
				embModelArg = s.embeddingModel
			}
		}

		if _, err := conn.ExecContext(ctx, `
			INSERT INTO memory_item (
				id, lineage_id, version, kind, content, canonical_key,
				boundary, scope, source_kind, status, tier, pinned,
				evidence_ref, valid_from, valid_until, review_after,
				created_at, confirmed_at, superseded_at, superseded_by,
				restorable_until, idempotency_key, request_hash,
				content_sha, tokens, embedding, embedding_dim, embedding_model
			) VALUES (
				?, ?, ?, ?, ?, ?,
				?, ?, 'user_explicit', 'active', ?, ?,
				?, ?, ?, ?,
				?, ?, NULL, NULL,
				NULL, NULL, NULL,
				?, ?, ?, ?, ?
			)
		`,
			newID, cur.LineageID, newVersion, cur.Kind, cleanedContent, cur.CanonicalKey,
			cur.Boundary, cur.Scope, cur.Tier, pinnedInt,
			cur.EvidenceRef, nextFrom, nextUntil, nextReviewAfter,
			now, now, contentSHA, tokens, embBlobArg, embDimArg, embModelArg,
		); err != nil {
			return err
		}

		lid, bnd := cur.LineageID, cur.Boundary
		if err := appendEventTx(ctx, conn, now, actor, "correct", &newID, &lid, &bnd, map[string]any{
			"old_id":      memoryID,
			"old_version": cur.Version,
			"new_version": newVersion,
		}); err != nil {
			return err
		}

		newRow := conn.QueryRowContext(ctx, "SELECT "+memoryItemSelectCols+" FROM memory_item WHERE id = ?", newID)
		rec, err := scanMemoryRow(newRow)
		if err != nil {
			return err
		}
		rec.Origins = []storemem.OriginRecord{}
		created = rec
		return nil
	})
	if txErr != nil {
		return nil, txErr
	}
	return &created, nil
}

type ForgetOptions struct {
	Reason   string
	Hard     bool
	Boundary string
	Actor    string
}

// Forget suppresses (30-day reversible) or permanently tombstones (`Hard=true`) a memory.
func (s *Service) Forget(ctx context.Context, memoryID string, opts ForgetOptions) (*storemem.MemoryRecord, error) {
	actor := opts.Actor
	if actor == "" {
		actor = "cli"
	}
	now := s.Now()
	st, err := storemem.Open(ctx, s.dbPath)
	if err != nil {
		return nil, err
	}
	defer st.Close()

	var updated storemem.MemoryRecord
	txErr := core.WithImmediateTx(ctx, st.DB(), func(ctx context.Context, conn *sql.Conn) error {
		row := conn.QueryRowContext(ctx, "SELECT "+memoryItemSelectCols+" FROM memory_item WHERE id = ?", memoryID)
		cur, scanErr := scanMemoryRow(row)
		if errors.Is(scanErr, sql.ErrNoRows) {
			return fmt.Errorf("%w: 未找到记忆：%s", ErrNotFound, memoryID)
		}
		if scanErr != nil {
			return scanErr
		}
		if opts.Boundary != "" && cur.Boundary != opts.Boundary {
			return fmt.Errorf("%w: 跨边界遗忘被拒绝：记忆属于 %q，当前边界为 %q", ErrBoundaryViolation, cur.Boundary, opts.Boundary)
		}
		if cur.Status == "tombstoned" && !opts.Hard {
			return fmt.Errorf("%w: 永久删除（tombstoned）的记忆不能降级为可恢复状态", ErrVersionConflict)
		}

		exclJSON, err := collectLineageOriginsJSONTx(ctx, conn, cur.LineageID)
		if err != nil {
			return err
		}

		newStatus := "suppressed"
		var restorableUntil *int64
		hardInt := 0
		action := "forget_soft"
		if opts.Hard {
			newStatus = "tombstoned"
			hardInt = 1
			action = "forget_hard"
			if _, err := conn.ExecContext(ctx, "UPDATE memory_tombstone SET active = 0 WHERE memory_id = ? AND hard = 0", memoryID); err != nil {
				return err
			}
		} else {
			v := now + storemem.DefaultReversibleTTLDays*86400
			restorableUntil = &v
		}

		if _, err := conn.ExecContext(ctx, "UPDATE memory_item SET status = ?, restorable_until = ? WHERE id = ?", newStatus, restorableUntil, memoryID); err != nil {
			return err
		}

		var embBlobArg, embDimArg any
		if len(cur.Embedding) > 0 {
			if b, encErr := core.EncodeVector(cur.Embedding); encErr == nil {
				embBlobArg = b
				embDimArg = len(cur.Embedding)
			}
		}
		if _, err := conn.ExecContext(ctx, `
			INSERT INTO memory_tombstone (
				lineage_id, memory_id, boundary, canonical_key, content_sha,
				embedding, embedding_dim, excluded_origins, reason,
				hard, restorable_until, active, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?)
		`, cur.LineageID, memoryID, cur.Boundary, cur.CanonicalKey, cur.ContentSHA,
			embBlobArg, embDimArg, exclJSON, opts.Reason, hardInt, restorableUntil, now); err != nil {
			return err
		}

		mid, lid, bnd := memoryID, cur.LineageID, cur.Boundary
		if err := appendEventTx(ctx, conn, now, actor, action, &mid, &lid, &bnd, map[string]any{
			"reason":           opts.Reason,
			"hard":             opts.Hard,
			"restorable_until": restorableUntil,
		}); err != nil {
			return err
		}

		updRow := conn.QueryRowContext(ctx, "SELECT "+memoryItemSelectCols+" FROM memory_item WHERE id = ?", memoryID)
		rec, err := scanMemoryRow(updRow)
		if err != nil {
			return err
		}
		rec.Origins, err = fetchOriginsQ(ctx, conn, memoryID)
		if err != nil {
			return err
		}
		updated = rec
		return nil
	})
	if txErr != nil {
		return nil, txErr
	}
	return &updated, nil
}

type RestoreOptions struct {
	Boundary string
	Actor    string
}

// Restore reactivates a reversibly suppressed memory within its restorable window.
func (s *Service) Restore(ctx context.Context, memoryID string, opts RestoreOptions) (*storemem.MemoryRecord, error) {
	actor := opts.Actor
	if actor == "" {
		actor = "cli"
	}
	now := s.Now()
	st, err := storemem.Open(ctx, s.dbPath)
	if err != nil {
		return nil, err
	}
	defer st.Close()

	var updated storemem.MemoryRecord
	txErr := core.WithImmediateTx(ctx, st.DB(), func(ctx context.Context, conn *sql.Conn) error {
		row := conn.QueryRowContext(ctx, "SELECT "+memoryItemSelectCols+" FROM memory_item WHERE id = ?", memoryID)
		cur, scanErr := scanMemoryRow(row)
		if errors.Is(scanErr, sql.ErrNoRows) {
			return fmt.Errorf("%w: 未找到记忆：%s", ErrNotFound, memoryID)
		}
		if scanErr != nil {
			return scanErr
		}
		if opts.Boundary != "" && cur.Boundary != opts.Boundary {
			return fmt.Errorf("%w: 跨边界恢复被拒绝：记忆属于 %q，当前边界为 %q", ErrBoundaryViolation, cur.Boundary, opts.Boundary)
		}
		if cur.Status == "tombstoned" {
			return fmt.Errorf("%w: 永久删除（tombstoned）的记忆不可恢复", ErrVersionConflict)
		}
		if cur.Status != "suppressed" {
			return fmt.Errorf("%w: 仅 suppressed 状态可恢复，当前状态为 %q", ErrVersionConflict, cur.Status)
		}
		if cur.RestorableUntil == nil || now > *cur.RestorableUntil {
			return fmt.Errorf("%w: 已超过可恢复时间窗口，无法恢复", ErrVersionConflict)
		}

		if _, err := conn.ExecContext(ctx, "UPDATE memory_item SET status = 'active', restorable_until = NULL WHERE id = ?", memoryID); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, "UPDATE memory_tombstone SET active = 0 WHERE memory_id = ? AND hard = 0 AND active = 1", memoryID); err != nil {
			return err
		}

		mid, lid, bnd := memoryID, cur.LineageID, cur.Boundary
		if err := appendEventTx(ctx, conn, now, actor, "restore", &mid, &lid, &bnd, map[string]any{}); err != nil {
			return err
		}

		updRow := conn.QueryRowContext(ctx, "SELECT "+memoryItemSelectCols+" FROM memory_item WHERE id = ?", memoryID)
		rec, err := scanMemoryRow(updRow)
		if err != nil {
			return err
		}
		rec.Origins, err = fetchOriginsQ(ctx, conn, memoryID)
		if err != nil {
			return err
		}
		updated = rec
		return nil
	})
	if txErr != nil {
		return nil, txErr
	}
	return &updated, nil
}

// ── Read-Only Operations (`OpenReadOnly`) ─────────────────────────────────────

// GetMemory fetches a single visible memory strictly inside the caller's trust boundary.
func (s *Service) GetMemory(ctx context.Context, memoryID, cwd, boundary string) (*storemem.MemoryRecord, error) {
	resolvedBoundary, _, _, err := s.resolveReadTarget(cwd, boundary, "")
	if err != nil {
		return nil, err
	}
	st, err := storemem.OpenReadOnly(ctx, s.dbPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: 未找到记忆：%s", ErrNotFound, memoryID)
		}
		return nil, err
	}
	defer st.Close()
	return st.GetMemory(ctx, memoryID, resolvedBoundary)
}

type RecallInput struct {
	Query             string
	CWD               string
	Boundary          string
	Project           string
	Kind              string
	Limit             int
	IncludeCandidates bool
	IncludeHistory    bool
	AsOf              string
}

// Recall executes boundary-isolated hybrid FTS5 + optional cosine RRF recall.
func (s *Service) Recall(ctx context.Context, in RecallInput) ([]storemem.RecallResult, error) {
	resolvedBoundary, resolvedProject, _, err := s.resolveReadTarget(in.CWD, in.Boundary, in.Project)
	if err != nil {
		return nil, err
	}
	cleanedKind := strings.TrimSpace(in.Kind)
	if cleanedKind != "" {
		if _, err := ValidateKind(cleanedKind); err != nil {
			return nil, err
		}
	}
	var asOfPtr *string
	if strings.TrimSpace(in.AsOf) != "" {
		raw := in.AsOf
		asOfPtr, err = ValidateISOTemporal(&raw, "as_of")
		if err != nil {
			return nil, err
		}
	}
	if in.Limit < 0 {
		return []storemem.RecallResult{}, nil
	}

	st, err := storemem.OpenReadOnly(ctx, s.dbPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []storemem.RecallResult{}, nil
		}
		return nil, err
	}
	defer st.Close()

	var qEmb []float32
	if trimmedQ := strings.TrimSpace(in.Query); trimmedQ != "" {
		if s.queryEmbedFn != nil {
			if vec, qErr := s.queryEmbedFn(ctx, trimmedQ); qErr == nil && len(vec) > 0 {
				qEmb = vec
			}
		} else if s.embedFn != nil {
			_, _, qEmb = s.embedSingle(ctx, trimmedQ)
		}
	}
	asOf := ""
	if asOfPtr != nil {
		asOf = *asOfPtr
	}
	hits, err := st.Recall(ctx, storemem.RecallOptions{
		Query:             in.Query,
		Boundary:          resolvedBoundary,
		Project:           resolvedProject,
		Kind:              cleanedKind,
		Limit:             in.Limit,
		IncludeCandidates: in.IncludeCandidates,
		IncludeHistory:    in.IncludeHistory,
		AsOf:              asOf,
		QueryEmbedding:    qEmb,
		Now:               s.Now(),
	})
	if err != nil {
		return nil, err
	}
	if hits == nil {
		return []storemem.RecallResult{}, nil
	}
	return hits, nil
}

type L0Options struct {
	CWD        string
	Boundary   string
	Project    string
	MaxGlobal  int
	MaxProject int
	MaxChars   int
}

// L0Snapshot builds a deterministic, budgeted L0 memory snapshot via OpenReadOnly.
func (s *Service) L0Snapshot(ctx context.Context, opts L0Options) (storemem.L0Snapshot, error) {
	resolvedBoundary, resolvedProject, policy, err := s.resolveReadTarget(opts.CWD, opts.Boundary, opts.Project)
	if err != nil {
		return storemem.L0Snapshot{}, err
	}
	emptyHash := sha256.Sum256(nil)
	empty := storemem.L0Snapshot{
		Boundary:     resolvedBoundary,
		Project:      resolvedProject,
		GlobalItems:  []storemem.MemoryRecord{},
		ProjectItems: []storemem.MemoryRecord{},
		SnapshotHash: hex.EncodeToString(emptyHash[:])[:8],
	}
	if !policy.AllowL0 || (opts.MaxChars < 0) {
		return empty, nil
	}
	st, err := storemem.OpenReadOnly(ctx, s.dbPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return empty, nil
		}
		return empty, err
	}
	defer st.Close()

	snap, err := st.BuildL0Snapshot(ctx, resolvedBoundary, resolvedProject, opts.MaxGlobal, opts.MaxProject, opts.MaxChars, s.Now())
	if err != nil {
		return empty, err
	}
	if snap.GlobalItems == nil {
		snap.GlobalItems = []storemem.MemoryRecord{}
	}
	if snap.ProjectItems == nil {
		snap.ProjectItems = []storemem.MemoryRecord{}
	}
	return snap, nil
}

type ListOptions struct {
	Boundary string
	Scope    string
	Statuses []string
	Tier     string
	Kind     string
	Limit    int
}

// ListMemories lists memories strictly read-only with optional filters.
func (s *Service) ListMemories(ctx context.Context, opts ListOptions) ([]storemem.MemoryRecord, error) {
	for _, stVal := range opts.Statuses {
		if _, ok := validStatuses[stVal]; !ok {
			return nil, fmt.Errorf("无效的状态过滤：%q", stVal)
		}
	}
	if opts.Tier != "" {
		if _, ok := validTiers[opts.Tier]; !ok {
			return nil, fmt.Errorf("无效的层级过滤：%q", opts.Tier)
		}
	}
	if opts.Kind != "" {
		if _, err := ValidateKind(opts.Kind); err != nil {
			return nil, err
		}
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 100
	}

	st, err := storemem.OpenReadOnly(ctx, s.dbPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []storemem.MemoryRecord{}, nil
		}
		return nil, err
	}
	defer st.Close()

	var where []string
	var params []any
	if strings.TrimSpace(opts.Boundary) != "" {
		where = append(where, "boundary = ?")
		params = append(params, strings.TrimSpace(opts.Boundary))
	}
	if strings.TrimSpace(opts.Scope) != "" {
		where = append(where, "scope = ?")
		params = append(params, strings.TrimSpace(opts.Scope))
	}
	if len(opts.Statuses) > 0 {
		ph := strings.Repeat("?,", len(opts.Statuses))
		ph = ph[:len(ph)-1]
		where = append(where, "status IN ("+ph+")")
		for _, v := range opts.Statuses {
			params = append(params, v)
		}
	}
	if opts.Tier != "" {
		where = append(where, "tier = ?")
		params = append(params, opts.Tier)
	}
	if opts.Kind != "" {
		where = append(where, "kind = ?")
		params = append(params, opts.Kind)
	}

	q := "SELECT " + memoryItemSelectCols + " FROM memory_item"
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY created_at DESC, id ASC LIMIT ?"
	params = append(params, limit)

	rows, err := st.DB().QueryContext(ctx, q, params...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]storemem.MemoryRecord, 0)
	ids := make([]string, 0)
	for rows.Next() {
		rec, err := scanMemoryRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
		ids = append(ids, rec.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	originsMap, err := st.FetchOriginsMap(ctx, ids)
	if err != nil {
		return nil, err
	}
	for i := range out {
		if o := originsMap[out[i].ID]; o != nil {
			out[i].Origins = o
		} else {
			out[i].Origins = []storemem.OriginRecord{}
		}
	}
	return out, nil
}

// AuditEvents reads immutable audit log entries via OpenReadOnly.
func (s *Service) AuditEvents(ctx context.Context, boundary string, limit int) ([]storemem.AuditEvent, error) {
	if limit <= 0 {
		limit = 50
	}
	st, err := storemem.OpenReadOnly(ctx, s.dbPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []storemem.AuditEvent{}, nil
		}
		return nil, err
	}
	defer st.Close()

	var (
		q    string
		args []any
	)
	if strings.TrimSpace(boundary) != "" {
		q = "SELECT id, ts, actor, action, memory_id, lineage_id, boundary, detail FROM memory_event WHERE boundary = ? ORDER BY ts DESC, id DESC LIMIT ?"
		args = []any{strings.TrimSpace(boundary), limit}
	} else {
		q = "SELECT id, ts, actor, action, memory_id, lineage_id, boundary, detail FROM memory_event ORDER BY ts DESC, id DESC LIMIT ?"
		args = []any{limit}
	}
	rows, err := st.DB().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]storemem.AuditEvent, 0)
	for rows.Next() {
		var (
			ev     storemem.AuditEvent
			memID  sql.NullString
			linID  sql.NullString
			bnd    sql.NullString
			rawDet string
		)
		if err := rows.Scan(&ev.ID, &ev.TS, &ev.Actor, &ev.Action, &memID, &linID, &bnd, &rawDet); err != nil {
			return nil, err
		}
		ev.MemoryID = nullStr(memID)
		ev.LineageID = nullStr(linID)
		ev.Boundary = nullStr(bnd)
		ev.Detail = make(map[string]any)
		if strings.TrimSpace(rawDet) != "" {
			_ = json.Unmarshal([]byte(rawDet), &ev.Detail)
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

// ExportView writes read-only Markdown views under `<vault>/.kg/memory/view/` (or outDir),
// refusing vault root and any core.VaultEntryDirs folder and skipping non-exportable boundaries by default.
func (s *Service) ExportView(ctx context.Context, outDir string, includeNonExportable bool) ([]string, error) {
	defaultDir := filepath.Join(s.vault, ".kg", "memory", "view")
	targetDir := defaultDir
	if strings.TrimSpace(outDir) != "" {
		targetDir = resolvePathWithSymlinks(outDir)
	} else {
		targetDir = resolvePathWithSymlinks(defaultDir)
	}

	if targetDir == s.vault {
		return nil, fmt.Errorf("%w: 禁止直接导出到知识库根目录，请使用 .kg/memory/view/", ErrBoundaryViolation)
	}
	for _, entryDir := range core.VaultEntryDirs {
		forbidden := filepath.Clean(filepath.Join(s.vault, entryDir))
		if pathWithinDir(targetDir, forbidden) {
			return nil, fmt.Errorf("%w: 禁止将记忆视图导出到知识库条目目录：%s", ErrBoundaryViolation, entryDir)
		}
	}

	cfg, err := s.BoundariesConfig()
	if err != nil {
		return nil, err
	}
	allowed := make([]string, 0, len(cfg.Boundaries))
	for name, pol := range cfg.Boundaries {
		if pol.Exportable || includeNonExportable {
			allowed = append(allowed, name)
		}
	}
	sort.Strings(allowed)
	if len(allowed) == 0 {
		return []string{}, nil
	}

	st, err := storemem.OpenReadOnly(ctx, s.dbPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []string{}, nil
		}
		return nil, err
	}
	defer st.Close()

	ph := strings.Repeat("?,", len(allowed))
	ph = ph[:len(ph)-1]
	args := make([]any, len(allowed))
	for i, name := range allowed {
		args[i] = name
	}
	rows, err := st.DB().QueryContext(ctx, fmt.Sprintf(`
		SELECT %s FROM memory_item
		WHERE status = 'active' AND boundary IN (%s)
		ORDER BY boundary ASC, scope ASC, tier ASC, pinned DESC, id ASC
	`, memoryItemSelectCols, ph), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	grouped := make(map[string][]storemem.MemoryRecord)
	for rows.Next() {
		rec, err := scanMemoryRow(rows)
		if err != nil {
			return nil, err
		}
		grouped[rec.Boundary] = append(grouped[rec.Boundary], rec)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(grouped) == 0 {
		return []string{}, nil
	}

	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return nil, err
	}
	boundaries := make([]string, 0, len(grouped))
	for b := range grouped {
		boundaries = append(boundaries, b)
	}
	sort.Strings(boundaries)

	written := make([]string, 0, len(boundaries))
	for _, bName := range boundaries {
		items := grouped[bName]
		lines := []string{
			"<!-- Read-only generated memory view; do not edit manually. -->",
			fmt.Sprintf("# Atomic Memories (%s)", bName),
			"",
		}
		byScope := make(map[string][]storemem.MemoryRecord)
		var scopeNames []string
		for _, item := range items {
			if _, ok := byScope[item.Scope]; !ok {
				scopeNames = append(scopeNames, item.Scope)
			}
			byScope[item.Scope] = append(byScope[item.Scope], item)
		}
		sort.Strings(scopeNames)
		for _, scName := range scopeNames {
			lines = append(lines, "## "+scName, "")
			for _, item := range byScope[scName] {
				pinTag := ""
				if item.Pinned {
					pinTag = " [pinned]"
				}
				keyTag := ""
				if item.CanonicalKey != nil && *item.CanonicalKey != "" {
					keyTag = fmt.Sprintf(" `%s`", *item.CanonicalKey)
				}
				lines = append(lines, fmt.Sprintf(
					"- **[%s/%s]**%s%s %s (`%s`)",
					item.Tier, item.Kind, pinTag, keyTag, item.Content, item.ID,
				))
			}
			lines = append(lines, "")
		}
		outFile := filepath.Join(targetDir, bName+".md")
		content := strings.TrimRight(strings.Join(lines, "\n"), "\n") + "\n"
		if err := atomicWriteFile(outFile, []byte(content), 0o644); err != nil {
			return nil, err
		}
		written = append(written, outFile)
	}
	return written, nil
}

// ── Status & Jobs Inspection (Read-Only) ──────────────────────────────────────

// MemoryStatus summarizes memory_item, memory_job, and session_digest counts.
type MemoryStatus struct {
	DBPath               string         `json:"db_path"`
	DBExists             bool           `json:"db_exists"`
	SchemaVersion        int            `json:"schema_version"`
	BoundariesConfigured []string       `json:"boundaries_configured"`
	TotalItems           int            `json:"total_items"`
	ByStatus             map[string]int `json:"by_status"`
	ByKind               map[string]int `json:"by_kind"`
	ByBoundary           map[string]int `json:"by_boundary"`
	ByTier               map[string]int `json:"by_tier"`
	StaleL0              int            `json:"stale_l0"`
	Jobs                 map[string]int `json:"jobs"`
	PendingJobs          int            `json:"pending_jobs"`
	SessionDigests       int            `json:"session_digests"`
}

// Status returns read-only operational statistics without creating memory.db.
func (s *Service) Status(ctx context.Context, boundary string) (*MemoryStatus, error) {
	cfg, cfgErr := s.BoundariesConfig()
	configured := make([]string, 0)
	if cfgErr == nil && cfg != nil {
		for name := range cfg.Boundaries {
			configured = append(configured, name)
		}
		sort.Strings(configured)
	}

	res := &MemoryStatus{
		DBPath:               s.dbPath,
		DBExists:             false,
		BoundariesConfigured: configured,
		ByStatus: map[string]int{
			"active": 0, "candidate": 0, "disputed": 0,
			"suppressed": 0, "superseded": 0, "tombstoned": 0,
		},
		ByKind: map[string]int{
			"fact": 0, "preference": 0, "rule": 0,
		},
		ByBoundary: make(map[string]int),
		ByTier: map[string]int{
			"L0": 0, "L1": 0,
		},
		Jobs: map[string]int{
			"queued": 0, "leased": 0, "done": 0, "dead_letter": 0,
		},
	}

	st, err := storemem.OpenReadOnly(ctx, s.dbPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return res, nil
		}
		return nil, err
	}
	defer st.Close()
	res.DBExists = true

	if ver, err := core.UserVersion(ctx, st.DB()); err == nil {
		res.SchemaVersion = ver
	}

	now := s.Now()
	trimmedBnd := strings.TrimSpace(boundary)

	var args []any
	q := "SELECT status, kind, boundary, tier, review_after FROM memory_item"
	if trimmedBnd != "" {
		q += " WHERE boundary = ?"
		args = append(args, trimmedBnd)
	}
	rows, err := st.DB().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var status, kind, bnd, tier string
		var reviewAfter sql.NullInt64
		if err := rows.Scan(&status, &kind, &bnd, &tier, &reviewAfter); err != nil {
			_ = rows.Close()
			return nil, err
		}
		res.TotalItems++
		res.ByStatus[status]++
		res.ByKind[kind]++
		res.ByBoundary[bnd]++
		res.ByTier[tier]++
		if status == "active" && tier == "L0" && reviewAfter.Valid && reviewAfter.Int64 < now {
			res.StaleL0++
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	if hasJobs, _ := core.TableExists(ctx, st.DB(), "memory_job"); hasJobs {
		jRows, err := st.DB().QueryContext(ctx, "SELECT status, COUNT(*) FROM memory_job GROUP BY status")
		if err == nil {
			for jRows.Next() {
				var stVal string
				var cnt int
				if jRows.Scan(&stVal, &cnt) == nil {
					res.Jobs[stVal] = cnt
				}
			}
			_ = jRows.Close()
		}
		res.PendingJobs = res.Jobs["queued"] + res.Jobs["leased"]
	}

	if hasDigests, _ := core.TableExists(ctx, st.DB(), "session_digest"); hasDigests {
		var dArgs []any
		dq := "SELECT COUNT(*) FROM session_digest"
		if trimmedBnd != "" {
			dq += " WHERE boundary = ?"
			dArgs = append(dArgs, trimmedBnd)
		}
		_ = st.DB().QueryRowContext(ctx, dq, dArgs...).Scan(&res.SessionDigests)
	}

	return res, nil
}

// ListJobsOptions filters memory_job rows.
type ListJobsOptions struct {
	Status  string
	JobType string
	Limit   int
}

// ListJobs returns memory_job queue rows strictly read-only.
func (s *Service) ListJobs(ctx context.Context, opts ListJobsOptions) ([]storemem.JobRecord, error) {
	status := strings.TrimSpace(opts.Status)
	if status != "" && status != "all" {
		if _, ok := validJobStats[status]; !ok {
			return nil, fmt.Errorf("无效的任务状态过滤：%q", status)
		}
	}
	jobType := strings.TrimSpace(opts.JobType)
	if jobType != "" {
		if _, ok := validJobTypes[jobType]; !ok {
			return nil, fmt.Errorf("无效的任务类型过滤：%q", jobType)
		}
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}

	st, err := storemem.OpenReadOnly(ctx, s.dbPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []storemem.JobRecord{}, nil
		}
		return nil, err
	}
	defer st.Close()

	hasJobs, err := core.TableExists(ctx, st.DB(), "memory_job")
	if err != nil || !hasJobs {
		return []storemem.JobRecord{}, err
	}

	var where []string
	var args []any
	if status != "" && status != "all" {
		where = append(where, "status = ?")
		args = append(args, status)
	}
	if jobType != "" {
		where = append(where, "job_type = ?")
		args = append(args, jobType)
	}
	q := `
		SELECT id, job_type, payload, idempotency_key, status,
		       lease_owner, lease_generation, lease_until,
		       attempts, max_attempts, available_at,
		       last_error, created_at, updated_at
		FROM memory_job
	`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY id DESC LIMIT ?"
	args = append(args, limit)

	rows, err := st.DB().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]storemem.JobRecord, 0)
	for rows.Next() {
		var (
			j          storemem.JobRecord
			rawPayload string
			idemKey    sql.NullString
			leaseOwner sql.NullString
			leaseUntil sql.NullInt64
		)
		if err := rows.Scan(
			&j.ID, &j.JobType, &rawPayload, &idemKey, &j.Status,
			&leaseOwner, &j.LeaseGeneration, &leaseUntil,
			&j.Attempts, &j.MaxAttempts, &j.AvailableAt,
			&j.LastError, &j.CreatedAt, &j.UpdatedAt,
		); err != nil {
			return nil, err
		}
		j.IdempotencyKey = nullStr(idemKey)
		j.LeaseOwner = nullStr(leaseOwner)
		j.LeaseUntil = nullI64(leaseUntil)
		j.Payload = make(map[string]any)
		if strings.TrimSpace(rawPayload) != "" {
			_ = json.Unmarshal([]byte(rawPayload), &j.Payload)
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// ── Shared Filesystem Helpers ─────────────────────────────────────────────────

func resolvePathWithSymlinks(p string) string {
	abs := filepath.Clean(core.ExpandUser(p))
	if a, err := filepath.Abs(abs); err == nil {
		abs = filepath.Clean(a)
	}
	if realPath, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(realPath)
	}
	cur := abs
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if realAnc, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, len(tail)+1)
			parts = append(parts, filepath.Clean(realAnc))
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Clean(filepath.Join(parts...))
		}
	}
}

func pathWithinDir(target, root string) bool {
	t := filepath.Clean(target)
	r := filepath.Clean(root)
	if t == r {
		return true
	}
	rel, err := filepath.Rel(r, t)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	success := false
	defer func() {
		if !success {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	success = true
	return nil
}
