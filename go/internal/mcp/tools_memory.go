package mcp

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	"github.com/Zzhihon/knowledge-graph/go/internal/store/memory"
)

var (
	canonicalKeyRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,127}$`)
	byteRangeRE    = regexp.MustCompile(`^\d+-\d+$`)
)

func memoryItemMap(
	rec memory.MemoryRecord,
	stale *bool,
	score *float64,
	matchedBy []string,
) map[string]any {
	item := map[string]any{
		"id":               rec.ID,
		"lineage_id":       rec.LineageID,
		"version":          rec.Version,
		"kind":             rec.Kind,
		"content":          rec.Content,
		"canonical_key":    strPtrToAny(rec.CanonicalKey),
		"boundary":         rec.Boundary,
		"scope":            rec.Scope,
		"source_kind":      rec.SourceKind,
		"status":           rec.Status,
		"tier":             rec.Tier,
		"pinned":           rec.Pinned,
		"evidence_ref":     strPtrToAny(rec.EvidenceRef),
		"valid_from":       strPtrToAny(rec.ValidFrom),
		"valid_until":      strPtrToAny(rec.ValidUntil),
		"review_after":     formatISOPtr(rec.ReviewAfter),
		"created_at":       formatISO(rec.CreatedAt),
		"confirmed_at":     formatISOPtr(rec.ConfirmedAt),
		"restorable_until": formatISOPtr(rec.RestorableUntil),
	}
	if stale != nil {
		item["stale"] = *stale
	}
	if score != nil {
		item["score"] = round4(*score)
	}
	if matchedBy != nil {
		item["matched_by"] = matchedBy
	}
	return item
}

func strPtrToAny(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func memoryErrToMap(err error) map[string]any {
	msg := cleanSentinelPrefix(err.Error())
	switch {
	case errors.Is(err, memory.ErrBoundaryViolation):
		return errMap(
			"boundary_denied",
			msg,
			"先在 <vault>/.kg/memory/boundaries.yaml 配置该目录的信任边界",
		)
	case errors.Is(err, memory.ErrSensitiveContent):
		return errMap(
			"sensitive_content",
			msg,
			"去掉密钥、token、私网地址或凭据后再提交",
		)
	case errors.Is(err, memory.ErrTombstoneBlocked):
		return errMap(
			"tombstone_blocked",
			msg,
			"该内容已被遗忘封锁，不可自动复活；如需恢复请走 CLI",
		)
	case errors.Is(err, memory.ErrIdempotencyConflict):
		return errMap(
			"idempotency_conflict",
			msg,
			"相同 idempotency_key 不允许承载不同内容，请更换键",
		)
	case errors.Is(err, memory.ErrVersionConflict):
		return errMap("version_conflict", msg, "")
	case errors.Is(err, memory.ErrNotFound):
		return errMap("memory_not_found", msg, "")
	default:
		return errMap("invalid_request", msg, "")
	}
}

func cleanSentinelPrefix(msg string) string {
	for _, pref := range []string{
		memory.ErrBoundaryViolation.Error() + ": ",
		memory.ErrSensitiveContent.Error() + ": ",
		memory.ErrTombstoneBlocked.Error() + ": ",
		memory.ErrIdempotencyConflict.Error() + ": ",
		memory.ErrVersionConflict.Error() + ": ",
		memory.ErrNotFound.Error() + ": ",
	} {
		if strings.HasPrefix(msg, pref) {
			return strings.TrimPrefix(msg, pref)
		}
	}
	return msg
}

func (p *Plane) resolveBoundaryForCWD(cwdArg string) (*core.BoundaryMatch, string, error) {
	effective, err := p.EffectiveCWD(cwdArg)
	if err != nil {
		return nil, "", err
	}
	cfg, err := core.LoadBoundariesConfig(p.Vault)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %v", memory.ErrBoundaryViolation, err)
	}
	match := memory.ResolveCWD(effective, cfg)
	if match == nil {
		return nil, "", fmt.Errorf(
			"%w: 目录 %s 未命中任何已配置边界或位于 deny 列表，已拒绝访问（fail-closed）",
			memory.ErrBoundaryViolation, effective,
		)
	}
	return match, effective, nil
}

func validateMemoryKind(kind string) (string, error) {
	switch kind {
	case "preference", "rule", "fact":
		return kind, nil
	default:
		return "", fmt.Errorf("无效的记忆类型：%q，仅允许 preference, rule, fact", kind)
	}
}

func validateCanonicalKey(raw string) (*string, error) {
	cleaned := strings.ToLower(strings.TrimSpace(raw))
	if cleaned == "" {
		return nil, nil
	}
	if !canonicalKeyRE.MatchString(cleaned) {
		return nil, fmt.Errorf("无效的 canonical_key：%q", raw)
	}
	return &cleaned, nil
}

func validateISOTemporal(raw, field string) (*string, error) {
	cleaned := strings.TrimSpace(raw)
	if cleaned == "" {
		return nil, nil
	}
	if len(cleaned) == 10 {
		if _, err := time.Parse("2006-01-02", cleaned); err != nil {
			return nil, fmt.Errorf("%s 不是合法的 ISO 日期/时间：%q", field, raw)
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
	} {
		if _, err := time.Parse(layout, norm); err == nil {
			return &cleaned, nil
		}
	}
	return nil, fmt.Errorf("%s 不是合法的 ISO 日期/时间：%q", field, raw)
}

func validateTemporalRange(validFrom, validUntil *string) error {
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

func newRandomID(prefix string) string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return prefix + "-" + hex.EncodeToString(b[:])
}

// computeRequestHash reproduces Python's `json.dumps(payload, ensure_ascii=False, sort_keys=True)`
// SHA-256 hash so idempotency_key replays match identically across Python and Go.
func computeRequestHash(op, boundary, scope, kind, contentSHA string, canonicalKey *string) string {
	encVal := func(v any) string {
		b, _ := MarshalCompactJSON(v)
		return string(b)
	}
	var ck any
	if canonicalKey != nil {
		ck = *canonicalKey
	}
	// Alphabetical key order: boundary, canonical_key, content_sha, kind, op, scope.
	serialized := fmt.Sprintf(
		`{"boundary": %s, "canonical_key": %s, "content_sha": %s, "kind": %s, "op": %s, "scope": %s}`,
		encVal(boundary),
		encVal(ck),
		encVal(contentSHA),
		encVal(kind),
		encVal(op),
		encVal(scope),
	)
	sum := sha256.Sum256([]byte(serialized))
	return hex.EncodeToString(sum[:])
}

// ── 8. memory_recall (readonly profile) ──────────────────────────────────────

func (p *Plane) MemoryRecall(
	ctx context.Context,
	query string,
	cwd string,
	kind string,
	limit int,
	includeCandidates bool,
	asOf string,
) map[string]any {
	if limit <= 0 {
		limit = 8
	}
	if limit > 20 {
		limit = 20
	}
	out := map[string]any{
		"query":   query,
		"results": []any{},
	}

	match, _, err := p.resolveBoundaryForCWD(cwd)
	if err != nil {
		out["error"] = memoryErrToMap(err)
		return out
	}
	cleanedKind := strings.TrimSpace(kind)
	if cleanedKind != "" {
		if _, err := validateMemoryKind(cleanedKind); err != nil {
			out["error"] = memoryErrToMap(err)
			return out
		}
	}
	cleanedAsOfPtr, err := validateISOTemporal(asOf, "as_of")
	if err != nil {
		out["error"] = memoryErrToMap(err)
		return out
	}
	cleanedAsOf := ""
	if cleanedAsOfPtr != nil {
		cleanedAsOf = *cleanedAsOfPtr
	}

	mStore, release, err := p.openMemoryRO(ctx)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			out["count"] = 0
			return out
		}
		out["error"] = errMap("store_error", fmt.Sprintf("读取记忆库失败：%v", err), "")
		return out
	}
	defer release()

	var qEmb []float32
	if strings.TrimSpace(query) != "" {
		if mc := p.modelClient(); mc != nil && mc.Enabled() {
			if vec, embErr := mc.EmbedQuery(ctx, "", query); embErr == nil && len(vec) > 0 {
				qEmb = vec
			}
		}
	}

	hits, err := mStore.Recall(ctx, memory.RecallOptions{
		Query:             query,
		Boundary:          match.Boundary,
		Project:           match.Project,
		Kind:              cleanedKind,
		Limit:             limit,
		IncludeCandidates: includeCandidates,
		AsOf:              cleanedAsOf,
		QueryEmbedding:    qEmb,
		Now:               p.Now(),
	})
	if err != nil {
		out["error"] = memoryErrToMap(err)
		return out
	}

	results := make([]any, 0, len(hits))
	for _, h := range hits {
		stale := h.Stale
		score := h.Score
		mb := h.MatchedBy
		if mb == nil {
			mb = []string{}
		}
		results = append(results, memoryItemMap(h.Memory, &stale, &score, mb))
	}
	out["results"] = results
	out["count"] = len(results)
	return out
}

// ── 9. memory_read (readonly profile) ────────────────────────────────────────

func (p *Plane) MemoryRead(ctx context.Context, id, cwd string) map[string]any {
	match, _, err := p.resolveBoundaryForCWD(cwd)
	if err != nil {
		return map[string]any{"id": id, "error": memoryErrToMap(err)}
	}
	mStore, release, err := p.openMemoryRO(ctx)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]any{
				"id":    id,
				"error": memoryErrToMap(fmt.Errorf("%w: 未找到记忆：%s", memory.ErrNotFound, id)),
			}
		}
		return map[string]any{
			"id":    id,
			"error": errMap("store_error", fmt.Sprintf("读取记忆库失败：%v", err), ""),
		}
	}
	defer release()

	rec, err := mStore.GetMemory(ctx, strings.TrimSpace(id), match.Boundary)
	if err != nil {
		return map[string]any{"id": id, "error": memoryErrToMap(err)}
	}
	return memoryItemMap(*rec, nil, nil, nil)
}

// ── 10. session_search (readonly profile) ────────────────────────────────────

type sessionOriginKey struct {
	source    string
	sessionID string
}

type sessionRangeKey struct {
	source    string
	sessionID string
	byteRange string
}

type tombstonedOrigins struct {
	sessions          map[sessionOriginKey]struct{}
	ranges            map[sessionRangeKey]struct{}
	sessionsWithRange map[sessionOriginKey]struct{}
}

func loadTombstonedOrigins(ctx context.Context, db *sql.DB, boundary string) tombstonedOrigins {
	res := tombstonedOrigins{
		sessions:          make(map[sessionOriginKey]struct{}),
		ranges:            make(map[sessionRangeKey]struct{}),
		sessionsWithRange: make(map[sessionOriginKey]struct{}),
	}
	hasTable, err := core.TableExists(ctx, db, "memory_tombstone")
	if err != nil || !hasTable {
		return res
	}
	rows, err := db.QueryContext(
		ctx,
		"SELECT excluded_origins FROM memory_tombstone WHERE boundary = ? AND active = 1",
		boundary,
	)
	if err != nil {
		return res
	}
	defer rows.Close()

	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			continue
		}
		var items []map[string]any
		if err := json.Unmarshal([]byte(raw), &items); err != nil {
			continue
		}
		for _, item := range items {
			src := strings.ToLower(strings.TrimSpace(fmt.Sprint(item["source"])))
			if item["source"] == nil {
				src = ""
			}
			sid := strings.TrimSpace(fmt.Sprint(item["session_id"]))
			if item["session_id"] == nil {
				sid = ""
			}
			loc := ""
			if item["locator"] != nil {
				loc = strings.TrimSpace(fmt.Sprint(item["locator"]))
			}
			if loc == "" && item["byte_range"] != nil {
				loc = strings.TrimSpace(fmt.Sprint(item["byte_range"]))
			}
			if src == "" || sid == "" {
				continue
			}
			if loc == "" || !byteRangeRE.MatchString(loc) {
				res.sessions[sessionOriginKey{source: src, sessionID: sid}] = struct{}{}
			} else {
				res.ranges[sessionRangeKey{source: src, sessionID: sid, byteRange: loc}] = struct{}{}
				res.sessionsWithRange[sessionOriginKey{source: src, sessionID: sid}] = struct{}{}
			}
		}
	}
	return res
}

func (t tombstonedOrigins) isExcluded(source, sessionID, byteRange string) bool {
	src := strings.ToLower(strings.TrimSpace(source))
	sid := strings.TrimSpace(sessionID)
	br := strings.TrimSpace(byteRange)
	sk := sessionOriginKey{source: src, sessionID: sid}
	if _, ok := t.sessions[sk]; ok {
		return true
	}
	if br != "" {
		if _, ok := t.ranges[sessionRangeKey{source: src, sessionID: sid, byteRange: br}]; ok {
			return true
		}
		return false
	}
	_, ok := t.sessionsWithRange[sk]
	return ok
}

func extractSessionSnippet(content, rawQuery string, terms []string, maxLen int, sc *core.Scrubber) string {
	clean := strings.TrimSpace(sc.Text(content))
	if maxLen <= 0 || clean == "" {
		return ""
	}
	cleanRunes := []rune(clean)
	if len(cleanRunes) <= maxLen {
		return clean
	}

	lower := strings.ToLower(clean)
	bytePos := -1
	cands := make([]string, 0, len(terms)+1)
	if rq := strings.ToLower(strings.TrimSpace(rawQuery)); rq != "" {
		cands = append(cands, rq)
	}
	for _, t := range terms {
		if s := strings.ToLower(strings.TrimSpace(t)); s != "" {
			cands = append(cands, s)
		}
	}
	for _, needle := range cands {
		if idx := strings.Index(lower, needle); idx >= 0 {
			if bytePos < 0 || idx < bytePos {
				bytePos = idx
			}
		}
	}

	var snippet string
	if bytePos < 0 {
		if maxLen <= 3 {
			snippet = string(cleanRunes[:maxLen])
		} else {
			snippet = strings.TrimRight(string(cleanRunes[:maxLen-3]), " \t\n\r") + "..."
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
			end := min(matchRune+maxLen, len(cleanRunes))
			snippet = string(cleanRunes[matchRune:end])
		case start+avail < len(cleanRunes):
			bodyLen := max(0, avail-3)
			end := min(start+bodyLen, len(cleanRunes))
			snippet = prefix + strings.TrimSpace(string(cleanRunes[start:end])) + "..."
		default:
			end := len(cleanRunes)
			start = max(0, end-avail)
			prefix = ""
			if start > 0 {
				prefix = "..."
				start = min(end, start+3)
			}
			snippet = prefix + strings.TrimSpace(string(cleanRunes[start:end]))
		}
	}

	snippet = strings.TrimSpace(sc.Text(snippet))
	snipRunes := []rune(snippet)
	if len(snipRunes) > maxLen {
		if maxLen <= 3 {
			snippet = string(snipRunes[:maxLen])
		} else {
			snippet = strings.TrimRight(string(snipRunes[:maxLen-3]), " \t\n\r") + "..."
		}
	}
	return snippet
}

func bm25SessionScore(rank float64) float64 {
	if rank < 0 {
		return math.Round(-rank*1e6) / 1e6
	}
	return math.Round((1.0/(1.0+rank))*1e6) / 1e6
}

func (p *Plane) SessionSearch(
	ctx context.Context,
	query string,
	cwd string,
	project string,
	source string,
	limit int,
	maxChars int,
) map[string]any {
	if limit <= 0 {
		limit = 8
	}
	if limit > 20 {
		limit = 20
	}
	if maxChars <= 0 {
		maxChars = 2400
	}
	if maxChars < 200 {
		maxChars = 200
	}
	if maxChars > 6000 {
		maxChars = 6000
	}

	cleanedQuery := strings.TrimSpace(query)
	cleanedProject := strings.TrimSpace(project)
	cleanedSource := strings.ToLower(strings.TrimSpace(source))

	out := map[string]any{
		"query":   cleanedQuery,
		"results": []any{},
	}

	match, _, err := p.resolveBoundaryForCWD(cwd)
	if err != nil {
		out["error"] = memoryErrToMap(err)
		return out
	}

	emptyReport := func() map[string]any {
		out["boundary"] = match.Boundary
		out["project"] = nilIfEmpty(cleanedProject)
		out["source"] = nilIfEmpty(cleanedSource)
		out["results"] = []any{}
		out["count"] = 0
		out["total_chars"] = 0
		out["max_chars"] = maxChars
		out["truncated"] = false
		return out
	}

	mStore, release, err := p.openMemoryRO(ctx)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return emptyReport()
		}
		out["error"] = errMap("store_error", fmt.Sprintf("读取记忆库失败：%v", err), "")
		return out
	}
	defer release()

	db := mStore.DB()
	hasDigest, _ := core.TableExists(ctx, db, "session_digest")
	hasFTS, _ := core.TableExists(ctx, db, "session_digest_fts")
	if !hasDigest || !hasFTS {
		return emptyReport()
	}

	where := []string{"d.boundary = ?"}
	params := []any{match.Boundary}
	if cleanedProject != "" {
		where = append(where, "d.project = ?")
		params = append(params, cleanedProject)
	}
	if cleanedSource != "" {
		where = append(where, "d.source = ?")
		params = append(params, cleanedSource)
	}
	whereSQL := strings.Join(where, " AND ")

	type rankedDigest struct {
		digest memory.SessionDigest
		score  float64
	}
	var ranked []rankedDigest
	terms := strings.Fields(core.ComputeMemoryTokens(cleanedQuery))

	scanDigest := func(rows *sql.Rows, withRank bool) ([]rankedDigest, error) {
		var list []rankedDigest
		for rows.Next() {
			var d memory.SessionDigest
			var rank float64
			var scanErr error
			if withRank {
				scanErr = rows.Scan(
					&d.ID, &d.Source, &d.SessionID, &d.Boundary, &d.Project, &d.CWD, &d.Branch,
					&d.StartedAt, &d.EndedAt, &d.BatchID, &d.DigestPath, &d.ByteRange,
					&d.Content, &d.Tokens, &d.ContentSHA, &d.CreatedAt, &rank,
				)
			} else {
				scanErr = rows.Scan(
					&d.ID, &d.Source, &d.SessionID, &d.Boundary, &d.Project, &d.CWD, &d.Branch,
					&d.StartedAt, &d.EndedAt, &d.BatchID, &d.DigestPath, &d.ByteRange,
					&d.Content, &d.Tokens, &d.ContentSHA, &d.CreatedAt,
				)
			}
			if scanErr != nil {
				return nil, scanErr
			}
			sc := 1.0
			if withRank {
				sc = bm25SessionScore(rank)
			}
			list = append(list, rankedDigest{digest: d, score: sc})
		}
		return list, rows.Err()
	}

	if cleanedQuery == "" {
		rows, qErr := db.QueryContext(ctx, fmt.Sprintf(`
			SELECT d.id, d.source, d.session_id, d.boundary, d.project, d.cwd, d.branch,
			       d.started_at, d.ended_at, d.batch_id, d.digest_path, d.byte_range,
			       d.content, d.tokens, d.content_sha, d.created_at
			FROM session_digest d
			WHERE %s
			ORDER BY d.ended_at DESC, d.created_at DESC, d.id ASC
		`, whereSQL), params...)
		if qErr == nil {
			ranked, _ = scanDigest(rows, false)
			_ = rows.Close()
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
				ranked, _ = scanDigest(rows, true)
				_ = rows.Close()
			}
		}

		if len(ranked) == 0 {
			qLow := strings.ToLower(cleanedQuery)
			rows, qErr := db.QueryContext(ctx, fmt.Sprintf(`
				SELECT d.id, d.source, d.session_id, d.boundary, d.project, d.cwd, d.branch,
				       d.started_at, d.ended_at, d.batch_id, d.digest_path, d.byte_range,
				       d.content, d.tokens, d.content_sha, d.created_at
				FROM session_digest d
				WHERE %s
				ORDER BY d.ended_at DESC, d.created_at DESC, d.id ASC
			`, whereSQL), params...)
			if qErr == nil {
				allRows, _ := scanDigest(rows, false)
				_ = rows.Close()
				for _, rd := range allRows {
					if strings.Contains(strings.ToLower(rd.digest.Content), qLow) ||
						strings.Contains(strings.ToLower(rd.digest.Project), qLow) ||
						strings.Contains(strings.ToLower(rd.digest.SessionID), qLow) {
						rd.score = 0.5
						ranked = append(ranked, rd)
					}
				}
			}
		}
	}

	if len(ranked) == 0 {
		return emptyReport()
	}

	excl := loadTombstonedOrigins(ctx, db, match.Boundary)
	scrubber := p.ScrubberInstance()

	const snippetChars = 320
	minTailBudget := min(20, maxChars)
	hitsOut := make([]any, 0, min(len(ranked), limit))
	totalChars := 0
	truncated := false

	for _, rd := range ranked {
		d := rd.digest
		if excl.isExcluded(d.Source, d.SessionID, d.ByteRange) {
			continue
		}
		if len(hitsOut) >= limit {
			truncated = true
			break
		}
		remaining := maxChars - totalChars
		if remaining <= 0 || (len(hitsOut) > 0 && remaining < minTailBudget) {
			truncated = true
			break
		}
		effLimit := min(snippetChars, remaining)
		snippet := extractSessionSnippet(d.Content, cleanedQuery, terms, effLimit, scrubber)
		if snippet == "" {
			continue
		}
		snipLen := utf8.RuneCountInString(snippet)
		if totalChars+snipLen > maxChars {
			truncated = true
			break
		}
		hitsOut = append(hitsOut, map[string]any{
			"id":          d.ID,
			"source":      scrubber.Text(d.Source),
			"session_id":  d.SessionID,
			"boundary":    d.Boundary,
			"project":     scrubber.Text(d.Project),
			"cwd":         scrubber.Text(d.CWD),
			"branch":      scrubber.Text(d.Branch),
			"started_at":  d.StartedAt,
			"ended_at":    d.EndedAt,
			"batch_id":    d.BatchID,
			"digest_path": d.DigestPath,
			"byte_range":  d.ByteRange,
			"snippet":     snippet,
			"score":       math.Round(rd.score*1e6) / 1e6,
		})
		totalChars += snipLen
	}

	out["boundary"] = match.Boundary
	out["project"] = nilIfEmpty(cleanedProject)
	out["source"] = nilIfEmpty(cleanedSource)
	out["results"] = hitsOut
	out["count"] = len(hitsOut)
	out["total_chars"] = totalChars
	out["max_chars"] = maxChars
	out["truncated"] = truncated
	return out
}

// ── 11. memory_propose (memory profile ONLY) ─────────────────────────────────

// MemoryProposeInput captures all arguments for memory_propose.
type MemoryProposeInput struct {
	Content        string
	Kind           string
	CWD            string
	Scope          string
	CanonicalKey   string
	EvidenceRef    string
	ValidFrom      string
	ValidUntil     string
	IdempotencyKey string
	SourceAgent    string
	SessionID      string
}

func (p *Plane) MemoryPropose(ctx context.Context, in MemoryProposeInput) map[string]any {
	cleanedKind, err := validateMemoryKind(strings.TrimSpace(in.Kind))
	if err != nil {
		return map[string]any{"error": memoryErrToMap(err)}
	}
	cleanedContent := strings.TrimSpace(in.Content)
	if cleanedContent == "" {
		return map[string]any{"error": memoryErrToMap(errors.New("记忆内容不能为空"))}
	}
	if n := utf8.RuneCountInString(cleanedContent); n > memory.MaxContentChars {
		return map[string]any{
			"error": memoryErrToMap(fmt.Errorf("记忆内容超过上限（%d > %d 字符）", n, memory.MaxContentChars)),
		}
	}

	if reasons := core.CheckSensitiveContent(cleanedContent, p.ScrubberInstance()); len(reasons) > 0 {
		return map[string]any{
			"error": memoryErrToMap(fmt.Errorf(
				"%w: 内容命中敏感信息拦截规则（%s），已拒绝写入",
				memory.ErrSensitiveContent, strings.Join(reasons, ", "),
			)),
		}
	}

	cleanedKey, err := validateCanonicalKey(in.CanonicalKey)
	if err != nil {
		return map[string]any{"error": memoryErrToMap(err)}
	}
	cleanedFrom, err := validateISOTemporal(in.ValidFrom, "valid_from")
	if err != nil {
		return map[string]any{"error": memoryErrToMap(err)}
	}
	cleanedUntil, err := validateISOTemporal(in.ValidUntil, "valid_until")
	if err != nil {
		return map[string]any{"error": memoryErrToMap(err)}
	}
	if err := validateTemporalRange(cleanedFrom, cleanedUntil); err != nil {
		return map[string]any{"error": memoryErrToMap(err)}
	}

	match, _, err := p.resolveBoundaryForCWD(in.CWD)
	if err != nil {
		return map[string]any{"error": memoryErrToMap(err)}
	}
	if !match.AllowWrite {
		return map[string]any{
			"error": memoryErrToMap(fmt.Errorf(
				"%w: 边界 %q 禁止写入记忆",
				memory.ErrBoundaryViolation, match.Boundary,
			)),
		}
	}

	requestedScope := strings.TrimSpace(in.Scope)
	if requestedScope == "" {
		requestedScope = memory.DefaultScope(match)
	}
	canonicalScope, _, err := memory.ValidateScope(requestedScope, match)
	if err != nil {
		return map[string]any{"error": memoryErrToMap(err)}
	}

	now := p.Now()
	contentSHA := memory.ComputeContentSHA(cleanedContent)
	tokens := core.ComputeMemoryTokens(cleanedContent)
	reviewDays := memory.DefaultReviewDays[cleanedKind]
	if reviewDays <= 0 {
		reviewDays = 30
	}
	reviewAfter := now + int64(reviewDays)*86400

	var idemKey *string
	if s := strings.TrimSpace(in.IdempotencyKey); s != "" {
		idemKey = &s
	}
	var evidenceRef *string
	if s := strings.TrimSpace(in.EvidenceRef); s != "" {
		evidenceRef = &s
	}

	reqHash := computeRequestHash("propose", match.Boundary, canonicalScope, cleanedKind, contentSHA, cleanedKey)
	var origins []memory.OriginRecord
	if strings.TrimSpace(in.SourceAgent) != "" || strings.TrimSpace(in.SessionID) != "" {
		src := strings.TrimSpace(in.SourceAgent)
		if src == "" {
			src = "mcp"
		}
		origins = append(origins, memory.OriginRecord{
			Source:    src,
			SessionID: strings.TrimSpace(in.SessionID),
			Locator:   "",
			Role:      "user",
			Verified:  false,
			CreatedAt: now,
		})
	}

	actorAgent := strings.TrimSpace(in.SourceAgent)
	if actorAgent == "" {
		actorAgent = ServerNameMemory
	}
	actor := "mcp:" + actorAgent

	mStore, err := memory.Open(ctx, p.MemoryDB)
	if err != nil {
		return map[string]any{"error": errMap("store_error", fmt.Sprintf("打开记忆库失败：%v", err), "")}
	}
	defer mStore.Close()

	var (
		saved      memory.MemoryRecord
		blockedErr error
	)

	txErr := core.WithImmediateTx(ctx, mStore.DB(), func(ctx context.Context, conn *sql.Conn) error {
		// 1. Idempotency replay & payload-conflict check.
		if idemKey != nil {
			existing, ok, err := queryMemoryBySQL(ctx, conn, "WHERE idempotency_key = ?", *idemKey)
			if err != nil {
				return err
			}
			if ok {
				if existing.RequestHash != nil && *existing.RequestHash == reqHash && existing.Boundary == match.Boundary {
					saved = existing
					return nil
				}
				return fmt.Errorf("%w: 幂等键 %q 已被不同内容或边界使用", memory.ErrIdempotencyConflict, *idemKey)
			}
		}

		// 2. Active tombstone anti-resurrection check inside BEGIN IMMEDIATE.
		tomb, matchType, err := findBlockingTombstoneConn(ctx, conn, match.Boundary, contentSHA, cleanedKey, origins)
		if err != nil {
			return err
		}
		if tomb != nil {
			detailRaw, _ := MarshalCompactJSON(map[string]any{
				"tombstone_id": tomb.ID,
				"match_type":   matchType,
				"op":           "propose",
				"scope":        canonicalScope,
			})
			if _, err := conn.ExecContext(ctx, `
				INSERT INTO memory_event (ts, actor, action, memory_id, lineage_id, boundary, detail)
				VALUES (?, ?, 'resurrection_blocked', NULL, ?, ?, ?)
			`, now, actor, tomb.LineageID, match.Boundary, string(detailRaw)); err != nil {
				return err
			}
			// Commit the audit event and report TombstoneBlocked after transaction completes.
			blockedErr = fmt.Errorf("%w: 记忆命中墓碑 #%d（%s），已阻止复活", memory.ErrTombstoneBlocked, tomb.ID, matchType)
			return nil
		}

		// 3. Deduplication against existing active/candidate items in (boundary, scope).
		dup, hasDup, err := queryMemoryBySQL(ctx, conn, `
			WHERE boundary = ? AND scope = ? AND content_sha = ?
			  AND status IN ('active', 'candidate')
			ORDER BY created_at ASC, id ASC
			LIMIT 1
		`, match.Boundary, canonicalScope, contentSHA)
		if err != nil {
			return err
		}
		if hasDup {
			saved = dup
			return nil
		}

		// 4. Always insert as candidate / L1 / user_claimed (NEVER auto-active or L0).
		memID := newRandomID("mem")
		lineageID := newRandomID("lin")
		var storedReqHash *string
		if idemKey != nil {
			storedReqHash = &reqHash
		}

		_, err = conn.ExecContext(ctx, `
			INSERT INTO memory_item (
				id, lineage_id, version, kind, content, canonical_key,
				boundary, scope, source_kind, status, tier, pinned,
				evidence_ref, valid_from, valid_until, review_after,
				created_at, confirmed_at, superseded_at, superseded_by,
				restorable_until, idempotency_key, request_hash,
				content_sha, tokens, embedding, embedding_dim, embedding_model
			) VALUES (
				?, ?, 1, ?, ?, ?,
				?, ?, 'user_claimed', 'candidate', 'L1', 0,
				?, ?, ?, ?,
				?, NULL, NULL, NULL,
				NULL, ?, ?,
				?, ?, NULL, NULL, NULL
			)
		`,
			memID, lineageID, cleanedKind, cleanedContent, cleanedKey,
			match.Boundary, canonicalScope,
			evidenceRef, cleanedFrom, cleanedUntil, reviewAfter,
			now, idemKey, storedReqHash,
			contentSHA, tokens,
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
			if _, err := conn.ExecContext(ctx, `
				INSERT INTO memory_origin (
					memory_id, source, session_id, locator, role, quote_sha, verified, created_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			`, memID, o.Source, o.SessionID, o.Locator, role, o.QuoteSHA, ver, now); err != nil {
				return err
			}
		}

		detailRaw, _ := MarshalCompactJSON(map[string]any{
			"kind":        cleanedKind,
			"scope":       canonicalScope,
			"status":      "candidate",
			"tier":        "L1",
			"source_kind": "user_claimed",
		})
		if _, err := conn.ExecContext(ctx, `
			INSERT INTO memory_event (ts, actor, action, memory_id, lineage_id, boundary, detail)
			VALUES (?, ?, 'propose', ?, ?, ?, ?)
		`, now, actor, memID, lineageID, match.Boundary, string(detailRaw)); err != nil {
			return err
		}

		inserted, _, err := queryMemoryBySQL(ctx, conn, "WHERE id = ?", memID)
		if err != nil {
			return err
		}
		saved = inserted
		return nil
	})
	if txErr != nil {
		return map[string]any{"error": memoryErrToMap(txErr)}
	}
	if blockedErr != nil {
		return map[string]any{"error": memoryErrToMap(blockedErr)}
	}

	return map[string]any{
		"memory": memoryItemMap(saved, nil, nil, nil),
		"hint": fmt.Sprintf(
			"已提交为待确认候选（status=candidate, tier=L1）；生效请运行：kg memory confirm %s",
			saved.ID,
		),
	}
}

// ── 12. memory_forget (memory profile ONLY) ──────────────────────────────────

func (p *Plane) MemoryForget(ctx context.Context, id, reason, cwd string) map[string]any {
	match, _, err := p.resolveBoundaryForCWD(cwd)
	if err != nil {
		return map[string]any{"id": id, "error": memoryErrToMap(err)}
	}
	if !match.AllowWrite {
		return map[string]any{
			"id": id,
			"error": memoryErrToMap(fmt.Errorf(
				"%w: 信任边界 %q 不允许写入或遗忘",
				memory.ErrBoundaryViolation, match.Boundary,
			)),
		}
	}

	cleanedID := strings.TrimSpace(id)
	now := p.Now()
	restorableUntil := now + int64(memory.DefaultReversibleTTLDays)*86400

	mStore, err := memory.Open(ctx, p.MemoryDB)
	if err != nil {
		return map[string]any{"id": id, "error": errMap("store_error", fmt.Sprintf("打开记忆库失败：%v", err), "")}
	}
	defer mStore.Close()

	var updated memory.MemoryRecord
	txErr := core.WithImmediateTx(ctx, mStore.DB(), func(ctx context.Context, conn *sql.Conn) error {
		rec, exists, err := queryMemoryBySQL(ctx, conn, "WHERE id = ?", cleanedID)
		if err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("%w: 未找到记忆：%s", memory.ErrNotFound, cleanedID)
		}
		if rec.Boundary != match.Boundary {
			return fmt.Errorf(
				"%w: 跨边界遗忘被拒绝：记忆属于 %q，当前边界为 %q",
				memory.ErrBoundaryViolation, rec.Boundary, match.Boundary,
			)
		}
		if rec.Status == "tombstoned" {
			return fmt.Errorf("%w: 永久删除（tombstoned）的记忆不能降级为可恢复状态", memory.ErrVersionConflict)
		}

		exclOrigins, err := collectLineageOriginsConn(ctx, conn, rec.LineageID)
		if err != nil {
			return err
		}
		exclJSON, err := MarshalCompactJSON(exclOrigins)
		if err != nil {
			return err
		}

		if _, err := conn.ExecContext(
			ctx,
			"UPDATE memory_item SET status = 'suppressed', restorable_until = ? WHERE id = ?",
			restorableUntil, cleanedID,
		); err != nil {
			return err
		}

		var embBlob, embDim any
		if len(rec.Embedding) > 0 {
			if b, encErr := core.EncodeVector(rec.Embedding); encErr == nil {
				embBlob = b
				embDim = len(rec.Embedding)
			}
		}

		if _, err := conn.ExecContext(ctx, `
			INSERT INTO memory_tombstone (
				lineage_id, memory_id, boundary, canonical_key, content_sha,
				embedding, embedding_dim, excluded_origins, reason,
				hard, restorable_until, active, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, 1, ?)
		`,
			rec.LineageID, cleanedID, rec.Boundary, rec.CanonicalKey, rec.ContentSHA,
			embBlob, embDim, string(exclJSON), reason,
			restorableUntil, now,
		); err != nil {
			return err
		}

		detailRaw, _ := MarshalCompactJSON(map[string]any{
			"reason":           reason,
			"hard":             false,
			"restorable_until": restorableUntil,
		})
		if _, err := conn.ExecContext(ctx, `
			INSERT INTO memory_event (ts, actor, action, memory_id, lineage_id, boundary, detail)
			VALUES (?, 'mcp:kg-memory', 'forget_soft', ?, ?, ?, ?)
		`, now, cleanedID, rec.LineageID, rec.Boundary, string(detailRaw)); err != nil {
			return err
		}

		after, _, err := queryMemoryBySQL(ctx, conn, "WHERE id = ?", cleanedID)
		if err != nil {
			return err
		}
		updated = after
		return nil
	})
	if txErr != nil {
		return map[string]any{"id": id, "error": memoryErrToMap(txErr)}
	}

	return map[string]any{
		"memory": memoryItemMap(updated, nil, nil, nil),
		"hint":   fmt.Sprintf("已立即停止召回（30 天内可逆）；如需恢复请运行：kg memory restore %s", updated.ID),
	}
}

// ── Shared SQLite helpers inside BEGIN IMMEDIATE ─────────────────────────────

const memoryColsSQL = `
	id, lineage_id, version, kind, content, canonical_key, boundary, scope,
	source_kind, status, tier, pinned, evidence_ref, valid_from, valid_until,
	review_after, created_at, confirmed_at, superseded_at, superseded_by,
	restorable_until, idempotency_key, request_hash, content_sha, tokens,
	embedding, embedding_dim, embedding_model`

func queryMemoryBySQL(ctx context.Context, conn *sql.Conn, whereClause string, args ...any) (memory.MemoryRecord, bool, error) {
	row := conn.QueryRowContext(ctx, "SELECT "+memoryColsSQL+" FROM memory_item "+whereClause, args...)
	var (
		rec             memory.MemoryRecord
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
	err := row.Scan(
		&rec.ID, &rec.LineageID, &rec.Version, &rec.Kind, &rec.Content,
		&canonicalKey, &rec.Boundary, &rec.Scope, &rec.SourceKind, &rec.Status,
		&rec.Tier, &pinned, &evidenceRef, &validFrom, &validUntil,
		&reviewAfter, &rec.CreatedAt, &confirmedAt, &supersededAt, &supersededBy,
		&restorableUntil, &idempotencyKey, &requestHash, &rec.ContentSHA, &rec.Tokens,
		&embBlob, &embDim, &embModel,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return memory.MemoryRecord{}, false, nil
	}
	if err != nil {
		return memory.MemoryRecord{}, false, err
	}
	rec.Pinned = pinned != 0
	if canonicalKey.Valid {
		v := canonicalKey.String
		rec.CanonicalKey = &v
	}
	if evidenceRef.Valid {
		v := evidenceRef.String
		rec.EvidenceRef = &v
	}
	if validFrom.Valid {
		v := validFrom.String
		rec.ValidFrom = &v
	}
	if validUntil.Valid {
		v := validUntil.String
		rec.ValidUntil = &v
	}
	if reviewAfter.Valid {
		v := reviewAfter.Int64
		rec.ReviewAfter = &v
	}
	if confirmedAt.Valid {
		v := confirmedAt.Int64
		rec.ConfirmedAt = &v
	}
	if supersededAt.Valid {
		v := supersededAt.Int64
		rec.SupersededAt = &v
	}
	if supersededBy.Valid {
		v := supersededBy.String
		rec.SupersededBy = &v
	}
	if restorableUntil.Valid {
		v := restorableUntil.Int64
		rec.RestorableUntil = &v
	}
	if idempotencyKey.Valid {
		v := idempotencyKey.String
		rec.IdempotencyKey = &v
	}
	if requestHash.Valid {
		v := requestHash.String
		rec.RequestHash = &v
	}
	if embModel.Valid {
		v := embModel.String
		rec.EmbeddingModel = &v
	}
	if embDim.Valid {
		d := int(embDim.Int64)
		rec.EmbeddingDim = &d
	}
	if len(embBlob) > 0 {
		exp := 0
		if rec.EmbeddingDim != nil {
			exp = *rec.EmbeddingDim
		}
		if vec, decErr := core.DecodeVectorDim(embBlob, exp); decErr == nil {
			rec.Embedding = vec
		}
	}
	return rec, true, nil
}

func collectLineageOriginsConn(ctx context.Context, conn *sql.Conn, lineageID string) ([]map[string]string, error) {
	rows, err := conn.QueryContext(ctx, `
		SELECT DISTINCT mo.source, mo.session_id, mo.locator
		FROM memory_origin mo
		JOIN memory_item mi ON mo.memory_id = mi.id
		WHERE mi.lineage_id = ?
		ORDER BY mo.source, mo.session_id, mo.locator
	`, lineageID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]map[string]string, 0)
	for rows.Next() {
		var src, sid, loc string
		if err := rows.Scan(&src, &sid, &loc); err != nil {
			return nil, err
		}
		out = append(out, map[string]string{
			"source":     src,
			"session_id": sid,
			"locator":    loc,
		})
	}
	return out, rows.Err()
}

func originIsSpecific(src, sid, loc string) bool {
	return src != "" && (sid != "" || loc != "")
}

func findBlockingTombstoneConn(
	ctx context.Context,
	conn *sql.Conn,
	boundary, contentSHA string,
	canonicalKey *string,
	origins []memory.OriginRecord,
) (*memory.TombstoneRecord, string, error) {
	rows, err := conn.QueryContext(ctx, `
		SELECT id, lineage_id, memory_id, boundary, canonical_key, content_sha,
		       excluded_origins, reason, hard, restorable_until, active, created_at
		FROM memory_tombstone
		WHERE boundary = ? AND active = 1
		ORDER BY id DESC
	`, boundary)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()

	type origTriple struct{ src, sid, loc string }
	incoming := make(map[origTriple]struct{})
	for _, o := range origins {
		if originIsSpecific(o.Source, o.SessionID, o.Locator) {
			incoming[origTriple{o.Source, o.SessionID, o.Locator}] = struct{}{}
		}
	}

	for rows.Next() {
		var (
			t          memory.TombstoneRecord
			ck         sql.NullString
			exclRaw    string
			hard       int
			restorable sql.NullInt64
			active     int
		)
		if err := rows.Scan(
			&t.ID, &t.LineageID, &t.MemoryID, &t.Boundary, &ck, &t.ContentSHA,
			&exclRaw, &t.Reason, &hard, &restorable, &active, &t.CreatedAt,
		); err != nil {
			return nil, "", err
		}
		if ck.Valid {
			v := ck.String
			t.CanonicalKey = &v
		}
		t.Hard = hard != 0
		t.Active = active != 0
		if restorable.Valid {
			v := restorable.Int64
			t.RestorableUntil = &v
		}
		_ = json.Unmarshal([]byte(exclRaw), &t.ExcludedOrigins)

		// 1. Origin match
		if len(incoming) > 0 {
			for _, ex := range t.ExcludedOrigins {
				k := origTriple{ex["source"], ex["session_id"], ex["locator"]}
				if originIsSpecific(k.src, k.sid, k.loc) {
					if _, ok := incoming[k]; ok {
						return &t, "origin", nil
					}
				}
			}
		}
		// 2. Canonical key match
		if canonicalKey != nil && *canonicalKey != "" && t.CanonicalKey != nil && *t.CanonicalKey == *canonicalKey {
			return &t, "canonical_key", nil
		}
		// 3. Content SHA match
		if contentSHA != "" && t.ContentSHA == contentSHA {
			return &t, "content_sha", nil
		}
	}
	return nil, "", rows.Err()
}
