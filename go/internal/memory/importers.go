package memory

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	storemem "github.com/Zzhihon/knowledge-graph/go/internal/store/memory"
)

// ImportCandidate mirrors kg/memory/model.py::ImportCandidate.
type ImportCandidate struct {
	Index        int     `json:"index"`
	Source       string  `json:"source"`
	Locator      string  `json:"locator"`
	Kind         string  `json:"kind"`
	Content      string  `json:"content"`
	Boundary     *string `json:"boundary"`
	Scope        *string `json:"scope"`
	Project      *string `json:"project"`
	CanonicalKey *string `json:"canonical_key"`
	Title        string  `json:"title"`
	SkipReason   *string `json:"skip_reason"`
}

// ImportCounts summarizes counts in ImportReport.
type ImportCounts struct {
	ToImport          int `json:"to_import"`
	Imported          int `json:"imported"`
	SkippedDuplicate  int `json:"skipped_duplicate"`
	SkippedTombstoned int `json:"skipped_tombstoned"`
	SkippedSensitive  int `json:"skipped_sensitive"`
	SkippedDenied     int `json:"skipped_denied"`
	SkippedUnselected int `json:"skipped_unselected"`
}

// ImportReport mirrors kg/memory/model.py::ImportReport.
type ImportReport struct {
	DryRun            bool                    `json:"dry_run"`
	Counts            ImportCounts            `json:"counts"`
	ToImport          []ImportCandidate       `json:"to_import"`
	Imported          []storemem.MemoryRecord `json:"imported"`
	SkippedDuplicate  []ImportCandidate       `json:"skipped_duplicate"`
	SkippedTombstoned []ImportCandidate       `json:"skipped_tombstoned"`
	SkippedSensitive  []ImportCandidate       `json:"skipped_sensitive"`
	SkippedDenied     []ImportCandidate       `json:"skipped_denied"`
	SkippedUnselected []ImportCandidate       `json:"skipped_unselected"`
}

var (
	claudeTypeMap = map[string]string{
		"feedback":  "rule",
		"user":      "preference",
		"project":   "fact",
		"reference": "fact",
	}
	impBulletRE       = regexp.MustCompile(`^\s*(?:[-*+]|\d+\.)\s+(.*)$`)
	impHeadingRE      = regexp.MustCompile(`^\s*#{1,6}\s+(.*)$`)
	codexFiles        = []string{"MEMORY.md", "memory_summary.md"}
	codexRolloutRE    = regexp.MustCompile(`(?i)(?:^|[\s` + "`" + `(/])rollout_summaries/[^\s` + "`" + `)]+\.md\b`)
	codexCWDRE        = regexp.MustCompile(`\bcwd=([^,\s)\]]+)`)
	codexSkipHeadings = []string{"keyword", "keywords", "tag", "tags", "rollout", "index", "关键词", "索引"}
	sentencePunctRE   = regexp.MustCompile(`[。！？；.!?]|->|→`)
	commaSplitRE      = regexp.MustCompile(`[,，、]`)
	relaxedEncodeRE   = regexp.MustCompile(`[/._]`)
	multiBlankLineRE  = regexp.MustCompile(`\n{3,}`)
)

func (r *ImportReport) refreshCounts() {
	r.Counts = ImportCounts{
		ToImport:          len(r.ToImport),
		Imported:          len(r.Imported),
		SkippedDuplicate:  len(r.SkippedDuplicate),
		SkippedTombstoned: len(r.SkippedTombstoned),
		SkippedSensitive:  len(r.SkippedSensitive),
		SkippedDenied:     len(r.SkippedDenied),
		SkippedUnselected: len(r.SkippedUnselected),
	}
}

func truncateImportContent(text string, maxChars int) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " \t\r")
	}
	cleaned := strings.TrimSpace(multiBlankLineRE.ReplaceAllString(strings.Join(lines, "\n"), "\n\n"))
	if utf8.RuneCountInString(cleaned) <= maxChars {
		return cleaned
	}
	compact := strings.Join(strings.Fields(cleaned), " ")
	if utf8.RuneCountInString(compact) <= maxChars {
		return compact
	}
	runes := []rune(compact)
	cut := strings.TrimRight(string(runes[:maxChars-3]), " \t")
	if idx := strings.LastIndex(cut, " "); idx > 0 && utf8.RuneCountInString(cut) > 40 {
		wordCut := strings.TrimRight(cut[:idx], " \t")
		if utf8.RuneCountInString(wordCut) >= maxChars/2 {
			cut = wordCut
		}
	}
	return cut + "..."
}

func encodePath(p string, relaxed bool) string {
	if relaxed {
		return relaxedEncodeRE.ReplaceAllString(p, "-")
	}
	return strings.ReplaceAll(p, "/", "-")
}

func encodeSegment(name string, relaxed bool) string {
	if relaxed {
		return relaxedEncodeRE.ReplaceAllString(name, "-")
	}
	return strings.ReplaceAll(name, "/", "-")
}

func pathVariants(resolved, raw string) []string {
	out := []string{resolved}
	add := func(v string) {
		if v == "" {
			return
		}
		for _, x := range out {
			if x == v {
				return
			}
		}
		out = append(out, v)
	}
	add(raw)
	for _, pref := range []string{"/private/var/", "/private/tmp"} {
		if strings.HasPrefix(resolved, pref) {
			add(strings.TrimPrefix(resolved, "/private"))
		}
	}
	return out
}

func walkEncodedRemainder(baseDir, remainder string, relaxed bool) string {
	current := baseDir
	rem := remainder
	for depth := 0; rem != "" && depth < 16; depth++ {
		entries, err := os.ReadDir(current)
		if err != nil {
			break
		}
		type encChild struct {
			enc  string
			path string
		}
		var children []encChild
		for _, e := range entries {
			if e.IsDir() {
				children = append(children, encChild{
					enc:  encodeSegment(e.Name(), relaxed),
					path: filepath.Join(current, e.Name()),
				})
			}
		}
		sort.Slice(children, func(i, j int) bool {
			return len(children[i].enc) > len(children[j].enc)
		})
		matched := ""
		nextRem := rem
		for _, ch := range children {
			if ch.enc == "" {
				continue
			}
			if rem == ch.enc {
				matched = ch.path
				nextRem = ""
				break
			}
			if strings.HasPrefix(rem, ch.enc+"-") {
				matched = ch.path
				nextRem = rem[len(ch.enc)+1:]
				break
			}
		}
		if matched == "" {
			break
		}
		current = matched
		rem = nextRem
	}
	if rem != "" {
		return filepath.Join(current, rem)
	}
	return current
}

// ResolveClaudeProjectDir safely maps an encoded Claude project directory name
// to a BoundaryMatch (or nil if denied/unknown).
func ResolveClaudeProjectDir(encodedName string, cfg *core.BoundariesConfig) *core.BoundaryMatch {
	if encodedName == "" || cfg == nil || len(cfg.Boundaries) == 0 {
		return nil
	}

	findBest := func(relaxed bool) string {
		type cand struct {
			prefixLen int
			exact     int
			isDeny    int
			recovered string
		}
		var cands []cand

		for idx, denied := range cfg.Deny {
			rawDenied := ""
			if idx < len(cfg.DenyRaw) {
				rawDenied = cfg.DenyRaw[idx]
			}
			for _, v := range pathVariants(denied, rawDenied) {
				enc := encodePath(v, relaxed)
				if encodedName == enc {
					cands = append(cands, cand{len(enc), 1, 1, denied})
				} else if strings.HasPrefix(encodedName, enc+"-") {
					rem := encodedName[len(enc)+1:]
					cands = append(cands, cand{len(enc), 0, 1, walkEncodedRemainder(denied, rem, relaxed)})
				}
			}
		}
		for _, pol := range cfg.Boundaries {
			for _, root := range pol.Roots {
				for _, v := range pathVariants(root.Path, root.RawPath) {
					enc := encodePath(v, relaxed)
					if encodedName == enc {
						cands = append(cands, cand{len(enc), 1, 0, root.Path})
					} else if !root.Exact && strings.HasPrefix(encodedName, enc+"-") {
						rem := encodedName[len(enc)+1:]
						cands = append(cands, cand{len(enc), 0, 0, walkEncodedRemainder(root.Path, rem, relaxed)})
					}
				}
			}
		}
		if len(cands) == 0 {
			return ""
		}
		sort.Slice(cands, func(i, j int) bool {
			if cands[i].prefixLen != cands[j].prefixLen {
				return cands[i].prefixLen > cands[j].prefixLen
			}
			if cands[i].exact != cands[j].exact {
				return cands[i].exact > cands[j].exact
			}
			return cands[i].isDeny > cands[j].isDeny
		})
		return cands[0].recovered
	}

	recovered := findBest(false)
	if recovered == "" {
		recovered = findBest(true)
	}
	if recovered == "" {
		return nil
	}
	return storemem.ResolveCWD(recovered, cfg)
}

func parseClaudeMemoryFile(mdFile string) (kind, content, title string, canonKey *string, ok bool) {
	rawBytes, err := os.ReadFile(mdFile)
	if err != nil || strings.TrimSpace(string(rawBytes)) == "" {
		return "", "", "", nil, false
	}
	rawText := string(rawBytes)
	meta := map[string]any{}
	body := rawText
	if doc, pErr := core.ParseDocument(rawBytes); pErr == nil && doc.HasFrontmatter {
		if doc.Meta.Raw != nil {
			meta = doc.Meta.Raw
		}
		body = doc.Body
	}
	rawType := strings.ToLower(metaStr(meta, "type"))
	kind = "fact"
	if mapped, exists := claudeTypeMap[rawType]; exists {
		kind = mapped
	}
	stem := strings.TrimSuffix(filepath.Base(mdFile), filepath.Ext(mdFile))
	title = metaStr(meta, "name")
	if title == "" {
		title = stem
	}
	desc := metaStr(meta, "description")
	text := strings.TrimSpace(body)
	if text == "" {
		text = desc
	}
	if text == "" {
		return "", "", "", nil, false
	}
	content = truncateImportContent(text, storemem.MaxContentChars)
	if ck := strings.ToLower(metaStr(meta, "canonical_key")); ck != "" {
		canonKey = &ck
	}
	return kind, content, title, canonKey, true
}

// ScanClaudeMemories scans `<claudeProjectsDir>/*/memory/*.md` strictly read-only.
func ScanClaudeMemories(claudeProjectsDir string, cfg *core.BoundariesConfig) []ImportCandidate {
	entries, err := os.ReadDir(claudeProjectsDir)
	if err != nil {
		return []ImportCandidate{}
	}
	var projNames []string
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			projNames = append(projNames, e.Name())
		}
	}
	sort.Strings(projNames)

	cands := make([]ImportCandidate, 0)
	idx := 0
	for _, projName := range projNames {
		memDir := filepath.Join(claudeProjectsDir, projName, "memory")
		files, err := os.ReadDir(memDir)
		if err != nil {
			continue
		}
		var fileNames []string
		for _, f := range files {
			if f.IsDir() || strings.HasPrefix(f.Name(), ".") {
				continue
			}
			low := strings.ToLower(f.Name())
			if !strings.HasSuffix(low, ".md") || low == "memory.md" {
				continue
			}
			fileNames = append(fileNames, f.Name())
		}
		sort.Strings(fileNames)

		match := ResolveClaudeProjectDir(projName, cfg)
		for _, fname := range fileNames {
			kind, content, title, canonKey, ok := parseClaudeMemoryFile(filepath.Join(memDir, fname))
			if !ok {
				continue
			}
			locator := projName + "/memory/" + fname
			if match == nil || !match.AllowWrite {
				denied := "denied"
				cands = append(cands, ImportCandidate{
					Index: idx, Source: "claude_memory", Locator: locator,
					Kind: kind, Content: content, CanonicalKey: canonKey,
					Title: title, SkipReason: &denied,
				})
			} else {
				bnd := match.Boundary
				sc := storemem.DefaultScope(match)
				var proj *string
				if match.Project != "" {
					p := match.Project
					proj = &p
				}
				cands = append(cands, ImportCandidate{
					Index: idx, Source: "claude_memory", Locator: locator,
					Kind: kind, Content: content, Boundary: &bnd, Scope: &sc,
					Project: proj, CanonicalKey: canonKey, Title: title,
				})
			}
			idx++
		}
	}
	return cands
}

func isCodexNoiseBullet(heading, text string) bool {
	cleaned := strings.TrimSpace(text)
	if cleaned == "" {
		return true
	}
	if codexRolloutRE.MatchString(cleaned) {
		return true
	}
	lowHead := strings.ToLower(strings.TrimSpace(heading))
	for _, tok := range codexSkipHeadings {
		if strings.Contains(lowHead, tok) {
			return true
		}
	}
	if !sentencePunctRE.MatchString(cleaned) {
		rawParts := commaSplitRE.Split(cleaned, -1)
		var parts []string
		totalLen := 0
		for _, p := range rawParts {
			if s := strings.TrimSpace(p); s != "" {
				parts = append(parts, s)
				totalLen += utf8.RuneCountInString(s)
			}
		}
		if len(parts) >= 4 && float64(totalLen)/float64(len(parts)) <= 28 {
			return true
		}
	}
	return false
}

func codexBulletCrossesBoundary(text string, cfg *core.BoundariesConfig) bool {
	for _, m := range codexCWDRE.FindAllStringSubmatch(text, -1) {
		if len(m) < 2 {
			continue
		}
		rawCWD := strings.Trim(m[1], "`\"'")
		if rawCWD == "" {
			continue
		}
		res := storemem.ResolveCWD(rawCWD, cfg)
		if res == nil || res.Boundary != "personal" {
			return true
		}
	}
	return false
}

func inferCodexKind(heading string) string {
	low := strings.ToLower(heading)
	for _, w := range []string{"preference", "偏好", "style", "风格"} {
		if strings.Contains(low, w) {
			return "preference"
		}
	}
	for _, w := range []string{"rule", "feedback", "规则", "规范", "约束"} {
		if strings.Contains(low, w) {
			return "rule"
		}
	}
	return "fact"
}

type mdBullet struct {
	lineno  int
	heading string
	text    string
}

func extractMarkdownBullets(text string) []mdBullet {
	var (
		bullets    []mdBullet
		heading    string
		curLine    int
		curHeading string
		curParts   []string
	)
	flush := func() {
		if len(curParts) > 0 {
			joined := strings.TrimSpace(strings.Join(curParts, " "))
			if joined != "" {
				bullets = append(bullets, mdBullet{lineno: curLine, heading: curHeading, text: joined})
			}
		}
		curLine = 0
		curHeading = ""
		curParts = nil
	}

	for idx, rawLine := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		lineno := idx + 1
		if hm := impHeadingRE.FindStringSubmatch(rawLine); len(hm) > 1 {
			flush()
			heading = strings.TrimSpace(hm[1])
			continue
		}
		if bm := impBulletRE.FindStringSubmatch(rawLine); len(bm) > 1 {
			flush()
			if body := strings.TrimSpace(bm[1]); body != "" {
				curLine = lineno
				curHeading = heading
				curParts = []string{body}
			}
			continue
		}
		if len(curParts) > 0 && strings.TrimSpace(rawLine) != "" && (strings.HasPrefix(rawLine, "  ") || strings.HasPrefix(rawLine, "\t")) {
			curParts = append(curParts, strings.TrimSpace(rawLine))
			continue
		}
		if strings.TrimSpace(rawLine) == "" {
			flush()
		}
	}
	flush()
	return bullets
}

// ScanCodexMemories scans `MEMORY.md` and `memory_summary.md` under codexMemoriesDir read-only.
func ScanCodexMemories(codexMemoriesDir string, cfg *core.BoundariesConfig) []ImportCandidate {
	info, err := os.Stat(codexMemoriesDir)
	if err != nil || !info.IsDir() {
		return []ImportCandidate{}
	}
	allowed := false
	if cfg != nil {
		if pol, ok := cfg.Boundaries["personal"]; ok && pol.AllowWrite {
			allowed = true
		}
	}

	cands := make([]ImportCandidate, 0)
	idx := 0
	for _, filename := range codexFiles {
		rawBytes, readErr := os.ReadFile(filepath.Join(codexMemoriesDir, filename))
		if readErr != nil {
			continue
		}
		for _, b := range extractMarkdownBullets(string(rawBytes)) {
			if isCodexNoiseBullet(b.heading, b.text) {
				continue
			}
			content := truncateImportContent(b.text, storemem.MaxContentChars)
			if content == "" {
				continue
			}
			bulletAllowed := allowed && !codexBulletCrossesBoundary(b.text, cfg)
			kind := inferCodexKind(b.heading)
			locator := filename + "#L" + strconv.Itoa(b.lineno)
			cand := ImportCandidate{
				Index:   idx,
				Source:  "codex_memory",
				Locator: locator,
				Kind:    kind,
				Content: content,
				Title:   b.heading,
			}
			if bulletAllowed {
				bnd := "personal"
				sc := "boundary:personal"
				cand.Boundary = &bnd
				cand.Scope = &sc
			} else {
				denied := "denied"
				cand.SkipReason = &denied
			}
			cands = append(cands, cand)
			idx++
		}
	}
	return cands
}

func dbHasImportDuplicate(ctx context.Context, db *sql.DB, boundary, contentSHA, source, locator string) bool {
	if db == nil {
		return false
	}
	var one int
	err := db.QueryRowContext(ctx, `
		SELECT 1 FROM memory_item
		WHERE boundary = ? AND content_sha = ?
		  AND status IN ('active', 'candidate')
		LIMIT 1
	`, boundary, contentSHA).Scan(&one)
	if err == nil {
		return true
	}
	if source != "" && locator != "" {
		err = db.QueryRowContext(ctx, `
			SELECT 1
			FROM memory_item m
			JOIN memory_origin o ON o.memory_id = m.id
			WHERE m.boundary = ?
			  AND m.content_sha = ?
			  AND m.status = 'superseded'
			  AND o.source = ?
			  AND o.locator = ?
			  AND EXISTS (
				  SELECT 1 FROM memory_item live
				  WHERE live.lineage_id = m.lineage_id
				    AND live.status IN ('active', 'candidate')
			  )
			LIMIT 1
		`, boundary, contentSHA, source, locator).Scan(&one)
		if err == nil {
			return true
		}
	}
	return false
}

// ImportCandidates previews (`dryRun=true`, zero DB writes) or applies (`dryRun=false`)
// scanned Claude/Codex candidates into candidate L1 memories.
func ImportCandidates(
	ctx context.Context,
	svc *Service,
	candidates []ImportCandidate,
	dryRun bool,
	selectedIndices map[int]struct{},
) (*ImportReport, error) {
	report := &ImportReport{
		DryRun:            dryRun,
		ToImport:          []ImportCandidate{},
		Imported:          []storemem.MemoryRecord{},
		SkippedDuplicate:  []ImportCandidate{},
		SkippedTombstoned: []ImportCandidate{},
		SkippedSensitive:  []ImportCandidate{},
		SkippedDenied:     []ImportCandidate{},
		SkippedUnselected: []ImportCandidate{},
	}
	cfg, err := svc.BoundariesConfig()
	if err != nil {
		return nil, err
	}
	scrubber := svc.Scrubber()

	var roStore *storemem.Store
	var roDB *sql.DB
	if st, openErr := storemem.OpenReadOnly(ctx, svc.DBPath()); openErr == nil {
		roStore = st
		roDB = st.DB()
		defer roStore.Close()
	}

	if dryRun {
		seenBatch := make(map[[2]string]struct{})
		for _, cand := range candidates {
			if selectedIndices != nil {
				if _, ok := selectedIndices[cand.Index]; !ok {
					report.SkippedUnselected = append(report.SkippedUnselected, cand)
					continue
				}
			}
			if (cand.SkipReason != nil && *cand.SkipReason == "denied") ||
				cand.Boundary == nil || *cand.Boundary == "" ||
				cand.Scope == nil || *cand.Scope == "" {
				report.SkippedDenied = append(report.SkippedDenied, cand)
				continue
			}
			pol, ok := cfg.Boundaries[*cand.Boundary]
			if !ok || !pol.AllowWrite {
				report.SkippedDenied = append(report.SkippedDenied, cand)
				continue
			}
			cleaned := strings.TrimSpace(cand.Content)
			if cleaned == "" || utf8.RuneCountInString(cleaned) > storemem.MaxContentChars {
				report.SkippedDenied = append(report.SkippedDenied, cand)
				continue
			}
			if len(core.CheckSensitiveContent(cleaned, scrubber)) > 0 {
				report.SkippedSensitive = append(report.SkippedSensitive, cand)
				continue
			}
			contentSHA := storemem.ComputeContentSHA(cleaned)
			origin := storemem.OriginRecord{Source: cand.Source, SessionID: "", Locator: cand.Locator, Role: "user"}
			if roDB != nil {
				_, _, embVec := svc.embedSingle(ctx, cleaned)
				if tomb, _, _ := findBlockingTombstoneQ(ctx, roDB, *cand.Boundary, contentSHA, cand.CanonicalKey, []storemem.OriginRecord{origin}, embVec); tomb != nil {
					report.SkippedTombstoned = append(report.SkippedTombstoned, cand)
					continue
				}
				if dbHasImportDuplicate(ctx, roDB, *cand.Boundary, contentSHA, cand.Source, cand.Locator) {
					report.SkippedDuplicate = append(report.SkippedDuplicate, cand)
					continue
				}
			}
			bk := [2]string{*cand.Boundary, contentSHA}
			if _, dup := seenBatch[bk]; dup {
				report.SkippedDuplicate = append(report.SkippedDuplicate, cand)
				continue
			}
			seenBatch[bk] = struct{}{}
			report.ToImport = append(report.ToImport, cand)
		}
		report.refreshCounts()
		return report, nil
	}

	for _, cand := range candidates {
		if selectedIndices != nil {
			if _, ok := selectedIndices[cand.Index]; !ok {
				report.SkippedUnselected = append(report.SkippedUnselected, cand)
				continue
			}
		}
		if (cand.SkipReason != nil && *cand.SkipReason == "denied") ||
			cand.Boundary == nil || *cand.Boundary == "" ||
			cand.Scope == nil || *cand.Scope == "" {
			report.SkippedDenied = append(report.SkippedDenied, cand)
			continue
		}
		cleaned := strings.TrimSpace(cand.Content)
		if roDB != nil && cleaned != "" && dbHasImportDuplicate(ctx, roDB, *cand.Boundary, storemem.ComputeContentSHA(cleaned), cand.Source, cand.Locator) {
			report.SkippedDuplicate = append(report.SkippedDuplicate, cand)
			continue
		}
		origin := storemem.OriginRecord{Source: cand.Source, SessionID: "", Locator: cand.Locator, Role: "user"}
		rec, created, addErr := svc.AddImported(ctx, cand.Content, ImportedOptions{
			Kind:         cand.Kind,
			Boundary:     *cand.Boundary,
			Scope:        *cand.Scope,
			CanonicalKey: cand.CanonicalKey,
			Origins:      []storemem.OriginRecord{origin},
			Actor:        "importer",
		})
		if addErr != nil {
			switch {
			case errors.Is(addErr, ErrTombstoneBlocked):
				report.SkippedTombstoned = append(report.SkippedTombstoned, cand)
			case errors.Is(addErr, ErrSensitiveContent):
				report.SkippedSensitive = append(report.SkippedSensitive, cand)
			case errors.Is(addErr, ErrBoundaryViolation):
				report.SkippedDenied = append(report.SkippedDenied, cand)
			default:
				report.SkippedDenied = append(report.SkippedDenied, cand)
			}
			continue
		}
		if created {
			report.ToImport = append(report.ToImport, cand)
			report.Imported = append(report.Imported, *rec)
		} else {
			report.SkippedDuplicate = append(report.SkippedDuplicate, cand)
		}
	}
	report.refreshCounts()
	return report, nil
}
