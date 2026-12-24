package capture

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	"github.com/Zzhihon/knowledge-graph/go/internal/store/plane"
)

const (
	aihotBaseURL = "https://aihot.news/api/v1"
	browserUA    = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0 Safari/537.36"
	maxAIHot     = 100
	extraLimit   = 20000
)

// BriefOptions configures CollectBrief.
type BriefOptions struct {
	Fetch      bool
	Now        time.Time
	AIHotBase  string
	HTTPClient *http.Client
}

// BriefResult describes the written `<vault>/.kg/brief/<date>/input.json`.
type BriefResult struct {
	BriefID string
	File    string
	Data    map[string]any
}

// CollectBrief gathers capture results, touched vault pages, extra files, plane weekly report,
// remote fares, and optional AIHOT items into `<vault>/.kg/brief/<date>/input.json`,
// matching kg/capture/brief.py::collect_brief.
func CollectBrief(ctx context.Context, cfg *Config, opts BriefOptions) (*BriefResult, error) {
	tz := ShanghaiTZ()
	now := opts.Now
	if now.IsZero() {
		now = time.Now().In(tz)
	} else {
		now = now.In(tz)
	}

	root := filepath.Join(cfg.VaultRoot, ".kg", "brief")
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, err
	}

	lastFile := filepath.Join(root, "last.json")
	since := now.Add(-24 * time.Hour)
	if raw, err := os.ReadFile(lastFile); err == nil {
		var prev struct {
			At string `json:"at"`
		}
		if json.Unmarshal(raw, &prev) == nil && prev.At != "" {
			if parsed := parseTimeTZ(prev.At, tz); !parsed.IsZero() {
				since = parsed
			}
		}
	}
	cutoffUnix := since.Unix()

	// 1. Processed capture batches since last brief.
	batches := []string{}
	if entries, err := os.ReadDir(cfg.InboxDir); err == nil {
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, ent := range entries {
			if !ent.IsDir() {
				continue
			}
			resPath := filepath.Join(cfg.InboxDir, ent.Name(), ResultFile)
			if fi, err := os.Stat(resPath); err == nil && !fi.IsDir() && fi.ModTime().Unix() >= cutoffUnix {
				if rel, err := filepath.Rel(cfg.VaultRoot, resPath); err == nil {
					batches = append(batches, filepath.ToSlash(rel))
				}
			}
		}
	}

	day := now.Format("2006-01-02")

	// 2. Extra local files copied in.
	extra := []map[string]any{}
	for _, pattern := range extractBriefExtras(cfg.BriefRaw) {
		p := core.ExpandUser(strings.ReplaceAll(pattern, "{date}", day))
		if raw, err := os.ReadFile(p); err == nil {
			txt := string(raw)
			if utf8.RuneCountInString(txt) > extraLimit {
				txt = string([]rune(txt)[:extraLimit])
			}
			extra = append(extra, map[string]any{"path": p, "content": txt})
		}
	}

	content := map[string]any{
		"date":        day,
		"since":       since.Format(time.RFC3339),
		"batches":     batches,
		"projects":    touchedMarkdown(filepath.Join(cfg.VaultRoot, "07-Projects"), cutoffUnix, cfg.VaultRoot),
		"experiments": touchedMarkdown(filepath.Join(cfg.VaultRoot, "11-Experiments"), 0, cfg.VaultRoot),
		"experiences": touchedMarkdown(filepath.Join(cfg.VaultRoot, "10-Experience"), cutoffUnix, cfg.VaultRoot),
		"extra":       extra,
	}

	if briefBool(cfg.BriefRaw, "plane", true) {
		if pb := buildPlaneBriefBlock(ctx, cfg.VaultRoot, cutoffUnix, now.Unix()); pb != nil {
			content["plane"] = pb
		}
	}
	if briefBool(cfg.BriefRaw, "fares", true) {
		if fb := buildFaresBriefBlock(ctx, cfg.VaultRoot); fb != nil {
			content["fares"] = fb
		}
	}
	if opts.Fetch && briefBool(cfg.BriefRaw, "aihot", true) {
		base := opts.AIHotBase
		if base == "" {
			base = aihotBaseURL
		}
		content["aihot"] = fetchAIHot(ctx, base, since, now, opts.HTTPClient)
	}

	canonical, err := json.Marshal(content)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(canonical)
	briefID := fmt.Sprintf("%s-%s", day, hex.EncodeToString(sum[:])[:10])

	payload := make(map[string]any, len(content)+1)
	payload["id"] = briefID
	for k, v := range content {
		payload[k] = v
	}

	dayDir := filepath.Join(root, day)
	if err := os.MkdirAll(dayDir, 0o755); err != nil {
		return nil, err
	}
	outFile := filepath.Join(dayDir, "input.json")
	rawOut, err := json.MarshalIndent(payload, "", " ")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(outFile+".tmp", rawOut, 0o644); err != nil {
		return nil, err
	}
	if err := os.Rename(outFile+".tmp", outFile); err != nil {
		return nil, err
	}

	lastRaw, _ := json.Marshal(map[string]string{
		"at": now.Format(time.RFC3339),
		"id": briefID,
	})
	_ = os.WriteFile(lastFile, lastRaw, 0o644)

	return &BriefResult{
		BriefID: briefID,
		File:    outFile,
		Data:    payload,
	}, nil
}

func briefBool(m map[string]any, key string, def bool) bool {
	if m == nil {
		return def
	}
	if v, ok := m[key].(bool); ok {
		return v
	}
	return def
}

func extractBriefExtras(m map[string]any) []string {
	if m == nil {
		return nil
	}
	raw, ok := m["extra"]
	if !ok || raw == nil {
		return nil
	}
	switch x := raw.(type) {
	case []string:
		return x
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func touchedMarkdown(folder string, sinceUnix int64, vaultRoot string) []map[string]any {
	out := []map[string]any{}
	info, err := os.Stat(folder)
	if err != nil || !info.IsDir() {
		return out
	}
	var files []string
	_ = filepath.WalkDir(folder, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return nil
		}
		if strings.HasSuffix(strings.ToLower(d.Name()), ".md") {
			files = append(files, path)
		}
		return nil
	})
	sort.Strings(files)
	for _, f := range files {
		fi, err := os.Stat(f)
		if err != nil || fi.ModTime().Unix() < sinceUnix {
			continue
		}
		rel, err := filepath.Rel(vaultRoot, f)
		if err != nil {
			continue
		}
		stem := strings.TrimSuffix(filepath.Base(f), filepath.Ext(f))
		id, title, status := "", stem, ""
		if doc, err := core.ParseFile(f); err == nil {
			id = doc.Meta.ID
			if doc.Meta.Title != "" {
				title = doc.Meta.Title
			}
			status = doc.Meta.Status
		}
		out = append(out, map[string]any{
			"path":   filepath.ToSlash(rel),
			"id":     id,
			"title":  title,
			"status": status,
		})
	}
	return out
}

func buildPlaneBriefBlock(ctx context.Context, vaultRoot string, sinceUnix, nowUnix int64) map[string]any {
	statePath := core.VaultPaths(vaultRoot).StateDB
	st, err := plane.OpenReadOnly(ctx, statePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return map[string]any{"error": err.Error()}
	}
	defer st.Close()

	allInc, err := st.ListIncidents(ctx, plane.IncidentFilter{Limit: 500})
	if err != nil {
		return map[string]any{"error": err.Error()}
	}
	incidents := make([]map[string]any, 0)
	retros := make([]map[string]any, 0)
	// Reverse to oldest-first matching `ORDER BY opened_at`.
	for i := len(allInc) - 1; i >= 0; i-- {
		inc := allInc[i]
		openedInWindow := inc.OpenedAt >= sinceUnix
		closedInWindow := inc.ClosedAt != nil && *inc.ClosedAt >= sinceUnix
		if !openedInWindow && !closedInWindow {
			continue
		}
		var mins any
		if inc.ClosedAt != nil {
			mins = int(math.Round(float64(*inc.ClosedAt-inc.OpenedAt) / 60.0))
		}
		row := map[string]any{
			"id":          inc.ID,
			"resource_id": inc.ResourceID,
			"rule":        inc.Rule,
			"severity":    inc.Severity,
			"summary":     inc.Summary,
			"opened_at":   inc.OpenedAt,
			"closed_at":   inc.ClosedAt,
			"entry_id":    inc.EntryID,
			"minutes":     mins,
		}
		incidents = append(incidents, row)
		if inc.EntryID != nil && *inc.EntryID != "" {
			var relPath any
			cand := filepath.Join(vaultRoot, "03-Debug", *inc.EntryID+".md")
			if fileExists(cand) {
				relPath = "03-Debug/" + *inc.EntryID + ".md"
			}
			retros = append(retros, map[string]any{
				"incident": inc.ID,
				"entry_id": *inc.EntryID,
				"path":     relPath,
			})
		}
	}

	healCfg, _ := core.LoadHealConfig(vaultRoot)
	weekMD := buildWeeklyMarkdown(ctx, st, healCfg, nowUnix, 7)

	return map[string]any{
		"incidents": incidents,
		"retros":    retros,
		"week":      weekMD,
	}
}

func buildWeeklyMarkdown(ctx context.Context, st *plane.Store, healCfg *core.HealConfig, nowUnix int64, days int) string {
	tz := ShanghaiTZ()
	end := nowUnix
	start := nowUnix - int64(days)*plane.Day
	windowMin := float64(end-start) / 60.0

	allInc, _ := st.ListIncidents(ctx, plane.IncidentFilter{Limit: 2000})
	incByRes := make(map[string][]plane.Incident)
	for _, inc := range allInc {
		if inc.OpenedAt < end && (inc.ClosedAt == nil || *inc.ClosedAt > start) {
			incByRes[inc.ResourceID] = append(incByRes[inc.ResourceID], inc)
		}
	}
	resources, _ := st.ListResources(ctx, plane.ResourceFilter{IncludeGone: true})

	type rowReport struct {
		id         string
		name       string
		avail      *float64
		incidents  int
		incMin     float64
		spentMin   float64
		budgetMin  float64
		budgetLeft float64
		target     float64
		rules      []string
	}
	var rows []rowReport
	for _, r := range resources {
		incs := incByRes[r.ID]
		hasSerious := false
		for _, inc := range incs {
			if inc.Severity != "info" {
				hasSerious = true
				break
			}
		}
		isLine := r.Kind == "egress" && strings.Count(r.ID, ":") == 1
		grp, _ := r.Attrs["group"].(string)
		isMine := r.Kind == "service" && grp == "mine"
		live := r.GoneAt == nil || *r.GoneAt > start
		if !hasSerious && !((isLine || isMine) && live) {
			continue
		}

		var totalSpan int64
		var seriousSpans [][2]int64
		ruleSet := make(map[string]struct{})
		for _, inc := range incs {
			a := inc.OpenedAt
			if a < start {
				a = start
			}
			b := end
			if inc.ClosedAt != nil && *inc.ClosedAt < b {
				b = *inc.ClosedAt
			}
			if b > a {
				totalSpan += b - a
				if inc.Severity != "info" {
					seriousSpans = append(seriousSpans, [2]int64{a, b})
				}
			}
			ruleSet[inc.Rule] = struct{}{}
		}
		rules := make([]string, 0, len(ruleSet))
		for rl := range ruleSet {
			rules = append(rules, rl)
		}
		sort.Strings(rules)

		avail, _, _ := st.ReportAvailability(ctx, r.ID, start, end)
		target := 0.99
		if healCfg != nil && healCfg.SLO != nil {
			if t, ok := healCfg.SLO[r.Kind]; ok {
				target = t
			} else if t, ok := healCfg.SLO["default"]; ok {
				target = t
			}
		}
		incMin := math.Round(float64(totalSpan)/60.0*10) / 10
		spentMin := math.Round(float64(unionSpans(seriousSpans))/60.0*10) / 10
		budgetMin := math.Round(windowMin*(1.0-target)*10) / 10
		bLeft := 0.0
		if budgetMin > 0 {
			bLeft = math.Max(0, 1.0-spentMin/budgetMin)
		}
		rows = append(rows, rowReport{
			id:         r.ID,
			name:       r.Name,
			avail:      avail,
			incidents:  len(incs),
			incMin:     incMin,
			spentMin:   spentMin,
			budgetMin:  budgetMin,
			budgetLeft: bLeft,
			target:     target,
			rules:      rules,
		})
	}

	sort.Slice(rows, func(i, j int) bool {
		if rows[i].budgetLeft != rows[j].budgetLeft {
			return rows[i].budgetLeft < rows[j].budgetLeft
		}
		ai, aj := 2.0, 2.0
		if rows[i].avail != nil {
			ai = *rows[i].avail
		}
		if rows[j].avail != nil {
			aj = *rows[j].avail
		}
		if ai != aj {
			return ai < aj
		}
		return rows[i].id < rows[j].id
	})

	startStr := time.Unix(start, 0).In(tz).Format("01-02")
	endStr := time.Unix(end, 0).In(tz).Format("01-02")
	totalInc := 0
	var burnt []string
	for _, r := range rows {
		totalInc += r.incidents
		if r.spentMin > r.budgetMin {
			lbl := r.name
			if lbl == "" {
				lbl = r.id
			}
			burnt = append(burnt, lbl)
		}
	}
	burntMsg := "；没有资源用完错误预算"
	if len(burnt) > 0 {
		burntMsg = "；错误预算用完：" + strings.Join(burnt, "、")
	}

	lines := []string{
		fmt.Sprintf("### 管控面周报（%s → %s）", startStr, endStr),
		"",
		fmt.Sprintf("%d 个资源，事故 %d 次%s。", len(rows), totalInc, burntMsg),
		"",
		"| 资源 | 可用性 | 事故 | 事故时长 | 错误预算剩余 | 规则 |",
		"|---|---:|---:|---:|---:|---|",
	}
	for _, r := range rows {
		lbl := r.name
		if lbl == "" {
			lbl = r.id
		}
		pct := "—"
		if r.avail != nil {
			pct = fmt.Sprintf("%.2f%%", *r.avail*100)
		}
		rlStr := "—"
		if len(r.rules) > 0 {
			rlStr = strings.Join(r.rules, "、")
		}
		lines = append(lines, fmt.Sprintf(
			"| %s `%s` | %s | %d | %g 分钟 | %.0f%%（%g/%g 分钟，目标 %g%%） | %s |",
			lbl, r.id, pct, r.incidents, r.incMin, r.budgetLeft*100, r.spentMin, r.budgetMin, r.target*100, rlStr,
		))
	}
	lines = append(lines, "", "可用性不计休眠和未知时段；错误预算只算 warning / critical 事故的时长。")
	return strings.Join(lines, "\n") + "\n"
}

func unionSpans(spans [][2]int64) int64 {
	if len(spans) == 0 {
		return 0
	}
	sort.Slice(spans, func(i, j int) bool {
		if spans[i][0] != spans[j][0] {
			return spans[i][0] < spans[j][0]
		}
		return spans[i][1] < spans[j][1]
	})
	var total int64
	curStart, curEnd := spans[0][0], spans[0][1]
	for _, sp := range spans[1:] {
		if sp[0] > curEnd {
			total += curEnd - curStart
			curStart, curEnd = sp[0], sp[1]
		} else if sp[1] > curEnd {
			curEnd = sp[1]
		}
	}
	total += curEnd - curStart
	return total
}

func buildFaresBriefBlock(ctx context.Context, vaultRoot string) any {
	statePath := core.VaultPaths(vaultRoot).StateDB
	st, err := plane.OpenReadOnly(ctx, statePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return map[string]any{"error": err.Error()}
	}
	defer st.Close()

	resList, err := st.ListResources(ctx, plane.ResourceFilter{Kind: "service", Source: "remote"})
	if err != nil {
		return map[string]any{"error": err.Error()}
	}
	var out []map[string]any
	for _, r := range resList {
		sigs, err := st.ListSignals(ctx, r.ID, nil, nil, 1)
		if err != nil || len(sigs) == 0 {
			continue
		}
		last := sigs[len(sigs)-1]
		if last.Detail == nil {
			continue
		}
		_, hasFares := last.Detail["fares"]
		_, hasErr := last.Detail["fares_error"]
		if !hasFares && !hasErr {
			continue
		}
		item := map[string]any{
			"resource": r.ID,
			"name":     r.Name,
			"ts":       last.TS,
			"status":   last.Status,
			"fares":    last.Detail["fares"],
		}
		if item["fares"] == nil {
			item["fares"] = []any{}
		}
		if hasErr {
			item["error"] = last.Detail["fares_error"]
		}
		out = append(out, item)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func fetchAIHot(ctx context.Context, baseURL string, since, now time.Time, client *http.Client) map[string]any {
	out := make(map[string]any)
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	base := strings.TrimRight(baseURL, "/")

	doGet := func(targetURL string) (map[string]any, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", browserUA)
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		if err != nil {
			return nil, err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, err
		}
		return m, nil
	}

	if dailyResp, err := doGet(base + "/dailies/latest"); err != nil {
		out["daily_error"] = clipPlain(err.Error(), 300)
	} else if rep, ok := dailyResp["report"]; ok {
		out["daily"] = rep
	} else {
		out["daily_error"] = "missing report field"
	}

	window := "7d"
	if now.Sub(since) <= 24*time.Hour {
		window = "24h"
	}
	items := make([]map[string]any, 0)
	cursor := ""
	for len(items) < maxAIHot {
		q := url.Values{"mode": {"selected"}, "limit": {"50"}, "window": {window}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		page, err := doGet(base + "/items?" + q.Encode())
		if err != nil {
			out["items_error"] = clipPlain(err.Error(), 300)
			break
		}
		rawItems, _ := page["items"].([]any)
		freshCount := 0
		for _, it := range rawItems {
			m, ok := it.(map[string]any)
			if !ok {
				continue
			}
			if itemPublishedAfter(m, since) {
				freshCount++
				items = append(items, formatAIHotItem(m))
			}
		}
		paging, _ := page["page"].(map[string]any)
		hasMore, _ := paging["hasMore"].(bool)
		nextCursor, _ := paging["nextCursor"].(string)
		if freshCount < len(rawItems) || !hasMore || nextCursor == "" {
			break
		}
		cursor = nextCursor
	}
	if len(items) > maxAIHot {
		items = items[:maxAIHot]
	}
	out["items"] = items
	return out
}

func itemPublishedAfter(m map[string]any, since time.Time) bool {
	raw, _ := m["publishedAt"].(string)
	if strings.TrimSpace(raw) == "" {
		return true
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, raw); err == nil {
			return !t.Before(since)
		}
	}
	return true
}

func formatAIHotItem(raw map[string]any) map[string]any {
	links, _ := raw["links"].(map[string]any)
	src, _ := raw["source"].(map[string]any)
	u := strField(links, "original")
	if u == "" {
		u = strField(links, "aihot")
	}
	return map[string]any{
		"title":       strField(raw, "title"),
		"summary":     strField(raw, "summary"),
		"reason":      strField(raw, "reason"),
		"category":    strField(raw, "category"),
		"source":      strField(src, "name"),
		"url":         u,
		"publishedAt": strField(raw, "publishedAt"),
		"score":       raw["score"],
	}
}
