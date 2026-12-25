package lint

import (
	"bytes"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
)

// Severity identifies whether a lint finding fails validation.
type Severity string

const (
	SeverityError   Severity = "error"
	SeverityWarning Severity = "warning"
)

// Issue describes a single schema or hygiene violation in a vault markdown file.
type Issue struct {
	Path     string   `json:"path"`
	Code     string   `json:"code"`
	Severity Severity `json:"severity"`
	Message  string   `json:"message"`
}

// Options configures LintVault behavior.
type Options struct {
	// InternalDomains overrides `.kg/plane/artifacts.yaml` sensitive.internal_domains when non-nil.
	InternalDomains []string
	// CheckSecrets toggles core.Scrubber secret/company-domain scanning (default true).
	CheckSecrets *bool
}

// Report summarizes all vault files scanned and issues discovered.
type Report struct {
	Checked  int     `json:"checked"`
	Errors   int     `json:"errors"`
	Warnings int     `json:"warnings"`
	Issues   []Issue `json:"issues"`
}

var defaultStatuses = map[string]struct{}{
	"draft": {}, "review": {}, "validated": {}, "outdated": {},
	"superseded": {}, "published": {}, "active": {}, "archived": {},
}

var typeStatuses = map[string]map[string]struct{}{
	"project":    {"active": {}, "paused": {}, "completed": {}, "archived": {}},
	"experiment": {"idea": {}, "planned": {}, "trying": {}, "concluded": {}, "dropped": {}},
	"experience": {"draft": {}, "review": {}, "validated": {}, "published": {}, "outdated": {}, "superseded": {}},
}

type refCheck struct {
	path   string
	target string
	code   string
	field  string
}

// LintVault performs a read-only schema and hygiene scan across `01-Principles`..`11-Experiments`.
func LintVault(vaultRoot string, opts Options) (*Report, error) {
	checkSecrets := true
	if opts.CheckSecrets != nil {
		checkSecrets = *opts.CheckSecrets
	}

	var scrubber *core.Scrubber
	if checkSecrets {
		if opts.InternalDomains != nil {
			scrubber = core.NewScrubber(opts.InternalDomains...)
		} else {
			scrubber = core.ScrubberFor(vaultRoot)
		}
	}

	issues := make([]Issue, 0)
	add := func(relPath, code string, sev Severity, msg string) {
		issues = append(issues, Issue{
			Path:     relPath,
			Code:     code,
			Severity: sev,
			Message:  msg,
		})
	}

	ids := make(map[string][]string)
	stems := make(map[string]struct{})
	var refs []refCheck
	checked := 0

	for _, dirName := range core.VaultEntryDirs {
		dirPath := filepath.Join(vaultRoot, dirName)
		info, err := os.Stat(dirPath)
		if err != nil || !info.IsDir() {
			continue
		}

		var mdFiles []string
		err = filepath.WalkDir(dirPath, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			if d.IsDir() {
				return nil
			}
			if strings.HasSuffix(strings.ToLower(d.Name()), ".md") {
				mdFiles = append(mdFiles, p)
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("walk %s: %w", dirName, err)
		}
		sort.Strings(mdFiles)

		for _, fullPath := range mdFiles {
			checked++
			rel, err := filepath.Rel(vaultRoot, fullPath)
			if err != nil {
				rel = fullPath
			}
			relPosix := filepath.ToSlash(rel)
			stem := strings.TrimSuffix(filepath.Base(fullPath), filepath.Ext(fullPath))
			stems[stem] = struct{}{}

			raw, err := os.ReadFile(fullPath)
			if err != nil {
				add(relPosix, "read_error", SeverityError, fmt.Sprintf("无法读取文件: %v", err))
				continue
			}
			if !utf8.Valid(raw) {
				add(relPosix, "yaml_parse_error", SeverityError, "无法解析 UTF-8 编码")
				continue
			}

			text := strings.ReplaceAll(string(bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})), "\r\n", "\n")

			// Secret and company-domain checks via core.Scrubber.
			if scrubber != nil {
				checkSensitive(relPosix, text, scrubber, add)
			}

			meta, hasFM, fmErr := parseRawFrontmatter(text)
			if fmErr != nil {
				add(relPosix, "yaml_parse_error", SeverityError, fmt.Sprintf("无法解析 YAML frontmatter: %v", fmErr))
				continue
			}
			if !hasFM {
				add(relPosix, "missing_frontmatter", SeverityError, "缺少 YAML frontmatter")
				continue
			}

			// Required fields: id, title, type.
			entryID := validateRequiredString(relPosix, meta, "id", add)
			validateRequiredString(relPosix, meta, "title", add)
			entryType := validateRequiredString(relPosix, meta, "type", add)

			if entryID != "" {
				ids[entryID] = append(ids[entryID], relPosix)
				if entryID != stem {
					add(relPosix, "id_filename_mismatch", SeverityError,
						fmt.Sprintf("frontmatter id (%s) 与文件名 (%s) 不一致", entryID, stem))
				}
			}

			// Domain must be a YAML list when present (never a scalar string).
			if rawDom, exists := meta["domain"]; exists && rawDom != nil {
				switch v := rawDom.(type) {
				case []any:
					for _, item := range v {
						if s, ok := item.(string); !ok || strings.TrimSpace(s) == "" {
							add(relPosix, "invalid_domain", SeverityError, "domain 列表元素必须是非空字符串")
							break
						}
					}
				case string:
					add(relPosix, "scalar_domain", SeverityError,
						fmt.Sprintf("domain 必须是 YAML 列表，不能写成标量字符串 (%q)", v))
				default:
					add(relPosix, "scalar_domain", SeverityError, "domain 必须是 YAML 字符串列表")
				}
			}

			// Deprecated related_topics field forbidden (use related instead).
			if _, hasDeprecated := meta["related_topics"]; hasDeprecated {
				add(relPosix, "deprecated_related_topics", SeverityError,
					"禁止使用已废弃字段 related_topics，请改用 related")
			}

			// Status validation.
			if rawStatus, exists := meta["status"]; exists {
				allowed := defaultStatuses
				if entryType != "" {
					if specific, ok := typeStatuses[strings.ToLower(entryType)]; ok {
						allowed = specific
					}
				}
				statusStr, ok := rawStatus.(string)
				if !ok {
					add(relPosix, "invalid_status", SeverityError,
						fmt.Sprintf("status 必须是: %s", joinSortedSet(allowed)))
				} else if _, valid := allowed[strings.TrimSpace(statusStr)]; !valid {
					add(relPosix, "invalid_status", SeverityError,
						fmt.Sprintf("status %q 非法，必须是: %s", statusStr, joinSortedSet(allowed)))
				}
			}

			// Confidence validation.
			if rawConf, exists := meta["confidence"]; exists {
				validateConfidence(relPosix, rawConf, add)
			}

			// Collect frontmatter `related` targets for broken-link check.
			if rawRel, exists := meta["related"]; exists && rawRel != nil {
				for _, item := range extractLinkStrings(rawRel) {
					if links := core.ExtractWikilinks(item); len(links) > 0 {
						for _, t := range links {
							refs = append(refs, refCheck{path: relPosix, target: t, code: "broken_related", field: "related"})
						}
					} else if t := core.CleanWikilinkTarget(item); t != "" {
						refs = append(refs, refCheck{path: relPosix, target: t, code: "broken_related", field: "related"})
					}
				}
			}

			// Collect frontmatter `supersedes` targets.
			if rawSup, exists := meta["supersedes"]; exists && rawSup != nil {
				for _, item := range extractLinkStrings(rawSup) {
					if t := core.CleanWikilinkTarget(item); t != "" {
						refs = append(refs, refCheck{path: relPosix, target: t, code: "broken_supersedes", field: "supersedes"})
					}
				}
			}
		}
	}

	// Duplicate IDs across vault.
	for entryID, paths := range ids {
		if len(paths) > 1 {
			sort.Strings(paths)
			for _, p := range paths {
				add(p, "duplicate_id", SeverityError, fmt.Sprintf("条目 id 重复: %s", entryID))
			}
		}
	}

	// Broken frontmatter related / supersedes links.
	for _, ref := range refs {
		if _, ok := ids[ref.target]; ok {
			continue
		}
		if _, ok := stems[ref.target]; ok {
			continue
		}
		add(ref.path, ref.code, SeverityWarning,
			fmt.Sprintf("%s 引用的条目不存在: %s", ref.field, ref.target))
	}

	sort.Slice(issues, func(i, j int) bool {
		if issues[i].Path != issues[j].Path {
			return issues[i].Path < issues[j].Path
		}
		if issues[i].Code != issues[j].Code {
			return issues[i].Code < issues[j].Code
		}
		return issues[i].Message < issues[j].Message
	})

	errCount := 0
	warnCount := 0
	for _, it := range issues {
		if it.Severity == SeverityError {
			errCount++
		} else {
			warnCount++
		}
	}

	return &Report{
		Checked:  checked,
		Errors:   errCount,
		Warnings: warnCount,
		Issues:   issues,
	}, nil
}

func parseRawFrontmatter(text string) (map[string]any, bool, error) {
	lines := strings.Split(text, "\n")
	if len(lines) == 0 || strings.TrimRight(lines[0], " \t") != "---" {
		return nil, false, nil
	}
	end := -1
	for i := 1; i < len(lines); i++ {
		trimmed := strings.TrimRight(lines[i], " \t")
		if trimmed == "---" || trimmed == "..." {
			end = i
			break
		}
	}
	if end < 0 {
		return nil, true, fmt.Errorf("YAML frontmatter 缺少结束分隔符")
	}
	fmBody := strings.Join(lines[1:end], "\n")
	if strings.TrimSpace(fmBody) == "" {
		return map[string]any{}, true, nil
	}
	var parsed any
	if err := yaml.Unmarshal([]byte(fmBody), &parsed); err != nil {
		return nil, true, err
	}
	if parsed == nil {
		return map[string]any{}, true, nil
	}
	m, ok := parsed.(map[string]any)
	if !ok {
		return nil, true, fmt.Errorf("YAML frontmatter 必须是键值映射")
	}
	return m, true, nil
}

func validateRequiredString(
	relPath string,
	meta map[string]any,
	field string,
	add func(string, string, Severity, string),
) string {
	val, exists := meta[field]
	if !exists || val == nil {
		add(relPath, "missing_"+field, SeverityError, fmt.Sprintf("缺少非空的 %s", field))
		return ""
	}
	s, ok := val.(string)
	if !ok || strings.TrimSpace(s) == "" {
		add(relPath, "missing_"+field, SeverityError, fmt.Sprintf("缺少非空的 %s", field))
		return ""
	}
	return strings.TrimSpace(s)
}

func validateConfidence(relPath string, raw any, add func(string, string, Severity, string)) {
	if raw == nil {
		return
	}
	switch v := raw.(type) {
	case bool:
		add(relPath, "invalid_confidence", SeverityError, "confidence 必须是 [0, 1] 内的非布尔数值")
	case int:
		if v < 0 || v > 1 {
			add(relPath, "invalid_confidence", SeverityError, "confidence 必须是 [0, 1] 内的非布尔数值")
		}
	case int64:
		if v < 0 || v > 1 {
			add(relPath, "invalid_confidence", SeverityError, "confidence 必须是 [0, 1] 内的非布尔数值")
		}
	case uint64:
		if v > 1 {
			add(relPath, "invalid_confidence", SeverityError, "confidence 必须是 [0, 1] 内的非布尔数值")
		}
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 1 {
			add(relPath, "invalid_confidence", SeverityError, "confidence 必须是 [0, 1] 内的非布尔数值")
		}
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return
		}
		parsed, err := strconv.ParseFloat(trimmed, 64)
		if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) || parsed < 0 || parsed > 1 {
			add(relPath, "invalid_confidence", SeverityError, "confidence 必须是 [0, 1] 内的非布尔数值")
			return
		}
		add(relPath, "quoted_confidence", SeverityWarning, "confidence 写成了字符串，建议改为数值")
	default:
		add(relPath, "invalid_confidence", SeverityError, "confidence 必须是 [0, 1] 内的非布尔数值")
	}
}

func extractLinkStrings(raw any) []string {
	switch v := raw.(type) {
	case string:
		if s := strings.TrimSpace(v); s != "" {
			return []string{s}
		}
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	case []string:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s := strings.TrimSpace(item); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func checkSensitive(
	relPath string,
	text string,
	scrubber *core.Scrubber,
	add func(string, string, Severity, string),
) {
	hits := scrubber.Scanner.Scan(text)
	summaries := core.SummarizeHits(hits, 3)

	sawSecret := false
	for _, s := range summaries {
		switch s.Kind {
		case "credential":
			sawSecret = true
			add(relPath, "secret_detected", SeverityError,
				fmt.Sprintf("检测到疑似凭据/密钥 (%d 处: %s)", s.Count, strings.Join(s.Samples, ", ")))
		case "internal_host":
			add(relPath, "company_domain_detected", SeverityError,
				fmt.Sprintf("检测到内网/公司域名 (%d 处: %s)", s.Count, strings.Join(s.Samples, ", ")))
		}
	}

	// Catch high-signal secret classes (PEM private keys, bearer tokens, URL creds)
	// even if Scanner.Scan did not emit a credential hit.
	if !sawSecret {
		reasons := core.CheckSensitiveContent(text, scrubber)
		var extra []string
		for _, r := range reasons {
			switch r {
			case "private_key", "bearer_token", "known_secret_prefix", "url_credentials", "url_query_secret":
				extra = append(extra, r)
			}
		}
		if len(extra) > 0 {
			sort.Strings(extra)
			add(relPath, "secret_detected", SeverityError,
				fmt.Sprintf("检测到疑似敏感凭据 (%s)", strings.Join(extra, ", ")))
		}
	}
}

func joinSortedSet(m map[string]struct{}) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return strings.Join(keys, ", ")
}
