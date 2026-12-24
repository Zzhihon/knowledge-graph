package retrieval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	"github.com/Zzhihon/knowledge-graph/go/internal/store/vault"
)

const (
	RRFK               = 60
	DefaultPool        = 50
	RerankPool         = 30
	StaleAfterSeconds  = 36 * 3600
	ArtifactWordSim    = 0.42
	ArtifactMinSim     = 0.55
	ArtifactVectorPool = 400
)

// SearchOptions specifies query, mode, and v2 pre-filters.
type SearchOptions struct {
	Query           string
	TopK            int
	Mode            string // "hybrid" (default) | "bm25" | "vector"
	Rerank          bool
	Kinds           []string // "entry" (default), "artifact", or "all"
	Domains         []string
	Types           []string
	Dirs            []string
	Scope           string
	Statuses        []string
	MinConfidence   *float64
	IncludeInactive bool
	StrictFresh     bool
}

// Hit mirrors kg/retrieval/search.py::Hit.to_dict() JSON contract.
type Hit struct {
	ID         string         `json:"id"`
	Title      string         `json:"title"`
	FilePath   string         `json:"file_path"`
	Heading    string         `json:"heading"`
	Snippet    string         `json:"snippet"`
	Type       string         `json:"type"`
	Domain     string         `json:"domain"`
	Domains    []string       `json:"-"`
	Score      float64        `json:"score"`
	Ranks      map[string]int `json:"ranks"`
	Kind       string         `json:"kind"`
	Status     string         `json:"status"`
	Confidence *float64       `json:"confidence"`
	Scope      string         `json:"scope"`
	SourceDate string         `json:"source_date"`
	URL        string         `json:"url,omitempty"`
	LocalFile  string         `json:"local_file,omitempty"`
	Project    string         `json:"project,omitempty"`
	Sensitive  *bool          `json:"sensitive,omitempty"`
	Similarity *float64       `json:"-"`
}

// SearchResult bundles ranked hits, freshness/fallback warnings, and stage timings.
type SearchResult struct {
	Hits     []Hit              `json:"hits"`
	Warnings []string           `json:"warnings"`
	Timings  map[string]float64 `json:"timings"`
}

// Searcher executes hybrid (FTS5 BM25 + float32 cosine via ModelClient + RRF + optional rerank)
// searches over a read-only `vault.db` handle.
type Searcher struct {
	VaultRoot   string
	Indexer     *Indexer
	ModelClient *ModelClient
	Store       *vault.Store // optional shared RO pool; if nil, opens read-only per search
	EmbedModel  string
	RerankModel string
}

// NewSearcher builds a Searcher backed by vaultRoot and an optional shared read-only vault.Store.
func NewSearcher(vaultRoot string, roStore *vault.Store, client *ModelClient) *Searcher {
	if client == nil {
		client = NewModelClient(ModelClientOptions{BaseURL: ModelServerURL(vaultRoot)})
	}
	ix := NewIndexer(vaultRoot, client)
	embedModel := EffectiveEmbedModel()
	if m, err := ix.Manifest(); err == nil && m != nil {
		if m.Model != "" {
			embedModel = m.Model
		}
		if len(m.Terms) > 0 {
			core.AddTerms(m.Terms)
		}
	}
	return &Searcher{
		VaultRoot:   vaultRoot,
		Indexer:     ix,
		ModelClient: client,
		Store:       roStore,
		EmbedModel:  embedModel,
		RerankModel: EffectiveRerankModel(),
	}
}

type chunkRow struct {
	chunkID    string
	entryID    string
	path       string
	title      string
	heading    string
	typ        string
	domain     []string
	status     string
	confidence float64
	scope      string
	sourceDate string
	boardDir   string
	body       string
	kind       string // "entry" | "artifact"
	url        string
	project    string
	sensitive  bool
	vector     []float32
}

type rankedChunk struct {
	chunkID string
	score   float64
}

// Search executes hybrid/bm25/vector retrieval over vault.db.
// When the remote model server is offline in hybrid mode, it degrades seamlessly
// to instant FTS5 BM25 with a warning (never blocking).
func (s *Searcher) Search(ctx context.Context, opts SearchOptions) (*SearchResult, error) {
	t0 := time.Now()
	timings := make(map[string]float64)

	mode := strings.ToLower(strings.TrimSpace(opts.Mode))
	if mode == "" {
		mode = "hybrid"
	}
	if mode != "hybrid" && mode != "bm25" && mode != "vector" {
		return nil, fmt.Errorf("invalid search mode %q", opts.Mode)
	}
	topK := opts.TopK
	if topK <= 0 {
		topK = 10
	}

	store := s.Store
	var openedLocal bool
	if store == nil {
		var err error
		store, err = vault.OpenReadOnly(ctx, s.Indexer.DBPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("%w（运行 kg index rebuild）", ErrIndexMissing)
			}
			return nil, err
		}
		openedLocal = true
		defer store.Close()
	}
	_ = openedLocal

	if !store.Schema().HasChunks {
		return nil, fmt.Errorf("%w（chunks 表不存在，运行 kg index rebuild）", ErrIndexMissing)
	}

	kinds, err := parseKinds(opts.Kinds)
	if err != nil {
		return nil, err
	}
	wantEntry := hasKind(kinds, "entry")
	wantArtifact := hasKind(kinds, "artifact")

	var warnings []string
	var deletedPaths map[string]struct{}
	var modifiedPaths map[string]struct{}

	tFresh := time.Now()
	if m, mErr := s.Indexer.Manifest(); mErr == nil && m != nil {
		if m.Model != "" {
			s.EmbedModel = m.Model
		}
		if len(m.Terms) > 0 {
			core.AddTerms(m.Terms)
		}
		if pend, pErr := s.Indexer.Pending(nil); pErr == nil && pend.Count() > 0 {
			msg := fmt.Sprintf("索引落后：新增 %d、修改 %d、删除 %d 个文件还没进索引",
				len(pend.Added), len(pend.Modified), len(pend.Deleted))
			if opts.StrictFresh {
				oldest := oldestMtime(s.VaultRoot, append(append([]string{}, pend.Added...), pend.Modified...))
				if !oldest.IsZero() && time.Since(oldest).Seconds() > StaleAfterSeconds {
					return nil, fmt.Errorf("%w：%s（运行 kg index update）", ErrIndexStale, msg)
				}
			}
			warnings = append(warnings, msg+"（运行 kg index update）")
			deletedPaths = toSet(pend.Deleted)
			modifiedPaths = toSet(pend.Modified)
		}
	}
	if staleWarn := indexStaleWarning(s.Indexer.StatusPath); staleWarn != "" {
		warnings = append(warnings, staleWarn)
	}
	timings["fresh_ms"] = round1(float64(time.Since(tFresh).Microseconds()) / 1000.0)

	// Load candidate chunk metadata + vectors from read-only SQLite store.
	rowsByID := make(map[string]chunkRow)
	var entryRows []chunkRow
	if wantEntry {
		chunks, loadErr := store.LoadChunksWithVectors(ctx)
		if loadErr != nil {
			return nil, loadErr
		}
		if len(chunks) == 0 && !wantArtifact {
			return nil, fmt.Errorf("%w（索引为空，运行 kg index rebuild）", ErrIndexMissing)
		}
		entryRows = make([]chunkRow, 0, len(chunks))
		for _, c := range chunks {
			cr := chunkRow{
				chunkID:    c.ChunkID,
				entryID:    c.EntryID,
				path:       c.Path,
				title:      c.Title,
				heading:    c.Heading,
				typ:        c.Type,
				domain:     c.Domain,
				status:     c.Status,
				confidence: c.Confidence,
				scope:      c.Scope,
				sourceDate: c.SourceDate,
				boardDir:   c.BoardDir,
				body:       c.Body,
				kind:       "entry",
				vector:     c.Vector,
			}
			rowsByID[cr.chunkID] = cr
			entryRows = append(entryRows, cr)
		}
	}

	var artRows []chunkRow
	if wantArtifact {
		arts, loadErr := store.LoadArtifactsWithVectors(ctx)
		if loadErr != nil {
			return nil, loadErr
		}
		if len(arts) == 0 && !wantEntry {
			return nil, fmt.Errorf("%w（索引里还没有工件）", ErrIndexMissing)
		}
		artRows = make([]chunkRow, 0, len(arts))
		for _, a := range arts {
			cr := chunkRow{
				chunkID:    a.ChunkID,
				entryID:    a.EntryID,
				path:       a.Path,
				title:      a.Title,
				heading:    a.Heading,
				typ:        a.Type,
				status:     "",
				confidence: -1,
				scope:      "personal",
				body:       a.Body,
				kind:       "artifact",
				url:        a.URL,
				project:    a.Project,
				sensitive:  a.Sensitive,
				vector:     a.Vector,
			}
			rowsByID[cr.chunkID] = cr
			artRows = append(artRows, cr)
		}
	}

	spec := compileFilter(opts)
	pool := DefaultPool
	if topK > pool {
		pool = topK
	}

	lists := make(map[string][]string)
	bestChunk := make(map[string]string)
	sims := make(map[string]float64)

	// 1. BM25 list (SQLite FTS5).
	if mode == "hybrid" || mode == "bm25" {
		tBM := time.Now()
		toks := core.Tokenize(opts.Query)
		var scored []rankedChunk
		if len(toks) > 0 {
			if wantEntry {
				cf := vault.ChunkFilter{
					BoardDirs:       opts.Dirs,
					Scope:           strings.ToLower(strings.TrimSpace(opts.Scope)),
					IncludeInactive: opts.IncludeInactive || len(opts.Statuses) > 0,
				}
				if len(opts.Types) == 1 {
					cf.Type = strings.ToLower(strings.TrimSpace(opts.Types[0]))
				}
				// Over-fetch slightly when client-side multi-value filters apply.
				fetchN := pool * 3
				if fetchN < 150 {
					fetchN = 150
				}
				bmHits, bmErr := store.BM25Chunks(ctx, toks, fetchN, cf)
				if bmErr == nil {
					for _, h := range bmHits {
						if r, ok := rowsByID[h.ChunkID]; ok && matchRow(r, spec, deletedPaths) {
							scored = append(scored, rankedChunk{chunkID: h.ChunkID, score: h.Score})
						}
					}
				}
			}
			if wantArtifact && len(artRows) > 0 && artifactAllowed(spec) {
				bmHits, bmErr := store.BM25Artifacts(ctx, toks, pool)
				if bmErr == nil {
					for _, h := range bmHits {
						if r, ok := rowsByID[h.ChunkID]; ok && matchRow(r, spec, deletedPaths) {
							scored = append(scored, rankedChunk{chunkID: h.ChunkID, score: h.Score})
						}
					}
				}
			}
		}
		sort.SliceStable(scored, func(i, j int) bool {
			return scored[i].score > scored[j].score
		})
		if len(scored) > pool {
			scored = scored[:pool]
		}
		order, top := collapseChunks(scored, rowsByID)
		lists["bm25"] = order
		for eid, cid := range top {
			if _, exists := bestChunk[eid]; !exists {
				bestChunk[eid] = cid
			}
		}
		timings["bm25_ms"] = round1(float64(time.Since(tBM).Microseconds()) / 1000.0)
	}

	// 2. Vector list (remote `/embed` -> exact float32 cosine similarity).
	if mode == "hybrid" || mode == "vector" {
		tVec := time.Now()
		var qVec []float32
		var vecErr error
		if s.ModelClient != nil && s.ModelClient.IsAvailable() {
			qVec, vecErr = s.ModelClient.EmbedQuery(ctx, s.EmbedModel, opts.Query)
		} else {
			vecErr = ErrCircuitOpen
			if s.ModelClient == nil || !s.ModelClient.IsConfigured() {
				vecErr = ErrModelServerUnconfigured
			}
		}
		if vecErr != nil {
			if mode == "vector" {
				return nil, fmt.Errorf("向量检索失败（模型服务不可用）：%w", vecErr)
			}
			// Graceful fallback in hybrid mode: rely on instant FTS5 BM25.
			warnings = append(warnings, "模型服务不可用，已降级为 FTS5 BM25 检索")
		} else if len(qVec) > 0 {
			var scored []rankedChunk
			if wantEntry {
				scored = append(scored, scoreVectorRows(entryRows, qVec, pool, spec, deletedPaths)...)
			}
			if wantArtifact && len(artRows) > 0 && artifactAllowed(spec) {
				artLimit := ArtifactVectorPool
				if pool > artLimit {
					artLimit = pool
				}
				scored = append(scored, scoreVectorRows(artRows, qVec, artLimit, spec, deletedPaths)...)
			}
			if wantEntry && wantArtifact {
				sort.SliceStable(scored, func(i, j int) bool {
					return scored[i].score > scored[j].score
				})
				if len(scored) > pool {
					scored = scored[:pool]
				}
			}
			for _, sc := range scored {
				if _, ok := sims[sc.chunkID]; !ok {
					sims[sc.chunkID] = sc.score
				}
			}
			order, top := collapseChunks(scored, rowsByID)
			lists["vector"] = order
			for eid, cid := range top {
				if _, exists := bestChunk[eid]; !exists {
					bestChunk[eid] = cid
				}
			}
		}
		timings["vector_ms"] = round1(float64(time.Since(tVec).Microseconds()) / 1000.0)
	}

	// 3. RRF fusion across active ranked lists.
	type entryScore struct {
		entryID string
		score   float64
	}
	var fused []entryScore
	if len(lists) > 1 {
		scoreMap := make(map[string]float64)
		for _, ranked := range lists {
			for idx, eid := range ranked {
				scoreMap[eid] += 1.0 / float64(RRFK+idx+1)
			}
		}
		fused = make([]entryScore, 0, len(scoreMap))
		for eid, sc := range scoreMap {
			fused = append(fused, entryScore{entryID: eid, score: sc})
		}
		sort.SliceStable(fused, func(i, j int) bool {
			if fused[i].score != fused[j].score {
				return fused[i].score > fused[j].score
			}
			return fused[i].entryID < fused[j].entryID
		})
	} else {
		for _, ranked := range lists {
			fused = make([]entryScore, 0, len(ranked))
			for idx, eid := range ranked {
				fused = append(fused, entryScore{entryID: eid, score: 1.0 / float64(RRFK+idx+1)})
			}
		}
	}

	// 4. Validate modified on-disk files before rerank/return.
	effectiveRows := make(map[string]chunkRow, len(fused))
	validated := make([]entryScore, 0, len(fused))
	for _, item := range fused {
		cid := bestChunk[item.entryID]
		row := rowsByID[cid]
		if row.kind == "entry" {
			if _, isDel := deletedPaths[row.path]; isDel {
				continue
			}
			if _, isMod := modifiedPaths[row.path]; isMod {
				live, lErr := LoadEntry(s.VaultRoot, row.path)
				if lErr != nil || live == nil {
					continue
				}
				row.typ = live.Type
				row.domain = live.Domain
				row.status = live.Status
				if live.Confidence != nil {
					row.confidence = *live.Confidence
				} else {
					row.confidence = -1
				}
				row.scope = live.Scope
				row.sourceDate = live.SourceDate
				row.boardDir = live.BoardDir
			}
		}
		if !matchRow(row, spec, deletedPaths) {
			continue
		}
		effectiveRows[item.entryID] = row
		validated = append(validated, item)
	}
	fused = validated

	// 5. Optional remote cross-encoder rerank (skips gracefully if offline).
	if opts.Rerank && len(fused) > 0 && s.ModelClient != nil && s.ModelClient.IsAvailable() {
		tRR := time.Now()
		poolN := len(fused)
		if poolN > RerankPool {
			poolN = RerankPool
		}
		rerankSlice := fused[:poolN]
		passages := make([]string, poolN)
		for i, item := range rerankSlice {
			row := effectiveRows[item.entryID]
			head := row.title
			if row.heading != "" {
				head += "\n" + row.heading
			}
			passages[i] = truncateRunes(head+"\n"+row.body, 1500)
		}
		scores, rrErr := s.ModelClient.Rerank(ctx, s.RerankModel, opts.Query, passages, defaultRerankMaxTokens)
		if rrErr == nil && len(scores) == poolN {
			for i := range rerankSlice {
				rerankSlice[i].score = scores[i]
			}
			sort.SliceStable(rerankSlice, func(i, j int) bool {
				return rerankSlice[i].score > rerankSlice[j].score
			})
			fused = rerankSlice
		} else if rrErr != nil {
			warnings = append(warnings, "重排服务不可用，保留 RRF 融合排序")
		}
		timings["rerank_ms"] = round1(float64(time.Since(tRR).Microseconds()) / 1000.0)
	}

	if len(fused) > topK {
		fused = fused[:topK]
	}

	hits := make([]Hit, 0, len(fused))
	for _, item := range fused {
		row := effectiveRows[item.entryID]
		var confPtr *float64
		if row.confidence >= 0 {
			c := row.confidence
			confPtr = &c
		}
		ranks := make(map[string]int)
		for name, lst := range lists {
			for idx, eid := range lst {
				if eid == item.entryID {
					ranks[name] = idx + 1
					break
				}
			}
		}
		hit := Hit{
			ID:         item.entryID,
			Title:      row.title,
			FilePath:   row.path,
			Heading:    row.heading,
			Snippet:    truncateRunes(row.body, 240),
			Type:       row.typ,
			Domain:     strings.Join(row.domain, ", "),
			Domains:    row.domain,
			Score:      round4(item.score),
			Ranks:      ranks,
			Kind:       row.kind,
			Status:     row.status,
			Confidence: confPtr,
			Scope:      row.scope,
			SourceDate: row.sourceDate,
		}
		if sim, ok := sims[bestChunk[item.entryID]]; ok {
			sv := round4(sim)
			hit.Similarity = &sv
		}
		if row.kind == "artifact" {
			hit.URL = row.url
			hit.LocalFile = row.path
			hit.Project = row.project
			sens := row.sensitive
			hit.Sensitive = &sens
		}
		hits = append(hits, hit)
	}

	timings["total_ms"] = round1(float64(time.Since(t0).Microseconds()) / 1000.0)
	if warnings == nil {
		warnings = []string{}
	}
	return &SearchResult{
		Hits:     hits,
		Warnings: warnings,
		Timings:  timings,
	}, nil
}

// ArtifactText returns the indexed (masked) body of an artifact concatenated in chunk order.
func (s *Searcher) ArtifactText(ctx context.Context, artifactID string, limit int) string {
	if limit <= 0 {
		limit = 6000
	}
	store := s.Store
	if store == nil {
		var err error
		store, err = vault.OpenReadOnly(ctx, s.Indexer.DBPath)
		if err != nil {
			return ""
		}
		defer store.Close()
	}
	arts, err := store.LoadArtifactsWithVectors(ctx)
	if err != nil {
		return ""
	}
	type part struct {
		idx  int
		body string
	}
	var parts []part
	for _, a := range arts {
		if a.EntryID != artifactID {
			continue
		}
		idx := 0
		if pos := strings.LastIndexByte(a.ChunkID, '#'); pos >= 0 {
			idx, _ = strconv.Atoi(a.ChunkID[pos+1:])
		}
		parts = append(parts, part{idx: idx, body: a.Body})
	}
	sort.Slice(parts, func(i, j int) bool { return parts[i].idx < parts[j].idx })
	bodies := make([]string, len(parts))
	for i, p := range parts {
		bodies[i] = p.body
	}
	return truncateRunes(strings.Join(bodies, "\n\n"), limit)
}

// IsRelevantArtifact applies the calibrated cosine similarity thresholds from kg/retrieval/search.py::relevant.
func IsRelevantArtifact(h Hit) bool {
	if h.Similarity == nil {
		return false
	}
	if _, hasBM25 := h.Ranks["bm25"]; hasBM25 {
		return *h.Similarity >= ArtifactWordSim
	}
	return *h.Similarity >= ArtifactMinSim
}

// ── Filtering & Helpers ───────────────────────────────────────────────────────

type filterSpec struct {
	domains         map[string]struct{}
	types           map[string]struct{}
	dirs            map[string]struct{}
	scope           string
	statuses        map[string]struct{}
	hasStatuses     bool
	minConfidence   *float64
	includeInactive bool
}

func compileFilter(opts SearchOptions) filterSpec {
	spec := filterSpec{
		scope:           strings.ToLower(strings.TrimSpace(opts.Scope)),
		minConfidence:   opts.MinConfidence,
		includeInactive: opts.IncludeInactive,
	}
	if len(opts.Domains) > 0 {
		spec.domains = lowerSet(opts.Domains)
	}
	if len(opts.Types) > 0 {
		spec.types = lowerSet(opts.Types)
	}
	if len(opts.Dirs) > 0 {
		spec.dirs = toSet(opts.Dirs)
	}
	if len(opts.Statuses) > 0 {
		spec.hasStatuses = true
		spec.statuses = make(map[string]struct{}, len(opts.Statuses))
		for _, st := range opts.Statuses {
			spec.statuses[strings.ToLower(strings.TrimSpace(st))] = struct{}{}
		}
	}
	return spec
}

func artifactAllowed(spec filterSpec) bool {
	if len(spec.domains) > 0 || len(spec.dirs) > 0 {
		return false
	}
	if spec.minConfidence != nil && *spec.minConfidence > -1.0 {
		return false
	}
	if len(spec.types) > 0 {
		if _, ok := spec.types["artifact"]; !ok {
			return false
		}
	}
	if spec.scope != "" && spec.scope != "personal" {
		return false
	}
	if spec.hasStatuses {
		if _, ok := spec.statuses[""]; !ok {
			return false
		}
	}
	return true
}

func matchRow(r chunkRow, spec filterSpec, deleted map[string]struct{}) bool {
	if r.kind == "entry" {
		if _, del := deleted[r.path]; del {
			return false
		}
	}
	status := strings.ToLower(strings.TrimSpace(r.status))
	if spec.hasStatuses {
		if _, ok := spec.statuses[status]; !ok {
			return false
		}
	} else if !spec.includeInactive && (status == "superseded" || status == "outdated") {
		return false
	}

	if spec.scope != "" {
		scope := strings.ToLower(strings.TrimSpace(r.scope))
		if scope == "" {
			scope = "personal"
		}
		if scope != spec.scope {
			return false
		}
	}

	if len(spec.dirs) > 0 {
		if r.kind == "artifact" {
			return false
		}
		bd := r.boardDir
		if bd == "" {
			bd, _, _ = strings.Cut(r.path, "/")
		}
		if _, ok := spec.dirs[bd]; !ok {
			return false
		}
	}

	if spec.minConfidence != nil {
		if r.confidence < *spec.minConfidence {
			return false
		}
	}

	if len(spec.domains) > 0 {
		matched := false
		for _, d := range r.domain {
			if _, ok := spec.domains[strings.ToLower(strings.TrimSpace(d))]; ok {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}

	if len(spec.types) > 0 {
		if _, ok := spec.types[strings.ToLower(strings.TrimSpace(r.typ))]; !ok {
			return false
		}
	}
	return true
}

func scoreVectorRows(rows []chunkRow, qNorm []float32, n int, spec filterSpec, deleted map[string]struct{}) []rankedChunk {
	if len(rows) == 0 || len(qNorm) == 0 || n <= 0 {
		return nil
	}
	scored := make([]rankedChunk, 0, len(rows))
	for _, r := range rows {
		if !matchRow(r, spec, deleted) {
			continue
		}
		if len(r.vector) != len(qNorm) {
			continue
		}
		sim := core.CosineSimilarity(qNorm, r.vector)
		if math.IsNaN(sim) || math.IsInf(sim, 0) {
			continue
		}
		scored = append(scored, rankedChunk{chunkID: r.chunkID, score: sim})
	}
	sort.SliceStable(scored, func(i, j int) bool {
		if scored[i].score != scored[j].score {
			return scored[i].score > scored[j].score
		}
		return scored[i].chunkID < scored[j].chunkID
	})
	if len(scored) > n {
		scored = scored[:n]
	}
	return scored
}

func collapseChunks(scored []rankedChunk, rowsByID map[string]chunkRow) ([]string, map[string]string) {
	var order []string
	best := make(map[string]string)
	for _, sc := range scored {
		row, ok := rowsByID[sc.chunkID]
		if !ok {
			continue
		}
		if _, seen := best[row.entryID]; !seen {
			best[row.entryID] = sc.chunkID
			order = append(order, row.entryID)
		}
	}
	return order, best
}

func parseKinds(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return []string{"entry"}, nil
	}
	seen := make(map[string]struct{})
	var out []string
	for _, item := range raw {
		for _, part := range strings.Split(item, ",") {
			k := strings.ToLower(strings.TrimSpace(part))
			if k == "" {
				continue
			}
			if k == "all" || k == "*" {
				return []string{"entry", "artifact"}, nil
			}
			if k != "entry" && k != "artifact" {
				return nil, fmt.Errorf("未知的文档种类：%s（可选 entry、artifact 或 all）", k)
			}
			if _, ok := seen[k]; !ok {
				seen[k] = struct{}{}
				out = append(out, k)
			}
		}
	}
	if len(out) == 0 {
		return []string{"entry"}, nil
	}
	return out, nil
}

func hasKind(kinds []string, target string) bool {
	for _, k := range kinds {
		if k == target {
			return true
		}
	}
	return false
}

func oldestMtime(vaultRoot string, relPaths []string) time.Time {
	var oldest time.Time
	for _, rel := range relPaths {
		fi, err := os.Stat(filepath.Join(vaultRoot, filepath.FromSlash(rel)))
		if err != nil {
			continue
		}
		mt := fi.ModTime()
		if oldest.IsZero() || mt.Before(oldest) {
			oldest = mt
		}
	}
	return oldest
}

func indexStaleWarning(statusPath string) string {
	raw, err := os.ReadFile(statusPath)
	if err != nil {
		return ""
	}
	var st struct {
		Stale  bool   `json:"stale"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(raw, &st); err != nil || !st.Stale {
		return ""
	}
	reason := strings.TrimSpace(st.Reason)
	if reason == "" {
		reason = "上次建索引失败"
	}
	return fmt.Sprintf("索引可能过期，结果可能不全（%s）", reason)
}

func lowerSet(items []string) map[string]struct{} {
	m := make(map[string]struct{}, len(items))
	for _, s := range items {
		if t := strings.ToLower(strings.TrimSpace(s)); t != "" {
			m[t] = struct{}{}
		}
	}
	return m
}

func toSet(items []string) map[string]struct{} {
	m := make(map[string]struct{}, len(items))
	for _, s := range items {
		if t := strings.TrimSpace(s); t != "" {
			m[t] = struct{}{}
		}
	}
	return m
}

func round4(v float64) float64 {
	return math.Round(v*10000) / 10000
}
