package ask

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	"github.com/Zzhihon/knowledge-graph/go/internal/retrieval"
	"github.com/Zzhihon/knowledge-graph/go/internal/store/vault"
)

const (
	systemPrompt = `你是知识库问答助手。基于以下检索到的知识条目（以及 Agent 产出的工件页）回答问题。
引用来源时使用 [条目ID] 格式（工件用它的 id）。如果知识库中没有相关信息，明确说明。
回答应准确、简洁，并整合多个条目的信息给出综合性回答。`

	fallbackSystemPrompt = `你是知识库问答助手。知识库中暂无相关条目，请基于你的知识给出准确、详细的回答。
回答时注意结构清晰，分段阐述，并在适当位置给出示例。`
)

// Event represents one SSE event emitted by AskStream, matching agents/ask.py::ask_stream
// and web/src/api/sse.ts::streamSSE.
type Event struct {
	Type string         `json:"type"`
	Data map[string]any `json:"data"`
}

// Source is one citation returned in the `sources` SSE event.
type Source struct {
	ID     string  `json:"id"`
	Title  string  `json:"title"`
	Domain string  `json:"domain"`
	Score  float64 `json:"score"`
	Kind   string  `json:"kind"`
	URL    *string `json:"url"`
}

// Options configures AskStream.
type Options struct {
	VaultRoot      string
	Question       string
	TopK           int
	Domain         string
	UseGraph       bool
	EnableFallback bool
	Searcher       *retrieval.Searcher
	VaultStore     *vault.Store // optional RO vault store for 1-hop graph context
	LLMClient      *StreamClient
	ProjectConfig  *core.ProjectConfig
}

// AskStream performs hybrid retrieval, 1-hop entry_links graph augmentation,
// and SSE token streaming via Anthropic or OpenAI-compatible APIs.
func AskStream(ctx context.Context, opts Options, emit func(Event) error) error {
	if emit == nil {
		emit = func(Event) error { return nil }
	}
	if opts.TopK <= 0 {
		opts.TopK = 5
	}
	cfg := opts.ProjectConfig
	if cfg == nil && opts.VaultRoot != "" {
		loaded, err := core.LoadProjectConfig(opts.VaultRoot)
		if err != nil {
			return err
		}
		cfg = loaded
	}

	if err := emit(Event{
		Type: "status",
		Data: map[string]any{"message": "正在检索相关条目...", "phase": "search"},
	}); err != nil {
		return err
	}

	searcher := opts.Searcher
	if searcher == nil {
		searcher = retrieval.NewSearcher(opts.VaultRoot, opts.VaultStore, nil)
	}

	searchOpts := retrieval.SearchOptions{
		Query:  opts.Question,
		TopK:   opts.TopK,
		Mode:   "hybrid",
		Rerank: true,
		Kinds:  []string{"entry"},
	}
	if strings.TrimSpace(opts.Domain) != "" {
		searchOpts.Domains = []string{strings.TrimSpace(opts.Domain)}
	}

	res, err := searcher.Search(ctx, searchOpts)
	if err != nil {
		code := "retrieval_failed"
		hint := "运行 kg index rebuild"
		if errors.Is(err, retrieval.ErrIndexMissing) {
			code = "index_missing"
		} else if errors.Is(err, retrieval.ErrIndexStale) {
			code = "index_stale"
			hint = "运行 kg index update"
		}
		_ = emit(Event{Type: "error", Data: map[string]any{"code": code, "message": err.Error(), "hint": hint}})
		_ = emit(Event{Type: "token", Data: map[string]any{"text": "检索失败：" + err.Error()}})
		_ = emit(Event{Type: "sources", Data: map[string]any{"sources": []Source{}}})
		_ = emit(Event{Type: "done", Data: map[string]any{}})
		return nil
	}

	hits := res.Hits
	if strings.TrimSpace(opts.Domain) == "" && os.Getenv("KG_ASK_ARTIFACTS") != "0" {
		if artRes, artErr := searcher.Search(ctx, retrieval.SearchOptions{
			Query: opts.Question,
			TopK:  6,
			Mode:  "hybrid",
			Kinds: []string{"artifact"},
		}); artErr == nil {
			added := 0
			for _, ah := range artRes.Hits {
				if retrieval.IsRelevantArtifact(ah) {
					hits = append(hits, ah)
					added++
					if added >= 2 {
						break
					}
				}
			}
		}
	}

	// Fallback path when no knowledge entries matched.
	if len(hits) == 0 {
		fbEnabled := cfg != nil && cfg.Fallback.Enabled
		if opts.EnableFallback && fbEnabled {
			if err := emit(Event{
				Type: "status",
				Data: map[string]any{"message": "知识库无结果，Fallback 直接回答...", "phase": "fallback"},
			}); err != nil {
				return err
			}
			client, cErr := resolveClient(opts.LLMClient, cfg, cfg.Fallback.KeyIndex)
			if cErr != nil {
				return emitAskError(emit, cErr)
			}
			fullText, sErr := client.StreamWithContinuation(ctx, fallbackSystemPrompt, opts.Question, func(tok string) error {
				return emit(Event{Type: "token", Data: map[string]any{"text": tok}})
			})
			if sErr != nil {
				return emitAskError(emit, sErr)
			}
			if cfg.Fallback.AutoIngest && strings.TrimSpace(fullText) != "" {
				if entryID := autoIngestQA(opts.VaultRoot, opts.Question, fullText, cfg); entryID != "" {
					_ = emit(Event{Type: "ingested", Data: map[string]any{"entry_id": entryID}})
				}
			}
			_ = emit(Event{Type: "sources", Data: map[string]any{"sources": []Source{}}})
			_ = emit(Event{Type: "done", Data: map[string]any{}})
			return nil
		}

		_ = emit(Event{Type: "token", Data: map[string]any{"text": "未找到相关知识条目，请尝试不同的关键词。"}})
		_ = emit(Event{Type: "sources", Data: map[string]any{"sources": []Source{}}})
		_ = emit(Event{Type: "done", Data: map[string]any{}})
		return nil
	}

	if err := emit(Event{
		Type: "status",
		Data: map[string]any{
			"message":      fmt.Sprintf("已检索到 %d 个条目，正在生成回答...", len(hits)),
			"phase":        "generate",
			"result_count": len(hits),
		},
	}); err != nil {
		return err
	}

	contextText := BuildContext(ctx, opts.VaultRoot, hits, searcher, opts.VaultStore, opts.UseGraph)
	client, cErr := resolveClient(opts.LLMClient, cfg, -1)
	if cErr != nil {
		return emitAskError(emit, cErr)
	}

	userContent := fmt.Sprintf("知识库上下文:\n\n%s\n\n---\n问题: %s", contextText, opts.Question)
	if _, err := client.StreamWithContinuation(ctx, systemPrompt, userContent, func(tok string) error {
		return emit(Event{Type: "token", Data: map[string]any{"text": tok}})
	}); err != nil {
		return emitAskError(emit, err)
	}

	sources := make([]Source, 0, len(hits))
	for _, h := range hits {
		var u *string
		if h.URL != "" {
			v := h.URL
			u = &v
		}
		sources = append(sources, Source{
			ID:     h.ID,
			Title:  h.Title,
			Domain: h.Domain,
			Score:  h.Score,
			Kind:   h.Kind,
			URL:    u,
		})
	}
	if err := emit(Event{Type: "sources", Data: map[string]any{"sources": sources}}); err != nil {
		return err
	}
	return emit(Event{Type: "done", Data: map[string]any{}})
}

func resolveClient(provided *StreamClient, cfg *core.ProjectConfig, fallbackIdx int) (*StreamClient, error) {
	if provided != nil {
		return provided, nil
	}
	llmCfg, err := ResolveLLMConfig(cfg, fallbackIdx)
	if err != nil {
		return nil, err
	}
	return NewStreamClient(llmCfg), nil
}

func emitAskError(emit func(Event) error, err error) error {
	_ = emit(Event{
		Type: "error",
		Data: map[string]any{
			"message": fmt.Sprintf("回答失败：%v", err),
			"hint":    "看 kg serve 的日志；模型地址在 config.yaml 的 agent.ask",
		},
	})
	return nil
}

// BuildContext assembles full entry markdown + 1-hop entry_links neighbors + masked artifact text.
func BuildContext(
	ctx context.Context,
	vaultRoot string,
	hits []retrieval.Hit,
	searcher *retrieval.Searcher,
	roStore *vault.Store,
	useGraph bool,
) string {
	store := roStore
	var closeStore bool
	if useGraph && store == nil && vaultRoot != "" {
		if s, err := vault.OpenReadOnly(ctx, retrieval.IndexDir(vaultRoot)+"/vault.db"); err == nil {
			store = s
			closeStore = true
		}
	}
	if closeStore {
		defer store.Close()
	}

	blocks := make([]string, 0, len(hits))
	for _, h := range hits {
		if h.Kind == "artifact" {
			content := ""
			if searcher != nil {
				content = searcher.ArtifactText(ctx, h.ID, 6000)
			}
			if content == "" {
				content = h.Snippet
			}
			if content == "" {
				content = "(内容不可用)"
			}
			blocks = append(blocks, strings.Join([]string{
				"--- 工件: " + h.ID + " ---",
				"标题: " + h.Title,
				"链接: " + sanitizeShareLink(h.URL),
				"",
				content,
			}, "\n"))
			continue
		}

		content := loadEntryContent(vaultRoot, h.FilePath)
		if content == "" {
			content = h.Snippet
		}
		if content == "" {
			content = "(内容不可用)"
		}

		parts := []string{
			"--- 条目: " + h.ID + " ---",
			"标题: " + h.Title,
			"域: " + h.Domain,
		}
		if useGraph && store != nil && h.ID != "" {
			if neighbors := graphNeighbors(ctx, store, h.ID); len(neighbors) > 0 {
				parts = append(parts, "相关条目: "+strings.Join(neighbors, ", "))
			}
		}
		parts = append(parts, "", content)
		blocks = append(blocks, strings.Join(parts, "\n"))
	}
	return strings.Join(blocks, "\n\n")
}

func sanitizeShareLink(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return "（无）"
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		return "（无）"
	}
	return fmt.Sprintf("%s://%s%s", u.Scheme, u.Hostname(), u.Path)
}

func loadEntryContent(vaultRoot, filePath string) string {
	if filePath == "" {
		return ""
	}
	cand := filePath
	if !filepath.IsAbs(cand) && vaultRoot != "" {
		cand = filepath.Join(vaultRoot, filepath.FromSlash(filePath))
	}
	raw, err := os.ReadFile(cand)
	if err != nil {
		return ""
	}
	return string(raw)
}

func graphNeighbors(ctx context.Context, store *vault.Store, entryID string) []string {
	seen := make(map[string]struct{})
	if out, err := store.OutgoingLinks(ctx, entryID); err == nil {
		for _, l := range out {
			if l.Dst != "" && l.Dst != entryID {
				seen[l.Dst] = struct{}{}
			}
		}
	}
	if in, err := store.IncomingLinks(ctx, entryID); err == nil {
		for _, l := range in {
			if l.Src != "" && l.Src != entryID {
				seen[l.Src] = struct{}{}
			}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	res := make([]string, 0, len(seen))
	for id := range seen {
		res = append(res, id)
	}
	sort.Strings(res)
	if len(res) > 10 {
		res = res[:10]
	}
	return res
}

func autoIngestQA(vaultRoot, question, answer string, cfg *core.ProjectConfig) string {
	if vaultRoot == "" {
		return ""
	}
	entryType := cfg.Fallback.EntryType
	if entryType == "" {
		entryType = "research"
	}
	dirName := core.TypeDirMap[entryType]
	if dirName == "" {
		dirName = "05-Research"
	}
	depth := cfg.Fallback.Depth
	if depth == "" {
		depth = "intermediate"
	}

	title := strings.TrimSpace(question)
	if utf8.RuneCountInString(title) > 60 {
		title = string([]rune(title)[:60])
	}
	title = strings.TrimRight(title, "？?。. ")
	if title == "" {
		title = "qa"
	}
	now := time.Now().UTC()
	slug := slugifyASCII(title)
	if slug == "" {
		slug = "qa"
	}
	entryID := fmt.Sprintf("ke-%s-%s", now.Format("20060102"), slug)
	targetDir := filepath.Join(vaultRoot, dirName)
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return ""
	}
	targetFile := filepath.Join(targetDir, entryID+".md")
	nowISO := now.Format(time.RFC3339)

	content := fmt.Sprintf(`---
id: %s
title: %q
domain:
  - general
type: %s
depth: %s
confidence: 0.6
status: draft
tags:
  - source:fallback
  - domain:general
created: %s
updated: %s
---

## 问题

%s

## 回答

%s
`, entryID, title, entryType, depth, nowISO, nowISO, question, answer)

	if err := os.WriteFile(targetFile, []byte(content), 0o644); err != nil {
		return ""
	}
	return entryID
}

func slugifyASCII(s string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
		if b.Len() >= 32 {
			break
		}
	}
	return strings.Trim(b.String(), "-")
}
