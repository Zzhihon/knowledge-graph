package core

import (
	"math"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// Parity constants matching kg/core/redact.py.
const (
	Mask        = "‹已遮›"
	LinkMask    = "‹链接›"
	ScannerMask = "[已遮盖]"
)

// GenericInternalSuffixes matches kg/core/redact.py::GENERIC_INTERNAL_SUFFIXES.
var GenericInternalSuffixes = []string{
	"internal", "intranet", "corp", "lan", "localdomain", "home.arpa", "cluster.local", "svc",
}

// SensitiveKinds maps scanner hit kind codes to Chinese labels.
var SensitiveKinds = map[string]string{
	"credential":    "凭据",
	"private_ip":    "私网 IP",
	"public_ip":     "公网 IP",
	"internal_host": "内网主机",
}

// Secretish is the canonical core secret regex ported 1:1 from kg/core/redact.py::SECRETISH.
var Secretish = regexp.MustCompile(
	`sk-[A-Za-z0-9_-]{12,}|ark-[0-9a-f-]{16,}|AKIA[0-9A-Z]{12,}|gh[pousr]_[A-Za-z0-9]{20,}|` +
		`xox[abp]-|eyJ[A-Za-z0-9_-]{16,}|\b[A-Fa-f0-9]{32,}\b|\b[A-Za-z0-9+/_-]{40,}\b|https?://|` +
		`(?i:api[_ -]?key|secret|token|password|passwd|密钥|密码|口令)\s*(?:[:：=]|是|为)`,
)

var (
	redactKeywords = `api[_ -]?key|access[_ -]?key|secret|token|password|passwd|authorization|cookie|密钥|密码|口令`
	keyValueRE     = regexp.MustCompile(
		`(?i)((?:[\p{L}\p{N}_-]*(?:` + redactKeywords + `)[\p{L}\p{N}_-]*)["']?\s*(?:[:：=]|是|为)\s*)` +
			`(?:(bearer|basic|token)\s+)?("[^"]*"|'[^']*'|[^\s,;&]+)`,
	)
	bearerRE    = regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]{8,}`)
	urlRE       = regexp.MustCompile(`https?://[^\s"'<>` + "`" + `]+`)
	ipv4CandRE  = regexp.MustCompile(`(?:\d{1,3}\.){3}\d{1,3}`)
	hexFullRE   = regexp.MustCompile(`^[A-Fa-f0-9]+$`)
	knownPrefRE = regexp.MustCompile(`^(?:sk-|ark-|AKIA|gh[pousr]_|xox[abp]-|eyJ)`)
	labelPrefRE = regexp.MustCompile(`^(?i:api[_ -]?key|secret|token|password|passwd|密钥|密码|口令)`)
	valueAfter  = regexp.MustCompile(`^\s*[` + "`" + `'"]?([^\s` + "`" + `'"<>，。,;；]{8,})`)

	knownKeyRE   = regexp.MustCompile(`sk-[A-Za-z0-9_-]{12,}|ark-[0-9a-f-]{16,}|AKIA[0-9A-Z]{12,}|gh[pousr]_[A-Za-z0-9]{20,}|xox[abp]-|eyJ[A-Za-z0-9_-]{16,}`)
	ipHostRE     = regexp.MustCompile(`^\d{1,3}(?:\.\d{1,3}){3}$|:`)
	hexRunRE     = regexp.MustCompile(`\b[A-Fa-f0-9]{32,}\b`)
	randomRunRE  = regexp.MustCompile(`\b[A-Za-z0-9+/_-]{24,}\b`)
	homePathRE   = regexp.MustCompile(`/(?:Users|home)/[^/\s"'` + "`" + `]+`)
	privKeyHdrRE = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)
)

var (
	loopbackHosts = map[string]struct{}{
		"127.0.0.1": {},
		"localhost": {},
		"::1":       {},
	}
	publicResolvers = map[string]struct{}{
		"1.1.1.1": {}, "1.0.0.1": {}, "8.8.8.8": {}, "8.8.4.4": {},
		"9.9.9.9": {}, "149.112.112.112": {}, "208.67.222.222": {},
		"114.114.114.114": {}, "223.5.5.5": {}, "223.6.6.6": {},
		"119.29.29.29": {}, "180.76.76.76": {},
	}
	docNets  = mustPrefixes("192.0.2.0/24", "198.51.100.0/24", "203.0.113.0/24")
	privNets = mustPrefixes(
		"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "169.254.0.0/16",
	)
)

func mustPrefixes(cidrs ...string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(cidrs))
	for _, c := range cidrs {
		out = append(out, netip.MustParsePrefix(c))
	}
	return out
}

func inAnyPrefix(addr netip.Addr, nets []netip.Prefix) bool {
	for _, p := range nets {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

func isWordRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

func maskLink(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return LinkMask
	}
	host := strings.ToLower(u.Hostname())
	if _, ok := loopbackHosts[host]; !ok || strings.Contains(u.Host, "@") || u.User != nil {
		return LinkMask
	}
	tail := ""
	if u.RawQuery != "" {
		tail = "?" + Mask
	}
	return u.Scheme + "://" + u.Host + u.Path + tail
}

func looksLikePath(text string, start int, token string) bool {
	if start > 0 {
		prev := text[start-1]
		if prev == '/' || prev == '~' || prev == '.' {
			return true
		}
	}
	segments := strings.Split(token, "/")
	if len(segments) < 4 {
		return false
	}
	maxLen := 0
	for _, seg := range segments {
		if n := utf8.RuneCountInString(seg); n > maxLen {
			maxLen = n
		}
	}
	return maxLen < 24
}

func redactTokens(text string) string {
	indices := Secretish.FindAllStringIndex(text, -1)
	if len(indices) == 0 {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	last := 0
	for _, idx := range indices {
		start, end := idx[0], idx[1]
		token := text[start:end]
		if strings.HasPrefix(token, "http://") || strings.HasPrefix(token, "https://") {
			continue
		}
		trimmedRight := strings.TrimRightFunc(token, unicode.IsSpace)
		if strings.HasSuffix(trimmedRight, ":") ||
			strings.HasSuffix(trimmedRight, "：") ||
			strings.HasSuffix(trimmedRight, "=") ||
			strings.HasSuffix(trimmedRight, "是") ||
			strings.HasSuffix(trimmedRight, "为") {
			continue
		}
		if strings.Contains(token, "/") && looksLikePath(text, start, token) {
			continue
		}
		b.WriteString(text[last:start])
		b.WriteString(Mask)
		last = end
	}
	b.WriteString(text[last:])
	return b.String()
}

func replaceKeyValue(text string) string {
	return keyValueRE.ReplaceAllStringFunc(text, func(match string) string {
		sub := keyValueRE.FindStringSubmatch(match)
		if len(sub) < 4 {
			return match
		}
		prefix := sub[1]
		authScheme := sub[2]
		if authScheme != "" {
			return prefix + authScheme + " " + Mask
		}
		return prefix + Mask
	})
}

func replaceBearer(text string) string {
	return bearerRE.ReplaceAllStringFunc(text, func(match string) string {
		sub := bearerRE.FindStringSubmatch(match)
		if len(sub) < 2 {
			return match
		}
		return sub[1] + " " + Mask
	})
}

// Redact returns text with keys, tokens, passwords and non-local links masked,
// matching kg/core/redact.py::redact.
func Redact(text string) string {
	text = urlRE.ReplaceAllStringFunc(text, maskLink)
	text = replaceKeyValue(text)
	text = replaceBearer(text)
	return redactTokens(text)
}

// ── Sensitive content scanner ─────────────────────────────────────────────────

// Hit represents a single sensitive finding in text.
// Offset and End are byte offsets into the scanned UTF-8 string.
type Hit struct {
	Kind   string `json:"kind"`
	Sample string `json:"sample"`
	Offset int    `json:"offset"`
	End    int    `json:"end"`
}

// HitSummary aggregates sensitive hits by kind, ordered most-frequent first.
type HitSummary struct {
	Kind    string   `json:"kind"`
	Label   string   `json:"label"`
	Count   int      `json:"count"`
	Samples []string `json:"samples"`
}

func maskSample(text string, keep int) string {
	runes := []rune(text)
	if len(runes) <= keep {
		return strings.Repeat("*", len(runes))
	}
	stars := len(runes) - keep
	if stars > 4 {
		stars = 4
	}
	return string(runes[:keep]) + "…" + strings.Repeat("*", stars)
}

func maskIP(ip string) string {
	parts := strings.Split(ip, ".")
	if len(parts) < 2 {
		return "*.*.*.*"
	}
	return parts[0] + "." + parts[1] + ".*.*"
}

func looksLikeValue(raw string) bool {
	hasDigit := false
	hasASCIIAlpha := false
	hasNonWordNonCJK := false
	runeCount := 0
	for _, r := range raw {
		runeCount++
		if r >= '0' && r <= '9' {
			hasDigit = true
		} else if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') {
			hasASCIIAlpha = true
		}
		isCJK := r >= 0x4E00 && r <= 0x9FFF
		if !isWordRune(r) && !isCJK {
			hasNonWordNonCJK = true
		}
	}
	return (hasDigit && hasASCIIAlpha) || (hasNonWordNonCJK && runeCount >= 12)
}

func randomLooking(token string) bool {
	sepCount := 0
	uppers, lowers, digits := 0, 0, 0
	counts := make(map[rune]int)
	total := 0
	for _, r := range token {
		total++
		counts[r]++
		if r == '/' || r == '_' || r == '-' {
			sepCount++
		}
		if unicode.IsUpper(r) {
			uppers++
		} else if unicode.IsLower(r) {
			lowers++
		} else if unicode.IsDigit(r) {
			digits++
		}
	}
	if sepCount > 3 || uppers < 2 || lowers < 2 || digits < 2 || total == 0 {
		return false
	}
	var entropy float64
	ftotal := float64(total)
	for _, n := range counts {
		p := float64(n) / ftotal
		entropy -= p * math.Log2(p)
	}
	return entropy >= 4.2
}

func scanCredentials(text string) []Hit {
	indices := Secretish.FindAllStringIndex(text, -1)
	if len(indices) == 0 {
		return nil
	}
	var hits []Hit
	for _, idx := range indices {
		start, end := idx[0], idx[1]
		found := text[start:end]
		low := strings.ToLower(found)
		if low == "http://" || low == "https://" || hexFullRE.MatchString(found) {
			continue
		}
		isKnown := knownPrefRE.MatchString(found)
		isLabel := labelPrefRE.MatchString(found)
		if !isKnown && !isLabel && !randomLooking(found) {
			continue
		}
		if isLabel {
			sub := valueAfter.FindStringSubmatchIndex(text[end:])
			if len(sub) < 4 {
				continue
			}
			valStart := end + sub[2]
			valEnd := end + sub[3]
			val := text[valStart:valEnd]
			if !looksLikeValue(val) {
				continue
			}
			hits = append(hits, Hit{
				Kind:   "credential",
				Sample: strings.TrimSpace(found) + " " + maskSample(val, 2),
				Offset: valStart,
				End:    valEnd,
			})
			continue
		}
		hits = append(hits, Hit{
			Kind:   "credential",
			Sample: maskSample(found, 4),
			Offset: start,
			End:    end,
		})
	}
	return hits
}

// scanIPs ports Python's `(?<![\w.])(?:\d{1,3}\.){3}\d{1,3}(?![\w.]*\d)` exactly
// without RE2 lookarounds.
func scanIPs(text string) []Hit {
	indices := ipv4CandRE.FindAllStringIndex(text, -1)
	if len(indices) == 0 {
		return nil
	}
	var hits []Hit
	for _, idx := range indices {
		start, end := idx[0], idx[1]
		if start > 0 {
			prev, _ := utf8.DecodeLastRuneInString(text[:start])
			if isWordRune(prev) || prev == '.' {
				continue
			}
		}
		// Check negative lookahead (?![\w.]*\d).
		blockedRight := false
		for pos := end; pos < len(text); {
			r, size := utf8.DecodeRuneInString(text[pos:])
			if !isWordRune(r) && r != '.' {
				break
			}
			if unicode.IsDigit(r) {
				blockedRight = true
				break
			}
			pos += size
		}
		if blockedRight {
			continue
		}

		raw := text[start:end]
		addr, err := netip.ParseAddr(raw)
		if err != nil || !addr.Is4() {
			continue
		}
		if addr.IsLoopback() || addr.IsUnspecified() {
			continue
		}
		if _, ok := publicResolvers[addr.String()]; ok {
			continue
		}
		if inAnyPrefix(addr, docNets) {
			continue
		}
		kind := "public_ip"
		if inAnyPrefix(addr, privNets) {
			kind = "private_ip"
		}
		hits = append(hits, Hit{
			Kind:   kind,
			Sample: maskIP(raw),
			Offset: start,
			End:    end,
		})
	}
	return hits
}

func compileHostPattern(suffixes []string) *regexp.Regexp {
	seen := make(map[string]struct{}, len(suffixes))
	clean := make([]string, 0, len(suffixes))
	for _, raw := range suffixes {
		s := strings.ToLower(strings.Trim(strings.TrimSpace(raw), "."))
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		clean = append(clean, s)
	}
	if len(clean) == 0 {
		return nil
	}
	sort.Slice(clean, func(i, j int) bool {
		if len(clean[i]) != len(clean[j]) {
			return len(clean[i]) > len(clean[j])
		}
		return clean[i] < clean[j]
	})
	escaped := make([]string, len(clean))
	for i, s := range clean {
		escaped[i] = regexp.QuoteMeta(s)
	}
	return regexp.MustCompile(
		`(?i)(?:[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?\.)+(?:` + strings.Join(escaped, "|") + `)`,
	)
}

func scanHosts(text string, pattern *regexp.Regexp) []Hit {
	if pattern == nil {
		return nil
	}
	indices := pattern.FindAllStringIndex(text, -1)
	if len(indices) == 0 {
		return nil
	}
	var hits []Hit
	for _, idx := range indices {
		start, end := idx[0], idx[1]
		// Check (?<![\w.-])
		if start > 0 {
			prev, _ := utf8.DecodeLastRuneInString(text[:start])
			if isWordRune(prev) || prev == '.' || prev == '-' {
				continue
			}
		}
		// Check (?![\w-])
		if end < len(text) {
			next, _ := utf8.DecodeRuneInString(text[end:])
			if isWordRune(next) || next == '-' {
				continue
			}
		}
		host := text[start:end]
		if hasExampleLabel(host) {
			continue
		}
		first, rest, _ := strings.Cut(host, ".")
		hits = append(hits, Hit{
			Kind:   "internal_host",
			Sample: maskSample(first, 2) + "." + rest,
			Offset: start,
			End:    end,
		})
	}
	return hits
}

func hasExampleLabel(host string) bool {
	for _, lbl := range strings.Split(strings.ToLower(host), ".") {
		if lbl == "example" {
			return true
		}
	}
	return false
}

// Scanner detects credentials, IPv4 addresses, and internal hostnames.
type Scanner struct {
	hosts *regexp.Regexp
}

// NewScanner compiles a Scanner using GenericInternalSuffixes plus internalDomains.
func NewScanner(internalDomains ...string) *Scanner {
	all := make([]string, 0, len(GenericInternalSuffixes)+len(internalDomains))
	all = append(all, GenericInternalSuffixes...)
	all = append(all, internalDomains...)
	return &Scanner{hosts: compileHostPattern(all)}
}

// Scan returns all sensitive hits ordered by byte offset.
func (s *Scanner) Scan(text string) []Hit {
	var hits []Hit
	hits = append(hits, scanCredentials(text)...)
	hits = append(hits, scanIPs(text)...)
	hits = append(hits, scanHosts(text, s.hosts)...)
	sort.SliceStable(hits, func(i, j int) bool {
		return hits[i].Offset < hits[j].Offset
	})
	return hits
}

// Redact replaces every non-overlapping sensitive hit with "[已遮盖]".
func (s *Scanner) Redact(text string) string {
	hits := s.Scan(text)
	if len(hits) == 0 {
		return text
	}
	var b strings.Builder
	b.Grow(len(text))
	last := 0
	for _, hit := range hits {
		if hit.Offset < last {
			continue
		}
		b.WriteString(text[last:hit.Offset])
		b.WriteString(ScannerMask)
		last = hit.End
	}
	b.WriteString(text[last:])
	return b.String()
}

// SummarizeHits groups sensitive hits by kind, most frequent first.
func SummarizeHits(hits []Hit, maxSamples int) []HitSummary {
	if maxSamples <= 0 {
		maxSamples = 3
	}
	byKind := make(map[string][]string)
	for _, h := range hits {
		byKind[h.Kind] = append(byKind[h.Kind], h.Sample)
	}
	out := make([]HitSummary, 0, len(byKind))
	for kind, samples := range byKind {
		dedup := make([]string, 0, maxSamples)
		seen := make(map[string]struct{})
		for _, s := range samples {
			if _, ok := seen[s]; ok {
				continue
			}
			seen[s] = struct{}{}
			dedup = append(dedup, s)
			if len(dedup) >= maxSamples {
				break
			}
		}
		out = append(out, HitSummary{
			Kind:    kind,
			Label:   SensitiveKinds[kind],
			Count:   len(samples),
			Samples: dedup,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Kind < out[j].Kind
	})
	return out
}

// LoadInternalDomains reads `sensitive.internal_domains` from
// `<vault>/.kg/plane/artifacts.yaml` safely (broken or missing config yields nil).
func LoadInternalDomains(vault string) []string {
	if strings.TrimSpace(vault) == "" {
		return nil
	}
	cfgFile := filepath.Join(ExpandUser(vault), ".kg", "plane", "artifacts.yaml")
	raw, err := os.ReadFile(cfgFile)
	if err != nil {
		return nil
	}
	var parsed struct {
		Sensitive struct {
			InternalDomains []string `yaml:"internal_domains"`
		} `yaml:"sensitive"`
	}
	if err := yaml.Unmarshal(raw, &parsed); err != nil {
		return nil
	}
	out := make([]string, 0, len(parsed.Sensitive.InternalDomains))
	for _, d := range parsed.Sensitive.InternalDomains {
		if s := strings.TrimSpace(d); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// ── Structured MCP Scrubber ───────────────────────────────────────────────────

// Scrubber redacts free text, URLs, and nested JSON-like structures before
// leaving MCP or API boundaries (100% parity with kg/core/redact.py::Scrubber).
type Scrubber struct {
	Scanner *Scanner
}

// NewScrubber creates a Scrubber configured with extra internal domain suffixes.
func NewScrubber(internalDomains ...string) *Scrubber {
	return &Scrubber{Scanner: NewScanner(internalDomains...)}
}

// ScrubberFor builds a Scrubber loaded with `<vault>/.kg/plane/artifacts.yaml` internal domains.
func ScrubberFor(vault string) *Scrubber {
	return NewScrubber(LoadInternalDomains(vault)...)
}

// Text masks links, credentials, scanner findings, hex secrets, high-entropy
// tokens (24+ chars), and user home paths.
func (sc *Scrubber) Text(text string) string {
	text = urlRE.ReplaceAllStringFunc(text, maskLink)
	text = replaceKeyValue(text)
	text = replaceBearer(text)

	hits := sc.Scanner.Scan(text)
	if len(hits) > 0 {
		var b strings.Builder
		b.Grow(len(text))
		last := 0
		for _, h := range hits {
			if h.Offset < last {
				continue
			}
			b.WriteString(text[last:h.Offset])
			b.WriteString(Mask)
			last = h.End
		}
		b.WriteString(text[last:])
		text = b.String()
	}

	text = hexRunRE.ReplaceAllString(text, Mask)
	text = randomRunRE.ReplaceAllStringFunc(text, func(tok string) string {
		if randomLooking(tok) {
			return Mask
		}
		return tok
	})
	return homePathRE.ReplaceAllString(text, "~")
}

// URL scrubs a URL field while preserving safe public http(s) URLs (with query/fragment masked).
func (sc *Scrubber) URL(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	u, err := url.Parse(trimmed)
	if err != nil {
		return LinkMask
	}
	host := strings.ToLower(u.Hostname())
	if (u.Scheme != "http" && u.Scheme != "https") ||
		host == "" ||
		strings.Contains(u.Host, "@") ||
		u.User != nil ||
		strings.Contains(trimmed, " ") {
		return sc.Text(rawURL)
	}
	_, isLoop := loopbackHosts[host]
	if (ipHostRE.MatchString(host) && !isLoop) ||
		knownKeyRE.MatchString(rawURL) ||
		len(sc.Scanner.Scan(" "+host+" ")) > 0 {
		return LinkMask
	}
	tail := ""
	if u.RawQuery != "" {
		tail += "?" + Mask
	}
	if u.Fragment != "" {
		tail += "#" + Mask
	}
	return u.Scheme + "://" + u.Host + u.Path + tail
}

// Scrub recursively redacts strings, maps, and slices. String fields keyed by "url"
// are scrubbed using Scrubber.URL.
func (sc *Scrubber) Scrub(value any, key string) any {
	switch v := value.(type) {
	case string:
		if key == "url" {
			return sc.URL(v)
		}
		return sc.Text(v)
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, val := range v {
			out[sc.Text(k)] = sc.Scrub(val, k)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = sc.Scrub(item, key)
		}
		return out
	case []string:
		out := make([]string, len(v))
		for i, item := range v {
			if key == "url" {
				out[i] = sc.URL(item)
			} else {
				out[i] = sc.Text(item)
			}
		}
		return out
	default:
		return value
	}
}

// CheckSensitiveContent detects credentials, private keys, tokens, IPs, internal hosts,
// and high-entropy secrets, returning safe reason codes (never echoing the secret).
// Mirrors kg/memory/service.py::check_sensitive_content.
func CheckSensitiveContent(text string, sc *Scrubber) []string {
	if sc == nil {
		sc = NewScrubber()
	}
	var reasons []string
	seen := make(map[string]struct{})
	add := func(r string) {
		if _, ok := seen[r]; !ok {
			seen[r] = struct{}{}
			reasons = append(reasons, r)
		}
	}

	for _, hit := range sc.Scanner.Scan(text) {
		add("scanner:" + hit.Kind)
	}
	if privKeyHdrRE.MatchString(text) {
		add("private_key")
	}
	if bearerRE.MatchString(text) {
		add("bearer_token")
	}
	if keyValueRE.MatchString(text) {
		add("credential_kv")
	}
	if knownKeyRE.MatchString(text) {
		add("known_secret_prefix")
	}
	if hexRunRE.MatchString(text) {
		add("hex_secret")
	}
	for _, tok := range randomRunRE.FindAllString(text, -1) {
		if randomLooking(tok) {
			add("high_entropy_token")
			break
		}
	}
	for _, rawURL := range urlRE.FindAllString(text, -1) {
		u, err := url.Parse(rawURL)
		if err != nil {
			add("malformed_url")
			continue
		}
		if u.User != nil || strings.Contains(u.Host, "@") {
			add("url_credentials")
		}
		if u.RawQuery != "" && keyValueRE.MatchString(u.RawQuery) {
			add("url_query_secret")
		}
	}
	return reasons
}
