package plane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	planeStore "github.com/Zzhihon/knowledge-graph/go/internal/store/plane"
)

const IndexMaxAgeS = 2 * planeStore.Day

var healthWords = map[string]string{
	"up":      "正常",
	"down":    "异常",
	"asleep":  "休眠",
	"unknown": "未知",
	"stale":   "过期",
}

// ── Health projection (`kg plane health`) ─────────────────────────────────────

// HealthPill matches kg/plane/queries.py::plane_health items (`egress`, `services`, `index`).
type HealthPill struct {
	ID           string   `json:"id"`
	Label        string   `json:"label"`
	Count        *int     `json:"count,omitempty"`
	Status       string   `json:"status"`
	Text         string   `json:"text"`
	Down         []string `json:"down,omitempty"`
	Availability *float64 `json:"availability"`
	Last         *int64   `json:"last"`
	Period       int64    `json:"period,omitempty"`
	Stale        bool     `json:"stale"`
	Pending      *int     `json:"pending,omitempty"`
	Reason       string   `json:"reason,omitempty"`
}

func buildIndexHealthPill(vault string, now int64) HealthPill {
	pill := HealthPill{
		ID:    "index",
		Label: "索引",
	}
	statusPath := IndexStatusPath(vault)
	rawBytes, err := os.ReadFile(statusPath)
	if errors.Is(err, os.ErrNotExist) {
		if _, dbErr := os.Stat(core.VaultPaths(vault).VaultDB); errors.Is(dbErr, os.ErrNotExist) {
			pill.Status = "unknown"
			pill.Text = healthWords["unknown"]
			pill.Reason = "还没有成功建过索引的记录"
			return pill
		}
		pill.Status = "unknown"
		pill.Text = healthWords["unknown"]
		pill.Reason = "还没有成功建过索引的记录"
		return pill
	}
	if err != nil {
		pill.Status = "down"
		pill.Text = healthWords["down"]
		pill.Reason = truncateStr("读不了索引状态："+err.Error(), 400)
		return pill
	}
	var m map[string]any
	if err := json.Unmarshal(rawBytes, &m); err != nil {
		pill.Status = "down"
		pill.Text = healthWords["down"]
		pill.Reason = truncateStr("读不了索引状态："+err.Error(), 400)
		return pill
	}

	last := parseFlexTime(m["last_success"])
	pill.Last = last
	if okVal, hasOK := mapBool(m, "ok"); hasOK && !okVal {
		why := "上次建索引失败"
		if errMap, ok := m["error"].(map[string]any); ok {
			if msg := mapString(errMap, "message"); msg != "" {
				why = msg
			}
		}
		pill.Status = "down"
		pill.Text = healthWords["down"]
		pill.Reason = truncateStr(why, 200)
		return pill
	}
	staleMark, _ := mapBool(m, "stale")
	since, _ := mapInt64(m, "since")
	if staleMark && (last == nil || *last < since) {
		why := mapString(m, "reason")
		if why == "" {
			why = "事故把索引标成过期"
		}
		pill.Status = "stale"
		pill.Text = healthWords["stale"]
		pill.Reason = truncateStr(why, 200)
		return pill
	}
	if last == nil {
		pill.Status = "unknown"
		pill.Text = healthWords["unknown"]
		pill.Reason = "还没有成功建过索引的记录"
		return pill
	}
	if now-*last > IndexMaxAgeS {
		pill.Status = "stale"
		pill.Text = healthWords["stale"]
		pill.Reason = fmt.Sprintf("%d 天没有成功更新", (now-*last)/planeStore.Day)
		return pill
	}
	pill.Status = "up"
	pill.Text = healthWords["up"]
	return pill
}

// QueryPlaneHealth returns the egress, local services, and index health pills
// using strictly read-only SQLite access.
func QueryPlaneHealth(ctx context.Context, vault string, now int64) ([]HealthPill, error) {
	if now <= 0 {
		now = time.Now().Unix()
	}
	planeCfg, _ := core.LoadPlaneConfig(vault)
	var keyServices []string
	if planeCfg != nil {
		keyServices = planeCfg.Overview.KeyServices
	}

	dbPath := core.VaultPaths(vault).StateDB
	openPath := dbPath
	if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
		openPath = ":memory:"
	}
	st, err := planeStore.OpenReadOnly(ctx, openPath)
	if err != nil {
		return nil, err
	}
	defer st.Close()

	groups, err := st.QueryHealth(ctx, keyServices, now)
	if err != nil {
		return nil, err
	}
	pills := make([]HealthPill, 0, len(groups)+1)
	for _, g := range groups {
		cnt := g.Count
		pills = append(pills, HealthPill{
			ID:           g.ID,
			Label:        g.Label,
			Count:        &cnt,
			Status:       g.Status,
			Text:         g.Text,
			Down:         g.Down,
			Availability: g.Availability,
			Last:         g.Last,
			Period:       g.Period,
			Stale:        g.Stale,
			Reason:       g.Reason,
		})
	}
	pills = append(pills, buildIndexHealthPill(vault, now))
	return pills, nil
}

// FormatHealthText renders human-readable plane health summary lines.
func FormatHealthText(pills []HealthPill) string {
	var lines []string
	for _, p := range pills {
		extra := ""
		if p.Availability != nil {
			extra += fmt.Sprintf(" · 可用性 %.2f%%", *p.Availability*100)
		}
		if len(p.Down) > 0 {
			extra += " · 异常：" + strings.Join(p.Down, "、")
		}
		if p.Stale {
			extra += " · 数据过期"
		}
		if p.Reason != "" {
			extra += " · " + p.Reason
		}
		cntPart := ""
		if p.Count != nil {
			cntPart = fmt.Sprintf("（%d 个）", *p.Count)
		}
		lines = append(lines, fmt.Sprintf("%s%s：%s [%s]%s", p.Label, cntPart, p.Text, p.Status, extra))
	}
	return strings.Join(lines, "\n") + "\n"
}

// ── Status projection (`kg plane status`) ─────────────────────────────────────

type SourceStatusView struct {
	Source   string         `json:"source"`
	Count    int            `json:"count"`
	Statuses map[string]int `json:"statuses"`
	LastSeen int64          `json:"last_seen"`
}

type PlaneStatusView struct {
	DBPath        string                `json:"db_path"`
	Exists        bool                  `json:"exists"`
	LiveCount     int                   `json:"live_count"`
	GoneCount     int                   `json:"gone_count"`
	Sources       []SourceStatusView    `json:"sources"`
	OpenIncidents []planeStore.Incident `json:"open_incidents"`
	Collectors    []string              `json:"collectors"`
}

func QueryPlaneStatus(ctx context.Context, vault string) (PlaneStatusView, error) {
	dbPath := core.VaultPaths(vault).StateDB
	view := PlaneStatusView{
		DBPath:     dbPath,
		Collectors: CollectorNames(),
	}
	if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
		return view, nil
	}
	view.Exists = true
	st, err := planeStore.OpenReadOnly(ctx, dbPath)
	if err != nil {
		return view, err
	}
	defer st.Close()

	allRes, err := st.ListResources(ctx, planeStore.ResourceFilter{IncludeGone: true})
	if err != nil {
		return view, err
	}
	bySource := map[string]*SourceStatusView{}
	for _, r := range allRes {
		if r.GoneAt != nil {
			view.GoneCount++
			continue
		}
		view.LiveCount++
		sv := bySource[r.Source]
		if sv == nil {
			sv = &SourceStatusView{Source: r.Source, Statuses: map[string]int{}}
			bySource[r.Source] = sv
		}
		sv.Count++
		stStr := "无信号"
		if r.Status != nil && *r.Status != "" {
			stStr = *r.Status
		}
		sv.Statuses[stStr]++
		if r.LastSeen > sv.LastSeen {
			sv.LastSeen = r.LastSeen
		}
	}
	srcNames := make([]string, 0, len(bySource))
	for k := range bySource {
		srcNames = append(srcNames, k)
	}
	sort.Strings(srcNames)
	for _, k := range srcNames {
		view.Sources = append(view.Sources, *bySource[k])
	}

	openIncs, err := st.ListIncidents(ctx, planeStore.IncidentFilter{OpenOnly: true})
	if err != nil {
		return view, err
	}
	view.OpenIncidents = openIncs
	return view, nil
}

func formatAgo(ts int64, now int64) string {
	if ts <= 0 {
		return "从未"
	}
	mins := (now - ts) / 60
	if mins < 60 {
		return fmt.Sprintf("%d 分钟前", mins)
	}
	if mins < 48*60 {
		return fmt.Sprintf("%d 小时前", mins/60)
	}
	return fmt.Sprintf("%d 天前", mins/1440)
}

func FormatPlaneStatusText(view PlaneStatusView, now int64) string {
	if now <= 0 {
		now = time.Now().Unix()
	}
	if !view.Exists {
		return fmt.Sprintf("状态库还没建：%s（先跑 kg plane collect <采集器>）\n采集器：%s\n",
			view.DBPath, strings.Join(view.Collectors, ", "))
	}
	var lines []string
	lines = append(lines, fmt.Sprintf("状态库 %s：%d 个资源在线，%d 个已消失", view.DBPath, view.LiveCount, view.GoneCount))
	for _, src := range view.Sources {
		keys := make([]string, 0, len(src.Statuses))
		for k := range src.Statuses {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s %d", k, src.Statuses[k]))
		}
		lines = append(lines, fmt.Sprintf("  %s：%d 个，%s；上次采集 %s", src.Source, src.Count, strings.Join(parts, "，"), formatAgo(src.LastSeen, now)))
	}
	if len(view.OpenIncidents) == 0 {
		lines = append(lines, "未关闭的事故：无")
	} else {
		lines = append(lines, fmt.Sprintf("未关闭的事故：%d", len(view.OpenIncidents)))
		for _, inc := range view.OpenIncidents {
			lines = append(lines, fmt.Sprintf("  [%s] %s %s（%s开）", inc.Severity, inc.ResourceID, inc.Summary, formatAgo(inc.OpenedAt, now)))
		}
	}
	lines = append(lines, "采集器："+strings.Join(view.Collectors, ", "))
	return strings.Join(lines, "\n") + "\n"
}

// ── Weekly availability & error budget report (`kg plane report`) ─────────────

type ResourceReport struct {
	ID              string   `json:"id"`
	Kind            string   `json:"kind"`
	Name            string   `json:"name"`
	Availability    *float64 `json:"availability"`
	Readings        int      `json:"readings"`
	Incidents       int      `json:"incidents"`
	IncidentMinutes float64  `json:"incident_minutes"`
	SpentMinutes    float64  `json:"spent_minutes"`
	BudgetMinutes   float64  `json:"budget_minutes"`
	BudgetLeft      float64  `json:"budget_left"`
	Target          float64  `json:"target"`
	Rules           []string `json:"rules"`
}

func unionSpanSeconds(spans [][2]int64) int64 {
	if len(spans) == 0 {
		return 0
	}
	ordered := make([][2]int64, len(spans))
	copy(ordered, spans)
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i][0] != ordered[j][0] {
			return ordered[i][0] < ordered[j][0]
		}
		return ordered[i][1] < ordered[j][1]
	})
	var total int64
	curStart, curEnd := ordered[0][0], ordered[0][1]
	for _, sp := range ordered[1:] {
		if sp[0] > curEnd {
			if curEnd > curStart {
				total += curEnd - curStart
			}
			curStart, curEnd = sp[0], sp[1]
		} else if sp[1] > curEnd {
			curEnd = sp[1]
		}
	}
	if curEnd > curStart {
		total += curEnd - curStart
	}
	return total
}

func round1(v float64) float64 {
	return math.Round(v*10) / 10
}

// BuildWeeklyReport computes sample-weighted availability and error budget per resource,
// matching kg/plane/heal/report.py::weekly_report.
func BuildWeeklyReport(ctx context.Context, st *planeStore.Store, cfg HealConfig, now int64, days int) ([]ResourceReport, error) {
	if now <= 0 {
		now = time.Now().Unix()
	}
	if days <= 0 {
		days = 7
	}
	end := now
	start := now - int64(days)*planeStore.Day
	windowMin := float64(end-start) / 60.0

	overlapping, err := ListOverlappingIncidents(ctx, st, start, end)
	if err != nil {
		return nil, err
	}
	byRes := map[string][]planeStore.Incident{}
	for _, inc := range overlapping {
		byRes[inc.ResourceID] = append(byRes[inc.ResourceID], inc)
	}

	allRes, err := st.ListResources(ctx, planeStore.ResourceFilter{IncludeGone: true})
	if err != nil {
		return nil, err
	}

	var chosen []planeStore.Resource
	for _, r := range allRes {
		incs := byRes[r.ID]
		hasSerious := false
		for _, inc := range incs {
			if inc.Severity != "info" {
				hasSerious = true
				break
			}
		}
		isLine := r.Kind == "egress" && strings.Count(r.ID, ":") == 1
		isMine := r.Kind == "service" && mapString(r.Attrs, "group") == "mine"
		live := r.GoneAt == nil || *r.GoneAt > start
		if hasSerious || ((isLine || isMine) && live) {
			chosen = append(chosen, r)
		}
	}

	out := make([]ResourceReport, 0, len(chosen))
	for _, r := range chosen {
		incs := byRes[r.ID]
		var (
			allSpanSum int64
			serious    [][2]int64
			ruleSet    = map[string]bool{}
		)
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
				allSpanSum += b - a
				if inc.Severity != "info" {
					serious = append(serious, [2]int64{a, b})
				}
			}
			ruleSet[inc.Rule] = true
		}

		avail, readings, err := st.ReportAvailability(ctx, r.ID, start, end)
		if err != nil {
			return nil, err
		}
		target := cfg.SLOFor(r.Kind)
		incMin := round1(float64(allSpanSum) / 60.0)
		spentMin := round1(float64(unionSpanSeconds(serious)) / 60.0)
		budgetMin := round1(windowMin * (1.0 - target))
		budgetLeft := 0.0
		if budgetMin > 0 {
			budgetLeft = 1.0 - spentMin/budgetMin
			if budgetLeft < 0 {
				budgetLeft = 0
			}
		}

		out = append(out, ResourceReport{
			ID:              r.ID,
			Kind:            r.Kind,
			Name:            r.Name,
			Availability:    avail,
			Readings:        readings,
			Incidents:       len(incs),
			IncidentMinutes: incMin,
			SpentMinutes:    spentMin,
			BudgetMinutes:   budgetMin,
			BudgetLeft:      budgetLeft,
			Target:          target,
			Rules:           sortedKeys(ruleSet),
		})
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].BudgetLeft != out[j].BudgetLeft {
			return out[i].BudgetLeft < out[j].BudgetLeft
		}
		ai := 2.0
		if out[i].Availability != nil {
			ai = *out[i].Availability
		}
		aj := 2.0
		if out[j].Availability != nil {
			aj = *out[j].Availability
		}
		if ai != aj {
			return ai < aj
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func formatPct(v *float64) string {
	if v == nil {
		return "—"
	}
	return fmt.Sprintf("%.2f%%", *v*100)
}

// ReportToMarkdown renders the weekly availability report matching kg/plane/heal/report.py::to_markdown.
func ReportToMarkdown(rows []ResourceReport, now int64, days int) string {
	if now <= 0 {
		now = time.Now().Unix()
	}
	if days <= 0 {
		days = 7
	}
	startStr := time.Unix(now-int64(days)*planeStore.Day, 0).In(shanghaiTZ).Format("01-02")
	endStr := time.Unix(now, 0).In(shanghaiTZ).Format("01-02")

	totalInc := 0
	var burnt []string
	for _, r := range rows {
		totalInc += r.Incidents
		if r.SpentMinutes > r.BudgetMinutes {
			label := r.Name
			if label == "" {
				label = r.ID
			}
			burnt = append(burnt, label)
		}
	}

	budgetNote := "；没有资源用完错误预算"
	if len(burnt) > 0 {
		budgetNote = "；错误预算用完：" + strings.Join(burnt, "、")
	}
	lines := []string{
		fmt.Sprintf("### 管控面周报（%s → %s）", startStr, endStr),
		"",
		fmt.Sprintf("%d 个资源，事故 %d 次%s。", len(rows), totalInc, budgetNote),
		"",
		"| 资源 | 可用性 | 事故 | 事故时长 | 错误预算剩余 | 规则 |",
		"|---|---:|---:|---:|---:|---|",
	}
	for _, r := range rows {
		label := r.Name
		if label == "" {
			label = r.ID
		}
		rulesStr := "—"
		if len(r.Rules) > 0 {
			rulesStr = strings.Join(r.Rules, "、")
		}
		lines = append(lines, fmt.Sprintf(
			"| %s `%s` | %s | %d | %g 分钟 | %.0f%%（%g/%g 分钟，目标 %g%%） | %s |",
			label, r.ID, formatPct(r.Availability), r.Incidents, r.IncidentMinutes,
			r.BudgetLeft*100, r.SpentMinutes, r.BudgetMinutes, r.Target*100, rulesStr,
		))
	}
	lines = append(lines, "", "可用性不计休眠和未知时段；错误预算只算 warning / critical 事故的时长。")
	return strings.Join(lines, "\n") + "\n"
}

// ── Compaction & Vacuum (`kg plane compact`) ──────────────────────────────────

// CompactPlaneStore performs hourly rollup compaction and optional VACUUM.
func CompactPlaneStore(ctx context.Context, dbPath string, rawDays, keepDays int, vacuum bool, now int64) (planeStore.CompactResult, error) {
	if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
		return planeStore.CompactResult{}, fmt.Errorf("状态库还没建：%s", dbPath)
	}
	st, err := planeStore.Open(ctx, dbPath)
	if err != nil {
		return planeStore.CompactResult{}, err
	}
	defer st.Close()

	res, err := st.Compact(ctx, planeStore.CompactOptions{
		Now:         now,
		RawDays:     rawDays,
		KeepDays:    keepDays,
		VacuumAfter: vacuum,
	})
	if err != nil {
		return res, err
	}
	// If the caller explicitly passed --vacuum, reclaim existing freelist pages
	// even when no additional rows were folded/dropped in this invocation.
	if vacuum && !res.Vacuumed {
		v, vErr := st.Vacuum(ctx)
		if vErr != nil {
			return res, vErr
		}
		res.Vacuumed = v
	}
	return res, nil
}
