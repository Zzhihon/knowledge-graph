package plane

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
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

const (
	RemoteSource          = "remote"
	RemoteSSHTimeout      = 30 * time.Second
	DefaultHeartbeatMaxS  = 180
	DefaultPushFailAfter  = 2
	RemoteFaresLimit      = 20
	RemotePushFailingRule = "remote.push_failing"
)

// Exact SQL & Python snippets matching kg/plane/collectors/remote.py.
const remoteFaresSQL = "WITH t AS (SELECT *, CASE WHEN json_valid(extra) AND json_type(extra) = 'array' THEN " +
	"(SELECT json_extract(je.value, '$.backDate') FROM json_each(extra) je " +
	"WHERE json_extract(je.value, '$.tripType') = 'RT' LIMIT 1) END AS ret_date " +
	"FROM flight_prices WHERE fetched_at >= datetime('now', 'localtime', '-1 day') " +
	"AND depart_date >= date('now', 'localtime')) " +
	"SELECT from_city, to_city, depart_date, ret_date, price, platform, airline, flight_no, " +
	"fetched_at FROM (SELECT *, ROW_NUMBER() OVER (PARTITION BY from_city, to_city, " +
	"depart_date, IFNULL(ret_date, '') ORDER BY price, fetched_at DESC) AS rn FROM t) " +
	"WHERE rn = 1 ORDER BY from_city, to_city, depart_date, ret_date LIMIT 20"

const remoteRoutesPY = "import os, sys, json, yaml\n" +
	"cfg = os.path.abspath(sys.argv[1])\n" +
	"sys.path.insert(0, os.path.dirname(cfg))\n" +
	"try:\n" +
	"    from core.channel_links import buy_links\n" +
	"except Exception:\n" +
	"    buy_links = None\n" +
	"c = yaml.safe_load(open(cfg, encoding='utf-8')) or {}\n" +
	"keys = ('from', 'to', 'from_name', 'to_name', 'dates', 'ret_dates', 'alert_direct')\n" +
	"out = []\n" +
	"for u in c.get('users') or []:\n" +
	"    for r in u.get('routes') or []:\n" +
	"        if not isinstance(r, dict):\n" +
	"            continue\n" +
	"        row = {k: r.get(k) for k in keys}\n" +
	"        links = {}\n" +
	"        for d in (r.get('dates') or []) if buy_links else []:\n" +
	"            for rd in (r.get('ret_dates') or ['']):\n" +
	"                try:\n" +
	"                    links[d + '|' + rd] = buy_links(\n" +
	"                        r.get('from'), r.get('to'), d, rd,\n" +
	"                        r.get('from_name', ''), r.get('to_name', ''))\n" +
	"                except Exception:\n" +
	"                    pass\n" +
	"        row['links'] = links\n" +
	"        out.append(row)\n" +
	"print(json.dumps(out, ensure_ascii=False))\n"

var (
	remoteSectionRE = regexp.MustCompile(`^@@(\w+) (.+)$`)
	remoteFieldRE   = regexp.MustCompile(`(?m)^\s*(state|pid|last exit code) = (.+)$`)
	signedIntRE     = regexp.MustCompile(`^-?\d+$`)
)

// ── Config (.kg/plane/remote.yaml) ───────────────────────────────────────────

type RemoteServiceSpec struct {
	Label         string
	About         string
	Repo          string
	Dir           string
	Heartbeat     string
	HeartbeatMaxS int
	PushLedger    string
	PushChannels  []string
	PushFailAfter int
	FaresDB       string
	RoutesConfig  string
	RoutesPython  string
	Alert         bool
}

type RemoteHostSpec struct {
	Name     string
	SSH      string
	Services []RemoteServiceSpec
}

type RemoteSpec struct {
	Hosts    []RemoteHostSpec
	Problems []string
}

func resolveRemoteRelPath(base string, raw any) string {
	p := strings.TrimSpace(fmt.Sprint(raw))
	if raw == nil || p == "" || p == "<nil>" {
		return ""
	}
	if strings.HasPrefix(p, "/") || strings.HasPrefix(p, "~") || base == "" {
		return p
	}
	return strings.TrimRight(base, "/") + "/" + p
}

// LoadRemoteSpec parses `<vault>/.kg/plane/remote.yaml`.
func LoadRemoteSpec(vault string) *RemoteSpec {
	cfg := &RemoteSpec{}
	if vault == "" {
		return cfg
	}
	rawBytes, err := os.ReadFile(core.VaultPaths(vault).RemoteConfig)
	if errors.Is(err, os.ErrNotExist) {
		return cfg
	}
	if err != nil {
		cfg.Problems = append(cfg.Problems, fmt.Sprintf("remote.yaml 读不懂，这轮不采：%v", err))
		return cfg
	}
	if len(strings.TrimSpace(string(rawBytes))) == 0 {
		return cfg
	}
	var parsed any
	if err := yaml.Unmarshal(rawBytes, &parsed); err != nil {
		cfg.Problems = append(cfg.Problems, fmt.Sprintf("remote.yaml 读不懂，这轮不采：%v", err))
		return cfg
	}
	top, ok := parsed.(map[string]any)
	if !ok {
		cfg.Problems = append(cfg.Problems, "remote.yaml 读不懂，这轮不采：顶层不是映射")
		return cfg
	}
	hostsAny, exists := top["hosts"]
	if !exists || hostsAny == nil {
		return cfg
	}
	hostsMap, ok := hostsAny.(map[string]any)
	if !ok {
		cfg.Problems = append(cfg.Problems, "remote.yaml 的 hosts 不是映射，忽略")
		return cfg
	}
	hostNames := make([]string, 0, len(hostsMap))
	for k := range hostsMap {
		hostNames = append(hostNames, k)
	}
	sort.Strings(hostNames)

	for _, name := range hostNames {
		item, _ := hostsMap[name].(map[string]any)
		svcsMap, _ := item["services"].(map[string]any)
		if len(svcsMap) == 0 {
			cfg.Problems = append(cfg.Problems, name+" 没有登记 services，跳过")
			continue
		}
		if _, err := planeStore.MakeID("service", RemoteSource, name, "x"); err != nil {
			cfg.Problems = append(cfg.Problems, fmt.Sprintf("%s 的配置不对，跳过：%v", name, err))
			continue
		}
		svcNames := make([]string, 0, len(svcsMap))
		for k := range svcsMap {
			svcNames = append(svcNames, k)
		}
		sort.Strings(svcNames)

		var svcs []RemoteServiceSpec
		bad := false
		for _, label := range svcNames {
			if _, err := planeStore.MakeID("service", RemoteSource, name, label); err != nil {
				cfg.Problems = append(cfg.Problems, fmt.Sprintf("%s 的配置不对，跳过：%v", name, err))
				bad = true
				break
			}
			sMap, _ := svcsMap[label].(map[string]any)
			svcs = append(svcs, parseRemoteService(label, sMap))
		}
		if bad {
			continue
		}
		sshAlias := mapString(item, "ssh")
		if sshAlias == "" {
			sshAlias = name
		}
		cfg.Hosts = append(cfg.Hosts, RemoteHostSpec{
			Name:     name,
			SSH:      sshAlias,
			Services: svcs,
		})
	}
	return cfg
}

func parseRemoteService(label string, item map[string]any) RemoteServiceSpec {
	base := mapString(item, "dir")
	hbPath := ""
	hbMax := DefaultHeartbeatMaxS
	switch hb := item["heartbeat"].(type) {
	case string:
		hbPath = resolveRemoteRelPath(base, hb)
	case map[string]any:
		hbPath = resolveRemoteRelPath(base, hb["path"])
		if m, ok := mapInt(hb, "max_age_s"); ok && m > 0 {
			hbMax = m
		}
	}

	pushLedger := ""
	var pushChannels []string
	pushFailAfter := DefaultPushFailAfter
	if push, ok := item["push"].(map[string]any); ok {
		pushLedger = resolveRemoteRelPath(base, push["ledger"])
		pushChannels = toStringList(push["channels"])
		if f, ok := mapInt(push, "fail_after"); ok && f > 0 {
			pushFailAfter = f
		}
	}

	routesCfg, routesPy := "", ""
	if routes, ok := item["routes"].(map[string]any); ok {
		routesCfg = resolveRemoteRelPath(base, routes["config"])
		routesPy = resolveRemoteRelPath(base, routes["python"])
	}

	alert := true
	if b, ok := mapBool(item, "alert"); ok {
		alert = b
	}
	return RemoteServiceSpec{
		Label:         label,
		About:         mapString(item, "about"),
		Repo:          mapString(item, "repo"),
		Dir:           base,
		Heartbeat:     hbPath,
		HeartbeatMaxS: hbMax,
		PushLedger:    pushLedger,
		PushChannels:  pushChannels,
		PushFailAfter: pushFailAfter,
		FaresDB:       resolveRemoteRelPath(base, item["fares_db"]),
		RoutesConfig:  routesCfg,
		RoutesPython:  routesPy,
		Alert:         alert,
	}
}

// ── Remote script & parsing ───────────────────────────────────────────────────

func shQuote(s string) string {
	if s == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

func quoteRemotePath(p string) string {
	if strings.HasPrefix(p, "~/") {
		return `"$HOME"/` + shQuote(p[2:])
	}
	return shQuote(p)
}

// BuildRemoteScript builds the fixed read-only POSIX sh probe script for one host.
func BuildRemoteScript(host RemoteHostSpec) string {
	lines := []string{
		"uid=$(id -u)",
		`echo "@@now $(date +%s)"`,
	}
	for _, s := range host.Services {
		tag := shQuote(s.Label)
		lines = append(lines, fmt.Sprintf(
			`echo @@launchd %s; launchctl print "gui/$uid/"%s 2>/dev/null | grep -E '^[[:space:]]*(state|pid|runs|last exit code) =' | head -8`,
			tag, tag,
		))
		if s.Heartbeat != "" {
			lines = append(lines, fmt.Sprintf("echo @@heartbeat %s; stat -f %%m %s 2>/dev/null", tag, quoteRemotePath(s.Heartbeat)))
		}
		if s.PushLedger != "" {
			lines = append(lines, fmt.Sprintf("echo @@push %s; tail -n 20 %s 2>/dev/null", tag, quoteRemotePath(s.PushLedger)))
		}
		if s.FaresDB != "" {
			qdb := quoteRemotePath(s.FaresDB)
			lines = append(lines, fmt.Sprintf("echo @@fares %s; [ -f %s ] && /usr/bin/sqlite3 -readonly -json %s %s 2>&1", tag, qdb, qdb, shQuote(remoteFaresSQL)))
		}
		if s.RoutesConfig != "" && s.RoutesPython != "" {
			qpy := quoteRemotePath(s.RoutesPython)
			qcfg := quoteRemotePath(s.RoutesConfig)
			lines = append(lines, fmt.Sprintf("echo @@routes %s; [ -x %s ] && %s -I -c %s %s 2>&1", tag, qpy, qpy, shQuote(remoteRoutesPY), qcfg))
		}
	}
	lines = append(lines, "echo @@end -")
	return strings.Join(lines, "\n") + "\n"
}

// ParseRemoteOutput parses `@@section label` blocks emitted by BuildRemoteScript.
func ParseRemoteOutput(text string) (*int64, map[string]map[string]string, error) {
	var remoteNow *int64
	type key struct{ label, section string }
	blocks := map[key][]string{}
	var cur *key
	ended := false

	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		m := remoteSectionRE.FindStringSubmatch(line)
		if len(m) < 3 {
			if cur != nil {
				blocks[*cur] = append(blocks[*cur], line)
			}
			continue
		}
		sec, lbl := m[1], m[2]
		cur = nil
		switch sec {
		case "now":
			if v, err := strconv.ParseInt(strings.TrimSpace(lbl), 10, 64); err == nil {
				remoteNow = &v
			}
		case "end":
			ended = true
		default:
			k := key{label: lbl, section: sec}
			if _, exists := blocks[k]; !exists {
				blocks[k] = nil
			}
			cur = &k
		}
	}
	if !ended {
		return nil, nil, &CommandError{Command: "ssh", Message: "远端脚本没跑完（输出缺 @@end）"}
	}
	out := make(map[string]map[string]string)
	for k, lines := range blocks {
		if out[k.label] == nil {
			out[k.label] = map[string]string{}
		}
		out[k.label][k.section] = strings.TrimSpace(strings.Join(lines, "\n"))
	}
	return remoteNow, out, nil
}

func ParseRemoteLaunchd(body string) map[string]any {
	fields := map[string]string{}
	for _, m := range remoteFieldRE.FindAllStringSubmatch(body, -1) {
		if len(m) >= 3 {
			if _, exists := fields[m[1]]; !exists {
				fields[m[1]] = strings.TrimSpace(m[2])
			}
		}
	}
	runs, _ := ParseLaunchctlPrint(body)
	var pidVal any
	if p := fields["pid"]; p != "" {
		if n, err := strconv.Atoi(p); err == nil {
			pidVal = n
		}
	}
	var lastExit any
	if c := fields["last exit code"]; signedIntRE.MatchString(c) {
		if n, err := strconv.Atoi(c); err == nil {
			lastExit = n
		}
	}
	var stateVal any
	if st, ok := fields["state"]; ok {
		stateVal = st
	}
	return map[string]any{
		"loaded":    strings.TrimSpace(body) != "",
		"state":     stateVal,
		"pid":       pidVal,
		"runs":      derefIntOrNil(runs),
		"last_exit": lastExit,
	}
}

func ParseRemotePushes(body string, channels []string) []map[string]any {
	var out []map[string]any
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil || rec == nil {
			continue
		}
		ch := mapString(rec, "ch")
		if len(channels) > 0 && !sliceContains(channels, ch) {
			continue
		}
		okVal, _ := mapBool(rec, "ok")
		tsVal := ""
		if rawTS, exists := rec["ts"]; exists && rawTS != nil {
			tsVal = fmt.Sprint(rawTS)
		}
		out = append(out, map[string]any{
			"ts": tsVal,
			"ok": okVal,
			"ch": ch,
		})
	}
	return out
}

func ParseRemoteFares(body string) ([]map[string]any, string) {
	if strings.TrimSpace(body) == "" {
		return []map[string]any{}, ""
	}
	var rows []any
	if err := json.Unmarshal([]byte(body), &rows); err != nil {
		return []map[string]any{}, truncateStr(body, 200)
	}
	keep := []string{"from_city", "to_city", "depart_date", "ret_date", "price", "platform", "airline", "flight_no", "fetched_at"}
	out := make([]map[string]any, 0, len(rows))
	for _, rAny := range rows {
		r, ok := rAny.(map[string]any)
		if !ok {
			continue
		}
		item := make(map[string]any, len(keep))
		for _, k := range keep {
			item[k] = r[k]
		}
		out = append(out, item)
	}
	return out, ""
}

func parseRouteLinks(raw any) map[string][]map[string]string {
	out := map[string][]map[string]string{}
	m, ok := raw.(map[string]any)
	if !ok {
		return out
	}
	for k, itemsAny := range m {
		items, ok := itemsAny.([]any)
		if !ok {
			continue
		}
		var keep []map[string]string
		for _, xAny := range items {
			x, ok := xAny.(map[string]any)
			if !ok {
				continue
			}
			u := mapString(x, "url")
			if !strings.HasPrefix(u, "https://") {
				continue
			}
			keep = append(keep, map[string]string{
				"plat": mapString(x, "plat"),
				"name": mapString(x, "name"),
				"url":  u,
			})
		}
		if len(keep) > 0 {
			out[k] = keep
		}
	}
	return out
}

func ParseRemoteRoutes(body string) ([]map[string]any, string) {
	if strings.TrimSpace(body) == "" {
		return []map[string]any{}, ""
	}
	var rows []any
	if err := json.Unmarshal([]byte(body), &rows); err != nil {
		return []map[string]any{}, truncateStr(body, 200)
	}
	out := make([]map[string]any, 0, len(rows))
	for _, rAny := range rows {
		r, ok := rAny.(map[string]any)
		if !ok {
			continue
		}
		fromCode := mapString(r, "from")
		toCode := mapString(r, "to")
		if fromCode == "" || toCode == "" {
			continue
		}
		fromName := mapString(r, "from_name")
		if fromName == "" {
			fromName = fromCode
		}
		toName := mapString(r, "to_name")
		if toName == "" {
			toName = toCode
		}
		budget, _ := mapFloat(r, "alert_direct")
		dates := toStringList(r["dates"])
		if dates == nil {
			dates = []string{}
		}
		retDates := toStringList(r["ret_dates"])
		if retDates == nil {
			retDates = []string{}
		}
		out = append(out, map[string]any{
			"from":      fromCode,
			"to":        toCode,
			"from_name": fromName,
			"to_name":   toName,
			"dates":     dates,
			"ret_dates": retDates,
			"budget":    budget,
			"links":     parseRouteLinks(r["links"]),
		})
	}
	return out, ""
}

// JudgeRemoteService computes status and exact signal detail for one remote service.
func JudgeRemoteService(s RemoteServiceSpec, sections map[string]string, now int64) (string, map[string]any) {
	job := ParseRemoteLaunchd(sections["launchd"])
	detail := map[string]any{
		"reachable": true,
		"group":     "mine",
		"alert":     s.Alert,
		"mode":      "keepalive",
	}
	for k, v := range job {
		detail[k] = v
	}

	status := "up"
	if loaded, _ := mapBool(job, "loaded"); !loaded {
		status = "down"
		detail["reason"] = "not_loaded"
	} else if job["pid"] == nil {
		status = "down"
		detail["reason"] = "not_running"
	}

	if s.Heartbeat != "" {
		rawHB := strings.TrimSpace(sections["heartbeat"])
		var age *int64
		if ts, err := strconv.ParseInt(rawHB, 10, 64); err == nil {
			a := now - ts
			age = &a
		}
		if age != nil {
			detail["heartbeat_age_s"] = *age
		} else {
			detail["heartbeat_age_s"] = nil
		}
		if status == "up" && (age == nil || *age > int64(s.HeartbeatMaxS)) {
			status = "down"
			detail["reason"] = "heartbeat_stale"
			detail["heartbeat_max_s"] = s.HeartbeatMaxS
		}
	}

	if s.PushLedger != "" {
		pushes := ParseRemotePushes(sections["push"], s.PushChannels)
		tail := pushes
		if len(tail) > s.PushFailAfter {
			tail = tail[len(tail)-s.PushFailAfter:]
		}
		failing := len(tail) == s.PushFailAfter
		fails := []string{}
		for _, p := range tail {
			if okVal, _ := mapBool(p, "ok"); okVal {
				failing = false
			} else {
				fails = append(fails, mapString(p, "ts"))
			}
		}
		var lastPush any
		if len(pushes) > 0 {
			lastPush = pushes[len(pushes)-1]
		}
		detail["push"] = map[string]any{
			"last":    lastPush,
			"failing": failing,
			"fails":   fails,
		}
		if status == "up" && failing {
			status = "degraded"
		}
	}

	if s.FaresDB != "" {
		fares, errStr := ParseRemoteFares(sections["fares"])
		detail["fares"] = fares
		if errStr != "" {
			detail["fares_error"] = errStr
		}
	}
	if s.RoutesConfig != "" && s.RoutesPython != "" {
		routes, errStr := ParseRemoteRoutes(sections["routes"])
		detail["routes"] = routes
		if errStr != "" {
			detail["routes_error"] = errStr
		}
	}
	return status, detail
}

// CompareFaresBudget enriches fares with trip_type ("OW" / "RT") and budget comparisons
// against configured route thresholds.
func CompareFaresBudget(fares, routes []map[string]any) []map[string]any {
	budgetByRoute := map[string]float64{}
	for _, r := range routes {
		b, ok := mapFloat(r, "budget")
		if !ok || b <= 0 {
			continue
		}
		key := strings.ToUpper(mapString(r, "from")) + "->" + strings.ToUpper(mapString(r, "to"))
		budgetByRoute[key] = b
		nameKey := mapString(r, "from_name") + "->" + mapString(r, "to_name")
		budgetByRoute[nameKey] = b
	}
	out := make([]map[string]any, 0, len(fares))
	for _, f := range fares {
		cp := make(map[string]any, len(f)+4)
		for k, v := range f {
			cp[k] = v
		}
		retDate := mapString(f, "ret_date")
		if retDate != "" {
			cp["trip_type"] = "RT"
		} else {
			cp["trip_type"] = "OW"
		}
		key := strings.ToUpper(mapString(f, "from_city")) + "->" + strings.ToUpper(mapString(f, "to_city"))
		budget := budgetByRoute[key]
		if budget == 0 {
			budget = budgetByRoute[mapString(f, "from_city")+"->"+mapString(f, "to_city")]
		}
		if budget > 0 {
			cp["budget"] = budget
			if price, ok := mapFloat(f, "price"); ok {
				cp["under_budget"] = price <= budget
				cp["budget_delta"] = price - budget
			}
		}
		out = append(out, cp)
	}
	return out
}

// ── Collector ─────────────────────────────────────────────────────────────────

type RemoteCollector struct{}

func (c *RemoteCollector) Name() string { return RemoteSource }

func (c *RemoteCollector) Collect(ctx CollectContext) (Collection, error) {
	out := Collection{}
	cfg := LoadRemoteSpec(ctx.Vault)
	out.Notes = append(out.Notes, cfg.Problems...)
	if len(cfg.Hosts) == 0 {
		return out, nil
	}

	type hostResult struct {
		host      RemoteHostSpec
		remoteNow *int64
		sections  map[string]map[string]string
		reason    string
	}
	results := make([]hostResult, len(cfg.Hosts))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)

	for i, host := range cfg.Hosts {
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int, h RemoteHostSpec) {
			defer func() {
				<-sem
				wg.Done()
			}()
			script := BuildRemoteScript(h)
			argv := []string{
				"ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=8",
				h.SSH, "/bin/sh -c " + shQuote(script),
			}
			text, err := ctx.run(argv, RemoteSSHTimeout)
			if err != nil {
				results[idx] = hostResult{host: h, reason: truncateStr(err.Error(), 200)}
				return
			}
			rNow, secs, pErr := ParseRemoteOutput(text)
			if pErr != nil {
				results[idx] = hostResult{host: h, reason: truncateStr(pErr.Error(), 200)}
				return
			}
			results[idx] = hostResult{host: h, remoteNow: rNow, sections: secs}
		}(i, host)
	}
	wg.Wait()

	nowLocal := ctx.now()
	for _, hr := range results {
		if hr.reason != "" {
			out.Notes = append(out.Notes, fmt.Sprintf("%s 连不上，这轮记 unknown：%s", hr.host.Name, hr.reason))
		}
		effectiveNow := nowLocal
		if hr.remoteNow != nil && *hr.remoteNow > 0 {
			effectiveNow = *hr.remoteNow
		}
		for _, s := range hr.host.Services {
			rid, err := planeStore.MakeID("service", RemoteSource, hr.host.Name, s.Label)
			if err != nil {
				continue
			}
			name := s.About
			if name == "" {
				name = s.Label
			}
			out.Resources = append(out.Resources, planeStore.Resource{
				ID:     rid,
				Kind:   "service",
				Name:   name,
				Source: RemoteSource,
				Attrs: map[string]any{
					"host":  hr.host.Name,
					"label": s.Label,
					"repo":  s.Repo,
					"about": s.About,
				},
			})
			if hr.reason != "" {
				out.Signals = append(out.Signals, planeStore.Signal{
					ResourceID: rid,
					TS:         nowLocal,
					Status:     "unknown",
					Detail: map[string]any{
						"reachable": false,
						"group":     "mine",
						"alert":     s.Alert,
						"reason":    "host_unreachable",
						"error":     hr.reason,
					},
				})
				continue
			}
			status, detail := JudgeRemoteService(s, hr.sections[s.Label], effectiveNow)
			var val *float64
			var unit *string
			if age, ok := mapFloat(detail, "heartbeat_age_s"); ok {
				val = &age
				u := "s"
				unit = &u
			}
			out.Signals = append(out.Signals, planeStore.Signal{
				ResourceID: rid,
				TS:         nowLocal,
				Status:     status,
				Value:      val,
				Unit:       unit,
				Detail:     detail,
			})
		}
	}
	return out, nil
}

// ── Remote rule ───────────────────────────────────────────────────────────────

func ruleRemotePushFailing(history []planeStore.Signal) *Verdict {
	if len(history) == 0 {
		return nil
	}
	last := history[len(history)-1]
	push, ok := last.Detail["push"].(map[string]any)
	if !ok || push == nil {
		return nil
	}
	if alert, has := mapBool(last.Detail, "alert"); has && !alert {
		return &Verdict{
			Firing:   false,
			Summary:  "不再告警",
			Evidence: map[string]any{"ts": last.TS, "reason": "alert_off"},
		}
	}
	if failing, _ := mapBool(push, "failing"); failing {
		fails := toStringList(push["fails"])
		return &Verdict{
			Firing:   true,
			Severity: "warning",
			Summary:  fmt.Sprintf("最近 %d 次推送都失败了", len(fails)),
			Evidence: map[string]any{
				"ts":    last.TS,
				"fails": push["fails"],
				"last":  push["last"],
			},
		}
	}
	if lastMap, ok := push["last"].(map[string]any); ok {
		if okVal, _ := mapBool(lastMap, "ok"); okVal {
			return &Verdict{
				Firing:   false,
				Summary:  "推送恢复",
				Evidence: map[string]any{"ts": last.TS, "last": lastMap},
			}
		}
	}
	return nil
}

func init() {
	RegisterCollector(&RemoteCollector{})
	RegisterRule(Rule{Kind: "service", Name: RemotePushFailingRule, Window: 1, Fn: ruleRemotePushFailing})
}
