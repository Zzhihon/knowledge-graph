package retrieval

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	"github.com/Zzhihon/knowledge-graph/go/internal/store/vault"
)

const (
	// Chunking constants matching kg/retrieval/corpus.py.
	MinSectionRunes = 200
	MaxSectionRunes = 1500
	EntryBodyRunes  = 6000
	PieceRunes      = 1500
	MaxArtifactPcs  = 40
)

var (
	headingRE   = regexp.MustCompile(`^(#{1,4})\s+(.+?)\s*#*\s*$`)
	fenceRE     = regexp.MustCompile(`^\s*(?:` + "```" + `|~~~)`)
	paraSplitRE = regexp.MustCompile(`\n\s*\n`)
	prefixIDRE  = regexp.MustCompile(`^[a-z]+-\d{8}-[a-z]+-\d+`)
)

// FileStamp holds file mtime (ns) and byte size for cheap change detection.
type FileStamp struct {
	MtimeNS int64 `json:"mtime_ns"`
	Size    int64 `json:"size"`
}

// Entry is a parsed markdown entry ready for chunking and link extraction.
type Entry struct {
	EntryID    string
	Path       string // vault-relative slash path
	Title      string
	Type       string
	Domain     []string
	Tags       []string
	Body       string
	SHA        string
	Status     string
	Confidence *float64
	Scope      string
	Supersedes string
	SourceDate string
	BoardDir   string
	Meta       core.Frontmatter
	Links      []vault.EntryLink
}

// ChunkSpec is a chunk produced from an Entry before vectorization.
type ChunkSpec struct {
	ChunkID    string
	EntryID    string
	Path       string
	Title      string
	Heading    string
	Type       string
	Domain     []string
	Status     string
	Confidence float64
	Scope      string
	Supersedes string
	SourceDate string
	BoardDir   string
	Body       string
	Text       string
}

// ScanVault recursively scans `01-Principles`..`11-Experiments` for markdown files,
// keyed by vault-relative POSIX paths.
func ScanVault(vaultRoot string) (map[string]FileStamp, error) {
	found := make(map[string]FileStamp)
	for _, dirName := range core.VaultEntryDirs {
		folder := filepath.Join(vaultRoot, dirName)
		info, err := os.Stat(folder)
		if err != nil || !info.IsDir() {
			continue
		}
		err = filepath.WalkDir(folder, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			if d.IsDir() {
				return nil
			}
			if !strings.HasSuffix(strings.ToLower(d.Name()), ".md") {
				return nil
			}
			fi, statErr := d.Info()
			if statErr != nil {
				return nil
			}
			rel, relErr := filepath.Rel(vaultRoot, path)
			if relErr != nil {
				return nil
			}
			found[filepath.ToSlash(rel)] = FileStamp{
				MtimeNS: fi.ModTime().UnixNano(),
				Size:    fi.Size(),
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return found, nil
}

// LoadEntry reads and parses one vault entry file; returns (nil, nil) if it has no `id`.
func LoadEntry(vaultRoot, relPath string) (*Entry, error) {
	fullPath := filepath.Join(vaultRoot, filepath.FromSlash(relPath))
	raw, err := os.ReadFile(fullPath)
	if err != nil {
		return nil, err
	}
	doc, err := core.ParseDocument(raw)
	if err != nil {
		// Malformed frontmatter is treated as skippable like Python corpus.load.
		return nil, nil
	}
	entryID := strings.TrimSpace(doc.Meta.ID)
	if entryID == "" {
		return nil, nil
	}
	title := strings.TrimSpace(doc.Meta.Title)
	if title == "" {
		title = entryID
	}
	sum := sha256.Sum256(raw)
	boardDir, _, _ := strings.Cut(relPath, "/")

	sourceDate := parseSourceDate(doc.Meta)
	links := extractEntryLinks(entryID, doc)

	return &Entry{
		EntryID:    entryID,
		Path:       relPath,
		Title:      title,
		Type:       doc.Meta.Type,
		Domain:     doc.Meta.Domain,
		Tags:       doc.Meta.Tags,
		Body:       doc.Body,
		SHA:        hex.EncodeToString(sum[:]),
		Status:     doc.Meta.Status,
		Confidence: doc.Meta.Confidence,
		Scope:      doc.Meta.Scope,
		Supersedes: parseSupersedes(doc.Meta),
		SourceDate: sourceDate,
		BoardDir:   boardDir,
		Meta:       doc.Meta,
		Links:      links,
	}, nil
}

func parseSourceDate(fm core.Frontmatter) string {
	for _, cand := range []string{fm.Source.Date, fm.Updated, fm.Created} {
		s := strings.TrimSpace(cand)
		if len(s) >= 10 {
			return s[:10]
		}
		if s != "" {
			return s
		}
	}
	return ""
}

func parseSupersedes(fm core.Frontmatter) string {
	if fm.Supersedes != "" {
		return fm.Supersedes
	}
	if raw, ok := fm.Raw["supersedes"]; ok {
		if list, ok := raw.([]any); ok {
			parts := make([]string, 0, len(list))
			for _, item := range list {
				if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
					parts = append(parts, strings.TrimSpace(s))
				}
			}
			return strings.Join(parts, ",")
		}
	}
	return ""
}

// extractEntryLinks mirrors kg/vault/store.py::extract_entry_links:
// related, supersedes, prerequisite, and wikilink.
func extractEntryLinks(entryID string, doc core.Document) []vault.EntryLink {
	type linkKey struct {
		dst  string
		kind string
	}
	seen := make(map[linkKey]struct{})
	var out []vault.EntryLink

	add := func(rawDst, kind string) {
		dst := core.CleanWikilinkTarget(rawDst)
		if dst == "" || dst == entryID {
			return
		}
		k := linkKey{dst: dst, kind: kind}
		if _, ok := seen[k]; ok {
			return
		}
		seen[k] = struct{}{}
		out = append(out, vault.EntryLink{Src: entryID, Dst: dst, Kind: kind})
	}

	for _, rel := range doc.Meta.Related {
		if wls := core.ExtractWikilinks(rel); len(wls) > 0 {
			for _, t := range wls {
				add(t, "related")
			}
		} else {
			add(rel, "related")
		}
	}
	for _, sup := range extractStringValues(doc.Meta.Raw["supersedes"]) {
		add(sup, "supersedes")
	}
	for _, pre := range extractStringValues(doc.Meta.Raw["prerequisites"]) {
		add(pre, "prerequisite")
	}
	for _, wl := range doc.Wikilinks {
		add(wl, "wikilink")
	}
	return out
}

func extractStringValues(raw any) []string {
	switch x := raw.(type) {
	case string:
		if s := strings.TrimSpace(x); s != "" {
			return []string{s}
		}
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	case []string:
		out := make([]string, 0, len(x))
		for _, s := range x {
			if t := strings.TrimSpace(s); t != "" {
				out = append(out, t)
			}
		}
		return out
	}
	return nil
}

type sectionBlock struct {
	heading string
	text    string
}

func splitSections(body string) []sectionBlock {
	type levelHeading struct {
		level int
		text  string
	}
	type acc struct {
		path  []string
		lines []string
	}
	out := []acc{{}}
	var stack []levelHeading
	inFence := false

	for _, line := range strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n") {
		if fenceRE.MatchString(line) {
			inFence = !inFence
		}
		var m []string
		if !inFence {
			m = headingRE.FindStringSubmatch(line)
		}
		if len(m) == 3 {
			level := len(m[1])
			for len(stack) > 0 && stack[len(stack)-1].level >= level {
				stack = stack[:len(stack)-1]
			}
			stack = append(stack, levelHeading{level: level, text: strings.TrimSpace(m[2])})
			path := make([]string, len(stack))
			for i, h := range stack {
				path[i] = h.text
			}
			out = append(out, acc{path: path})
		} else {
			out[len(out)-1].lines = append(out[len(out)-1].lines, line)
		}
	}

	res := make([]sectionBlock, 0, len(out))
	for _, a := range out {
		res = append(res, sectionBlock{
			heading: strings.Join(a.path, " / "),
			text:    strings.TrimSpace(strings.Join(a.lines, "\n")),
		})
	}
	return res
}

func splitLongText(text string, maxRunes int) []string {
	if utf8.RuneCountInString(text) <= maxRunes {
		return []string{text}
	}
	var parts []string
	buf := ""
	for _, para := range paraSplitRE.Split(text, -1) {
		if buf != "" && utf8.RuneCountInString(buf)+utf8.RuneCountInString(para) > maxRunes {
			parts = append(parts, buf)
			buf = ""
		}
		if buf != "" {
			buf += "\n\n" + para
		} else {
			buf = para
		}
		for utf8.RuneCountInString(buf) > maxRunes*2 {
			runes := []rune(buf)
			parts = append(parts, string(runes[:maxRunes]))
			buf = string(runes[maxRunes:])
		}
	}
	if buf != "" {
		parts = append(parts, buf)
	}
	return parts
}

func entryPrefix(entry *Entry, heading string) string {
	head := entry.Title
	if len(entry.Tags) > 0 {
		head += "\n标签：" + strings.Join(entry.Tags, "，")
	}
	if heading != "" {
		head += "\n小节：" + heading
	}
	return head
}

func truncateRunes(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max])
}

// ChunkEntry turns one parsed Entry into one or more ChunkSpecs using
// granularity `"entry"` or `"section"`, matching kg/retrieval/corpus.py::chunks.
func ChunkEntry(entry *Entry, granularity string) []ChunkSpec {
	conf := -1.0
	if entry.Confidence != nil {
		conf = *entry.Confidence
	}
	scope := entry.Scope
	if scope == "" {
		scope = "personal"
	}
	boardDir := entry.BoardDir
	if boardDir == "" {
		boardDir, _, _ = strings.Cut(entry.Path, "/")
	}

	makeChunk := func(idx int, heading, body string) ChunkSpec {
		text := strings.TrimSpace(entryPrefix(entry, heading) + "\n\n" + body)
		return ChunkSpec{
			ChunkID:    entry.EntryID + "#" + itoa(idx),
			EntryID:    entry.EntryID,
			Path:       entry.Path,
			Title:      entry.Title,
			Heading:    heading,
			Type:       entry.Type,
			Domain:     append([]string{}, entry.Domain...),
			Status:     entry.Status,
			Confidence: conf,
			Scope:      scope,
			Supersedes: entry.Supersedes,
			SourceDate: entry.SourceDate,
			BoardDir:   boardDir,
			Body:       body,
			Text:       text,
		}
	}

	if granularity == "entry" || granularity == "" {
		return []ChunkSpec{makeChunk(0, "", truncateRunes(strings.TrimSpace(entry.Body), EntryBodyRunes))}
	}

	var merged []sectionBlock
	for _, sec := range splitSections(entry.Body) {
		if sec.text == "" && len(merged) > 0 {
			continue
		}
		if len(merged) > 0 && utf8.RuneCountInString(merged[len(merged)-1].text) < MinSectionRunes {
			prev := &merged[len(merged)-1]
			if prev.heading == "" {
				prev.heading = sec.heading
			}
			prev.text = strings.TrimSpace(prev.text + "\n\n" + sec.text)
		} else {
			merged = append(merged, sec)
		}
	}
	if len(merged) > 1 && utf8.RuneCountInString(merged[len(merged)-1].text) < MinSectionRunes {
		last := merged[len(merged)-1]
		merged = merged[:len(merged)-1]
		merged[len(merged)-1].text = strings.TrimSpace(merged[len(merged)-1].text + "\n\n" + last.text)
	}
	if len(merged) == 0 {
		merged = []sectionBlock{{}}
	}

	var out []ChunkSpec
	for _, sec := range merged {
		for _, part := range splitLongText(sec.text, MaxSectionRunes) {
			out = append(out, makeChunk(len(out), sec.heading, part))
		}
	}
	return out
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits [20]byte
	i := len(digits)
	for n > 0 {
		i--
		digits[i] = byte('0' + n%10)
		n /= 10
	}
	return string(digits[i:])
}

// ── Entry Lookup & Git History (parity with kg/vault/store.py) ────────────────

var entryDirSet = func() map[string]struct{} {
	m := make(map[string]struct{}, len(core.VaultEntryDirs))
	for _, d := range core.VaultEntryDirs {
		m[d] = struct{}{}
	}
	return m
}()

// IterEntryFiles returns sorted absolute paths to all markdown files under VaultEntryDirs.
func IterEntryFiles(vaultRoot string) []string {
	var out []string
	for _, dirName := range core.VaultEntryDirs {
		folder := filepath.Join(vaultRoot, dirName)
		info, err := os.Stat(folder)
		if err != nil || !info.IsDir() {
			continue
		}
		var dirFiles []string
		_ = filepath.WalkDir(folder, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil || d.IsDir() {
				return nil
			}
			if strings.HasSuffix(strings.ToLower(d.Name()), ".md") {
				dirFiles = append(dirFiles, path)
			}
			return nil
		})
		sort.Strings(dirFiles)
		out = append(out, dirFiles...)
	}
	return out
}

// FindEntryFile locates a markdown entry file by vault-relative `.md` path or frontmatter `id`.
func FindEntryFile(vaultRoot, ref string) string {
	ref = strings.TrimSpace(ref)
	if ref == "" || strings.HasPrefix(ref, ".") {
		return ""
	}
	rootAbs, err := filepath.Abs(vaultRoot)
	if err != nil {
		return ""
	}
	if realRoot, err := filepath.EvalSymlinks(rootAbs); err == nil {
		rootAbs = realRoot
	}

	if strings.HasSuffix(ref, ".md") && strings.Contains(ref, "/") {
		cand := filepath.Join(rootAbs, filepath.FromSlash(ref))
		realCand, err := filepath.EvalSymlinks(cand)
		if err != nil {
			return ""
		}
		rel, err := filepath.Rel(rootAbs, realCand)
		if err != nil || strings.HasPrefix(rel, "..") {
			return ""
		}
		top, _, _ := strings.Cut(filepath.ToSlash(rel), "/")
		if _, ok := entryDirSet[top]; ok {
			if info, err := os.Stat(realCand); err == nil && !info.IsDir() {
				return realCand
			}
		}
		return ""
	}
	if strings.Contains(ref, "/") {
		return ""
	}

	for _, dirName := range core.VaultEntryDirs {
		direct := filepath.Join(rootAbs, dirName, ref+".md")
		if info, err := os.Stat(direct); err == nil && !info.IsDir() {
			return direct
		}
	}

	allFiles := IterEntryFiles(rootAbs)
	readID := func(path string) (string, bool) {
		doc, err := core.ParseFile(path)
		if err != nil {
			return "", false
		}
		return strings.TrimSpace(doc.Meta.ID), true
	}

	// Pass 1: exact or substring stem match.
	for _, md := range allFiles {
		stem := strings.TrimSuffix(filepath.Base(md), filepath.Ext(md))
		if stem == ref || strings.Contains(stem, ref) {
			if id, ok := readID(md); ok && (id == ref || (id == "" && stem == ref)) {
				return md
			}
		}
	}
	// Pass 2: structured prefix match.
	if prefix := prefixIDRE.FindString(ref); prefix != "" {
		for _, md := range allFiles {
			stem := strings.TrimSuffix(filepath.Base(md), filepath.Ext(md))
			if strings.HasPrefix(stem, prefix) {
				if id, ok := readID(md); ok && id == ref {
					return md
				}
			}
		}
	}
	// Pass 3: full recursive frontmatter scan.
	for _, md := range allFiles {
		if id, ok := readID(md); ok && id == ref {
			return md
		}
	}
	return ""
}

// GitDiffStats holds additions/deletions counts for one commit diff.
type GitDiffStats struct {
	Additions int `json:"additions"`
	Deletions int `json:"deletions"`
}

// GitHistoryRecord mirrors kg/vault/store.py::git_entry_history records.
type GitHistoryRecord struct {
	EntryID    string       `json:"entry_id"`
	ChangeType string       `json:"change_type"`
	Timestamp  string       `json:"timestamp"`
	Commit     string       `json:"commit"`
	Message    string       `json:"message"`
	DiffText   string       `json:"diff_text"`
	Stats      GitDiffStats `json:"stats"`
}

const gitCommitMarker = "---KG-GIT-COMMIT---"

// GitEntryHistory returns content evolution diff records for `entryID` via `git log -p --follow`.
func GitEntryHistory(ctx context.Context, vaultRoot, entryID string, limit int) []GitHistoryRecord {
	md := FindEntryFile(vaultRoot, entryID)
	if md == "" {
		return []GitHistoryRecord{}
	}
	rootAbs, err := filepath.Abs(vaultRoot)
	if err != nil {
		return []GitHistoryRecord{}
	}
	if realRoot, err := filepath.EvalSymlinks(rootAbs); err == nil {
		rootAbs = realRoot
	}
	realMD := md
	if r, err := filepath.EvalSymlinks(md); err == nil {
		realMD = r
	}
	rel, err := filepath.Rel(rootAbs, realMD)
	if err != nil || strings.HasPrefix(rel, "..") {
		return []GitHistoryRecord{}
	}
	relPosix := filepath.ToSlash(rel)
	if limit <= 0 {
		limit = 10
	}

	gCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	cmd := exec.CommandContext(
		gCtx,
		"git", "-C", rootAbs, "log",
		"-n"+itoa(limit),
		"--follow", "-p",
		"--format="+gitCommitMarker+"%H%x1f%aI%x1f%s",
		"--", relPosix,
	)
	out, err := cmd.Output()
	if err != nil || len(strings.TrimSpace(string(out))) == 0 {
		return []GitHistoryRecord{}
	}

	chunks := strings.Split(string(out), gitCommitMarker)
	records := make([]GitHistoryRecord, 0, len(chunks))
	for _, ch := range chunks {
		if strings.TrimSpace(ch) == "" {
			continue
		}
		lines := strings.Split(strings.ReplaceAll(ch, "\r\n", "\n"), "\n")
		header := strings.SplitN(lines[0], "\x1f", 3)
		if len(header) < 3 {
			continue
		}
		sha, ts, subject := header[0], header[1], header[2]
		if len(sha) > 12 {
			sha = sha[:12]
		}
		rest := lines[1:]
		diffStart := len(rest)
		for i, ln := range rest {
			if strings.HasPrefix(ln, "diff --git ") {
				diffStart = i
				break
			}
		}
		diffText := strings.TrimSpace(strings.Join(rest[diffStart:], "\n"))
		changeType := "modified"
		if strings.Contains("\n"+diffText, "\nnew file mode ") {
			changeType = "created"
		} else if strings.Contains("\n"+diffText, "\ndeleted file mode ") {
			changeType = "deleted"
		}
		records = append(records, GitHistoryRecord{
			EntryID:    entryID,
			ChangeType: changeType,
			Timestamp:  ts,
			Commit:     sha,
			Message:    subject,
			DiffText:   diffText,
			Stats:      diffStats(diffText),
		})
	}
	return records
}

func diffStats(diffText string) GitDiffStats {
	var st GitDiffStats
	for _, line := range strings.Split(diffText, "\n") {
		if strings.HasPrefix(line, "+++") || strings.HasPrefix(line, "---") {
			continue
		}
		if strings.HasPrefix(line, "+") {
			st.Additions++
		} else if strings.HasPrefix(line, "-") {
			st.Deletions++
		}
	}
	return st
}
