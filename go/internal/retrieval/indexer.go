package retrieval

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	"github.com/Zzhihon/knowledge-graph/go/internal/store/plane"
	"github.com/Zzhihon/knowledge-graph/go/internal/store/vault"
)

const (
	// SchemaVersion matches kg/retrieval/index.py::SCHEMA_VERSION.
	SchemaVersion = 2
	// DefaultVectorDim is the fallback dimension when embedding server is offline
	// and no prior manifest dimension exists (matches BAAI/bge-m3).
	DefaultVectorDim = 1024
)

var (
	// ErrIndexMissing indicates `.kg/index/manifest.json` or `vault.db` has not been built yet.
	ErrIndexMissing = errors.New("检索索引还没建")
	// ErrIndexStale indicates unindexed changes exceed STALE_AFTER in strict mode.
	ErrIndexStale = errors.New("检索索引已过期")
)

// IndexDir returns the canonical index directory (`KG_INDEX_DIR` or `<vault>/.kg/index`).
func IndexDir(vaultRoot string) string {
	if override := strings.TrimSpace(os.Getenv("KG_INDEX_DIR")); override != "" {
		return core.ExpandUser(override)
	}
	return core.VaultPaths(vaultRoot).IndexDir
}

// ManifestFileEntry records per-file incremental indexing metadata in manifest.json.
type ManifestFileEntry struct {
	MtimeNS int64  `json:"mtime_ns"`
	Size    int64  `json:"size"`
	SHA     string `json:"sha"`
	EntryID string `json:"entry_id"`
}

// ManifestArtifactEntry records per-artifact incremental hash in manifest.json.
type ManifestArtifactEntry struct {
	SHA  string `json:"sha"`
	File string `json:"file"`
}

// Manifest mirrors `<vault>/.kg/index/manifest.json`.
type Manifest struct {
	Backend     string                           `json:"backend"`
	Schema      int                              `json:"schema"`
	Model       string                           `json:"model"`
	Dim         int                              `json:"dim"`
	Granularity string                           `json:"granularity"`
	Updated     string                           `json:"updated"`
	Terms       []string                         `json:"terms"`
	Files       map[string]ManifestFileEntry     `json:"files"`
	Artifacts   map[string]ManifestArtifactEntry `json:"artifacts"`
}

// UpdateReport mirrors kg/retrieval/index.py::UpdateReport.
type UpdateReport struct {
	Mode              string   `json:"mode"`
	Added             int      `json:"added"`
	Modified          int      `json:"modified"`
	Deleted           int      `json:"deleted"`
	Touched           int      `json:"touched"`
	Skipped           int      `json:"skipped"`
	ChunksWritten     int      `json:"chunks_written"`
	Entries           int      `json:"entries"`
	Chunks            int      `json:"chunks"`
	Links             int      `json:"links"`
	Seconds           float64  `json:"seconds"`
	EmbedSeconds      float64  `json:"embed_seconds"`
	ArtifactsAdded    int      `json:"artifacts_added"`
	ArtifactsModified int      `json:"artifacts_modified"`
	ArtifactsDeleted  int      `json:"artifacts_deleted"`
	Artifacts         int      `json:"artifacts"`
	VectorFallback    bool     `json:"vector_fallback,omitempty"`
	Errors            []string `json:"errors"`
}

// Pending holds files differing from manifest.json by mtime or size.
type Pending struct {
	Added    []string `json:"added"`
	Modified []string `json:"modified"`
	Deleted  []string `json:"deleted"`
}

// Count returns total pending file changes.
func (p Pending) Count() int {
	return len(p.Added) + len(p.Modified) + len(p.Deleted)
}

// IndexOptions configures Indexer.Rebuild / Indexer.Update.
type IndexOptions struct {
	Model             string
	Granularity       string
	BatchSize         int
	Progress          func(string)
	DisableZeroFallbk bool // if true, fail when model server is offline instead of writing zero vectors
}

// Indexer builds and incrementally maintains `.kg/index/vault.db`, `manifest.json`, and `status.json`.
type Indexer struct {
	VaultRoot    string
	RootDir      string
	ManifestPath string
	StatusPath   string
	DBPath       string
	ModelClient  *ModelClient
}

// NewIndexer constructs an Indexer for vaultRoot. If client is nil, one is created from config/env.
func NewIndexer(vaultRoot string, client *ModelClient) *Indexer {
	root := IndexDir(vaultRoot)
	if client == nil {
		client = NewModelClient(ModelClientOptions{BaseURL: ModelServerURL(vaultRoot)})
	}
	return &Indexer{
		VaultRoot:    vaultRoot,
		RootDir:      root,
		ManifestPath: filepath.Join(root, "manifest.json"),
		StatusPath:   filepath.Join(root, "status.json"),
		DBPath:       filepath.Join(root, "vault.db"),
		ModelClient:  client,
	}
}

// Manifest reads manifest.json, returning (nil, nil) if absent.
func (ix *Indexer) Manifest() (*Manifest, error) {
	raw, err := os.ReadFile(ix.ManifestPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("parse manifest.json: %w", err)
	}
	if m.Files == nil {
		m.Files = make(map[string]ManifestFileEntry)
	}
	if m.Artifacts == nil {
		m.Artifacts = make(map[string]ManifestArtifactEntry)
	}
	return &m, nil
}

// Status reads status.json, returning an empty map if absent.
func (ix *Indexer) Status() (map[string]any, error) {
	raw, err := os.ReadFile(ix.StatusPath)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("parse status.json: %w", err)
	}
	if out == nil {
		out = map[string]any{}
	}
	return out, nil
}

// Pending compares current vault markdown files against manifest.json by mtime & size.
func (ix *Indexer) Pending(stamps map[string]FileStamp) (Pending, error) {
	manifest, err := ix.Manifest()
	if err != nil {
		return Pending{}, err
	}
	if manifest == nil {
		return Pending{}, fmt.Errorf("%w（运行 kg index rebuild）", ErrIndexMissing)
	}
	if stamps == nil {
		stamps, err = ScanVault(ix.VaultRoot)
		if err != nil {
			return Pending{}, err
		}
	}
	var pend Pending
	for rel, st := range stamps {
		old, exists := manifest.Files[rel]
		if !exists {
			pend.Added = append(pend.Added, rel)
		} else if old.MtimeNS != st.MtimeNS || old.Size != st.Size {
			pend.Modified = append(pend.Modified, rel)
		}
	}
	for rel := range manifest.Files {
		if _, exists := stamps[rel]; !exists {
			pend.Deleted = append(pend.Deleted, rel)
		}
	}
	sort.Strings(pend.Added)
	sort.Strings(pend.Modified)
	sort.Strings(pend.Deleted)
	return pend, nil
}

// Rebuild drops and re-indexes the entire vault into `vault.db` (chunks, chunks_fts, entry_links, artifacts).
func (ix *Indexer) Rebuild(ctx context.Context, opts IndexOptions) (*UpdateReport, error) {
	if opts.Granularity == "" {
		opts.Granularity = "entry"
	}
	if opts.Model == "" {
		opts.Model = EffectiveEmbedModel()
	}
	return ix.run(ctx, opts, true)
}

// Update incrementally indexes only added/modified/deleted entries and changed artifacts.
func (ix *Indexer) Update(ctx context.Context, opts IndexOptions) (*UpdateReport, error) {
	manifest, err := ix.Manifest()
	if err != nil {
		ix.recordStatus(nil, err, nil)
		return nil, err
	}
	if manifest == nil {
		err = fmt.Errorf("%w，不能增量更新（运行 kg index rebuild）", ErrIndexMissing)
		ix.recordStatus(nil, err, nil)
		return nil, err
	}
	if manifest.Schema != SchemaVersion {
		err = fmt.Errorf("索引结构版本已升级（旧 v%d → 新 v%d），需要运行 kg index rebuild", manifest.Schema, SchemaVersion)
		ix.recordStatus(nil, err, manifest)
		return nil, err
	}
	if opts.Granularity == "" {
		opts.Granularity = manifest.Granularity
		if opts.Granularity == "" {
			opts.Granularity = "entry"
		}
	}
	if opts.Model == "" {
		opts.Model = manifest.Model
		if opts.Model == "" {
			opts.Model = EffectiveEmbedModel()
		}
	}
	if manifest.Model != "" && manifest.Model != opts.Model {
		err = fmt.Errorf("索引用的是 %s，这次是 %s，不能混着更新（运行 kg index rebuild）", manifest.Model, opts.Model)
		ix.recordStatus(nil, err, manifest)
		return nil, err
	}
	if manifest.Granularity != "" && manifest.Granularity != opts.Granularity {
		err = fmt.Errorf("索引用的是 %s，这次是 %s，不能混着更新（运行 kg index rebuild）", manifest.Granularity, opts.Granularity)
		ix.recordStatus(nil, err, manifest)
		return nil, err
	}
	return ix.run(ctx, opts, false)
}

func (ix *Indexer) run(ctx context.Context, opts IndexOptions, full bool) (*UpdateReport, error) {
	started := time.Now()
	say := opts.Progress
	if say == nil {
		say = func(string) {}
	}
	mode := "update"
	if full {
		mode = "rebuild"
	}
	report := &UpdateReport{Mode: mode, Errors: []string{}}

	if opts.Granularity != "entry" && opts.Granularity != "section" {
		err := fmt.Errorf("未知的切块方式：%s", opts.Granularity)
		ix.recordStatus(nil, err, nil)
		return nil, err
	}

	stamps, err := ScanVault(ix.VaultRoot)
	if err != nil {
		ix.recordStatus(nil, err, nil)
		return nil, err
	}
	if len(stamps) == 0 {
		err = fmt.Errorf("知识库里没有条目文件：%s", ix.VaultRoot)
		ix.recordStatus(nil, err, nil)
		return nil, err
	}

	var old *Manifest
	if !full {
		old, err = ix.Manifest()
		if err != nil {
			ix.recordStatus(nil, err, nil)
			return nil, err
		}
	}

	files := make(map[string]ManifestFileEntry)
	if old != nil {
		for k, v := range old.Files {
			files[k] = v
		}
	}

	var todo, gone []string
	if full {
		for rel := range stamps {
			todo = append(todo, rel)
		}
		sort.Strings(todo)
		report.Added = len(todo)
	} else {
		pend, pendErr := ix.Pending(stamps)
		if pendErr != nil {
			ix.recordStatus(nil, pendErr, old)
			return nil, pendErr
		}
		gone = append(gone, pend.Deleted...)
		todo = append(todo, pend.Added...)
		for _, rel := range pend.Modified {
			ent, loadErr := LoadEntry(ix.VaultRoot, rel)
			if loadErr == nil && ent != nil && ent.SHA == files[rel].SHA {
				st := stamps[rel]
				cur := files[rel]
				cur.MtimeNS = st.MtimeNS
				cur.Size = st.Size
				files[rel] = cur
				report.Touched++
			} else {
				todo = append(todo, rel)
				gone = append(gone, rel)
				report.Modified++
			}
		}
		report.Added = len(pend.Added)
		report.Deleted = len(pend.Deleted)
	}

	var entries []*Entry
	for _, rel := range todo {
		ent, loadErr := LoadEntry(ix.VaultRoot, rel)
		if loadErr != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("%s: %v", rel, loadErr))
			continue
		}
		if ent == nil {
			report.Skipped++
			st := stamps[rel]
			files[rel] = ManifestFileEntry{
				MtimeNS: st.MtimeNS,
				Size:    st.Size,
			}
			continue
		}
		entries = append(entries, ent)
	}

	termSet := make(map[string]struct{})
	if old != nil {
		for _, t := range old.Terms {
			termSet[t] = struct{}{}
		}
	}
	for _, e := range entries {
		for _, t := range e.Tags {
			termSet[t] = struct{}{}
		}
	}
	terms := make([]string, 0, len(termSet))
	for t := range termSet {
		terms = append(terms, t)
	}
	sort.Strings(terms)
	core.AddTerms(terms)

	var chunkSpecs []ChunkSpec
	for _, e := range entries {
		chunkSpecs = append(chunkSpecs, ChunkEntry(e, opts.Granularity)...)
	}

	fallbackDim := ix.resolveVectorDim(old)
	var vectors [][]float32
	if len(chunkSpecs) > 0 {
		say(fmt.Sprintf("%d 个条目 → %d 块，计算向量……", len(entries), len(chunkSpecs)))
		texts := make([]string, len(chunkSpecs))
		for i, c := range chunkSpecs {
			texts[i] = c.Text
		}
		tEmbed := time.Now()
		vecs, embedErr := ix.embedOrFallback(ctx, opts.Model, texts, opts.BatchSize, fallbackDim, !opts.DisableZeroFallbk)
		report.EmbedSeconds = round1(time.Since(tEmbed).Seconds())
		if embedErr != nil {
			ix.recordStatus(nil, embedErr, old)
			return nil, embedErr
		}
		if vecs.fallback {
			report.VectorFallback = true
			report.Errors = append(report.Errors, "模型服务离线，已降级为零向量 + FTS5 索引（"+vecs.reason+"）")
		}
		vectors = vecs.vectors
		if len(vectors) > 0 && len(vectors[0]) > 0 {
			fallbackDim = len(vectors[0])
		}
	}

	vStore, err := vault.Open(ctx, ix.DBPath)
	if err != nil {
		ix.recordStatus(nil, err, old)
		return nil, err
	}
	defer vStore.Close()

	rows := make([]vault.Chunk, len(chunkSpecs))
	for i, c := range chunkSpecs {
		rows[i] = vault.Chunk{
			ChunkID:    c.ChunkID,
			EntryID:    c.EntryID,
			Path:       c.Path,
			Title:      c.Title,
			Heading:    c.Heading,
			Type:       c.Type,
			Domain:     c.Domain,
			Status:     c.Status,
			Confidence: c.Confidence,
			Scope:      c.Scope,
			Supersedes: c.Supersedes,
			SourceDate: c.SourceDate,
			BoardDir:   c.BoardDir,
			Body:       c.Body,
			Text:       c.Text,
			Tokens:     strings.Join(core.Tokenize(c.Text), " "),
			Vector:     vectors[i],
			VectorDim:  len(vectors[i]),
		}
	}

	var allLinks []vault.EntryLink
	for _, e := range entries {
		allLinks = append(allLinks, e.Links...)
	}

	var chunkCount, linkCount int
	if full {
		if len(rows) == 0 {
			err = errors.New("没有可索引的条目")
			ix.recordStatus(nil, err, old)
			return nil, err
		}
		chunkCount, err = vStore.ReplaceChunks(ctx, rows)
		if err != nil {
			ix.recordStatus(nil, err, old)
			return nil, err
		}
		linkCount, err = vStore.ReplaceEntryLinks(ctx, allLinks)
		if err != nil {
			ix.recordStatus(nil, err, old)
			return nil, err
		}
	} else {
		chunkCount, err = vStore.UpdateChunks(ctx, gone, rows)
		if err != nil {
			ix.recordStatus(nil, err, old)
			return nil, err
		}
		affectedSet := make(map[string]struct{})
		for _, p := range gone {
			if fe, ok := files[p]; ok && fe.EntryID != "" {
				affectedSet[fe.EntryID] = struct{}{}
			}
		}
		for _, e := range entries {
			affectedSet[e.EntryID] = struct{}{}
		}
		if len(affectedSet) > 0 {
			srcs := make([]string, 0, len(affectedSet))
			for id := range affectedSet {
				srcs = append(srcs, id)
			}
			if err := vStore.DeleteEntryLinksBySrc(ctx, srcs); err != nil {
				ix.recordStatus(nil, err, old)
				return nil, err
			}
			linksBySrc := make(map[string][]vault.EntryLink)
			for _, l := range allLinks {
				linksBySrc[l.Src] = append(linksBySrc[l.Src], l)
			}
			for src, list := range linksBySrc {
				if err := vStore.UpdateEntryLinksForSrc(ctx, src, list); err != nil {
					ix.recordStatus(nil, err, old)
					return nil, err
				}
			}
		}
		if existingLinks, lErr := vStore.AllLinks(ctx); lErr == nil {
			linkCount = len(existingLinks)
		}
	}

	for _, p := range gone {
		delete(files, p)
	}
	for _, e := range entries {
		st := stamps[e.Path]
		files[e.Path] = ManifestFileEntry{
			MtimeNS: st.MtimeNS,
			Size:    st.Size,
			SHA:     e.SHA,
			EntryID: e.EntryID,
		}
	}

	report.ChunksWritten = len(rows)
	report.Chunks = chunkCount
	report.Links = linkCount

	artManifest := ix.syncArtifacts(ctx, vStore, opts, full, old, report, fallbackDim, say)

	uniqueEntries := make(map[string]struct{})
	for _, f := range files {
		if f.EntryID != "" {
			uniqueEntries[f.EntryID] = struct{}{}
		}
	}
	report.Entries = len(uniqueEntries)
	report.Seconds = round1(time.Since(started).Seconds())

	manifest := &Manifest{
		Backend:     "sqlite",
		Schema:      SchemaVersion,
		Model:       opts.Model,
		Dim:         fallbackDim,
		Granularity: opts.Granularity,
		Updated:     nowISO(),
		Terms:       terms,
		Files:       files,
		Artifacts:   artManifest,
	}
	if err := writeJSONAtomic(ix.ManifestPath, manifest); err != nil {
		ix.recordStatus(nil, err, old)
		return nil, err
	}
	ix.recordStatus(report, nil, manifest)
	return report, nil
}

type embedOutcome struct {
	vectors  [][]float32
	fallback bool
	reason   string
}

func (ix *Indexer) embedOrFallback(
	ctx context.Context,
	model string,
	texts []string,
	batchSize int,
	fallbackDim int,
	allowZero bool,
) (embedOutcome, error) {
	if ix.ModelClient != nil && ix.ModelClient.IsAvailable() {
		vecs, err := ix.ModelClient.EmbedDocuments(ctx, model, texts, batchSize)
		if err == nil {
			return embedOutcome{vectors: vecs}, nil
		}
		if !allowZero {
			return embedOutcome{}, err
		}
		return embedOutcome{
			vectors:  zeroVectors(len(texts), fallbackDim),
			fallback: true,
			reason:   err.Error(),
		}, nil
	}
	if !allowZero {
		return embedOutcome{}, ErrModelServerUnconfigured
	}
	reason := "model server offline or unconfigured"
	if ix.ModelClient != nil {
		if _, _, lastErr := ix.ModelClient.CircuitState(); lastErr != "" {
			reason = lastErr
		}
	}
	return embedOutcome{
		vectors:  zeroVectors(len(texts), fallbackDim),
		fallback: true,
		reason:   reason,
	}, nil
}

func zeroVectors(count, dim int) [][]float32 {
	if dim <= 0 {
		dim = DefaultVectorDim
	}
	out := make([][]float32, count)
	for i := range count {
		out[i] = make([]float32, dim)
	}
	return out
}

func (ix *Indexer) resolveVectorDim(old *Manifest) int {
	if old != nil && old.Dim > 0 {
		return old.Dim
	}
	if cfg, err := core.LoadProjectConfig(ix.VaultRoot); err == nil && cfg.Agent.EmbeddingDim > 0 {
		// BAAI/bge-m3 is 1024-dim; only use config EmbeddingDim if model isn't bge-m3.
		if !strings.Contains(strings.ToLower(EffectiveEmbedModel()), "bge-m3") {
			return cfg.Agent.EmbeddingDim
		}
	}
	return DefaultVectorDim
}

func (ix *Indexer) recordStatus(report *UpdateReport, runErr error, manifest *Manifest) {
	status, err := ix.Status()
	if err != nil || status == nil {
		status = make(map[string]any)
	}
	nowStr := nowISO()
	status["last_attempt"] = nowStr
	if runErr == nil && report != nil {
		status["ok"] = true
		status["last_success"] = nowStr
		status["error"] = nil
		status["last_update"] = report
		status["stale"] = false
		status["since"] = nil
		status["reason"] = ""
	} else if runErr != nil {
		code := "index_failed"
		if errors.Is(runErr, ErrIndexMissing) {
			code = "index_missing"
		}
		status["ok"] = false
		status["error"] = map[string]any{
			"code":    code,
			"message": runErr.Error(),
		}
	}
	if manifest != nil {
		entries := make(map[string]struct{})
		for _, f := range manifest.Files {
			if f.EntryID != "" {
				entries[f.EntryID] = struct{}{}
			}
		}
		status["backend"] = "sqlite"
		status["model"] = manifest.Model
		status["granularity"] = manifest.Granularity
		status["entries"] = len(entries)
		status["files"] = len(manifest.Files)
	}
	_ = writeJSONAtomic(ix.StatusPath, status)
}

// ── Artifact Indexing ─────────────────────────────────────────────────────────

type artifactDoc struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Text      string `json:"text"`
	Source    string `json:"source"`
	URL       string `json:"url"`
	File      string `json:"file"`
	Project   string `json:"project"`
	Sensitive bool   `json:"sensitive"`
}

func (d artifactDoc) hash() string {
	raw, _ := json.Marshal(map[string]any{
		"file":      d.File,
		"project":   d.Project,
		"sensitive": d.Sensitive,
		"source":    d.Source,
		"text":      d.Text,
		"title":     d.Title,
		"url":       d.URL,
	})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

var (
	htmlSkipBlockREs = []*regexp.Regexp{
		regexp.MustCompile(`(?is)<script\b[^>]*>.*?</script>`),
		regexp.MustCompile(`(?is)<style\b[^>]*>.*?</style>`),
		regexp.MustCompile(`(?is)<noscript\b[^>]*>.*?</noscript>`),
		regexp.MustCompile(`(?is)<template\b[^>]*>.*?</template>`),
		regexp.MustCompile(`(?is)<iframe\b[^>]*>.*?</iframe>`),
		regexp.MustCompile(`(?is)<object\b[^>]*>.*?</object>`),
		regexp.MustCompile(`(?is)<canvas\b[^>]*>.*?</canvas>`),
	}
	htmlTitleRE    = regexp.MustCompile(`(?is)<title\b[^>]*>(.*?)</title>`)
	htmlH1RE       = regexp.MustCompile(`(?is)<h1\b[^>]*>(.*?)</h1>`)
	htmlBlockTagRE = regexp.MustCompile(`(?i)</?(?:p|div|section|article|header|footer|main|aside|nav|li|ul|ol|table|tr|h[1-6]|pre|blockquote|figure|figcaption|br|hr|dt|dd|details|summary)\b[^>]*>`)
	htmlAnyTagRE   = regexp.MustCompile(`<[^>]+>`)
	multiSpaceRE   = regexp.MustCompile(`[ \t\r\f\v\x{00a0}]+`)
	multiNLRE      = regexp.MustCompile(`\n{3,}`)
)

func htmlToText(rawHTML string) (title, text string) {
	cleaned := rawHTML
	for _, re := range htmlSkipBlockREs {
		cleaned = re.ReplaceAllString(cleaned, " ")
	}
	if m := htmlTitleRE.FindStringSubmatch(cleaned); len(m) == 2 {
		title = squeezeText(html.UnescapeString(htmlAnyTagRE.ReplaceAllString(m[1], "")))
	}
	if title == "" {
		if m := htmlH1RE.FindStringSubmatch(cleaned); len(m) == 2 {
			title = squeezeText(html.UnescapeString(htmlAnyTagRE.ReplaceAllString(m[1], "")))
		}
	}
	body := htmlBlockTagRE.ReplaceAllString(cleaned, "\n")
	body = htmlAnyTagRE.ReplaceAllString(body, " ")
	body = html.UnescapeString(body)
	return strings.ReplaceAll(title, "\n", " "), squeezeText(body)
}

func squeezeText(s string) string {
	lines := strings.Split(s, "\n")
	for i, ln := range lines {
		lines[i] = strings.TrimSpace(multiSpaceRE.ReplaceAllString(ln, " "))
	}
	return strings.TrimSpace(multiNLRE.ReplaceAllString(strings.Join(lines, "\n"), "\n\n"))
}

func readArtifactFile(path string, maxBytes int64) (title, text string, ok bool) {
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".html", ".htm", ".md", ".markdown", ".txt":
	default:
		return "", "", false
	}
	f, err := os.Open(path)
	if err != nil {
		return "", "", false
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxBytes))
	if err != nil {
		return "", "", false
	}
	body := string(raw)
	if ext == ".html" || ext == ".htm" {
		t, txt := htmlToText(body)
		return t, txt, txt != ""
	}
	for _, ln := range strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(ln, "# ") {
			title = strings.TrimSpace(ln[2:])
			break
		}
	}
	txt := strings.TrimSpace(body)
	return title, txt, txt != ""
}

func (ix *Indexer) syncArtifacts(
	ctx context.Context,
	vStore *vault.Store,
	opts IndexOptions,
	full bool,
	old *Manifest,
	report *UpdateReport,
	fallbackDim int,
	say func(string),
) map[string]ManifestArtifactEntry {
	known := make(map[string]ManifestArtifactEntry)
	if !full && old != nil {
		for k, v := range old.Artifacts {
			known[k] = v
		}
	}

	statePath := core.VaultPaths(ix.VaultRoot).StateDB
	pStore, err := plane.OpenReadOnly(ctx, statePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if full {
				_, _ = vStore.ReplaceArtifacts(ctx, nil)
				report.Artifacts = 0
				return map[string]ManifestArtifactEntry{}
			}
			report.Artifacts = len(known)
			return known
		}
		report.Errors = append(report.Errors, fmt.Sprintf("工件：读状态库失败：%v", err))
		report.Artifacts = len(known)
		return known
	}
	defer pStore.Close()

	resList, err := pStore.ListResources(ctx, plane.ResourceFilter{Kind: "artifact"})
	if err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("工件：读状态库失败：%v", err))
		report.Artifacts = len(known)
		return known
	}
	if len(resList) == 0 {
		if full {
			_, _ = vStore.ReplaceArtifacts(ctx, nil)
			report.Artifacts = 0
			return map[string]ManifestArtifactEntry{}
		}
		report.Artifacts = len(known)
		return known
	}

	scanner := core.NewScanner(core.LoadInternalDomains(ix.VaultRoot)...)
	byID := make(map[string]artifactDoc)
	hashes := make(map[string]string)
	for _, r := range resList {
		localFile, _ := r.Attrs["local_file"].(string)
		if strings.TrimSpace(localFile) == "" {
			continue
		}
		fTitle, fText, ok := readArtifactFile(localFile, 2_000_000)
		if !ok {
			continue
		}
		title, _ := r.Attrs["title"].(string)
		if title == "" {
			title = r.Name
		}
		if title == "" {
			title = fTitle
		}
		if title == "" {
			title = strings.TrimSuffix(filepath.Base(localFile), filepath.Ext(localFile))
		}
		adapter, _ := r.Attrs["adapter"].(string)
		if adapter == "" {
			parts := strings.Split(r.ID, ":")
			if len(parts) > 1 {
				adapter = parts[1]
			}
		}
		urlStr, _ := r.Attrs["url"].(string)
		projStr, _ := r.Attrs["project"].(string)
		hits := scanner.Scan(fText)
		doc := artifactDoc{
			ID:        r.ID,
			Title:     title,
			Text:      scanner.Redact(fText),
			Source:    adapter,
			URL:       urlStr,
			File:      localFile,
			Project:   projStr,
			Sensitive: len(hits) > 0,
		}
		byID[doc.ID] = doc
		hashes[doc.ID] = doc.hash()
	}

	if full {
		known = make(map[string]ManifestArtifactEntry)
	} else if cnt, err := vStore.CountArtifacts(ctx); err == nil && cnt == 0 {
		known = make(map[string]ManifestArtifactEntry)
	}

	var changed, gone []string
	for id, h := range hashes {
		if prev, ok := known[id]; !ok || prev.SHA != h {
			changed = append(changed, id)
			if !ok {
				report.ArtifactsAdded++
			} else {
				report.ArtifactsModified++
			}
		}
	}
	for id := range known {
		if _, ok := byID[id]; !ok {
			gone = append(gone, id)
		}
	}
	report.ArtifactsDeleted = len(gone)
	if len(changed) == 0 && len(gone) == 0 {
		report.Artifacts = len(known)
		return known
	}

	// Build complete artifact rows (preserving unchanged existing ones on incremental update).
	var existingArt []vault.ArtifactChunk
	if !full {
		existingArt, _ = vStore.LoadArtifactsWithVectors(ctx)
	}
	dropSet := make(map[string]struct{}, len(changed)+len(gone))
	for _, id := range changed {
		dropSet[id] = struct{}{}
	}
	for _, id := range gone {
		dropSet[id] = struct{}{}
	}
	var finalRows []vault.ArtifactChunk
	for _, a := range existingArt {
		if _, drop := dropSet[a.EntryID]; !drop {
			finalRows = append(finalRows, a)
		}
	}

	var newChunks []vault.ArtifactChunk
	var newTexts []string
	sort.Strings(changed)
	for _, id := range changed {
		doc := byID[id]
		head := doc.Title
		if doc.Project != "" {
			head += "\n项目：" + doc.Project
		}
		pieces := artifactPieces(doc.Text)
		for i, body := range pieces {
			txt := strings.TrimSpace(head + "\n\n" + body)
			newChunks = append(newChunks, vault.ArtifactChunk{
				ChunkID:   doc.ID + "#" + itoa(i),
				EntryID:   doc.ID,
				Path:      doc.File,
				Title:     doc.Title,
				Heading:   "",
				Type:      "artifact",
				Body:      body,
				Text:      txt,
				Tokens:    strings.Join(core.Tokenize(txt), " "),
				URL:       doc.URL,
				Source:    doc.Source,
				Project:   doc.Project,
				Sensitive: doc.Sensitive,
			})
			newTexts = append(newTexts, txt)
		}
	}

	if len(newChunks) > 0 {
		say(fmt.Sprintf("%d 个工件 → %d 块，计算向量……", len(changed), len(newChunks)))
		vecs, err := ix.embedOrFallback(ctx, opts.Model, newTexts, opts.BatchSize, fallbackDim, !opts.DisableZeroFallbk)
		if err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("工件：更新失败：%v", err))
			report.Artifacts = len(known)
			return known
		}
		for i := range newChunks {
			newChunks[i].Vector = vecs.vectors[i]
			newChunks[i].VectorDim = len(vecs.vectors[i])
		}
		finalRows = append(finalRows, newChunks...)
		report.ChunksWritten += len(newChunks)
	}

	if _, err := vStore.ReplaceArtifacts(ctx, finalRows); err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("工件：写入失败：%v", err))
		report.Artifacts = len(known)
		return known
	}
	for _, id := range gone {
		delete(known, id)
	}
	for _, id := range changed {
		known[id] = ManifestArtifactEntry{SHA: hashes[id], File: byID[id].File}
	}
	report.Artifacts = len(known)
	return known
}

func artifactPieces(text string) []string {
	var out []string
	for _, part := range splitLongText(text, MaxSectionRunes) {
		for utf8.RuneCountInString(part) > PieceRunes*2 {
			r := []rune(part)
			out = append(out, string(r[:PieceRunes]))
			part = string(r[PieceRunes:])
		}
		if strings.TrimSpace(part) != "" {
			out = append(out, part)
		}
	}
	if len(out) == 0 {
		return []string{""}
	}
	if len(out) > MaxArtifactPcs {
		out = out[:MaxArtifactPcs]
	}
	return out
}

// ── State Store Build Recording (`index:kg:main` + `index.failed` rule) ───────

// IndexIncidentChange describes an incident opened or closed by RecordIndexBuild.
type IndexIncidentChange struct {
	Action     string
	IncidentID int64
	ResourceID string
	Summary    string
}

// RecordIndexBuild writes one `index:kg:main` resource + signal into `state.db`
// and evaluates the `index.failed` rule, matching kg/plane/collectors/index_build.py.
func RecordIndexBuild(
	ctx context.Context,
	vaultRoot string,
	action string,
	model string,
	report *UpdateReport,
	runErr error,
	now int64,
) ([]IndexIncidentChange, error) {
	if now <= 0 {
		now = time.Now().Unix()
	}
	statePath := core.VaultPaths(vaultRoot).StateDB
	st, err := plane.Open(ctx, statePath)
	if err != nil {
		return nil, err
	}
	defer st.Close()

	rid := "index:kg:main"
	_, err = st.UpsertResources(ctx, []plane.Resource{{
		ID:     rid,
		Kind:   "index",
		Name:   "检索索引",
		Source: "index",
		Attrs: map[string]any{
			"model": model,
			"root":  IndexDir(vaultRoot),
		},
	}}, now)
	if err != nil {
		return nil, err
	}

	status := "up"
	detail := map[string]any{
		"action": action,
		"model":  model,
	}
	var val *float64
	unit := "s"
	var unitPtr *string

	if runErr != nil {
		status = "down"
		code := "index_failed"
		if errors.Is(runErr, ErrIndexMissing) {
			code = "index_missing"
		}
		msg := runErr.Error()
		if len(msg) > 500 {
			msg = msg[:500]
		}
		detail["code"] = code
		detail["message"] = msg
	} else if report != nil {
		if len(report.Errors) > 0 {
			status = "degraded"
			maxErr := len(report.Errors)
			if maxErr > 5 {
				maxErr = 5
			}
			detail["errors"] = report.Errors[:maxErr]
			detail["error_count"] = len(report.Errors)
		}
		sec := report.Seconds
		val = &sec
		unitPtr = &unit
		detail["added"] = report.Added
		detail["modified"] = report.Modified
		detail["deleted"] = report.Deleted
		detail["entries"] = report.Entries
		detail["chunks"] = report.Chunks
		detail["links"] = report.Links
		detail["seconds"] = report.Seconds
	}

	_, err = st.AppendSignals(ctx, []plane.Signal{{
		ResourceID: rid,
		TS:         now,
		Status:     status,
		Value:      val,
		Unit:       unitPtr,
		Detail:     detail,
	}}, false)
	if err != nil {
		return nil, err
	}

	verb := "更新"
	if action == "rebuild" {
		verb = "重建"
	}
	var changes []IndexIncidentChange
	if status == "down" {
		code, _ := detail["code"].(string)
		summary := fmt.Sprintf("检索索引%s失败（%s）", verb, code)
		id, created, incErr := st.OpenIncident(ctx, plane.Incident{
			ResourceID: rid,
			Rule:       "index.failed",
			OpenedAt:   now,
			Severity:   "warning",
			Summary:    summary,
			Evidence: map[string]any{
				"ts":      now,
				"code":    code,
				"message": detail["message"],
			},
		})
		if incErr != nil {
			return nil, incErr
		}
		if created {
			changes = append(changes, IndexIncidentChange{
				Action:     "open",
				IncidentID: id,
				ResourceID: rid,
				Summary:    summary,
			})
		}
	} else {
		summary := fmt.Sprintf("检索索引%s成功", verb)
		id, closed, incErr := st.CloseIncident(ctx, rid, "index.failed", now, map[string]any{
			"ts":     now,
			"status": status,
		})
		if incErr != nil {
			return nil, incErr
		}
		if closed {
			changes = append(changes, IndexIncidentChange{
				Action:     "close",
				IncidentID: id,
				ResourceID: rid,
				Summary:    summary,
			})
		}
	}
	return changes, nil
}

func nowISO() string {
	return time.Now().Format(time.RFC3339)
}

func round1(v float64) float64 {
	return math.Round(v*10) / 10
}

func writeJSONAtomic(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
