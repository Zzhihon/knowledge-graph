package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	"github.com/Zzhihon/knowledge-graph/go/internal/store/plane"
)

const (
	bodyMaxRunes      = 30_000
	textMaxRunes      = 600
	artifactMaxBytes  = 300_000
	defaultSearchLim  = 5
	defaultSessionHrs = 24.0
)

// Boards maps Chinese board names to vault directories (parity with kg/mcp/tools.py::BOARDS).
var Boards = map[string][]string{
	"项目": {"07-Projects"},
	"通识": {"01-Principles", "02-Patterns", "04-Architecture", "05-Research"},
	"经验": {"10-Experience"},
	"实验": {"11-Experiments"},
	"排障": {"03-Debug"},
	"团队": {"06-Team"},
	"题目": {"08-Problems"},
	"面试": {"09-Interview"},
}

var boardDisplayOrder = []string{"项目", "通识", "经验", "实验", "排障", "团队", "题目", "面试"}

var (
	entryIDPrefixRE = regexp.MustCompile(`^[a-z]+-\d{8}-[a-z]+-\d+`)
	calloutHeadRE   = regexp.MustCompile(`^\[!\w+\][-+]?\s*(.*)$`)
	stageLineRE     = regexp.MustCompile(`\*\*阶段\*\*\s*[:：]\s*(.+)`)
	currentStateRE  = regexp.MustCompile(`^##\s+(Current State|当前状态)\b`)
	stripBoldTickRE = regexp.MustCompile(`\*\*|` + "`")
	multiSpaceRE    = regexp.MustCompile(`[ \t\r\f\v\x{00a0}]+`)
	multiBlankRE    = regexp.MustCompile(`\n{3,}`)
)

func isArtifactBoard(board string) bool {
	switch strings.ToLower(strings.TrimSpace(board)) {
	case "工件", "artifact", "artifacts":
		return true
	default:
		return false
	}
}

// BoardDirs resolves a board name, folder name (`03-Debug`), or entry type (`debug`)
// to canonical vault directories. Returns (nil, true) when board is empty,
// (dirs, true) when recognized, or (nil, false) when unknown.
func BoardDirs(board string) ([]string, bool) {
	key := strings.TrimSpace(board)
	if key == "" {
		return nil, true
	}
	if dirs, ok := Boards[key]; ok {
		return dirs, true
	}
	low := strings.ToLower(key)
	if dir, ok := core.TypeDirMap[low]; ok {
		return []string{dir}, true
	}
	for _, name := range core.VaultEntryDirs {
		nameLow := strings.ToLower(name)
		_, suffix, _ := strings.Cut(nameLow, "-")
		if low == nameLow || (suffix != "" && low == suffix) {
			return []string{name}, true
		}
	}
	return nil, false
}

func boardOfPath(relPath string) string {
	top, _, _ := strings.Cut(relPath, "/")
	for _, name := range boardDisplayOrder {
		for _, dir := range Boards[name] {
			if dir == top {
				return name
			}
		}
	}
	return top
}

// ── 1. search_knowledge ──────────────────────────────────────────────────────

func (p *Plane) SearchKnowledge(
	ctx context.Context,
	query string,
	board string,
	limit int,
	rerank bool,
	includeInactive bool,
) map[string]any {
	if limit <= 0 {
		limit = defaultSearchLim
	}
	if limit > 20 {
		limit = 20
	}
	mode := "hybrid"
	if rerank {
		mode = "hybrid+rerank"
	}
	var boardVal any
	if strings.TrimSpace(board) != "" {
		boardVal = board
	}
	out := map[string]any{
		"query":   query,
		"board":   boardVal,
		"mode":    mode,
		"results": []any{},
	}

	if isArtifactBoard(board) {
		return p.searchArtifactsTool(ctx, query, limit, rerank, out)
	}

	dirs, ok := BoardDirs(board)
	if !ok {
		out["error"] = errMap(
			"unknown_board",
			fmt.Sprintf("没有板块 %s", board),
			"可选："+strings.Join(boardDisplayOrder, "、")+"，或目录名 / 条目类型",
		)
		return out
	}

	filters := SearchFilters{
		Dirs:            dirs,
		IncludeInactive: includeInactive,
	}
	poolLimit := limit
	if len(dirs) > 0 && p.SearchFn != nil {
		poolLimit = 50
	}
	res, err := p.Search(ctx, query, poolLimit, filters, rerank)
	if err != nil {
		out["error"] = searchErrToMap(err)
		return out
	}

	dirSet := make(map[string]struct{}, len(dirs))
	for _, d := range dirs {
		dirSet[d] = struct{}{}
	}
	results := make([]any, 0, limit)
	for _, h := range res.Hits {
		if len(dirSet) > 0 {
			top, _, _ := strings.Cut(h.Path, "/")
			if _, ok := dirSet[top]; !ok {
				continue
			}
		}
		dom := h.Domain
		if dom == nil {
			dom = []string{}
		}
		var confVal any
		if h.Confidence != nil {
			confVal = *h.Confidence
		}
		scope := h.Scope
		if scope == "" {
			scope = "personal"
		}
		results = append(results, map[string]any{
			"id":          h.EntryID,
			"title":       h.Title,
			"path":        h.Path,
			"board":       boardOfPath(h.Path),
			"type":        h.Type,
			"domain":      dom,
			"heading":     h.Heading,
			"snippet":     h.Snippet,
			"status":      h.Status,
			"confidence":  confVal,
			"scope":       scope,
			"source_date": h.SourceDate,
			"score":       round4(h.Score),
		})
		if len(results) >= limit {
			break
		}
	}

	warnings := make([]string, 0, len(res.Warnings)+1)
	warnings = append(warnings, res.Warnings...)
	if stale := searchStaleWarning(p.Vault); stale != "" {
		warnings = append(warnings, stale)
	}
	timings := res.Timings
	if timings == nil {
		timings = map[string]float64{}
	}

	out["results"] = results
	out["warnings"] = warnings
	out["timings_ms"] = timings
	return out
}

func (p *Plane) searchArtifactsTool(
	ctx context.Context,
	query string,
	limit int,
	rerank bool,
	out map[string]any,
) map[string]any {
	res, err := p.Search(ctx, query, limit, SearchFilters{Kind: "artifact"}, rerank)
	if err != nil {
		out["error"] = searchErrToMap(err)
		return out
	}
	results := make([]any, 0, len(res.Hits))
	for _, h := range res.Hits {
		if h.Kind != "artifact" {
			continue
		}
		var urlVal, projVal any
		if h.URL != "" {
			urlVal = h.URL
		}
		if h.Project != "" {
			projVal = h.Project
		}
		results = append(results, map[string]any{
			"id":         h.EntryID,
			"title":      h.Title,
			"board":      "artifact",
			"kind":       h.Kind,
			"url":        urlVal,
			"local_file": h.Path,
			"project":    projVal,
			"sensitive":  h.Sensitive,
			"snippet":    h.Snippet,
			"score":      round4(h.Score),
		})
	}
	warnings := res.Warnings
	if warnings == nil {
		warnings = []string{}
	}
	timings := res.Timings
	if timings == nil {
		timings = map[string]float64{}
	}
	out["results"] = results
	out["warnings"] = warnings
	out["timings_ms"] = timings
	return out
}

func searchErrToMap(err error) map[string]any {
	var se *SearchError
	if errors.As(err, &se) {
		return se.ToMap()
	}
	return errMap("retrieval_failed", err.Error(), "")
}

// ── 2. get_entry ─────────────────────────────────────────────────────────────

// FindEntryFile locates a vault entry markdown file by vault-relative `.md` path
// or frontmatter `id` (strictly confined inside core.VaultEntryDirs; traversal-safe).
func FindEntryFile(vaultRoot, ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" || strings.HasPrefix(ref, ".") {
		return ""
	}
	rootAbs := cleanAbsPath(vaultRoot)

	if strings.HasSuffix(ref, ".md") && strings.Contains(ref, "/") {
		cand := cleanAbsPath(filepath.Join(rootAbs, filepath.FromSlash(ref)))
		rel, err := filepath.Rel(rootAbs, cand)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return ""
		}
		top, _, _ := strings.Cut(filepath.ToSlash(rel), "/")
		if !isVaultEntryDir(top) {
			return ""
		}
		if fileExists(cand) {
			return cand
		}
		return ""
	}

	if strings.Contains(ref, "/") || strings.Contains(ref, `\`) {
		return ""
	}

	for _, dir := range core.VaultEntryDirs {
		direct := filepath.Join(rootAbs, dir, ref+".md")
		if fileExists(direct) {
			return direct
		}
	}

	allFiles := listVaultEntryFiles(rootAbs)

	// Pass 1: exact or substring stem match with matching frontmatter id.
	for _, f := range allFiles {
		stem := strings.TrimSuffix(filepath.Base(f), filepath.Ext(f))
		if stem == ref || strings.Contains(stem, ref) {
			doc, err := core.ParseFile(f)
			if err != nil {
				continue
			}
			metaID := strings.TrimSpace(doc.Meta.ID)
			if metaID == ref || (metaID == "" && stem == ref) {
				return f
			}
		}
	}

	// Pass 2: structured prefix match (e.g. iq-20260406-hfq-07).
	if m := entryIDPrefixRE.FindString(ref); m != "" {
		for _, f := range allFiles {
			stem := strings.TrimSuffix(filepath.Base(f), filepath.Ext(f))
			if strings.HasPrefix(stem, m) {
				doc, err := core.ParseFile(f)
				if err != nil {
					continue
				}
				if strings.TrimSpace(doc.Meta.ID) == ref {
					return f
				}
			}
		}
	}

	// Pass 3: full recursive frontmatter scan.
	for _, f := range allFiles {
		doc, err := core.ParseFile(f)
		if err != nil {
			continue
		}
		if strings.TrimSpace(doc.Meta.ID) == ref {
			return f
		}
	}
	return ""
}

func isVaultEntryDir(name string) bool {
	for _, d := range core.VaultEntryDirs {
		if d == name {
			return true
		}
	}
	return false
}

func listVaultEntryFiles(vaultRoot string) []string {
	var out []string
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
			if strings.EqualFold(filepath.Ext(d.Name()), ".md") {
				out = append(out, path)
			}
			return nil
		})
	}
	sort.Strings(out)
	return out
}

func (p *Plane) GetEntry(_ context.Context, id string) map[string]any {
	file := FindEntryFile(p.Vault, id)
	if file == "" {
		return map[string]any{
			"id": id,
			"error": errMap(
				"entry_not_found",
				fmt.Sprintf("知识库里没有条目 %s", id),
				"先用 search_knowledge 找到 id 或路径",
			),
		}
	}
	doc, err := core.ParseFile(file)
	if err != nil {
		return map[string]any{
			"id":    id,
			"error": errMap("entry_read_failed", fmt.Sprintf("读取条目 %s 失败：%v", id, err), ""),
		}
	}

	rootAbs := cleanAbsPath(p.Vault)
	rel, err := filepath.Rel(rootAbs, file)
	if err != nil {
		rel = filepath.Base(file)
	}
	relPosix := filepath.ToSlash(rel)
	stem := strings.TrimSuffix(filepath.Base(file), filepath.Ext(file))

	meta := doc.Meta.Raw
	if meta == nil {
		meta = map[string]any{}
	}
	entryID := strings.TrimSpace(doc.Meta.ID)
	if entryID == "" {
		entryID = stem
	}
	title := meta["title"]
	if title == nil || strings.TrimSpace(fmt.Sprint(title)) == "" {
		title = stem
	}
	scope := meta["scope"]
	if scope == nil || strings.TrimSpace(fmt.Sprint(scope)) == "" {
		scope = "personal"
	}

	bodyRunes := []rune(doc.Body)
	truncated := len(bodyRunes) > bodyMaxRunes
	body := doc.Body
	if truncated {
		body = string(bodyRunes[:bodyMaxRunes])
	}

	rawStatus := meta["status"]
	normStatus := ""
	if s, ok := rawStatus.(string); ok {
		normStatus = strings.ToLower(strings.TrimSpace(s))
	}

	out := map[string]any{
		"id":          entryID,
		"title":       title,
		"path":        relPosix,
		"type":        meta["type"],
		"status":      rawStatus,
		"confidence":  meta["confidence"],
		"scope":       scope,
		"supersedes":  meta["supersedes"],
		"updated":     meta["updated"],
		"frontmatter": meta,
		"body":        body,
		"truncated":   truncated,
		"chars":       len(bodyRunes),
	}
	if normStatus == "superseded" || normStatus == "outdated" {
		out["warning"] = fmt.Sprintf("该条目状态为 %s，已非现行结论，请核对最新替代版本", normStatus)
	}
	return out
}

// ── 3 & 4. project_status / recent_sessions ──────────────────────────────────

// ProjectPage mirrors kg/plane/collectors/sessions.py::ProjectPage.
type ProjectPage struct {
	Path    string
	ID      string
	Title   string
	Status  string
	Updated string
	State   string
	AsOf    string
	Keys    map[string]struct{}
}

// ExtractCurrentState extracts (one sentence, as-of note) from a project page's
// `## Current State` or `## 当前状态` section (parity with kg/plane/progress.py::current_state).
func ExtractCurrentState(markdown string, limit int) (string, string) {
	if limit <= 0 {
		limit = 140
	}
	lines := strings.Split(strings.ReplaceAll(markdown, "\r\n", "\n"), "\n")
	start := -1
	for i, line := range lines {
		if currentStateRE.MatchString(strings.TrimSpace(line)) {
			start = i
			break
		}
	}
	if start < 0 {
		return "", ""
	}
	var body []string
	for _, line := range lines[start+1:] {
		if strings.HasPrefix(line, "## ") || strings.HasPrefix(line, "```") {
			break
		}
		trimmed := strings.TrimSpace(strings.TrimLeft(line, "> "))
		body = append(body, trimmed)
	}
	note := ""
	var textLines []string
	for _, line := range body {
		if m := calloutHeadRE.FindStringSubmatch(line); len(m) == 2 {
			note = strings.TrimSpace(m[1])
			continue
		}
		if line != "" {
			textLines = append(textLines, line)
		}
	}
	chosen := ""
	for _, line := range textLines {
		if m := stageLineRE.FindStringSubmatch(line); len(m) == 2 {
			chosen = m[1]
			break
		}
	}
	if chosen == "" && len(textLines) > 0 {
		chosen = textLines[0]
	}
	chosen = strings.TrimSpace(stripBoldTickRE.ReplaceAllString(chosen, ""))
	first := firstSentence(chosen)
	return excerptText(core.Redact(first), limit), note
}

func firstSentence(s string) string {
	for i, r := range s {
		if r == '。' || r == '！' || r == '？' || r == '!' || r == '?' {
			end := i + utf8.RuneLen(r)
			cand := strings.TrimSpace(s[:end])
			if cand != "" {
				return cand
			}
		}
	}
	return strings.TrimSpace(s)
}

func excerptText(s string, limit int) string {
	s = strings.ReplaceAll(s, "\r", "")
	s = multiSpaceRE.ReplaceAllString(s, " ")
	s = multiBlankRE.ReplaceAllString(s, "\n")
	s = strings.TrimSpace(s)
	return cutText(s, limit)
}

// ReadProjectPages scans `07-Projects/proj-*.md` for project metadata and current state.
func ReadProjectPages(vaultRoot string) []ProjectPage {
	folder := filepath.Join(vaultRoot, "07-Projects")
	entries, err := os.ReadDir(folder)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasPrefix(e.Name(), "proj-") && strings.HasSuffix(e.Name(), ".md") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)

	var pages []ProjectPage
	for _, name := range names {
		full := filepath.Join(folder, name)
		doc, err := core.ParseFile(full)
		if err != nil {
			continue
		}
		stem := strings.TrimSuffix(name, ".md")
		pageID := strings.TrimSpace(doc.Meta.ID)
		if pageID == "" {
			pageID = stem
		}
		lowID := strings.ToLower(pageID)
		keys := map[string]struct{}{
			lowID:                              {},
			strings.TrimPrefix(lowID, "proj-"): {},
		}
		if doc.Meta.Repo != "" {
			keys[strings.ToLower(filepath.Base(doc.Meta.Repo))] = struct{}{}
		}
		for _, a := range doc.Meta.Aliases {
			if s := strings.ToLower(strings.TrimSpace(a)); s != "" {
				keys[s] = struct{}{}
			}
		}
		state, asOf := ExtractCurrentState(doc.Body, 140)
		pages = append(pages, ProjectPage{
			Path:    filepath.ToSlash(filepath.Join("07-Projects", name)),
			ID:      pageID,
			Title:   doc.Meta.Title,
			Status:  doc.Meta.Status,
			Updated: doc.Meta.Updated,
			State:   state,
			AsOf:    asOf,
			Keys:    keys,
		})
	}
	return pages
}

// MatchProjectPage selects the best matching project page by key, preferring active & newest.
func MatchProjectPage(name string, pages []ProjectPage) *ProjectPage {
	key := strings.ToLower(strings.TrimSpace(name))
	if key == "" {
		return nil
	}
	var best *ProjectPage
	for i := range pages {
		p := &pages[i]
		if _, ok := p.Keys[key]; !ok {
			continue
		}
		if best == nil || projectPageBetter(*p, *best) {
			best = p
		}
	}
	return best
}

func projectPageBetter(a, b ProjectPage) bool {
	aAct := strings.EqualFold(a.Status, "active")
	bAct := strings.EqualFold(b.Status, "active")
	if aAct != bAct {
		return aAct
	}
	return a.Updated > b.Updated
}

func matchBoardProject(query string, items []plane.Project) *plane.Project {
	q := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(query)), "project:")
	if q == "" {
		return nil
	}

	keysFor := func(p plane.Project) []string {
		seen := map[string]struct{}{}
		var out []string
		add := func(s string) {
			s = strings.ToLower(strings.TrimSpace(s))
			if s == "" {
				return
			}
			if _, ok := seen[s]; !ok {
				seen[s] = struct{}{}
				out = append(out, s)
			}
		}
		add(p.Name)
		if kb, ok := p.Attrs["kb"].(map[string]any); ok {
			if pathStr, ok := kb["path"].(string); ok && pathStr != "" {
				stem := strings.TrimSuffix(filepath.Base(pathStr), filepath.Ext(pathStr))
				add(stem)
				add(strings.TrimPrefix(strings.ToLower(stem), "proj-"))
			}
			if titleStr, ok := kb["title"].(string); ok {
				add(titleStr)
			}
		}
		return out
	}

	for i := range items {
		for _, k := range keysFor(items[i]) {
			if k == q {
				return &items[i]
			}
		}
	}
	var partial []*plane.Project
	for i := range items {
		for _, k := range keysFor(items[i]) {
			if strings.Contains(k, q) {
				partial = append(partial, &items[i])
				break
			}
		}
	}
	if len(partial) == 1 {
		return partial[0]
	}
	return nil
}

func sessionViewMap(s plane.Session) map[string]any {
	var startedVal any = s.Started
	if ts, ok := anyToInt64(s.Started); ok && ts > 0 {
		startedVal = formatISO(ts)
	}
	conclusionRaw := s.LastAgentTail
	if conclusionRaw == "" {
		conclusionRaw = s.LastAgent
	}
	var waitingReason any
	if strings.TrimSpace(s.WaitingReason) != "" {
		waitingReason = s.WaitingReason
	}
	var resumeVal any
	if s.Resume != "" {
		resumeVal = s.Resume
	}
	var branchVal any
	if s.Branch != "" {
		branchVal = s.Branch
	}
	return map[string]any{
		"id":             s.ID,
		"source":         s.Source,
		"project":        s.Project,
		"state":          s.State,
		"branch":         branchVal,
		"started":        startedVal,
		"last_active":    formatISO(s.LastActive),
		"turns":          s.Turns,
		"last_user":      cutText(s.LastUser, 300),
		"conclusion":     cutText(conclusionRaw, textMaxRunes),
		"waiting_reason": waitingReason,
		"resume":         resumeVal,
	}
}

func storeFreshnessNote(hasDB bool, collectedAt *int64, stale bool) string {
	if !hasDB {
		return "状态库还没建（先运行 kg plane collect sessions），下面只有知识库项目页的内容"
	}
	if collectedAt == nil {
		return "状态库里还没有 sessions 采集数据（运行 kg plane collect sessions）"
	}
	if stale {
		return fmt.Sprintf("进行中看板超过两个周期没采集（上次 %v），可能过时", formatISOPtr(collectedAt))
	}
	return ""
}

func (p *Plane) ProjectStatus(ctx context.Context, project string) map[string]any {
	now := p.Now()
	st, release, hasDB, err := p.openPlaneRO(ctx)
	if err != nil {
		return map[string]any{
			"project": project,
			"error":   errMap("store_error", fmt.Sprintf("读取状态库失败：%v", err), ""),
		}
	}
	defer release()

	board, err := st.QueryProjects(ctx, now)
	if err != nil {
		return map[string]any{
			"project": project,
			"error":   errMap("store_error", fmt.Sprintf("查询项目看板失败：%v", err), ""),
		}
	}

	note := storeFreshnessNote(hasDB, board.CollectedAt, board.Stale)
	found := matchBoardProject(project, board.Items)
	if found == nil {
		known := make([]string, 0, len(board.Items))
		for _, item := range board.Items {
			known = append(known, item.Name)
		}
		out := map[string]any{
			"project":        project,
			"known_projects": known,
		}
		page := MatchProjectPage(strings.TrimSpace(project), ReadProjectPages(p.Vault))
		if page != nil {
			out["kb"] = map[string]any{
				"path":    page.Path,
				"title":   page.Title,
				"status":  page.Status,
				"state":   page.State,
				"as_of":   page.AsOf,
				"updated": page.Updated,
			}
			if note != "" {
				out["warning"] = note
			} else {
				out["warning"] = "看板里没有这个项目（最近没有会话或工作区），只有知识库项目页"
			}
		} else {
			out["error"] = errMap(
				"project_not_found",
				fmt.Sprintf("看板和知识库项目页里都没有 %s", project),
				"换一个名字，可选的见 known_projects",
			)
			if note != "" {
				out["warning"] = note
			}
		}
		return out
	}

	sessView, err := st.QuerySessions(ctx, plane.SessionFilter{Project: found.Name, Limit: 2000}, now)
	var sessions []plane.Session
	if err == nil && sessView != nil {
		sessions = sessView.Items
	}

	activeSessions := make([]any, 0)
	for _, s := range sessions {
		if s.State == "working" || s.State == "waiting" {
			activeSessions = append(activeSessions, sessionViewMap(s))
			if len(activeSessions) >= 5 {
				break
			}
		}
	}
	latestSessions := make([]any, 0, 3)
	for i := 0; i < len(sessions) && i < 3; i++ {
		latestSessions = append(latestSessions, sessionViewMap(sessions[i]))
	}

	var conclusionOut any
	if rawConc, ok := found.Attrs["last_conclusion"].(map[string]any); ok && len(rawConc) > 0 {
		copied := make(map[string]any, len(rawConc))
		for k, v := range rawConc {
			copied[k] = v
		}
		copied["text"] = cutText(rawConc["text"], textMaxRunes)
		if ts, ok := anyToInt64(rawConc["ts"]); ok {
			copied["ts"] = formatISO(ts)
		} else {
			copied["ts"] = nil
		}
		conclusionOut = copied
	}

	reposOut := make([]any, 0)
	if rawRepos, ok := found.Attrs["repos"].([]any); ok {
		for _, item := range rawRepos {
			rm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			var lastCommit any
			if ts, ok := anyToInt64(rm["last_commit"]); ok {
				lastCommit = formatISO(ts)
			}
			reposOut = append(reposOut, map[string]any{
				"name":        rm["name"],
				"branch":      rm["branch"],
				"upstream":    rm["upstream"],
				"ahead":       rm["ahead"],
				"behind":      rm["behind"],
				"dirty":       rm["dirty"],
				"changed":     rm["changed"],
				"untracked":   rm["untracked"],
				"conflicts":   rm["conflicts"],
				"github":      rm["github"],
				"last_commit": lastCommit,
			})
		}
	}

	prsOut := []any{}
	if rawPRs, ok := found.Attrs["prs"].([]any); ok && rawPRs != nil {
		prsOut = rawPRs
	}

	var orcaOut any
	if rawOrca, ok := found.Attrs["orca"].(map[string]any); ok && len(rawOrca) > 0 {
		wtCount := 0
		if wts, ok := rawOrca["worktrees"].([]any); ok {
			wtCount = len(wts)
		}
		orcaOut = map[string]any{
			"live":      rawOrca["live"],
			"unread":    rawOrca["unread"],
			"worktrees": wtCount,
		}
	}

	out := map[string]any{
		"project":         found.Name,
		"id":              found.ID,
		"stage":           found.Stage,
		"stage_label":     found.StageLabel,
		"reason":          found.Reason,
		"last_action":     formatISO(found.LastAction),
		"kb":              found.Attrs["kb"],
		"last_conclusion": conclusionOut,
		"sessions":        found.Attrs["sessions"],
		"active_sessions": activeSessions,
		"latest_sessions": latestSessions,
		"repos":           reposOut,
		"dirty":           found.Attrs["dirty"],
		"open_prs":        found.Attrs["open_prs"],
		"prs":             prsOut,
		"orca":            orcaOut,
		"collected_at":    formatISOPtr(board.CollectedAt),
		"stale":           board.Stale,
	}
	if note != "" {
		out["warning"] = note
	}
	return out
}

func (p *Plane) RecentSessions(ctx context.Context, project string, hours float64, limit int) map[string]any {
	if hours <= 0 {
		hours = defaultSessionHrs
	}
	if hours < 0.1 {
		hours = 0.1
	}
	if hours > 24*7 {
		hours = 24 * 7
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}

	now := p.Now()
	st, release, hasDB, err := p.openPlaneRO(ctx)
	if err != nil {
		return map[string]any{
			"project": nilIfEmpty(project),
			"hours":   hours,
			"error":   errMap("store_error", fmt.Sprintf("读取状态库失败：%v", err), ""),
		}
	}
	defer release()

	var resolvedName string
	out := map[string]any{
		"project": nilIfEmpty(project),
		"hours":   hours,
	}
	if strings.TrimSpace(project) != "" {
		board, bErr := st.QueryProjects(ctx, now)
		if bErr != nil {
			out["error"] = errMap("store_error", bErr.Error(), "")
			return out
		}
		found := matchBoardProject(project, board.Items)
		if found == nil {
			allSess, _ := st.QuerySessions(ctx, plane.SessionFilter{Limit: 2000}, now)
			projSet := map[string]struct{}{}
			if allSess != nil {
				for _, s := range allSess.Items {
					if s.Project != "" {
						projSet[s.Project] = struct{}{}
					}
				}
			}
			known := make([]string, 0, len(projSet))
			for k := range projSet {
				known = append(known, k)
			}
			sort.Strings(known)
			out["error"] = errMap(
				"project_not_found",
				fmt.Sprintf("看板里没有项目 %s", project),
				"不带 project 查全部，或换个名字",
			)
			out["known_projects"] = known
			return out
		}
		resolvedName = found.Name
	}

	data, err := st.QuerySessions(ctx, plane.SessionFilter{Project: resolvedName, Limit: 2000}, now)
	if err != nil {
		out["error"] = errMap("store_error", err.Error(), "")
		return out
	}

	since := float64(now) - hours*3600
	var matched []plane.Session
	for _, s := range data.Items {
		if float64(s.LastActive) >= since {
			matched = append(matched, s)
		}
	}

	views := make([]any, 0, min(len(matched), limit))
	for i := 0; i < len(matched) && i < limit; i++ {
		views = append(views, sessionViewMap(matched[i]))
	}

	if resolvedName != "" {
		out["project"] = resolvedName
	}
	out["count"] = len(matched)
	out["sessions"] = views
	out["collected_at"] = formatISOPtr(data.CollectedAt)
	out["stale"] = data.Stale
	if note := storeFreshnessNote(hasDB, data.CollectedAt, data.Stale); note != "" {
		out["warning"] = note
	}
	return out
}

// ── 5. plane_health ──────────────────────────────────────────────────────────

func (p *Plane) PlaneHealth(ctx context.Context) map[string]any {
	now := p.Now()
	st, release, hasDB, err := p.openPlaneRO(ctx)
	if err != nil {
		return map[string]any{
			"now":   formatISO(now),
			"error": errMap("store_error", fmt.Sprintf("读取状态库失败：%v", err), ""),
		}
	}
	defer release()

	var keyServices []string
	if planeCfg, cfgErr := core.LoadPlaneConfig(p.Vault); cfgErr == nil && planeCfg != nil {
		keyServices = planeCfg.Overview.KeyServices
	}

	groups, _ := st.QueryHealth(ctx, keyServices, now)
	incidents, _ := st.ListIncidents(ctx, plane.IncidentFilter{OpenOnly: true, Limit: 100})
	egressRows, _ := st.ListResources(ctx, plane.ResourceFilter{Kind: "egress"})
	board, _ := st.QueryProjects(ctx, now)

	groupsOut := make([]any, 0, len(groups))
	for _, g := range groups {
		var avail any
		if g.Availability != nil {
			avail = *g.Availability
		}
		var downVal any
		if g.Down != nil {
			downVal = g.Down
		}
		var reasonVal any
		if g.Reason != "" {
			reasonVal = g.Reason
		}
		groupsOut = append(groupsOut, map[string]any{
			"id":           g.ID,
			"label":        g.Label,
			"status":       g.Status,
			"text":         g.Text,
			"count":        g.Count,
			"down":         downVal,
			"availability": avail,
			"stale":        g.Stale,
			"reason":       reasonVal,
			"last":         formatISOPtr(g.Last),
		})
	}

	egressOut := make([]any, 0, len(egressRows))
	for _, r := range egressRows {
		var statusVal, valOut any
		if r.Status != nil {
			statusVal = *r.Status
		}
		if r.Value != nil {
			valOut = *r.Value
		}
		egressOut = append(egressOut, map[string]any{
			"id":         r.ID,
			"name":       r.Name,
			"status":     statusVal,
			"since":      formatISOPtr(r.StatusTS),
			"latency_ms": valOut,
		})
	}

	incOut := make([]any, 0, len(incidents))
	for _, inc := range incidents {
		incOut = append(incOut, map[string]any{
			"id":           inc.ID,
			"resource":     inc.ResourceID,
			"rule":         inc.Rule,
			"severity":     inc.Severity,
			"summary":      inc.Summary,
			"opened_at":    formatISO(inc.OpenedAt),
			"minutes_open": (now - inc.OpenedAt) / 60,
		})
	}

	waitingCount := 0
	stalledNames := make([]string, 0)
	if board != nil {
		waitingCount = len(board.Attention.Waiting)
		for _, sp := range board.Attention.Stalled {
			stalledNames = append(stalledNames, sp.Name)
		}
	}

	out := map[string]any{
		"now":              formatISO(now),
		"groups":           groupsOut,
		"egress":           egressOut,
		"open_incidents":   incOut,
		"waiting_sessions": waitingCount,
		"stalled_projects": stalledNames,
		"index":            IndexHealth(p.Vault),
	}
	if !hasDB {
		out["warning"] = "状态库还没建：出口、服务、事故都没有数据（先跑 kg plane collect）"
	}
	return out
}

// ── 6. find_artifact ─────────────────────────────────────────────────────────

func dedupTerms(text string) []string {
	raw := core.Tokenize(text)
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, t := range raw {
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		if _, ok := seen[t]; !ok {
			seen[t] = struct{}{}
			out = append(out, t)
		}
	}
	return out
}

func snippetForTerms(text string, terms []string, width int) string {
	if width <= 0 {
		width = 160
	}
	runes := []rune(text)
	lowRunes := []rune(strings.ToLower(text))
	lowStr := string(lowRunes)

	bytePos := -1
	for _, t := range terms {
		if idx := strings.Index(lowStr, strings.ToLower(t)); idx >= 0 {
			if bytePos < 0 || idx < bytePos {
				bytePos = idx
			}
		}
	}
	if bytePos < 0 {
		return cutText(text, width)
	}
	runePos := utf8.RuneCountInString(lowStr[:bytePos])
	start := runePos - width/3
	if start < 0 {
		start = 0
	}
	end := start + width
	if end > len(runes) {
		end = len(runes)
	}
	seg := strings.TrimSpace(strings.ReplaceAll(string(runes[start:end]), "\n", " "))
	prefix := ""
	if start > 0 {
		prefix = "…"
	}
	return prefix + seg + "…"
}

func artifactItemMap(r plane.Resource, now int64, snippet string, score any) map[string]any {
	attrs := r.Attrs
	if attrs == nil {
		attrs = map[string]any{}
	}
	title := attrs["title"]
	if title == nil || strings.TrimSpace(fmt.Sprint(title)) == "" {
		title = r.Name
	}
	var updatedISO, expiresISO, daysLeft any
	expired := false
	if ts, ok := anyToInt64(attrs["updated_at"]); ok && ts > 0 {
		updatedISO = formatISO(ts)
	}
	if ts, ok := anyToInt64(attrs["expires_at"]); ok && ts > 0 {
		expiresISO = formatISO(ts)
		daysLeft = math.Round(float64(ts-now)/float64(plane.Day)*10) / 10
		expired = ts <= now
	}
	var statusVal any
	if r.Status != nil {
		statusVal = *r.Status
	}
	return map[string]any{
		"id":         r.ID,
		"title":      title,
		"origin":     attrs["origin"],
		"visibility": attrs["visibility"],
		"url":        attrs["url"],
		"local_file": attrs["local_file"],
		"project":    attrs["project"],
		"updated_at": updatedISO,
		"expires_at": expiresISO,
		"days_left":  daysLeft,
		"expired":    expired,
		"status":     statusVal,
		"snippet":    snippet,
		"score":      score,
	}
}

func (p *Plane) findArtifactsInIndex(
	ctx context.Context,
	query string,
	limit int,
	rows []plane.Resource,
	now int64,
) []any {
	res, err := p.Search(ctx, query, limit, SearchFilters{Kind: "artifact"}, false)
	if err != nil || res == nil {
		return nil
	}
	live := make(map[string]plane.Resource, len(rows))
	for _, r := range rows {
		live[r.ID] = r
	}
	var found []any
	for _, h := range res.Hits {
		if h.Kind != "artifact" {
			continue
		}
		r, ok := live[h.EntryID]
		if !ok || !h.Relevant() {
			continue
		}
		found = append(found, artifactItemMap(r, now, h.Snippet, round4(h.Score)))
	}
	if len(found) == 0 {
		return nil
	}
	return found
}

func (p *Plane) FindArtifact(ctx context.Context, query string, limit int) map[string]any {
	if limit <= 0 {
		limit = 10
	}
	if limit > 50 {
		limit = 50
	}
	terms := dedupTerms(query)
	out := map[string]any{
		"query":   query,
		"results": []any{},
	}
	if len(terms) == 0 {
		out["error"] = errMap("empty_query", "查询里没有可用的词", "")
		return out
	}

	st, release, hasDB, err := p.openPlaneRO(ctx)
	if err != nil {
		out["error"] = errMap("store_error", fmt.Sprintf("读取状态库失败：%v", err), "")
		return out
	}
	defer release()

	rows, err := st.ListResources(ctx, plane.ResourceFilter{Kind: "artifact"})
	if err != nil {
		out["error"] = errMap("store_error", err.Error(), "")
		return out
	}
	if !hasDB || len(rows) == 0 {
		out["warning"] = "状态库里还没有工件（运行 kg plane collect artifacts）"
	}

	now := p.Now()
	if len(rows) > 0 {
		if indexed := p.findArtifactsInIndex(ctx, query, limit, rows, now); indexed != nil {
			out["results"] = indexed
			out["count"] = len(indexed)
			out["via"] = "index"
			return out
		}
	}

	scanner := p.ScrubberInstance().Scanner
	phrase := strings.ToLower(strings.TrimSpace(query))
	type scoredArt struct {
		score int
		ts    int64
		res   plane.Resource
		body  string
	}
	var scored []scoredArt
	for _, r := range rows {
		attrs := r.Attrs
		if attrs == nil {
			attrs = map[string]any{}
		}
		headParts := []string{r.Name}
		for _, k := range []string{"title", "origin", "project", "url"} {
			if v, ok := attrs[k]; ok && v != nil {
				headParts = append(headParts, fmt.Sprint(v))
			}
		}
		head := strings.ToLower(strings.Join(headParts, " "))
		body := ""
		if lf, ok := attrs["local_file"].(string); ok && strings.TrimSpace(lf) != "" {
			if txt := readArtifactLocalText(lf, scanner, artifactMaxBytes); txt != "" {
				body = txt
			}
		}
		lowBody := strings.ToLower(body)
		score := 0
		for _, t := range terms {
			if strings.Contains(head, t) {
				score += 3
			}
			if strings.Contains(lowBody, t) {
				score++
			}
		}
		if phrase != "" && strings.Contains(head, phrase) {
			score += 5
		}
		if score > 0 {
			ts := r.FirstSeen
			if u, ok := anyToInt64(attrs["updated_at"]); ok && u > 0 {
				ts = u
			}
			scored = append(scored, scoredArt{score: score, ts: ts, res: r, body: body})
		}
	}
	sort.SliceStable(scored, func(i, j int) bool {
		if scored[i].score != scored[j].score {
			return scored[i].score > scored[j].score
		}
		return scored[i].ts > scored[j].ts
	})

	results := make([]any, 0, min(len(scored), limit))
	for i := 0; i < len(scored) && i < limit; i++ {
		item := scored[i]
		snip := ""
		if item.body != "" {
			snip = snippetForTerms(item.body, terms, 160)
		}
		results = append(results, artifactItemMap(item.res, now, snip, item.score))
	}
	out["results"] = results
	out["count"] = len(scored)
	out["via"] = "words"
	return out
}

func readArtifactLocalText(path string, scanner *core.Scanner, maxBytes int64) string {
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".html", ".htm", ".md", ".markdown", ".txt":
	default:
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxBytes))
	if err != nil || len(raw) == 0 {
		return ""
	}
	text := string(raw)
	if ext == ".html" || ext == ".htm" {
		text = extractHTMLText(text)
	} else {
		text = strings.TrimSpace(text)
	}
	if text == "" {
		return ""
	}
	if scanner != nil {
		return scanner.Redact(text)
	}
	return text
}

var (
	htmlSkipTags = map[string]bool{
		"script": true, "style": true, "noscript": true, "template": true,
		"iframe": true, "object": true, "canvas": true, "title": true,
	}
	htmlBlockTags = map[string]bool{
		"p": true, "div": true, "section": true, "article": true, "header": true,
		"footer": true, "main": true, "aside": true, "nav": true, "li": true,
		"ul": true, "ol": true, "table": true, "tr": true, "h1": true, "h2": true,
		"h3": true, "h4": true, "h5": true, "h6": true, "pre": true, "blockquote": true,
		"figure": true, "figcaption": true, "br": true, "hr": true, "dt": true,
		"dd": true, "details": true, "summary": true, "text": true,
	}
)

// extractHTMLText strips HTML tags (skipping script/style/title) and collapses whitespace
// using pure stdlib with zero third-party dependencies.
func extractHTMLText(raw string) string {
	var b strings.Builder
	b.Grow(len(raw) / 2)
	skipDepth := 0

	for i := 0; i < len(raw); {
		if raw[i] != '<' {
			next := strings.IndexByte(raw[i:], '<')
			var chunk string
			if next < 0 {
				chunk = raw[i:]
				i = len(raw)
			} else {
				chunk = raw[i : i+next]
				i += next
			}
			if skipDepth == 0 {
				b.WriteString(html.UnescapeString(chunk))
			}
			continue
		}
		// Handle comments <!-- ... -->
		if strings.HasPrefix(raw[i:], "<!--") {
			end := strings.Index(raw[i+4:], "-->")
			if end < 0 {
				break
			}
			i += 4 + end + 3
			continue
		}
		closeIdx := strings.IndexByte(raw[i:], '>')
		if closeIdx < 0 {
			break
		}
		tagContent := strings.TrimSpace(raw[i+1 : i+closeIdx])
		i += closeIdx + 1
		if tagContent == "" || strings.HasPrefix(tagContent, "!") || strings.HasPrefix(tagContent, "?") {
			continue
		}
		isClosing := strings.HasPrefix(tagContent, "/")
		if isClosing {
			tagContent = strings.TrimSpace(tagContent[1:])
		}
		selfClosing := strings.HasSuffix(tagContent, "/")
		if selfClosing {
			tagContent = strings.TrimSpace(tagContent[:len(tagContent)-1])
		}
		tagName := strings.ToLower(tagContent)
		if sp := strings.IndexAny(tagName, " \t\n\r/"); sp >= 0 {
			tagName = tagName[:sp]
		}
		if htmlSkipTags[tagName] {
			if isClosing {
				if skipDepth > 0 {
					skipDepth--
				}
			} else if !selfClosing {
				skipDepth++
			}
			continue
		}
		if skipDepth == 0 {
			if htmlBlockTags[tagName] {
				b.WriteByte('\n')
			} else if !isClosing && (tagName == "td" || tagName == "th") {
				b.WriteByte(' ')
			}
		}
	}

	lines := strings.Split(b.String(), "\n")
	for idx, line := range lines {
		lines[idx] = strings.TrimSpace(multiSpaceRE.ReplaceAllString(line, " "))
	}
	return strings.TrimSpace(multiBlankRE.ReplaceAllString(strings.Join(lines, "\n"), "\n\n"))
}

// ── 7. similar_incidents ─────────────────────────────────────────────────────

type healAuditRecord struct {
	ID       string `json:"id"`
	At       int64  `json:"at"`
	Incident *int64 `json:"incident"`
	Action   string `json:"action"`
	Mode     string `json:"mode"`
	Result   string `json:"result"`
}

func readHealAudit(vaultRoot string) []healAuditRecord {
	path := filepath.Join(core.VaultPaths(vaultRoot).PlaneDir, "heal-audit.jsonl")
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out []healAuditRecord
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var rec healAuditRecord
		if err := json.Unmarshal([]byte(line), &rec); err == nil {
			out = append(out, rec)
		}
	}
	return out
}

func findRetroEntryPath(vaultRoot, entryID string) string {
	direct := filepath.Join(vaultRoot, "03-Debug", entryID+".md")
	if fileExists(direct) {
		return filepath.ToSlash(filepath.Join("03-Debug", entryID+".md"))
	}
	matches, _ := filepath.Glob(filepath.Join(vaultRoot, "*", entryID+".md"))
	sort.Strings(matches)
	for _, m := range matches {
		if fileExists(m) {
			if rel, err := filepath.Rel(vaultRoot, m); err == nil {
				return filepath.ToSlash(rel)
			}
		}
	}
	return ""
}

func (p *Plane) SimilarIncidents(ctx context.Context, text string, limit int, withEntries bool) map[string]any {
	if limit <= 0 {
		limit = 5
	}
	if limit > 20 {
		limit = 20
	}
	termFn := dedupTerms
	if !withEntries {
		// Brief fast-path: avoid loading the ~200MB gse dictionary on cold SessionStart hooks.
		termFn = fastDedupTerms
	}
	terms := termFn(text)
	out := map[string]any{
		"text":      text,
		"incidents": []any{},
	}
	if withEntries {
		out["retro_entries"] = []any{}
	}
	if len(terms) == 0 {
		out["error"] = errMap("empty_query", "描述里没有可用的词", "")
		return out
	}

	st, release, hasDB, err := p.openPlaneRO(ctx)
	if err != nil {
		out["error"] = errMap("store_error", fmt.Sprintf("读取状态库失败：%v", err), "")
		return out
	}
	defer release()

	rows, err := st.ListIncidents(ctx, plane.IncidentFilter{Limit: 2000})
	if err != nil {
		out["error"] = errMap("store_error", err.Error(), "")
		return out
	}

	names := make(map[string]string)
	for _, r := range rows {
		if _, ok := names[r.ResourceID]; !ok {
			res, _ := st.GetResource(ctx, r.ResourceID)
			if res != nil {
				names[r.ResourceID] = res.Name
			} else {
				names[r.ResourceID] = ""
			}
		}
	}

	type docEntry struct {
		inc    plane.Incident
		counts map[string]int
	}
	docs := make([]docEntry, 0, len(rows))
	df := make(map[string]int)
	for _, r := range rows {
		evStr := "{}"
		if r.Evidence != nil {
			if raw, mErr := MarshalCompactJSON(r.Evidence); mErr == nil {
				evStr = sliceRunes(string(raw), 2000)
			}
		}
		blob := strings.Join([]string{
			r.Rule,
			strings.ReplaceAll(r.Rule, ".", " "),
			r.ResourceID,
			names[r.ResourceID],
			r.Summary,
			evStr,
		}, " ")
		cnt := make(map[string]int)
		for _, t := range termFn(blob) {
			cnt[t]++
		}
		for t := range cnt {
			df[t]++
		}
		docs = append(docs, docEntry{inc: r, counts: cnt})
	}

	nDocs := float64(len(docs))
	if nDocs == 0 {
		nDocs = 1
	}
	type scoredInc struct {
		score float64
		inc   plane.Incident
	}
	var scored []scoredInc
	for _, d := range docs {
		var score float64
		for _, t := range terms {
			if d.counts[t] > 0 && df[t] > 0 {
				score += math.Log(1.0 + nDocs/float64(df[t]))
			}
		}
		if score > 0 {
			scored = append(scored, scoredInc{score: score, inc: d.inc})
		}
	}
	sort.SliceStable(scored, func(i, j int) bool {
		if scored[i].score != scored[j].score {
			return scored[i].score > scored[j].score
		}
		return scored[i].inc.OpenedAt > scored[j].inc.OpenedAt
	})

	var trail []healAuditRecord
	if len(scored) > 0 {
		trail = readHealAudit(p.Vault)
	}

	incOut := make([]any, 0, min(len(scored), limit))
	for i := 0; i < len(scored) && i < limit; i++ {
		sc := scored[i]
		r := sc.inc
		var retroOut any
		if r.EntryID != nil && *r.EntryID != "" {
			var pVal any
			if rel := findRetroEntryPath(p.Vault, *r.EntryID); rel != "" {
				pVal = rel
			}
			retroOut = map[string]any{
				"id":   *r.EntryID,
				"path": pVal,
			}
		}
		actions := make([]any, 0)
		for _, e := range trail {
			if e.Incident != nil && *e.Incident == r.ID {
				actions = append(actions, map[string]any{
					"action": e.Action,
					"mode":   e.Mode,
					"result": e.Result,
				})
				if len(actions) >= 10 {
					break
				}
			}
		}
		var mins any
		if r.ClosedAt != nil {
			mins = (*r.ClosedAt - r.OpenedAt) / 60
		}
		incOut = append(incOut, map[string]any{
			"id":        r.ID,
			"resource":  r.ResourceID,
			"rule":      r.Rule,
			"severity":  r.Severity,
			"summary":   r.Summary,
			"opened_at": formatISO(r.OpenedAt),
			"closed_at": formatISOPtr(r.ClosedAt),
			"minutes":   mins,
			"open":      r.ClosedAt == nil,
			"retro":     retroOut,
			"actions":   actions,
			"score":     math.Round(sc.score*1000) / 1000,
		})
	}
	out["incidents"] = incOut

	if !withEntries {
		return out
	}

	res, sErr := p.Search(ctx, text, 5, SearchFilters{Type: "debug"}, false)
	if sErr != nil {
		out["search_error"] = searchErrToMap(sErr)
	} else if res != nil {
		entries := make([]any, 0, len(res.Hits))
		for _, h := range res.Hits {
			entries = append(entries, map[string]any{
				"id":      h.EntryID,
				"title":   h.Title,
				"path":    h.Path,
				"snippet": h.Snippet,
				"score":   round4(h.Score),
			})
		}
		out["retro_entries"] = entries
	}
	if !hasDB {
		out["warning"] = "状态库还没建，没有历史事故；只查了知识库里的排障条目"
	}
	return out
}

func anyToInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int64:
		return x, true
	case float64:
		return int64(x), true
	case json.Number:
		n, err := x.Int64()
		return n, err == nil
	default:
		return 0, false
	}
}

func nilIfEmpty(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}
