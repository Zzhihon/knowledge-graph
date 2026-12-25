package plane

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
)

// Parity constants matching kg/plane/store.py.
const (
	SchemaVersion = 1
	RawDays       = 30
	KeepDays      = 365
	Hour          = int64(3600)
	Day           = int64(86400)
)

// Statuses and Severities allowed by state.db CHECK constraints.
var (
	Statuses   = []string{"up", "down", "degraded", "unknown", "asleep"}
	Severities = []string{"info", "warning", "critical"}
	worstFirst = []string{"down", "degraded", "unknown", "asleep", "up"}
)

var (
	validStatusSet = map[string]struct{}{
		"up": {}, "down": {}, "degraded": {}, "unknown": {}, "asleep": {},
	}
	validSeveritySet = map[string]struct{}{
		"info": {}, "warning": {}, "critical": {},
	}
	coalesceStatusSet = map[string]struct{}{
		"up": {}, "asleep": {}, "unknown": {}, "degraded": {},
	}
	coalesceDiscreteUnits = map[string]struct{}{
		"turns": {}, "sessions": {},
	}
	// Volatile non-state telemetry keys ignored for steady-state coalescing equivalence.
	// The latest full detail payload is always written to the sliding heartbeat tip.
	coalesceIgnoreDetailKeys = map[string]struct{}{
		"latency_ms":      {},
		"elapsed_ms":      {},
		"elapsed":         {},
		"rss":             {},
		"cpu":             {},
		"uptime":          {},
		"checked_at":      {},
		"ts":              {},
		"heartbeat_age_s": {},
	}
	coalesceIgnoreHealthKeys = map[string]struct{}{
		"ms":         {},
		"latency_ms": {},
		"elapsed_ms": {},
		"elapsed":    {},
		"checked_at": {},
		"ts":         {},
	}
	coalesceStartedJitterS = 2.0
)

var migrations = []string{
	`
	CREATE TABLE resource(
	  id TEXT PRIMARY KEY,
	  kind TEXT NOT NULL,
	  name TEXT NOT NULL DEFAULT '',
	  source TEXT NOT NULL,
	  attrs TEXT NOT NULL DEFAULT '{}',
	  first_seen INTEGER NOT NULL,
	  last_seen INTEGER NOT NULL,
	  gone_at INTEGER
	);
	CREATE INDEX resource_kind ON resource(kind);
	CREATE INDEX resource_source ON resource(source);

	CREATE TABLE signal(
	  resource_id TEXT NOT NULL,
	  ts INTEGER NOT NULL,
	  status TEXT NOT NULL CHECK (status IN ('up', 'down', 'degraded', 'unknown', 'asleep')),
	  value REAL,
	  unit TEXT,
	  detail TEXT,
	  samples INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX signal_resource_ts ON signal(resource_id, ts);
	CREATE INDEX signal_ts ON signal(ts);

	CREATE TABLE incident(
	  id INTEGER PRIMARY KEY,
	  resource_id TEXT NOT NULL,
	  rule TEXT NOT NULL,
	  opened_at INTEGER NOT NULL,
	  closed_at INTEGER,
	  severity TEXT NOT NULL,
	  summary TEXT NOT NULL DEFAULT '',
	  evidence TEXT,
	  entry_id TEXT
	);
	CREATE UNIQUE INDEX incident_open_once ON incident(resource_id, rule) WHERE closed_at IS NULL;
	CREATE INDEX incident_resource ON incident(resource_id, opened_at);
	`,
}

// Resource corresponds to a row in `resource` (plus optional latest signal projection).
type Resource struct {
	ID        string         `json:"id"`
	Kind      string         `json:"kind"`
	Name      string         `json:"name"`
	Source    string         `json:"source"`
	Attrs     map[string]any `json:"attrs"`
	FirstSeen int64          `json:"first_seen,omitempty"`
	LastSeen  int64          `json:"last_seen,omitempty"`
	GoneAt    *int64         `json:"gone_at,omitempty"`

	// Populated by ListResources left-joining the latest signal row.
	Status   *string  `json:"status,omitempty"`
	StatusTS *int64   `json:"status_ts,omitempty"`
	Value    *float64 `json:"value,omitempty"`
	Unit     *string  `json:"unit,omitempty"`
}

// Signal corresponds to a row in `signal`.
// Samples == 0 denotes a single raw reading; Samples > 0 denotes a weighted
// coalesced heartbeat tip or an hourly compact() rollup representing N readings.
type Signal struct {
	ResourceID string         `json:"resource_id"`
	TS         int64          `json:"ts"`
	Status     string         `json:"status"`
	Value      *float64       `json:"value,omitempty"`
	Unit       *string        `json:"unit,omitempty"`
	Detail     map[string]any `json:"detail,omitempty"`
	Samples    int            `json:"samples"`
}

// Incident corresponds to a row in `incident`.
type Incident struct {
	ID         int64          `json:"id"`
	ResourceID string         `json:"resource_id"`
	Rule       string         `json:"rule"`
	OpenedAt   int64          `json:"opened_at"`
	ClosedAt   *int64         `json:"closed_at,omitempty"`
	Severity   string         `json:"severity"`
	Summary    string         `json:"summary"`
	Evidence   map[string]any `json:"evidence,omitempty"`
	EntryID    *string        `json:"entry_id,omitempty"`
}

// Event models a control-plane lifecycle or heal-audit event (e.g. open/close/action).
type Event struct {
	TS         int64          `json:"ts"`
	Action     string         `json:"action"`
	ResourceID string         `json:"resource_id"`
	Rule       string         `json:"rule,omitempty"`
	IncidentID int64          `json:"incident_id,omitempty"`
	Mode       string         `json:"mode,omitempty"`
	Result     string         `json:"result,omitempty"`
	Detail     map[string]any `json:"detail,omitempty"`
}

// Artifact is a typed projection of a `kind="artifact"` resource in state.db.
type Artifact struct {
	ID         string         `json:"id"`
	Title      string         `json:"title"`
	Origin     string         `json:"origin,omitempty"`
	Visibility string         `json:"visibility,omitempty"`
	URL        string         `json:"url,omitempty"`
	LocalFile  string         `json:"local_file,omitempty"`
	Project    string         `json:"project,omitempty"`
	UpdatedAt  *int64         `json:"updated_at,omitempty"`
	ExpiresAt  *int64         `json:"expires_at,omitempty"`
	FirstSeen  int64          `json:"first_seen"`
	Status     string         `json:"status,omitempty"`
	Sensitive  bool           `json:"sensitive"`
	Attrs      map[string]any `json:"attrs,omitempty"`
}

// Session is a typed projection of a `kind="session"` resource in state.db.
type Session struct {
	ID            string         `json:"id"`
	Source        string         `json:"source,omitempty"`
	Project       string         `json:"project,omitempty"`
	State         string         `json:"state,omitempty"`
	Branch        string         `json:"branch,omitempty"`
	Started       any            `json:"started,omitempty"`
	LastActive    int64          `json:"last_active,omitempty"`
	LastSeen      int64          `json:"last_seen,omitempty"`
	Turns         int            `json:"turns,omitempty"`
	LastUser      string         `json:"last_user,omitempty"`
	LastAgent     string         `json:"last_agent,omitempty"`
	LastAgentTail string         `json:"last_agent_tail,omitempty"`
	WaitingReason string         `json:"waiting_reason,omitempty"`
	Resume        string         `json:"resume,omitempty"`
	Status        string         `json:"status,omitempty"`
	Attrs         map[string]any `json:"attrs,omitempty"`
}

// Project is a typed projection of a `kind="project"` resource in state.db.
type Project struct {
	ID         string         `json:"id"`
	Name       string         `json:"name"`
	Stage      string         `json:"stage,omitempty"`
	StageLabel string         `json:"stage_label,omitempty"`
	Reason     string         `json:"reason,omitempty"`
	LastAction int64          `json:"last_action,omitempty"`
	LastSeen   int64          `json:"last_seen,omitempty"`
	Dirty      bool           `json:"dirty,omitempty"`
	OpenPRs    *int           `json:"open_prs,omitempty"`
	Status     string         `json:"status,omitempty"`
	Attrs      map[string]any `json:"attrs,omitempty"`
}

// UpsertResult reports newly discovered and returned resources.
type UpsertResult struct {
	New      []string
	Returned []string
}

// CompactResult summarizes rows folded, buckets written, rows dropped, and vacuum status.
type CompactResult struct {
	Folded   int
	Buckets  int
	Dropped  int
	Vacuumed bool
}

// CompactOptions configures signal compaction and optional VACUUM.
type CompactOptions struct {
	Now         int64
	RawDays     int
	KeepDays    int
	VacuumAfter bool
}

// ResourceFilter selects resources in ListResources.
type ResourceFilter struct {
	Kind        string
	Source      string
	IncludeGone bool
}

// Store provides wire-compatible access to `<vault>/.kg/plane/state.db`.
type Store struct {
	db       *sql.DB
	readOnly bool
	inMemory bool
}

// Open opens (creating and migrating if needed) state.db in WAL read-write mode.
func Open(ctx context.Context, path string) (*Store, error) {
	db, err := core.OpenRW(ctx, path)
	if err != nil {
		return nil, err
	}
	s := &Store{
		db:       db,
		readOnly: false,
		inMemory: path == ":memory:",
	}
	if err := s.Migrate(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// OpenReadOnly opens an existing state.db strictly read-only (`mode=ro`, `query_only=ON`).
// Passing ":memory:" yields an empty migrated store locked with `PRAGMA query_only = ON`.
func OpenReadOnly(ctx context.Context, path string) (*Store, error) {
	if path == ":memory:" {
		db, err := core.OpenRW(ctx, ":memory:")
		if err != nil {
			return nil, err
		}
		s := &Store{db: db, readOnly: false, inMemory: true}
		if err := s.Migrate(ctx); err != nil {
			_ = db.Close()
			return nil, err
		}
		if _, err := db.ExecContext(ctx, "PRAGMA query_only = ON"); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("enable query_only on memory store: %w", err)
		}
		s.readOnly = true
		return s, nil
	}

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
		return nil, fmt.Errorf("状态库版本 %d 比代码认识的 %d 新，先升级 kg", ver, SchemaVersion)
	}
	return &Store{db: db, readOnly: true, inMemory: false}, nil
}

// Close closes the underlying SQLite connection pool.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// DB exposes the underlying *sql.DB for advanced queries or tests.
func (s *Store) DB() *sql.DB { return s.db }

// Migrate applies pending migrations atomically using PRAGMA user_version.
func (s *Store) Migrate(ctx context.Context) error {
	ver, err := core.UserVersion(ctx, s.db)
	if err != nil {
		return err
	}
	if ver > SchemaVersion {
		return fmt.Errorf("状态库版本 %d 比代码认识的 %d 新，先升级 kg", ver, SchemaVersion)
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
			return fmt.Errorf("状态库版本 %d 比代码认识的 %d 新，先升级 kg", cur, SchemaVersion)
		}
		for n := cur + 1; n <= SchemaVersion; n++ {
			if _, err := conn.ExecContext(ctx, migrations[n-1]); err != nil {
				return fmt.Errorf("plane migrate v%d: %w", n, err)
			}
			if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", n)); err != nil {
				return fmt.Errorf("set plane user_version=%d: %w", n, err)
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

func hourBucket(ts int64) int64 {
	rem := ts % Hour
	if rem < 0 {
		rem += Hour
	}
	return ts - rem
}

func hourIndex(ts int64) int64 {
	return hourBucket(ts) / Hour
}

func marshalJSONMap(m map[string]any) (sql.NullString, error) {
	if m == nil {
		return sql.NullString{}, nil
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return sql.NullString{}, err
	}
	return sql.NullString{String: string(raw), Valid: true}, nil
}

func unmarshalJSONMap(raw sql.NullString) (map[string]any, error) {
	if !raw.Valid || strings.TrimSpace(raw.String) == "" {
		return nil, nil
	}
	out := make(map[string]any)
	if err := json.Unmarshal([]byte(raw.String), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ── Resources ─────────────────────────────────────────────────────────────────

// UpsertResources inserts or refreshes resources and clears gone_at on seen resources.
func (s *Store) UpsertResources(ctx context.Context, resources []Resource, now int64) (UpsertResult, error) {
	ts := nowOr(now)
	var result UpsertResult
	if len(resources) == 0 {
		return result, nil
	}

	// Deduplicate by ID (last wins), matching Python dict comprehension.
	order := make([]string, 0, len(resources))
	byID := make(map[string]Resource, len(resources))
	for _, r := range resources {
		if _, exists := byID[r.ID]; !exists {
			order = append(order, r.ID)
		}
		byID[r.ID] = r
	}
	items := make([]Resource, 0, len(order))
	for _, id := range order {
		r := byID[id]
		kind, _, err := ParseID(r.ID)
		if err != nil {
			return result, err
		}
		if kind != r.Kind {
			return result, fmt.Errorf("资源 %s 的 kind 是 %s，和 id 前缀不一致", r.ID, r.Kind)
		}
		items = append(items, r)
	}

	err := core.WithImmediateTx(ctx, s.db, func(ctx context.Context, conn *sql.Conn) error {
		known := make(map[string]sql.NullInt64, len(items))
		idsJSON, err := json.Marshal(order)
		if err != nil {
			return err
		}
		rows, err := conn.QueryContext(
			ctx,
			"SELECT id, gone_at FROM resource WHERE id IN (SELECT value FROM json_each(?))",
			string(idsJSON),
		)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			var goneAt sql.NullInt64
			if err := rows.Scan(&id, &goneAt); err != nil {
				_ = rows.Close()
				return err
			}
			known[id] = goneAt
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()

		for _, r := range items {
			goneAt, exists := known[r.ID]
			if !exists {
				result.New = append(result.New, r.ID)
			} else if goneAt.Valid {
				result.Returned = append(result.Returned, r.ID)
			}

			attrs := r.Attrs
			if attrs == nil {
				attrs = map[string]any{}
			}
			attrsRaw, err := json.Marshal(attrs)
			if err != nil {
				return err
			}
			_, err = conn.ExecContext(
				ctx,
				`INSERT INTO resource(id, kind, name, source, attrs, first_seen, last_seen, gone_at)
				 VALUES (?, ?, ?, ?, ?, ?, ?, NULL)
				 ON CONFLICT(id) DO UPDATE SET
				   name = excluded.name,
				   source = excluded.source,
				   attrs = excluded.attrs,
				   last_seen = excluded.last_seen,
				   gone_at = NULL`,
				r.ID, r.Kind, r.Name, r.Source, string(attrsRaw), ts, ts,
			)
			if err != nil {
				return err
			}
		}
		return nil
	})
	return result, err
}

// MarkGone sets gone_at on live resources from source not present in seen.
// When prefixes is non-empty, only ids matching at least one prefix are eligible.
func (s *Store) MarkGone(ctx context.Context, source string, seen []string, now int64, prefixes []string) ([]string, error) {
	ts := nowOr(now)
	seenSet := make(map[string]struct{}, len(seen))
	for _, id := range seen {
		seenSet[id] = struct{}{}
	}

	var gone []string
	err := core.WithImmediateTx(ctx, s.db, func(ctx context.Context, conn *sql.Conn) error {
		rows, err := conn.QueryContext(
			ctx,
			"SELECT id FROM resource WHERE source = ? AND gone_at IS NULL ORDER BY id",
			source,
		)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return err
			}
			if _, ok := seenSet[id]; ok {
				continue
			}
			if len(prefixes) > 0 && !hasAnyPrefix(id, prefixes) {
				continue
			}
			gone = append(gone, id)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()

		for _, id := range gone {
			if _, err := conn.ExecContext(ctx, "UPDATE resource SET gone_at = ? WHERE id = ?", ts, id); err != nil {
				return err
			}
		}
		return nil
	})
	return gone, err
}

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// GetResource fetches a single resource by id, returning (nil, nil) if not found.
func (s *Store) GetResource(ctx context.Context, resourceID string) (*Resource, error) {
	var (
		r      Resource
		attrs  sql.NullString
		goneAt sql.NullInt64
	)
	err := s.db.QueryRowContext(
		ctx,
		"SELECT id, kind, name, source, attrs, first_seen, last_seen, gone_at FROM resource WHERE id = ?",
		resourceID,
	).Scan(&r.ID, &r.Kind, &r.Name, &r.Source, &attrs, &r.FirstSeen, &r.LastSeen, &goneAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	m, err := unmarshalJSONMap(attrs)
	if err != nil {
		return nil, err
	}
	if m == nil {
		m = map[string]any{}
	}
	r.Attrs = m
	if goneAt.Valid {
		v := goneAt.Int64
		r.GoneAt = &v
	}
	return &r, nil
}

// ListResources returns resources left-joined with their latest signal.
func (s *Store) ListResources(ctx context.Context, filter ResourceFilter) ([]Resource, error) {
	var (
		where []string
		args  []any
	)
	if filter.Kind != "" {
		where = append(where, "r.kind = ?")
		args = append(args, filter.Kind)
	}
	if filter.Source != "" {
		where = append(where, "r.source = ?")
		args = append(args, filter.Source)
	}
	if !filter.IncludeGone {
		where = append(where, "r.gone_at IS NULL")
	}

	query := `SELECT r.id, r.kind, r.name, r.source, r.attrs, r.first_seen, r.last_seen, r.gone_at,
	                 s.status, s.ts, s.value, s.unit
	          FROM resource r
	          LEFT JOIN signal s ON s.rowid = (
	            SELECT rowid FROM signal WHERE resource_id = r.id
	            ORDER BY ts DESC, rowid DESC LIMIT 1
	          )`
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY r.kind, r.id"

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Resource
	for rows.Next() {
		var (
			r        Resource
			attrs    sql.NullString
			goneAt   sql.NullInt64
			status   sql.NullString
			statusTS sql.NullInt64
			value    sql.NullFloat64
			unit     sql.NullString
		)
		if err := rows.Scan(
			&r.ID, &r.Kind, &r.Name, &r.Source, &attrs, &r.FirstSeen, &r.LastSeen, &goneAt,
			&status, &statusTS, &value, &unit,
		); err != nil {
			return nil, err
		}
		m, err := unmarshalJSONMap(attrs)
		if err != nil {
			return nil, err
		}
		if m == nil {
			m = map[string]any{}
		}
		r.Attrs = m
		if goneAt.Valid {
			v := goneAt.Int64
			r.GoneAt = &v
		}
		if status.Valid {
			v := status.String
			r.Status = &v
		}
		if statusTS.Valid {
			v := statusTS.Int64
			r.StatusTS = &v
		}
		if value.Valid {
			v := value.Float64
			r.Value = &v
		}
		if unit.Valid {
			v := unit.String
			r.Unit = &v
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ── Signals (with exact Wave 1 hourly-bucket change-point coalescing) ─────────

type coalesceSig struct {
	valid bool
	value string
}

func isExplicitAlertFalse(detail map[string]any) bool {
	if detail == nil {
		return false
	}
	v, ok := detail["alert"]
	if !ok {
		return false
	}
	b, ok := v.(bool)
	return ok && !b
}

// keepRunsInCoalesceSig returns true only for alerting keepalive services where
// launchd `runs` increments are consumed by the `service.flapping` rule.
// Scheduled/ondemand cron jobs and non-alerting services increment `runs` on
// normal ticks and ignore it for steady-state coalescing.
func keepRunsInCoalesceSig(detail map[string]any) bool {
	if detail == nil || isExplicitAlertFalse(detail) {
		return false
	}
	return asStr(detail["mode"]) == "keepalive"
}

func isHeartbeatAgeSignal(status string, unit *string, detail map[string]any) bool {
	if status != "up" || unit == nil || *unit != "s" || detail == nil {
		return false
	}
	_, ok := detail["heartbeat_age_s"]
	return ok
}

func startedEquivalent(a, b any) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	fa, okA := asFloat(a)
	fb, okB := asFloat(b)
	if okA && okB {
		diff := fa - fb
		if diff < 0 {
			diff = -diff
		}
		return diff <= coalesceStartedJitterS
	}
	return fmt.Sprintf("%T:%v", a, a) == fmt.Sprintf("%T:%v", b, b)
}

func makeCoalesceSignature(detail map[string]any) (coalesceSig, error) {
	if detail == nil {
		return coalesceSig{valid: false}, nil
	}
	keepRuns := keepRunsInCoalesceSig(detail)
	filtered := make(map[string]any, len(detail))
	for k, v := range detail {
		if k == "started" {
			continue
		}
		if _, ignore := coalesceIgnoreDetailKeys[k]; ignore {
			continue
		}
		if k == "runs" && !keepRuns {
			continue
		}
		if k == "health" {
			if hm, ok := v.(map[string]any); ok {
				hFiltered := make(map[string]any, len(hm))
				for hk, hv := range hm {
					if _, ignore := coalesceIgnoreHealthKeys[hk]; ignore {
						continue
					}
					hFiltered[hk] = hv
				}
				filtered[k] = hFiltered
				continue
			}
		}
		filtered[k] = v
	}
	raw, err := json.Marshal(filtered)
	if err != nil {
		return coalesceSig{}, err
	}
	return coalesceSig{valid: true, value: string(raw)}, nil
}

func hasProcessIdentity(detail map[string]any) bool {
	if detail == nil {
		return false
	}
	if pid, ok := detail["pid"]; ok && pid != nil {
		return true
	}
	switch pids := detail["pids"].(type) {
	case []any:
		return len(pids) > 0
	case []int:
		return len(pids) > 0
	}
	return false
}

// detailsEquivalent reports whether two signal detail payloads represent the same
// steady state, ignoring volatile telemetry fields and tolerating +-2s `started` jitter
// (or ignoring derived `started` skew completely when an unchanged `pid`/`pids` already
// identifies the running process across macOS sleep/wake or static `ps` snapshots).
func detailsEquivalent(a, b map[string]any) (bool, error) {
	if a == nil && b == nil {
		return true, nil
	}
	if a == nil || b == nil {
		return false, nil
	}
	if !(hasProcessIdentity(a) && hasProcessIdentity(b)) && !startedEquivalent(a["started"], b["started"]) {
		return false, nil
	}
	sigA, err := makeCoalesceSignature(a)
	if err != nil {
		return false, err
	}
	sigB, err := makeCoalesceSignature(b)
	if err != nil {
		return false, err
	}
	return sigA == sigB, nil
}

func canCoalesceSignal(sig Signal) bool {
	if sig.Samples != 0 {
		return false
	}
	_, statusOK := coalesceStatusSet[sig.Status]
	if !statusOK && !(sig.Status == "down" && isExplicitAlertFalse(sig.Detail)) {
		return false
	}
	if sig.Value == nil && sig.Unit == nil {
		return true
	}
	if sig.Value != nil && sig.Unit != nil {
		if _, ok := coalesceDiscreteUnits[*sig.Unit]; ok {
			return true
		}
		if isHeartbeatAgeSignal(sig.Status, sig.Unit, sig.Detail) {
			return true
		}
	}
	return false
}

func valuesCoalesceEquivalent(sig Signal, tip, anchor tailRow, tipDetail, anchorDetail map[string]any) bool {
	if sig.Value == nil && sig.Unit == nil {
		return !tip.value.Valid && !anchor.value.Valid && !tip.unit.Valid && !anchor.unit.Valid
	}
	if sig.Value == nil || sig.Unit == nil || !tip.unit.Valid || !anchor.unit.Valid {
		return false
	}
	if tip.unit.String != *sig.Unit || anchor.unit.String != *sig.Unit {
		return false
	}
	if isHeartbeatAgeSignal(sig.Status, sig.Unit, sig.Detail) {
		_, tipHasHB := tipDetail["heartbeat_age_s"]
		_, anchorHasHB := anchorDetail["heartbeat_age_s"]
		return tip.value.Valid && anchor.value.Valid && tipHasHB && anchorHasHB
	}
	return tip.value.Valid && anchor.value.Valid && tip.value.Float64 == *sig.Value && anchor.value.Float64 == *sig.Value
}

type tailRow struct {
	rowid   int64
	ts      int64
	status  string
	value   sql.NullFloat64
	unit    sql.NullString
	detail  sql.NullString
	samples int
}

// AppendSignals appends signals with optional hourly-bucket change-point
// coalescing and exact sample-weight preservation.
//
// Within a single hour bucket, the first reading of a steady run stays as the
// transition anchor (`samples = 0`) and the second reading acts as a sliding
// heartbeat tip whose `ts`, `value`, and `detail` advance in place while
// `samples` increments by 1 per absorbed poll (skipping `compact()` rollups
// that carry `"statuses"` in detail). Coalescing covers steady `up`/`asleep`/
// `unknown`/`degraded` states and explicitly non-alerting `down` states,
// discrete count gauges (`turns`/`sessions`) when unchanged, and `up`
// `heartbeat_age_s` (`unit="s"`), while keeping `unit="ms"` latency charts,
// alerting `down`, and alerting `keepalive` `runs` increments uncoalesced.
func (s *Store) AppendSignals(ctx context.Context, signals []Signal, coalesce bool) (int, error) {
	if len(signals) == 0 {
		return 0, nil
	}
	count := 0
	err := core.WithImmediateTx(ctx, s.db, func(ctx context.Context, conn *sql.Conn) error {
		n, err := appendSignalsConn(ctx, conn, signals, coalesce)
		count = n
		return err
	})
	return count, err
}

func appendSignalsConn(ctx context.Context, conn *sql.Conn, signals []Signal, coalesce bool) (int, error) {
	count := 0
	for _, sig := range signals {
		if _, ok := validStatusSet[sig.Status]; !ok {
			return count, fmt.Errorf("信号状态 %q 不在 %v 里", sig.Status, Statuses)
		}
		rawDetail, err := marshalJSONMap(sig.Detail)
		if err != nil {
			return count, fmt.Errorf("marshal signal detail: %w", err)
		}

		if coalesce && canCoalesceSignal(sig) {
			coalesced, err := tryCoalesceSignal(ctx, conn, sig, rawDetail)
			if err != nil {
				return count, err
			}
			if coalesced {
				count++
				continue
			}
		}

		var val any
		if sig.Value != nil {
			val = *sig.Value
		}
		var unit any
		if sig.Unit != nil {
			unit = *sig.Unit
		}
		_, err = conn.ExecContext(
			ctx,
			"INSERT INTO signal(resource_id, ts, status, value, unit, detail, samples) VALUES (?, ?, ?, ?, ?, ?, ?)",
			sig.ResourceID, sig.TS, sig.Status, val, unit, rawDetail, sig.Samples,
		)
		if err != nil {
			return count, err
		}
		count++
	}
	return count, nil
}

func tryCoalesceSignal(ctx context.Context, conn *sql.Conn, sig Signal, rawDetail sql.NullString) (bool, error) {
	rows, err := conn.QueryContext(
		ctx,
		"SELECT rowid, ts, status, value, unit, detail, samples FROM signal WHERE resource_id = ? ORDER BY ts DESC, rowid DESC LIMIT 2",
		sig.ResourceID,
	)
	if err != nil {
		return false, err
	}
	var tail []tailRow
	for rows.Next() {
		var tr tailRow
		if err := rows.Scan(&tr.rowid, &tr.ts, &tr.status, &tr.value, &tr.unit, &tr.detail, &tr.samples); err != nil {
			_ = rows.Close()
			return false, err
		}
		tail = append(tail, tr)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, err
	}
	_ = rows.Close()

	if len(tail) != 2 {
		return false, nil
	}
	tip, anchor := tail[0], tail[1]

	tipDetail, err := unmarshalJSONMap(tip.detail)
	if err != nil {
		return false, err
	}
	_, hasStatuses := tipDetail["statuses"]
	isRollup := tip.samples > 0 && hasStatuses
	if isRollup {
		return false, nil
	}
	if anchor.samples != 0 ||
		tip.status != sig.Status ||
		anchor.status != sig.Status {
		return false, nil
	}
	if hourIndex(anchor.ts) != hourIndex(tip.ts) || hourIndex(tip.ts) != hourIndex(sig.TS) {
		return false, nil
	}
	if anchor.ts > tip.ts || tip.ts > sig.TS {
		return false, nil
	}

	anchorDetail, err := unmarshalJSONMap(anchor.detail)
	if err != nil {
		return false, err
	}
	if !valuesCoalesceEquivalent(sig, tip, anchor, tipDetail, anchorDetail) {
		return false, nil
	}

	tipEq, err := detailsEquivalent(tipDetail, sig.Detail)
	if err != nil {
		return false, err
	}
	if !tipEq {
		return false, nil
	}
	anchorEq, err := detailsEquivalent(anchorDetail, sig.Detail)
	if err != nil {
		return false, err
	}
	if !anchorEq {
		return false, nil
	}

	nextSamples := tip.samples
	if nextSamples == 0 {
		nextSamples = 1
	}
	nextSamples++

	var val any
	if sig.Value != nil {
		val = *sig.Value
	}
	_, err = conn.ExecContext(
		ctx,
		"UPDATE signal SET ts = ?, value = ?, detail = ?, samples = ? WHERE rowid = ?",
		sig.TS, val, rawDetail, nextSamples, tip.rowid,
	)
	if err != nil {
		return false, err
	}
	return true, nil
}

// ListSignals returns signals for a resource ordered oldest-first.
// When limit > 0, returns the latest `limit` signals ordered oldest-first.
func (s *Store) ListSignals(ctx context.Context, resourceID string, since, until *int64, limit int) ([]Signal, error) {
	where := []string{"resource_id = ?"}
	args := []any{resourceID}
	if since != nil {
		where = append(where, "ts >= ?")
		args = append(args, *since)
	}
	if until != nil {
		where = append(where, "ts <= ?")
		args = append(args, *until)
	}
	query := "SELECT resource_id, ts, status, value, unit, detail, samples FROM signal WHERE " +
		strings.Join(where, " AND ") + " ORDER BY ts DESC, rowid DESC"
	if limit > 0 {
		query += fmt.Sprintf(" LIMIT %d", limit)
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var desc []Signal
	for rows.Next() {
		sig, err := scanSignal(rows)
		if err != nil {
			return nil, err
		}
		desc = append(desc, sig)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Reverse to oldest-first, matching kg/plane/store.py::list_signals.
	for i, j := 0, len(desc)-1; i < j; i, j = i+1, j-1 {
		desc[i], desc[j] = desc[j], desc[i]
	}
	return desc, nil
}

type signalScanner interface {
	Scan(dest ...any) error
}

func scanSignal(sc signalScanner) (Signal, error) {
	var (
		sig    Signal
		val    sql.NullFloat64
		unit   sql.NullString
		detail sql.NullString
	)
	if err := sc.Scan(&sig.ResourceID, &sig.TS, &sig.Status, &val, &unit, &detail, &sig.Samples); err != nil {
		return Signal{}, err
	}
	if val.Valid {
		v := val.Float64
		sig.Value = &v
	}
	if unit.Valid {
		u := unit.String
		sig.Unit = &u
	}
	if detail.Valid {
		m, err := unmarshalJSONMap(detail)
		if err != nil {
			return Signal{}, err
		}
		sig.Detail = m
	}
	return sig, nil
}

// ── Compaction & Vacuum ───────────────────────────────────────────────────────

func rollupHour(resourceID string, bucket int64, rows []Signal) Signal {
	statuses := make(map[string]int)
	var (
		weighted   float64
		weight     int
		lows       []float64
		highs      []float64
		unit       *string
		totalCount int
	)

	for _, sig := range rows {
		n := sig.Samples
		if n <= 0 {
			n = 1
		}
		totalCount += n

		if sig.Samples > 0 && sig.Detail != nil {
			if rawStatuses, ok := sig.Detail["statuses"].(map[string]any); ok {
				for st, cntVal := range rawStatuses {
					statuses[st] += asInt(cntVal)
				}
			} else {
				statuses[sig.Status] += n
			}
		} else {
			statuses[sig.Status] += n
		}

		if sig.Value != nil {
			v := *sig.Value
			weighted += v * float64(n)
			weight += n
			lowVal, highVal := v, v
			if sig.Samples > 0 && sig.Detail != nil {
				if mn, ok := asFloat(sig.Detail["min"]); ok {
					lowVal = mn
				}
				if mx, ok := asFloat(sig.Detail["max"]); ok {
					highVal = mx
				}
			}
			lows = append(lows, lowVal)
			highs = append(highs, highVal)
		}
		if unit == nil && sig.Unit != nil {
			u := *sig.Unit
			unit = &u
		}
	}

	topCount := 0
	for _, c := range statuses {
		if c > topCount {
			topCount = c
		}
	}
	chosenStatus := "unknown"
	for _, st := range worstFirst {
		if statuses[st] == topCount && topCount > 0 {
			chosenStatus = st
			break
		}
	}

	statusDetail := make(map[string]any, len(statuses))
	for k, v := range statuses {
		statusDetail[k] = v
	}
	detail := map[string]any{"statuses": statusDetail}
	var meanVal *float64
	if weight > 0 {
		m := weighted / float64(weight)
		meanVal = &m
		minV, maxV := lows[0], highs[0]
		for _, v := range lows[1:] {
			if v < minV {
				minV = v
			}
		}
		for _, v := range highs[1:] {
			if v > maxV {
				maxV = v
			}
		}
		detail["min"] = minV
		detail["max"] = maxV
	}

	return Signal{
		ResourceID: resourceID,
		TS:         bucket,
		Status:     chosenStatus,
		Value:      meanVal,
		Unit:       unit,
		Detail:     detail,
		Samples:    totalCount,
	}
}

// Vacuum safely reclaims freed SQLite pages via WAL checkpoint + VACUUM.
// Returns (false, nil) on read-only or in-memory databases without error.
func (s *Store) Vacuum(ctx context.Context) (bool, error) {
	if s.readOnly || s.inMemory {
		return false, nil
	}
	qo, err := core.IsQueryOnly(ctx, s.db)
	if err != nil {
		return false, err
	}
	if qo {
		return false, nil
	}
	if _, err := s.db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		return false, fmt.Errorf("wal_checkpoint: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, "VACUUM"); err != nil {
		return false, fmt.Errorf("vacuum: %w", err)
	}
	return true, nil
}

// Compact folds raw/coalesced signals older than RawDays into hourly rollups
// and drops rows older than KeepDays, matching kg/plane/store.py::compact.
func (s *Store) Compact(ctx context.Context, opts CompactOptions) (CompactResult, error) {
	now := nowOr(opts.Now)
	rawDays := opts.RawDays
	if rawDays <= 0 {
		rawDays = RawDays
	}
	keepDays := opts.KeepDays
	if keepDays <= 0 {
		keepDays = KeepDays
	}
	cutoff := hourBucket(now - int64(rawDays)*Day)
	keepCutoff := now - int64(keepDays)*Day

	var res CompactResult
	err := core.WithImmediateTx(ctx, s.db, func(ctx context.Context, conn *sql.Conn) error {
		delRes, err := conn.ExecContext(ctx, "DELETE FROM signal WHERE ts < ?", keepCutoff)
		if err != nil {
			return err
		}
		if n, err := delRes.RowsAffected(); err == nil {
			res.Dropped = int(n)
		}

		type bucketKey struct {
			rid    string
			bucket int64
		}
		bRows, err := conn.QueryContext(
			ctx,
			"SELECT DISTINCT resource_id, ts - ts % 3600 AS bucket FROM signal WHERE samples = 0 AND ts < ? ORDER BY resource_id, bucket",
			cutoff,
		)
		if err != nil {
			return err
		}
		var buckets []bucketKey
		for bRows.Next() {
			var bk bucketKey
			if err := bRows.Scan(&bk.rid, &bk.bucket); err != nil {
				_ = bRows.Close()
				return err
			}
			buckets = append(buckets, bk)
		}
		if err := bRows.Err(); err != nil {
			_ = bRows.Close()
			return err
		}
		_ = bRows.Close()

		for _, bk := range buckets {
			sigRows, err := conn.QueryContext(
				ctx,
				"SELECT resource_id, ts, status, value, unit, detail, samples FROM signal WHERE resource_id = ? AND ts >= ? AND ts < ? ORDER BY ts",
				bk.rid, bk.bucket, bk.bucket+Hour,
			)
			if err != nil {
				return err
			}
			var batch []Signal
			for sigRows.Next() {
				sig, err := scanSignal(sigRows)
				if err != nil {
					_ = sigRows.Close()
					return err
				}
				batch = append(batch, sig)
			}
			if err := sigRows.Err(); err != nil {
				_ = sigRows.Close()
				return err
			}
			_ = sigRows.Close()

			if len(batch) == 0 {
				continue
			}
			if _, err := conn.ExecContext(
				ctx,
				"DELETE FROM signal WHERE resource_id = ? AND ts >= ? AND ts < ?",
				bk.rid, bk.bucket, bk.bucket+Hour,
			); err != nil {
				return err
			}
			rolled := rollupHour(bk.rid, bk.bucket, batch)
			if _, err := appendSignalsConn(ctx, conn, []Signal{rolled}, false); err != nil {
				return err
			}
			res.Folded += len(batch)
			res.Buckets++
		}
		return nil
	})
	if err != nil {
		return res, err
	}

	if opts.VacuumAfter && (res.Folded > 0 || res.Dropped > 0) {
		v, err := s.Vacuum(ctx)
		if err != nil {
			return res, err
		}
		res.Vacuumed = v
	}
	return res, nil
}

// ── Incidents ─────────────────────────────────────────────────────────────────

func scanIncident(sc signalScanner) (Incident, error) {
	var (
		inc      Incident
		closedAt sql.NullInt64
		evidence sql.NullString
		entryID  sql.NullString
	)
	if err := sc.Scan(
		&inc.ID, &inc.ResourceID, &inc.Rule, &inc.OpenedAt, &closedAt,
		&inc.Severity, &inc.Summary, &evidence, &entryID,
	); err != nil {
		return Incident{}, err
	}
	if closedAt.Valid {
		v := closedAt.Int64
		inc.ClosedAt = &v
	}
	if evidence.Valid {
		m, err := unmarshalJSONMap(evidence)
		if err != nil {
			return Incident{}, err
		}
		inc.Evidence = m
	}
	if entryID.Valid {
		v := entryID.String
		inc.EntryID = &v
	}
	return inc, nil
}

// GetOpenIncident returns the currently open incident for (resourceID, rule), or (nil, nil).
func (s *Store) GetOpenIncident(ctx context.Context, resourceID, rule string) (*Incident, error) {
	row := s.db.QueryRowContext(
		ctx,
		"SELECT id, resource_id, rule, opened_at, closed_at, severity, summary, evidence, entry_id FROM incident WHERE resource_id = ? AND rule = ? AND closed_at IS NULL",
		resourceID, rule,
	)
	inc, err := scanIncident(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &inc, nil
}

// OpenIncident opens a new incident; returns (id, true, nil) on insert, or (0, false, nil)
// if an open incident already exists for (resourceID, rule).
func (s *Store) OpenIncident(ctx context.Context, inc Incident) (int64, bool, error) {
	if inc.Severity == "" {
		inc.Severity = "warning"
	}
	if _, ok := validSeveritySet[inc.Severity]; !ok {
		return 0, false, fmt.Errorf("严重程度 %q 不在 %v 里", inc.Severity, Severities)
	}
	evJSON, err := marshalJSONMap(inc.Evidence)
	if err != nil {
		return 0, false, err
	}

	var (
		newID   int64
		created bool
	)
	err = core.WithImmediateTx(ctx, s.db, func(ctx context.Context, conn *sql.Conn) error {
		var existing int64
		err := conn.QueryRowContext(
			ctx,
			"SELECT id FROM incident WHERE resource_id = ? AND rule = ? AND closed_at IS NULL",
			inc.ResourceID, inc.Rule,
		).Scan(&existing)
		if err == nil {
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		res, err := conn.ExecContext(
			ctx,
			"INSERT INTO incident(resource_id, rule, opened_at, severity, summary, evidence) VALUES (?, ?, ?, ?, ?, ?)",
			inc.ResourceID, inc.Rule, nowOr(inc.OpenedAt), inc.Severity, inc.Summary, evJSON,
		)
		if err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "unique") {
				return nil
			}
			return err
		}
		id, err := res.LastInsertId()
		if err != nil {
			return err
		}
		newID = id
		created = true
		return nil
	})
	return newID, created, err
}

// CloseIncident closes the currently open incident for (resourceID, rule), merging
// closing evidence under evidence["closed"]. Returns (id, true, nil) when closed.
func (s *Store) CloseIncident(ctx context.Context, resourceID, rule string, closedAt int64, evidence map[string]any) (int64, bool, error) {
	var (
		closedID int64
		closed   bool
	)
	err := core.WithImmediateTx(ctx, s.db, func(ctx context.Context, conn *sql.Conn) error {
		row := conn.QueryRowContext(
			ctx,
			"SELECT id, resource_id, rule, opened_at, closed_at, severity, summary, evidence, entry_id FROM incident WHERE resource_id = ? AND rule = ? AND closed_at IS NULL",
			resourceID, rule,
		)
		cur, err := scanIncident(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		merged := make(map[string]any, len(cur.Evidence)+1)
		for k, v := range cur.Evidence {
			merged[k] = v
		}
		if evidence != nil {
			merged["closed"] = evidence
		}
		rawEv, err := json.Marshal(merged)
		if err != nil {
			return err
		}
		_, err = conn.ExecContext(
			ctx,
			"UPDATE incident SET closed_at = ?, evidence = ? WHERE id = ?",
			nowOr(closedAt), string(rawEv), cur.ID,
		)
		if err != nil {
			return err
		}
		closedID = cur.ID
		closed = true
		return nil
	})
	return closedID, closed, err
}

// IncidentFilter selects incidents in QueryIncidents / ListIncidents.
type IncidentFilter struct {
	OpenOnly   bool
	ResourceID string
	Limit      int
}

// ListIncidents returns incidents ordered newest-first.
func (s *Store) ListIncidents(ctx context.Context, filter IncidentFilter) ([]Incident, error) {
	return s.QueryIncidents(ctx, filter)
}

// QueryIncidents returns incidents matching filter, newest first.
func (s *Store) QueryIncidents(ctx context.Context, filter IncidentFilter) ([]Incident, error) {
	var (
		where []string
		args  []any
	)
	if filter.OpenOnly {
		where = append(where, "closed_at IS NULL")
	}
	if filter.ResourceID != "" {
		where = append(where, "resource_id = ?")
		args = append(args, filter.ResourceID)
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = 200
	}
	query := "SELECT id, resource_id, rule, opened_at, closed_at, severity, summary, evidence, entry_id FROM incident"
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += fmt.Sprintf(" ORDER BY opened_at DESC, id DESC LIMIT %d", limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Incident
	for rows.Next() {
		inc, err := scanIncident(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, inc)
	}
	return out, rows.Err()
}

// ── Value conversion helpers ──────────────────────────────────────────────────

func asInt(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case json.Number:
		n, _ := x.Int64()
		return int(n)
	default:
		return 0
	}
}

func asInt64(v any) int64 {
	switch x := v.(type) {
	case int:
		return int64(x)
	case int64:
		return x
	case float64:
		return int64(x)
	case json.Number:
		n, _ := x.Int64()
		return n
	default:
		return 0
	}
}

func asFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

func asStr(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}
