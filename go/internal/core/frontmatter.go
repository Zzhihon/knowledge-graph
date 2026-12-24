package core

import (
	"bytes"
	"fmt"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// TypeDirMap maps entry type keys to their canonical vault directories.
var TypeDirMap = map[string]string{
	"principle":    "01-Principles",
	"pattern":      "02-Patterns",
	"debug":        "03-Debug",
	"architecture": "04-Architecture",
	"research":     "05-Research",
	"team":         "06-Team",
	"project":      "07-Projects",
	"problem":      "08-Problems",
	"interview":    "09-Interview",
	"experience":   "10-Experience",
	"experiment":   "11-Experiments",
}

// VaultEntryDirs lists all vault entry directories in canonical display order.
var VaultEntryDirs = []string{
	"01-Principles",
	"02-Patterns",
	"03-Debug",
	"04-Architecture",
	"05-Research",
	"06-Team",
	"07-Projects",
	"08-Problems",
	"09-Interview",
	"10-Experience",
	"11-Experiments",
}

// EntrySource holds the structured or legacy scalar `source` frontmatter field.
type EntrySource struct {
	Type     string   `json:"type,omitempty"`
	Date     string   `json:"date,omitempty"`
	Context  string   `json:"context,omitempty"`
	Sessions []string `json:"sessions,omitempty"`
	Raw      any      `json:"raw,omitempty"`
}

// Frontmatter represents the canonical entry YAML frontmatter defined in
// docs/knowledge-schema.md. List fields tolerate legacy scalar values.
type Frontmatter struct {
	ID         string         `json:"id"`
	Title      string         `json:"title"`
	Type       string         `json:"type"`
	Domain     []string       `json:"domain"`
	Tags       []string       `json:"tags"`
	Status     string         `json:"status"`
	Scope      string         `json:"scope"`
	Confidence *float64       `json:"confidence,omitempty"`
	Supersedes string         `json:"supersedes,omitempty"`
	Related    []string       `json:"related,omitempty"`
	Source     EntrySource    `json:"source,omitempty"`
	Created    string         `json:"created,omitempty"`
	Updated    string         `json:"updated,omitempty"`
	Repo       string         `json:"repo,omitempty"`
	Aliases    []string       `json:"aliases,omitempty"`
	Hypothesis string         `json:"hypothesis,omitempty"`
	NextStep   string         `json:"next_step,omitempty"`
	Result     string         `json:"result,omitempty"`
	Links      []string       `json:"links,omitempty"`
	Raw        map[string]any `json:"raw,omitempty"`
}

// EntryLinkSpec describes an outgoing edge extracted from a markdown entry.
type EntryLinkSpec struct {
	Dst  string
	Kind string // "wikilink" or "related"
}

// Document is a parsed vault markdown file with frontmatter, body, and wikilinks.
type Document struct {
	Meta           Frontmatter
	Body           string
	HasFrontmatter bool
	Wikilinks      []string
}

var wikilinkRE = regexp.MustCompile(`\[\[([^\[\]\r\n]+)\]\]`)

// ParseFile reads and parses a markdown file from disk.
func ParseFile(path string) (Document, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Document{}, err
	}
	return ParseDocument(raw)
}

// ParseDocument splits YAML frontmatter from Markdown body, parses canonical
// fields matching docs/knowledge-schema.md, and extracts Obsidian [[wikilinks]].
func ParseDocument(raw []byte) (Document, error) {
	// Strip UTF-8 BOM if present.
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")

	fmYAML, body, hasFM := splitFrontmatter(text)
	doc := Document{
		Body:           body,
		HasFrontmatter: hasFM,
		Meta: Frontmatter{
			Scope: "personal",
		},
	}

	if hasFM && strings.TrimSpace(fmYAML) != "" {
		rawMap := make(map[string]any)
		if err := yaml.Unmarshal([]byte(fmYAML), &rawMap); err != nil {
			return Document{}, fmt.Errorf("parse frontmatter yaml: %w", err)
		}
		doc.Meta = decodeFrontmatter(rawMap)
	}

	doc.Wikilinks = ExtractWikilinks(doc.Body)
	return doc, nil
}

// splitFrontmatter extracts the YAML block bounded by leading `---` lines.
func splitFrontmatter(text string) (fmYAML string, body string, ok bool) {
	if !strings.HasPrefix(text, "---") {
		return "", text, false
	}
	firstNL := strings.IndexByte(text, '\n')
	if firstNL < 0 {
		return "", text, false
	}
	if strings.TrimSpace(text[:firstNL]) != "---" {
		return "", text, false
	}

	rest := text[firstNL+1:]
	lines := strings.Split(rest, "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "---" || trimmed == "..." {
			fmYAML = strings.Join(lines[:i], "\n")
			body = strings.Join(lines[i+1:], "\n")
			body = strings.TrimPrefix(body, "\n")
			return fmYAML, body, true
		}
	}
	return "", text, false
}

func decodeFrontmatter(raw map[string]any) Frontmatter {
	fm := Frontmatter{
		ID:         asString(raw["id"]),
		Title:      asString(raw["title"]),
		Type:       strings.ToLower(strings.TrimSpace(asString(raw["type"]))),
		Domain:     asStringList(raw["domain"]),
		Tags:       asStringList(raw["tags"]),
		Status:     parseStatus(raw["status"]),
		Scope:      parseScope(raw["scope"]),
		Confidence: parseConfidence(raw["confidence"]),
		Supersedes: strings.TrimSpace(asString(raw["supersedes"])),
		Related:    asStringList(raw["related"]),
		Source:     parseEntrySource(raw["source"]),
		Created:    asDateString(raw["created"]),
		Updated:    asDateString(raw["updated"]),
		Repo:       strings.TrimSpace(asString(raw["repo"])),
		Aliases:    asStringList(raw["aliases"]),
		Hypothesis: strings.TrimSpace(asString(raw["hypothesis"])),
		NextStep:   strings.TrimSpace(asString(raw["next_step"])),
		Result:     strings.TrimSpace(asString(raw["result"])),
		Links:      asStringList(raw["links"]),
		Raw:        normalizeYAMLValue(raw).(map[string]any),
	}
	return fm
}

func asString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case time.Time:
		if x.Hour() == 0 && x.Minute() == 0 && x.Second() == 0 {
			return x.Format("2006-01-02")
		}
		return x.Format(time.RFC3339)
	default:
		return fmt.Sprint(x)
	}
}

func asDateString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(x)
	case time.Time:
		if x.Hour() == 0 && x.Minute() == 0 && x.Second() == 0 {
			return x.Format("2006-01-02")
		}
		return x.Format(time.RFC3339)
	default:
		return strings.TrimSpace(fmt.Sprint(x))
	}
}

func asStringList(v any) []string {
	switch x := v.(type) {
	case nil:
		return nil
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return nil
		}
		return []string{s}
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			if item == nil {
				continue
			}
			s := strings.TrimSpace(asString(item))
			if s != "" {
				out = append(out, s)
			}
		}
		return out
	case []string:
		out := make([]string, 0, len(x))
		for _, item := range x {
			s := strings.TrimSpace(item)
			if s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		s := strings.TrimSpace(fmt.Sprint(x))
		if s == "" {
			return nil
		}
		return []string{s}
	}
}

func parseStatus(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return strings.ToLower(strings.TrimSpace(s))
	}
	return "invalid"
}

func parseScope(v any) string {
	if s, ok := v.(string); ok {
		cleaned := strings.ToLower(strings.TrimSpace(s))
		if cleaned != "" {
			return cleaned
		}
	}
	return "personal"
}

func parseConfidence(v any) *float64 {
	var val float64
	switch x := v.(type) {
	case nil, bool:
		return nil
	case int:
		val = float64(x)
	case int64:
		val = float64(x)
	case uint64:
		val = float64(x)
	case float64:
		val = x
	case float32:
		val = float64(x)
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return nil
		}
		parsed, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return nil
		}
		val = parsed
	default:
		return nil
	}
	if math.IsNaN(val) || math.IsInf(val, 0) || val < 0 || val > 1 {
		return nil
	}
	return &val
}

func parseEntrySource(v any) EntrySource {
	if v == nil {
		return EntrySource{}
	}
	switch x := v.(type) {
	case string:
		return EntrySource{Type: strings.TrimSpace(x), Raw: x}
	case map[string]any:
		return EntrySource{
			Type:     strings.TrimSpace(asString(x["type"])),
			Date:     asDateString(x["date"]),
			Context:  strings.TrimSpace(asString(x["context"])),
			Sessions: asStringList(x["sessions"]),
			Raw:      normalizeYAMLValue(x),
		}
	default:
		return EntrySource{Raw: normalizeYAMLValue(v)}
	}
}

func normalizeYAMLValue(v any) any {
	switch x := v.(type) {
	case time.Time:
		if x.Hour() == 0 && x.Minute() == 0 && x.Second() == 0 {
			return x.Format("2006-01-02")
		}
		return x.Format(time.RFC3339)
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = normalizeYAMLValue(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = normalizeYAMLValue(val)
		}
		return out
	default:
		return v
	}
}

// CleanWikilinkTarget normalizes an Obsidian wikilink inner string (or full
// `[[...]]` wrapper) into its target entry id / path stem.
// Examples:
//   - "[[ke-20260917-foo|显示名]]" -> "ke-20260917-foo"
//   - "ke-20260917-foo#Section"    -> "ke-20260917-foo"
//   - "03-Debug/ke-20260917-foo.md" -> "ke-20260917-foo"
func CleanWikilinkTarget(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "[[")
	s = strings.TrimSuffix(s, "]]")
	s = strings.TrimSpace(s)
	if idx := strings.IndexByte(s, '|'); idx >= 0 {
		s = s[:idx]
	}
	if idx := strings.IndexByte(s, '#'); idx >= 0 {
		s = s[:idx]
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	s = strings.TrimSuffix(s, ".md")
	if slash := strings.LastIndexByte(s, '/'); slash >= 0 {
		s = s[slash+1:]
	}
	return strings.TrimSpace(s)
}

// ExtractWikilinks extracts deduplicated Obsidian [[wikilink]] targets from
// Markdown text while ignoring fenced code blocks and inline code spans.
func ExtractWikilinks(markdown string) []string {
	stripped := stripCodeForLinks(markdown)
	matches := wikilinkRE.FindAllStringSubmatch(stripped, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(matches))
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		target := CleanWikilinkTarget(m[1])
		if target == "" {
			continue
		}
		if _, ok := seen[target]; ok {
			continue
		}
		seen[target] = struct{}{}
		out = append(out, target)
	}
	return out
}

// ExtractEntryLinks returns deduplicated (dst, kind) link specs from both
// frontmatter `related` ("related") and body `[[wikilinks]]` ("wikilink").
func ExtractEntryLinks(doc Document) []EntryLinkSpec {
	type key struct {
		dst  string
		kind string
	}
	seen := make(map[key]struct{})
	var out []EntryLinkSpec

	add := func(dst, kind string) {
		if dst == "" || dst == doc.Meta.ID {
			return
		}
		k := key{dst: dst, kind: kind}
		if _, ok := seen[k]; ok {
			return
		}
		seen[k] = struct{}{}
		out = append(out, EntryLinkSpec{Dst: dst, Kind: kind})
	}

	for _, rel := range doc.Meta.Related {
		if links := ExtractWikilinks(rel); len(links) > 0 {
			for _, t := range links {
				add(t, "related")
			}
		} else {
			add(CleanWikilinkTarget(rel), "related")
		}
	}
	for _, wl := range doc.Wikilinks {
		add(wl, "wikilink")
	}
	return out
}

// stripCodeForLinks blanks fenced code blocks (``` / ~~~) and inline backtick
// spans so code examples containing `[[...]]` do not emit spurious wikilinks.
func stripCodeForLinks(md string) string {
	lines := strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n")
	var b strings.Builder
	b.Grow(len(md))

	inFence := false
	fenceChar := byte(0)
	fenceLen := 0

	for _, line := range lines {
		trimmed := strings.TrimLeft(line, " \t")
		if !inFence {
			if ch, n := leadingFence(trimmed); n >= 3 {
				inFence = true
				fenceChar = ch
				fenceLen = n
				continue
			}
			b.WriteString(stripInlineCode(line))
			b.WriteByte('\n')
		} else {
			if ch, n := leadingFence(trimmed); ch == fenceChar && n >= fenceLen && strings.TrimSpace(trimmed[n:]) == "" {
				inFence = false
			}
		}
	}
	return b.String()
}

func leadingFence(trimmed string) (byte, int) {
	if trimmed == "" || (trimmed[0] != '`' && trimmed[0] != '~') {
		return 0, 0
	}
	ch := trimmed[0]
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	return ch, n
}

func stripInlineCode(line string) string {
	var b strings.Builder
	b.Grow(len(line))
	for i := 0; i < len(line); {
		if line[i] != '`' {
			b.WriteByte(line[i])
			i++
			continue
		}
		ticks := 0
		for i+ticks < len(line) && line[i+ticks] == '`' {
			ticks++
		}
		delim := line[i : i+ticks]
		end := strings.Index(line[i+ticks:], delim)
		if end < 0 {
			b.WriteString(delim)
			i += ticks
			continue
		}
		i = i + ticks + end + ticks
	}
	return b.String()
}
