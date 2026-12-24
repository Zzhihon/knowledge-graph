package core

import (
	"regexp"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/go-ego/gse"
)

// Stop words matching kg/retrieval/text.py::_STOP_WORDS.
var stopWords = func() map[string]struct{} {
	const raw = `
的 了 是 在 和 与 及 或 也 都 就 还 又 而 但 被 把 让 给 对
从 向 到 为 以 于 之 其 这 那 这个 那个 这些 那些 这样 那样 这种
那种 什么 怎么 怎么样 怎样 如何 为什么 为何 哪些 哪个 哪里 多少 是否
能不能 有没有 可以 可能 应该 需要 要 会 能 吗 呢 吧 啊 呀 嘛 哦
么 我 你 他 她 它 我们 你们 他们 咱们 自己 一个 一些 一下 有 没有
没 不 不是 很 更 最 再 又 就是 还是 然后 所以 因为 如果 但是 而且
并且 以及 现在 之前 之后 时候 里 上 下 中 个 些 等 啥 呗 原因
问题 意思 东西 情况 方面 一般 通常 比较 主要 具体 下面 上面 刚才
the a an of to in on for and or is are
be with how what why which does do can
`
	m := make(map[string]struct{})
	for _, w := range strings.Fields(raw) {
		m[w] = struct{}{}
	}
	return m
}()

var asciiTermRE = regexp.MustCompile(`[a-z0-9][a-z0-9._-]{1,63}`)

var (
	segOnce sync.Once
	segMu   sync.RWMutex
	segInst gse.Segmenter
)

func getSegmenter() *gse.Segmenter {
	segOnce.Do(func() {
		segInst.SkipLog = true
		// Embedded Simplified Chinese dictionary compiled directly into the static binary.
		_ = segInst.LoadDictEmbed("zh_s")
	})
	return &segInst
}

func isOnlyPunctOrSpace(s string) bool {
	if s == "" {
		return true
	}
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

// AddTerms teaches the CJK segmenter domain terms (e.g. entry tags) so they are
// not split apart during search tokenization.
func AddTerms(terms []string) {
	seg := getSegmenter()
	segMu.Lock()
	defer segMu.Unlock()
	for _, raw := range terms {
		term := strings.ToLower(strings.TrimSpace(raw))
		n := utf8.RuneCountInString(term)
		if n >= 2 && n <= 30 && !isOnlyPunctOrSpace(term) {
			_ = seg.AddToken(term, 2000)
		}
	}
}

// Tokenize performs Chinese-aware search-mode segmentation, lower-casing, and
// stop-word / punctuation removal (parity with kg/retrieval/text.py::tokenize).
func Tokenize(text string) []string {
	cleaned := strings.ToLower(strings.TrimSpace(text))
	if cleaned == "" {
		return nil
	}
	seg := getSegmenter()
	segMu.RLock()
	rawTokens := seg.CutSearch(cleaned, true)
	segMu.RUnlock()

	out := make([]string, 0, len(rawTokens))
	for _, tok := range rawTokens {
		tok = strings.TrimSpace(tok)
		if tok == "" || isOnlyPunctOrSpace(tok) {
			continue
		}
		if _, isStop := stopWords[tok]; isStop {
			continue
		}
		out = append(out, tok)
	}
	return out
}

// ComputeMemoryTokens produces space-separated FTS5 tokens matching
// kg/memory/service.py::compute_tokens (Chinese search tokens + ASCII identifiers).
func ComputeMemoryTokens(text string) string {
	toks := Tokenize(text)
	seen := make(map[string]struct{}, len(toks)+8)
	for _, t := range toks {
		seen[t] = struct{}{}
	}
	for _, term := range asciiTermRE.FindAllString(strings.ToLower(text), -1) {
		if _, ok := seen[term]; !ok {
			seen[term] = struct{}{}
			toks = append(toks, term)
		}
	}
	return strings.Join(toks, " ")
}

// BuildFTSQuery constructs a safe quoted FTS5 OR-query from pre-tokenized terms,
// matching kg/retrieval/sqlite_store.py::build_fts_query.
func BuildFTSQuery(tokens []string) string {
	seen := make(map[string]struct{}, len(tokens))
	parts := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		cleaned := strings.TrimSpace(tok)
		if cleaned == "" {
			continue
		}
		if _, ok := seen[cleaned]; ok {
			continue
		}
		seen[cleaned] = struct{}{}
		escaped := strings.ReplaceAll(cleaned, `"`, `""`)
		parts = append(parts, `"`+escaped+`"`)
	}
	return strings.Join(parts, " OR ")
}
