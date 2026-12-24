package server

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Zzhihon/knowledge-graph/go/internal/ask"
	"github.com/Zzhihon/knowledge-graph/go/internal/retrieval"
)

func (s *Server) registerSearchRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/typeahead", s.handleTypeahead)
	mux.HandleFunc("POST /api/query", s.handleQuery)
	mux.HandleFunc("GET /api/search", s.handleSearchGet)
	mux.HandleFunc("POST /api/search", s.handleSearchPost)
	mux.HandleFunc("POST /api/ask", s.handleAskSSE)

	// Conversation persistence for AskView (`indexes/chat.db`).
	mux.HandleFunc("GET /api/conversations", s.handleListConversations)
	mux.HandleFunc("POST /api/conversations", s.handleCreateConversation)
	mux.HandleFunc("GET /api/conversations/{id}", s.handleGetConversation)
	mux.HandleFunc("PUT /api/conversations/{id}", s.handleUpdateConversation)
	mux.HandleFunc("DELETE /api/conversations/{id}", s.handleDeleteConversation)
	mux.HandleFunc("POST /api/conversations/{id}/messages", s.handleAddMessage)
}

func (s *Server) newSearcher(r *http.Request) *retrieval.Searcher {
	roStore, _ := s.getVaultRO(r.Context())
	return retrieval.NewSearcher(s.paths.VaultRoot, roStore, s.modelClient)
}

func (s *Server) handleTypeahead(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeDetailError(w, http.StatusUnprocessableEntity, "q 不能为空")
		return
	}
	domain := strings.TrimSpace(r.URL.Query().Get("domain"))
	entryType := strings.TrimSpace(r.URL.Query().Get("type"))
	kind := strings.TrimSpace(r.URL.Query().Get("kind"))
	limit := parseIntQuery(r, "limit", 15, 1, 50)

	opts := retrieval.SearchOptions{
		Query:  q,
		TopK:   limit,
		Mode:   "bm25",
		Rerank: false,
	}
	if domain != "" {
		opts.Domains = []string{domain}
	}
	if entryType != "" {
		opts.Types = []string{entryType}
	}
	if kind != "" {
		opts.Kinds = []string{kind}
	}

	res, err := s.newSearcher(r).Search(r.Context(), opts)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"results": []any{},
			"total":   0,
			"query":   q,
			"error":   retrievalErrorDict(err),
		})
		return
	}

	results := make([]map[string]any, 0, len(res.Hits))
	for _, h := range res.Hits {
		item := map[string]any{
			"id":      h.ID,
			"title":   h.Title,
			"domain":  h.Domain,
			"type":    h.Type,
			"heading": h.Heading,
			"score":   h.Score,
			"kind":    h.Kind,
		}
		if h.Kind == "artifact" {
			item["url"] = h.URL
			item["local_file"] = h.FilePath
			snip := h.Snippet
			if utf8.RuneCountInString(snip) > 160 {
				snip = string([]rune(snip)[:160])
			}
			item["snippet"] = snip
			if h.Sensitive != nil {
				item["sensitive"] = *h.Sensitive
			} else {
				item["sensitive"] = false
			}
		}
		results = append(results, item)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"results":  results,
		"total":    len(results),
		"query":    q,
		"warnings": res.Warnings,
	})
}

type queryReq struct {
	Query           string `json:"query"`
	Q               string `json:"q"`
	Domain          string `json:"domain"`
	Type            string `json:"type"`
	Kind            string `json:"kind"`
	Scope           string `json:"scope"`
	Status          string `json:"status"`
	Mode            string `json:"mode"`
	TopK            int    `json:"top_k"`
	Limit           int    `json:"limit"`
	IncludeInactive bool   `json:"include_inactive"`
}

func (s *Server) handleQuery(w http.ResponseWriter, r *http.Request) {
	var req queryReq
	if err := decodeJSONBody(r, &req, 256*1024); err != nil {
		writeDetailError(w, http.StatusBadRequest, "无效的 JSON 请求体")
		return
	}
	q := strings.TrimSpace(req.Query)
	if q == "" {
		q = strings.TrimSpace(req.Q)
	}
	if q == "" {
		writeDetailError(w, http.StatusBadRequest, "query 不能为空")
		return
	}
	topK := req.TopK
	if topK <= 0 {
		topK = req.Limit
	}
	if topK <= 0 {
		topK = 10
	}
	opts := retrieval.SearchOptions{
		Query:           q,
		TopK:            topK,
		Mode:            req.Mode,
		Rerank:          true,
		Scope:           req.Scope,
		IncludeInactive: req.IncludeInactive,
	}
	if req.Domain != "" {
		opts.Domains = []string{req.Domain}
	}
	if req.Type != "" {
		opts.Types = []string{req.Type}
	}
	if req.Kind != "" {
		opts.Kinds = []string{req.Kind}
	}
	if req.Status != "" {
		opts.Statuses = strings.Split(req.Status, ",")
	}
	res, err := s.newSearcher(r).Search(r.Context(), opts)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error": retrievalErrorDict(err),
		})
		return
	}
	writeJSON(w, http.StatusOK, res.Hits)
}

func (s *Server) handleSearchGet(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		q = strings.TrimSpace(r.URL.Query().Get("query"))
	}
	if q == "" {
		writeDetailError(w, http.StatusBadRequest, "q 不能为空")
		return
	}
	opts := retrieval.SearchOptions{
		Query:           q,
		TopK:            parseIntQuery(r, "top_k", parseIntQuery(r, "limit", 10, 1, 100), 1, 100),
		Mode:            strings.TrimSpace(r.URL.Query().Get("mode")),
		Rerank:          !strings.EqualFold(r.URL.Query().Get("rerank"), "false"),
		Scope:           strings.TrimSpace(r.URL.Query().Get("scope")),
		IncludeInactive: parseBoolQuery(r, "include_inactive"),
	}
	if d := strings.TrimSpace(r.URL.Query().Get("domain")); d != "" {
		opts.Domains = []string{d}
	}
	if t := strings.TrimSpace(r.URL.Query().Get("type")); t != "" {
		opts.Types = []string{t}
	}
	if k := strings.TrimSpace(r.URL.Query().Get("kind")); k != "" {
		opts.Kinds = []string{k}
	}
	res, err := s.newSearcher(r).Search(r.Context(), opts)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error": retrievalErrorDict(err),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"results":  res.Hits,
		"total":    len(res.Hits),
		"query":    q,
		"warnings": res.Warnings,
		"timings":  res.Timings,
	})
}

func (s *Server) handleSearchPost(w http.ResponseWriter, r *http.Request) {
	var req queryReq
	if err := decodeJSONBody(r, &req, 256*1024); err != nil {
		writeDetailError(w, http.StatusBadRequest, "无效的 JSON 请求体")
		return
	}
	q := strings.TrimSpace(req.Query)
	if q == "" {
		q = strings.TrimSpace(req.Q)
	}
	if q == "" {
		writeDetailError(w, http.StatusBadRequest, "query 不能为空")
		return
	}
	topK := req.TopK
	if topK <= 0 {
		topK = req.Limit
	}
	if topK <= 0 {
		topK = 10
	}
	opts := retrieval.SearchOptions{
		Query:           q,
		TopK:            topK,
		Mode:            req.Mode,
		Rerank:          true,
		Scope:           req.Scope,
		IncludeInactive: req.IncludeInactive,
	}
	if req.Domain != "" {
		opts.Domains = []string{req.Domain}
	}
	if req.Type != "" {
		opts.Types = []string{req.Type}
	}
	if req.Kind != "" {
		opts.Kinds = []string{req.Kind}
	}
	res, err := s.newSearcher(r).Search(r.Context(), opts)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error": retrievalErrorDict(err),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"results":  res.Hits,
		"total":    len(res.Hits),
		"query":    q,
		"warnings": res.Warnings,
		"timings":  res.Timings,
	})
}

func retrievalErrorDict(err error) map[string]any {
	code := "retrieval_failed"
	hint := "运行 kg index rebuild"
	if errors.Is(err, retrieval.ErrIndexMissing) {
		code = "index_missing"
	} else if errors.Is(err, retrieval.ErrIndexStale) {
		code = "index_stale"
		hint = "运行 kg index update"
	}
	return map[string]any{
		"code":    code,
		"message": err.Error(),
		"hint":    hint,
	}
}

// ── RAG Ask SSE (`/api/ask`) ──────────────────────────────────────────────────

func (s *Server) handleAskSSE(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Question string `json:"question"`
		Domain   string `json:"domain"`
		TopK     int    `json:"top_k"`
	}
	if err := decodeJSONBody(r, &req, 256*1024); err != nil {
		writeDetailError(w, http.StatusBadRequest, "无效的 JSON 请求体")
		return
	}
	if strings.TrimSpace(req.Question) == "" {
		writeDetailError(w, http.StatusBadRequest, "question 不能为空")
		return
	}
	if req.TopK <= 0 {
		req.TopK = 5
	}

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	flusher, _ := w.(http.Flusher)
	emit := func(ev ask.Event) error {
		raw, err := json.Marshal(ev.Data)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Type, raw); err != nil {
			return err
		}
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	}

	roStore, _ := s.getVaultRO(r.Context())
	searcher := retrieval.NewSearcher(s.paths.VaultRoot, roStore, s.modelClient)

	err := ask.AskStream(r.Context(), ask.Options{
		VaultRoot:      s.paths.VaultRoot,
		Question:       req.Question,
		TopK:           req.TopK,
		Domain:         req.Domain,
		UseGraph:       true,
		EnableFallback: true,
		Searcher:       searcher,
		VaultStore:     roStore,
		LLMClient:      s.opts.AskClient,
	}, emit)
	if err != nil {
		_ = emit(ask.Event{
			Type: "error",
			Data: map[string]any{
				"message": fmt.Sprintf("回答失败：%v", err),
				"hint":    "看 kg serve 的日志；模型地址在 config.yaml 的 agent.ask",
			},
		})
	}
}

// ── Chat Conversations (`/api/conversations*`) ────────────────────────────────

func (s *Server) handleListConversations(w http.ResponseWriter, r *http.Request) {
	limit := parseIntQuery(r, "limit", 50, 1, 500)
	db, err := s.getChatRW(r.Context())
	if err != nil {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	rows, err := db.QueryContext(
		r.Context(),
		"SELECT id, title, mode, created_at, updated_at FROM conversations ORDER BY updated_at DESC LIMIT ?",
		limit,
	)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rows.Close()
	out := make([]map[string]any, 0)
	for rows.Next() {
		var id, title, mode, createdAt, updatedAt string
		if rows.Scan(&id, &title, &mode, &createdAt, &updatedAt) == nil {
			out = append(out, map[string]any{
				"id": id, "title": title, "mode": mode,
				"created_at": createdAt, "updated_at": updatedAt,
			})
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleCreateConversation(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Title string `json:"title"`
		Mode  string `json:"mode"`
	}
	if err := decodeJSONBody(r, &req, 64*1024); err != nil {
		writeDetailError(w, http.StatusBadRequest, "无效的 JSON 请求体")
		return
	}
	if req.Mode == "" {
		req.Mode = "ask"
	}
	db, err := s.getChatRW(r.Context())
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}
	cid := randomHex(16)
	now := s.nowFn().UTC().Format(time.RFC3339Nano)
	if _, err := db.ExecContext(
		r.Context(),
		"INSERT INTO conversations (id, title, mode, created_at, updated_at) VALUES (?, ?, ?, ?, ?)",
		cid, req.Title, req.Mode, now, now,
	); err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id": cid, "title": req.Title, "mode": req.Mode,
		"created_at": now, "updated_at": now,
	})
}

func (s *Server) handleGetConversation(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("id")
	db, err := s.getChatRW(r.Context())
	if err != nil {
		writeDetailError(w, http.StatusNotFound, "Conversation not found")
		return
	}
	var id, title, mode, createdAt, updatedAt string
	err = db.QueryRowContext(
		r.Context(),
		"SELECT id, title, mode, created_at, updated_at FROM conversations WHERE id = ?",
		cid,
	).Scan(&id, &title, &mode, &createdAt, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		writeDetailError(w, http.StatusNotFound, "Conversation not found")
		return
	}
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}
	mRows, err := db.QueryContext(
		r.Context(),
		"SELECT id, role, content, sources_json, created_at FROM messages WHERE conversation_id = ? ORDER BY id",
		cid,
	)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer mRows.Close()
	msgs := make([]map[string]any, 0)
	for mRows.Next() {
		var mid int64
		var role, content, mCreated string
		var srcJSON sql.NullString
		if mRows.Scan(&mid, &role, &content, &srcJSON, &mCreated) == nil {
			var sources any
			if srcJSON.Valid && srcJSON.String != "" {
				_ = json.Unmarshal([]byte(srcJSON.String), &sources)
			}
			msgs = append(msgs, map[string]any{
				"id": mid, "role": role, "content": content,
				"sources": sources, "created_at": mCreated,
			})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id": id, "title": title, "mode": mode,
		"created_at": createdAt, "updated_at": updatedAt,
		"messages": msgs,
	})
}

func (s *Server) handleUpdateConversation(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("id")
	var req struct {
		Title string `json:"title"`
	}
	if err := decodeJSONBody(r, &req, 64*1024); err != nil {
		writeDetailError(w, http.StatusBadRequest, "无效的 JSON 请求体")
		return
	}
	db, err := s.getChatRW(r.Context())
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}
	res, err := db.ExecContext(
		r.Context(),
		"UPDATE conversations SET title = ?, updated_at = ? WHERE id = ?",
		req.Title, s.nowFn().UTC().Format(time.RFC3339Nano), cid,
	)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeDetailError(w, http.StatusNotFound, "Conversation not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleDeleteConversation(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("id")
	db, err := s.getChatRW(r.Context())
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}
	res, err := db.ExecContext(r.Context(), "DELETE FROM conversations WHERE id = ?", cid)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeDetailError(w, http.StatusNotFound, "Conversation not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleAddMessage(w http.ResponseWriter, r *http.Request) {
	cid := r.PathValue("id")
	var req struct {
		Role    string           `json:"role"`
		Content string           `json:"content"`
		Sources []map[string]any `json:"sources"`
	}
	if err := decodeJSONBody(r, &req, 2<<20); err != nil {
		writeDetailError(w, http.StatusBadRequest, "无效的 JSON 请求体")
		return
	}
	db, err := s.getChatRW(r.Context())
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var exists int
	if err := db.QueryRowContext(r.Context(), "SELECT 1 FROM conversations WHERE id = ?", cid).Scan(&exists); err != nil {
		writeDetailError(w, http.StatusNotFound, "Conversation not found")
		return
	}
	now := s.nowFn().UTC().Format(time.RFC3339Nano)
	var srcParam any
	if len(req.Sources) > 0 {
		if raw, err := json.Marshal(req.Sources); err == nil {
			srcParam = string(raw)
		}
	}
	res, err := db.ExecContext(
		r.Context(),
		"INSERT INTO messages (conversation_id, role, content, sources_json, created_at) VALUES (?, ?, ?, ?, ?)",
		cid, req.Role, req.Content, srcParam, now,
	)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}
	_, _ = db.ExecContext(r.Context(), "UPDATE conversations SET updated_at = ? WHERE id = ?", now, cid)
	mid, _ := res.LastInsertId()
	writeJSON(w, http.StatusOK, map[string]any{
		"id": mid, "role": req.Role, "content": req.Content,
		"sources": req.Sources, "created_at": now,
	})
}

func randomHex(nBytes int) string {
	buf := make([]byte, nBytes)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}
