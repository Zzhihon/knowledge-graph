package plane

import (
	"crypto/sha1"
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
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	planeStore "github.com/Zzhihon/knowledge-graph/go/internal/store/plane"
)

const (
	ArtifactsSource      = "artifacts"
	ArtifactMaxBytes     = 2_000_000
	ArtifactExpiryWarnS  = 3 * planeStore.Day
	ClaudeImportStaleS   = 2 * planeStore.Day
	OrcaMaxPages         = 20
	RulePublicSensitive  = "artifact.public_sensitive"
	RuleArtifactExpiring = "artifact.expiring"
)

var (
	defaultOrcaShareGlobs = []string{"~/Library/Application Support/orca/profiles/*/artifact-shares.json"}
	claudeArtifactURLRE   = regexp.MustCompile(`^https://claude\.ai/(?:code/)?artifacts?/([A-Za-z0-9_-]+)/?$`)
	uuidSegmentRE         = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	artifactVisibilities  = map[string]bool{"public": true, "private": true, "local": true}
	htmlSkipTags          = map[string]bool{
		"script": true, "style": true, "noscript": true, "template": true,
		"iframe": true, "object": true, "canvas": true,
	}
	htmlBlockTags = map[string]bool{
		"p": true, "div": true, "section": true, "article": true, "header": true,
		"footer": true, "main": true, "aside": true, "nav": true, "li": true,
		"ul": true, "ol": true, "table": true, "tr": true, "h1": true, "h2": true,
		"h3": true, "h4": true, "h5": true, "h6": true, "pre": true, "blockquote": true,
		"figure": true, "figcaption": true, "br": true, "hr": true, "dt": true,
		"dd": true, "details": true, "summary": true, "text": true,
	}
	horizSpaceRE = regexp.MustCompile(`[ \t\r\f\v\x{00A0}]+`)
	tripleNLRE   = regexp.MustCompile(`\n{3,}`)
)

// ── Config (.kg/plane/artifacts.yaml) ─────────────────────────────────────────

type ArtifactLocalSpec struct {
	Path     string
	Origin   string
	Patterns []string
}

type ArtifactsSpec struct {
	Local           []ArtifactLocalSpec
	Orca            bool
	OrcaShares      []string
	ClaudeImport    string
	InternalDomains []string
	PreviewRoots    []string
	MaxBytes        int
}

// LoadArtifactsSpec loads `<vault>/.kg/plane/artifacts.yaml` with Python parity defaults.
func LoadArtifactsSpec(vault string) *ArtifactsSpec {
	spec := &ArtifactsSpec{
		Local: []ArtifactLocalSpec{
			{
				Path:     core.ExpandUser("~/.answer-me-with-html/pages"),
				Origin:   "answer-me-with-html",
				Patterns: []string{"*.html"},
			},
		},
		Orca:       true,
		OrcaShares: append([]string(nil), defaultOrcaShareGlobs...),
		MaxBytes:   ArtifactMaxBytes,
	}
	if vault != "" {
		spec.ClaudeImport = filepath.Join(core.VaultPaths(vault).PlaneDir, "claude-artifacts.json")
	}

	if vault == "" {
		return spec
	}
	rawBytes, err := os.ReadFile(core.VaultPaths(vault).ArtifactsConfig)
	if errors.Is(err, os.ErrNotExist) {
		return spec
	}
	if err != nil || len(strings.TrimSpace(string(rawBytes))) == 0 {
		return spec
	}
	var raw map[string]any
	if err := yaml.Unmarshal(rawBytes, &raw); err != nil || raw == nil {
		return spec
	}

	if localAny, exists := raw["local"]; exists {
		spec.Local = nil
		if list, ok := localAny.([]any); ok {
			for _, itemAny := range list {
				switch item := itemAny.(type) {
				case string:
					spec.Local = append(spec.Local, ArtifactLocalSpec{
						Path:     core.ExpandUser(item),
						Origin:   "local",
						Patterns: []string{"*.html"},
					})
				case map[string]any:
					p := core.ExpandUser(mapString(item, "path"))
					origin := mapString(item, "origin")
					if origin == "" {
						origin = "local"
					}
					var pats []string
					switch g := item["glob"].(type) {
					case string:
						if g != "" {
							pats = []string{g}
						}
					case []any:
						pats = toStringList(g)
					}
					if len(pats) == 0 {
						pats = []string{"*.html"}
					}
					spec.Local = append(spec.Local, ArtifactLocalSpec{
						Path:     p,
						Origin:   origin,
						Patterns: pats,
					})
				}
			}
		}
	}

	if orca, ok := raw["orca"].(map[string]any); ok {
		if b, has := mapBool(orca, "enabled"); has {
			spec.Orca = b
		}
		if shares := toStringList(orca["shares"]); len(shares) > 0 {
			spec.OrcaShares = shares
		}
	}
	if claude, ok := raw["claude"].(map[string]any); ok {
		if impAny, exists := claude["import"]; exists {
			if impAny == nil || fmt.Sprint(impAny) == "" {
				spec.ClaudeImport = ""
			} else {
				p := core.ExpandUser(fmt.Sprint(impAny))
				if !filepath.IsAbs(p) {
					p = filepath.Join(core.VaultPaths(vault).PlaneDir, p)
				}
				spec.ClaudeImport = p
			}
		}
	}
	if sens, ok := raw["sensitive"].(map[string]any); ok {
		spec.InternalDomains = toStringList(sens["internal_domains"])
	}
	for _, r := range toStringList(raw["preview_roots"]) {
		spec.PreviewRoots = append(spec.PreviewRoots, core.ExpandUser(r))
	}
	if mb, ok := mapInt(raw, "max_bytes"); ok && mb > 0 {
		spec.MaxBytes = mb
	}
	return spec
}

// ── Pure-Go HTML to text stripper ─────────────────────────────────────────────

// HTMLToText extracts `<title>` (falling back to first `<h1>`) and visible text.
func HTMLToText(src string) (string, string) {
	var parts, titleBuf, h1Buf strings.Builder
	skipDepth := 0
	inTitle := false
	inH1 := false

	i := 0
	n := len(src)
	for i < n {
		if src[i] == '<' {
			// Skip HTML comments <!-- ... -->
			if strings.HasPrefix(src[i:], "<!--") {
				end := strings.Index(src[i+4:], "-->")
				if end < 0 {
					break
				}
				i = i + 4 + end + 3
				continue
			}
			closeIdx := strings.IndexByte(src[i+1:], '>')
			if closeIdx < 0 {
				break
			}
			tagContent := strings.TrimSpace(src[i+1 : i+1+closeIdx])
			i = i + 1 + closeIdx + 1
			if tagContent == "" || tagContent[0] == '!' || tagContent[0] == '?' {
				continue
			}
			isEnd := strings.HasPrefix(tagContent, "/")
			isSelfClosing := strings.HasSuffix(tagContent, "/")
			if isEnd {
				tagContent = strings.TrimSpace(tagContent[1:])
			}
			if isSelfClosing {
				tagContent = strings.TrimSpace(tagContent[:len(tagContent)-1])
			}
			fields := strings.Fields(tagContent)
			if len(fields) == 0 {
				continue
			}
			tag := strings.ToLower(fields[0])
			if isEnd {
				if tag == "title" {
					inTitle = false
				} else if htmlSkipTags[tag] && skipDepth > 0 {
					skipDepth--
				}
				if tag == "h1" {
					inH1 = false
				}
				if htmlBlockTags[tag] {
					parts.WriteByte('\n')
				}
			} else {
				if !isSelfClosing {
					if tag == "title" {
						inTitle = true
					} else if htmlSkipTags[tag] {
						skipDepth++
					}
					if tag == "h1" {
						inH1 = true
					}
				}
				if htmlBlockTags[tag] {
					parts.WriteByte('\n')
				} else if tag == "td" || tag == "th" {
					parts.WriteByte(' ')
				}
			}
			continue
		}

		nextLT := strings.IndexByte(src[i:], '<')
		var chunk string
		if nextLT < 0 {
			chunk = src[i:]
			i = n
		} else {
			chunk = src[i : i+nextLT]
			i += nextLT
		}
		decoded := html.UnescapeString(chunk)
		if inTitle {
			titleBuf.WriteString(decoded)
			continue
		}
		if skipDepth > 0 {
			continue
		}
		if inH1 {
			h1Buf.WriteString(decoded)
		}
		parts.WriteString(decoded)
	}

	title := squeezeHTMLText(titleBuf.String())
	if title == "" {
		title = squeezeHTMLText(h1Buf.String())
	}
	title = strings.ReplaceAll(title, "\n", " ")
	return title, squeezeHTMLText(parts.String())
}

func squeezeHTMLText(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSpace(horizSpaceRE.ReplaceAllString(line, " "))
	}
	joined := strings.Join(lines, "\n")
	return strings.TrimSpace(tripleNLRE.ReplaceAllString(joined, "\n\n"))
}

func readArtifactFileText(filePath string, maxBytes int) (title string, body string, raw []byte, err error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", "", nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, int64(maxBytes)))
	if err != nil {
		return "", "", nil, err
	}
	ext := strings.ToLower(filepath.Ext(filePath))
	text := string(data)
	if ext == ".html" || ext == ".htm" {
		t, b := HTMLToText(text)
		return t, b, data, nil
	}
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "# ") {
			title = strings.TrimSpace(line[2:])
			break
		}
	}
	return title, strings.TrimSpace(text), data, nil
}

// ── Artifact entry & adapters ─────────────────────────────────────────────────

type ArtifactEntry struct {
	Adapter    string
	LocalID    string
	Title      string
	Origin     string
	Visibility string
	URL        string
	LocalFile  string
	CreatedAt  *int64
	UpdatedAt  *int64
	ExpiresAt  *int64
	Project    string
	Session    string
	Extra      map[string]any
}

func (e ArtifactEntry) ID() (string, error) {
	return planeStore.MakeID("artifact", e.Adapter, e.LocalID)
}

func parseFlexTime(raw any) *int64 {
	if raw == nil {
		return nil
	}
	switch x := raw.(type) {
	case int:
		v := int64(x)
		if v > 1e11 {
			v /= 1000
		}
		return &v
	case int64:
		v := x
		if v > 1e11 {
			v /= 1000
		}
		return &v
	case float64:
		v := int64(x)
		if v > 1e11 {
			v /= 1000
		}
		return &v
	case string:
		return parseISOEpoch(x)
	default:
		return nil
	}
}

type originGuesser struct {
	capture  *SessionCaptureCfg
	children map[string][]string
}

func newOriginGuesser(vault string) *originGuesser {
	g := &originGuesser{children: map[string][]string{}}
	if vault != "" {
		if cfg, err := LoadSessionCaptureConfig(vault); err == nil {
			g.capture = cfg
		}
	}
	return g
}

func (g *originGuesser) slugProject(slug string) string {
	if g.capture == nil {
		return ""
	}
	for _, root := range g.capture.Allow {
		if !root.Container {
			continue
		}
		encoded := strings.NewReplacer("/", "-", ".", "-").Replace(root.Path)
		if !strings.HasPrefix(slug, encoded+"-") {
			continue
		}
		rest := slug[len(encoded)+1:]
		kids, ok := g.children[root.Path]
		if !ok {
			if entries, err := os.ReadDir(root.Path); err == nil {
				for _, e := range entries {
					if e.IsDir() {
						kids = append(kids, e.Name())
					}
				}
				sort.Slice(kids, func(i, j int) bool { return len(kids[i]) > len(kids[j]) })
			}
			g.children[root.Path] = kids
		}
		for _, name := range kids {
			flat := strings.ReplaceAll(name, ".", "-")
			if rest == flat || strings.HasPrefix(rest, flat+"-") {
				return name
			}
		}
	}
	return ""
}

func (g *originGuesser) guess(filePath string) (project, session string) {
	parts := strings.Split(filepath.Clean(filePath), string(os.PathSeparator))
	for i := 1; i < len(parts); i++ {
		if uuidSegmentRE.MatchString(parts[i]) && strings.HasPrefix(parts[i-1], "-") {
			if sid, err := planeStore.MakeID("session", "claude", parts[i]); err == nil {
				session = sid
			}
			project = g.slugProject(parts[i-1])
			break
		}
	}
	if project == "" && g.capture != nil {
		project = ProjectFor(filepath.Dir(filePath), g.capture)
	}
	if project == "" {
		home, _ := os.UserHomeDir()
		dir := filepath.Dir(filePath)
		for {
			if dir == "" || dir == home || dir == filepath.Dir(dir) {
				break
			}
			if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
				project = filepath.Base(dir)
				break
			}
			dir = filepath.Dir(dir)
		}
	}
	return project, session
}

func parseOrcaArtifactList(text string) ([]map[string]any, string, error) {
	var parsed any
	if err := json.Unmarshal([]byte(text), &parsed); err != nil {
		return nil, "", err
	}
	var result map[string]any
	switch x := parsed.(type) {
	case map[string]any:
		if okVal, exists := mapBool(x, "ok"); exists && !okVal {
			msg := mapString(x, "error")
			if msg == "" {
				msg = "orca 返回 ok=false"
			}
			return nil, "", errors.New(msg)
		}
		if inner, ok := x["result"].(map[string]any); ok {
			result = inner
		} else {
			result = x
		}
	case []any:
		result = map[string]any{"artifacts": x}
	default:
		return nil, "", errors.New("unexpected orca output")
	}
	rawItems, _ := result["artifacts"].([]any)
	items := make([]map[string]any, 0, len(rawItems))
	for _, it := range rawItems {
		if m, ok := it.(map[string]any); ok {
			items = append(items, m)
		}
	}
	cursor := mapString(result, "nextCursor")
	if cursor == "" {
		cursor = mapString(result, "cursor")
	}
	return items, cursor, nil
}

func loadOrcaShares(patterns []string) map[string]string {
	found := map[string]string{}
	for _, pat := range patterns {
		matches, _ := filepath.Glob(core.ExpandUser(pat))
		sort.Strings(matches)
		for _, file := range matches {
			raw, err := os.ReadFile(file)
			if err != nil {
				continue
			}
			var parsed map[string]any
			if json.Unmarshal(raw, &parsed) != nil {
				continue
			}
			shares, _ := parsed["shares"].(map[string]any)
			for p, sAny := range shares {
				sm, ok := sAny.(map[string]any)
				if !ok {
					continue
				}
				if slug := mapString(sm, "slug"); slug != "" && p != "" {
					found[slug] = p
				}
			}
		}
	}
	return found
}

func buildOrcaEntries(items []map[string]any, shares map[string]string) ([]ArtifactEntry, int) {
	var entries []ArtifactEntry
	skipped := 0
	for _, item := range items {
		art := item
		if inner, ok := item["artifact"].(map[string]any); ok {
			art = inner
		}
		slug := mapString(art, "slug")
		if err := planeStore.CheckPart(slug); err != nil {
			skipped++
			continue
		}
		if art["deletedAt"] != nil && fmt.Sprint(art["deletedAt"]) != "" {
			continue
		}
		localFile := ""
		if src := shares[slug]; src != "" {
			if info, err := os.Stat(src); err == nil && !info.IsDir() {
				localFile = src
			}
		}
		title := mapString(art, "title")
		if title == "" {
			title = mapString(art, "originalFileName")
		}
		if title == "" {
			title = slug
		}
		entries = append(entries, ArtifactEntry{
			Adapter:    "orca",
			LocalID:    slug,
			Title:      title,
			Origin:     "orca",
			Visibility: "public",
			URL:        mapString(item, "shareUrl"),
			LocalFile:  localFile,
			CreatedAt:  parseFlexTime(art["createdAt"]),
			UpdatedAt:  parseFlexTime(art["updatedAt"]),
			ExpiresAt:  parseFlexTime(art["expiresAt"]),
			Extra: map[string]any{
				"file_name":    art["originalFileName"],
				"bytes":        art["byteSize"],
				"version":      art["version"],
				"content_type": art["sourceContentType"],
			},
		})
	}
	return entries, skipped
}

func matchLocalFiles(folder string, pattern string) []string {
	if !strings.Contains(pattern, "**") {
		matches, _ := filepath.Glob(filepath.Join(folder, pattern))
		sort.Strings(matches)
		return matches
	}
	// Support recursive patterns such as "**/*.md" or "sub/**/*.html".
	suffixPat := filepath.Base(pattern)
	var matches []string
	_ = filepath.WalkDir(folder, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if ok, _ := filepath.Match(suffixPat, d.Name()); ok {
			matches = append(matches, p)
		}
		return nil
	})
	sort.Strings(matches)
	return matches
}

func buildLocalEntries(folder ArtifactLocalSpec, maxBytes int) []ArtifactEntry {
	var entries []ArtifactEntry
	seen := map[string]bool{}
	for _, pat := range folder.Patterns {
		for _, p := range matchLocalFiles(folder.Path, pat) {
			realPath, err := resolveAbsReal(p)
			if err != nil {
				realPath = p
			}
			if seen[realPath] {
				continue
			}
			info, err := os.Stat(realPath)
			if err != nil || info.IsDir() {
				continue
			}
			seen[realPath] = true
			previewLimit := maxBytes
			if previewLimit > 200_000 {
				previewLimit = 200_000
			}
			title, _, _, _ := readArtifactFileText(realPath, previewLimit)
			if title == "" {
				title = strings.TrimSuffix(filepath.Base(realPath), filepath.Ext(realPath))
			}
			sum := sha1.Sum([]byte(realPath))
			digest := hex.EncodeToString(sum[:])[:16]
			mtime := info.ModTime().Unix()
			created := mtime
			entries = append(entries, ArtifactEntry{
				Adapter:    "local",
				LocalID:    digest,
				Title:      title,
				Origin:     folder.Origin,
				Visibility: "local",
				LocalFile:  realPath,
				CreatedAt:  &created,
				UpdatedAt:  &mtime,
				Extra: map[string]any{
					"file_name": filepath.Base(realPath),
					"bytes":     info.Size(),
				},
			})
		}
	}
	return entries
}

func parseClaudeImport(raw map[string]any) ([]ArtifactEntry, *int64, []string, error) {
	ver, ok := mapInt(raw, "version")
	if !ok || ver != 1 {
		return nil, nil, nil, errors.New("claude-artifacts.json 不是 version 1 的格式")
	}
	var entries []ArtifactEntry
	var problems []string
	items, _ := raw["items"].([]any)
	for i, itAny := range items {
		it, _ := itAny.(map[string]any)
		rawURL := mapString(it, "url")
		m := claudeArtifactURLRE.FindStringSubmatch(rawURL)
		if len(m) < 2 {
			problems = append(problems, fmt.Sprintf("第 %d 项的 url 不是 claude.ai 工件链接", i+1))
			continue
		}
		vis := mapString(it, "visibility")
		if !artifactVisibilities[vis] {
			vis = "private"
		}
		localFile := ""
		if f := mapString(it, "file"); f != "" {
			exp := core.ExpandUser(f)
			if info, err := os.Stat(exp); err == nil && !info.IsDir() {
				localFile = exp
			}
		}
		title := mapString(it, "title")
		if title == "" {
			title = m[1]
		}
		scope := mapString(it, "scope")
		if scope == "" {
			scope = "mine"
		}
		entries = append(entries, ArtifactEntry{
			Adapter:    "claude",
			LocalID:    m[1],
			Title:      title,
			Origin:     "claude",
			Visibility: vis,
			URL:        rawURL,
			LocalFile:  localFile,
			CreatedAt:  parseFlexTime(it["created_at"]),
			UpdatedAt:  parseFlexTime(it["updated_at"]),
			Project:    mapString(it, "project"),
			Session:    mapString(it, "session"),
			Extra:      map[string]any{"scope": scope},
		})
	}
	return entries, parseFlexTime(raw["synced_at"]), problems, nil
}

// ── Collector ─────────────────────────────────────────────────────────────────

type ArtifactsCollector struct{}

func (c *ArtifactsCollector) Name() string { return ArtifactsSource }

func (c *ArtifactsCollector) Collect(ctx CollectContext) (Collection, error) {
	cfg := LoadArtifactsSpec(ctx.Vault)
	out := Collection{}
	now := ctx.now()
	var scopes []string
	var entries []ArtifactEntry

	// 1. Orca shares
	if cfg.Orca {
		var items []map[string]any
		cursor := ""
		pages := 0
		var orcaErr error
		for {
			argv := []string{"orca", "artifacts", "list", "--json"}
			if cursor != "" {
				argv = append(argv, "--cursor", cursor)
			}
			txt, err := ctx.run(argv, 30*time.Second)
			if err != nil {
				orcaErr = err
				break
			}
			page, nextCursor, pErr := parseOrcaArtifactList(txt)
			if pErr != nil {
				orcaErr = pErr
				break
			}
			items = append(items, page...)
			cursor = nextCursor
			pages++
			if cursor == "" || pages >= OrcaMaxPages {
				break
			}
		}
		if orcaErr != nil {
			out.Notes = append(out.Notes, fmt.Sprintf("Orca 工件列不出来，这轮不判消失：%v", orcaErr))
		} else {
			found, skipped := buildOrcaEntries(items, loadOrcaShares(cfg.OrcaShares))
			entries = append(entries, found...)
			if cursor != "" {
				out.Notes = append(out.Notes, fmt.Sprintf("Orca 工件超过 %d 页，后面的没列，这轮不判消失", OrcaMaxPages))
			} else {
				scopes = append(scopes, "artifact:orca:")
			}
			if skipped > 0 {
				out.Notes = append(out.Notes, fmt.Sprintf("%d 个 Orca 工件的 slug 不能做资源 id，跳过", skipped))
			}
		}
	}

	// 2. Local folders
	missingDirs := 0
	for _, folder := range cfg.Local {
		info, err := os.Stat(folder.Path)
		if err != nil || !info.IsDir() {
			missingDirs++
			continue
		}
		entries = append(entries, buildLocalEntries(folder, cfg.MaxBytes)...)
	}
	if missingDirs > 0 {
		out.Notes = append(out.Notes, fmt.Sprintf("%d 个登记目录不存在，本地页这轮不判消失", missingDirs))
	} else {
		scopes = append(scopes, "artifact:local:")
	}

	// 3. Claude import file
	if cfg.ClaudeImport != "" {
		rawBytes, err := os.ReadFile(cfg.ClaudeImport)
		if errors.Is(err, os.ErrNotExist) {
			out.Notes = append(out.Notes, "还没有 Claude 工件清单（claude-artifacts.json），跳过")
		} else if err != nil {
			out.Notes = append(out.Notes, fmt.Sprintf("Claude 工件清单读不了，这轮不判消失：%v", err))
		} else {
			var parsed map[string]any
			if jErr := json.Unmarshal(rawBytes, &parsed); jErr != nil {
				out.Notes = append(out.Notes, fmt.Sprintf("Claude 工件清单读不了，这轮不判消失：%v", jErr))
			} else {
				found, synced, problems, pErr := parseClaudeImport(parsed)
				if pErr != nil {
					out.Notes = append(out.Notes, fmt.Sprintf("Claude 工件清单读不了，这轮不判消失：%v", pErr))
				} else {
					entries = append(entries, found...)
					scopes = append(scopes, "artifact:claude:")
					out.Notes = append(out.Notes, problems...)
					if synced == nil || now-*synced > ClaudeImportStaleS {
						days := "?"
						if synced != nil {
							days = strconv.FormatInt((now-*synced)/planeStore.Day, 10)
						}
						out.Notes = append(out.Notes, fmt.Sprintf("Claude 工件清单 %s 天没同步了", days))
					}
				}
			}
		}
	}

	// Build resources & signals with sensitive scanning and core.Scrubber redaction.
	scanner := core.NewScanner(cfg.InternalDomains...)
	scrubber := core.NewScrubber(cfg.InternalDomains...)
	guesser := newOriginGuesser(ctx.Vault)

	byFile := map[string][]string{}
	entryIDs := make([]string, len(entries))
	resolvedFiles := make([]string, len(entries))
	for i, e := range entries {
		id, err := e.ID()
		if err != nil {
			continue
		}
		entryIDs[i] = id
		if e.LocalFile != "" {
			rp, err := resolveAbsReal(e.LocalFile)
			if err != nil {
				rp = e.LocalFile
			}
			resolvedFiles[i] = rp
			byFile[rp] = append(byFile[rp], id)
		}
	}

	for i, e := range entries {
		id := entryIDs[i]
		if id == "" {
			continue
		}
		var (
			hasSensitiveScan bool
			hitsSummary      []core.HitSummary
			contentHash      any
		)
		if e.LocalFile != "" {
			rp := resolvedFiles[i]
			if e.Project == "" || e.Session == "" {
				gp, gs := guesser.guess(rp)
				if e.Project == "" {
					e.Project = gp
				}
				if e.Session == "" {
					e.Session = gs
				}
			}
			title, body, rawBytes, err := readArtifactFileText(e.LocalFile, cfg.MaxBytes)
			if err != nil {
				out.Notes = append(out.Notes, fmt.Sprintf("%s 的本地文件读不到：%v", id, err))
			} else {
				scanText := body
				if title != "" {
					scanText = title + "\n" + body
				}
				hitsSummary = core.SummarizeHits(scanner.Scan(scanText), 3)
				hasSensitiveScan = true
				sum := sha256.Sum256(rawBytes)
				contentHash = hex.EncodeToString(sum[:])
				if title != "" && (e.Title == e.LocalID || e.Title == fmt.Sprint(e.Extra["file_name"])) {
					e.Title = title
				}
			}
		}

		var same []string
		if resolvedFiles[i] != "" {
			for _, other := range byFile[resolvedFiles[i]] {
				if other != id {
					same = append(same, other)
				}
			}
		}
		if same == nil {
			same = []string{}
		}

		cleanTitle := scrubber.Text(e.Title)
		var urlVal any
		if e.URL != "" {
			urlVal = scrubber.URL(e.URL)
		}
		var localFileVal any
		if e.LocalFile != "" {
			localFileVal = e.LocalFile
		}
		var projectVal, sessionVal any
		if e.Project != "" {
			projectVal = e.Project
		}
		if e.Session != "" {
			sessionVal = e.Session
		}
		attrs := map[string]any{
			"title":        cleanTitle,
			"origin":       e.Origin,
			"adapter":      e.Adapter,
			"visibility":   e.Visibility,
			"url":          urlVal,
			"local_file":   localFileVal,
			"created_at":   e.CreatedAt,
			"updated_at":   e.UpdatedAt,
			"expires_at":   e.ExpiresAt,
			"project":      projectVal,
			"session":      sessionVal,
			"content_hash": contentHash,
			"same_file":    same,
		}
		for k, v := range e.Extra {
			if v != nil {
				attrs[k] = v
			}
		}
		out.Resources = append(out.Resources, planeStore.Resource{
			ID:     id,
			Kind:   "artifact",
			Name:   cleanTitle,
			Source: ArtifactsSource,
			Attrs:  attrs,
		})

		expired := e.ExpiresAt != nil && *e.ExpiresAt <= now
		sigStatus := "up"
		if expired {
			sigStatus = "down"
		}
		var val *float64
		var unit *string
		if e.ExpiresAt != nil {
			left := math.Round(float64(*e.ExpiresAt-now)/float64(planeStore.Day)*100) / 100
			val = &left
			u := "d"
			unit = &u
		}
		var sensVal any
		if hasSensitiveScan {
			sensVal = len(hitsSummary) > 0
		}
		hitsOut := make([]map[string]any, 0, len(hitsSummary))
		for _, h := range hitsSummary {
			hitsOut = append(hitsOut, map[string]any{
				"kind":    h.Kind,
				"label":   h.Label,
				"count":   h.Count,
				"samples": h.Samples,
			})
		}
		out.Signals = append(out.Signals, planeStore.Signal{
			ResourceID: id,
			TS:         now,
			Status:     sigStatus,
			Value:      val,
			Unit:       unit,
			Detail: map[string]any{
				"visibility": e.Visibility,
				"sensitive":  sensVal,
				"hits":       hitsOut,
				"expires_at": e.ExpiresAt,
				"url":        urlVal,
			},
		})
	}

	if scopes == nil {
		scopes = []string{}
	}
	out.Scopes = scopes
	return out, nil
}

// ── Artifact rules ────────────────────────────────────────────────────────────

func formatHitKinds(hitsAny any) string {
	var parts []string
	switch list := hitsAny.(type) {
	case []any:
		for _, item := range list {
			if m, ok := item.(map[string]any); ok {
				label := mapString(m, "label")
				if label == "" {
					label = mapString(m, "kind")
				}
				cnt, ok := mapInt(m, "count")
				if !ok {
					cnt = 1
				}
				parts = append(parts, fmt.Sprintf("%s ×%d", label, cnt))
			}
		}
	case []map[string]any:
		for _, m := range list {
			label := mapString(m, "label")
			if label == "" {
				label = mapString(m, "kind")
			}
			cnt, ok := mapInt(m, "count")
			if !ok {
				cnt = 1
			}
			parts = append(parts, fmt.Sprintf("%s ×%d", label, cnt))
		}
	}
	return strings.Join(parts, "、")
}

func ruleArtifactPublicSensitive(history []planeStore.Signal) *Verdict {
	if len(history) == 0 {
		return nil
	}
	last := history[len(history)-1]
	if mapString(last.Detail, "visibility") != "public" {
		return &Verdict{Firing: false, Summary: "已不是公开链接", Evidence: map[string]any{"ts": last.TS}}
	}
	sens, hasSens := mapBool(last.Detail, "sensitive")
	if !hasSens {
		return nil
	}
	if sens {
		hits := last.Detail["hits"]
		return &Verdict{
			Firing:   true,
			Severity: "critical",
			Summary:  "公开链接里有敏感内容：" + formatHitKinds(hits),
			Evidence: map[string]any{"ts": last.TS, "hits": hits, "url": last.Detail["url"]},
		}
	}
	return &Verdict{Firing: false, Summary: "公开链接里已没有敏感内容", Evidence: map[string]any{"ts": last.TS}}
}

func ruleArtifactExpiring(history []planeStore.Signal) *Verdict {
	if len(history) == 0 {
		return nil
	}
	last := history[len(history)-1]
	expires, hasExp := mapInt64(last.Detail, "expires_at")
	if !hasExp || expires == 0 {
		return &Verdict{Firing: false, Summary: "不再有过期时间", Evidence: map[string]any{"ts": last.TS}}
	}
	left := expires - last.TS
	if left <= 0 {
		return &Verdict{
			Firing:   false,
			Summary:  "已过期",
			Evidence: map[string]any{"ts": last.TS, "expires_at": expires},
		}
	}
	if left <= ArtifactExpiryWarnS {
		days := int(math.Ceil(float64(left) / float64(planeStore.Day)))
		if days < 1 {
			days = 1
		}
		return &Verdict{
			Firing:   true,
			Severity: "warning",
			Summary:  fmt.Sprintf("%d 天内过期", days),
			Evidence: map[string]any{"ts": last.TS, "expires_at": expires, "url": last.Detail["url"]},
		}
	}
	return &Verdict{
		Firing:   false,
		Summary:  "已续期",
		Evidence: map[string]any{"ts": last.TS, "expires_at": expires},
	}
}

func init() {
	RegisterCollector(&ArtifactsCollector{})
	RegisterRule(Rule{Kind: "artifact", Name: RulePublicSensitive, Window: 1, Fn: ruleArtifactPublicSensitive})
	RegisterRule(Rule{Kind: "artifact", Name: RuleArtifactExpiring, Window: 1, Fn: ruleArtifactExpiring})
}
