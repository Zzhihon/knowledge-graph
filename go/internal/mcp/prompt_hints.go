package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	"github.com/Zzhihon/knowledge-graph/go/internal/store/memory"
	"github.com/Zzhihon/knowledge-graph/go/internal/store/vault"
)

const (
	defaultPromptHintsAPIURL      = "http://127.0.0.1:8765"
	defaultPromptHintsHTTPTimeout = 300 * time.Millisecond
)

// PromptHintsOptions configures the fast local `kg prompt-hints` UserPromptSubmit hook.
type PromptHintsOptions struct {
	Vault       string
	MemoryDB    string
	CWD         string
	CacheDir    string
	APIURL      string        // optional warm web server base URL (defaults to KG_API_URL or http://127.0.0.1:8765)
	HTTPTimeout time.Duration // timeout for fast /api/typeahead lookup (defaults to 300ms)
	DisableHTTP bool          // force direct OpenRO + gse path (e.g. deterministic offline tests)
	Clock       func() int64
}

var (
	quietPromptRE = regexp.MustCompile(`(?i)^(?:/[a-z0-9_-]+|hi|hello|hey|ok|okay|yes|no|thanks|thank you|thx|done|continue|go|你好|您好|好的|好|嗯|是的|可以|继续|谢谢|收到|明白|了解)[\s!！。.?？~～]*$`)
	hintASCIIWord = regexp.MustCompile(`[a-z0-9][a-z0-9._-]{1,63}`)

	fastStopWords = map[string]struct{}{
		"the": {}, "an": {}, "of": {}, "to": {}, "in": {}, "on": {}, "for": {}, "and": {}, "or": {},
		"is": {}, "are": {}, "be": {}, "with": {}, "how": {}, "what": {}, "why": {}, "which": {},
		"does": {}, "do": {}, "can": {},
		"什么": {}, "怎么": {}, "如何": {}, "为啥": {}, "哪些": {}, "哪个": {}, "哪里": {}, "多少": {}, "是否": {},
		"可以": {}, "可能": {}, "应该": {}, "需要": {}, "一个": {}, "一些": {}, "一下": {}, "没有": {}, "不是": {},
		"就是": {}, "还是": {}, "然后": {}, "所以": {}, "因为": {}, "如果": {}, "但是": {}, "而且": {}, "并且": {},
		"以及": {}, "现在": {}, "之前": {}, "之后": {}, "时候": {}, "问题": {}, "意思": {}, "东西": {}, "情况": {},
		"方面": {}, "一般": {}, "通常": {}, "比较": {}, "主要": {}, "具体": {}, "下面": {}, "上面": {}, "刚才": {},
		"这个": {}, "那个": {}, "这些": {}, "那些": {}, "这样": {}, "那样": {}, "这种": {}, "那种": {}, "我们": {},
		"你们": {}, "他们": {}, "自己": {},
	}
)

type hintEntry struct {
	ID    string
	Title string
}

type hintMemory struct {
	ID      string
	Kind    string
	Content string
}

// fastDedupTerms extracts lowercase ASCII words, non-Han script words (len>=2),
// and CJK 2-rune bigrams without loading the ~200MB embedded gse dictionary.
func fastDedupTerms(text string) []string {
	low := strings.ToLower(text)
	seen := make(map[string]struct{})
	var out []string
	add := func(tok string) {
		tok = strings.TrimSpace(tok)
		if utf8.RuneCountInString(tok) < 2 {
			return
		}
		if _, stop := fastStopWords[tok]; stop {
			return
		}
		if _, dup := seen[tok]; dup {
			return
		}
		seen[tok] = struct{}{}
		out = append(out, tok)
	}

	for _, w := range hintASCIIWord.FindAllString(low, -1) {
		add(w)
	}

	var hanRun []rune
	var otherRun []rune
	flushHan := func() {
		if len(hanRun) >= 2 {
			for i := 0; i < len(hanRun)-1; i++ {
				add(string(hanRun[i : i+2]))
			}
		}
		hanRun = hanRun[:0]
	}
	flushOther := func() {
		if len(otherRun) >= 2 {
			add(string(otherRun))
		}
		otherRun = otherRun[:0]
	}

	for _, r := range low {
		switch {
		case unicode.Is(unicode.Han, r):
			flushOther()
			hanRun = append(hanRun, r)
		case r > unicode.MaxASCII && unicode.IsLetter(r):
			flushHan()
			otherRun = append(otherRun, r)
		default:
			flushHan()
			flushOther()
		}
	}
	flushHan()
	flushOther()
	return out
}

func fastOverlapTokens(text string) map[string]struct{} {
	terms := fastDedupTerms(text)
	out := make(map[string]struct{}, len(terms))
	for _, t := range terms {
		out[t] = struct{}{}
	}
	return out
}

func promptTitleTokens(text string) map[string]struct{} {
	out := make(map[string]struct{})
	add := func(raw string) {
		tok := strings.ToLower(strings.TrimSpace(raw))
		if utf8.RuneCountInString(tok) < 2 {
			return
		}
		hasAlnum := false
		for _, r := range tok {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				hasAlnum = true
				break
			}
		}
		if hasAlnum {
			out[tok] = struct{}{}
		}
	}
	for _, tok := range core.Tokenize(text) {
		add(tok)
	}
	for _, word := range hintASCIIWord.FindAllString(strings.ToLower(text), -1) {
		add(word)
	}
	return out
}

func hasTokenOverlap(a, b map[string]struct{}) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	if len(a) > len(b) {
		a, b = b, a
	}
	for tok := range a {
		if _, ok := b[tok]; ok {
			return true
		}
	}
	return false
}

func resolveHintsCacheDir(override string) string {
	if s := strings.TrimSpace(override); s != "" {
		return core.ExpandUser(s)
	}
	if env := strings.TrimSpace(os.Getenv("KG_PROMPT_HINTS_CACHE_DIR")); env != "" {
		return core.ExpandUser(env)
	}
	return core.ExpandUser("~/.cache/kg-prompt-hints")
}

func resolvePromptHintsAPIURL(override string) string {
	if s := strings.TrimSpace(override); s != "" {
		return strings.TrimRight(s, "/")
	}
	if env := strings.TrimSpace(os.Getenv("KG_API_URL")); env != "" {
		return strings.TrimRight(env, "/")
	}
	return defaultPromptHintsAPIURL
}

type typeaheadHTTPResponse struct {
	Results []struct {
		ID    string `json:"id"`
		Title string `json:"title"`
		Kind  string `json:"kind"`
	} `json:"results"`
	Error any `json:"error"`
}

// queryTypeaheadHTTP tries the warm local kg web server first so cold CLI hook
// invocations skip loading the ~200MB gse segmentation dictionary.
func queryTypeaheadHTTP(
	ctx context.Context,
	apiURL string,
	prompt string,
	fastTokens map[string]struct{},
	timeout time.Duration,
	limit int,
) ([]hintEntry, bool) {
	if strings.TrimSpace(apiURL) == "" {
		return nil, false
	}
	if timeout <= 0 {
		timeout = defaultPromptHintsHTTPTimeout
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	endpoint := fmt.Sprintf("%s/api/typeahead?q=%s&limit=10", apiURL, url.QueryEscape(prompt))
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, false
	}
	req.Header.Set("Accept", "application/json")

	client := &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy: nil, // Never route loopback through system/Clash proxy.
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	if err != nil {
		return nil, false
	}
	var decoded typeaheadHTTPResponse
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, false
	}
	if decoded.Error != nil {
		return nil, false
	}

	seen := make(map[string]struct{}, limit)
	var matches []hintEntry
	for _, r := range decoded.Results {
		if r.Kind != "" && r.Kind != "entry" {
			continue
		}
		id := strings.TrimSpace(r.ID)
		title := strings.Join(strings.Fields(r.Title), " ")
		if id == "" || title == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		if !hasTokenOverlap(fastTokens, fastOverlapTokens(title)) {
			continue
		}
		matches = append(matches, hintEntry{ID: id, Title: title})
		if len(matches) >= limit {
			break
		}
	}
	return matches, true
}

func queryVaultTitleHints(ctx context.Context, vaultRoot, prompt string, promptTokens map[string]struct{}, limit int) []hintEntry {
	vaultDB := filepath.Join(indexDirFor(vaultRoot), "vault.db")
	vStore, err := vault.OpenReadOnly(ctx, vaultDB)
	if err != nil {
		return nil
	}
	defer vStore.Close()

	toks := core.Tokenize(prompt)
	if len(toks) == 0 {
		for t := range promptTokens {
			toks = append(toks, t)
		}
	}
	bm25Hits, err := vStore.BM25Chunks(ctx, toks, 25, vault.ChunkFilter{IncludeInactive: false})
	if err != nil || len(bm25Hits) == 0 {
		return nil
	}

	chunkIDs := make([]string, len(bm25Hits))
	for i, h := range bm25Hits {
		chunkIDs[i] = h.ChunkID
	}

	metaByChunk := make(map[string]hintEntry, len(chunkIDs))
	ph := strings.Repeat("?,", len(chunkIDs))
	ph = ph[:len(ph)-1]
	args := make([]any, len(chunkIDs))
	for i, id := range chunkIDs {
		args[i] = id
	}
	rows, err := vStore.DB().QueryContext(
		ctx,
		"SELECT chunk_id, entry_id, title FROM chunks WHERE chunk_id IN ("+ph+")",
		args...,
	)
	if err != nil {
		return nil
	}
	defer rows.Close()
	for rows.Next() {
		var cid, eid, title string
		if err := rows.Scan(&cid, &eid, &title); err == nil {
			metaByChunk[cid] = hintEntry{
				ID:    strings.TrimSpace(eid),
				Title: strings.Join(strings.Fields(title), " "),
			}
		}
	}

	seenEntries := make(map[string]struct{}, limit)
	var matches []hintEntry
	for _, cid := range chunkIDs {
		item, ok := metaByChunk[cid]
		if !ok || item.ID == "" || item.Title == "" {
			continue
		}
		if _, dup := seenEntries[item.ID]; dup {
			continue
		}
		seenEntries[item.ID] = struct{}{}
		if !hasTokenOverlap(promptTokens, promptTitleTokens(item.Title)) {
			continue
		}
		matches = append(matches, item)
		if len(matches) >= limit {
			break
		}
	}
	return matches
}

func queryMemoryHints(
	ctx context.Context,
	vaultRoot, memDBPath, cwd, prompt string,
	promptTokens map[string]struct{},
	useFastOverlap bool,
	now int64,
	limit int,
) []hintMemory {
	if strings.TrimSpace(cwd) == "" {
		return nil
	}
	cfg, err := core.LoadBoundariesConfig(vaultRoot)
	if err != nil || cfg == nil || len(cfg.Boundaries) == 0 {
		return nil
	}
	match := memory.ResolveCWD(cwd, cfg)
	if match == nil {
		return nil
	}
	if strings.TrimSpace(memDBPath) == "" {
		memDBPath = core.VaultPaths(vaultRoot).MemoryDB
	}
	mStore, err := memory.OpenReadOnly(ctx, memDBPath)
	if err != nil {
		return nil
	}
	defer mStore.Close()

	hits, err := mStore.Recall(ctx, memory.RecallOptions{
		Query:             prompt,
		Boundary:          match.Boundary,
		Project:           match.Project,
		Limit:             limit,
		IncludeCandidates: false,
		Now:               now,
	})
	if err != nil || len(hits) == 0 {
		return nil
	}

	var out []hintMemory
	for _, h := range hits {
		candidateText := h.Memory.Content
		if h.Memory.CanonicalKey != nil {
			candidateText += " " + *h.Memory.CanonicalKey
		}
		var candTokens map[string]struct{}
		if useFastOverlap {
			candTokens = fastOverlapTokens(candidateText)
		} else {
			candTokens = promptTitleTokens(candidateText)
		}
		if !hasTokenOverlap(promptTokens, candTokens) {
			continue
		}
		out = append(out, hintMemory{
			ID:      h.Memory.ID,
			Kind:    h.Memory.Kind,
			Content: strings.Join(strings.Fields(cutText(h.Memory.Content, 120)), " "),
		})
	}
	return out
}

// RunPromptHints executes the `UserPromptSubmit` hook: reads JSON from `in`,
// tries the warm local `/api/typeahead` HTTP endpoint first (300ms timeout,
// zero proxy, zero gse dictionary load) and seamlessly falls back to direct
// `vault.db` + `memory.db` `OpenRO` queries, enforces per-session `.seen`
// dedup markers (`0600`, `O_EXCL`, symlink-safe), and writes exact hook JSON
// to `out`. Always fails silently (never blocks the host agent).
func RunPromptHints(ctx context.Context, opts PromptHintsOptions, in io.Reader, out io.Writer) {
	if in == nil || out == nil {
		return
	}
	raw, err := io.ReadAll(io.LimitReader(in, 1<<20))
	if err != nil || len(raw) == 0 {
		return
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil || payload == nil {
		return
	}

	prompt, ok := payload["prompt"].(string)
	if !ok || strings.TrimSpace(prompt) == "" {
		return
	}
	sessionID, ok := payload["session_id"].(string)
	if !ok || strings.TrimSpace(sessionID) == "" {
		return
	}

	trimmedPrompt := strings.TrimSpace(prompt)
	if quietPromptRE.MatchString(trimmedPrompt) {
		return
	}

	fastTokens := fastOverlapTokens(trimmedPrompt)
	if len(fastTokens) == 0 {
		return
	}

	cacheDir := resolveHintsCacheDir(opts.CacheDir)
	sum := sha256.Sum256([]byte(sessionID))
	marker := filepath.Join(cacheDir, hex.EncodeToString(sum[:])+".seen")

	// Use Lstat before any HTTP/DB/dictionary work so repeat turns & symlinks exit in <1ms.
	if _, statErr := os.Lstat(marker); statErr == nil {
		return
	}

	vaultRoot := strings.TrimSpace(opts.Vault)
	if vaultRoot == "" {
		discovered, discErr := core.DiscoverVault("")
		if discErr != nil {
			return
		}
		vaultRoot = discovered
	} else {
		vaultRoot = core.VaultPaths(vaultRoot).VaultRoot
	}

	cwd := strings.TrimSpace(opts.CWD)
	if cwd == "" {
		if s, ok := payload["cwd"].(string); ok && strings.TrimSpace(s) != "" {
			cwd = s
		} else if paths, ok := payload["workspacePaths"].([]any); ok {
			for _, item := range paths {
				if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
					cwd = s
					break
				}
			}
		}
	}

	now := time.Now().Unix()
	if opts.Clock != nil {
		now = opts.Clock()
	}

	var (
		vaultMatches   []hintEntry
		usedHTTP       bool
		overlapTokens  = fastTokens
		useFastOverlap = true
	)
	if !opts.DisableHTTP {
		apiURL := resolvePromptHintsAPIURL(opts.APIURL)
		vaultMatches, usedHTTP = queryTypeaheadHTTP(ctx, apiURL, trimmedPrompt, fastTokens, opts.HTTPTimeout, 5)
	}
	if !usedHTTP {
		promptTokens := promptTitleTokens(trimmedPrompt)
		if len(promptTokens) == 0 {
			return
		}
		overlapTokens = promptTokens
		useFastOverlap = false
		vaultMatches = queryVaultTitleHints(ctx, vaultRoot, trimmedPrompt, promptTokens, 5)
	}

	memMatches := queryMemoryHints(ctx, vaultRoot, opts.MemoryDB, cwd, trimmedPrompt, overlapTokens, useFastOverlap, now, 3)

	if len(vaultMatches) == 0 && len(memMatches) == 0 {
		return
	}

	scrubber := core.ScrubberFor(vaultRoot)
	var sections []string
	if len(vaultMatches) > 0 {
		lines := make([]string, 0, len(vaultMatches)+1)
		lines = append(lines, "Related knowledge graph entries (retrieve them if useful):")
		for _, m := range vaultMatches {
			lines = append(lines, fmt.Sprintf("- %s (id: %s)", scrubber.Text(m.Title), m.ID))
		}
		sections = append(sections, strings.Join(lines, "\n"))
	}
	if len(memMatches) > 0 {
		lines := make([]string, 0, len(memMatches)+1)
		lines = append(lines, "Related memories (use memory_read for details):")
		for _, m := range memMatches {
			lines = append(lines, fmt.Sprintf("- [%s] %s (id: %s)", m.Kind, scrubber.Text(m.Content), m.ID))
		}
		sections = append(sections, strings.Join(lines, "\n"))
	}

	contextText := strings.Join(sections, "\n\n")
	encoded, err := MarshalCompactJSON(map[string]any{
		"hookSpecificOutput": map[string]any{
			"hookEventName":     "UserPromptSubmit",
			"additionalContext": contextText,
		},
	})
	if err != nil {
		return
	}

	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return
	}
	f, err := os.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		// Competing writer won the race, symlink exists, or unwritable dir: exit silently.
		return
	}
	_ = f.Close()

	if _, err := out.Write(append(encoded, '\n')); err != nil {
		_ = os.Remove(marker)
	}
}
