package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	memops "github.com/Zzhihon/knowledge-graph/go/internal/memory"
	"github.com/Zzhihon/knowledge-graph/go/internal/store/memory"
)

var (
	validMemoryKindsSet = map[string]struct{}{"preference": {}, "rule": {}, "fact": {}}
	validMemoryStatsSet = map[string]struct{}{
		"candidate": {}, "active": {}, "disputed": {},
		"suppressed": {}, "superseded": {}, "tombstoned": {},
	}
	validMemoryTiersSet = map[string]struct{}{"L0": {}, "L1": {}}
	canonicalKeyRE      = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,127}$`)
)

func (s *Server) registerMemoryRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/memory/items", s.handleMemoryListItems)
	mux.HandleFunc("GET /api/memory/stats", s.handleMemoryStats)
	mux.HandleFunc("GET /api/memory/scopes", s.handleMemoryScopes)
	mux.HandleFunc("GET /api/memory/audit", s.handleMemoryAudit)
	mux.HandleFunc("GET /api/memory/l0-preview", s.handleMemoryL0Preview)
	mux.HandleFunc("GET /api/memory/dream/latest", s.handleMemoryDreamLatest)
	mux.HandleFunc("GET /api/memory/skill-proposals", s.handleMemorySkillProposals)

	mux.HandleFunc("POST /api/memory/items", s.handleMemoryAdd)
	mux.HandleFunc("POST /api/memory/items/{id}/confirm", s.handleMemoryConfirm)
	mux.HandleFunc("POST /api/memory/items/{id}/approve", s.handleMemoryConfirm)
	mux.HandleFunc("POST /api/memory/items/{id}/reject", s.handleMemoryReject)
	mux.HandleFunc("POST /api/memory/items/{id}/correct", s.handleMemoryCorrect)
	mux.HandleFunc("POST /api/memory/items/{id}/edit", s.handleMemoryCorrect)
	mux.HandleFunc("POST /api/memory/items/{id}/forget", s.handleMemoryForget)
	mux.HandleFunc("POST /api/memory/items/{id}/suppress", s.handleMemoryForget)
	mux.HandleFunc("POST /api/memory/items/{id}/restore", s.handleMemoryRestore)
	mux.HandleFunc("POST /api/memory/dream/run", s.handleMemoryDreamRun)
}

func tsToISO(ts *int64) any {
	if ts == nil {
		return nil
	}
	return time.Unix(*ts, 0).UTC().Format(time.RFC3339)
}

func serializeMemoryRecord(rec memory.MemoryRecord, now int64) map[string]any {
	origins := rec.Origins
	if origins == nil {
		origins = []memory.OriginRecord{}
	}
	stale := rec.ReviewAfter != nil && now > *rec.ReviewAfter
	created := rec.CreatedAt
	return map[string]any{
		"id":                   rec.ID,
		"lineage_id":           rec.LineageID,
		"version":              rec.Version,
		"kind":                 rec.Kind,
		"content":              rec.Content,
		"canonical_key":        rec.CanonicalKey,
		"boundary":             rec.Boundary,
		"scope":                rec.Scope,
		"source_kind":          rec.SourceKind,
		"status":               rec.Status,
		"tier":                 rec.Tier,
		"pinned":               rec.Pinned,
		"evidence_ref":         rec.EvidenceRef,
		"valid_from":           rec.ValidFrom,
		"valid_until":          rec.ValidUntil,
		"review_after":         rec.ReviewAfter,
		"created_at":           rec.CreatedAt,
		"confirmed_at":         rec.ConfirmedAt,
		"superseded_at":        rec.SupersededAt,
		"superseded_by":        rec.SupersededBy,
		"restorable_until":     rec.RestorableUntil,
		"idempotency_key":      rec.IdempotencyKey,
		"request_hash":         rec.RequestHash,
		"content_sha":          rec.ContentSHA,
		"embedding_dim":        rec.EmbeddingDim,
		"embedding_model":      rec.EmbeddingModel,
		"origins":              origins,
		"stale":                stale,
		"origins_count":        len(origins),
		"created_at_iso":       tsToISO(&created),
		"confirmed_at_iso":     tsToISO(rec.ConfirmedAt),
		"superseded_at_iso":    tsToISO(rec.SupersededAt),
		"review_after_iso":     tsToISO(rec.ReviewAfter),
		"restorable_until_iso": tsToISO(rec.RestorableUntil),
	}
}

func (s *Server) loadBoundariesMeta() ([]map[string]any, bool, string) {
	cfg, err := core.LoadBoundariesConfig(s.paths.VaultRoot)
	if err != nil {
		return []map[string]any{}, false, err.Error()
	}
	names := make([]string, 0, len(cfg.Boundaries))
	for name := range cfg.Boundaries {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]map[string]any, 0, len(names))
	for _, name := range names {
		p := cfg.Boundaries[name]
		out = append(out, map[string]any{
			"name":        p.Name,
			"exportable":  p.Exportable,
			"allow_write": p.AllowWrite,
			"allow_l0":    p.AllowL0,
		})
	}
	return out, len(out) > 0, ""
}

func (s *Server) computeMemoryCounts(ctx context.Context, boundary, scope string, now int64) map[string]int {
	counts := map[string]int{
		"candidate": 0, "disputed": 0, "active": 0, "l0": 0,
		"suppressed": 0, "tombstoned": 0, "stale": 0,
	}
	st, err := s.getMemoryRO(ctx)
	if err != nil {
		return counts
	}
	var where []string
	var args []any
	if boundary != "" {
		where = append(where, "boundary = ?")
		args = append(args, boundary)
	}
	if scope != "" {
		where = append(where, "scope = ?")
		args = append(args, scope)
	}
	q := "SELECT status, tier, review_after FROM memory_item"
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	rows, err := st.DB().QueryContext(ctx, q, args...)
	if err != nil {
		return counts
	}
	defer rows.Close()
	for rows.Next() {
		var status, tier string
		var reviewAfter sql.NullInt64
		if rows.Scan(&status, &tier, &reviewAfter) != nil {
			continue
		}
		if _, ok := counts[status]; ok {
			counts[status]++
		}
		if status == "active" {
			if tier == "L0" {
				counts["l0"]++
			}
			if reviewAfter.Valid && now > reviewAfter.Int64 {
				counts["stale"]++
			}
		}
	}
	return counts
}

func (s *Server) computeMemoryScopes(ctx context.Context, boundary string, statuses []string) []map[string]any {
	st, err := s.getMemoryRO(ctx)
	if err != nil {
		return []map[string]any{}
	}
	var where []string
	var args []any
	if boundary != "" {
		where = append(where, "boundary = ?")
		args = append(args, boundary)
	}
	if len(statuses) > 0 {
		ph := strings.Repeat("?,", len(statuses))
		ph = ph[:len(ph)-1]
		where = append(where, "status IN ("+ph+")")
		for _, stVal := range statuses {
			args = append(args, stVal)
		}
	} else {
		where = append(where, "status != 'superseded'")
	}
	q := "SELECT scope, COUNT(*) FROM memory_item"
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " GROUP BY scope"

	rows, err := st.DB().QueryContext(ctx, q, args...)
	if err != nil {
		return []map[string]any{}
	}
	defer rows.Close()

	facets := make([]map[string]any, 0)
	for rows.Next() {
		var scopeVal string
		var cnt int
		if rows.Scan(&scopeVal, &cnt) != nil {
			continue
		}
		var label string
		var proj any
		if strings.HasPrefix(scopeVal, "project:") {
			p := strings.TrimPrefix(scopeVal, "project:")
			label = p
			proj = p
		} else if strings.HasPrefix(scopeVal, "boundary:") {
			bName := strings.TrimPrefix(scopeVal, "boundary:")
			if boundary != "" {
				label = "全局"
			} else {
				label = bName + " 全局"
			}
		} else {
			label = scopeVal
		}
		facets = append(facets, map[string]any{
			"scope": scopeVal, "label": label, "project": proj, "count": cnt,
		})
	}
	sort.Slice(facets, func(i, j int) bool {
		pi := facets[i]["project"] != nil
		pj := facets[j]["project"] != nil
		if pi != pj {
			return !pi
		}
		ci, cj := anyInt(facets[i]["count"]), anyInt(facets[j]["count"])
		if ci != cj {
			return ci > cj
		}
		return strings.ToLower(anyStr(facets[i]["label"])) < strings.ToLower(anyStr(facets[j]["label"]))
	})
	return facets
}

func scanMemoryRowDB(sc interface{ Scan(...any) error }) (memory.MemoryRecord, error) {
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
		embDim          sql.NullInt64
		embModel        sql.NullString
	)
	if err := sc.Scan(
		&rec.ID, &rec.LineageID, &rec.Version, &rec.Kind, &rec.Content,
		&canonicalKey, &rec.Boundary, &rec.Scope, &rec.SourceKind, &rec.Status,
		&rec.Tier, &pinned, &evidenceRef, &validFrom, &validUntil,
		&reviewAfter, &rec.CreatedAt, &confirmedAt, &supersededAt, &supersededBy,
		&restorableUntil, &idempotencyKey, &requestHash, &rec.ContentSHA,
		&embDim, &embModel,
	); err != nil {
		return memory.MemoryRecord{}, err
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
	if embDim.Valid {
		d := int(embDim.Int64)
		rec.EmbeddingDim = &d
	}
	if embModel.Valid {
		v := embModel.String
		rec.EmbeddingModel = &v
	}
	return rec, nil
}

const memSelectColsNoBlob = `
	id, lineage_id, version, kind, content, canonical_key, boundary, scope,
	source_kind, status, tier, pinned, evidence_ref, valid_from, valid_until,
	review_after, created_at, confirmed_at, superseded_at, superseded_by,
	restorable_until, idempotency_key, request_hash, content_sha,
	embedding_dim, embedding_model`

func (s *Server) listMemoryRecordsRO(
	ctx context.Context,
	boundary, scope, tier, kind string,
	statuses []string,
	limit int,
) ([]memory.MemoryRecord, error) {
	st, err := s.getMemoryRO(ctx)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var where []string
	var args []any
	if boundary != "" {
		where = append(where, "boundary = ?")
		args = append(args, boundary)
	}
	if scope != "" {
		where = append(where, "scope = ?")
		args = append(args, scope)
	}
	if tier != "" {
		where = append(where, "tier = ?")
		args = append(args, tier)
	}
	if kind != "" {
		where = append(where, "kind = ?")
		args = append(args, kind)
	}
	if len(statuses) > 0 {
		ph := strings.Repeat("?,", len(statuses))
		ph = ph[:len(ph)-1]
		where = append(where, "status IN ("+ph+")")
		for _, sv := range statuses {
			args = append(args, sv)
		}
	} else {
		where = append(where, "status != 'superseded'")
	}
	args = append(args, limit)
	q := "SELECT " + memSelectColsNoBlob + " FROM memory_item"
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY pinned DESC, created_at DESC, id ASC LIMIT ?"

	rows, err := st.DB().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []memory.MemoryRecord
	var ids []string
	for rows.Next() {
		rec, sErr := scanMemoryRowDB(rows)
		if sErr != nil {
			return nil, sErr
		}
		out = append(out, rec)
		ids = append(ids, rec.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	originsMap, _ := st.FetchOriginsMap(ctx, ids)
	for i := range out {
		out[i].Origins = originsMap[out[i].ID]
	}
	return out, nil
}

func (s *Server) handleMemoryListItems(w http.ResponseWriter, r *http.Request) {
	boundary := strings.TrimSpace(r.URL.Query().Get("boundary"))
	scope := strings.TrimSpace(r.URL.Query().Get("scope"))
	tier := strings.TrimSpace(r.URL.Query().Get("tier"))
	kind := strings.TrimSpace(r.URL.Query().Get("kind"))
	qStr := strings.TrimSpace(r.URL.Query().Get("q"))
	staleOnly := parseBoolQuery(r, "stale_only")
	limit := parseIntQuery(r, "limit", 200, 1, 1000)

	var statuses []string
	if rawStatus := strings.TrimSpace(r.URL.Query().Get("status")); rawStatus != "" {
		for _, p := range strings.Split(rawStatus, ",") {
			if t := strings.TrimSpace(p); t != "" {
				if _, ok := validMemoryStatsSet[t]; !ok {
					writeDetailError(w, http.StatusBadRequest, "无效的状态过滤："+t)
					return
				}
				statuses = append(statuses, t)
			}
		}
	}
	if tier != "" {
		if _, ok := validMemoryTiersSet[tier]; !ok {
			writeDetailError(w, http.StatusBadRequest, "无效的层级过滤："+tier)
			return
		}
	}
	if kind != "" {
		if _, ok := validMemoryKindsSet[kind]; !ok {
			writeDetailError(w, http.StatusBadRequest, "无效的类型过滤："+kind)
			return
		}
	}

	now := s.nowFn().Unix()
	boundaries, configured, cfgErr := s.loadBoundariesMeta()
	counts := s.computeMemoryCounts(r.Context(), boundary, scope, now)
	scopes := s.computeMemoryScopes(r.Context(), boundary, statuses)

	fetchLimit := limit
	if (qStr != "" || staleOnly) && fetchLimit < 2000 {
		fetchLimit = 2000
	}
	recs, err := s.listMemoryRecordsRO(r.Context(), boundary, scope, tier, kind, statuses, fetchLimit)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}

	qLower := strings.ToLower(qStr)
	items := make([]map[string]any, 0, len(recs))
	for _, rec := range recs {
		if qLower != "" && !memoryMatchesQuery(rec, qLower) {
			continue
		}
		if staleOnly && (rec.ReviewAfter == nil || now <= *rec.ReviewAfter) {
			continue
		}
		items = append(items, serializeMemoryRecord(rec, now))
		if len(items) >= limit {
			break
		}
	}

	payload := map[string]any{
		"items":      items,
		"counts":     counts,
		"boundaries": boundaries,
		"scopes":     scopes,
		"configured": configured,
		"db_exists":  fileExists(s.paths.MemoryDB),
		"now":        now,
	}
	if cfgErr != "" {
		payload["config_error"] = cfgErr
	}
	writeJSON(w, http.StatusOK, payload)
}

func memoryMatchesQuery(rec memory.MemoryRecord, qLower string) bool {
	if strings.Contains(strings.ToLower(rec.Content), qLower) ||
		strings.Contains(strings.ToLower(rec.Scope), qLower) ||
		strings.Contains(strings.ToLower(rec.Boundary), qLower) ||
		strings.Contains(strings.ToLower(rec.ID), qLower) {
		return true
	}
	if rec.CanonicalKey != nil && strings.Contains(strings.ToLower(*rec.CanonicalKey), qLower) {
		return true
	}
	if rec.EvidenceRef != nil && strings.Contains(strings.ToLower(*rec.EvidenceRef), qLower) {
		return true
	}
	return false
}

func (s *Server) handleMemoryStats(w http.ResponseWriter, r *http.Request) {
	boundary := strings.TrimSpace(r.URL.Query().Get("boundary"))
	scope := strings.TrimSpace(r.URL.Query().Get("scope"))
	now := s.nowFn().Unix()
	boundaries, configured, cfgErr := s.loadBoundariesMeta()
	payload := map[string]any{
		"counts":     s.computeMemoryCounts(r.Context(), boundary, scope, now),
		"boundaries": boundaries,
		"configured": configured,
		"db_exists":  fileExists(s.paths.MemoryDB),
		"now":        now,
	}
	if cfgErr != "" {
		payload["config_error"] = cfgErr
	}
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) handleMemoryScopes(w http.ResponseWriter, r *http.Request) {
	boundary := strings.TrimSpace(r.URL.Query().Get("boundary"))
	var statuses []string
	if raw := strings.TrimSpace(r.URL.Query().Get("status")); raw != "" {
		for _, p := range strings.Split(raw, ",") {
			if t := strings.TrimSpace(p); t != "" {
				statuses = append(statuses, t)
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"scopes": s.computeMemoryScopes(r.Context(), boundary, statuses),
	})
}

func (s *Server) handleMemoryAudit(w http.ResponseWriter, r *http.Request) {
	boundary := strings.TrimSpace(r.URL.Query().Get("boundary"))
	limit := parseIntQuery(r, "limit", 100, 1, 500)
	st, err := s.getMemoryRO(r.Context())
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"events": []any{}, "count": 0})
		return
	}
	var args []any
	q := "SELECT id, ts, actor, action, memory_id, lineage_id, boundary, detail FROM memory_event"
	if boundary != "" {
		q += " WHERE boundary = ?"
		args = append(args, boundary)
	}
	q += " ORDER BY ts DESC, id DESC LIMIT ?"
	args = append(args, limit)

	rows, err := st.DB().QueryContext(r.Context(), q, args...)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()

	events := make([]map[string]any, 0)
	for rows.Next() {
		var (
			id, ts                int64
			actor, action, detRaw string
			memID, linID, bnd     sql.NullString
		)
		if rows.Scan(&id, &ts, &actor, &action, &memID, &linID, &bnd, &detRaw) != nil {
			continue
		}
		det := map[string]any{}
		_ = json.Unmarshal([]byte(detRaw), &det)
		var memPtr, linPtr, bndPtr any
		if memID.Valid {
			memPtr = memID.String
		}
		if linID.Valid {
			linPtr = linID.String
		}
		if bnd.Valid {
			bndPtr = bnd.String
		}
		events = append(events, map[string]any{
			"id": id, "ts": ts, "ts_iso": tsToISO(&ts),
			"actor": actor, "action": action,
			"memory_id": memPtr, "lineage_id": linPtr, "boundary": bndPtr,
			"detail": det,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events, "count": len(events)})
}

func (s *Server) handleMemoryL0Preview(w http.ResponseWriter, r *http.Request) {
	boundary := strings.TrimSpace(r.URL.Query().Get("boundary"))
	project := strings.TrimSpace(r.URL.Query().Get("project"))
	cwd := strings.TrimSpace(r.URL.Query().Get("cwd"))
	maxGlobal := parseIntQuery(r, "max_global", 8, 1, 50)
	maxProject := parseIntQuery(r, "max_project", 8, 1, 50)
	maxChars := parseIntQuery(r, "max_chars", 2400, 100, 20000)

	cfg, err := core.LoadBoundariesConfig(s.paths.VaultRoot)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	if cwd != "" {
		match := memory.ResolveCWD(cwd, cfg)
		if match == nil {
			writeDetailError(w, http.StatusForbidden, "目录未命中任何已配置边界，已拒绝访问")
			return
		}
		if boundary != "" && boundary != match.Boundary {
			writeDetailError(w, http.StatusForbidden, "跨边界读取被拒绝")
			return
		}
		boundary = match.Boundary
		if project == "" {
			project = match.Project
		}
	} else if boundary == "" {
		if len(cfg.Boundaries) == 0 {
			emptyHash := sha256.Sum256(nil)
			var projPtr any
			if project != "" {
				projPtr = project
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"boundary": "", "project": projPtr,
				"snapshot_hash": hex.EncodeToString(emptyHash[:])[:8],
				"total_chars":   0, "rendered_text": "",
				"global_items": []any{}, "project_items": []any{},
			})
			return
		}
		if _, ok := cfg.Boundaries["personal"]; ok {
			boundary = "personal"
		} else {
			for k := range cfg.Boundaries {
				boundary = k
				break
			}
		}
	} else {
		if _, ok := cfg.Boundaries[boundary]; !ok {
			writeDetailError(w, http.StatusForbidden, "边界未在 boundaries.yaml 中配置")
			return
		}
	}

	now := s.nowFn().Unix()
	var projOut any
	if project != "" {
		projOut = project
	}

	st, err := s.getMemoryRO(r.Context())
	if err != nil {
		emptyHash := sha256.Sum256(nil)
		writeJSON(w, http.StatusOK, map[string]any{
			"boundary": boundary, "project": projOut,
			"snapshot_hash": hex.EncodeToString(emptyHash[:])[:8],
			"total_chars":   0, "rendered_text": "",
			"global_items": []any{}, "project_items": []any{},
		})
		return
	}

	snap, err := st.BuildL0Snapshot(r.Context(), boundary, project, maxGlobal, maxProject, maxChars, now)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}
	gItems := make([]map[string]any, 0, len(snap.GlobalItems))
	for _, m := range snap.GlobalItems {
		gItems = append(gItems, serializeMemoryRecord(m, now))
	}
	pItems := make([]map[string]any, 0, len(snap.ProjectItems))
	for _, m := range snap.ProjectItems {
		pItems = append(pItems, serializeMemoryRecord(m, now))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"boundary":      snap.Boundary,
		"project":       projOut,
		"snapshot_hash": snap.SnapshotHash,
		"total_chars":   snap.TotalChars,
		"rendered_text": snap.RenderedText,
		"global_items":  gItems,
		"project_items": pItems,
	})
}

func (s *Server) handleMemoryDreamLatest(w http.ResponseWriter, _ *http.Request) {
	p := filepath.Join(s.paths.MemoryDir, "dream-latest.json")
	raw, err := os.ReadFile(p)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"report": nil})
		return
	}
	var rep any
	if json.Unmarshal(raw, &rep) != nil {
		rep = nil
	}
	writeJSON(w, http.StatusOK, map[string]any{"report": rep})
}

func (s *Server) handleMemorySkillProposals(w http.ResponseWriter, _ *http.Request) {
	dir := filepath.Join(s.paths.MemoryDir, "skill-proposals")
	entries, err := os.ReadDir(dir)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"proposals": []any{}, "count": 0})
		return
	}
	proposals := make([]map[string]any, 0)
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".md") {
			continue
		}
		full := filepath.Join(dir, ent.Name())
		fi, err := os.Stat(full)
		if err != nil {
			continue
		}
		doc, err := core.ParseFile(full)
		if err != nil {
			continue
		}
		slug := strings.TrimSuffix(ent.Name(), ".md")
		upd := fi.ModTime().Unix()
		rel, _ := filepath.Rel(s.paths.VaultRoot, full)
		proposals = append(proposals, map[string]any{
			"slug":           slug,
			"name":           anyStr(doc.Meta.Raw["name"]),
			"title":          doc.Meta.Title,
			"description":    anyStr(doc.Meta.Raw["description"]),
			"status":         doc.Meta.Status,
			"generated_by":   anyStr(doc.Meta.Raw["generated_by"]),
			"trigger_tag":    anyStr(doc.Meta.Raw["trigger_tag"]),
			"source_entries": stringSlice(doc.Meta.Raw["source_entries"]),
			"path":           filepath.ToSlash(rel),
			"updated_at":     upd,
			"updated_at_iso": tsToISO(&upd),
			"preview":        clipRunes(strings.TrimSpace(doc.Body), 240),
			"content":        doc.Body,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"proposals": proposals, "count": len(proposals)})
}

// ── Mutating Memory Endpoints (RW Pool `MaxOpenConns=1`, `BEGIN IMMEDIATE`) ───

func (s *Server) handleMemoryAdd(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Content      string  `json:"content"`
		Kind         string  `json:"kind"`
		Boundary     string  `json:"boundary"`
		Scope        *string `json:"scope"`
		CanonicalKey *string `json:"canonical_key"`
		PromoteL0    bool    `json:"promote_l0"`
		Pinned       bool    `json:"pinned"`
		EvidenceRef  *string `json:"evidence_ref"`
		ValidFrom    *string `json:"valid_from"`
		ValidUntil   *string `json:"valid_until"`
	}
	if err := decodeJSONBody(r, &body, 256*1024); err != nil {
		writeDetailError(w, http.StatusBadRequest, "无效的 JSON 请求体")
		return
	}
	content := strings.TrimSpace(body.Content)
	if content == "" {
		writeDetailError(w, http.StatusBadRequest, "记忆内容不能为空")
		return
	}
	if n := utf8.RuneCountInString(content); n > memory.MaxContentChars {
		writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("记忆内容超过上限（%d > %d 字符）", n, memory.MaxContentChars))
		return
	}
	if _, ok := validMemoryKindsSet[body.Kind]; !ok {
		writeDetailError(w, http.StatusBadRequest, "无效的记忆类型："+body.Kind)
		return
	}
	if reasons := core.CheckSensitiveContent(content, core.ScrubberFor(s.paths.VaultRoot)); len(reasons) > 0 {
		writeDetailError(w, http.StatusUnprocessableEntity, fmt.Sprintf("内容命中敏感信息拦截规则（%s），已拒绝写入", strings.Join(reasons, ", ")))
		return
	}

	bnd := strings.TrimSpace(body.Boundary)
	cfg, err := core.LoadBoundariesConfig(s.paths.VaultRoot)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	policy, ok := cfg.Boundaries[bnd]
	if !ok {
		writeDetailError(w, http.StatusForbidden, fmt.Sprintf("边界 %q 未在 boundaries.yaml 中配置，已拒绝访问", bnd))
		return
	}
	if !policy.AllowWrite {
		writeDetailError(w, http.StatusForbidden, fmt.Sprintf("边界 %q 禁止写入记忆", bnd))
		return
	}
	if body.PromoteL0 && !policy.AllowL0 {
		writeDetailError(w, http.StatusForbidden, fmt.Sprintf("边界 %q 禁止提升到 L0", bnd))
		return
	}

	match := &core.BoundaryMatch{
		Boundary: policy.Name, Exportable: policy.Exportable,
		AllowWrite: policy.AllowWrite, AllowL0: policy.AllowL0,
	}
	rawScope := memory.DefaultScope(match)
	if body.Scope != nil && strings.TrimSpace(*body.Scope) != "" {
		rawScope = strings.TrimSpace(*body.Scope)
	}
	canonScope, _, err := memory.ValidateScope(rawScope, match)
	if err != nil {
		writeDetailError(w, http.StatusForbidden, err.Error())
		return
	}

	var canonKey *string
	if body.CanonicalKey != nil && strings.TrimSpace(*body.CanonicalKey) != "" {
		ck := strings.ToLower(strings.TrimSpace(*body.CanonicalKey))
		if !canonicalKeyRE.MatchString(ck) {
			writeDetailError(w, http.StatusBadRequest, "无效的 canonical_key："+ck)
			return
		}
		canonKey = &ck
	}

	st, err := s.getMemoryRW(r.Context())
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}
	sha := memory.ComputeContentSHA(content)
	if tomb, matchType, tErr := st.FindBlockingTombstone(r.Context(), bnd, sha, canonKey, nil, nil); tErr == nil && tomb != nil {
		writeDetailError(w, http.StatusConflict, fmt.Sprintf("记忆命中墓碑 #%d（%s），已阻止复活", tomb.ID, matchType))
		return
	}

	now := s.nowFn().Unix()
	reviewAfter := now + int64(memory.DefaultReviewDays[body.Kind])*86400
	tier := "L1"
	if body.PromoteL0 {
		tier = "L0"
	}
	memID := "mem-" + randomHex(6)
	linID := "lin-" + randomHex(6)
	rec := memory.MemoryRecord{
		ID:           memID,
		LineageID:    linID,
		Version:      1,
		Kind:         body.Kind,
		Content:      content,
		CanonicalKey: canonKey,
		Boundary:     bnd,
		Scope:        canonScope,
		SourceKind:   "user_explicit",
		Status:       "active",
		Tier:         tier,
		Pinned:       body.Pinned,
		EvidenceRef:  cleanStrPtr(body.EvidenceRef),
		ValidFrom:    cleanStrPtr(body.ValidFrom),
		ValidUntil:   cleanStrPtr(body.ValidUntil),
		ReviewAfter:  &reviewAfter,
		CreatedAt:    now,
		ConfirmedAt:  &now,
		ContentSHA:   sha,
		Tokens:       core.ComputeMemoryTokens(content),
	}
	if err := st.InsertMemory(r.Context(), rec, nil); err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}
	_, _ = st.AppendEvent(r.Context(), memory.AuditEvent{
		TS: now, Actor: "web", Action: "add",
		MemoryID: &memID, LineageID: &linID, Boundary: &bnd,
		Detail: map[string]any{"kind": body.Kind, "scope": canonScope, "status": "active", "tier": tier, "source_kind": "user_explicit"},
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "item": serializeMemoryRecord(rec, now)})
}

func (s *Server) handleMemoryConfirm(w http.ResponseWriter, r *http.Request) {
	memID := r.PathValue("id")
	if !fileExists(s.paths.MemoryDB) {
		writeDetailError(w, http.StatusNotFound, "未找到记忆："+memID)
		return
	}
	var body struct {
		PromoteL0    bool    `json:"promote_l0"`
		SupersedesID *string `json:"supersedes_id"`
		Pinned       *bool   `json:"pinned"`
	}
	if err := decodeJSONBody(r, &body, 64*1024); err != nil {
		writeDetailError(w, http.StatusBadRequest, "无效的 JSON 请求体")
		return
	}

	st, err := s.getMemoryRW(r.Context())
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}
	now := s.nowFn().Unix()
	cfg, _ := core.LoadBoundariesConfig(s.paths.VaultRoot)

	var updated memory.MemoryRecord
	var httpErrStatus int
	var httpErrMsg string

	txErr := core.WithImmediateTx(r.Context(), st.DB(), func(ctx context.Context, conn *sql.Conn) error {
		row := conn.QueryRowContext(ctx, "SELECT "+memSelectColsNoBlob+" FROM memory_item WHERE id = ?", memID)
		cur, sErr := scanMemoryRowDB(row)
		if errors.Is(sErr, sql.ErrNoRows) {
			httpErrStatus, httpErrMsg = http.StatusNotFound, "未找到记忆："+memID
			return errors.New(httpErrMsg)
		}
		if sErr != nil {
			return sErr
		}

		// Promote already-active memory to L0 if requested without supersedes.
		supID := ""
		if body.SupersedesID != nil {
			supID = strings.TrimSpace(*body.SupersedesID)
		}
		if cur.Status == "active" && body.PromoteL0 && supID == "" {
			if cfg != nil {
				if pol, ok := cfg.Boundaries[cur.Boundary]; ok && !pol.AllowL0 {
					httpErrStatus, httpErrMsg = http.StatusForbidden, fmt.Sprintf("边界 %q 禁止提升到 L0", cur.Boundary)
					return errors.New(httpErrMsg)
				}
			}
			newPinned := cur.Pinned
			if body.Pinned != nil {
				newPinned = *body.Pinned
			}
			pInt := 0
			if newPinned {
				pInt = 1
			}
			if _, err := conn.ExecContext(ctx, "UPDATE memory_item SET tier = 'L0', pinned = ? WHERE id = ?", pInt, memID); err != nil {
				return err
			}
			det, _ := json.Marshal(map[string]any{"promote_l0": true, "tier": "L0"})
			_, _ = conn.ExecContext(ctx, "INSERT INTO memory_event (ts, actor, action, memory_id, lineage_id, boundary, detail) VALUES (?, 'web', 'confirm', ?, ?, ?, ?)", now, memID, cur.LineageID, cur.Boundary, string(det))
			cur.Tier = "L0"
			cur.Pinned = newPinned
			updated = cur
			return nil
		}

		if cur.Status != "candidate" && cur.Status != "disputed" {
			httpErrStatus, httpErrMsg = http.StatusConflict, fmt.Sprintf("仅 candidate/disputed 状态可确认，当前状态为 '%s'", cur.Status)
			return errors.New(httpErrMsg)
		}
		if body.PromoteL0 && cfg != nil {
			if pol, ok := cfg.Boundaries[cur.Boundary]; ok && !pol.AllowL0 {
				httpErrStatus, httpErrMsg = http.StatusForbidden, fmt.Sprintf("边界 %q 禁止提升到 L0", cur.Boundary)
				return errors.New(httpErrMsg)
			}
		}
		newTier := cur.Tier
		if body.PromoteL0 {
			newTier = "L0"
		}
		newPinned := cur.Pinned
		if body.Pinned != nil {
			newPinned = *body.Pinned
		}
		if supID != "" {
			if supID == memID {
				httpErrStatus, httpErrMsg = http.StatusBadRequest, "supersedes_id 不能指向自身"
				return errors.New(httpErrMsg)
			}
			var oldBnd string
			if err := conn.QueryRowContext(ctx, "SELECT boundary FROM memory_item WHERE id = ?", supID).Scan(&oldBnd); err != nil {
				httpErrStatus, httpErrMsg = http.StatusNotFound, "未找到被替代的旧记忆："+supID
				return errors.New(httpErrMsg)
			}
			if oldBnd != cur.Boundary {
				httpErrStatus, httpErrMsg = http.StatusForbidden, "禁止跨边界替代"
				return errors.New(httpErrMsg)
			}
			if _, err := conn.ExecContext(ctx, "UPDATE memory_item SET status = 'superseded', superseded_at = ?, superseded_by = ? WHERE id = ?", now, memID, supID); err != nil {
				return err
			}
		}
		pInt := 0
		if newPinned {
			pInt = 1
		}
		if _, err := conn.ExecContext(ctx, "UPDATE memory_item SET status = 'active', confirmed_at = ?, tier = ?, pinned = ? WHERE id = ?", now, newTier, pInt, memID); err != nil {
			return err
		}
		det, _ := json.Marshal(map[string]any{"promote_l0": body.PromoteL0, "tier": newTier, "supersedes_id": body.SupersedesID})
		_, _ = conn.ExecContext(ctx, "INSERT INTO memory_event (ts, actor, action, memory_id, lineage_id, boundary, detail) VALUES (?, 'web', 'confirm', ?, ?, ?, ?)", now, memID, cur.LineageID, cur.Boundary, string(det))

		cur.Status = "active"
		cur.ConfirmedAt = &now
		cur.Tier = newTier
		cur.Pinned = newPinned
		updated = cur
		return nil
	})
	if txErr != nil {
		if httpErrStatus != 0 {
			writeDetailError(w, httpErrStatus, httpErrMsg)
			return
		}
		writeDetailError(w, http.StatusInternalServerError, txErr.Error())
		return
	}
	updated.Origins, _ = st.FetchOrigins(r.Context(), memID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "item": serializeMemoryRecord(updated, now)})
}

func (s *Server) handleMemoryReject(w http.ResponseWriter, r *http.Request) {
	memID := r.PathValue("id")
	if !fileExists(s.paths.MemoryDB) {
		writeDetailError(w, http.StatusNotFound, "未找到记忆："+memID)
		return
	}
	var body struct {
		Reason string `json:"reason"`
	}
	_ = decodeJSONBody(r, &body, 64*1024)
	reason := strings.TrimSpace(body.Reason)

	st, err := s.getMemoryRW(r.Context())
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}
	now := s.nowFn().Unix()
	var updated memory.MemoryRecord
	var httpErrStatus int
	var httpErrMsg string

	txErr := core.WithImmediateTx(r.Context(), st.DB(), func(ctx context.Context, conn *sql.Conn) error {
		row := conn.QueryRowContext(ctx, "SELECT "+memSelectColsNoBlob+" FROM memory_item WHERE id = ?", memID)
		cur, sErr := scanMemoryRowDB(row)
		if errors.Is(sErr, sql.ErrNoRows) {
			httpErrStatus, httpErrMsg = http.StatusNotFound, "未找到记忆："+memID
			return errors.New(httpErrMsg)
		}
		if sErr != nil {
			return sErr
		}
		if cur.Status != "candidate" && cur.Status != "disputed" {
			httpErrStatus, httpErrMsg = http.StatusConflict, fmt.Sprintf("仅 candidate/disputed 状态可执行 reject，当前状态为 '%s'", cur.Status)
			return errors.New(httpErrMsg)
		}
		if _, err := conn.ExecContext(ctx, "UPDATE memory_item SET status = 'tombstoned', restorable_until = NULL WHERE id = ?", memID); err != nil {
			return err
		}
		exclJSON := collectLineageOriginsJSON(ctx, conn, cur.LineageID)
		if _, err := conn.ExecContext(ctx, `
			INSERT INTO memory_tombstone (
				lineage_id, memory_id, boundary, canonical_key, content_sha,
				embedding, embedding_dim, excluded_origins, reason,
				hard, restorable_until, active, created_at
			) VALUES (?, ?, ?, ?, ?, NULL, NULL, ?, ?, 1, NULL, 1, ?)`,
			cur.LineageID, memID, cur.Boundary, cur.CanonicalKey, cur.ContentSHA, exclJSON, reason, now,
		); err != nil {
			return err
		}
		det, _ := json.Marshal(map[string]any{"reason": reason})
		_, _ = conn.ExecContext(ctx, "INSERT INTO memory_event (ts, actor, action, memory_id, lineage_id, boundary, detail) VALUES (?, 'web', 'reject', ?, ?, ?, ?)", now, memID, cur.LineageID, cur.Boundary, string(det))

		cur.Status = "tombstoned"
		cur.RestorableUntil = nil
		updated = cur
		return nil
	})
	if txErr != nil {
		if httpErrStatus != 0 {
			writeDetailError(w, httpErrStatus, httpErrMsg)
			return
		}
		writeDetailError(w, http.StatusInternalServerError, txErr.Error())
		return
	}
	updated.Origins, _ = st.FetchOrigins(r.Context(), memID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "item": serializeMemoryRecord(updated, now)})
}

func (s *Server) handleMemoryCorrect(w http.ResponseWriter, r *http.Request) {
	memID := r.PathValue("id")
	if !fileExists(s.paths.MemoryDB) {
		writeDetailError(w, http.StatusNotFound, "未找到记忆："+memID)
		return
	}
	var body struct {
		Content         string  `json:"content"`
		ExpectedVersion *int    `json:"expected_version"`
		ValidFrom       *string `json:"valid_from"`
		ValidUntil      *string `json:"valid_until"`
	}
	if err := decodeJSONBody(r, &body, 256*1024); err != nil {
		writeDetailError(w, http.StatusBadRequest, "无效的 JSON 请求体")
		return
	}
	content := strings.TrimSpace(body.Content)
	if content == "" || utf8.RuneCountInString(content) > memory.MaxContentChars {
		writeDetailError(w, http.StatusBadRequest, "记忆内容为空或超过上限")
		return
	}
	if reasons := core.CheckSensitiveContent(content, core.ScrubberFor(s.paths.VaultRoot)); len(reasons) > 0 {
		writeDetailError(w, http.StatusUnprocessableEntity, fmt.Sprintf("内容命中敏感信息拦截规则（%s），已拒绝写入", strings.Join(reasons, ", ")))
		return
	}

	st, err := s.getMemoryRW(r.Context())
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}
	now := s.nowFn().Unix()
	var created memory.MemoryRecord
	var httpErrStatus int
	var httpErrMsg string

	txErr := core.WithImmediateTx(r.Context(), st.DB(), func(ctx context.Context, conn *sql.Conn) error {
		row := conn.QueryRowContext(ctx, "SELECT "+memSelectColsNoBlob+" FROM memory_item WHERE id = ?", memID)
		cur, sErr := scanMemoryRowDB(row)
		if errors.Is(sErr, sql.ErrNoRows) {
			httpErrStatus, httpErrMsg = http.StatusNotFound, "未找到记忆："+memID
			return errors.New(httpErrMsg)
		}
		if sErr != nil {
			return sErr
		}
		if cur.Status != "active" {
			httpErrStatus, httpErrMsg = http.StatusConflict, fmt.Sprintf("仅 active 状态可修订，当前状态为 '%s'", cur.Status)
			return errors.New(httpErrMsg)
		}
		if body.ExpectedVersion != nil && cur.Version != *body.ExpectedVersion {
			httpErrStatus, httpErrMsg = http.StatusConflict, fmt.Sprintf("版本冲突：期望版本 %d，当前版本为 %d", *body.ExpectedVersion, cur.Version)
			return errors.New(httpErrMsg)
		}
		newID := "mem-" + randomHex(6)
		newVer := cur.Version + 1
		reviewAfter := now + int64(memory.DefaultReviewDays[cur.Kind])*86400
		res, err := conn.ExecContext(
			ctx,
			"UPDATE memory_item SET status = 'superseded', superseded_at = ?, superseded_by = ? WHERE id = ? AND status = 'active' AND version = ?",
			now, newID, memID, cur.Version,
		)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			httpErrStatus, httpErrMsg = http.StatusConflict, "并发修订冲突"
			return errors.New(httpErrMsg)
		}

		nextFrom := cur.ValidFrom
		if body.ValidFrom != nil {
			nextFrom = cleanStrPtr(body.ValidFrom)
		}
		nextUntil := cur.ValidUntil
		if body.ValidUntil != nil {
			nextUntil = cleanStrPtr(body.ValidUntil)
		}
		sha := memory.ComputeContentSHA(content)
		toks := core.ComputeMemoryTokens(content)
		pInt := 0
		if cur.Pinned {
			pInt = 1
		}
		if _, err := conn.ExecContext(ctx, `
			INSERT INTO memory_item (
				id, lineage_id, version, kind, content, canonical_key,
				boundary, scope, source_kind, status, tier, pinned,
				evidence_ref, valid_from, valid_until, review_after,
				created_at, confirmed_at, superseded_at, superseded_by,
				restorable_until, idempotency_key, request_hash,
				content_sha, tokens, embedding, embedding_dim, embedding_model
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'user_explicit', 'active', ?, ?, ?, ?, ?, ?, ?, ?, NULL, NULL, NULL, NULL, NULL, ?, ?, NULL, NULL, NULL)`,
			newID, cur.LineageID, newVer, cur.Kind, content, cur.CanonicalKey,
			cur.Boundary, cur.Scope, cur.Tier, pInt,
			cur.EvidenceRef, nextFrom, nextUntil, reviewAfter,
			now, now, sha, toks,
		); err != nil {
			return err
		}
		det, _ := json.Marshal(map[string]any{"old_id": memID, "old_version": cur.Version, "new_version": newVer})
		_, _ = conn.ExecContext(ctx, "INSERT INTO memory_event (ts, actor, action, memory_id, lineage_id, boundary, detail) VALUES (?, 'web', 'correct', ?, ?, ?, ?)", now, newID, cur.LineageID, cur.Boundary, string(det))

		created = memory.MemoryRecord{
			ID: newID, LineageID: cur.LineageID, Version: newVer, Kind: cur.Kind, Content: content,
			CanonicalKey: cur.CanonicalKey, Boundary: cur.Boundary, Scope: cur.Scope,
			SourceKind: "user_explicit", Status: "active", Tier: cur.Tier, Pinned: cur.Pinned,
			EvidenceRef: cur.EvidenceRef, ValidFrom: nextFrom, ValidUntil: nextUntil,
			ReviewAfter: &reviewAfter, CreatedAt: now, ConfirmedAt: &now, ContentSHA: sha,
		}
		return nil
	})
	if txErr != nil {
		if httpErrStatus != 0 {
			writeDetailError(w, httpErrStatus, httpErrMsg)
			return
		}
		writeDetailError(w, http.StatusInternalServerError, txErr.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "item": serializeMemoryRecord(created, now)})
}

func (s *Server) handleMemoryForget(w http.ResponseWriter, r *http.Request) {
	memID := r.PathValue("id")
	if !fileExists(s.paths.MemoryDB) {
		writeDetailError(w, http.StatusNotFound, "未找到记忆："+memID)
		return
	}
	var body struct {
		Reason string `json:"reason"`
		Hard   bool   `json:"hard"`
	}
	_ = decodeJSONBody(r, &body, 64*1024)
	reason := strings.TrimSpace(body.Reason)

	st, err := s.getMemoryRW(r.Context())
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}
	now := s.nowFn().Unix()
	var updated memory.MemoryRecord
	var httpErrStatus int
	var httpErrMsg string

	txErr := core.WithImmediateTx(r.Context(), st.DB(), func(ctx context.Context, conn *sql.Conn) error {
		row := conn.QueryRowContext(ctx, "SELECT "+memSelectColsNoBlob+" FROM memory_item WHERE id = ?", memID)
		cur, sErr := scanMemoryRowDB(row)
		if errors.Is(sErr, sql.ErrNoRows) {
			httpErrStatus, httpErrMsg = http.StatusNotFound, "未找到记忆："+memID
			return errors.New(httpErrMsg)
		}
		if sErr != nil {
			return sErr
		}
		if cur.Status == "tombstoned" && !body.Hard {
			httpErrStatus, httpErrMsg = http.StatusConflict, "永久删除（tombstoned）的记忆不能降级为可恢复状态"
			return errors.New(httpErrMsg)
		}
		newStatus := "suppressed"
		var restorableUntil *int64
		hardInt := 0
		action := "forget_soft"
		if body.Hard {
			newStatus = "tombstoned"
			hardInt = 1
			action = "forget_hard"
			_, _ = conn.ExecContext(ctx, "UPDATE memory_tombstone SET active = 0 WHERE memory_id = ? AND hard = 0", memID)
		} else {
			v := now + memory.DefaultReversibleTTLDays*86400
			restorableUntil = &v
		}
		if _, err := conn.ExecContext(ctx, "UPDATE memory_item SET status = ?, restorable_until = ? WHERE id = ?", newStatus, restorableUntil, memID); err != nil {
			return err
		}
		exclJSON := collectLineageOriginsJSON(ctx, conn, cur.LineageID)
		if _, err := conn.ExecContext(ctx, `
			INSERT INTO memory_tombstone (
				lineage_id, memory_id, boundary, canonical_key, content_sha,
				embedding, embedding_dim, excluded_origins, reason,
				hard, restorable_until, active, created_at
			) VALUES (?, ?, ?, ?, ?, NULL, NULL, ?, ?, ?, ?, 1, ?)`,
			cur.LineageID, memID, cur.Boundary, cur.CanonicalKey, cur.ContentSHA,
			exclJSON, reason, hardInt, restorableUntil, now,
		); err != nil {
			return err
		}
		det, _ := json.Marshal(map[string]any{"reason": reason, "hard": body.Hard, "restorable_until": restorableUntil})
		_, _ = conn.ExecContext(ctx, "INSERT INTO memory_event (ts, actor, action, memory_id, lineage_id, boundary, detail) VALUES (?, 'web', ?, ?, ?, ?, ?)", now, action, memID, cur.LineageID, cur.Boundary, string(det))

		cur.Status = newStatus
		cur.RestorableUntil = restorableUntil
		updated = cur
		return nil
	})
	if txErr != nil {
		if httpErrStatus != 0 {
			writeDetailError(w, httpErrStatus, httpErrMsg)
			return
		}
		writeDetailError(w, http.StatusInternalServerError, txErr.Error())
		return
	}
	updated.Origins, _ = st.FetchOrigins(r.Context(), memID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "item": serializeMemoryRecord(updated, now)})
}

func (s *Server) handleMemoryRestore(w http.ResponseWriter, r *http.Request) {
	memID := r.PathValue("id")
	if !fileExists(s.paths.MemoryDB) {
		writeDetailError(w, http.StatusNotFound, "未找到记忆："+memID)
		return
	}
	st, err := s.getMemoryRW(r.Context())
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}
	now := s.nowFn().Unix()
	var updated memory.MemoryRecord
	var httpErrStatus int
	var httpErrMsg string

	txErr := core.WithImmediateTx(r.Context(), st.DB(), func(ctx context.Context, conn *sql.Conn) error {
		row := conn.QueryRowContext(ctx, "SELECT "+memSelectColsNoBlob+" FROM memory_item WHERE id = ?", memID)
		cur, sErr := scanMemoryRowDB(row)
		if errors.Is(sErr, sql.ErrNoRows) {
			httpErrStatus, httpErrMsg = http.StatusNotFound, "未找到记忆："+memID
			return errors.New(httpErrMsg)
		}
		if sErr != nil {
			return sErr
		}
		if cur.Status == "tombstoned" {
			httpErrStatus, httpErrMsg = http.StatusConflict, "永久删除（tombstoned）的记忆不可恢复"
			return errors.New(httpErrMsg)
		}
		if cur.Status != "suppressed" {
			httpErrStatus, httpErrMsg = http.StatusConflict, fmt.Sprintf("仅 suppressed 状态可恢复，当前状态为 '%s'", cur.Status)
			return errors.New(httpErrMsg)
		}
		if cur.RestorableUntil == nil || now > *cur.RestorableUntil {
			httpErrStatus, httpErrMsg = http.StatusConflict, "已超过可恢复时间窗口，无法恢复"
			return errors.New(httpErrMsg)
		}
		if _, err := conn.ExecContext(ctx, "UPDATE memory_item SET status = 'active', restorable_until = NULL WHERE id = ?", memID); err != nil {
			return err
		}
		_, _ = conn.ExecContext(ctx, "UPDATE memory_tombstone SET active = 0 WHERE memory_id = ? AND hard = 0 AND active = 1", memID)
		_, _ = conn.ExecContext(ctx, "INSERT INTO memory_event (ts, actor, action, memory_id, lineage_id, boundary, detail) VALUES (?, 'web', 'restore', ?, ?, ?, '{}')", now, memID, cur.LineageID, cur.Boundary)

		cur.Status = "active"
		cur.RestorableUntil = nil
		updated = cur
		return nil
	})
	if txErr != nil {
		if httpErrStatus != 0 {
			writeDetailError(w, httpErrStatus, httpErrMsg)
			return
		}
		writeDetailError(w, http.StatusInternalServerError, txErr.Error())
		return
	}
	updated.Origins, _ = st.FetchOrigins(r.Context(), memID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "item": serializeMemoryRecord(updated, now)})
}

func collectLineageOriginsJSON(ctx context.Context, conn *sql.Conn, lineageID string) string {
	rows, err := conn.QueryContext(ctx, `
		SELECT DISTINCT mo.source, mo.session_id, mo.locator
		FROM memory_origin mo
		JOIN memory_item mi ON mo.memory_id = mi.id
		WHERE mi.lineage_id = ?
		ORDER BY mo.source, mo.session_id, mo.locator`, lineageID)
	if err != nil {
		return "[]"
	}
	defer rows.Close()
	var list []map[string]string
	for rows.Next() {
		var src, sid, loc string
		if rows.Scan(&src, &sid, &loc) == nil {
			list = append(list, map[string]string{"source": src, "session_id": sid, "locator": loc})
		}
	}
	if list == nil {
		return "[]"
	}
	raw, _ := json.Marshal(list)
	return string(raw)
}

func cleanStrPtr(p *string) *string {
	if p == nil {
		return nil
	}
	t := strings.TrimSpace(*p)
	if t == "" {
		return nil
	}
	return &t
}

func (s *Server) handleMemoryDreamRun(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Apply         bool  `json:"apply"`
		Consolidate   *bool `json:"consolidate"`
		DemoteStale   *bool `json:"demote_stale"`
		ProposeSkills *bool `json:"propose_skills"`
		MinCluster    *int  `json:"min_cluster"`
	}
	if err := decodeJSONBody(r, &req, 64*1024); err != nil {
		writeDetailError(w, http.StatusBadRequest, "无效的 JSON 请求体")
		return
	}
	minCluster := 3
	if req.MinCluster != nil {
		if *req.MinCluster < 1 || *req.MinCluster > 50 {
			writeDetailError(w, http.StatusUnprocessableEntity, "min_cluster 必须在 1 到 50 之间")
			return
		}
		minCluster = *req.MinCluster
	}
	report, err := memops.RunDream(r.Context(), s.paths.VaultRoot, memops.DreamOptions{
		DBPath:        s.paths.MemoryDB,
		DryRun:        !req.Apply,
		Consolidate:   req.Consolidate,
		DemoteStale:   req.DemoteStale,
		ProposeSkills: req.ProposeSkills,
		MinCluster:    minCluster,
		Clock:         func() int64 { return s.nowFn().Unix() },
		Actor:         "web",
	})
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"report": report,
	})
}
