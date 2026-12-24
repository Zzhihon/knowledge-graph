package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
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

// PromptHintsOptions configures the fast local `kg prompt-hints` UserPromptSubmit hook.
type PromptHintsOptions struct {
	Vault    string
	MemoryDB string
	CWD      string
	CacheDir string
	Clock    func() int64
}

var (
	quietPromptRE = regexp.MustCompile(`(?i)^(?:/[a-z0-9_-]+|hi|hello|hey|ok|okay|yes|no|thanks|thank you|thx|done|continue|go|你好|您好|好的|好|嗯|是的|可以|继续|谢谢|收到|明白|了解)[\s!！。.?？~～]*$`)
	hintASCIIWord = regexp.MustCompile(`[a-z0-9][a-z0-9._-]{1,63}`)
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
		if !hasTokenOverlap(promptTokens, promptTitleTokens(candidateText)) {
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
// queries `vault.db` + `memory.db` strictly via `OpenRO` with sub-20ms latency,
// enforces per-session `.seen` dedup markers (`0600`, `O_EXCL`, symlink-safe),
// and writes exact hook JSON to `out`. Always fails silently (never returns an
// error that blocks the host agent).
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

	promptTokens := promptTitleTokens(trimmedPrompt)
	if len(promptTokens) == 0 {
		return
	}

	cacheDir := resolveHintsCacheDir(opts.CacheDir)
	sum := sha256.Sum256([]byte(sessionID))
	marker := filepath.Join(cacheDir, hex.EncodeToString(sum[:])+".seen")

	// Use Lstat so symlinks are detected and never followed.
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

	vaultMatches := queryVaultTitleHints(ctx, vaultRoot, trimmedPrompt, promptTokens, 5)
	memMatches := queryMemoryHints(ctx, vaultRoot, opts.MemoryDB, cwd, trimmedPrompt, promptTokens, now, 3)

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
