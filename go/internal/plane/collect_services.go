package plane

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	planeStore "github.com/Zzhihon/knowledge-graph/go/internal/store/plane"
)

var (
	DefaultServiceIgnore = []string{"com.apple.", "application."}
	// DefaultNoisyLaunchd matches Wave 1 Python kg/plane/collectors/services.py::DEFAULT_NOISY_LAUNCHD.
	DefaultNoisyLaunchd = []string{
		"*OneDriveLauncher*",
		"*SyncReporter*",
		"*arkaudiod*",
		"com.microsoft.OneDrive",
		"com.microsoft.autoupdate",
		"com.microsoft.update.agent",
		"com.google.keystone",
		"com.google.GoogleUpdater",
		"com.stablyai.orca.terminal.*",
	}
	serviceGroups = []string{"mine", "tool", "system"}
	groupAliases  = map[string]string{
		"本人":  "mine",
		"本人的": "mine",
		"工具":  "tool",
		"工具的": "tool",
		"系统":  "system",
		"系统的": "system",
	}
	DefaultMineCommands = []string{
		"node", "python", "Python", "ruby", "deno", "bun", "java", "uvicorn", "php", "go", "cargo",
	}
	loopbackPrefixes = []string{"127.", "[::1]", "localhost"}
	healthHosts      = map[string]bool{"127.0.0.1": true, "::1": true}
	launchctlRunsRE  = regexp.MustCompile(`(?m)^\s*runs = (\d+)\s*$`)
	launchctlPathRE  = regexp.MustCompile(`(?m)^\s*path = (\S.*?)\s*$`)
)

const (
	DefaultHealthTimeoutS = 3.0
	EphemeralPortStart    = 49152
	FlapWindowS           = 600
	FlapExitThreshold     = 3
)

// ── Parsed macOS system state ─────────────────────────────────────────────────

type LaunchdJob struct {
	Label    string
	PID      *int
	LastExit *int
}

type TCPListener struct {
	Port    int
	PID     int
	Command string
	Address string
}

type LaunchdPlist struct {
	Label         string
	Path          string
	Program       []string
	Logs          []string
	KeepAlive     bool
	StartInterval *int
	Calendar      bool
	Disabled      bool
}

func (p LaunchdPlist) Mode() string {
	if p.KeepAlive {
		return "keepalive"
	}
	if p.StartInterval != nil || p.Calendar {
		return "scheduled"
	}
	return "ondemand"
}

func parseOptionalInt(s string) *int {
	v, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return nil
	}
	return &v
}

// ParseLaunchctlList parses `launchctl list` output (`PID\tStatus\tLabel`).
func ParseLaunchctlList(text string) []LaunchdJob {
	var jobs []LaunchdJob
	for _, line := range strings.Split(text, "\n") {
		cols := strings.Split(line, "\t")
		if len(cols) != 3 || strings.TrimSpace(cols[0]) == "PID" {
			continue
		}
		label := strings.TrimSpace(cols[2])
		if label == "" {
			continue
		}
		jobs = append(jobs, LaunchdJob{
			Label:    label,
			PID:      parseOptionalInt(cols[0]),
			LastExit: parseOptionalInt(cols[1]),
		})
	}
	return jobs
}

// ParseLsofListen parses `lsof -nP -iTCP -sTCP:LISTEN -F pcn +c 0`.
func ParseLsofListen(text string) []TCPListener {
	var out []TCPListener
	pid := 0
	cmd := ""
	for _, line := range strings.Split(text, "\n") {
		if line == "" {
			continue
		}
		tag, val := line[0], line[1:]
		switch tag {
		case 'p':
			if p := parseOptionalInt(val); p != nil {
				pid = *p
			} else {
				pid = 0
			}
			cmd = ""
		case 'c':
			cmd = val
		case 'n':
			idx := strings.LastIndexByte(val, ':')
			if idx <= 0 {
				continue
			}
			host := val[:idx]
			portFields := strings.Fields(val[idx+1:])
			if len(portFields) == 0 {
				continue
			}
			port := parseOptionalInt(portFields[0])
			if port != nil {
				out = append(out, TCPListener{
					Port:    *port,
					PID:     pid,
					Command: cmd,
					Address: host,
				})
			}
		}
	}
	return out
}

// ParseLaunchctlPrint extracts `(runs, path)` from `launchctl print gui/<uid>/<label>`.
func ParseLaunchctlPrint(text string) (*int, string) {
	var runs *int
	if m := launchctlRunsRE.FindStringSubmatch(text); len(m) >= 2 {
		runs = parseOptionalInt(m[1])
	}
	plistPath := ""
	if m := launchctlPathRE.FindStringSubmatch(text); len(m) >= 2 {
		plistPath = strings.TrimSpace(m[1])
	}
	return runs, plistPath
}

// ParseEtime parses `ps` elapsed time `[[dd-]hh:]mm:ss` into seconds.
func ParseEtime(raw string) *int {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	days := 0
	rest := trimmed
	if dStr, after, ok := strings.Cut(trimmed, "-"); ok {
		d, err := strconv.Atoi(dStr)
		if err != nil || d < 0 {
			return nil
		}
		days = d
		rest = after
	}
	parts := strings.Split(rest, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return nil
	}
	secs := 0
	for _, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return nil
		}
		secs = secs*60 + n
	}
	total := secs + days*86400
	return &total
}

type procInfo struct {
	ppid  int
	etime *int
}

// ParsePS parses `ps -axo pid=,ppid=,etime=` into pid -> (ppid, elapsed seconds).
func ParsePS(text string) map[int]procInfo {
	out := make(map[int]procInfo)
	for _, line := range strings.Split(text, "\n") {
		cols := strings.Fields(line)
		if len(cols) != 3 {
			continue
		}
		pid := parseOptionalInt(cols[0])
		ppid := parseOptionalInt(cols[1])
		if pid != nil && ppid != nil {
			out[*pid] = procInfo{ppid: *ppid, etime: ParseEtime(cols[2])}
		}
	}
	return out
}

// ParsePlistXML parses a macOS XML launchd plist into LaunchdPlist using pure Go encoding/xml.
func ParsePlistXML(data []byte, filePath string) *LaunchdPlist {
	dec := xml.NewDecoder(bytes.NewReader(data))
	var root map[string]any
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		if se.Name.Local == "dict" {
			d, err := parsePlistDict(dec)
			if err != nil {
				return nil
			}
			root = d
			break
		}
	}
	if root == nil {
		return nil
	}
	label, _ := root["Label"].(string)
	if label == "" {
		return nil
	}
	var program []string
	if args, ok := root["ProgramArguments"].([]any); ok {
		for _, a := range args {
			program = append(program, fmt.Sprint(a))
		}
	}
	if len(program) == 0 {
		if prog, ok := root["Program"].(string); ok && prog != "" {
			program = []string{prog}
		}
	}
	var logs []string
	logSeen := map[string]bool{}
	for _, k := range []string{"StandardOutPath", "StandardErrorPath"} {
		if s, ok := root[k].(string); ok && s != "" && !logSeen[s] {
			logSeen[s] = true
			logs = append(logs, s)
		}
	}
	keepAlive, _ := root["KeepAlive"].(bool)
	var startInterval *int
	if iv, ok := root["StartInterval"].(int); ok && iv > 0 {
		startInterval = &iv
	}
	_, hasCal := root["StartCalendarInterval"]
	calBool := false
	if hasCal && root["StartCalendarInterval"] != nil {
		switch x := root["StartCalendarInterval"].(type) {
		case map[string]any:
			calBool = len(x) > 0
		case []any:
			calBool = len(x) > 0
		default:
			calBool = true
		}
	}
	disabled, _ := root["Disabled"].(bool)
	return &LaunchdPlist{
		Label:         label,
		Path:          filePath,
		Program:       program,
		Logs:          logs,
		KeepAlive:     keepAlive,
		StartInterval: startInterval,
		Calendar:      calBool,
		Disabled:      disabled,
	}
}

func parsePlistDict(dec *xml.Decoder) (map[string]any, error) {
	out := map[string]any{}
	var curKey string
	hasKey := false
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if t.Name.Local == "key" {
				var k string
				if err := dec.DecodeElement(&k, &t); err != nil {
					return nil, err
				}
				curKey = k
				hasKey = true
			} else {
				val, err := parsePlistValue(dec, t)
				if err != nil {
					return nil, err
				}
				if hasKey {
					out[curKey] = val
					hasKey = false
				}
			}
		case xml.EndElement:
			if t.Name.Local == "dict" {
				return out, nil
			}
		}
	}
}

func parsePlistArray(dec *xml.Decoder) ([]any, error) {
	var out []any
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			val, err := parsePlistValue(dec, t)
			if err != nil {
				return nil, err
			}
			out = append(out, val)
		case xml.EndElement:
			if t.Name.Local == "array" {
				return out, nil
			}
		}
	}
}

func parsePlistValue(dec *xml.Decoder, start xml.StartElement) (any, error) {
	switch start.Name.Local {
	case "string", "date", "data":
		var s string
		if err := dec.DecodeElement(&s, &start); err != nil {
			return nil, err
		}
		return s, nil
	case "integer":
		var s string
		if err := dec.DecodeElement(&s, &start); err != nil {
			return nil, err
		}
		n, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil {
			return s, nil
		}
		return n, nil
	case "real":
		var s string
		if err := dec.DecodeElement(&s, &start); err != nil {
			return nil, err
		}
		f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
		if err != nil {
			return s, nil
		}
		return f, nil
	case "true":
		if err := dec.Skip(); err != nil {
			return nil, err
		}
		return true, nil
	case "false":
		if err := dec.Skip(); err != nil {
			return nil, err
		}
		return false, nil
	case "dict":
		return parsePlistDict(dec)
	case "array":
		return parsePlistArray(dec)
	default:
		if err := dec.Skip(); err != nil {
			return nil, err
		}
		return nil, nil
	}
}

func readPlistFile(ctx CollectContext, filePath string) *LaunchdPlist {
	raw, err := os.ReadFile(filePath)
	if err != nil || len(raw) == 0 {
		return nil
	}
	if bytes.HasPrefix(raw, []byte("bplist")) {
		xmlText, err := ctx.run([]string{"plutil", "-convert", "xml1", "-o", "-", filePath}, 5*time.Second)
		if err != nil {
			return nil
		}
		raw = []byte(xmlText)
	}
	return ParsePlistXML(raw, filePath)
}

func readPlistsDir(ctx CollectContext, folder string) (map[string]LaunchdPlist, int) {
	found := make(map[string]LaunchdPlist)
	entries, err := os.ReadDir(folder)
	if err != nil {
		return found, 0
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".plist") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	bad := 0
	for _, name := range names {
		p := readPlistFile(ctx, filepath.Join(folder, name))
		if p == nil {
			bad++
			continue
		}
		if _, exists := found[p.Label]; !exists {
			found[p.Label] = *p
		}
	}
	return found, bad
}

func isLoopbackAddr(addr string) bool {
	for _, p := range loopbackPrefixes {
		if strings.HasPrefix(addr, p) {
			return true
		}
	}
	return false
}

// ── Services Registry (.kg/plane/services.yaml + config.yaml) ────────────────

type ServiceEntry struct {
	Key     string
	About   string
	Group   string
	Repo    string
	Port    *int
	Health  string
	Expect  []int
	Timeout float64
	Alert   *bool
}

func (e ServiceEntry) BarePort() *int {
	if !strings.HasPrefix(e.Key, "port:") {
		return nil
	}
	return parseOptionalInt(e.Key[5:])
}

type ServicesRegistry struct {
	Entries      map[string]ServiceEntry
	Groups       map[string][]string
	Ignore       []string
	ExposedOK    map[string]bool
	MineCommands []string
	Problems     []string
}

func normalizeServiceGroup(raw any) string {
	if raw == nil {
		return ""
	}
	s := strings.TrimSpace(fmt.Sprint(raw))
	if alias, ok := groupAliases[s]; ok {
		s = alias
	}
	if sliceContains(serviceGroups, s) {
		return s
	}
	return ""
}

// IsLocalHealthURL allows health checks strictly to loopback HTTP(S) without userinfo.
func IsLocalHealthURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	if u.User != nil || strings.Contains(u.Host, "@") {
		return false
	}
	return healthHosts[strings.ToLower(u.Hostname())]
}

// MatchesIgnore reports whether label matches any prefix or fnmatch glob in patterns.
func MatchesIgnore(label string, patterns []string) bool {
	for _, pat := range patterns {
		if pat == "" {
			continue
		}
		if strings.ContainsAny(pat, "*?[") {
			if ok, err := path.Match(pat, label); err == nil && ok {
				return true
			}
		} else if strings.HasPrefix(label, pat) {
			return true
		}
	}
	return false
}

// LoadServicesRegistry reads services.yaml and plane config.yaml ignore_prefixes.
func LoadServicesRegistry(vault string) *ServicesRegistry {
	reg := &ServicesRegistry{
		Entries:      map[string]ServiceEntry{},
		Groups:       map[string][]string{},
		ExposedOK:    map[string]bool{},
		MineCommands: append([]string(nil), DefaultMineCommands...),
	}
	filterNoisy := true
	if vault == "" {
		reg.Ignore = append(append([]string(nil), DefaultServiceIgnore...), DefaultNoisyLaunchd...)
		return reg
	}
	paths := core.VaultPaths(vault)
	var extraIgnore []string

	if rawCfg, err := os.ReadFile(paths.PlaneConfig); err == nil && len(strings.TrimSpace(string(rawCfg))) > 0 {
		var parsed map[string]any
		if err := yaml.Unmarshal(rawCfg, &parsed); err != nil {
			reg.Problems = append(reg.Problems, fmt.Sprintf("config.yaml 读不懂，忽略：%v", err))
		} else if svcSec, ok := parsed["services"].(map[string]any); ok {
			extraIgnore = append(extraIgnore, toStringList(svcSec["ignore_prefixes"])...)
		}
	}

	if rawSvc, err := os.ReadFile(paths.ServicesConfig); err == nil && len(strings.TrimSpace(string(rawSvc))) > 0 {
		var parsed any
		if err := yaml.Unmarshal(rawSvc, &parsed); err != nil {
			reg.Problems = append(reg.Problems, fmt.Sprintf("services.yaml 读不懂，按没登记处理：%v", err))
		} else if m, ok := parsed.(map[string]any); !ok && parsed != nil {
			reg.Problems = append(reg.Problems, "services.yaml 读不懂，按没登记处理：顶层不是映射")
		} else if m != nil {
			if groups, ok := m["groups"].(map[string]any); ok {
				for k, v := range groups {
					if k == "mine_commands" {
						reg.MineCommands = toStringList(v)
					} else if grp := normalizeServiceGroup(k); grp != "" {
						reg.Groups[grp] = toStringList(v)
					}
				}
			}
			if ignore, ok := m["ignore"].(map[string]any); ok {
				extraIgnore = append(extraIgnore, toStringList(ignore["labels"])...)
				for _, exp := range toStringList(ignore["exposed"]) {
					reg.ExposedOK[exp] = true
				}
				if b, ok := mapBool(ignore, "filter_noisy"); ok {
					filterNoisy = b
				}
			}
			if svcsAny, exists := m["services"]; exists && svcsAny != nil {
				svcs, ok := svcsAny.(map[string]any)
				if !ok {
					reg.Problems = append(reg.Problems, "services.yaml 的 services 不是映射，忽略")
				} else {
					for key, itemAny := range svcs {
						item, _ := itemAny.(map[string]any)
						healthURL := ""
						var expect []int
						timeout := DefaultHealthTimeoutS
						switch h := item["health"].(type) {
						case string:
							healthURL = strings.TrimSpace(h)
						case map[string]any:
							healthURL = strings.TrimSpace(mapString(h, "url"))
							if expList, ok := h["expect"].([]any); ok {
								for _, c := range expList {
									if n, ok := toIntStrict(c); ok {
										expect = append(expect, n)
									}
								}
							}
							if to, ok := mapFloat(h, "timeout"); ok && to > 0 && to <= 30 {
								timeout = to
							}
						}
						if healthURL != "" && !IsLocalHealthURL(healthURL) {
							reg.Problems = append(reg.Problems, key+" 的健康检查地址不是 127.0.0.1，不打")
							healthURL = ""
						}
						grp := ""
						if rawG, exists := item["group"]; exists && rawG != nil {
							grp = normalizeServiceGroup(rawG)
							if grp == "" {
								reg.Problems = append(reg.Problems, key+" 的 group 只能是 mine / tool / system")
							}
						}
						var portPtr *int
						if p, ok := toIntStrict(item["port"]); ok {
							portPtr = &p
						}
						var alertPtr *bool
						if b, ok := mapBool(item, "alert"); ok {
							alertPtr = &b
						}
						reg.Entries[key] = ServiceEntry{
							Key:     key,
							About:   mapString(item, "about"),
							Group:   grp,
							Repo:    mapString(item, "repo"),
							Port:    portPtr,
							Health:  healthURL,
							Expect:  expect,
							Timeout: timeout,
							Alert:   alertPtr,
						}
					}
				}
			}
		}
	}

	reg.Ignore = append(reg.Ignore, DefaultServiceIgnore...)
	if filterNoisy {
		reg.Ignore = append(reg.Ignore, DefaultNoisyLaunchd...)
	}
	reg.Ignore = append(reg.Ignore, extraIgnore...)
	return reg
}

func toStringList(v any) []string {
	switch x := v.(type) {
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			if item != nil {
				out = append(out, fmt.Sprint(item))
			}
		}
		return out
	case []string:
		return append([]string(nil), x...)
	default:
		return nil
	}
}

func toIntStrict(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	default:
		return 0, false
	}
}

func serviceGroupOf(label string, reg *ServicesRegistry, userAgent bool) string {
	if e, ok := reg.Entries[label]; ok && e.Group != "" {
		return e.Group
	}
	for _, g := range serviceGroups {
		for _, prefix := range reg.Groups[g] {
			if prefix != "" && strings.HasPrefix(label, prefix) {
				return g
			}
		}
	}
	if userAgent {
		return "tool"
	}
	return "system"
}

func shouldAlert(entry *ServiceEntry, group string) bool {
	if entry != nil && entry.Alert != nil {
		return *entry.Alert
	}
	return group == "mine"
}

// JobStatus classifies a launchd job status matching kg/plane/collectors/services.py::job_status.
func JobStatus(job *LaunchdJob, mode string, registered bool) string {
	if job == nil {
		if registered {
			return "down"
		}
		return "unknown"
	}
	if job.PID != nil {
		return "up"
	}
	if job.LastExit != nil && (*job.LastExit == -15 || *job.LastExit == -9) {
		return "unknown"
	}
	if mode == "keepalive" {
		return "down"
	}
	if job.LastExit == nil || *job.LastExit == 0 {
		return "asleep"
	}
	return "down"
}

// ServiceHealthProber probes a loopback HTTP health endpoint.
type ServiceHealthProber func(ctx context.Context, targetURL string, expect []int, timeout time.Duration) map[string]any

// DefaultServiceHealthProbe performs a direct loopback HTTP GET with zero proxy leakage.
func DefaultServiceHealthProbe(ctx context.Context, targetURL string, expect []int, timeout time.Duration) map[string]any {
	if !IsLocalHealthURL(targetURL) {
		return map[string]any{"url": targetURL, "code": 0, "ms": nil, "ok": false, "error": "不是本机地址"}
	}
	if timeout <= 0 {
		timeout = time.Duration(DefaultHealthTimeoutS * float64(time.Second))
	}
	tr := &http.Transport{Proxy: nil, DisableKeepAlives: true}
	defer tr.CloseIdleConnections()

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, targetURL, nil)
	if err != nil {
		return map[string]any{"url": targetURL, "code": 0, "ms": nil, "ok": false, "error": truncateStr(err.Error(), 200)}
	}
	client := &http.Client{
		Transport: tr,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return map[string]any{"url": targetURL, "code": 0, "ms": nil, "ok": false, "error": truncateStr(err.Error(), 200)}
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()

	ms := math.Round(float64(time.Since(start).Microseconds())/100.0) / 10.0
	code := resp.StatusCode
	ok := code >= 200 && code < 400
	if len(expect) > 0 {
		ok = code >= 200 && code < 300
		for _, exp := range expect {
			if code == exp {
				ok = true
				break
			}
		}
	}
	return map[string]any{"url": targetURL, "code": code, "ms": ms, "ok": ok}
}

func truncateStr(s string, maxLen int) string {
	r := []rune(s)
	if len(r) <= maxLen {
		return s
	}
	return string(r[:maxLen])
}

func findOwnerLabel(pid int, jobPIDs map[int]string, procs map[int]procInfo) string {
	cur := pid
	for i := 0; i < 32; i++ {
		if label, ok := jobPIDs[cur]; ok {
			return label
		}
		info, ok := procs[cur]
		if !ok || info.ppid <= 1 || info.ppid == cur {
			return ""
		}
		cur = info.ppid
	}
	return ""
}

// ── Collector ─────────────────────────────────────────────────────────────────

type ServicesCollector struct {
	LaunchAgentsDir string // defaults to ~/Library/LaunchAgents
	HealthProbe     ServiceHealthProber
	UID             *int
}

func (c *ServicesCollector) Name() string { return "services" }

func (c *ServicesCollector) uid() int {
	if c.UID != nil {
		return *c.UID
	}
	return os.Getuid()
}

func (c *ServicesCollector) probeHealth(ctx context.Context, targetURL string, expect []int, timeout time.Duration) map[string]any {
	if c.HealthProbe != nil {
		return c.HealthProbe(ctx, targetURL, expect, timeout)
	}
	return DefaultServiceHealthProbe(ctx, targetURL, expect, timeout)
}

func (c *ServicesCollector) Collect(ctx CollectContext) (Collection, error) {
	out := Collection{}
	reg := LoadServicesRegistry(ctx.Vault)
	out.Notes = append(out.Notes, reg.Problems...)

	folder := c.LaunchAgentsDir
	if folder == "" {
		folder = core.ExpandUser("~/Library/LaunchAgents")
	}
	plists, badPlists := readPlistsDir(ctx, folder)
	if badPlists > 0 {
		out.Notes = append(out.Notes, fmt.Sprintf("%d 个 plist 读不懂或没有 Label（launchd 也加载不了），跳过", badPlists))
	}

	var (
		jobs          []LaunchdJob
		jobsOK        bool
		procs         = map[int]procInfo{}
		listeners     []TCPListener
		listenersOK   bool
		notesMu       sync.Mutex
		sysWG         sync.WaitGroup
		healthResults = map[string]map[string]any{}
		healthMu      sync.Mutex
	)
	addNote := func(n string) {
		notesMu.Lock()
		out.Notes = append(out.Notes, n)
		notesMu.Unlock()
	}

	sysWG.Add(3)
	go func() {
		defer sysWG.Done()
		txt, err := ctx.run([]string{"launchctl", "list"}, 15*time.Second)
		if err != nil {
			addNote(fmt.Sprintf("launchctl 读不到，launchd 资源这轮不判 gone：%v", err))
			return
		}
		jobs = ParseLaunchctlList(txt)
		jobsOK = true
	}()
	go func() {
		defer sysWG.Done()
		txt, err := ctx.run([]string{"ps", "-axo", "pid=,ppid=,etime="}, 15*time.Second)
		if err != nil {
			addNote(fmt.Sprintf("ps 读不到，这轮没有启动时间：%v", err))
			return
		}
		procs = ParsePS(txt)
	}()
	go func() {
		defer sysWG.Done()
		txt, err := ctx.run([]string{"lsof", "-nP", "-iTCP", "-sTCP:LISTEN", "-F", "pcn", "+c", "0"}, 20*time.Second)
		if err != nil {
			addNote(fmt.Sprintf("lsof 读不到，端口资源这轮不判 gone：%v", err))
			return
		}
		listeners = ParseLsofListen(txt)
		listenersOK = true
	}()

	// Run registered loopback HTTP health checks concurrently with system commands.
	for key, entry := range reg.Entries {
		if entry.Health == "" {
			continue
		}
		sysWG.Add(1)
		go func(k string, e ServiceEntry) {
			defer sysWG.Done()
			res := c.probeHealth(ctx.context(), e.Health, e.Expect, time.Duration(e.Timeout*float64(time.Second)))
			healthMu.Lock()
			healthResults[k] = res
			healthMu.Unlock()
		}(key, entry)
	}
	sysWG.Wait()

	scopes := []string{}
	jobPIDs := map[int]string{}
	if jobsOK {
		jobPIDs = c.collectLaunchd(ctx, jobs, plists, procs, listeners, listenersOK, reg, healthResults, &out)
		scopes = append(scopes, "service:launchd:")
	}
	if listenersOK {
		c.collectPorts(ctx, listeners, plists, procs, jobPIDs, reg, healthResults, &out)
		scopes = append(scopes, "service:port:")
	}
	out.Scopes = scopes
	return out, nil
}

func (c *ServicesCollector) collectLaunchd(
	ctx CollectContext,
	jobs []LaunchdJob,
	allPlists map[string]LaunchdPlist,
	procs map[int]procInfo,
	listeners []TCPListener,
	listenersOK bool,
	reg *ServicesRegistry,
	health map[string]map[string]any,
	out *Collection,
) map[int]string {
	now := ctx.now()
	loaded := map[string]LaunchdJob{}
	for _, j := range jobs {
		_, isReg := reg.Entries[j.Label]
		if !MatchesIgnore(j.Label, reg.Ignore) || isReg {
			loaded[j.Label] = j
		}
	}
	userPlists := map[string]LaunchdPlist{}
	for label, pl := range allPlists {
		_, isReg := reg.Entries[label]
		if !MatchesIgnore(label, reg.Ignore) || isReg {
			userPlists[label] = pl
		}
	}
	registered := map[string]bool{}
	for key := range reg.Entries {
		if !strings.HasPrefix(key, "port:") {
			registered[key] = true
		}
	}

	listening := map[int][]TCPListener{}
	jobPIDs := map[int]string{}
	for _, j := range loaded {
		if j.PID != nil {
			jobPIDs[*j.PID] = j.Label
		}
	}
	portsOf := map[string]map[int]bool{}
	for _, item := range listeners {
		listening[item.Port] = append(listening[item.Port], item)
		if owner := findOwnerLabel(item.PID, jobPIDs, procs); owner != "" {
			if portsOf[owner] == nil {
				portsOf[owner] = map[int]bool{}
			}
			portsOf[owner][item.Port] = true
		}
	}

	labelSet := map[string]bool{}
	for k := range loaded {
		labelSet[k] = true
	}
	for k := range userPlists {
		labelSet[k] = true
	}
	for k := range registered {
		labelSet[k] = true
	}
	labels := make([]string, 0, len(labelSet))
	for k := range labelSet {
		labels = append(labels, k)
	}
	sort.Strings(labels)

	// Fetch `launchctl print` for loaded labels with bounded concurrency (8 workers).
	type printInfo struct {
		runs      *int
		plistPath string
	}
	printed := make(map[string]printInfo, len(loaded))
	var printMu sync.Mutex
	var printWG sync.WaitGroup
	sem := make(chan struct{}, 8)
	uid := c.uid()
	for _, label := range labels {
		if _, ok := loaded[label]; !ok {
			continue
		}
		if !planeStore.IsValidID("service:launchd:" + label) {
			continue
		}
		printWG.Add(1)
		sem <- struct{}{}
		go func(lbl string) {
			defer func() {
				<-sem
				printWG.Done()
			}()
			txt, err := ctx.run([]string{"launchctl", "print", fmt.Sprintf("gui/%d/%s", uid, lbl)}, 5*time.Second)
			if err != nil {
				return
			}
			runs, pPath := ParseLaunchctlPrint(txt)
			printMu.Lock()
			printed[lbl] = printInfo{runs: runs, plistPath: pPath}
			printMu.Unlock()
		}(label)
	}
	printWG.Wait()

	skipped := 0
	for _, label := range labels {
		rid := "service:launchd:" + label
		if !planeStore.IsValidID(rid) {
			skipped++
			continue
		}
		var jobPtr *LaunchdJob
		if j, ok := loaded[label]; ok {
			jj := j
			jobPtr = &jj
		}
		var plistPtr *LaunchdPlist
		if pl, ok := userPlists[label]; ok {
			pp := pl
			plistPtr = &pp
		}
		var runs *int
		if pi, ok := printed[label]; ok {
			runs = pi.runs
			if plistPtr == nil && strings.HasSuffix(pi.plistPath, ".plist") {
				plistPtr = readPlistFile(ctx, pi.plistPath)
			}
		}

		var entryPtr *ServiceEntry
		if e, ok := reg.Entries[label]; ok {
			ee := e
			entryPtr = &ee
		}
		mode := "ondemand"
		if plistPtr != nil {
			mode = plistPtr.Mode()
		}
		_, isUserAgent := allPlists[label]
		group := serviceGroupOf(label, reg, isUserAgent)
		status := JobStatus(jobPtr, mode, registered[label])

		var pid *int
		var lastExit *int
		if jobPtr != nil {
			pid = jobPtr.PID
			lastExit = jobPtr.LastExit
		}
		var started any
		if pid != nil {
			if pi, ok := procs[*pid]; ok && pi.etime != nil {
				started = now - int64(*pi.etime)
			}
		}
		var portOK any
		if entryPtr != nil && entryPtr.Port != nil && listenersOK {
			_, ok := listening[*entryPtr.Port]
			portOK = ok
		}
		probeRes := health[label]
		if status == "up" {
			portBad := false
			if b, ok := portOK.(bool); ok && !b {
				portBad = true
			}
			healthBad := false
			if probeRes != nil {
				if okVal, _ := mapBool(probeRes, "ok"); !okVal {
					healthBad = true
				}
			}
			if portBad || healthBad {
				status = "degraded"
			}
		}

		alert := shouldAlert(entryPtr, group)
		attrs := map[string]any{
			"manager":    "launchd",
			"label":      label,
			"group":      group,
			"mode":       mode,
			"registered": entryPtr != nil,
			"loaded":     jobPtr != nil,
			"alert":      alert,
		}
		if plistPtr != nil {
			logs := plistPtr.Logs
			if logs == nil {
				logs = []string{}
			}
			attrs["plist"] = plistPtr.Path
			attrs["logs"] = logs
			attrs["command"] = truncateStr(core.Redact(strings.Join(plistPtr.Program, " ")), 400)
			attrs["start_interval"] = derefIntOrNil(plistPtr.StartInterval)
			attrs["disabled"] = plistPtr.Disabled
		}
		if entryPtr != nil {
			var hVal any
			if entryPtr.Health != "" {
				hVal = entryPtr.Health
			}
			attrs["about"] = entryPtr.About
			attrs["repo"] = entryPtr.Repo
			attrs["port"] = derefIntOrNil(entryPtr.Port)
			attrs["health"] = hVal
		}
		name := label
		if entryPtr != nil && entryPtr.About != "" {
			name = entryPtr.About
		}
		out.Resources = append(out.Resources, planeStore.Resource{
			ID:     rid,
			Kind:   "service",
			Name:   name,
			Source: c.Name(),
			Attrs:  attrs,
		})

		portsList := make([]int, 0, len(portsOf[label]))
		for p := range portsOf[label] {
			portsList = append(portsList, p)
		}
		sort.Ints(portsList)

		var expectedPort any
		if entryPtr != nil && entryPtr.Port != nil {
			expectedPort = *entryPtr.Port
		}
		var healthVal any
		if probeRes != nil {
			healthVal = probeRes
		}
		detail := map[string]any{
			"pid":           derefIntOrNil(pid),
			"last_exit":     derefIntOrNil(lastExit),
			"mode":          mode,
			"loaded":        jobPtr != nil,
			"alert":         alert,
			"group":         group,
			"runs":          derefIntOrNil(runs),
			"started":       started,
			"ports":         portsList,
			"port_ok":       portOK,
			"expected_port": expectedPort,
			"health":        healthVal,
		}
		var val *float64
		var unit *string
		if probeRes != nil {
			if ms, ok := mapFloat(probeRes, "ms"); ok {
				val = &ms
				u := "ms"
				unit = &u
			}
		}
		out.Signals = append(out.Signals, planeStore.Signal{
			ResourceID: rid,
			TS:         now,
			Status:     status,
			Value:      val,
			Unit:       unit,
			Detail:     detail,
		})
	}
	if skipped > 0 {
		out.Notes = append(out.Notes, fmt.Sprintf("%d 个 label 不能做资源 id，跳过", skipped))
	}
	return jobPIDs
}

func (c *ServicesCollector) collectPorts(
	ctx CollectContext,
	listeners []TCPListener,
	allPlists map[string]LaunchdPlist,
	procs map[int]procInfo,
	jobPIDs map[int]string,
	reg *ServicesRegistry,
	health map[string]map[string]any,
	out *Collection,
) {
	now := ctx.now()
	byPort := map[int][]TCPListener{}
	for _, item := range listeners {
		byPort[item.Port] = append(byPort[item.Port], item)
	}
	regPorts := map[int]ServiceEntry{}
	for _, e := range reg.Entries {
		if bp := e.BarePort(); bp != nil {
			regPorts[*bp] = e
		}
	}
	portSet := map[int]bool{}
	for p := range byPort {
		portSet[p] = true
	}
	for p := range regPorts {
		portSet[p] = true
	}
	ports := make([]int, 0, len(portSet))
	for p := range portSet {
		ports = append(ports, p)
	}
	sort.Ints(ports)

	for _, port := range ports {
		rid, err := planeStore.MakeID("service", "port", strconv.Itoa(port))
		if err != nil {
			continue
		}
		key := fmt.Sprintf("port:%d", port)
		var entryPtr *ServiceEntry
		if e, ok := regPorts[port]; ok {
			ee := e
			entryPtr = &ee
		}
		items := byPort[port]
		cmdSet := map[string]bool{}
		addrSet := map[string]bool{}
		pidSet := map[int]bool{}
		owner := ""
		for _, it := range items {
			if it.Command != "" {
				cmdSet[it.Command] = true
			}
			if it.Address != "" {
				addrSet[it.Address] = true
			}
			pidSet[it.PID] = true
			if owner == "" {
				owner = findOwnerLabel(it.PID, jobPIDs, procs)
			}
		}
		commands := sortedKeys(cmdSet)
		addresses := sortedKeys(addrSet)
		pids := make([]int, 0, len(pidSet))
		for p := range pidSet {
			pids = append(pids, p)
		}
		sort.Ints(pids)

		allLoopback := true
		for _, a := range addresses {
			if !isLoopbackAddr(a) {
				allLoopback = false
				break
			}
		}
		exposed := len(items) > 0 && !allLoopback
		inferred := false
		group := "system"
		if entryPtr != nil && entryPtr.Group != "" {
			group = entryPtr.Group
		} else if owner != "" {
			_, isUser := allPlists[owner]
			group = serviceGroupOf(owner, reg, isUser)
		} else if len(reg.MineCommands) > 0 && matchesAnyPrefix(commands, reg.MineCommands) && (exposed || port < EphemeralPortStart) {
			group = "mine"
			inferred = true
		}

		exposedOK := reg.ExposedOK[key] || (owner != "" && reg.ExposedOK[owner])
		alert := entryPtr != nil && group == "mine"
		if entryPtr != nil && entryPtr.Alert != nil {
			alert = *entryPtr.Alert
		}

		name := fmt.Sprintf("%s :%d", strings.Join(commands, "/"), port)
		if len(commands) == 0 {
			name = fmt.Sprintf("? :%d", port)
		}
		if entryPtr != nil && entryPtr.About != "" {
			name = entryPtr.About
		}
		var ownerVal any
		if owner != "" {
			ownerVal = owner
		}
		attrs := map[string]any{
			"manager":    "port",
			"port":       port,
			"commands":   commands,
			"addresses":  addresses,
			"exposed":    exposed,
			"owner":      ownerVal,
			"group":      group,
			"inferred":   inferred,
			"registered": entryPtr != nil,
			"alert":      alert,
			"listening":  len(items) > 0,
		}
		if entryPtr != nil {
			var hVal any
			if entryPtr.Health != "" {
				hVal = entryPtr.Health
			}
			attrs["about"] = entryPtr.About
			attrs["repo"] = entryPtr.Repo
			attrs["health"] = hVal
		}
		out.Resources = append(out.Resources, planeStore.Resource{
			ID:     rid,
			Kind:   "service",
			Name:   name,
			Source: c.Name(),
			Attrs:  attrs,
		})

		probeRes := health[key]
		status := "down"
		if len(items) > 0 {
			status = "up"
		}
		if status == "up" && probeRes != nil {
			if okVal, _ := mapBool(probeRes, "ok"); !okVal {
				status = "degraded"
			}
		}
		var started any
		if len(pids) > 0 {
			if pi, ok := procs[pids[0]]; ok && pi.etime != nil {
				started = now - int64(*pi.etime)
			}
		}
		var healthVal any
		if probeRes != nil {
			healthVal = probeRes
		}
		detail := map[string]any{
			"pids":       pids,
			"exposed":    exposed,
			"exposed_ok": exposedOK,
			"group":      group,
			"owner":      ownerVal,
			"alert":      alert,
			"health":     healthVal,
			"started":    started,
			"addresses":  addresses,
		}
		if len(items) == 0 {
			detail["reason"] = "port_missing"
		}
		var val *float64
		var unit *string
		if probeRes != nil {
			if ms, ok := mapFloat(probeRes, "ms"); ok {
				val = &ms
				u := "ms"
				unit = &u
			}
		}
		out.Signals = append(out.Signals, planeStore.Signal{
			ResourceID: rid,
			TS:         now,
			Status:     status,
			Value:      val,
			Unit:       unit,
			Detail:     detail,
		})
	}
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func matchesAnyPrefix(values, prefixes []string) bool {
	for _, v := range values {
		for _, p := range prefixes {
			if p != "" && strings.HasPrefix(v, p) {
				return true
			}
		}
	}
	return false
}

// ── Service rules ─────────────────────────────────────────────────────────────

func serviceAlerting(s planeStore.Signal) bool {
	b, ok := mapBool(s.Detail, "alert")
	return !ok || b
}

func alertOffVerdict(last planeStore.Signal) *Verdict {
	return &Verdict{
		Firing:   false,
		Summary:  "不再告警",
		Evidence: map[string]any{"ts": last.TS, "reason": "alert_off"},
	}
}

func serviceDownSummary(last planeStore.Signal, count int) (string, string) {
	d := last.Detail
	if mapString(d, "reason") == "port_missing" {
		return "critical", fmt.Sprintf("登记的端口连续 %d 次没在监听", count)
	}
	if loaded, ok := mapBool(d, "loaded"); ok && !loaded {
		return "critical", fmt.Sprintf("登记了，但连续 %d 次没加载到 launchd", count)
	}
	if mapString(d, "reason") == "heartbeat_stale" {
		return "critical", fmt.Sprintf("进程在，但心跳连续 %d 次超过 %v 秒没更新", count, d["heartbeat_max_s"])
	}
	mode, hasMode := d["mode"]
	if !hasMode || mode == "keepalive" {
		return "critical", fmt.Sprintf("连续 %d 次检查都没在运行（退出码 %v）", count, d["last_exit"])
	}
	return "warning", fmt.Sprintf("上次运行失败（退出码 %v），连续 %d 次检查都是这样", d["last_exit"], count)
}

func ruleServiceDown(history []planeStore.Signal) *Verdict {
	if len(history) == 0 {
		return nil
	}
	last := history[len(history)-1]
	if !serviceAlerting(last) {
		return alertOffVerdict(last)
	}
	if last.Status == "up" || last.Status == "degraded" {
		return &Verdict{Firing: false, Summary: "恢复运行", Evidence: map[string]any{"ts": last.TS}}
	}
	if len(history) >= 2 && history[len(history)-1].Status == "down" && history[len(history)-2].Status == "down" {
		sev, summary := serviceDownSummary(last, len(history))
		exits := []any{nil, nil}
		if history[len(history)-2].Detail != nil {
			exits[0] = history[len(history)-2].Detail["last_exit"]
		}
		if last.Detail != nil {
			exits[1] = last.Detail["last_exit"]
		}
		ev := map[string]any{
			"since":     history[len(history)-2].TS,
			"ts":        last.TS,
			"last_exit": exits,
		}
		for _, k := range []string{"mode", "reason", "loaded"} {
			if v, ok := last.Detail[k]; ok {
				ev[k] = v
			}
		}
		return &Verdict{Firing: true, Severity: sev, Summary: summary, Evidence: ev}
	}
	return nil
}

func ruleServicePortMissing(history []planeStore.Signal) *Verdict {
	if len(history) == 0 {
		return nil
	}
	last := history[len(history)-1]
	if !serviceAlerting(last) {
		return alertOffVerdict(last)
	}
	portOK, hasPortOK := mapBool(last.Detail, "port_ok")
	if !hasPortOK || last.Status == "down" {
		return nil
	}
	port := last.Detail["expected_port"]
	if portOK {
		return &Verdict{Firing: false, Summary: fmt.Sprintf("端口 %v 恢复监听", port), Evidence: map[string]any{"ts": last.TS}}
	}
	if len(history) >= 2 {
		prevOK, hasPrev := mapBool(history[len(history)-2].Detail, "port_ok")
		if hasPrev && !prevOK {
			return &Verdict{
				Firing:   true,
				Severity: "critical",
				Summary:  fmt.Sprintf("进程在，但端口 %v 连续 2 次没在监听", port),
				Evidence: map[string]any{"since": history[len(history)-2].TS, "ts": last.TS, "port": port},
			}
		}
	}
	return nil
}

func ruleServiceHealth(history []planeStore.Signal) *Verdict {
	if len(history) == 0 {
		return nil
	}
	last := history[len(history)-1]
	if !serviceAlerting(last) {
		return alertOffVerdict(last)
	}
	h, _ := last.Detail["health"].(map[string]any)
	if h == nil || last.Status == "down" {
		return nil
	}
	if okVal, _ := mapBool(h, "ok"); okVal {
		return &Verdict{
			Firing:   false,
			Summary:  fmt.Sprintf("健康检查恢复（HTTP %v）", h["code"]),
			Evidence: map[string]any{"ts": last.TS, "code": h["code"], "ms": h["ms"]},
		}
	}
	if len(history) >= 2 {
		prevSig := history[len(history)-2]
		prevH, _ := prevSig.Detail["health"].(map[string]any)
		if prevH != nil && prevSig.Status != "down" {
			if prevOK, _ := mapBool(prevH, "ok"); !prevOK {
				code, _ := mapInt(h, "code")
				why := "连不上"
				if code > 0 {
					why = fmt.Sprintf("HTTP %d", code)
				}
				return &Verdict{
					Firing:   true,
					Severity: "critical",
					Summary:  fmt.Sprintf("健康检查连续 2 次失败（%s）", why),
					Evidence: map[string]any{
						"since": prevSig.TS,
						"ts":    last.TS,
						"url":   h["url"],
						"codes": []any{prevH["code"], h["code"]},
					},
				}
			}
		}
	}
	return nil
}

func exitsBetween(a, b planeStore.Signal) int {
	if ra, ok := mapBool(a.Detail, "reachable"); ok && !ra {
		return 0
	}
	if rb, ok := mapBool(b.Detail, "reachable"); ok && !rb {
		return 0
	}
	ra, okA := mapInt(a.Detail, "runs")
	rb, okB := mapInt(b.Detail, "runs")
	if okA && okB {
		if rb > ra {
			return rb - ra
		}
		return 0
	}
	pa, hasPA := mapInt(a.Detail, "pid")
	pb, hasPB := mapInt(b.Detail, "pid")
	if hasPA && (!hasPB || pa != pb) {
		return 1
	}
	return 0
}

func ruleServiceFlapping(history []planeStore.Signal) *Verdict {
	if len(history) == 0 {
		return nil
	}
	last := history[len(history)-1]
	if !serviceAlerting(last) {
		return alertOffVerdict(last)
	}
	if mapString(last.Detail, "mode") != "keepalive" {
		return nil
	}
	var recent []planeStore.Signal
	for _, s := range history {
		if s.TS >= last.TS-FlapWindowS {
			recent = append(recent, s)
		}
	}
	exits := 0
	for i := 1; i < len(recent); i++ {
		exits += exitsBetween(recent[i-1], recent[i])
	}
	if exits >= FlapExitThreshold {
		mins := (last.TS - recent[0].TS) / 60
		if mins < 1 {
			mins = 1
		}
		return &Verdict{
			Firing:   true,
			Severity: "warning",
			Summary:  fmt.Sprintf("%d 分钟内退出 %d 次，在反复重启", mins, exits),
			Evidence: map[string]any{
				"since":     recent[0].TS,
				"ts":        last.TS,
				"exits":     exits,
				"runs":      last.Detail["runs"],
				"last_exit": last.Detail["last_exit"],
			},
		}
	}
	if exits == 0 && len(recent) >= 2 && last.TS-recent[0].TS >= FlapWindowS/2 {
		return &Verdict{
			Firing:   false,
			Summary:  "不再反复重启",
			Evidence: map[string]any{"ts": last.TS, "since": recent[0].TS},
		}
	}
	return nil
}

func ruleServiceExposed(history []planeStore.Signal) *Verdict {
	if len(history) == 0 {
		return nil
	}
	last := history[len(history)-1]
	exposed, hasExposed := mapBool(last.Detail, "exposed")
	if !hasExposed {
		return nil
	}
	exposedOK, _ := mapBool(last.Detail, "exposed_ok")
	if exposed && mapString(last.Detail, "group") == "mine" && !exposedOK {
		var nonLoop []string
		for _, a := range toStringList(last.Detail["addresses"]) {
			if !isLoopbackAddr(a) {
				nonLoop = append(nonLoop, a)
			}
		}
		where := "回环以外"
		if len(nonLoop) > 0 {
			where = strings.Join(nonLoop, "、")
		}
		return &Verdict{
			Firing:   true,
			Severity: "warning",
			Summary:  fmt.Sprintf("监听在 %s，局域网里的其他机器也能连上", where),
			Evidence: map[string]any{
				"ts":        last.TS,
				"addresses": last.Detail["addresses"],
				"owner":     last.Detail["owner"],
			},
		}
	}
	summary := "已在配置里忽略"
	if !exposed {
		summary = "只监听本机了"
	}
	return &Verdict{
		Firing:   false,
		Summary:  summary,
		Evidence: map[string]any{"ts": last.TS},
	}
}

func init() {
	RegisterCollector(&ServicesCollector{})
	RegisterRule(Rule{Kind: "service", Name: "service.down", Window: 2, Fn: ruleServiceDown})
	RegisterRule(Rule{Kind: "service", Name: "service.port_missing", Window: 2, Fn: ruleServicePortMissing})
	RegisterRule(Rule{Kind: "service", Name: "service.health", Window: 2, Fn: ruleServiceHealth})
	RegisterRule(Rule{Kind: "service", Name: "service.flapping", Window: 12, Fn: ruleServiceFlapping})
	RegisterRule(Rule{Kind: "service", Name: "service.exposed", Window: 1, Fn: ruleServiceExposed})
}
