package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

var validEvalStates = map[string]struct{}{
	"draft": {},
	"ok":    {},
	"skip":  {},
}

func (s *Server) registerEvalRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/eval/draft", s.handleEvalDraftGet)
	mux.HandleFunc("POST /api/eval/draft", s.handleEvalDraftSave)
	mux.HandleFunc("POST /api/eval/publish", s.handleEvalPublish)
}

func (s *Server) evalDir() string {
	return filepath.Join(s.paths.KGDir, "eval")
}

func (s *Server) handleEvalDraftGet(w http.ResponseWriter, _ *http.Request) {
	draftPath := filepath.Join(s.evalDir(), "draft.json")
	raw, err := os.ReadFile(draftPath)
	if err != nil {
		if os.IsNotExist(err) {
			writeJSON(w, http.StatusNotFound, map[string]any{
				"error":  "还没有评测草稿：先跑 kg eval 挖候选问题",
				"detail": "还没有评测草稿：先跑 kg eval 挖候选问题",
			})
			return
		}
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var items []map[string]any
	if err := json.Unmarshal(raw, &items); err != nil {
		writeDetailError(w, http.StatusInternalServerError, fmt.Sprintf("解析 draft.json 失败: %v", err))
		return
	}
	if items == nil {
		items = []map[string]any{}
	}

	wanted := make(map[string]struct{})
	for _, it := range items {
		for _, id := range toStringSlice(it["expected"], 0) {
			wanted[id] = struct{}{}
		}
		for _, id := range toStringSlice(it["candidates"], 0) {
			wanted[id] = struct{}{}
		}
	}

	entries := make(map[string]map[string]string)
	if len(wanted) > 0 {
		for _, md := range s.listBoardFiles("") {
			card := s.libraryCard(md)
			if card == nil {
				continue
			}
			stem := strings.TrimSuffix(filepath.Base(md), filepath.Ext(md))
			cardID, _ := card["id"].(string)
			title, _ := card["title"].(string)
			board, _ := card["board"].(string)
			relPath, _ := card["path"].(string)
			for _, key := range []string{stem, cardID} {
				if key == "" {
					continue
				}
				if _, ok := wanted[key]; ok {
					if _, exists := entries[key]; !exists {
						entries[key] = map[string]string{
							"title": title,
							"board": board,
							"path":  relPath,
						}
					}
				}
			}
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"items":   items,
		"entries": entries,
	})
}

type evalItemsRequest struct {
	Items []map[string]any `json:"items"`
}

func cleanEvalItems(items []map[string]any) []map[string]any {
	clean := make([]map[string]any, 0, len(items))
	for _, it := range items {
		expected := toStringSlice(it["expected"], 10)
		candidates := toStringSlice(it["candidates"], 20)
		state := "draft"
		if st, ok := it["state"].(string); ok {
			if _, valid := validEvalStates[st]; valid {
				state = st
			}
		}
		noneFlag, _ := it["none"].(bool)
		if len(expected) > 0 {
			noneFlag = false
		}
		clean = append(clean, map[string]any{
			"n":          it["n"],
			"q":          it["q"],
			"source":     it["source"],
			"project":    it["project"],
			"unsure":     it["unsure"],
			"expected":   expected,
			"candidates": candidates,
			"state":      state,
			"none":       noneFlag,
		})
	}
	return clean
}

func (s *Server) saveEvalDraft(items []map[string]any) ([]map[string]any, error) {
	dir := s.evalDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	clean := cleanEvalItems(items)
	raw, err := json.MarshalIndent(clean, "", " ")
	if err != nil {
		return nil, err
	}
	tmp := filepath.Join(dir, ".draft.json.tmp")
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, filepath.Join(dir, "draft.json")); err != nil {
		return nil, err
	}
	return clean, nil
}

func (s *Server) handleEvalDraftSave(w http.ResponseWriter, r *http.Request) {
	var req evalItemsRequest
	if err := decodeJSONBody(r, &req, 4<<20); err != nil {
		writeDetailError(w, http.StatusBadRequest, "无效的 JSON 请求体")
		return
	}
	if len(req.Items) > 500 {
		writeDetailError(w, http.StatusUnprocessableEntity, "items 最多允许 500 条")
		return
	}
	clean, err := s.saveEvalDraft(req.Items)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"saved": len(clean)})
}

func (s *Server) handleEvalPublish(w http.ResponseWriter, r *http.Request) {
	var req evalItemsRequest
	if err := decodeJSONBody(r, &req, 4<<20); err != nil {
		writeDetailError(w, http.StatusBadRequest, "无效的 JSON 请求体")
		return
	}
	if len(req.Items) > 500 {
		writeDetailError(w, http.StatusUnprocessableEntity, "items 最多允许 500 条")
		return
	}
	clean, err := s.saveEvalDraft(req.Items)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var b strings.Builder
	published := 0
	labelled := 0
	for _, c := range clean {
		if st, _ := c["state"].(string); st == "skip" {
			continue
		}
		published++
		exp, _ := c["expected"].([]string)
		if len(exp) > 0 {
			labelled++
		}
		lineObj := map[string]any{
			"q":        c["q"],
			"expected": exp,
			"source":   c["source"],
		}
		rawLine, mErr := json.Marshal(lineObj)
		if mErr != nil {
			writeDetailError(w, http.StatusInternalServerError, mErr.Error())
			return
		}
		b.Write(rawLine)
		b.WriteByte('\n')
	}

	outPath := filepath.Join(s.evalDir(), "retrieval.jsonl")
	tmpPath := filepath.Join(s.evalDir(), ".retrieval.jsonl.tmp")
	if err := os.WriteFile(tmpPath, []byte(b.String()), 0o644); err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := os.Rename(tmpPath, outPath); err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]int{
		"saved":     len(clean),
		"published": published,
		"labelled":  labelled,
	})
}

func toStringSlice(raw any, limit int) []string {
	out := make([]string, 0)
	switch v := raw.(type) {
	case []string:
		for _, s := range v {
			out = append(out, s)
			if limit > 0 && len(out) >= limit {
				break
			}
		}
	case []any:
		for _, item := range v {
			if item == nil {
				continue
			}
			out = append(out, fmt.Sprint(item))
			if limit > 0 && len(out) >= limit {
				break
			}
		}
	}
	return out
}
