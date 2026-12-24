package server

import (
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Zzhihon/knowledge-graph/go/internal/capture"
	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	"github.com/Zzhihon/knowledge-graph/go/internal/retrieval"
)

var (
	isoDateRE     = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	calloutHeadRE = regexp.MustCompile(`^\[!\w+\]`)
	wikiLinkSubRE = regexp.MustCompile(`\[\[([^\]|]+)\|?([^\]]*)\]\]`)
	paraSplitRE   = regexp.MustCompile(`\n\s*\n`)
	bulletLeadRE  = regexp.MustCompile(`^[-*]\s*`)
	quoteLeadRE   = regexp.MustCompile(`^>\s?`)
	mdInlineRE    = regexp.MustCompile("[*`_]")
)

type cachedCard struct {
	mtimeNS int64
	card    map[string]any
}

func (s *Server) registerVaultRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/health", s.handleHealth)
	mux.HandleFunc("GET /api/health/review", s.handleHealthReview)
	mux.HandleFunc("GET /api/health/gaps", s.handleHealthGaps)

	mux.HandleFunc("GET /api/stats", s.handleStats)
	mux.HandleFunc("GET /api/recent-feed", s.handleRecentFeed)
	mux.HandleFunc("GET /api/domains/overview", s.handleDomainsOverview)

	mux.HandleFunc("GET /api/library/overview", s.handleLibraryOverview)
	mux.HandleFunc("GET /api/library/entries", s.handleLibraryEntries)
	mux.HandleFunc("GET /api/library/file", s.handleLibraryFile)
	mux.HandleFunc("GET /api/library/daily/{date}", s.handleLibraryDaily)

	mux.HandleFunc("GET /api/entries/{id}", s.handleGetEntry)
	mux.HandleFunc("GET /api/entries/{id}/history", s.handleEntryHistory)

	mux.HandleFunc("GET /api/graph/network", s.handleGraphNetwork)
	mux.HandleFunc("GET /api/graph/backlinks/{id}", s.handleGraphBacklinks)
	mux.HandleFunc("GET /api/graph/history/{id}", s.handleGraphHistory)
	mux.HandleFunc("GET /api/graph/diff/{id}", s.handleEntryHistory)

	mux.HandleFunc("POST /api/sync", s.handleSync)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	modelOK := false
	if s.modelClient != nil && s.modelClient.IsConfigured() {
		if _, err := s.modelClient.Health(r.Context()); err == nil {
			modelOK = true
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"engine": "go",
		"vault":  filepath.Base(s.paths.VaultRoot),
		"now":    s.nowFn().Unix(),
		"legacy": s.legacyUpstream != "",
		"databases": map[string]bool{
			"plane":  fileExists(s.paths.StateDB),
			"vault":  fileExists(filepath.Join(retrieval.IndexDir(s.paths.VaultRoot), "vault.db")),
			"memory": fileExists(s.paths.MemoryDB),
		},
		"model_server": map[string]any{
			"url":       s.modelClient.BaseURL(),
			"available": modelOK,
		},
	})
}

func (s *Server) handleHealthReview(w http.ResponseWriter, r *http.Request) {
	domainFilter := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("domain")))
	cfg, _ := core.LoadProjectConfig(s.paths.VaultRoot)
	outdatedDays := 180
	confThreshold := 0.7
	if cfg != nil {
		if cfg.Review.AutoFlagOutdatedDays > 0 {
			outdatedDays = cfg.Review.AutoFlagOutdatedDays
		}
		if cfg.Agent.ConfidenceThreshold > 0 {
			confThreshold = cfg.Agent.ConfidenceThreshold
		}
	}

	now := s.nowFn().UTC()
	outdated := []map[string]any{}
	lowConf := []map[string]any{}
	drafts := []map[string]any{}

	for _, md := range retrieval.IterEntryFiles(s.paths.VaultRoot) {
		doc, err := core.ParseFile(md)
		if err != nil {
			continue
		}
		fm := doc.Meta
		if domainFilter != "" && !containsLower(fm.Domain, domainFilter) {
			continue
		}
		lastUpd := fm.Updated
		if lastUpd == "" {
			lastUpd = fm.Created
		}
		baseItem := func() map[string]any {
			dom := ""
			if len(fm.Domain) > 0 {
				dom = strings.Join(fm.Domain, ", ")
			}
			title := fm.Title
			if title == "" {
				title = strings.TrimSuffix(filepath.Base(md), filepath.Ext(md))
			}
			return map[string]any{
				"id":           fm.ID,
				"title":        title,
				"last_updated": lastUpd,
				"confidence":   fm.Confidence,
				"status":       fm.Status,
				"domain":       dom,
				"file_path":    md,
			}
		}

		if t, ok := parseFrontmatterDate(fm.Updated); ok {
			days := int(now.Sub(t).Hours() / 24)
			if days > outdatedDays {
				it := baseItem()
				it["days_stale"] = days
				outdated = append(outdated, it)
			}
		}
		if fm.Confidence != nil && *fm.Confidence < confThreshold {
			lowConf = append(lowConf, baseItem())
		}
		if strings.EqualFold(fm.Status, "draft") {
			drafts = append(drafts, baseItem())
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"outdated":       outdated,
		"low_confidence": lowConf,
		"drafts":         drafts,
	})
}

func (s *Server) handleHealthGaps(w http.ResponseWriter, _ *http.Request) {
	cfg, err := core.LoadProjectConfig(s.paths.VaultRoot)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{})
		return
	}
	counts := make(map[string]int)
	covered := make(map[string]map[string]struct{})
	for _, md := range retrieval.IterEntryFiles(s.paths.VaultRoot) {
		doc, err := core.ParseFile(md)
		if err != nil {
			continue
		}
		subDom, _ := doc.Meta.Raw["sub_domain"].(string)
		for _, d := range doc.Meta.Domain {
			counts[d]++
			if subDom != "" {
				if covered[d] == nil {
					covered[d] = make(map[string]struct{})
				}
				covered[d][subDom] = struct{}{}
			}
		}
	}
	out := make(map[string]any, len(cfg.Domains))
	for k, dc := range cfg.Domains {
		defSet := make(map[string]struct{}, len(dc.SubDomains))
		for _, sd := range dc.SubDomains {
			defSet[sd] = struct{}{}
		}
		covList := []string{}
		missList := []string{}
		for _, sd := range dc.SubDomains {
			if _, ok := covered[k][sd]; ok {
				covList = append(covList, sd)
			} else {
				missList = append(missList, sd)
			}
		}
		sort.Strings(covList)
		sort.Strings(missList)
		pct := 100.0
		if len(defSet) > 0 {
			pct = float64(len(covList)) / float64(len(defSet)) * 100.0
		}
		out[k] = map[string]any{
			"label":               dc.Label,
			"icon":                dc.Icon,
			"entry_count":         counts[k],
			"defined_sub_domains": dc.SubDomains,
			"covered_sub_domains": covList,
			"missing_sub_domains": missList,
			"coverage_percent":    float64(int(pct*10+0.5)) / 10,
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleStats(w http.ResponseWriter, _ *http.Request) {
	domainCounts := make(map[string]int)
	typeCounts := make(map[string]int)
	layerCounts := map[string]int{"principles": 0, "patterns": 0, "problems": 0}
	var totalConf float64
	confCount := 0
	totalItems := 0
	needsReview := 0
	now := s.nowFn().UTC()

	for _, md := range retrieval.IterEntryFiles(s.paths.VaultRoot) {
		doc, err := core.ParseFile(md)
		if err != nil {
			continue
		}
		totalItems++
		fm := doc.Meta
		if len(fm.Domain) == 0 {
			domainCounts["unknown"]++
		} else {
			for _, d := range fm.Domain {
				domainCounts[d]++
			}
		}
		t := fm.Type
		if t == "" {
			t = "unknown"
		}
		typeCounts[t]++
		switch fm.Type {
		case "principle":
			layerCounts["principles"]++
		case "pattern":
			layerCounts["patterns"]++
		case "problem", "debug":
			layerCounts["problems"]++
		}
		if fm.Confidence != nil {
			totalConf += *fm.Confidence
			confCount++
			if *fm.Confidence < 0.7 {
				needsReview++
			}
		} else if upd, ok := parseFrontmatterDate(fm.Updated); ok && now.Sub(upd).Hours()/24 > 180 {
			needsReview++
		}
	}
	domains := make([]string, 0, len(domainCounts))
	for k := range domainCounts {
		domains = append(domains, k)
	}
	sort.Strings(domains)
	avgConf := 0.0
	if confCount > 0 {
		avgConf = float64(int((totalConf/float64(confCount))*100+0.5)) / 100
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"total_items":    totalItems,
		"needs_review":   needsReview,
		"avg_confidence": avgConf,
		"domains":        domains,
		"type_counts":    typeCounts,
		"layer_counts":   layerCounts,
	})
}

func (s *Server) handleRecentFeed(w http.ResponseWriter, r *http.Request) {
	limit := parseIntQuery(r, "limit", 30, 1, 100)
	var rssItems, allItems []map[string]any
	for _, md := range retrieval.IterEntryFiles(s.paths.VaultRoot) {
		doc, err := core.ParseFile(md)
		if err != nil {
			continue
		}
		fm := doc.Meta
		feedName := ""
		isRSS := false
		for _, tag := range fm.Tags {
			if tag == "source:rss" {
				isRSS = true
			}
			if strings.HasPrefix(tag, "feed:") && feedName == "" {
				feedName = tag[5:]
			}
		}
		if feedName == "" {
			feedName = fm.Source.Type
		}
		dom := fm.Domain
		if len(dom) > 3 {
			dom = dom[:3]
		}
		item := map[string]any{
			"id":        fm.ID,
			"title":     fm.Title,
			"domain":    dom,
			"created":   fm.Created,
			"feed_name": feedName,
			"type":      fm.Type,
		}
		if isRSS {
			rssItems = append(rssItems, item)
		}
		allItems = append(allItems, item)
	}
	chosen := allItems
	if len(rssItems) > 0 {
		chosen = rssItems
	}
	sort.Slice(chosen, func(i, j int) bool {
		ci, _ := chosen[i]["created"].(string)
		cj, _ := chosen[j]["created"].(string)
		return ci > cj
	})
	if len(chosen) > limit {
		chosen = chosen[:limit]
	}
	if chosen == nil {
		chosen = []map[string]any{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": chosen, "total": len(chosen)})
}

func (s *Server) handleDomainsOverview(w http.ResponseWriter, _ *http.Request) {
	cfg, err := core.LoadProjectConfig(s.paths.VaultRoot)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"domains": []any{}})
		return
	}
	byDomain := make(map[string][]map[string]any)
	for _, md := range retrieval.IterEntryFiles(s.paths.VaultRoot) {
		doc, err := core.ParseFile(md)
		if err != nil {
			continue
		}
		fm := doc.Meta
		depth, _ := fm.Raw["depth"].(string)
		conf := 0.0
		if fm.Confidence != nil {
			conf = *fm.Confidence
		}
		item := map[string]any{
			"id":         fm.ID,
			"title":      fm.Title,
			"type":       fm.Type,
			"depth":      depth,
			"confidence": conf,
			"status":     fm.Status,
			"domain":     fm.Domain,
			"created":    fm.Created,
			"updated":    fm.Updated,
		}
		for _, d := range fm.Domain {
			byDomain[d] = append(byDomain[d], item)
		}
	}
	keys := make([]string, 0, len(cfg.Domains))
	for k := range cfg.Domains {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	domains := make([]map[string]any, 0, len(keys))
	for _, k := range keys {
		dc := cfg.Domains[k]
		entries := byDomain[k]
		if entries == nil {
			entries = []map[string]any{}
		}
		avgConf := 0.0
		if len(entries) > 0 {
			sum := 0.0
			for _, e := range entries {
				c, _ := e["confidence"].(float64)
				sum += c
			}
			avgConf = sum / float64(len(entries))
		}
		domains = append(domains, map[string]any{
			"key":         k,
			"label":       dc.Label,
			"icon":        dc.Icon,
			"sub_domains": dc.SubDomains,
			"metrics": map[string]any{
				"coverage":       0.0,
				"depth_score":    0.0,
				"freshness":      0.0,
				"avg_confidence": float64(int(avgConf*100+0.5)) / 100,
				"total_entries":  len(entries),
			},
			"entries": entries,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"domains": domains})
}

// ── Library endpoints (`/api/library/*`) ──────────────────────────────────────

func (s *Server) libraryCard(mdPath string) map[string]any {
	fi, err := os.Stat(mdPath)
	if err != nil {
		return nil
	}
	mtimeNS := fi.ModTime().UnixNano()
	mtimeSec := float64(mtimeNS) / 1e9
	rel, err := filepath.Rel(s.paths.VaultRoot, mdPath)
	if err != nil {
		return nil
	}
	relPosix := filepath.ToSlash(rel)
	board, _, _ := strings.Cut(relPosix, "/")

	s.libMu.RLock()
	cached, ok := s.libCache[mdPath]
	s.libMu.RUnlock()

	var base map[string]any
	if ok && cached.mtimeNS == mtimeNS {
		base = cached.card
	} else {
		stem := strings.TrimSuffix(filepath.Base(mdPath), filepath.Ext(mdPath))
		doc, pErr := core.ParseFile(mdPath)
		var fm core.Frontmatter
		body := ""
		if pErr == nil {
			fm = doc.Meta
			body = doc.Body
		} else {
			if raw, rErr := os.ReadFile(mdPath); rErr == nil {
				body = string(raw)
			}
		}
		id := fm.ID
		if id == "" {
			id = stem
		}
		title := fm.Title
		if title == "" {
			title = stem
		}
		tags := fm.Tags
		if len(tags) > 6 {
			tags = tags[:6]
		}
		if tags == nil {
			tags = []string{}
		}
		day, src := cardDateOf(fm, fi.ModTime())
		base = map[string]any{
			"id":         id,
			"title":      title,
			"type":       fm.Type,
			"status":     fm.Status,
			"tags":       tags,
			"updated":    fm.Updated,
			"date":       day,
			"dateSource": src,
			"summary":    plainSummary(body),
			"diagram":    strings.Contains(body, "```mermaid"),
		}
		s.libMu.Lock()
		s.libCache[mdPath] = cachedCard{mtimeNS: mtimeNS, card: base}
		s.libMu.Unlock()
	}

	out := make(map[string]any, len(base)+3)
	for k, v := range base {
		out[k] = v
	}
	out["path"] = relPosix
	out["board"] = board
	out["mtime"] = mtimeSec
	return out
}

func cardDateOf(fm core.Frontmatter, mtime time.Time) (string, string) {
	checks := [][2]string{
		{"source.date", fm.Source.Date},
		{"updated", fm.Updated},
		{"created", fm.Created},
	}
	for _, c := range checks {
		d := normalizeISODay(c[1])
		if d != "" {
			return d, c[0]
		}
	}
	return mtime.In(capture.ShanghaiTZ()).Format("2006-01-02"), "mtime"
}

func normalizeISODay(raw string) string {
	s := strings.Trim(strings.TrimSpace(raw), `"'`)
	if len(s) >= 10 {
		s = s[:10]
	}
	if !isoDateRE.MatchString(s) {
		return ""
	}
	if _, err := time.Parse("2006-01-02", s); err != nil {
		return ""
	}
	return s
}

func plainSummary(body string) string {
	for _, block := range paraSplitRE.Split(strings.ReplaceAll(body, "\r\n", "\n"), -1) {
		text := strings.TrimSpace(block)
		if text == "" || strings.HasPrefix(text, "#") || strings.HasPrefix(text, "|") ||
			strings.HasPrefix(text, "```") || strings.HasPrefix(text, "---") || strings.HasPrefix(text, "<") {
			continue
		}
		var kept []string
		for _, ln := range strings.Split(text, "\n") {
			ln = quoteLeadRE.ReplaceAllString(ln, "")
			if !calloutHeadRE.MatchString(strings.TrimSpace(ln)) {
				kept = append(kept, ln)
			}
		}
		joined := strings.TrimSpace(strings.Join(kept, "\n"))
		if joined == "" {
			continue
		}
		joined = bulletLeadRE.ReplaceAllString(joined, "")
		joined = wikiLinkSubRE.ReplaceAllStringFunc(joined, func(m string) string {
			sub := wikiLinkSubRE.FindStringSubmatch(m)
			if len(sub) == 3 && sub[2] != "" {
				return sub[2]
			}
			if len(sub) >= 2 {
				return sub[1]
			}
			return m
		})
		joined = mdInlineRE.ReplaceAllString(strings.Join(strings.Fields(joined), " "), "")
		if utf8.RuneCountInString(joined) > 160 {
			return string([]rune(joined)[:160]) + "…"
		}
		return joined
	}
	return ""
}

func (s *Server) listBoardFiles(board string) []string {
	if board == "" {
		return retrieval.IterEntryFiles(s.paths.VaultRoot)
	}
	allowed := false
	for _, d := range core.VaultEntryDirs {
		if d == board {
			allowed = true
			break
		}
	}
	if !allowed {
		return nil
	}
	folder := filepath.Join(s.paths.VaultRoot, board)
	var files []string
	_ = filepath.WalkDir(folder, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if strings.HasSuffix(strings.ToLower(d.Name()), ".md") {
			files = append(files, path)
		}
		return nil
	})
	sort.Strings(files)
	return files
}

func (s *Server) handleLibraryOverview(w http.ResponseWriter, _ *http.Request) {
	counts := make(map[string]int)
	index := make(map[string][]string)
	for _, md := range s.listBoardFiles("") {
		card := s.libraryCard(md)
		if card == nil {
			continue
		}
		board, _ := card["board"].(string)
		title, _ := card["title"].(string)
		relPath, _ := card["path"].(string)
		id, _ := card["id"].(string)
		stem := strings.TrimSuffix(filepath.Base(md), filepath.Ext(md))

		counts[board]++
		entry := []string{title, relPath, board}
		index[stem] = entry
		if _, exists := index[id]; !exists && id != "" {
			index[id] = entry
		}
	}

	dailies := listDailyDates(s.paths.VaultRoot)
	writeJSON(w, http.StatusOK, map[string]any{
		"counts":  counts,
		"index":   index,
		"dailies": dailies,
	})
}

func listDailyDates(vaultRoot string) []string {
	dir := filepath.Join(vaultRoot, "00-Index", "Daily")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return []string{}
	}
	var dates []string
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".md") {
			continue
		}
		dates = append(dates, strings.TrimSuffix(ent.Name(), ".md"))
	}
	sort.Sort(sort.Reverse(sort.StringSlice(dates)))
	return dates
}

func (s *Server) handleLibraryEntries(w http.ResponseWriter, r *http.Request) {
	board := strings.TrimSpace(r.URL.Query().Get("board"))
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	limit := parseIntQuery(r, "limit", 60, 1, 300)

	var words []string
	for _, w := range strings.Fields(strings.ToLower(q)) {
		if w != "" {
			words = append(words, w)
		}
	}

	cards := make([]map[string]any, 0)
	for _, md := range s.listBoardFiles(board) {
		if len(words) > 0 {
			raw, err := os.ReadFile(md)
			if err != nil {
				continue
			}
			lower := strings.ToLower(string(raw))
			ok := true
			for _, word := range words {
				if !strings.Contains(lower, word) {
					ok = false
					break
				}
			}
			if !ok {
				continue
			}
		}
		if c := s.libraryCard(md); c != nil {
			cards = append(cards, c)
		}
	}

	sort.SliceStable(cards, func(i, j int) bool {
		di, _ := cards[i]["date"].(string)
		dj, _ := cards[j]["date"].(string)
		if di != dj {
			return di > dj
		}
		mi, _ := cards[i]["mtime"].(float64)
		mj, _ := cards[j]["mtime"].(float64)
		return mi > mj
	})
	if len(cards) > limit {
		cards = cards[:limit]
	}
	writeJSON(w, http.StatusOK, cards)
}

func (s *Server) handleLibraryFile(w http.ResponseWriter, r *http.Request) {
	rel := strings.TrimSpace(r.URL.Query().Get("path"))
	s.serveVaultMarkdown(w, rel)
}

func (s *Server) handleLibraryDaily(w http.ResponseWriter, r *http.Request) {
	day := r.PathValue("date")
	if !isoDateRE.MatchString(day) {
		writeDetailError(w, http.StatusBadRequest, "日期格式是 YYYY-MM-DD")
		return
	}
	s.serveVaultMarkdown(w, filepath.ToSlash(filepath.Join("00-Index", "Daily", day+".md")))
}

func (s *Server) serveVaultMarkdown(w http.ResponseWriter, rel string) {
	if rel == "" || strings.Contains(rel, "..") {
		writeDetailError(w, http.StatusNotFound, "没有这个文件")
		return
	}
	realRoot, err := filepath.EvalSymlinks(s.paths.VaultRoot)
	if err != nil {
		realRoot = s.paths.VaultRoot
	}
	cand := filepath.Join(realRoot, filepath.FromSlash(rel))
	realFile, err := filepath.EvalSymlinks(cand)
	if err != nil || !isWithinDir(realFile, realRoot) || strings.ToLower(filepath.Ext(realFile)) != ".md" {
		writeDetailError(w, http.StatusNotFound, "没有这个文件")
		return
	}
	info, err := os.Stat(realFile)
	if err != nil || info.IsDir() {
		writeDetailError(w, http.StatusNotFound, "没有这个文件")
		return
	}
	doc, err := core.ParseFile(realFile)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}
	relClean, _ := filepath.Rel(realRoot, realFile)
	meta := doc.Meta.Raw
	if meta == nil {
		meta = map[string]any{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"path":    filepath.ToSlash(relClean),
		"vault":   filepath.Base(realRoot),
		"meta":    meta,
		"content": doc.Body,
	})
}

// ── Single Entry & Git History (`/api/entries/{id}`) ──────────────────────────

func (s *Server) handleGetEntry(w http.ResponseWriter, r *http.Request) {
	entryID := r.PathValue("id")
	md := retrieval.FindEntryFile(s.paths.VaultRoot, entryID)
	if md == "" {
		writeDetailError(w, http.StatusNotFound, "Entry not found")
		return
	}
	doc, err := core.ParseFile(md)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}
	baseRoot := s.paths.VaultRoot
	if rr, err := filepath.EvalSymlinks(baseRoot); err == nil {
		baseRoot = rr
	}
	rel, _ := filepath.Rel(baseRoot, md)
	fm := doc.Meta
	id := fm.ID
	if id == "" {
		id = entryID
	}
	depth, _ := fm.Raw["depth"].(string)
	reviewDate, _ := fm.Raw["review_date"].(string)
	difficulty := fm.Raw["difficulty"]
	var domainVal any = ""
	if len(fm.Domain) == 1 {
		domainVal = fm.Domain[0]
	} else if len(fm.Domain) > 1 {
		domainVal = fm.Domain
	}
	tags := fm.Tags
	if tags == nil {
		tags = []string{}
	}
	related := fm.Related
	if related == nil {
		related = []string{}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"id":            id,
		"title":         fm.Title,
		"domain":        domainVal,
		"type":          fm.Type,
		"depth":         depth,
		"status":        fm.Status,
		"confidence":    fm.Confidence,
		"tags":          tags,
		"created":       fm.Created,
		"updated":       fm.Updated,
		"review_date":   reviewDate,
		"related":       related,
		"difficulty":    difficulty,
		"content":       doc.Body,
		"file_path":     md,
		"relative_path": filepath.ToSlash(rel),
		"vault_name":    filepath.Base(s.paths.VaultRoot),
	})
}

func (s *Server) handleEntryHistory(w http.ResponseWriter, r *http.Request) {
	entryID := r.PathValue("id")
	limit := parseIntQuery(r, "limit", 10, 1, 100)
	history := retrieval.GitEntryHistory(r.Context(), s.paths.VaultRoot, entryID, limit)
	writeJSON(w, http.StatusOK, history)
}

// ── Graph (`/api/graph/network`, `/api/graph/backlinks/{id}`, `/api/graph/history/{id}`) ──

func (s *Server) handleGraphNetwork(w http.ResponseWriter, r *http.Request) {
	nodes := make([]map[string]any, 0)
	domainsSet := make(map[string]struct{})
	titleByID := make(map[string]string)

	for _, md := range retrieval.IterEntryFiles(s.paths.VaultRoot) {
		doc, err := core.ParseFile(md)
		if err != nil || doc.Meta.ID == "" {
			continue
		}
		fm := doc.Meta
		dom := fm.Domain
		if dom == nil {
			dom = []string{}
		}
		for _, d := range dom {
			domainsSet[d] = struct{}{}
		}
		tags := fm.Tags
		if tags == nil {
			tags = []string{}
		}
		depth, _ := fm.Raw["depth"].(string)
		title := fm.Title
		if title == "" {
			title = fm.ID
		}
		titleByID[fm.ID] = title
		nodes = append(nodes, map[string]any{
			"id":         fm.ID,
			"title":      title,
			"domain":     dom,
			"type":       fm.Type,
			"depth":      depth,
			"status":     fm.Status,
			"confidence": fm.Confidence,
			"tags":       tags,
		})
	}

	edges := make([]map[string]any, 0)
	edgeTypeSet := make(map[string]struct{})
	if vStore, err := s.getVaultRO(r.Context()); err == nil {
		if links, lErr := vStore.AllLinks(r.Context()); lErr == nil {
			for _, l := range links {
				if l.Src == "" || l.Dst == "" {
					continue
				}
				edges = append(edges, map[string]any{
					"source": l.Src,
					"target": l.Dst,
					"type":   l.Kind,
				})
				edgeTypeSet[l.Kind] = struct{}{}
			}
		}
	}

	edgeTypes := make([]string, 0, len(edgeTypeSet))
	for t := range edgeTypeSet {
		edgeTypes = append(edgeTypes, t)
	}
	sort.Strings(edgeTypes)
	if len(edgeTypes) == 0 {
		edgeTypes = []string{"wikilink", "related", "supersedes"}
	}

	domains := make([]string, 0, len(domainsSet))
	for d := range domainsSet {
		domains = append(domains, d)
	}
	sort.Strings(domains)

	writeJSON(w, http.StatusOK, map[string]any{
		"nodes": nodes,
		"edges": edges,
		"meta": map[string]any{
			"domains":    domains,
			"edge_types": edgeTypes,
			"node_count": len(nodes),
			"edge_count": len(edges),
		},
	})
}

func (s *Server) handleGraphBacklinks(w http.ResponseWriter, r *http.Request) {
	entryID := r.PathValue("id")
	type backlink struct {
		SourceID     string `json:"source_id"`
		SourceTitle  string `json:"source_title"`
		SourceDomain string `json:"source_domain"`
		LinkType     string `json:"link_type"`
		RelType      string `json:"rel_type"`
	}

	// Build fast entry metadata index from vault.
	metaByID := make(map[string]core.Frontmatter)
	targetTitle := ""
	allDocs := make([]core.Document, 0)
	for _, md := range retrieval.IterEntryFiles(s.paths.VaultRoot) {
		doc, err := core.ParseFile(md)
		if err != nil || doc.Meta.ID == "" {
			continue
		}
		metaByID[doc.Meta.ID] = doc.Meta
		if doc.Meta.ID == entryID {
			targetTitle = doc.Meta.Title
		}
		allDocs = append(allDocs, doc)
	}

	seen := make(map[string]backlink)
	firstDom := func(d []string) string {
		if len(d) > 0 {
			return d[0]
		}
		return ""
	}

	// 1. SQLite entry_links inbound edges (priority).
	if vStore, err := s.getVaultRO(r.Context()); err == nil {
		if incoming, iErr := vStore.IncomingLinks(r.Context(), entryID); iErr == nil {
			for _, l := range incoming {
				fm := metaByID[l.Src]
				title := fm.Title
				if title == "" {
					title = l.Src
				}
				seen[l.Src] = backlink{
					SourceID:     l.Src,
					SourceTitle:  title,
					SourceDomain: firstDom(fm.Domain),
					LinkType:     "graph_relation",
					RelType:      l.Kind,
				}
			}
		}
	}

	// 2. Markdown [[wikilink]] + frontmatter related scan.
	matchLower := map[string]struct{}{strings.ToLower(entryID): {}}
	if strings.TrimSpace(targetTitle) != "" {
		matchLower[strings.ToLower(strings.TrimSpace(targetTitle))] = struct{}{}
	}
	for _, doc := range allDocs {
		srcID := doc.Meta.ID
		if srcID == "" || srcID == entryID {
			continue
		}
		if _, exists := seen[srcID]; exists {
			continue
		}
		matched := false
		for _, wl := range doc.Wikilinks {
			if _, ok := matchLower[strings.ToLower(wl)]; ok {
				matched = true
				break
			}
		}
		if !matched {
			for _, rel := range doc.Meta.Related {
				t := core.CleanWikilinkTarget(rel)
				if _, ok := matchLower[strings.ToLower(t)]; ok {
					matched = true
					break
				}
			}
		}
		if matched {
			title := doc.Meta.Title
			if title == "" {
				title = srcID
			}
			seen[srcID] = backlink{
				SourceID:     srcID,
				SourceTitle:  title,
				SourceDomain: firstDom(doc.Meta.Domain),
				LinkType:     "wiki_link",
				RelType:      "wiki",
			}
		}
	}

	out := make([]backlink, 0, len(seen))
	for _, bl := range seen {
		out = append(out, bl)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SourceID < out[j].SourceID })
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGraphHistory(w http.ResponseWriter, r *http.Request) {
	entryID := r.PathValue("id")
	byID := make(map[string]core.Frontmatter)
	supersededBy := make(map[string]string)
	for _, md := range retrieval.IterEntryFiles(s.paths.VaultRoot) {
		doc, err := core.ParseFile(md)
		if err != nil || doc.Meta.ID == "" {
			continue
		}
		idLower := strings.ToLower(doc.Meta.ID)
		byID[idLower] = doc.Meta
		if sup := strings.TrimSpace(doc.Meta.Supersedes); sup != "" {
			supersededBy[strings.ToLower(sup)] = idLower
		}
	}
	cur := strings.ToLower(entryID)
	if _, ok := byID[cur]; !ok {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	// Walk back to oldest ancestor.
	visited := map[string]bool{cur: true}
	root := cur
	for {
		prev := strings.ToLower(strings.TrimSpace(byID[root].Supersedes))
		if prev == "" || visited[prev] {
			break
		}
		if _, ok := byID[prev]; !ok {
			break
		}
		visited[prev] = true
		root = prev
	}
	// Walk forward along supersededBy.
	var chain []map[string]any
	seenFwd := make(map[string]bool)
	for node := root; node != "" && !seenFwd[node]; node = supersededBy[node] {
		seenFwd[node] = true
		fm, ok := byID[node]
		if !ok {
			break
		}
		chain = append(chain, map[string]any{
			"id":         fm.ID,
			"title":      fm.Title,
			"created":    fm.Created,
			"confidence": fm.Confidence,
			"status":     fm.Status,
			"is_current": strings.EqualFold(fm.ID, entryID),
		})
	}
	if len(chain) <= 1 {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	writeJSON(w, http.StatusOK, chain)
}

// ── Sync (`/api/sync`) ────────────────────────────────────────────────────────

func (s *Server) handleSync(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Full bool `json:"full"`
	}
	if err := decodeJSONBody(r, &req, 64*1024); err != nil {
		writeDetailError(w, http.StatusBadRequest, "无效的 JSON 请求体")
		return
	}
	ix := retrieval.NewIndexer(s.paths.VaultRoot, s.modelClient)
	var (
		report *retrieval.UpdateReport
		err    error
	)
	if req.Full {
		report, err = ix.Rebuild(r.Context(), retrieval.IndexOptions{})
	} else {
		report, err = ix.Update(r.Context(), retrieval.IndexOptions{})
		if err != nil && strings.Contains(err.Error(), retrieval.ErrIndexMissing.Error()) {
			report, err = ix.Rebuild(r.Context(), retrieval.IndexOptions{})
		}
	}
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Refresh cached RO handle so subsequent queries observe any new schema/tables.
	s.resetVaultRO()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"mode":    report.Mode,
		"added":   report.Added,
		"updated": report.Modified,
		"deleted": report.Deleted,
		"entries": report.Entries,
		"chunks":  report.Chunks,
		"links":   report.Links,
		"seconds": report.Seconds,
		"report":  report,
	})
}

// ── Utilities ─────────────────────────────────────────────────────────────────

func parseIntQuery(r *http.Request, key string, def, minVal, maxVal int) int {
	raw := strings.TrimSpace(r.URL.Query().Get(key))
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	if v < minVal {
		return minVal
	}
	if v > maxVal {
		return maxVal
	}
	return v
}

func parseBoolQuery(r *http.Request, key string) bool {
	v := strings.ToLower(strings.TrimSpace(r.URL.Query().Get(key)))
	return v == "1" || v == "true" || v == "yes"
}

func parseFrontmatterDate(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05Z", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

func containsLower(list []string, target string) bool {
	for _, item := range list {
		if strings.EqualFold(strings.TrimSpace(item), target) {
			return true
		}
	}
	return false
}

func fileExists(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && !fi.IsDir()
}
