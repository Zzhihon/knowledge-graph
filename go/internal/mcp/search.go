package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	"github.com/Zzhihon/knowledge-graph/go/internal/store/vault"
)

const (
	rrfK               = 60
	searchPoolSize     = 50
	rerankPoolSize     = 30
	staleAfterSeconds  = 36 * 3600
	artifactWordSimMin = 0.42
	artifactVecSimMin  = 0.55
)

// SearchError matches kg/retrieval/errors.py::RetrievalError.
type SearchError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Hint    string `json:"hint"`
}

func (e *SearchError) Error() string {
	if e.Hint != "" {
		return fmt.Sprintf("%s（%s）", e.Message, e.Hint)
	}
	return e.Message
}

func (e *SearchError) ToMap() map[string]any {
	return map[string]any{
		"code":    e.Code,
		"message": e.Message,
		"hint":    e.Hint,
	}
}

// SearchHit matches kg/retrieval/search.py::Hit.
type SearchHit struct {
	EntryID    string
	Title      string
	Path       string
	Heading    string
	Snippet    string
	Type       string
	Domain     []string
	Score      float64
	Ranks      map[string]int
	Kind       string // "entry" | "artifact"
	URL        string
	Project    string
	Sensitive  bool
	Similarity *float64
	Status     string
	Confidence *float64
	Scope      string
	SourceDate string
}

// Relevant reports whether an artifact hit is truly relevant (matching kg/retrieval/search.py::relevant).
func (h SearchHit) Relevant() bool {
	if h.Similarity == nil {
		// In pure-BM25 fallback (no vector server available), require a BM25 rank.
		_, hasBM25 := h.Ranks["bm25"]
		return hasBM25
	}
	if _, hasBM25 := h.Ranks["bm25"]; hasBM25 {
		return *h.Similarity >= artifactWordSimMin
	}
	return *h.Similarity >= artifactVecSimMin
}

// SearchResult matches kg/retrieval/search.py::Result.
type SearchResult struct {
	Hits     []SearchHit
	Warnings []string
	Timings  map[string]float64
}

// SearchFilters mirrors the filter dict accepted by Python Searcher.search.
type SearchFilters struct {
	Dirs            []string
	Type            string
	Kind            string // "entry" | "artifact" | "all"
	Scope           string
	IncludeInactive bool
}

// SearchFn is an injectable search hook used by tests (parity with Python Plane.search_fn).
type SearchFn func(ctx context.Context, query string, topK int, filters SearchFilters, rerank bool) (*SearchResult, error)

type indexManifestFile struct {
	MtimeNS int64  `json:"mtime_ns"`
	Size    int64  `json:"size"`
	SHA     string `json:"sha"`
	EntryID string `json:"entry_id"`
}

type indexManifest struct {
	Backend     string                       `json:"backend"`
	Schema      int                          `json:"schema"`
	Model       string                       `json:"model"`
	Dim         int                          `json:"dim"`
	Granularity string                       `json:"granularity"`
	Updated     string                       `json:"updated"`
	Terms       []string                     `json:"terms"`
	Files       map[string]indexManifestFile `json:"files"`
}

type indexStatusFile struct {
	OK          *bool  `json:"ok"`
	LastSuccess any    `json:"last_success"`
	Entries     any    `json:"entries"`
	Error       any    `json:"error"`
	Stale       bool   `json:"stale"`
	Since       *int64 `json:"since"`
	Reason      string `json:"reason"`
	Incident    *int64 `json:"incident"`
	UpdatedAt   *int64 `json:"updated_at"`
}

type pendingChanges struct {
	Added    []string
	Modified []string
	Deleted  []string
}

func (p pendingChanges) Count() int {
	return len(p.Added) + len(p.Modified) + len(p.Deleted)
}

func indexDirFor(vaultRoot string) string {
	if env := strings.TrimSpace(os.Getenv("KG_INDEX_DIR")); env != "" {
		return core.ExpandUser(env)
	}
	return core.VaultPaths(vaultRoot).IndexDir
}

func readIndexManifest(vaultRoot string) (*indexManifest, error) {
	path := filepath.Join(indexDirFor(vaultRoot), "manifest.json")
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, &SearchError{
			Code:    "index_missing",
			Message: "检索索引还没建",
			Hint:    "运行 kg index rebuild",
		}
	}
	if err != nil {
		return nil, &SearchError{
			Code:    "retrieval_failed",
			Message: fmt.Sprintf("读取索引 manifest 失败：%v", err),
		}
	}
	var m indexManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, &SearchError{
			Code:    "retrieval_failed",
			Message: fmt.Sprintf("解析索引 manifest 失败：%v", err),
		}
	}
	if m.Files == nil {
		m.Files = map[string]indexManifestFile{}
	}
	return &m, nil
}

func readIndexStatusFile(vaultRoot string) indexStatusFile {
	path := filepath.Join(indexDirFor(vaultRoot), "status.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return indexStatusFile{}
	}
	var st indexStatusFile
	if err := json.Unmarshal(raw, &st); err != nil {
		return indexStatusFile{}
	}
	return st
}

func searchStaleWarning(vaultRoot string) string {
	st := readIndexStatusFile(vaultRoot)
	if !st.Stale {
		return ""
	}
	reason := strings.TrimSpace(st.Reason)
	if reason == "" {
		reason = "上次建索引失败"
	}
	return fmt.Sprintf("索引可能过期，结果可能不全（%s）", reason)
}

type fileStamp struct {
	mtimeNS int64
	size    int64
}

func scanVaultStamps(vaultRoot string) map[string]fileStamp {
	stamps := make(map[string]fileStamp)
	for _, dir := range core.VaultEntryDirs {
		folder := filepath.Join(vaultRoot, dir)
		info, err := os.Stat(folder)
		if err != nil || !info.IsDir() {
			continue
		}
		_ = filepath.WalkDir(folder, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			if !strings.EqualFold(filepath.Ext(d.Name()), ".md") {
				return nil
			}
			fi, statErr := d.Info()
			if statErr != nil {
				return nil
			}
			rel, relErr := filepath.Rel(vaultRoot, path)
			if relErr != nil {
				return nil
			}
			stamps[filepath.ToSlash(rel)] = fileStamp{
				mtimeNS: fi.ModTime().UnixNano(),
				size:    fi.Size(),
			}
			return nil
		})
	}
	return stamps
}

func computePending(vaultRoot string, m *indexManifest) pendingChanges {
	stamps := scanVaultStamps(vaultRoot)
	var pend pendingChanges
	for rel, st := range stamps {
		old, exists := m.Files[rel]
		if !exists {
			pend.Added = append(pend.Added, rel)
			continue
		}
		if old.MtimeNS != st.mtimeNS || old.Size != st.size {
			pend.Modified = append(pend.Modified, rel)
		}
	}
	for rel := range m.Files {
		if _, exists := stamps[rel]; !exists {
			pend.Deleted = append(pend.Deleted, rel)
		}
	}
	return pend
}

// IndexHealth returns index health metadata matching kg/mcp/tools.py::_index_health.
func IndexHealth(vaultRoot string) map[string]any {
	dir := indexDirFor(vaultRoot)
	manifestPath := filepath.Join(dir, "manifest.json")
	built := fileExists(manifestPath)
	st := readIndexStatusFile(vaultRoot)

	var staleReason any
	if strings.TrimSpace(st.Reason) != "" {
		staleReason = st.Reason
	}
	var okVal any
	if st.OK != nil {
		okVal = *st.OK
	}

	out := map[string]any{
		"built":        built,
		"ok":           okVal,
		"last_success": st.LastSuccess,
		"entries":      st.Entries,
		"error":        st.Error,
		"marked_stale": st.Stale,
		"stale_reason": staleReason,
	}

	m, err := readIndexManifest(vaultRoot)
	if err != nil {
		out["pending"] = nil
		if out["error"] == nil {
			var se *SearchError
			if errors.As(err, &se) {
				out["error"] = se.ToMap()
			} else {
				out["error"] = errMap("retrieval_failed", err.Error(), "")
			}
		}
		return out
	}

	pend := computePending(vaultRoot, m)
	out["pending"] = map[string]any{
		"added":    len(pend.Added),
		"modified": len(pend.Modified),
		"deleted":  len(pend.Deleted),
	}
	return out
}

// searchVaultIndex executes read-only FTS5 BM25 + optional remote /embed cosine + RRF +
// optional remote /rerank over `.kg/index/vault.db`.
func (p *Plane) searchVaultIndex(
	ctx context.Context,
	query string,
	topK int,
	filters SearchFilters,
	rerank bool,
) (*SearchResult, error) {
	t0 := time.Now()
	timings := map[string]float64{}

	manifest, err := readIndexManifest(p.Vault)
	if err != nil {
		return nil, err
	}
	if len(manifest.Terms) > 0 {
		core.AddTerms(manifest.Terms)
	}

	// Freshness check (non-blocking warning, or IndexStaleError if > 36h).
	var warnings []string
	pend := computePending(p.Vault, manifest)
	deletedSet := make(map[string]struct{}, len(pend.Deleted))
	for _, rel := range pend.Deleted {
		deletedSet[rel] = struct{}{}
	}
	if pend.Count() > 0 {
		nowSec := p.Now()
		oldest := nowSec
		for _, rel := range append(append([]string{}, pend.Added...), pend.Modified...) {
			if fi, statErr := os.Stat(filepath.Join(p.Vault, filepath.FromSlash(rel))); statErr == nil {
				if mt := fi.ModTime().Unix(); mt < oldest {
					oldest = mt
				}
			}
		}
		msg := fmt.Sprintf("索引落后：新增 %d、修改 %d、删除 %d 个文件还没进索引",
			len(pend.Added), len(pend.Modified), len(pend.Deleted))
		if nowSec-oldest > staleAfterSeconds {
			since := formatISO(oldest)
			return nil, &SearchError{
				Code:    "index_stale",
				Message: fmt.Sprintf("%s，最早一个改于 %s", msg, since),
				Hint:    "运行 kg index update",
			}
		}
		warnings = append(warnings, msg+"（运行 kg index update）")
	}
	timings["fresh_ms"] = round1(msSince(t0))

	vaultDBPath := filepath.Join(indexDirFor(p.Vault), "vault.db")
	vStore, release, err := p.openVaultRO(ctx, vaultDBPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, &SearchError{
				Code:    "index_missing",
				Message: "检索索引表不存在",
				Hint:    "运行 kg index rebuild",
			}
		}
		return nil, &SearchError{
			Code:    "retrieval_failed",
			Message: fmt.Sprintf("打开索引库失败：%v", err),
		}
	}
	defer release()

	kind := strings.TrimSpace(strings.ToLower(filters.Kind))
	if kind == "" {
		kind = "entry"
	}

	if kind == "artifact" {
		return p.searchArtifactIndex(ctx, vStore, manifest, query, topK, rerank, warnings, timings, t0)
	}
	return p.searchEntryIndex(ctx, vStore, manifest, query, topK, filters, rerank, deletedSet, warnings, timings, t0)
}

func (p *Plane) searchEntryIndex(
	ctx context.Context,
	vStore *vault.Store,
	manifest *indexManifest,
	query string,
	topK int,
	filters SearchFilters,
	rerank bool,
	deletedSet map[string]struct{},
	warnings []string,
	timings map[string]float64,
	t0 time.Time,
) (*SearchResult, error) {
	count, err := vStore.CountChunks(ctx)
	if err != nil || count == 0 {
		return nil, &SearchError{
			Code:    "index_missing",
			Message: "检索索引表不存在",
			Hint:    "运行 kg index rebuild",
		}
	}

	pool := searchPoolSize
	if topK > pool {
		pool = topK
	}
	cf := vault.ChunkFilter{
		BoardDirs:       filters.Dirs,
		Type:            strings.ToLower(strings.TrimSpace(filters.Type)),
		Scope:           strings.ToLower(strings.TrimSpace(filters.Scope)),
		IncludeInactive: filters.IncludeInactive,
	}

	// 1. BM25 via FTS5.
	tBM25 := time.Now()
	tokens := core.Tokenize(query)
	bm25Hits, err := vStore.BM25Chunks(ctx, tokens, pool, cf)
	if err != nil {
		return nil, &SearchError{
			Code:    "retrieval_failed",
			Message: fmt.Sprintf("BM25 检索失败：%v", err),
		}
	}
	timings["bm25_ms"] = round1(msSince(tBM25))

	// Load chunk metadata for BM25 hits (or full vector search when model server is up).
	rowsByChunk := make(map[string]vault.Chunk, len(bm25Hits))

	// 2. Optional remote /embed vector search with graceful instant FTS5 fallback.
	var vecScored []vault.ScoredChunk
	mc := p.modelClient()
	if mc != nil && mc.Enabled() {
		tVec := time.Now()
		qVec, embErr := mc.EmbedQuery(ctx, manifest.Model, query)
		if embErr == nil && len(qVec) > 0 {
			vs, vErr := vStore.VectorSearchChunks(ctx, qVec, pool, cf)
			if vErr == nil {
				vecScored = vs
				for _, sc := range vs {
					rowsByChunk[sc.Chunk.ChunkID] = sc.Chunk
				}
			}
		} else if embErr != nil {
			warnings = append(warnings, "模型服务暂不可用，已自动回退到 FTS5 检索")
		}
		timings["vector_ms"] = round1(msSince(tVec))
	}

	// Fetch missing chunk metadata for BM25 hits without decoding vectors.
	var missingIDs []string
	for _, h := range bm25Hits {
		if _, ok := rowsByChunk[h.ChunkID]; !ok {
			missingIDs = append(missingIDs, h.ChunkID)
		}
	}
	if len(missingIDs) > 0 {
		loaded, loadErr := loadChunkMetaByIDs(ctx, vStore, missingIDs)
		if loadErr != nil {
			return nil, &SearchError{
				Code:    "retrieval_failed",
				Message: fmt.Sprintf("读取索引分块失败：%v", loadErr),
			}
		}
		for cid, c := range loaded {
			rowsByChunk[cid] = c
		}
	}

	// Collapse chunk rankings into entry rankings and fuse with RRF.
	lists := make(map[string][]string)
	bestChunk := make(map[string]string)
	sims := make(map[string]float64)

	bm25Order, bm25Best := collapseEntryChunks(bm25ChunkIDs(bm25Hits), rowsByChunk, deletedSet)
	lists["bm25"] = bm25Order
	for eid, cid := range bm25Best {
		bestChunk[eid] = cid
	}

	if len(vecScored) > 0 {
		vecIDs := make([]string, 0, len(vecScored))
		for _, sc := range vecScored {
			vecIDs = append(vecIDs, sc.Chunk.ChunkID)
			if _, exists := sims[sc.Chunk.ChunkID]; !exists {
				sims[sc.Chunk.ChunkID] = sc.Score
			}
		}
		vecOrder, vecBest := collapseEntryChunks(vecIDs, rowsByChunk, deletedSet)
		lists["vector"] = vecOrder
		for eid, cid := range vecBest {
			if _, exists := bestChunk[eid]; !exists {
				bestChunk[eid] = cid
			}
		}
	}

	fused := rrfFuse(lists)

	// 3. Optional remote /rerank.
	if rerank && len(fused) > 0 && mc != nil && mc.Enabled() {
		tRerank := time.Now()
		n := len(fused)
		if n > rerankPoolSize {
			n = rerankPoolSize
		}
		rerankSlice := fused[:n]
		passages := make([]string, n)
		for i, pair := range rerankSlice {
			c := rowsByChunk[bestChunk[pair.entryID]]
			passages[i] = formatRerankPassage(c.Title, c.Heading, c.Body)
		}
		scores, rrErr := mc.Rerank(ctx, "", query, passages, 512)
		if rrErr == nil && len(scores) == n {
			rescored := make([]rankedEntry, n)
			for i, pair := range rerankSlice {
				rescored[i] = rankedEntry{entryID: pair.entryID, score: scores[i]}
			}
			sort.SliceStable(rescored, func(i, j int) bool {
				return rescored[i].score > rescored[j].score
			})
			fused = rescored
		} else if rrErr != nil {
			warnings = append(warnings, "远端重排服务不可用，已自动回退到融合排序")
		}
		timings["rerank_ms"] = round1(msSince(tRerank))
	} else if rerank && (mc == nil || !mc.Enabled()) {
		warnings = append(warnings, "未配置模型服务，已自动回退到 BM25 排序")
	}

	if len(fused) > topK {
		fused = fused[:topK]
	}

	hits := make([]SearchHit, 0, len(fused))
	for _, pair := range fused {
		cid := bestChunk[pair.entryID]
		c, ok := rowsByChunk[cid]
		if !ok {
			continue
		}
		var confPtr *float64
		if c.Confidence >= 0 {
			v := c.Confidence
			confPtr = &v
		}
		var simPtr *float64
		if sim, ok := sims[cid]; ok {
			v := round4(sim)
			simPtr = &v
		}
		ranks := make(map[string]int, len(lists))
		for listName, order := range lists {
			for idx, id := range order {
				if id == pair.entryID {
					ranks[listName] = idx + 1
					break
				}
			}
		}
		domain := c.Domain
		if domain == nil {
			domain = []string{}
		}
		hits = append(hits, SearchHit{
			EntryID:    pair.entryID,
			Title:      c.Title,
			Path:       c.Path,
			Heading:    c.Heading,
			Snippet:    sliceRunes(c.Body, 240),
			Type:       c.Type,
			Domain:     domain,
			Score:      pair.score,
			Ranks:      ranks,
			Kind:       "entry",
			Similarity: simPtr,
			Status:     c.Status,
			Confidence: confPtr,
			Scope:      c.Scope,
			SourceDate: c.SourceDate,
		})
	}

	timings["total_ms"] = round1(msSince(t0))
	return &SearchResult{
		Hits:     hits,
		Warnings: warnings,
		Timings:  timings,
	}, nil
}

func (p *Plane) searchArtifactIndex(
	ctx context.Context,
	vStore *vault.Store,
	manifest *indexManifest,
	query string,
	topK int,
	rerank bool,
	warnings []string,
	timings map[string]float64,
	t0 time.Time,
) (*SearchResult, error) {
	count, err := vStore.CountArtifacts(ctx)
	if err != nil || count == 0 {
		return nil, &SearchError{
			Code:    "index_missing",
			Message: "索引里还没有工件",
			Hint:    "先运行 kg plane collect artifacts，再 kg index update",
		}
	}

	pool := searchPoolSize
	if topK > pool {
		pool = topK
	}

	tBM25 := time.Now()
	tokens := core.Tokenize(query)
	bm25Hits, err := vStore.BM25Artifacts(ctx, tokens, pool)
	if err != nil {
		return nil, &SearchError{
			Code:    "retrieval_failed",
			Message: fmt.Sprintf("工件 BM25 检索失败：%v", err),
		}
	}
	timings["bm25_ms"] = round1(msSince(tBM25))

	allArts, err := vStore.LoadArtifactsWithVectors(ctx)
	if err != nil {
		return nil, &SearchError{
			Code:    "retrieval_failed",
			Message: fmt.Sprintf("读取工件索引失败：%v", err),
		}
	}
	byChunk := make(map[string]vault.ArtifactChunk, len(allArts))
	for _, a := range allArts {
		byChunk[a.ChunkID] = a
	}

	lists := make(map[string][]string)
	bestChunk := make(map[string]string)
	sims := make(map[string]float64)

	bm25Order, bm25Best := collapseArtifactChunks(bm25ChunkIDs(bm25Hits), byChunk)
	lists["bm25"] = bm25Order
	for eid, cid := range bm25Best {
		bestChunk[eid] = cid
	}

	mc := p.modelClient()
	if mc != nil && mc.Enabled() {
		tVec := time.Now()
		if qVec, embErr := mc.EmbedQuery(ctx, manifest.Model, query); embErr == nil && len(qVec) > 0 {
			qNorm := core.Normalize(qVec)
			type artScore struct {
				chunkID string
				score   float64
			}
			var scored []artScore
			for _, a := range allArts {
				if len(a.Vector) != len(qNorm) {
					continue
				}
				sim := core.CosineSimilarity(qNorm, a.Vector)
				scored = append(scored, artScore{chunkID: a.ChunkID, score: sim})
			}
			sort.SliceStable(scored, func(i, j int) bool {
				return scored[i].score > scored[j].score
			})
			vecIDs := make([]string, 0, len(scored))
			for _, s := range scored {
				vecIDs = append(vecIDs, s.chunkID)
				sims[s.chunkID] = s.score
			}
			vecOrder, vecBest := collapseArtifactChunks(vecIDs, byChunk)
			lists["vector"] = vecOrder
			for eid, cid := range vecBest {
				if _, exists := bestChunk[eid]; !exists {
					bestChunk[eid] = cid
				}
			}
		}
		timings["vector_ms"] = round1(msSince(tVec))
	}

	fused := rrfFuse(lists)
	if rerank && len(fused) > 0 && mc != nil && mc.Enabled() {
		tRerank := time.Now()
		n := len(fused)
		if n > rerankPoolSize {
			n = rerankPoolSize
		}
		rerankSlice := fused[:n]
		passages := make([]string, n)
		for i, pair := range rerankSlice {
			a := byChunk[bestChunk[pair.entryID]]
			passages[i] = formatRerankPassage(a.Title, a.Heading, a.Body)
		}
		if scores, rrErr := mc.Rerank(ctx, "", query, passages, 512); rrErr == nil && len(scores) == n {
			rescored := make([]rankedEntry, n)
			for i, pair := range rerankSlice {
				rescored[i] = rankedEntry{entryID: pair.entryID, score: scores[i]}
			}
			sort.SliceStable(rescored, func(i, j int) bool {
				return rescored[i].score > rescored[j].score
			})
			fused = rescored
		}
		timings["rerank_ms"] = round1(msSince(tRerank))
	}

	if len(fused) > topK {
		fused = fused[:topK]
	}

	hits := make([]SearchHit, 0, len(fused))
	for _, pair := range fused {
		cid := bestChunk[pair.entryID]
		a, ok := byChunk[cid]
		if !ok {
			continue
		}
		var simPtr *float64
		if sim, ok := sims[cid]; ok {
			v := round4(sim)
			simPtr = &v
		}
		ranks := make(map[string]int, len(lists))
		for listName, order := range lists {
			for idx, id := range order {
				if id == pair.entryID {
					ranks[listName] = idx + 1
					break
				}
			}
		}
		hits = append(hits, SearchHit{
			EntryID:    pair.entryID,
			Title:      a.Title,
			Path:       a.Path,
			Heading:    a.Heading,
			Snippet:    sliceRunes(a.Body, 240),
			Type:       "artifact",
			Domain:     []string{},
			Score:      pair.score,
			Ranks:      ranks,
			Kind:       "artifact",
			URL:        a.URL,
			Project:    a.Project,
			Sensitive:  a.Sensitive,
			Similarity: simPtr,
		})
	}

	timings["total_ms"] = round1(msSince(t0))
	return &SearchResult{
		Hits:     hits,
		Warnings: warnings,
		Timings:  timings,
	}, nil
}

func loadChunkMetaByIDs(ctx context.Context, vStore *vault.Store, chunkIDs []string) (map[string]vault.Chunk, error) {
	out := make(map[string]vault.Chunk, len(chunkIDs))
	if len(chunkIDs) == 0 {
		return out, nil
	}
	db := vStore.DB()
	for i := 0; i < len(chunkIDs); i += 200 {
		end := i + 200
		if end > len(chunkIDs) {
			end = len(chunkIDs)
		}
		batch := chunkIDs[i:end]
		ph := strings.Repeat("?,", len(batch))
		ph = ph[:len(ph)-1]
		args := make([]any, len(batch))
		for idx, id := range batch {
			args[idx] = id
		}
		rows, err := db.QueryContext(ctx, `
			SELECT chunk_id, entry_id, path, title, heading, type, domain, status,
			       confidence, scope, supersedes, source_date, board_dir, body
			FROM chunks
			WHERE chunk_id IN (`+ph+`)
		`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var (
				c         vault.Chunk
				rawDomain string
			)
			if err := rows.Scan(
				&c.ChunkID, &c.EntryID, &c.Path, &c.Title, &c.Heading, &c.Type,
				&rawDomain, &c.Status, &c.Confidence, &c.Scope, &c.Supersedes,
				&c.SourceDate, &c.BoardDir, &c.Body,
			); err != nil {
				_ = rows.Close()
				return nil, err
			}
			c.Domain = parseDomainJSON(rawDomain)
			if c.Scope == "" {
				c.Scope = "personal"
			}
			if c.BoardDir == "" {
				c.BoardDir, _, _ = strings.Cut(c.Path, "/")
			}
			out[c.ChunkID] = c
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}
	return out, nil
}

func parseDomainJSON(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return []string{}
	}
	var list []string
	if err := json.Unmarshal([]byte(trimmed), &list); err == nil {
		if list == nil {
			return []string{}
		}
		return list
	}
	var single string
	if err := json.Unmarshal([]byte(trimmed), &single); err == nil && single != "" {
		return []string{single}
	}
	return []string{trimmed}
}

func bm25ChunkIDs(hits []vault.BM25Hit) []string {
	ids := make([]string, len(hits))
	for i, h := range hits {
		ids[i] = h.ChunkID
	}
	return ids
}

func collapseEntryChunks(
	chunkIDs []string,
	rows map[string]vault.Chunk,
	deleted map[string]struct{},
) ([]string, map[string]string) {
	var order []string
	best := make(map[string]string)
	for _, cid := range chunkIDs {
		c, ok := rows[cid]
		if !ok {
			continue
		}
		if _, gone := deleted[c.Path]; gone {
			continue
		}
		if _, seen := best[c.EntryID]; !seen {
			best[c.EntryID] = cid
			order = append(order, c.EntryID)
		}
	}
	return order, best
}

func collapseArtifactChunks(
	chunkIDs []string,
	rows map[string]vault.ArtifactChunk,
) ([]string, map[string]string) {
	var order []string
	best := make(map[string]string)
	for _, cid := range chunkIDs {
		a, ok := rows[cid]
		if !ok {
			continue
		}
		if _, seen := best[a.EntryID]; !seen {
			best[a.EntryID] = cid
			order = append(order, a.EntryID)
		}
	}
	return order, best
}

type rankedEntry struct {
	entryID string
	score   float64
}

func rrfFuse(lists map[string][]string) []rankedEntry {
	scores := make(map[string]float64)
	firstOrder := make(map[string]int)
	seq := 0
	for _, listName := range []string{"bm25", "vector"} {
		order, ok := lists[listName]
		if !ok {
			continue
		}
		for idx, eid := range order {
			scores[eid] += 1.0 / float64(rrfK+idx+1)
			if _, seen := firstOrder[eid]; !seen {
				firstOrder[eid] = seq
				seq++
			}
		}
	}
	out := make([]rankedEntry, 0, len(scores))
	for eid, score := range scores {
		out = append(out, rankedEntry{entryID: eid, score: score})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].score != out[j].score {
			return out[i].score > out[j].score
		}
		return firstOrder[out[i].entryID] < firstOrder[out[j].entryID]
	})
	return out
}

func formatRerankPassage(title, heading, body string) string {
	head := title
	if heading != "" {
		head += "\n" + heading
	}
	return sliceRunes(head+"\n"+body, 1500)
}

func msSince(t time.Time) float64 {
	return float64(time.Since(t).Microseconds()) / 1000.0
}

func round1(v float64) float64 {
	return math.Round(v*10) / 10
}

func round4(v float64) float64 {
	return math.Round(v*10000) / 10000
}

func sliceRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes])
}
