package memory

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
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

var (
	sessionByteRangeRE = regexp.MustCompile(`^\d+-\d+$`)
	ignoredDigestFiles = map[string]struct{}{"result.md": {}}
)

// SessionIndexReport mirrors kg/memory/sessions_index.py::SessionIndexReport.
type SessionIndexReport struct {
	DryRun           bool `json:"dry_run"`
	Scanned          int  `json:"scanned"`
	Indexed          int  `json:"indexed"`
	Updated          int  `json:"updated"`
	SkippedUnchanged int  `json:"skipped_unchanged"`
	SkippedBoundary  int  `json:"skipped_boundary"`
	SkippedInvalid   int  `json:"skipped_invalid"`
}

// SessionSearchHit mirrors kg/memory/sessions_index.py::SessionSearchHit.
type SessionSearchHit struct {
	ID         string  `json:"id"`
	Source     string  `json:"source"`
	SessionID  string  `json:"session_id"`
	Boundary   string  `json:"boundary"`
	Project    string  `json:"project"`
	CWD        string  `json:"cwd"`
	Branch     string  `json:"branch"`
	StartedAt  string  `json:"started_at"`
	EndedAt    string  `json:"ended_at"`
	BatchID    string  `json:"batch_id"`
	DigestPath string  `json:"digest_path"`
	ByteRange  string  `json:"byte_range"`
	Snippet    string  `json:"snippet"`
	Score      float64 `json:"score"`
}

// SessionSearchReport mirrors kg/memory/sessions_index.py::SessionSearchReport.
type SessionSearchReport struct {
	Query      string             `json:"query"`
	Boundary   string             `json:"boundary"`
	Project    *string            `json:"project"`
	Source     *string            `json:"source"`
	Hits       []SessionSearchHit `json:"hits"`
	TotalChars int                `json:"total_chars"`
	MaxChars   int                `json:"max_chars"`
	Truncated  bool               `json:"truncated"`
}

// SessionIndexOptions configures IndexCaptureInbox.
type SessionIndexOptions struct {
	DBPath   string
	InboxDir string
	DryRun   bool
	Lease    *LeaseSpec
	Clock    func() int64
}

// SessionSearchOptions configures SearchSessions.
type SessionSearchOptions struct {
	Vault        string
	DBPath       string
	CWD          string
	Boundary     string
	Project      string
	Source       string
	Limit        int
	MaxChars     int
	SnippetChars int
}

// InboxBatchInfo describes one directory under `.kg/capture/inbox/`.
type InboxBatchInfo struct {
	BatchID        string `json:"batch_id"`
	HasProposals   bool   `json:"has_proposals"`
	ProposalsPath  string `json:"proposals_path,omitempty"`
	ProposalsSHA   string `json:"proposals_sha,omitempty"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
	JobStatus      string `json:"job_status,omitempty"`
	DigestFiles    int    `json:"digest_files"`
}

// InboxReport summarizes `.kg/capture/inbox/*/` state.
type InboxReport struct {
	InboxDir      string              `json:"inbox_dir"`
	TotalBatches  int                 `json:"total_batches"`
	ProposalFiles int                 `json:"proposal_files"`
	DigestFiles   int                 `json:"digest_files"`
	Batches       []InboxBatchInfo    `json:"batches"`
	EnqueueReport *EnqueueReport      `json:"enqueue_report,omitempty"`
	IndexReport   *SessionIndexReport `json:"index_report,omitempty"`
}

type parsedDigest struct {
	digestID   string
	source     string
	sessionID  string
	boundary   string
	project    string
	cwd        string
	branch     string
	startedAt  string
	endedAt    string
	batchID    string
	digestPath string
	byteRange  string
	content    string
	tokens     string
	contentSHA string
}

// DigestIDFor computes the deterministic primary key matching Python's `digest_id_for`.
func DigestIDFor(source, sessionID, byteRange string) string {
	raw := source + "\x00" + sessionID + "\x00" + byteRange
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])[:32]
}

func metaStr(raw map[string]any, keys ...string) string {
	for _, k := range keys {
		val, ok := raw[k]
		if !ok || val == nil {
			continue
		}
		s := strings.TrimSpace(fmt.Sprint(val))
		if s != "" && s != "<nil>" {
			return s
		}
	}
	return ""
}

func parseDigestFile(
	mdFile string,
	batchID string,
	inboxRoot string,
	scrubber *core.Scrubber,
	cfg *core.BoundariesConfig,
) (*parsedDigest, string) {
	rawBytes, err := os.ReadFile(mdFile)
	if err != nil {
		return nil, "invalid"
	}
	trimmed := strings.TrimLeft(string(rawBytes), " \t\r\n")
	if !strings.HasPrefix(trimmed, "---") {
		return nil, "invalid"
	}
	doc, err := core.ParseDocument(rawBytes)
	if err != nil || !doc.HasFrontmatter {
		return nil, "invalid"
	}

	raw := doc.Meta.Raw
	if raw == nil {
		raw = map[string]any{}
	}
	source := strings.ToLower(metaStr(raw, "source"))
	sessionID := metaStr(raw, "session", "session_id")
	rawCWD := metaStr(raw, "cwd")
	rawProject := metaStr(raw, "project")
	rawBranch := metaStr(raw, "branch")
	startedAt := metaStr(raw, "from", "started_at")
	endedAt := metaStr(raw, "to", "ended_at")
	byteRange := metaStr(raw, "bytes", "byte_range")

	if source == "" || sessionID == "" {
		return nil, "invalid"
	}

	var match *core.BoundaryMatch
	if rawCWD != "" {
		match = storemem.ResolveCWD(rawCWD, cfg)
	}
	if match == nil {
		return nil, "boundary"
	}

	scrubbedBody := strings.TrimSpace(scrubber.Text(doc.Body))
	if scrubbedBody == "" {
		return nil, "invalid"
	}

	scrubbedCWD := scrubber.Text(rawCWD)
	scrubbedBranch := scrubber.Text(rawBranch)
	project := rawProject
	if project == "" {
		project = match.Project
	}
	sum := sha256.Sum256([]byte(scrubbedBody))
	contentSHA := hex.EncodeToString(sum[:])
	tokens := core.ComputeMemoryTokens(scrubbedBody)

	relPath := filepath.Base(mdFile)
	if rel, relErr := filepath.Rel(inboxRoot, mdFile); relErr == nil {
		relPath = filepath.ToSlash(rel)
	}

	return &parsedDigest{
		digestID:   DigestIDFor(source, sessionID, byteRange),
		source:     source,
		sessionID:  sessionID,
		boundary:   match.Boundary,
		project:    project,
		cwd:        scrubbedCWD,
		branch:     scrubbedBranch,
		startedAt:  startedAt,
		endedAt:    endedAt,
		batchID:    batchID,
		digestPath: relPath,
		byteRange:  byteRange,
		content:    scrubbedBody,
		tokens:     tokens,
		contentSHA: contentSHA,
	}, ""
}

type inboxDigestEntry struct {
	batchID string
	path    string
}

func iterInboxDigestFiles(inboxRoot string) []inboxDigestEntry {
	entries, err := os.ReadDir(inboxRoot)
	if err != nil {
		return nil
	}
	var batchNames []string
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			batchNames = append(batchNames, e.Name())
		}
	}
	sort.Strings(batchNames)

	var found []inboxDigestEntry
	for _, batchID := range batchNames {
		bDir := filepath.Join(inboxRoot, batchID)
		files, err := os.ReadDir(bDir)
		if err != nil {
			continue
		}
		var names []string
		for _, f := range files {
			if f.IsDir() || strings.HasPrefix(f.Name(), ".") {
				continue
			}
			low := strings.ToLower(f.Name())
			if !strings.HasSuffix(low, ".md") {
				continue
			}
			if _, ignored := ignoredDigestFiles[low]; ignored {
				continue
			}
			names = append(names, f.Name())
		}
		sort.Strings(names)
		for _, name := range names {
			found = append(found, inboxDigestEntry{
				batchID: batchID,
				path:    filepath.Join(bDir, name),
			})
		}
	}
	return found
}

// IndexCaptureInbox incrementally indexes scrubbed capture inbox markdown digests into
// `session_digest` (and via SQLite triggers into `session_digest_fts`).
func IndexCaptureInbox(ctx context.Context, vault string, opts SessionIndexOptions) (*SessionIndexReport, error) {
	paths := core.VaultPaths(vault)
	dbPath := opts.DBPath
	if strings.TrimSpace(dbPath) == "" {
		dbPath = paths.MemoryDB
	}
	inboxRoot := opts.InboxDir
	if strings.TrimSpace(inboxRoot) == "" {
		inboxRoot = paths.CaptureInbox
	}
	if abs, err := filepath.Abs(core.ExpandUser(inboxRoot)); err == nil {
		inboxRoot = abs
	}

	report := &SessionIndexReport{DryRun: opts.DryRun}
	files := iterInboxDigestFiles(inboxRoot)
	if len(files) == 0 {
		return report, nil
	}

	cfg, err := core.LoadBoundariesConfig(paths.VaultRoot)
	if err != nil {
		return nil, err
	}
	scrubber := core.ScrubberFor(paths.VaultRoot)

	var parsedItems []*parsedDigest
	for _, entry := range files {
		report.Scanned++
		p, skipReason := parseDigestFile(entry.path, entry.batchID, inboxRoot, scrubber, cfg)
		if p == nil {
			if skipReason == "boundary" {
				report.SkippedBoundary++
			} else {
				report.SkippedInvalid++
			}
			continue
		}
		parsedItems = append(parsedItems, p)
	}
	if len(parsedItems) == 0 {
		return report, nil
	}

	type digestKey struct {
		source    string
		sessionID string
		byteRange string
	}

	if opts.DryRun {
		existingSHAs := make(map[digestKey]string)
		if roStore, openErr := storemem.OpenReadOnly(ctx, dbPath); openErr == nil {
			defer roStore.Close()
			if ok, _ := core.TableExists(ctx, roStore.DB(), "session_digest"); ok {
				rows, qErr := roStore.DB().QueryContext(ctx, "SELECT source, session_id, byte_range, content_sha FROM session_digest")
				if qErr == nil {
					for rows.Next() {
						var k digestKey
						var sha string
						if rows.Scan(&k.source, &k.sessionID, &k.byteRange, &sha) == nil {
							existingSHAs[k] = sha
						}
					}
					_ = rows.Close()
				}
			}
		}
		for _, item := range parsedItems {
			k := digestKey{source: item.source, sessionID: item.sessionID, byteRange: item.byteRange}
			prev, exists := existingSHAs[k]
			if exists && prev == item.contentSHA {
				report.SkippedUnchanged++
			} else if exists {
				existingSHAs[k] = item.contentSHA
				report.Updated++
			} else {
				existingSHAs[k] = item.contentSHA
				report.Indexed++
			}
		}
		return report, nil
	}

	nowTS := time.Now().Unix()
	if opts.Clock != nil {
		nowTS = opts.Clock()
	}

	st, err := storemem.Open(ctx, dbPath)
	if err != nil {
		return nil, err
	}
	defer st.Close()

	txErr := core.WithImmediateTx(ctx, st.DB(), func(ctx context.Context, conn *sql.Conn) error {
		if opts.Lease != nil {
			ok, err := verifyLeaseQ(ctx, conn, opts.Lease)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("%w: 任务 #%d 租约已失效或已被接管，拒绝写入 session_digest", ErrVersionConflict, opts.Lease.JobID)
			}
		}

		for _, item := range parsedItems {
			var existingID, existingSHA string
			err := conn.QueryRowContext(ctx, `
				SELECT id, content_sha FROM session_digest
				WHERE source = ? AND session_id = ? AND byte_range = ?
			`, item.source, item.sessionID, item.byteRange).Scan(&existingID, &existingSHA)
			if err == nil {
				if existingSHA == item.contentSHA {
					report.SkippedUnchanged++
					continue
				}
				if _, err := conn.ExecContext(ctx, `
					UPDATE session_digest
					SET boundary = ?, project = ?, cwd = ?, branch = ?,
					    started_at = ?, ended_at = ?, batch_id = ?, digest_path = ?,
					    content = ?, tokens = ?, content_sha = ?, created_at = ?
					WHERE id = ?
				`,
					item.boundary, item.project, item.cwd, item.branch,
					item.startedAt, item.endedAt, item.batchID, item.digestPath,
					item.content, item.tokens, item.contentSHA, nowTS, existingID,
				); err != nil {
					return err
				}
				report.Updated++
				continue
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if _, err := conn.ExecContext(ctx, `
				INSERT INTO session_digest (
					id, source, session_id, boundary, project,
					cwd, branch, started_at, ended_at, batch_id,
					digest_path, byte_range, content, tokens,
					content_sha, created_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			`,
				item.digestID, item.source, item.sessionID, item.boundary, item.project,
				item.cwd, item.branch, item.startedAt, item.endedAt, item.batchID,
				item.digestPath, item.byteRange, item.content, item.tokens,
				item.contentSHA, nowTS,
			); err != nil {
				return err
			}
			report.Indexed++
		}
		return nil
	})
	if txErr != nil {
		return nil, txErr
	}
	return report, nil
}

type tombstonedOriginFilter struct {
	sessions          map[[2]string]struct{}
	ranges            map[[3]string]struct{}
	sessionsWithRange map[[2]string]struct{}
}

func loadTombstonedOriginFilter(ctx context.Context, db *sql.DB, boundary string) tombstonedOriginFilter {
	f := tombstonedOriginFilter{
		sessions:          make(map[[2]string]struct{}),
		ranges:            make(map[[3]string]struct{}),
		sessionsWithRange: make(map[[2]string]struct{}),
	}
	ok, err := core.TableExists(ctx, db, "memory_tombstone")
	if err != nil || !ok {
		return f
	}
	rows, err := db.QueryContext(ctx, `
		SELECT excluded_origins FROM memory_tombstone
		WHERE boundary = ? AND active = 1
	`, boundary)
	if err != nil {
		return f
	}
	defer rows.Close()

	for rows.Next() {
		var raw string
		if rows.Scan(&raw) != nil {
			continue
		}
		var items []map[string]any
		if json.Unmarshal([]byte(raw), &items) != nil {
			continue
		}
		for _, item := range items {
			src := strings.ToLower(strings.TrimSpace(anyString(item["source"])))
			sid := strings.TrimSpace(anyString(item["session_id"]))
			loc := strings.TrimSpace(anyString(item["locator"]))
			if loc == "" {
				loc = strings.TrimSpace(anyString(item["byte_range"]))
			}
			if src == "" || sid == "" {
				continue
			}
			if loc == "" || !sessionByteRangeRE.MatchString(loc) {
				f.sessions[[2]string{src, sid}] = struct{}{}
			} else {
				f.ranges[[3]string{src, sid, loc}] = struct{}{}
				f.sessionsWithRange[[2]string{src, sid}] = struct{}{}
			}
		}
	}
	return f
}

func anyString(v any) string {
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}

func (f tombstonedOriginFilter) isExcluded(source, sessionID, byteRange string) bool {
	src := strings.ToLower(strings.TrimSpace(source))
	sid := strings.TrimSpace(sessionID)
	br := strings.TrimSpace(byteRange)
	if _, ok := f.sessions[[2]string{src, sid}]; ok {
		return true
	}
	if br != "" {
		if _, ok := f.ranges[[3]string{src, sid, br}]; ok {
			return true
		}
		return false
	}
	_, ok := f.sessionsWithRange[[2]string{src, sid}]
	return ok
}

func extractSessionSnippet(content, rawQuery string, terms []string, maxLen int, scrubber *core.Scrubber) string {
	clean := strings.TrimSpace(scrubber.Text(content))
	if maxLen <= 0 || clean == "" {
		return ""
	}
	runes := []rune(clean)
	if len(runes) <= maxLen {
		return clean
	}

	lower := strings.ToLower(clean)
	bytePos := -1
	candidates := make([]string, 0, len(terms)+1)
	if rq := strings.ToLower(strings.TrimSpace(rawQuery)); rq != "" {
		candidates = append(candidates, rq)
	}
	for _, t := range terms {
		if s := strings.ToLower(strings.TrimSpace(t)); s != "" {
			candidates = append(candidates, s)
		}
	}
	for _, needle := range candidates {
		if idx := strings.Index(lower, needle); idx >= 0 {
			if bytePos < 0 || idx < bytePos {
				bytePos = idx
			}
		}
	}

	var snippet string
	if bytePos < 0 {
		if maxLen <= 3 {
			snippet = string(runes[:maxLen])
		} else {
			snippet = strings.TrimRight(string(runes[:maxLen-3]), " \t\r\n") + "..."
		}
	} else {
		matchRune := utf8.RuneCountInString(lower[:bytePos])
		lead := (maxLen - 6) / 3
		if lead < 0 {
			lead = 0
		}
		start := matchRune - lead
		if start < 0 {
			start = 0
		}
		prefix := ""
		if start > 0 {
			prefix = "..."
		}
		avail := maxLen - utf8.RuneCountInString(prefix)
		switch {
		case avail <= 0:
			end := matchRune + maxLen
			if end > len(runes) {
				end = len(runes)
			}
			snippet = string(runes[matchRune:end])
		case start+avail < len(runes):
			bodyLen := avail - 3
			if bodyLen < 0 {
				bodyLen = 0
			}
			end := start + bodyLen
			if end > len(runes) {
				end = len(runes)
			}
			snippet = prefix + strings.TrimSpace(string(runes[start:end])) + "..."
		default:
			end := len(runes)
			start = end - avail
			if start < 0 {
				start = 0
			}
			prefix = ""
			if start > 0 {
				prefix = "..."
				start += 3
				if start > end {
					start = end
				}
			}
			snippet = prefix + strings.TrimSpace(string(runes[start:end]))
		}
	}

	snippet = strings.TrimSpace(scrubber.Text(snippet))
	sRunes := []rune(snippet)
	if len(sRunes) > maxLen {
		if maxLen <= 3 {
			snippet = string(sRunes[:maxLen])
		} else {
			snippet = strings.TrimRight(string(sRunes[:maxLen-3]), " \t\r\n") + "..."
		}
	}
	return snippet
}

func bm25ToScore(rank float64) float64 {
	if rank < 0 {
		return math.Round(-rank*1e6) / 1e6
	}
	return math.Round((1.0/(1.0+rank))*1e6) / 1e6
}

// SearchSessions performs boundary-isolated read-only FTS5 BM25 search over L2 session digests
// with active tombstone origin filtering and strict character budgets.
func SearchSessions(ctx context.Context, query string, opts SessionSearchOptions) (*SessionSearchReport, error) {
	paths := core.VaultPaths(opts.Vault)
	cfg, err := core.LoadBoundariesConfig(paths.VaultRoot)
	if err != nil {
		return nil, err
	}

	trimmedCWD := strings.TrimSpace(opts.CWD)
	trimmedBoundary := strings.TrimSpace(opts.Boundary)
	var resolvedBoundary string
	if trimmedCWD != "" {
		match := storemem.ResolveCWD(trimmedCWD, cfg)
		if match == nil {
			return nil, fmt.Errorf("%w: 目录 %s 未命中任何已配置边界或位于 deny 列表，已拒绝检索（fail-closed）", ErrBoundaryViolation, trimmedCWD)
		}
		if trimmedBoundary != "" && trimmedBoundary != match.Boundary {
			return nil, fmt.Errorf("%w: 跨边界检索被拒绝：boundary=%q 与目录边界 %q 不一致", ErrBoundaryViolation, trimmedBoundary, match.Boundary)
		}
		resolvedBoundary = match.Boundary
	} else if trimmedBoundary != "" {
		if _, ok := cfg.Boundaries[trimmedBoundary]; !ok {
			return nil, fmt.Errorf("%w: 边界 %q 未在 boundaries.yaml 中配置，已拒绝检索（fail-closed）", ErrBoundaryViolation, trimmedBoundary)
		}
		resolvedBoundary = trimmedBoundary
	} else {
		return nil, fmt.Errorf("%w: 必须提供 cwd 或 boundary 才能检索会话摘要（fail-closed）", ErrBoundaryViolation)
	}

	cleanedQuery := strings.TrimSpace(query)
	var projPtr, srcPtr *string
	if p := strings.TrimSpace(opts.Project); p != "" {
		projPtr = &p
	}
	if s := strings.ToLower(strings.TrimSpace(opts.Source)); s != "" {
		srcPtr = &s
	}

	limit := opts.Limit
	if limit == 0 {
		limit = 8
	}
	maxChars := opts.MaxChars
	if maxChars == 0 {
		maxChars = 2400
	}
	snippetChars := opts.SnippetChars
	if snippetChars == 0 {
		snippetChars = 320
	}

	empty := &SessionSearchReport{
		Query:      cleanedQuery,
		Boundary:   resolvedBoundary,
		Project:    projPtr,
		Source:     srcPtr,
		Hits:       []SessionSearchHit{},
		TotalChars: 0,
		MaxChars:   maxChars,
		Truncated:  false,
	}
	if limit <= 0 || maxChars <= 0 || snippetChars <= 0 {
		return empty, nil
	}

	dbPath := opts.DBPath
	if strings.TrimSpace(dbPath) == "" {
		dbPath = paths.MemoryDB
	}
	st, err := storemem.OpenReadOnly(ctx, dbPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return empty, nil
		}
		return nil, err
	}
	defer st.Close()

	db := st.DB()
	hasDigest, _ := core.TableExists(ctx, db, "session_digest")
	hasFTS, _ := core.TableExists(ctx, db, "session_digest_fts")
	if !hasDigest || !hasFTS {
		return empty, nil
	}

	where := []string{"d.boundary = ?"}
	params := []any{resolvedBoundary}
	if projPtr != nil {
		where = append(where, "d.project = ?")
		params = append(params, *projPtr)
	}
	if srcPtr != nil {
		where = append(where, "d.source = ?")
		params = append(params, *srcPtr)
	}
	whereSQL := strings.Join(where, " AND ")

	type rankedDigest struct {
		d     storemem.SessionDigest
		score float64
	}
	scanDigests := func(rows *sql.Rows, withRank bool) ([]rankedDigest, error) {
		var out []rankedDigest
		for rows.Next() {
			var d storemem.SessionDigest
			var rank float64
			var sErr error
			if withRank {
				sErr = rows.Scan(
					&d.ID, &d.Source, &d.SessionID, &d.Boundary, &d.Project, &d.CWD, &d.Branch,
					&d.StartedAt, &d.EndedAt, &d.BatchID, &d.DigestPath, &d.ByteRange,
					&d.Content, &d.Tokens, &d.ContentSHA, &d.CreatedAt, &rank,
				)
			} else {
				sErr = rows.Scan(
					&d.ID, &d.Source, &d.SessionID, &d.Boundary, &d.Project, &d.CWD, &d.Branch,
					&d.StartedAt, &d.EndedAt, &d.BatchID, &d.DigestPath, &d.ByteRange,
					&d.Content, &d.Tokens, &d.ContentSHA, &d.CreatedAt,
				)
			}
			if sErr != nil {
				return nil, sErr
			}
			sc := 1.0
			if withRank {
				sc = bm25ToScore(rank)
			}
			out = append(out, rankedDigest{d: d, score: sc})
		}
		return out, rows.Err()
	}

	var ranked []rankedDigest
	terms := strings.Fields(core.ComputeMemoryTokens(cleanedQuery))

	if cleanedQuery == "" {
		rows, err := db.QueryContext(ctx, fmt.Sprintf(`
			SELECT d.id, d.source, d.session_id, d.boundary, d.project, d.cwd, d.branch,
			       d.started_at, d.ended_at, d.batch_id, d.digest_path, d.byte_range,
			       d.content, d.tokens, d.content_sha, d.created_at
			FROM session_digest d
			WHERE %s
			ORDER BY d.ended_at DESC, d.created_at DESC, d.id ASC
		`, whereSQL), params...)
		if err != nil {
			return nil, err
		}
		ranked, err = scanDigests(rows, false)
		_ = rows.Close()
		if err != nil {
			return nil, err
		}
	} else {
		if ftsQ := core.BuildFTSQuery(terms); ftsQ != "" {
			args := make([]any, 0, len(params)+1)
			args = append(args, ftsQ)
			args = append(args, params...)
			rows, qErr := db.QueryContext(ctx, fmt.Sprintf(`
				SELECT d.id, d.source, d.session_id, d.boundary, d.project, d.cwd, d.branch,
				       d.started_at, d.ended_at, d.batch_id, d.digest_path, d.byte_range,
				       d.content, d.tokens, d.content_sha, d.created_at,
				       bm25(session_digest_fts) AS rank
				FROM session_digest_fts
				JOIN session_digest d ON session_digest_fts.rowid = d.rowid
				WHERE session_digest_fts MATCH ? AND %s
				ORDER BY rank ASC, d.created_at DESC, d.id ASC
			`, whereSQL), args...)
			if qErr == nil {
				ranked, _ = scanDigests(rows, true)
				_ = rows.Close()
			}
		}
		if len(ranked) == 0 {
			qLow := strings.ToLower(cleanedQuery)
			rows, err := db.QueryContext(ctx, fmt.Sprintf(`
				SELECT d.id, d.source, d.session_id, d.boundary, d.project, d.cwd, d.branch,
				       d.started_at, d.ended_at, d.batch_id, d.digest_path, d.byte_range,
				       d.content, d.tokens, d.content_sha, d.created_at
				FROM session_digest d
				WHERE %s
				ORDER BY d.ended_at DESC, d.created_at DESC, d.id ASC
			`, whereSQL), params...)
			if err != nil {
				return nil, err
			}
			allRows, scanErr := scanDigests(rows, false)
			_ = rows.Close()
			if scanErr != nil {
				return nil, scanErr
			}
			for _, rd := range allRows {
				if strings.Contains(strings.ToLower(rd.d.Content), qLow) ||
					strings.Contains(strings.ToLower(rd.d.Project), qLow) ||
					strings.Contains(strings.ToLower(rd.d.SessionID), qLow) {
					rd.score = 0.5
					ranked = append(ranked, rd)
				}
			}
		}
	}

	if len(ranked) == 0 {
		return empty, nil
	}

	excl := loadTombstonedOriginFilter(ctx, db, resolvedBoundary)
	scrubber := core.ScrubberFor(paths.VaultRoot)
	minTailBudget := 20
	if maxChars < minTailBudget {
		minTailBudget = maxChars
	}

	hits := make([]SessionSearchHit, 0)
	totalChars := 0
	truncated := false

	for _, rd := range ranked {
		d := rd.d
		if excl.isExcluded(d.Source, d.SessionID, d.ByteRange) {
			continue
		}
		if len(hits) >= limit {
			truncated = true
			break
		}
		remaining := maxChars - totalChars
		if remaining <= 0 || (len(hits) > 0 && remaining < minTailBudget) {
			truncated = true
			break
		}
		effLimit := snippetChars
		if remaining < effLimit {
			effLimit = remaining
		}
		snippet := extractSessionSnippet(d.Content, cleanedQuery, terms, effLimit, scrubber)
		if snippet == "" {
			continue
		}
		snipLen := utf8.RuneCountInString(snippet)
		if totalChars+snipLen > maxChars {
			truncated = true
			break
		}
		hits = append(hits, SessionSearchHit{
			ID:         d.ID,
			Source:     scrubber.Text(d.Source),
			SessionID:  d.SessionID,
			Boundary:   d.Boundary,
			Project:    scrubber.Text(d.Project),
			CWD:        scrubber.Text(d.CWD),
			Branch:     scrubber.Text(d.Branch),
			StartedAt:  d.StartedAt,
			EndedAt:    d.EndedAt,
			BatchID:    d.BatchID,
			DigestPath: d.DigestPath,
			ByteRange:  d.ByteRange,
			Snippet:    snippet,
			Score:      math.Round(rd.score*1e6) / 1e6,
		})
		totalChars += snipLen
	}

	return &SessionSearchReport{
		Query:      cleanedQuery,
		Boundary:   resolvedBoundary,
		Project:    projPtr,
		Source:     srcPtr,
		Hits:       hits,
		TotalChars: totalChars,
		MaxChars:   maxChars,
		Truncated:  truncated,
	}, nil
}

// InspectInbox scans `.kg/capture/inbox/*/` strictly read-only, reporting proposals.json
// batches, existing memory_job status, and digest markdown file counts.
func InspectInbox(ctx context.Context, vault, dbPath, inboxDir string) (*InboxReport, error) {
	paths := core.VaultPaths(vault)
	if strings.TrimSpace(dbPath) == "" {
		dbPath = paths.MemoryDB
	}
	if strings.TrimSpace(inboxDir) == "" {
		inboxDir = paths.CaptureInbox
	}
	if abs, err := filepath.Abs(core.ExpandUser(inboxDir)); err == nil {
		inboxDir = abs
	}

	report := &InboxReport{
		InboxDir: inboxDir,
		Batches:  []InboxBatchInfo{},
	}

	entries, err := os.ReadDir(inboxDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return report, nil
		}
		return nil, err
	}

	// Optionally inspect existing memory_job statuses by idempotency_key.
	jobStatusByKey := make(map[string]string)
	if roStore, openErr := storemem.OpenReadOnly(ctx, dbPath); openErr == nil {
		defer roStore.Close()
		if ok, _ := core.TableExists(ctx, roStore.DB(), "memory_job"); ok {
			rows, qErr := roStore.DB().QueryContext(ctx, "SELECT idempotency_key, status FROM memory_job WHERE idempotency_key IS NOT NULL")
			if qErr == nil {
				for rows.Next() {
					var k, st string
					if rows.Scan(&k, &st) == nil {
						jobStatusByKey[k] = st
					}
				}
				_ = rows.Close()
			}
		}
	}

	var batchNames []string
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			batchNames = append(batchNames, e.Name())
		}
	}
	sort.Strings(batchNames)

	for _, batchID := range batchNames {
		bDir := filepath.Join(inboxDir, batchID)
		info := InboxBatchInfo{BatchID: batchID}

		propPath := filepath.Join(bDir, "proposals.json")
		if raw, rErr := os.ReadFile(propPath); rErr == nil {
			sum := sha256.Sum256(raw)
			sha := hex.EncodeToString(sum[:])
			idemKey := fmt.Sprintf("proposals:%s:%s", batchID, sha[:12])
			info.HasProposals = true
			info.ProposalsPath = propPath
			info.ProposalsSHA = sha
			info.IdempotencyKey = idemKey
			info.JobStatus = jobStatusByKey[idemKey]
			report.ProposalFiles++
		}

		files, _ := os.ReadDir(bDir)
		for _, f := range files {
			if f.IsDir() || strings.HasPrefix(f.Name(), ".") {
				continue
			}
			low := strings.ToLower(f.Name())
			if strings.HasSuffix(low, ".md") {
				if _, ignored := ignoredDigestFiles[low]; !ignored {
					info.DigestFiles++
					report.DigestFiles++
				}
			}
		}

		report.Batches = append(report.Batches, info)
	}
	report.TotalBatches = len(report.Batches)
	return report, nil
}
