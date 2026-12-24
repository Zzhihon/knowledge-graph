package plane

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	planeStore "github.com/Zzhihon/knowledge-graph/go/internal/store/plane"
)

const (
	DefaultEgressTraceURL = "https://www.cloudflare.com/cdn-cgi/trace"
	EgressUserAgent       = "kg-plane-egress/1"
	EgressOutageRule      = "egress.outage"
	EgressIdentityRule    = "egress.identity"
	EgressPurityRule      = "egress.purity"
	EgressProbeKind       = "probe"
	EgressPurityKind      = "purity"
	EgressRuleWindow      = 120
	EgressGapFactor       = 2.5
	EgressMinFailures     = 2
	EgressMinDownS        = 180
	EgressEvidenceLimit   = 30
	DefaultProfileURL     = "http://ip-api.com/json/{ip}?fields=status,message,country,countryCode,regionName,city,timezone,isp,org,as,proxy,hosting,query"
	DefaultProfileTTLS    = 86400
	DefaultDNSLeakBase    = "bash.ws"
	FaultProxyProcess     = "proxy_process"
	FaultProxyAPI         = "proxy_api"
	FaultUpstream         = "upstream"
	FaultIdentityMismatch = "identity_mismatch"
	FaultTarget           = "target"
	maxProbeBodyBytes     = 1 << 20
)

var egressFaultLabels = map[string]string{
	FaultProxyProcess:     "本地代理进程不在，端口连不上",
	FaultProxyAPI:         "代理内核控制接口异常，流量可能仍通",
	FaultUpstream:         "上游不通，代理在、出去的那段断了",
	FaultIdentityMismatch: "出口身份与期望不符",
	FaultTarget:           "目标服务不可达",
}

var curlRCMap = map[int][2]string{
	5:  {"local_port", "代理地址解析失败（配置错误）"},
	7:  {"local_port", "连不上本地代理端口"},
	6:  {"identity", "代理侧解析目标域名失败"},
	28: {"identity", "超时"},
	35: {"identity", "经代理的 TLS 握手失败"},
	51: {"identity", "证书与域名不符（可能被劫持）"},
	52: {"identity", "代理返回空响应"},
	55: {"identity", "发送失败"},
	56: {"identity", "接收失败（代理拒绝 CONNECT 或上游断开）"},
	60: {"identity", "证书不受信任（可能被劫持）"},
	97: {"identity", "代理握手失败"},
}

var tcpErrorLabels = map[string]string{
	"ECONNREFUSED": "端口没有进程监听",
	"ETIMEDOUT":    "连接超时（进程挂起或被拦截）",
	"EHOSTUNREACH": "本机回环不可达",
	"ECONNRESET":   "连接被重置",
}

var (
	waketimeRE = regexp.MustCompile(`sec\s*=\s*(\d+)`)
	pmsetRE    = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2} [+-]\d{4})\s+(Sleep|Wake|DarkWake)\s`)
	purityList = []string{"ip_profile", "dns_leak", "direct_leak", "locale"}
)

// ── Egress config ─────────────────────────────────────────────────────────────

type EgressControllerSpec struct {
	URL        string
	Group      string
	SecretEnv  string
	SecretFile string
}

func (c *EgressControllerSpec) Secret() string {
	if c == nil {
		return ""
	}
	if c.SecretEnv != "" {
		if v := os.Getenv(c.SecretEnv); v != "" {
			return v
		}
	}
	if c.SecretFile != "" {
		raw, err := os.ReadFile(core.ExpandUser(c.SecretFile))
		if err == nil {
			return strings.TrimSpace(string(raw))
		}
	}
	return ""
}

type EgressLineSpec struct {
	Name          string
	Proxy         string
	TraceURL      string
	ExpectIPs     []string
	ExpectCountry string
	TargetHosts   []string
	Controller    *EgressControllerSpec
}

func (l EgressLineSpec) ProxyHostPort() (string, int) {
	raw := strings.TrimSpace(l.Proxy)
	if raw == "" {
		return "127.0.0.1", 80
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "127.0.0.1", 80
	}
	host := u.Hostname()
	if host == "" {
		host = "127.0.0.1"
	}
	if p := u.Port(); p != "" {
		if n, err := strconv.Atoi(p); err == nil {
			return host, n
		}
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return host, 443
	case "socks5", "socks5h":
		return host, 1080
	default:
		return host, 80
	}
}

type EgressPuritySpec struct {
	Enabled             bool
	EveryS              int
	ProfileURL          string
	ProfileTTLS         int
	DNSLeak             bool
	DNSLeakBase         string
	DirectLeakProcesses []string
}

type EgressSpec struct {
	Lines              []EgressLineSpec
	IntervalS          int
	AvailabilityTarget float64
	RecheckDelayS      int
	WakeGraceS         int
	PMSet              bool
	Purity             EgressPuritySpec
	ConfigPath         string
}

func (c *EgressSpec) CachePath() string {
	if c == nil || c.ConfigPath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(c.ConfigPath), "egress-cache.json")
}

func parseStringOrList(v any) []string {
	if v == nil {
		return nil
	}
	switch x := v.(type) {
	case string:
		parts := strings.Split(x, ",")
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			if s := strings.TrimSpace(p); s != "" {
				out = append(out, s)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			if item == nil {
				continue
			}
			if s := strings.TrimSpace(fmt.Sprint(item)); s != "" {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return append([]string(nil), x...)
	default:
		return nil
	}
}

// LoadEgressSpec loads `<vault>/.kg/plane/egress.yaml` (or KG_EGRESS_CONFIG).
// Returns (nil, nil) if the config file does not exist.
func LoadEgressSpec(vault string) (*EgressSpec, error) {
	var cfgPath string
	if env := strings.TrimSpace(os.Getenv("KG_EGRESS_CONFIG")); env != "" {
		cfgPath = core.ExpandUser(env)
	} else if vault != "" {
		cfgPath = core.VaultPaths(vault).EgressConfig
	} else {
		return nil, nil
	}
	rawBytes, err := os.ReadFile(cfgPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var raw map[string]any
	if len(strings.TrimSpace(string(rawBytes))) > 0 {
		if err := yaml.Unmarshal(rawBytes, &raw); err != nil {
			return nil, fmt.Errorf("parse egress.yaml: %w", err)
		}
	}
	return ParseEgressSpec(raw, cfgPath), nil
}

// ParseEgressSpec builds an EgressSpec from parsed YAML data with Python parity defaults.
func ParseEgressSpec(raw map[string]any, configPath string) *EgressSpec {
	spec := &EgressSpec{
		IntervalS:          60,
		AvailabilityTarget: 0.995,
		RecheckDelayS:      75,
		WakeGraceS:         120,
		Purity: EgressPuritySpec{
			Enabled:     true,
			EveryS:      3600,
			ProfileURL:  DefaultProfileURL,
			ProfileTTLS: DefaultProfileTTLS,
			DNSLeak:     true,
			DNSLeakBase: DefaultDNSLeakBase,
		},
		ConfigPath: configPath,
	}
	if raw == nil {
		return spec
	}
	if v, ok := mapInt(raw, "interval_s"); ok && v > 0 {
		spec.IntervalS = v
	}
	if v, ok := mapFloat(raw, "availability_target"); ok && v > 0 {
		spec.AvailabilityTarget = v
	}
	if v, ok := mapInt(raw, "recheck_delay_s"); ok && v >= 0 {
		spec.RecheckDelayS = v
	}
	if v, ok := mapInt(raw, "wake_grace_s"); ok && v >= 0 {
		spec.WakeGraceS = v
	}
	if v, ok := mapBool(raw, "pmset"); ok {
		spec.PMSet = v
	}

	if rawLines, ok := raw["lines"].([]any); ok {
		for _, itemAny := range rawLines {
			item, ok := itemAny.(map[string]any)
			if !ok {
				continue
			}
			name := strings.TrimSpace(fmt.Sprint(item["name"]))
			if name == "" || name == "<nil>" {
				continue
			}
			line := EgressLineSpec{
				Name:          name,
				Proxy:         strings.TrimSpace(mapString(item, "proxy")),
				TraceURL:      strings.TrimSpace(mapString(item, "trace_url")),
				ExpectIPs:     parseStringOrList(item["expect_ips"]),
				ExpectCountry: strings.TrimSpace(mapString(item, "expect_country")),
				TargetHosts:   parseStringOrList(item["target_hosts"]),
			}
			if line.TraceURL == "" {
				line.TraceURL = DefaultEgressTraceURL
			}
			if envName := strings.TrimSpace(mapString(item, "expect_ips_env")); envName != "" {
				line.ExpectIPs = append(line.ExpectIPs, parseStringOrList(os.Getenv(envName))...)
			}
			if ctlRaw, ok := item["controller"].(map[string]any); ok {
				if u := strings.TrimRight(strings.TrimSpace(mapString(ctlRaw, "url")), "/"); u != "" {
					grp := strings.TrimSpace(mapString(ctlRaw, "group"))
					if grp == "" {
						grp = "GLOBAL"
					}
					line.Controller = &EgressControllerSpec{
						URL:        u,
						Group:      grp,
						SecretEnv:  strings.TrimSpace(mapString(ctlRaw, "secret_env")),
						SecretFile: strings.TrimSpace(mapString(ctlRaw, "secret_file")),
					}
				}
			}
			spec.Lines = append(spec.Lines, line)
		}
	}

	if pRaw, ok := raw["purity"].(map[string]any); ok {
		if v, ok := mapBool(pRaw, "enabled"); ok {
			spec.Purity.Enabled = v
		}
		if v, ok := mapInt(pRaw, "every_s"); ok && v > 0 {
			spec.Purity.EveryS = v
		}
		if s := strings.TrimSpace(mapString(pRaw, "profile_url")); s != "" {
			spec.Purity.ProfileURL = s
		}
		if v, ok := mapInt(pRaw, "profile_ttl_s"); ok && v > 0 {
			spec.Purity.ProfileTTLS = v
		}
		if v, ok := mapBool(pRaw, "dns_leak"); ok {
			spec.Purity.DNSLeak = v
		}
		if s := strings.TrimSpace(mapString(pRaw, "dns_leak_base")); s != "" {
			spec.Purity.DNSLeakBase = s
		}
		if dlRaw, ok := pRaw["direct_leak"].(map[string]any); ok {
			spec.Purity.DirectLeakProcesses = parseStringOrList(dlRaw["processes"])
		}
	}
	return spec
}

// ── Segment / Observation / Classification model ──────────────────────────────

type SegmentResult struct {
	Segment   string
	Status    string
	Reason    string
	LatencyMS *int
	Detail    map[string]any
}

type Observation struct {
	TS       int64
	Segments []SegmentResult
	Line     string
	ExitIP   string
	IPOK     *bool
	CurlRC   *int
	TLSMS    *int
	TotalMS  *int
}

func (o Observation) Segment(name string) *SegmentResult {
	for i := range o.Segments {
		if o.Segments[i].Segment == name {
			return &o.Segments[i]
		}
	}
	return nil
}

type EgressVerdict struct {
	Status string
	Fault  string
	Reason string
}

type PowerEvent struct {
	TS   int64
	Kind string // sleep | wake | darkwake
}

type ClassifiedProbe struct {
	Obs       Observation
	Status    string
	Fault     string
	Reason    string
	GapS      *int64
	PostWake  bool
	WakeStart bool
	Promoted  bool
}

type EgressOutageIncident struct {
	Key       string
	Rule      string
	Line      string
	Severity  string
	StartedAt int64
	OpenedAt  int64
	ClosedAt  *int64
	Summary   string
	Evidence  []map[string]any
}

func ClassifyCurlRC(rc int, segment string) SegmentResult {
	if segment == "" {
		segment = "identity"
	}
	if rc == 0 {
		return SegmentResult{Segment: segment, Status: "up"}
	}
	failed := segment
	reason := fmt.Sprintf("curl 退出码 %d", rc)
	if entry, ok := curlRCMap[rc]; ok {
		failed = entry[0]
		reason = entry[1]
	}
	if failed != "local_port" {
		failed = segment
	}
	return SegmentResult{
		Segment: failed,
		Status:  "down",
		Reason:  reason,
		Detail:  map[string]any{"curl_rc": rc},
	}
}

func ClassifyTCP(ok bool, errName string, latencyMS *int) SegmentResult {
	if ok {
		return SegmentResult{Segment: "local_port", Status: "up", LatencyMS: latencyMS}
	}
	upper := strings.ToUpper(strings.TrimSpace(errName))
	reason, found := tcpErrorLabels[upper]
	if !found {
		if errName != "" {
			reason = "连接失败 " + errName
		} else {
			reason = "连接失败"
		}
	}
	var errVal any
	if upper != "" {
		errVal = upper
	}
	return SegmentResult{
		Segment: "local_port",
		Status:  "down",
		Reason:  reason,
		Detail:  map[string]any{"error": errVal},
	}
}

func ClassifyProxyAPI(httpCode *int, node string, latencyMS *int) SegmentResult {
	var nodeVal any
	if node != "" {
		nodeVal = node
	}
	var codeVal any
	if httpCode != nil {
		codeVal = *httpCode
	}
	detail := map[string]any{"http_code": codeVal, "node": nodeVal}
	if httpCode == nil {
		return SegmentResult{
			Segment:   "proxy_api",
			Status:    "degraded",
			Reason:    "控制接口无响应",
			LatencyMS: latencyMS,
			Detail:    detail,
		}
	}
	if *httpCode >= 200 && *httpCode < 300 {
		return SegmentResult{
			Segment:   "proxy_api",
			Status:    "up",
			LatencyMS: latencyMS,
			Detail:    detail,
		}
	}
	return SegmentResult{
		Segment:   "proxy_api",
		Status:    "degraded",
		Reason:    fmt.Sprintf("控制接口返回 %d", *httpCode),
		LatencyMS: latencyMS,
		Detail:    detail,
	}
}

func ClassifyTarget(rc int, httpCode *int, latencyMS *int) SegmentResult {
	if rc != 0 {
		return ClassifyCurlRC(rc, "target")
	}
	if httpCode == nil || *httpCode >= 500 {
		return SegmentResult{
			Segment:   "target",
			Status:    "down",
			Reason:    fmt.Sprintf("目标返回 %v", derefIntOrNil(httpCode)),
			LatencyMS: latencyMS,
			Detail:    map[string]any{"http_code": derefIntOrNil(httpCode)},
		}
	}
	return SegmentResult{
		Segment:   "target",
		Status:    "up",
		LatencyMS: latencyMS,
		Detail:    map[string]any{"http_code": *httpCode},
	}
}

func derefIntOrNil(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

func IdentityOK(obs Observation, expectedIPs []string) *bool {
	if len(expectedIPs) > 0 && obs.ExitIP != "" {
		ok := sliceContains(expectedIPs, obs.ExitIP)
		return &ok
	}
	return obs.IPOK
}

// Assess locates the first failing segment in probe order, matching kg/plane/egress.py::assess.
func Assess(obs Observation, expectedIPs []string) EgressVerdict {
	port := obs.Segment("local_port")
	api := obs.Segment("proxy_api")
	ident := obs.Segment("identity")
	target := obs.Segment("target")

	if port != nil && port.Status == "down" {
		return EgressVerdict{Status: "down", Fault: FaultProxyProcess, Reason: port.Reason}
	}
	if ident != nil && ident.Status == "down" {
		return EgressVerdict{Status: "down", Fault: FaultUpstream, Reason: ident.Reason}
	}
	if ident != nil && ident.Status == "up" {
		if ok := IdentityOK(obs, expectedIPs); ok != nil && !*ok {
			return EgressVerdict{
				Status: "down",
				Fault:  FaultIdentityMismatch,
				Reason: egressFaultLabels[FaultIdentityMismatch],
			}
		}
	}
	if target != nil && target.Status == "down" {
		return EgressVerdict{Status: "down", Fault: FaultTarget, Reason: target.Reason}
	}
	if (ident == nil || ident.Status != "up") && (target == nil || target.Status != "up") {
		return EgressVerdict{Status: "unknown", Reason: "没有数据面探测结果"}
	}
	if api != nil && api.Status != "up" {
		return EgressVerdict{Status: "degraded", Fault: FaultProxyAPI, Reason: api.Reason}
	}
	return EgressVerdict{Status: "up"}
}

func inferIntervalS(timestamps []int64, defaultS int) int {
	if defaultS <= 0 {
		defaultS = 60
	}
	var deltas []int64
	for i := 1; i < len(timestamps); i++ {
		if d := timestamps[i] - timestamps[i-1]; d > 0 {
			deltas = append(deltas, d)
		}
	}
	if len(deltas) == 0 {
		return defaultS
	}
	sort.Slice(deltas, func(i, j int) bool { return deltas[i] < deltas[j] })
	mid := len(deltas) / 2
	if len(deltas)%2 == 1 {
		return int(deltas[mid])
	}
	return int((deltas[mid-1] + deltas[mid]) / 2)
}

func wokeBetween(wakes []int64, after *int64, at int64, grace int64) bool {
	for _, w := range wakes {
		if (after == nil || w > *after) && at-w >= 0 && at-w <= grace {
			return true
		}
	}
	return false
}

// ClassifyEgress applies sleep-gap & wake-grace classification with backward promotion.
func ClassifyEgress(observations []Observation, expectedIPs []string, powerEvents []PowerEvent, intervalS int, wakeGraceS int) []ClassifiedProbe {
	if intervalS <= 0 {
		ts := make([]int64, len(observations))
		for i, o := range observations {
			ts[i] = o.TS
		}
		intervalS = inferIntervalS(ts, 60)
	}
	if wakeGraceS <= 0 {
		wakeGraceS = 120
	}
	gapLimit := EgressGapFactor * float64(intervalS)
	var wakes []int64
	for _, e := range powerEvents {
		if e.Kind == "wake" || e.Kind == "darkwake" {
			wakes = append(wakes, e.TS)
		}
	}

	out := make([]ClassifiedProbe, 0, len(observations))
	var prevTS *int64
	for _, obs := range observations {
		var gap *int64
		slept := false
		if prevTS != nil {
			g := obs.TS - *prevTS
			gap = &g
			slept = float64(g) > gapLimit
		}
		woke := wokeBetween(wakes, prevTS, obs.TS, int64(wakeGraceS))
		wakeStart := slept || woke
		inGrace := wokeBetween(wakes, nil, obs.TS, int64(wakeGraceS))
		prevPostWake := len(out) > 0 && out[len(out)-1].PostWake
		postWake := wakeStart || (prevPostWake && inGrace)

		verdict := Assess(obs, expectedIPs)
		status := verdict.Status
		if status == "down" && postWake && verdict.Fault != FaultIdentityMismatch {
			status = "asleep"
		} else if status == "down" && verdict.Fault != FaultIdentityMismatch {
			// Promote trailing asleep probes from this wake run back to down.
			for i := len(out) - 1; i >= 0 && out[i].Status == "asleep"; i-- {
				out[i].Status = "down"
				out[i].Promoted = true
				if out[i].WakeStart {
					break
				}
			}
		}
		out = append(out, ClassifiedProbe{
			Obs:       obs,
			Status:    status,
			Fault:     verdict.Fault,
			Reason:    verdict.Reason,
			GapS:      gap,
			PostWake:  postWake,
			WakeStart: wakeStart,
		})
		t := obs.TS
		prevTS = &t
	}
	return out
}

func probeEvidenceMap(c ClassifiedProbe) map[string]any {
	var fault any
	if c.Fault != "" {
		fault = c.Fault
	}
	item := map[string]any{
		"ts":     c.Obs.TS,
		"status": c.Status,
		"fault":  fault,
		"reason": c.Reason,
	}
	if c.Obs.CurlRC != nil {
		item["curl_rc"] = *c.Obs.CurlRC
	}
	if c.Promoted {
		item["promoted"] = true
	}
	return item
}

func mostCommonString(items []string) string {
	counts := map[string]int{}
	var order []string
	for _, s := range items {
		if s == "" {
			continue
		}
		if counts[s] == 0 {
			order = append(order, s)
		}
		counts[s]++
	}
	best, bestCount := "", 0
	for _, s := range order {
		if counts[s] > bestCount {
			best = s
			bestCount = counts[s]
		}
	}
	return best
}

func buildOutageSummary(streak []ClassifiedProbe) string {
	faults := make([]string, 0, len(streak))
	reasons := make([]string, 0, len(streak))
	for _, c := range streak {
		if c.Fault != "" {
			faults = append(faults, c.Fault)
		}
		if c.Reason != "" {
			reasons = append(reasons, c.Reason)
		}
	}
	label := egressFaultLabels[mostCommonString(faults)]
	if label == "" {
		label = "原因不明"
	}
	reasonPart := ""
	if r := mostCommonString(reasons); r != "" {
		reasonPart = "；" + r
	}
	return fmt.Sprintf("出口断线：%s%s；连续 %d 次探测失败", label, reasonPart, len(streak))
}

// OutageIncidents derives egress.outage incidents from classified probes.
func OutageIncidents(classified []ClassifiedProbe, intervalS int, line string) []EgressOutageIncident {
	if line == "" {
		line = "default"
	}
	type openState struct {
		startedAt int64
		openedAt  int64
		probes    []ClassifiedProbe
	}
	var (
		incidents []EgressOutageIncident
		streak    []ClassifiedProbe
		open      *openState
	)
	flush := func(closedAt *int64) {
		if open == nil {
			return
		}
		limit := len(open.probes)
		if limit > EgressEvidenceLimit {
			limit = EgressEvidenceLimit
		}
		ev := make([]map[string]any, 0, limit)
		for i := 0; i < limit; i++ {
			ev = append(ev, probeEvidenceMap(open.probes[i]))
		}
		incidents = append(incidents, EgressOutageIncident{
			Key:       fmt.Sprintf("%s:%s:%d", EgressOutageRule, line, open.startedAt),
			Rule:      EgressOutageRule,
			Line:      line,
			Severity:  "warning",
			StartedAt: open.startedAt,
			OpenedAt:  open.openedAt,
			ClosedAt:  closedAt,
			Summary:   buildOutageSummary(open.probes),
			Evidence:  ev,
		})
		open = nil
	}

	for _, c := range classified {
		if c.Fault == FaultIdentityMismatch {
			continue
		}
		if c.WakeStart {
			streak = nil
		}
		if c.Status == "down" {
			streak = append(streak, c)
			if open != nil {
				open.probes = append(open.probes, c)
			} else if !c.PostWake {
				covered := streak[len(streak)-1].Obs.TS - streak[0].Obs.TS + int64(intervalS)
				if len(streak) >= EgressMinFailures && covered >= EgressMinDownS {
					probes := make([]ClassifiedProbe, len(streak))
					copy(probes, streak)
					open = &openState{
						startedAt: streak[0].Obs.TS,
						openedAt:  c.Obs.TS,
						probes:    probes,
					}
				}
			}
		} else if c.Status == "up" || c.Status == "degraded" {
			streak = nil
			t := c.Obs.TS
			flush(&t)
		}
	}
	flush(nil)
	return incidents
}

// ── Transport (pure Go TCP + HTTP/HTTPS/SOCKS5 proxy + loopback API) ──────────

type HTTPProbeResult struct {
	RC        int
	HTTPCode  *int
	Body      string
	ConnectMS *int
	TLSMS     *int
	TotalMS   *int
}

type EgressTransport interface {
	TCP(ctx context.Context, host string, port int) (ok bool, errName string, latencyMS *int)
	ProxyHTTP(ctx context.Context, proxyURL, targetURL string, head bool, timeout time.Duration) HTTPProbeResult
	LocalGet(ctx context.Context, rawURL, secret string, timeout time.Duration) (statusCode *int, parsed any, latencyMS *int, err error)
}

type RealEgressTransport struct {
	TCPTimeout time.Duration
}

func (t RealEgressTransport) tcpTimeout() time.Duration {
	if t.TCPTimeout > 0 {
		return t.TCPTimeout
	}
	return 3 * time.Second
}

func (t RealEgressTransport) TCP(ctx context.Context, host string, port int) (bool, string, *int) {
	dialer := &net.Dialer{Timeout: t.tcpTimeout()}
	start := time.Now()
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return false, classifyDialErrno(err), nil
	}
	_ = conn.Close()
	ms := int(time.Since(start).Milliseconds())
	return true, "", &ms
}

func classifyDialErrno(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "ETIMEDOUT"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "ETIMEDOUT"
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		switch errno {
		case syscall.ECONNREFUSED:
			return "ECONNREFUSED"
		case syscall.ETIMEDOUT:
			return "ETIMEDOUT"
		case syscall.EHOSTUNREACH:
			return "EHOSTUNREACH"
		case syscall.ECONNRESET:
			return "ECONNRESET"
		}
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "connection refused"):
		return "ECONNREFUSED"
	case strings.Contains(msg, "timeout"), strings.Contains(msg, "deadline"):
		return "ETIMEDOUT"
	case strings.Contains(msg, "host is unreachable"):
		return "EHOSTUNREACH"
	case strings.Contains(msg, "reset by peer"):
		return "ECONNRESET"
	default:
		return "ERR"
	}
}

func (t RealEgressTransport) ProxyHTTP(ctx context.Context, proxyURL, targetURL string, head bool, timeout time.Duration) HTTPProbeResult {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	connTimeout := 5 * time.Second
	if timeout < connTimeout {
		connTimeout = timeout
	}

	tr, rcErr := buildProxyTransport(proxyURL, connTimeout)
	if rcErr != 0 {
		return HTTPProbeResult{RC: rcErr}
	}
	defer tr.CloseIdleConnections()

	method := http.MethodGet
	if head {
		method = http.MethodHead
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var (
		connStart, tlsStart time.Time
		connectMS, tlsMS    *int
	)
	trace := &httptrace.ClientTrace{
		ConnectStart: func(_, _ string) {
			connStart = time.Now()
		},
		ConnectDone: func(_, _ string, err error) {
			if err == nil && !connStart.IsZero() {
				ms := int(time.Since(connStart).Milliseconds())
				if ms > 0 {
					connectMS = &ms
				}
			}
		},
		TLSHandshakeStart: func() {
			tlsStart = time.Now()
		},
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			if err == nil && !tlsStart.IsZero() {
				ms := int(time.Since(tlsStart).Milliseconds())
				if ms > 0 {
					tlsMS = &ms
				}
			}
		},
	}

	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(reqCtx, trace), method, targetURL, nil)
	if err != nil {
		return HTTPProbeResult{RC: 3}
	}
	req.Header.Set("User-Agent", EgressUserAgent)

	client := &http.Client{
		Transport: tr,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	start := time.Now()
	resp, err := client.Do(req)
	total := int(time.Since(start).Milliseconds())
	if err != nil {
		return HTTPProbeResult{RC: mapHTTPErrorToCurlRC(err), TotalMS: intPtrIfPos(total)}
	}
	defer resp.Body.Close()

	var body string
	if !head {
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxProbeBodyBytes))
		if readErr != nil {
			return HTTPProbeResult{RC: mapHTTPErrorToCurlRC(readErr)}
		}
		body = string(raw)
	}
	total = int(time.Since(start).Milliseconds())
	code := resp.StatusCode
	return HTTPProbeResult{
		RC:        0,
		HTTPCode:  &code,
		Body:      body,
		ConnectMS: connectMS,
		TLSMS:     tlsMS,
		TotalMS:   intPtrIfPos(total),
	}
}

func intPtrIfPos(v int) *int {
	if v <= 0 {
		return nil
	}
	x := v
	return &x
}

func buildProxyTransport(proxyRaw string, dialTimeout time.Duration) (*http.Transport, int) {
	dialer := &net.Dialer{Timeout: dialTimeout, KeepAlive: 15 * time.Second}
	tr := &http.Transport{
		DialContext:           dialer.DialContext,
		TLSHandshakeTimeout:   dialTimeout,
		ResponseHeaderTimeout: dialTimeout * 2,
		DisableKeepAlives:     true,
		Proxy:                 nil, // NEVER fall back to HTTP_PROXY env vars
	}
	trimmed := strings.TrimSpace(proxyRaw)
	if trimmed == "" {
		return tr, 0
	}
	if !strings.Contains(trimmed, "://") {
		trimmed = "http://" + trimmed
	}
	pu, err := url.Parse(trimmed)
	if err != nil || pu.Hostname() == "" {
		return nil, 5
	}
	scheme := strings.ToLower(pu.Scheme)
	switch scheme {
	case "http", "https":
		tr.Proxy = http.ProxyURL(pu)
		return tr, 0
	case "socks5", "socks5h":
		proxyAddr := pu.Host
		if pu.Port() == "" {
			proxyAddr = net.JoinHostPort(pu.Hostname(), "1080")
		}
		var user, pass string
		if pu.User != nil {
			user = pu.User.Username()
			pass, _ = pu.User.Password()
		}
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialSOCKS5(ctx, dialer, proxyAddr, user, pass, addr)
		}
		return tr, 0
	default:
		return nil, 5
	}
}

// dialSOCKS5 implements a minimal RFC 1928 SOCKS5 TCP CONNECT client using only Go stdlib.
func dialSOCKS5(ctx context.Context, dialer *net.Dialer, proxyAddr, user, pass, targetAddr string) (net.Conn, error) {
	conn, err := dialer.DialContext(ctx, "tcp", proxyAddr)
	if err != nil {
		return nil, fmt.Errorf("socks5 dial proxy: %w", err)
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	defer func() {
		if err != nil {
			_ = conn.Close()
		}
	}()

	// Greeting: version 5, methods [0x00 (no auth)] or [0x00, 0x02 (user/pass)].
	var greeting []byte
	if user != "" {
		greeting = []byte{0x05, 0x02, 0x00, 0x02}
	} else {
		greeting = []byte{0x05, 0x01, 0x00}
	}
	if _, err = conn.Write(greeting); err != nil {
		return nil, err
	}
	resp := make([]byte, 2)
	if _, err = io.ReadFull(conn, resp); err != nil {
		return nil, err
	}
	if resp[0] != 0x05 {
		err = errors.New("socks5 invalid version")
		return nil, err
	}
	switch resp[1] {
	case 0x00:
		// no auth
	case 0x02:
		if len(user) > 255 || len(pass) > 255 {
			err = errors.New("socks5 credentials too long")
			return nil, err
		}
		authBuf := make([]byte, 0, 3+len(user)+len(pass))
		authBuf = append(authBuf, 0x01, byte(len(user)))
		authBuf = append(authBuf, user...)
		authBuf = append(authBuf, byte(len(pass)))
		authBuf = append(authBuf, pass...)
		if _, err = conn.Write(authBuf); err != nil {
			return nil, err
		}
		authResp := make([]byte, 2)
		if _, err = io.ReadFull(conn, authResp); err != nil {
			return nil, err
		}
		if authResp[1] != 0x00 {
			err = errors.New("socks5 authentication rejected")
			return nil, err
		}
	default:
		err = fmt.Errorf("socks5 unsupported auth method: %d", resp[1])
		return nil, err
	}

	host, portStr, splitErr := net.SplitHostPort(targetAddr)
	if splitErr != nil {
		err = splitErr
		return nil, err
	}
	portNum, pErr := strconv.Atoi(portStr)
	if pErr != nil || portNum < 1 || portNum > 65535 {
		err = fmt.Errorf("invalid target port %q", portStr)
		return nil, err
	}

	req := []byte{0x05, 0x01, 0x00}
	if ip, ipErr := netip.ParseAddr(host); ipErr == nil {
		if ip.Is4() {
			b4 := ip.As4()
			req = append(req, 0x01)
			req = append(req, b4[:]...)
		} else {
			b16 := ip.As16()
			req = append(req, 0x04)
			req = append(req, b16[:]...)
		}
	} else {
		if len(host) > 255 {
			err = errors.New("socks5 target host too long")
			return nil, err
		}
		req = append(req, 0x03, byte(len(host)))
		req = append(req, host...)
	}
	var portBytes [2]byte
	binary.BigEndian.PutUint16(portBytes[:], uint16(portNum))
	req = append(req, portBytes[:]...)

	if _, err = conn.Write(req); err != nil {
		return nil, err
	}
	hdr := make([]byte, 4)
	if _, err = io.ReadFull(conn, hdr); err != nil {
		return nil, err
	}
	if hdr[0] != 0x05 || hdr[1] != 0x00 {
		err = fmt.Errorf("socks5 connect failed: reply=%d", hdr[1])
		return nil, err
	}
	var skipLen int
	switch hdr[3] {
	case 0x01:
		skipLen = 4 + 2
	case 0x04:
		skipLen = 16 + 2
	case 0x03:
		lbuf := make([]byte, 1)
		if _, err = io.ReadFull(conn, lbuf); err != nil {
			return nil, err
		}
		skipLen = int(lbuf[0]) + 2
	default:
		err = fmt.Errorf("socks5 unknown address type %d", hdr[3])
		return nil, err
	}
	if _, err = io.CopyN(io.Discard, conn, int64(skipLen)); err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

func mapHTTPErrorToCurlRC(err error) int {
	if errors.Is(err, context.DeadlineExceeded) {
		return 28
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return 28
	}
	var hostErr x509.HostnameError
	if errors.As(err, &hostErr) {
		return 51
	}
	var unknownAuth x509.UnknownAuthorityError
	var certInvalid x509.CertificateInvalidError
	if errors.As(err, &unknownAuth) || errors.As(err, &certInvalid) {
		return 60
	}
	var tlsErr tls.RecordHeaderError
	if errors.As(err, &tlsErr) {
		return 35
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return 6
	}
	if errors.Is(err, io.EOF) {
		return 52
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "connection refused"):
		return 7
	case strings.Contains(msg, "socks5"):
		return 97
	case strings.Contains(msg, "tls"):
		return 35
	case strings.Contains(msg, "proxyconnect"), strings.Contains(msg, "reset"):
		return 56
	default:
		return 56
	}
}

func isLoopbackURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "127.0.0.1" || host == "localhost" || host == "::1" || strings.HasPrefix(host, "127.")
}

func (t RealEgressTransport) LocalGet(ctx context.Context, rawURL, secret string, timeout time.Duration) (*int, any, *int, error) {
	if !isLoopbackURL(rawURL) {
		return nil, nil, nil, errors.New("代理内核控制接口只能是本机回环地址")
	}
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	tr := &http.Transport{
		Proxy:             nil,
		DisableKeepAlives: true,
	}
	defer tr.CloseIdleConnections()

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, nil, nil, err
	}
	req.Header.Set("User-Agent", EgressUserAgent)
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	client := &http.Client{Transport: tr, Timeout: timeout}
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, nil, nil
	}
	defer resp.Body.Close()
	ms := int(time.Since(start).Milliseconds())
	code := resp.StatusCode
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxProbeBodyBytes))
	if code < 200 || code >= 300 {
		return &code, nil, &ms, nil
	}
	var parsed any
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &parsed)
	}
	return &code, parsed, &ms, nil
}

// ── Line probe ────────────────────────────────────────────────────────────────

type EgressProbeResult struct {
	Obs   Observation
	Extra map[string]any
}

func ParseTraceBody(body string) map[string]string {
	out := make(map[string]string)
	for _, raw := range strings.Split(body, "\n") {
		k, v, ok := strings.Cut(raw, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		if k != "" {
			out[k] = strings.TrimSpace(v)
		}
	}
	return out
}

func probeController(ctx context.Context, ctl *EgressControllerSpec, transport EgressTransport) (SegmentResult, map[string]any) {
	secret := ctl.Secret()
	name := ctl.Group
	code, dataAny, ms, err := transport.LocalGet(ctx, ctl.URL+"/proxies/"+url.PathEscape(name), secret, 3*time.Second)
	if err != nil {
		return ClassifyProxyAPI(nil, "", nil), map[string]any{"node": nil, "node_delay_ms": nil}
	}
	var node string
	var delay any
	if code != nil && *code >= 200 && *code < 300 {
		if data, ok := dataAny.(map[string]any); ok {
			chain := []string{name}
			for i := 0; i < 4; i++ {
				nxt := mapString(data, "now")
				if nxt == "" || sliceContains(chain, nxt) {
					break
				}
				chain = append(chain, nxt)
				c2, d2Any, _, _ := transport.LocalGet(ctx, ctl.URL+"/proxies/"+url.PathEscape(nxt), secret, 3*time.Second)
				if c2 == nil {
					break
				}
				d2, ok := d2Any.(map[string]any)
				if !ok {
					break
				}
				data = d2
			}
			if len(chain) > 1 {
				node = chain[len(chain)-1]
			}
			if hist, ok := data["history"].([]any); ok && len(hist) > 0 {
				if last, ok := hist[len(hist)-1].(map[string]any); ok {
					if d, ok := last["delay"]; ok && d != nil {
						if n, ok := mapInt(last, "delay"); !ok || n != 0 {
							delay = d
						}
					}
				}
			}
		}
	}
	var nodeVal any
	if node != "" {
		nodeVal = node
	}
	seg := ClassifyProxyAPI(code, node, ms)
	return seg, map[string]any{"node": nodeVal, "node_delay_ms": delay}
}

func probeTargets(ctx context.Context, line EgressLineSpec, transport EgressTransport, extra map[string]any) SegmentResult {
	type targetRes struct {
		host string
		res  HTTPProbeResult
		seg  SegmentResult
	}
	results := make([]targetRes, len(line.TargetHosts))
	var wg sync.WaitGroup
	for i, target := range line.TargetHosts {
		wg.Add(1)
		go func(idx int, host string) {
			defer wg.Done()
			targetURL := host
			if !strings.Contains(targetURL, "://") {
				targetURL = "https://" + host + "/"
			}
			r := transport.ProxyHTTP(ctx, line.Proxy, targetURL, true, 10*time.Second)
			results[idx] = targetRes{
				host: host,
				res:  r,
				seg:  ClassifyTarget(r.RC, r.HTTPCode, r.TotalMS),
			}
		}(i, target)
	}
	wg.Wait()

	codes := make(map[string]any, len(line.TargetHosts))
	var slowest *int
	for _, tr := range results {
		codes[tr.host] = derefIntOrNil(tr.res.HTTPCode)
	}
	extra["target_codes"] = codes
	for _, tr := range results {
		if tr.seg.Status != "up" {
			detail := map[string]any{"host": tr.host}
			for k, v := range tr.seg.Detail {
				detail[k] = v
			}
			return SegmentResult{
				Segment:   "target",
				Status:    tr.seg.Status,
				Reason:    fmt.Sprintf("%s：%s", tr.host, tr.seg.Reason),
				LatencyMS: tr.seg.LatencyMS,
				Detail:    detail,
			}
		}
		if tr.res.TotalMS != nil {
			if slowest == nil || *tr.res.TotalMS > *slowest {
				v := *tr.res.TotalMS
				slowest = &v
			}
		}
	}
	return SegmentResult{
		Segment:   "target",
		Status:    "up",
		LatencyMS: slowest,
		Detail:    map[string]any{"codes": codes},
	}
}

// ProbeLine runs the four egress probe segments for one configured line.
func ProbeLine(ctx context.Context, line EgressLineSpec, transport EgressTransport, now int64) EgressProbeResult {
	var segments []SegmentResult
	extra := map[string]any{}

	host, port := line.ProxyHostPort()
	tcpOK, tcpErr, tcpMS := transport.TCP(ctx, host, port)
	segments = append(segments, ClassifyTCP(tcpOK, tcpErr, tcpMS))

	if line.Controller != nil {
		seg, info := probeController(ctx, line.Controller, transport)
		segments = append(segments, seg)
		for k, v := range info {
			extra[k] = v
		}
	}

	var (
		exitIP string
		ipOK   *bool
		rc     *int
		tlsMS  *int
		totMS  *int
	)
	if tcpOK {
		r := transport.ProxyHTTP(ctx, line.Proxy, line.TraceURL, false, 10*time.Second)
		rCopy := r.RC
		rc = &rCopy
		tlsMS = r.TLSMS
		totMS = r.TotalMS

		var identSeg SegmentResult
		if r.RC != 0 {
			identSeg = ClassifyCurlRC(r.RC, "identity")
		} else if r.HTTPCode == nil || *r.HTTPCode != 200 {
			identSeg = SegmentResult{
				Segment: "identity",
				Status:  "down",
				Reason:  fmt.Sprintf("trace 返回 %v", derefIntOrNil(r.HTTPCode)),
				Detail:  map[string]any{"code": derefIntOrNil(r.HTTPCode)},
			}
		} else {
			trace := ParseTraceBody(r.Body)
			exitIP = trace["ip"]
			if loc := trace["loc"]; loc != "" {
				extra["loc"] = loc
			}
			if colo := trace["colo"]; colo != "" {
				extra["colo"] = colo
			}
			identSeg = SegmentResult{
				Segment:   "identity",
				Status:    "up",
				LatencyMS: totMS,
				Detail:    map[string]any{"tls_ms": derefIntOrNil(tlsMS)},
			}
			if len(line.ExpectIPs) > 0 && exitIP != "" {
				ok := sliceContains(line.ExpectIPs, exitIP)
				ipOK = &ok
			} else if line.ExpectCountry != "" && trace["loc"] != "" {
				ok := trace["loc"] == line.ExpectCountry
				ipOK = &ok
			}
		}
		segments = append(segments, identSeg)
		if identSeg.Status == "up" && len(line.TargetHosts) > 0 {
			segments = append(segments, probeTargets(ctx, line, transport, extra))
		}
	}

	obs := Observation{
		TS:       now,
		Segments: segments,
		Line:     line.Name,
		ExitIP:   exitIP,
		IPOK:     ipOK,
		CurlRC:   rc,
		TLSMS:    tlsMS,
		TotalMS:  totMS,
	}
	return EgressProbeResult{Obs: obs, Extra: extra}
}

// ── Signal conversion ─────────────────────────────────────────────────────────

func ObservationToSignal(obs Observation, resourceID string, intervalS int, statusOverride string, wokeAt *int64, extra map[string]any) planeStore.Signal {
	verdict := Assess(obs, nil)
	segs := make(map[string]any, len(obs.Segments))
	for _, s := range obs.Segments {
		item := map[string]any{"status": s.Status}
		if s.Reason != "" {
			item["reason"] = s.Reason
		}
		if s.LatencyMS != nil {
			item["ms"] = *s.LatencyMS
		}
		if len(s.Detail) > 0 {
			item["detail"] = s.Detail
		}
		segs[s.Segment] = item
	}
	var faultVal any
	if verdict.Fault != "" {
		faultVal = verdict.Fault
	}
	var exitIPVal any
	if obs.ExitIP != "" {
		exitIPVal = obs.ExitIP
	}
	var ipOKVal any
	if obs.IPOK != nil {
		ipOKVal = *obs.IPOK
	}
	detail := map[string]any{
		"kind":       EgressProbeKind,
		"interval_s": intervalS,
		"fault":      faultVal,
		"reason":     verdict.Reason,
		"segments":   segs,
		"exit_ip":    exitIPVal,
		"ip_ok":      ipOKVal,
		"curl_rc":    derefIntOrNil(obs.CurlRC),
		"tls_ms":     derefIntOrNil(obs.TLSMS),
		"total_ms":   derefIntOrNil(obs.TotalMS),
	}
	if wokeAt != nil {
		detail["woke_at"] = *wokeAt
	}
	for k, v := range extra {
		if v != nil {
			detail[k] = v
		}
	}
	st := statusOverride
	if st == "" {
		st = verdict.Status
	}
	var val *float64
	if obs.TotalMS != nil {
		f := float64(*obs.TotalMS)
		val = &f
	}
	unit := "ms"
	return planeStore.Signal{
		ResourceID: resourceID,
		TS:         obs.TS,
		Status:     st,
		Value:      val,
		Unit:       &unit,
		Detail:     detail,
	}
}

func isProbeSignal(s planeStore.Signal) bool {
	return mapString(s.Detail, "kind") == EgressProbeKind && s.Samples == 0
}

func signalToObservation(s planeStore.Signal, line string) Observation {
	d := s.Detail
	var segments []SegmentResult
	if rawSegs, ok := d["segments"].(map[string]any); ok {
		segNames := make([]string, 0, len(rawSegs))
		for k := range rawSegs {
			segNames = append(segNames, k)
		}
		sort.Strings(segNames)
		for _, name := range segNames {
			segMap, ok := rawSegs[name].(map[string]any)
			if !ok {
				continue
			}
			st := mapString(segMap, "status")
			if st == "" {
				st = "unknown"
			}
			var lat *int
			if v, ok := mapInt(segMap, "ms"); ok {
				lat = &v
			}
			var det map[string]any
			if dm, ok := segMap["detail"].(map[string]any); ok {
				det = dm
			}
			segments = append(segments, SegmentResult{
				Segment:   name,
				Status:    st,
				Reason:    mapString(segMap, "reason"),
				LatencyMS: lat,
				Detail:    det,
			})
		}
	}
	var ipOK *bool
	if v, ok := mapBool(d, "ip_ok"); ok {
		ipOK = &v
	}
	var curlRC, tlsMS, totalMS *int
	if v, ok := mapInt(d, "curl_rc"); ok {
		curlRC = &v
	}
	if v, ok := mapInt(d, "tls_ms"); ok {
		tlsMS = &v
	}
	if v, ok := mapInt(d, "total_ms"); ok {
		totalMS = &v
	}
	return Observation{
		TS:       s.TS,
		Segments: segments,
		Line:     line,
		ExitIP:   mapString(d, "exit_ip"),
		IPOK:     ipOK,
		CurlRC:   curlRC,
		TLSMS:    tlsMS,
		TotalMS:  totalMS,
	}
}

func classifyEgressSignals(signals []planeStore.Signal, line string) ([]ClassifiedProbe, int) {
	var probes []planeStore.Signal
	for _, s := range signals {
		if isProbeSignal(s) {
			probes = append(probes, s)
		}
	}
	intervalS := 0
	for i := len(probes) - 1; i >= 0; i-- {
		if v, ok := mapInt(probes[i].Detail, "interval_s"); ok && v > 0 {
			intervalS = v
			break
		}
	}
	if intervalS <= 0 {
		ts := make([]int64, len(probes))
		for i, p := range probes {
			ts[i] = p.TS
		}
		intervalS = inferIntervalS(ts, 60)
	}
	seenWake := map[int64]bool{}
	var powerEvents []PowerEvent
	obs := make([]Observation, 0, len(probes))
	for _, p := range probes {
		if w, ok := mapInt64(p.Detail, "woke_at"); ok && w > 0 && !seenWake[w] {
			seenWake[w] = true
			powerEvents = append(powerEvents, PowerEvent{TS: w, Kind: "wake"})
		}
		obs = append(obs, signalToObservation(p, line))
	}
	sort.Slice(powerEvents, func(i, j int) bool { return powerEvents[i].TS < powerEvents[j].TS })
	return ClassifyEgress(obs, nil, powerEvents, intervalS, 120), intervalS
}

// ── Wake time & purity checks ─────────────────────────────────────────────────

func ParseWaketime(text string) *int64 {
	m := waketimeRE.FindStringSubmatch(text)
	if len(m) < 2 {
		return nil
	}
	v, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || v <= 0 {
		return nil
	}
	return &v
}

func ParsePMSetLog(text string) []PowerEvent {
	var events []PowerEvent
	for _, raw := range strings.Split(text, "\n") {
		m := pmsetRE.FindStringSubmatch(strings.TrimSpace(raw))
		if len(m) < 3 {
			continue
		}
		t, err := time.Parse("2006-01-02 15:04:05 -0700", m[1])
		if err != nil {
			continue
		}
		events = append(events, PowerEvent{TS: t.Unix(), Kind: strings.ToLower(m[2])})
	}
	sort.Slice(events, func(i, j int) bool { return events[i].TS < events[j].TS })
	return events
}

func postWake(ts int64, lastProbe *int64, wokeAt *int64, cfg *EgressSpec) bool {
	if lastProbe != nil && float64(ts-*lastProbe) > EgressGapFactor*float64(cfg.IntervalS) {
		return true
	}
	return wokeAt != nil && ts-*wokeAt >= 0 && ts-*wokeAt <= int64(cfg.WakeGraceS)
}

func purityResult(status, summary string, now int64, detail map[string]any) map[string]any {
	if detail == nil {
		detail = map[string]any{}
	}
	return map[string]any{
		"status":     status,
		"checked_at": now,
		"summary":    summary,
		"detail":     detail,
	}
}

func purityOverall(checks map[string]map[string]any) string {
	hasGood := false
	for _, c := range checks {
		st := mapString(c, "status")
		if st == "warn" {
			return "degraded"
		}
		if st == "ok" || st == "hint" {
			hasGood = true
		}
	}
	if hasGood {
		return "up"
	}
	return "unknown"
}

func parseIPProfile(body string) map[string]any {
	var data map[string]any
	if err := json.Unmarshal([]byte(body), &data); err != nil || data == nil {
		return nil
	}
	if st, ok := data["status"].(string); ok && st != "" && st != "success" {
		return nil
	}
	var asn any
	if rawAS := strings.TrimSpace(mapString(data, "as")); rawAS != "" {
		fields := strings.Fields(rawAS)
		if len(fields) > 0 {
			asn = fields[0]
		}
	}
	org := data["org"]
	if org == nil || org == "" {
		org = data["isp"]
	}
	var proxyVal, hostingVal any
	if v, exists := data["proxy"]; exists {
		b, _ := v.(bool)
		proxyVal = b
	}
	if v, exists := data["hosting"]; exists {
		b, _ := v.(bool)
		hostingVal = b
	}
	return map[string]any{
		"asn":      asn,
		"org":      org,
		"country":  data["countryCode"],
		"region":   data["regionName"],
		"city":     data["city"],
		"timezone": data["timezone"],
		"proxy":    proxyVal,
		"hosting":  hostingVal,
	}
}

func compareIPProfile(profile, baseline map[string]any) (string, string) {
	var flags []string
	if b, _ := mapBool(profile, "proxy"); b {
		flags = append(flags, "代理")
	}
	if b, _ := mapBool(profile, "hosting"); b {
		flags = append(flags, "机房")
	}
	asn := mapString(profile, "asn")
	if asn == "" {
		asn = "?"
	}
	org := mapString(profile, "org")
	label := strings.TrimSpace(asn + " " + org)
	tags := "（无代理/机房标记）"
	if len(flags) > 0 {
		tags = "（标记：" + strings.Join(flags, "、") + "）"
	}
	country := mapString(profile, "country")
	if country == "" {
		country = "?"
	}
	if baseline == nil {
		return "ok", fmt.Sprintf("%s，%s%s；记为基线", label, country, tags)
	}
	var worse []string
	if p, _ := mapBool(profile, "proxy"); p {
		if bp, _ := mapBool(baseline, "proxy"); !bp {
			worse = append(worse, "新增代理标记")
		}
	}
	if h, _ := mapBool(profile, "hosting"); h {
		if bh, _ := mapBool(baseline, "hosting"); !bh {
			worse = append(worse, "新增机房标记")
		}
	}
	if pASN, bASN := mapString(profile, "asn"), mapString(baseline, "asn"); pASN != "" && bASN != "" && pASN != bASN {
		worse = append(worse, "ASN 变了")
	}
	if len(worse) > 0 {
		return "warn", fmt.Sprintf("IP 画像变差：%s；%s%s", strings.Join(worse, "、"), label, tags)
	}
	return "ok", fmt.Sprintf("%s，%s%s", label, country, tags)
}

func isPublicIPHost(host string) bool {
	cleaned := strings.Trim(host, "[]")
	addr, err := netip.ParseAddr(cleaned)
	if err != nil {
		return false
	}
	return !(addr.IsPrivate() || addr.IsLoopback() || addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified())
}

func parseLsofEstablished(text string) [][3]string {
	var out [][3]string
	pid, cmd := "", ""
	for _, raw := range strings.Split(text, "\n") {
		if raw == "" {
			continue
		}
		tag, val := raw[0], raw[1:]
		switch tag {
		case 'p':
			pid, cmd = val, ""
		case 'c':
			cmd = val
		case 'n':
			if _, remote, ok := strings.Cut(val, "->"); ok {
				if idx := strings.LastIndexByte(remote, ':'); idx > 0 {
					out = append(out, [3]string{pid, cmd, remote[:idx]})
				}
			}
		}
	}
	return out
}

func runPurityChecks(
	ctx CollectContext,
	line EgressLineSpec,
	cfg EgressPuritySpec,
	transport EgressTransport,
	exitIP string,
	exitCountry string,
	cache map[string]any,
	baseline map[string]any,
) map[string]map[string]any {
	now := ctx.now()
	checks := make(map[string]map[string]any, 4)

	// 1. ip_profile
	var profile map[string]any
	if exitIP == "" {
		checks["ip_profile"] = purityResult("unknown", "这次没拿到出口 IP", now, nil)
	} else {
		profiles, ok := cache["ip_profiles"].(map[string]any)
		if !ok {
			profiles = map[string]any{}
			cache["ip_profiles"] = profiles
		}
		source := "lookup"
		if cached, ok := profiles[exitIP].(map[string]any); ok {
			fetchedAt, _ := mapInt64(cached, "fetched_at")
			if now-fetchedAt < int64(cfg.ProfileTTLS) {
				if p, ok := cached["profile"].(map[string]any); ok {
					profile = p
					source = "cache"
				}
			}
		}
		if profile == nil {
			targetURL := strings.ReplaceAll(cfg.ProfileURL, "{ip}", exitIP)
			r := transport.ProxyHTTP(ctx.context(), line.Proxy, targetURL, false, 10*time.Second)
			if r.RC == 0 && r.HTTPCode != nil && *r.HTTPCode == 200 {
				profile = parseIPProfile(r.Body)
			}
			if profile == nil {
				checks["ip_profile"] = purityResult("unknown", fmt.Sprintf("IP 画像查询失败（curl %d，HTTP %v）", r.RC, derefIntOrNil(r.HTTPCode)), now, nil)
			} else {
				profiles[exitIP] = map[string]any{"fetched_at": now, "profile": profile}
			}
		}
		if profile != nil {
			st, summary := compareIPProfile(profile, baseline)
			checks["ip_profile"] = purityResult(st, summary, now, map[string]any{"profile": profile, "source": source})
		}
	}

	// 2. dns_leak
	if !cfg.DNSLeak {
		checks["dns_leak"] = purityResult("skipped", "配置里关掉了（purity.dns_leak: false）", now, nil)
	} else {
		base := cfg.DNSLeakBase
		r := transport.ProxyHTTP(ctx.context(), line.Proxy, "https://"+base+"/id", false, 8*time.Second)
		testID := strings.TrimSpace(r.Body)
		if r.RC != 0 || !isAlnum(testID) {
			checks["dns_leak"] = purityResult("unknown", fmt.Sprintf("DNS 泄漏测试取不到编号（curl %d）", r.RC), now, nil)
		} else {
			for i := 1; i <= 3; i++ {
				transport.ProxyHTTP(ctx.context(), line.Proxy, fmt.Sprintf("https://%d.%s.%s/", i, testID, base), true, 4*time.Second)
			}
			r2 := transport.ProxyHTTP(ctx.context(), line.Proxy, fmt.Sprintf("https://%s/dnsleak/test/%s?json", base, testID), false, 8*time.Second)
			var servers []map[string]any
			if r2.RC == 0 {
				var rawList []any
				if err := json.Unmarshal([]byte(r2.Body), &rawList); err == nil {
					for _, itemAny := range rawList {
						item, ok := itemAny.(map[string]any)
						if !ok || mapString(item, "type") != "dns" {
							continue
						}
						country := strings.ToUpper(mapString(item, "country"))
						var cVal any
						if country != "" {
							cVal = country
						}
						servers = append(servers, map[string]any{
							"ip":      item["ip"],
							"country": cVal,
							"asn":     item["asn"],
						})
					}
				}
			}
			if len(servers) == 0 {
				checks["dns_leak"] = purityResult("unknown", "DNS 泄漏测试没有看到解析服务器", now, nil)
			} else {
				countrySet := map[string]bool{}
				for _, s := range servers {
					if c := mapString(s, "country"); c != "" {
						countrySet[c] = true
					}
				}
				var countries []string
				for c := range countrySet {
					countries = append(countries, c)
				}
				sort.Strings(countries)
				mismatch := false
				if exitCountry != "" {
					for _, c := range countries {
						if c != strings.ToUpper(exitCountry) {
							mismatch = true
							break
						}
					}
				}
				if mismatch {
					checks["dns_leak"] = purityResult("warn", fmt.Sprintf("经代理的解析服务器在 %s，出口在 %s", strings.Join(countries, "、"), exitCountry), now, map[string]any{"servers": servers})
				} else {
					where := strings.Join(countries, "、")
					if where == "" {
						where = "?"
					}
					checks["dns_leak"] = purityResult("ok", fmt.Sprintf("%d 个解析服务器，都在 %s", len(servers), where), now, map[string]any{"servers": servers})
				}
			}
		}
	}

	// 3. direct_leak
	if len(cfg.DirectLeakProcesses) == 0 {
		checks["direct_leak"] = purityResult("skipped", "没配置要抽查的进程名（purity.direct_leak.processes）", now, nil)
	} else {
		text, err := ctx.run([]string{"lsof", "-nP", "-iTCP", "-sTCP:ESTABLISHED", "-F", "pcn", "+c", "0"}, 20*time.Second)
		if err != nil {
			checks["direct_leak"] = purityResult("unknown", fmt.Sprintf("读不到连接表：%v", err), now, nil)
		} else {
			proxyHost, _ := line.ProxyHostPort()
			conns := parseLsofEstablished(text)
			watched, direct := 0, 0
			sampleSet := map[string]bool{}
			for _, c := range conns {
				matched := false
				for _, prefix := range cfg.DirectLeakProcesses {
					if strings.HasPrefix(c[1], prefix) {
						matched = true
						break
					}
				}
				if !matched {
					continue
				}
				watched++
				if isPublicIPHost(c[2]) && c[2] != proxyHost {
					direct++
					sampleSet[c[1]+"→"+c[2]] = true
				}
			}
			if direct > 0 {
				var samples []string
				for s := range sampleSet {
					samples = append(samples, s)
				}
				sort.Strings(samples)
				if len(samples) > 5 {
					samples = samples[:5]
				}
				checks["direct_leak"] = purityResult("warn", fmt.Sprintf("%d 条连接没经过代理：%s", direct, strings.Join(samples, "，")), now, map[string]any{
					"connections": watched,
					"direct":      direct,
				})
			} else {
				checks["direct_leak"] = purityResult("ok", fmt.Sprintf("抽查 %d 条连接，都经过本地代理", watched), now, map[string]any{
					"connections": watched,
					"direct":      0,
				})
			}
		}
	}

	// 4. locale
	checks["locale"] = checkLocale(profile, now)
	return checks
}

func checkLocale(profile map[string]any, now int64) map[string]any {
	tzName := mapString(profile, "timezone")
	if tzName == "" {
		return purityResult("unknown", "没有出口时区（IP 画像未取到）", now, nil)
	}
	loc, err := time.LoadLocation(tzName)
	if err != nil {
		return purityResult("unknown", "认不出时区 "+tzName, now, nil)
	}
	_, exitOffS := time.Unix(now, 0).In(loc).Zone()
	_, localOffS := time.Unix(now, 0).Local().Zone()
	exitOffH := float64(exitOffS) / 3600.0
	localOffH := float64(localOffS) / 3600.0

	var notes []string
	if diff := math.Abs(exitOffH - localOffH); diff >= 3 {
		notes = append(notes, fmt.Sprintf("本机时区 UTC%+g，出口 %s（UTC%+g），差 %g 小时", localOffH, tzName, exitOffH, diff))
	}
	lang := os.Getenv("LC_ALL")
	if lang == "" {
		lang = os.Getenv("LANG")
	}
	if strings.Contains(lang, "_") {
		base, _, _ := strings.Cut(lang, ".")
		parts := strings.Split(base, "_")
		region := strings.ToUpper(parts[len(parts)-1])
		country := mapString(profile, "country")
		if region != "" && country != "" && region != country {
			notes = append(notes, fmt.Sprintf("系统语言地区 %s，出口在 %s", region, country))
		}
	}
	if len(notes) > 0 {
		return purityResult("hint", strings.Join(notes, "；")+"（只提示，不改）", now, nil)
	}
	return purityResult("ok", "本机时区、语言与出口一致", now, nil)
}

func isAlnum(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')) {
			return false
		}
	}
	return true
}

// ── Collector ─────────────────────────────────────────────────────────────────

type EgressCollector struct {
	Transport EgressTransport
	Sleep     func(time.Duration)
	Clock     func() time.Time
}

func (c *EgressCollector) Name() string { return "egress" }

func (c *EgressCollector) transport() EgressTransport {
	if c.Transport != nil {
		return c.Transport
	}
	return RealEgressTransport{}
}

func (c *EgressCollector) sleep(d time.Duration) {
	if c.Sleep != nil {
		c.Sleep(d)
		return
	}
	time.Sleep(d)
}

func (c *EgressCollector) nowTime() time.Time {
	if c.Clock != nil {
		return c.Clock()
	}
	return time.Now()
}

func readJSONCache(path string) map[string]any {
	if path == "" {
		return map[string]any{}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return map[string]any{}
	}
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		return map[string]any{}
	}
	return out
}

func egressProbeFailed(r EgressProbeResult) bool {
	v := Assess(r.Obs, nil)
	return v.Status == "down" && v.Fault != FaultIdentityMismatch
}

func (c *EgressCollector) Collect(ctx CollectContext) (Collection, error) {
	out := Collection{}
	cfg, err := LoadEgressSpec(ctx.Vault)
	if err != nil {
		out.Scopes = []string{}
		out.Notes = append(out.Notes, fmt.Sprintf("egress.yaml 读不懂，跳过：%v", err))
		return out, nil
	}
	if cfg == nil || len(cfg.Lines) == 0 {
		out.Scopes = []string{}
		out.Notes = append(out.Notes, "没有 .kg/plane/egress.yaml（模板 egress.yaml.example），跳过")
		return out, nil
	}

	now := ctx.now()
	cache := readJSONCache(cfg.CachePath())
	linesCache, ok := cache["lines"].(map[string]any)
	if !ok {
		linesCache = map[string]any{}
		cache["lines"] = linesCache
	}

	var (
		wakeOnce sync.Once
		wokeAt   *int64
	)
	getWake := func() *int64 {
		wakeOnce.Do(func() {
			if outStr, err := ctx.run([]string{"sysctl", "-n", "kern.waketime"}, 5*time.Second); err == nil {
				wokeAt = ParseWaketime(outStr)
			}
			if cfg.PMSet {
				if outStr, err := ctx.run([]string{"pmset", "-g", "log"}, 30*time.Second); err == nil {
					events := ParsePMSetLog(outStr)
					for i := len(events) - 1; i >= 0; i-- {
						if events[i].Kind == "wake" || events[i].Kind == "darkwake" {
							t := events[i].TS
							if wokeAt == nil || t > *wokeAt {
								wokeAt = &t
							}
							break
						}
					}
				}
			}
		})
		return wokeAt
	}

	transport := c.transport()
	first := make([]EgressProbeResult, len(cfg.Lines))
	var wg sync.WaitGroup
	for i, line := range cfg.Lines {
		wg.Add(1)
		go func(idx int, l EgressLineSpec) {
			defer wg.Done()
			first[idx] = ProbeLine(ctx.context(), l, transport, now)
		}(i, line)
	}
	wg.Wait()

	var recheckIdxs []int
	for i, line := range cfg.Lines {
		if !egressProbeFailed(first[i]) {
			continue
		}
		var lastProbe *int64
		if stMap, ok := linesCache[line.Name].(map[string]any); ok {
			if lp, ok := mapInt64(stMap, "last_probe"); ok && lp > 0 {
				lastProbe = &lp
			}
		}
		if postWake(now, lastProbe, getWake(), cfg) {
			recheckIdxs = append(recheckIdxs, i)
		}
	}

	second := make(map[int]EgressProbeResult, len(recheckIdxs))
	if len(recheckIdxs) > 0 {
		c.sleep(time.Duration(cfg.RecheckDelayS) * time.Second)
		at := c.nowTime().Unix()
		if at <= now {
			at = now + 1
		}
		var wg2 sync.WaitGroup
		var mu sync.Mutex
		for _, idx := range recheckIdxs {
			wg2.Add(1)
			go func(i int, l EgressLineSpec) {
				defer wg2.Done()
				res := ProbeLine(ctx.context(), l, transport, at)
				mu.Lock()
				second[i] = res
				mu.Unlock()
			}(idx, cfg.Lines[idx])
		}
		wg2.Wait()
	}

	for i, line := range cfg.Lines {
		rid, err := planeStore.MakeID("egress", line.Name)
		if err != nil {
			out.Notes = append(out.Notes, fmt.Sprintf("线路名 %q 不能做资源 id，跳过", line.Name))
			continue
		}
		var expectKind any
		if len(line.ExpectIPs) > 0 {
			expectKind = "ips"
		} else if line.ExpectCountry != "" {
			expectKind = "country"
		}
		targets := line.TargetHosts
		if targets == nil {
			targets = []string{}
		}
		out.Resources = append(out.Resources, planeStore.Resource{
			ID:     rid,
			Kind:   "egress",
			Name:   line.Name,
			Source: c.Name(),
			Attrs: map[string]any{
				"proxy":               line.Proxy,
				"trace_url":           line.TraceURL,
				"targets":             targets,
				"controller":          line.Controller != nil,
				"expect":              expectKind,
				"interval_s":          cfg.IntervalS,
				"availability_target": cfg.AvailabilityTarget,
			},
		})

		stateMap, ok := linesCache[line.Name].(map[string]any)
		if !ok {
			stateMap = map[string]any{}
			linesCache[line.Name] = stateMap
		}
		lastExit := mapString(stateMap, "last_exit_ip")

		var woke *int64
		if egressProbeFailed(first[i]) {
			woke = getWake()
		}

		type probeEntry struct {
			res        EgressProbeResult
			rechecking bool
			isSecond   bool
		}
		sec, hasSec := second[i]
		probes := []probeEntry{{res: first[i], rechecking: hasSec}}
		if hasSec {
			probes = append(probes, probeEntry{res: sec, isSecond: true})
		}

		exitIP, exitCountry := "", ""
		for _, pe := range probes {
			statusOverride := ""
			if pe.rechecking {
				statusOverride = "asleep"
			}
			extra := make(map[string]any, len(pe.res.Extra)+2)
			for k, v := range pe.res.Extra {
				extra[k] = v
			}
			if pe.rechecking {
				extra["recheck_after_s"] = cfg.RecheckDelayS
			}
			if pe.isSecond {
				extra["recheck_of"] = first[i].Obs.TS
			}
			out.Signals = append(out.Signals, ObservationToSignal(
				pe.res.Obs, rid, cfg.IntervalS, statusOverride, woke, extra,
			))
			if pe.res.Obs.ExitIP != "" {
				exitIP = pe.res.Obs.ExitIP
				exitCountry = mapString(pe.res.Extra, "loc")
			}
		}
		if hasSec {
			stateMap["last_probe"] = sec.Obs.TS
		} else {
			stateMap["last_probe"] = first[i].Obs.TS
		}
		if exitIP != "" {
			stateMap["last_exit_ip"] = exitIP
		}

		if !cfg.Purity.Enabled {
			continue
		}
		prid, err := planeStore.MakeID("egress", line.Name, "purity")
		if err != nil {
			continue
		}
		out.Resources = append(out.Resources, planeStore.Resource{
			ID:     prid,
			Kind:   "egress",
			Name:   line.Name + " 纯净度",
			Source: c.Name(),
			Attrs: map[string]any{
				"line":    line.Name,
				"every_s": cfg.Purity.EveryS,
			},
		})
		purityAt, _ := mapInt64(stateMap, "purity_at")
		due := now-purityAt >= int64(cfg.Purity.EveryS)
		changed := exitIP != "" && lastExit != "" && exitIP != lastExit
		if (!due && !changed) || exitIP == "" {
			continue
		}
		var baseline map[string]any
		if bp, ok := stateMap["baseline_profile"].(map[string]any); ok {
			baseline = bp
		}
		checks := runPurityChecks(ctx, line, cfg.Purity, transport, exitIP, exitCountry, cache, baseline)
		if ipCheck, ok := checks["ip_profile"]; ok {
			if det, ok := ipCheck["detail"].(map[string]any); ok {
				if prof, ok := det["profile"].(map[string]any); ok && baseline == nil {
					stateMap["baseline_profile"] = prof
				}
			}
		}
		stateMap["purity_at"] = now
		mergedPurity := map[string]any{}
		if prev, ok := stateMap["purity"].(map[string]any); ok {
			for k, v := range prev {
				mergedPurity[k] = v
			}
		}
		outChecks := map[string]any{}
		for _, k := range purityList {
			if v, ok := checks[k]; ok {
				mergedPurity[k] = v
				outChecks[k] = v
			}
		}
		stateMap["purity"] = mergedPurity
		reason := "hourly"
		if changed {
			reason = "exit_changed"
		}
		out.Signals = append(out.Signals, planeStore.Signal{
			ResourceID: prid,
			TS:         now,
			Status:     purityOverall(checks),
			Detail: map[string]any{
				"kind":   EgressPurityKind,
				"reason": reason,
				"checks": outChecks,
			},
		})
	}

	if !ctx.DryRun && cfg.CachePath() != "" {
		_ = writeJSONAtomic(cfg.CachePath(), cache)
	}
	return out, nil
}

// ── Egress rules ──────────────────────────────────────────────────────────────

func lineNameFromID(rid string) string {
	parts := strings.Split(rid, ":")
	if len(parts) > 1 {
		return parts[1]
	}
	return "default"
}

func ruleEgressOutage(history []planeStore.Signal) *Verdict {
	if len(history) == 0 || !isProbeSignal(history[len(history)-1]) {
		return nil
	}
	line := lineNameFromID(history[len(history)-1].ResourceID)
	classified, intervalS := classifyEgressSignals(history, line)
	if len(classified) == 0 {
		return nil
	}
	last := classified[len(classified)-1]
	if last.Fault == FaultIdentityMismatch {
		return nil
	}
	if last.Status == "up" || last.Status == "degraded" {
		return &Verdict{
			Firing:   false,
			Summary:  "出口恢复",
			Evidence: map[string]any{"ts": last.Obs.TS},
		}
	}
	incidents := OutageIncidents(classified, intervalS, line)
	if len(incidents) > 0 && incidents[len(incidents)-1].ClosedAt == nil {
		inc := incidents[len(incidents)-1]
		var faults []string
		for _, e := range inc.Evidence {
			if f := mapString(e, "fault"); f != "" {
				faults = append(faults, f)
			}
		}
		var topFault any
		if f := mostCommonString(faults); f != "" {
			topFault = f
		}
		probes := inc.Evidence
		if len(probes) > 10 {
			probes = probes[len(probes)-10:]
		}
		return &Verdict{
			Firing:   true,
			Severity: inc.Severity,
			Summary:  inc.Summary,
			Evidence: map[string]any{
				"started_at": inc.StartedAt,
				"ts":         last.Obs.TS,
				"fault":      topFault,
				"probes":     probes,
			},
		}
	}
	return nil
}

func ruleEgressIdentity(history []planeStore.Signal) *Verdict {
	if len(history) == 0 || !isProbeSignal(history[len(history)-1]) {
		return nil
	}
	last := history[len(history)-1]
	obs := signalToObservation(last, lineNameFromID(last.ResourceID))
	verdict := Assess(obs, nil)
	if verdict.Fault == FaultIdentityMismatch {
		return &Verdict{
			Firing:   true,
			Severity: "critical",
			Summary:  "出口身份与期望不符",
			Evidence: map[string]any{
				"ts":      last.TS,
				"exit_ip": obs.ExitIP,
				"loc":     last.Detail["loc"],
				"colo":    last.Detail["colo"],
			},
		}
	}
	if verdict.Status == "up" {
		return &Verdict{
			Firing:   false,
			Summary:  "出口身份恢复",
			Evidence: map[string]any{"ts": last.TS},
		}
	}
	return nil
}

func ruleEgressPurity(history []planeStore.Signal) *Verdict {
	if len(history) == 0 {
		return nil
	}
	last := history[len(history)-1]
	if mapString(last.Detail, "kind") != EgressPurityKind {
		return nil
	}
	checks, _ := last.Detail["checks"].(map[string]any)
	var warnKeys []string
	var warnSummaries []string
	for k, v := range checks {
		vm, ok := v.(map[string]any)
		if !ok || mapString(vm, "status") != "warn" {
			continue
		}
		warnKeys = append(warnKeys, k)
	}
	sort.Strings(warnKeys)
	for _, k := range warnKeys {
		vm := checks[k].(map[string]any)
		s := mapString(vm, "summary")
		if s == "" {
			s = k
		}
		warnSummaries = append(warnSummaries, s)
	}
	if len(warnKeys) > 0 {
		return &Verdict{
			Firing:   true,
			Severity: "info",
			Summary:  "出口纯净度变差：" + strings.Join(warnSummaries, "；"),
			Evidence: map[string]any{"ts": last.TS, "checks": warnKeys},
		}
	}
	if last.Status == "up" {
		return &Verdict{
			Firing:   false,
			Summary:  "纯净度检查恢复正常",
			Evidence: map[string]any{"ts": last.TS},
		}
	}
	return nil
}

func init() {
	RegisterCollector(&EgressCollector{})
	RegisterRule(Rule{Kind: "egress", Name: EgressOutageRule, Window: EgressRuleWindow, Fn: ruleEgressOutage})
	RegisterRule(Rule{Kind: "egress", Name: EgressIdentityRule, Window: 1, Fn: ruleEgressIdentity})
	RegisterRule(Rule{Kind: "egress", Name: EgressPurityRule, Window: 1, Fn: ruleEgressPurity})
}
