package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Zzhihon/knowledge-graph/go/internal/capture"
	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	"github.com/Zzhihon/knowledge-graph/go/internal/retrieval"
	"github.com/Zzhihon/knowledge-graph/go/internal/store/plane"
)

const (
	indexMaxAge      = 2 * plane.Day
	egressAvailDays  = 30
	egressMaxSignals = egressAvailDays*1440 + 1000
	egressGapFactor  = 2.5
	egressWakeGrace  = 120
	logTailBytes     = 64 * 1024
	fareTrendDays    = 7
	expiringWindow   = 3 * plane.Day
)

var (
	worstStatusRank = map[string]int{
		"down": 0, "degraded": 1, "unknown": 2, "asleep": 3, "up": 4,
	}
	urgencyRank = map[string]int{
		"critical": 0, "card": 1, "warning": 2, "info": 3, "session": 4,
	}
	statusWordZH = map[string]string{
		"up": "正常", "down": "异常", "asleep": "休眠", "unknown": "未知", "stale": "过期",
	}
	previewTypes = map[string]string{
		".html":     "text/html",
		".htm":      "text/html",
		".md":       "text/plain",
		".markdown": "text/plain",
		".txt":      "text/plain",
	}
	dailyLeadRE   = regexp.MustCompile(`(?m)^>\s*(?:一句话[：:]\s*)?(.+)$`)
	createdDateRE = regexp.MustCompile(`(?m)^created:\s*['"]?(\d{4}-\d{2}-\d{2})`)
	markupStripRE = regexp.MustCompile("^[" + `\s#>*\-` + "`|]+|[*`]+")
	fareDateRE    = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2})?$`)
)

func (s *Server) registerPlaneRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/overview", s.handleOverview)

	mux.HandleFunc("GET /api/plane/health", s.handlePlaneHealth)
	mux.HandleFunc("GET /api/plane/resources", s.handlePlaneResources)
	mux.HandleFunc("GET /api/plane/resources/{id...}", s.handlePlaneResource)
	mux.HandleFunc("GET /api/plane/signals", s.handlePlaneSignals)
	mux.HandleFunc("GET /api/plane/projects", s.handlePlaneProjects)
	mux.HandleFunc("GET /api/plane/sessions", s.handlePlaneSessions)

	mux.HandleFunc("GET /api/plane/services", s.handlePlaneServices)
	mux.HandleFunc("POST /api/plane/services/fares/budget", s.handleFareBudget)
	mux.HandleFunc("GET /api/plane/services/", s.handleServiceSubroute)

	mux.HandleFunc("GET /api/plane/egress", s.handlePlaneEgress)

	mux.HandleFunc("GET /api/artifacts", s.handleArtifactsList)
	mux.HandleFunc("GET /api/artifacts/preview", s.handleArtifactsPreview)
	mux.HandleFunc("GET /api/plane/artifacts", s.handleArtifactsList)
	mux.HandleFunc("GET /api/plane/artifacts/preview", s.handleArtifactsPreview)

	mux.HandleFunc("GET /api/plane/incidents", s.handlePlaneIncidents)
	mux.HandleFunc("GET /api/plane/incidents/board", s.handlePlaneIncidentsBoard)
	mux.HandleFunc("POST /api/plane/heal/undo", s.handlePlaneHealUndo)
}

// ── Overview (`/api/overview`) ────────────────────────────────────────────────

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	nowTime := s.nowFn()
	now := nowTime.Unix()
	local := nowTime.In(capture.ShanghaiTZ())
	today := local.Format("2006-01-02")
	dayStart := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, local.Location())

	hubState, hubErr := s.fetchHubStateRaw(r.Context(), 0)
	var hubErrStr string
	if hubErr != nil {
		hubErrStr = hubErr.Error()
	}

	var openIncidents []plane.Incident
	var incErrStr string
	if st, err := s.getPlaneRO(r.Context()); err == nil {
		if list, lErr := st.ListIncidents(r.Context(), plane.IncidentFilter{OpenOnly: true, Limit: 200}); lErr == nil {
			openIncidents = list
		} else {
			incErrStr = lErr.Error()
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		incErrStr = err.Error()
	}

	board, boardErr := s.buildProjectsBoard(r.Context(), now)
	var boardErrStr string
	if boardErr != nil {
		boardErrStr = boardErr.Error()
	}

	errorsMap := make(map[string]string)
	if hubErrStr != "" {
		errorsMap["hub"] = hubErrStr
	}
	if incErrStr != "" {
		errorsMap["incidents"] = incErrStr
	}
	if boardErrStr != "" {
		errorsMap["sessions"] = boardErrStr
	}

	cards := sliceOfMaps(hubState, "cards")
	waiting := waitingSessionsFromBoard(board)
	attItems := buildAttentionItems(cards, openIncidents, waiting)
	attShown := attItems
	if len(attShown) > 20 {
		attShown = attShown[:20]
	}

	pills := s.buildPlaneHealthPills(r.Context(), now)
	pills = append(pills, buildHubPill(hubState, hubErrStr))

	var incidentsBlock map[string]any
	if incErrStr != "" {
		incidentsBlock = map[string]any{"ok": false, "error": incErrStr}
	} else {
		incidentsBlock = map[string]any{"ok": true, "open": len(openIncidents)}
	}

	var autoBlock map[string]any
	if hubState == nil {
		autoBlock = map[string]any{"ok": false, "error": "读不到中台：" + hubErrStr}
	} else {
		autoBlock = mergeOK(automationToday(hubState))
	}

	var inprogBlock map[string]any
	if boardErr != nil {
		inprogBlock = map[string]any{"ok": false, "error": boardErrStr}
	} else {
		inprogBlock = mergeOK(projectCardsFromBoard(board, 5))
	}

	artList := s.buildArtifactsListing(r.Context(), false)
	artBlock := mergeOK(recentArtifactsSummary(artList, now, 5))

	writeJSON(w, http.StatusOK, map[string]any{
		"now":   now,
		"today": today,
		"attention": map[string]any{
			"ok":     len(errorsMap) == 0,
			"items":  attShown,
			"count":  len(attItems),
			"errors": errorsMap,
		},
		"health":     map[string]any{"ok": true, "pills": pills},
		"incidents":  incidentsBlock,
		"daily":      mergeOK(dailyLeadBlock(s.paths.VaultRoot, today)),
		"automation": autoBlock,
		"fresh":      map[string]any{"ok": true, "count": countFreshToday(s.paths.VaultRoot, today, dayStart)},
		"inprogress": inprogBlock,
		"artifacts":  artBlock,
	})
}

func mergeOK(m map[string]any) map[string]any {
	out := make(map[string]any, len(m)+1)
	out["ok"] = true
	for k, v := range m {
		out[k] = v
	}
	return out
}

func buildAttentionItems(cards []map[string]any, incidents []plane.Incident, sessions []map[string]any) []map[string]any {
	items := make([]map[string]any, 0, len(cards)+len(incidents)+len(sessions))
	for _, inc := range incidents {
		if inc.ClosedAt != nil {
			continue
		}
		urg := inc.Severity
		if _, ok := urgencyRank[urg]; !ok {
			urg = "warning"
		}
		title := inc.Summary
		if title == "" {
			title = inc.Rule
		}
		if title == "" {
			title = "未命名事故"
		}
		items = append(items, map[string]any{
			"kind":    "incident",
			"urgency": urg,
			"id":      inc.ID,
			"title":   title,
			"sub":     fmt.Sprintf("%s · %s", inc.ResourceID, inc.Rule),
			"ts":      inc.OpenedAt,
		})
	}
	for _, card := range cards {
		title := anyStr(card["title"])
		if title == "" {
			title = fmt.Sprintf("卡片 #%v", card["id"])
		}
		items = append(items, map[string]any{
			"kind":    "card",
			"urgency": "card",
			"id":      card["id"],
			"title":   title,
			"sub":     anyStr(card["rule"]),
			"ask":     anyStr(card["kind"]) == "ask",
			"ts":      parseAnyUnix(card["createdAt"]),
		})
	}
	for _, sess := range sessions {
		title := anyStr(sess["title"])
		if title == "" {
			title = "等你回答的会话"
		}
		items = append(items, map[string]any{
			"kind":    "session",
			"urgency": "session",
			"id":      sess["id"],
			"title":   title,
			"sub":     anyStr(sess["project"]),
			"ts":      parseAnyUnix(sess["since"]),
		})
	}
	sort.SliceStable(items, func(i, j int) bool {
		ui := urgencyRank[anyStr(items[i]["urgency"])]
		uj := urgencyRank[anyStr(items[j]["urgency"])]
		if ui != uj {
			return ui < uj
		}
		ti := anyInt64(items[i]["ts"])
		tj := anyInt64(items[j]["ts"])
		if ti != tj {
			return ti < tj
		}
		return fmt.Sprint(items[i]["id"]) < fmt.Sprint(items[j]["id"])
	})
	return items
}

func buildHubPill(state map[string]any, errStr string) map[string]any {
	pill := map[string]any{"id": "hub", "label": "自动化中台", "availability": nil}
	if errStr != "" || state == nil {
		pill["status"] = "down"
		pill["text"] = "异常"
		if errStr == "" {
			errStr = "没有返回"
		}
		pill["reason"] = errStr
		return pill
	}
	agents := sliceOfMaps(state, "agents")
	var off []string
	for _, a := range agents {
		online, _ := a["online"].(bool)
		if !online {
			name := anyStr(a["name"])
			if name == "" {
				name = anyStr(a["id"])
			}
			off = append(off, name)
		}
	}
	status := "up"
	note := fmt.Sprintf("%d 个 Agent 都在线", len(agents))
	if len(off) > 0 {
		status = "down"
		note = fmt.Sprintf("%d/%d 个 Agent 离线", len(off), len(agents))
	}
	downShown := off
	if len(downShown) > 5 {
		downShown = downShown[:5]
	}
	if downShown == nil {
		downShown = []string{}
	}
	pill["status"] = status
	pill["text"] = statusWordZH[status]
	pill["down"] = downShown
	pill["count"] = len(agents)
	pill["stale"] = false
	pill["note"] = note
	return pill
}

func dailyLeadBlock(vaultRoot, today string) map[string]any {
	dates := listDailyDates(vaultRoot)
	if len(dates) == 0 {
		return map[string]any{"date": nil, "today": false, "lead": ""}
	}
	chosen := dates[0]
	for _, d := range dates {
		if d == today {
			chosen = today
			break
		}
	}
	p := filepath.Join(vaultRoot, "00-Index", "Daily", chosen+".md")
	raw, err := os.ReadFile(p)
	lead := ""
	if err == nil {
		head := string(raw)
		if len(head) > 4000 {
			head = head[:4000]
		}
		if m := dailyLeadRE.FindStringSubmatch(head); len(m) == 2 {
			lead = strings.TrimSpace(m[1])
		}
	}
	return map[string]any{"date": chosen, "today": chosen == today, "lead": lead}
}

func countFreshToday(vaultRoot, today string, dayStart time.Time) int {
	n := 0
	for _, md := range retrieval.IterEntryFiles(vaultRoot) {
		fi, err := os.Stat(md)
		if err != nil || fi.ModTime().Before(dayStart) {
			continue
		}
		fh, err := os.Open(md)
		if err != nil {
			continue
		}
		buf := make([]byte, 3000)
		rd, _ := fh.Read(buf)
		_ = fh.Close()
		if m := createdDateRE.FindSubmatch(buf[:rd]); len(m) == 2 && string(m[1]) == today {
			n++
		}
	}
	return n
}

func automationToday(state map[string]any) map[string]any {
	totals, _ := state["totals"].(map[string]any)
	spending, _ := state["spending"].(map[string]any)
	today, _ := spending["today"].(map[string]any)
	return map[string]any{
		"rounds":      anyInt(totals["doneToday"]),
		"running":     anyInt(totals["running"]),
		"cost":        anyFloat(today["cost"]),
		"missingCost": anyInt(today["missingCost"]),
	}
}

func gistText(text string, limit int) string {
	for _, ln := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		clean := strings.TrimSpace(markupStripRE.ReplaceAllString(ln, ""))
		if clean == "" {
			continue
		}
		if utf8.RuneCountInString(clean) <= limit {
			return clean
		}
		return string([]rune(clean)[:limit-1]) + "…"
	}
	return ""
}

func waitingSessionsFromBoard(board map[string]any) []map[string]any {
	if board == nil {
		return nil
	}
	att, _ := board["attention"].(map[string]any)
	waitList := sliceOfMaps(att, "waiting")
	out := make([]map[string]any, 0, len(waitList))
	for _, s := range waitList {
		lu := strings.TrimSpace(anyStr(s["last_user"]))
		firstLine := ""
		if lu != "" {
			firstLine, _, _ = strings.Cut(lu, "\n")
		}
		title := gistText(firstLine, 60)
		if title == "" {
			sid := anyStr(s["session_id"])
			if len(sid) > 8 {
				sid = sid[:8]
			}
			title = "会话 " + sid
		}
		var subParts []string
		if p := anyStr(s["project"]); p != "" {
			subParts = append(subParts, p)
		}
		if wr := anyStr(s["waiting_reason"]); wr != "" {
			subParts = append(subParts, wr)
		}
		since := s["last_agent_ts"]
		if since == nil {
			since = s["last_active"]
		}
		out = append(out, map[string]any{
			"id":      s["id"],
			"title":   title,
			"project": strings.Join(subParts, " · "),
			"since":   since,
		})
	}
	return out
}

func projectCardsFromBoard(board map[string]any, limit int) map[string]any {
	rawProjects := sliceOfMaps(board, "items")
	sorted := make([]map[string]any, len(rawProjects))
	copy(sorted, rawProjects)
	sort.SliceStable(sorted, func(i, j int) bool {
		return anyInt64(sorted[i]["last_action"]) > anyInt64(sorted[j]["last_action"])
	})
	n := len(sorted)
	if n > limit {
		n = limit
	}
	cards := make([]map[string]any, 0, n)
	for _, p := range sorted[:n] {
		lastConc, _ := p["last_conclusion"].(map[string]any)
		sess, _ := p["sessions"].(map[string]any)
		cards = append(cards, map[string]any{
			"id":            p["id"],
			"name":          p["name"],
			"stage":         p["stage"],
			"stage_label":   p["stage_label"],
			"reason":        anyStr(p["reason"]),
			"last_action":   p["last_action"],
			"conclusion":    gistText(anyStr(lastConc["text"]), 120),
			"conclusion_ts": lastConc["ts"],
			"dirty":         anyInt(p["dirty"]),
			"open_prs":      p["open_prs"],
			"waiting":       anyInt(sess["waiting"]),
		})
	}
	stale, _ := board["stale"].(bool)
	return map[string]any{
		"items":        cards,
		"count":        len(rawProjects),
		"stale":        stale,
		"collected_at": board["collected_at"],
	}
}

func recentArtifactsSummary(listing map[string]any, now int64, limit int) map[string]any {
	rawItems := sliceOfMaps(listing, "items")
	live := make([]map[string]any, 0, len(rawItems))
	for _, a := range rawItems {
		if a["gone_at"] == nil {
			live = append(live, a)
		}
	}
	var expiredCnt, expiringCnt, sensCnt, pubSensCnt int
	out := make([]map[string]any, 0, limit)
	for idx, a := range live {
		attrs, _ := a["attrs"].(map[string]any)
		exp := anyInt64(attrs["expires_at"])
		expired := exp > 0 && exp <= now
		expiring := exp > now && exp <= now+expiringWindow
		sensBool, _ := a["sensitive"].(bool)
		pubSens := sensBool && anyStr(attrs["visibility"]) == "public"
		if expired {
			expiredCnt++
		}
		if expiring {
			expiringCnt++
		}
		if sensBool {
			sensCnt++
		}
		if pubSens {
			pubSensCnt++
		}
		if idx < limit {
			title := anyStr(attrs["title"])
			if title == "" {
				title = anyStr(a["name"])
			}
			if title == "" {
				title = anyStr(a["id"])
			}
			upd := attrs["updated_at"]
			if upd == nil {
				upd = a["first_seen"]
			}
			incs := sliceOfMaps(a, "incidents")
			out = append(out, map[string]any{
				"id":               a["id"],
				"title":            title,
				"adapter":          attrs["adapter"],
				"visibility":       attrs["visibility"],
				"project":          attrs["project"],
				"updated":          upd,
				"incidents":        len(incs),
				"expires_at":       attrs["expires_at"],
				"expired":          expired,
				"expiring":         expiring,
				"sensitive":        a["sensitive"],
				"public_sensitive": pubSens,
			})
		}
	}
	return map[string]any{
		"items":            out,
		"count":            len(live),
		"expired":          expiredCnt,
		"expiring":         expiringCnt,
		"sensitive":        sensCnt,
		"public_sensitive": pubSensCnt,
	}
}

// ── Plane Health (`/api/plane/health`) ────────────────────────────────────────

func (s *Server) buildPlaneHealthPills(ctx context.Context, now int64) []map[string]any {
	planeCfg, _ := core.LoadPlaneConfig(s.paths.VaultRoot)
	var keyServices []string
	if planeCfg != nil {
		keyServices = planeCfg.Overview.KeyServices
	}

	var out []map[string]any
	if st, err := s.getPlaneRO(ctx); err == nil {
		if groups, qErr := st.QueryHealth(ctx, keyServices, now); qErr == nil {
			for _, g := range groups {
				raw, _ := json.Marshal(g)
				var m map[string]any
				_ = json.Unmarshal(raw, &m)
				out = append(out, m)
			}
		}
	}
	if len(out) == 0 {
		out = append(out,
			map[string]any{"id": "egress", "label": "出口", "count": 0, "status": "unknown", "text": "未知", "reason": "还没有采集数据", "availability": nil, "last": nil, "stale": false},
			map[string]any{"id": "services", "label": "本地服务", "count": 0, "status": "unknown", "text": "未知", "reason": "还没有采集数据", "availability": nil, "last": nil, "stale": false},
		)
	}
	out = append(out, s.buildIndexPill(now))
	return out
}

func (s *Server) buildIndexPill(now int64) map[string]any {
	ix := retrieval.NewIndexer(s.paths.VaultRoot, s.modelClient)
	status, _ := ix.Status()
	pill := map[string]any{
		"id":           "index",
		"label":        "索引",
		"availability": nil,
		"stale":        false,
	}
	var pendingPtr *int
	var missingMsg string
	if pend, err := ix.Pending(nil); err == nil {
		cnt := pend.Count()
		pendingPtr = &cnt
	} else {
		missingMsg = err.Error()
	}
	pill["pending"] = pendingPtr

	last := parseAnyUnix(status["last_success"])
	if last > 0 {
		pill["last"] = last
	} else {
		pill["last"] = nil
	}

	if missingMsg != "" {
		pill["status"] = "down"
		pill["text"] = statusWordZH["down"]
		pill["reason"] = missingMsg
		return pill
	}
	if okVal, hasOK := status["ok"].(bool); hasOK && !okVal {
		reason := "上次建索引失败"
		if errObj, ok := status["error"].(map[string]any); ok {
			if msg := anyStr(errObj["message"]); msg != "" {
				reason = msg
			}
		}
		pill["status"] = "down"
		pill["text"] = statusWordZH["down"]
		pill["reason"] = clipRunes(reason, 200)
		return pill
	}
	if staleFlag, _ := status["stale"].(bool); staleFlag {
		since := anyInt64(status["since"])
		if last == 0 || last < since {
			reason := anyStr(status["reason"])
			if reason == "" {
				reason = "事故把索引标成过期"
			}
			pill["status"] = "stale"
			pill["text"] = statusWordZH["stale"]
			pill["reason"] = clipRunes(reason, 200)
			return pill
		}
	}
	if last == 0 {
		pill["status"] = "unknown"
		pill["text"] = statusWordZH["unknown"]
		pill["reason"] = "还没有成功建过索引的记录"
		return pill
	}
	if now-last > indexMaxAge {
		pill["status"] = "stale"
		pill["text"] = statusWordZH["stale"]
		pill["reason"] = fmt.Sprintf("%d 天没有成功更新", (now-last)/plane.Day)
		return pill
	}
	pill["status"] = "up"
	pill["text"] = statusWordZH["up"]
	return pill
}

func (s *Server) handlePlaneHealth(w http.ResponseWriter, r *http.Request) {
	now := s.nowFn().Unix()
	pills := s.buildPlaneHealthPills(r.Context(), now)
	openCount := 0
	if st, err := s.getPlaneRO(r.Context()); err == nil {
		if list, lErr := st.ListIncidents(r.Context(), plane.IncidentFilter{OpenOnly: true, Limit: 200}); lErr == nil {
			openCount = len(list)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"now":            now,
		"pills":          pills,
		"open_incidents": openCount,
	})
}

// ── Resources & Signals (`/api/plane/resources`, `/api/plane/signals`) ────────

func (s *Server) handlePlaneResources(w http.ResponseWriter, r *http.Request) {
	kind := strings.TrimSpace(r.URL.Query().Get("kind"))
	source := strings.TrimSpace(r.URL.Query().Get("source"))
	gone := parseBoolQuery(r, "gone")

	st, err := s.getPlaneRO(r.Context())
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"items": []any{}, "count": 0})
		return
	}
	items, err := st.ListResources(r.Context(), plane.ResourceFilter{
		Kind: kind, Source: source, IncludeGone: gone,
	})
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if items == nil {
		items = []plane.Resource{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "count": len(items)})
}

func (s *Server) handlePlaneResource(w http.ResponseWriter, r *http.Request) {
	rid := r.PathValue("id")
	st, err := s.getPlaneRO(r.Context())
	if err != nil {
		writeDetailError(w, http.StatusNotFound, "没有资源 "+rid)
		return
	}
	item, err := st.GetResource(r.Context(), rid)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if item == nil {
		writeDetailError(w, http.StatusNotFound, "没有资源 "+rid)
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (s *Server) handlePlaneSignals(w http.ResponseWriter, r *http.Request) {
	rid := strings.TrimSpace(r.URL.Query().Get("resource"))
	if rid == "" {
		writeDetailError(w, http.StatusUnprocessableEntity, "resource 不能为空")
		return
	}
	sinceVal := s.nowFn().Unix() - plane.Day
	if raw := strings.TrimSpace(r.URL.Query().Get("since")); raw != "" {
		if v, err := strconv.ParseInt(raw, 10, 64); err == nil {
			sinceVal = v
		}
	}
	var untilPtr *int64
	if raw := strings.TrimSpace(r.URL.Query().Get("until")); raw != "" {
		if v, err := strconv.ParseInt(raw, 10, 64); err == nil {
			untilPtr = &v
		}
	}
	limit := parseIntQuery(r, "limit", 2000, 1, 20000)

	st, err := s.getPlaneRO(r.Context())
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"resource": rid, "since": sinceVal, "items": []any{}, "count": 0,
		})
		return
	}
	rows, err := st.ListSignals(r.Context(), rid, &sinceVal, untilPtr, limit)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if rows == nil {
		rows = []plane.Signal{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"resource": rid, "since": sinceVal, "items": rows, "count": len(rows),
	})
}

// ── Projects & Sessions (`/api/plane/projects`, `/api/plane/sessions`) ────────

func flattenSessionResource(r plane.Resource) map[string]any {
	out := make(map[string]any, len(r.Attrs)+3)
	for k, v := range r.Attrs {
		out[k] = v
	}
	out["id"] = r.ID
	if r.Status != nil {
		out["status"] = *r.Status
	} else {
		out["status"] = nil
	}
	out["last_seen"] = r.LastSeen
	return out
}

func freshnessOf(items []map[string]any, now int64) (any, bool) {
	var maxTS int64
	for _, it := range items {
		if ts := anyInt64(it["last_seen"]); ts > maxTS {
			maxTS = ts
		}
	}
	if maxTS == 0 {
		return nil, true
	}
	return maxTS, now-maxTS > 2*plane.SessionsPeriod+60
}

func (s *Server) buildProjectsBoard(ctx context.Context, now int64) (map[string]any, error) {
	st, err := s.getPlaneRO(ctx)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]any{
				"items": []any{}, "count": 0,
				"attention":    map[string]any{"waiting": []any{}, "stalled": []any{}, "waiting_older": 0},
				"collected_at": nil, "stale": true,
			}, nil
		}
		return nil, err
	}
	projRows, err := st.ListResources(ctx, plane.ResourceFilter{Kind: "project", Source: plane.SessionsCollector})
	if err != nil {
		return nil, err
	}
	sessRows, err := st.ListResources(ctx, plane.ResourceFilter{Kind: "session", Source: plane.SessionsCollector})
	if err != nil {
		return nil, err
	}

	projects := make([]map[string]any, 0, len(projRows))
	for _, r := range projRows {
		projects = append(projects, flattenSessionResource(r))
	}
	sessions := make([]map[string]any, 0, len(sessRows))
	for _, r := range sessRows {
		sessions = append(sessions, flattenSessionResource(r))
	}

	stageOrd := map[string]int{"waiting": 0, "active": 1, "stalled": 2, "idle": 3, "done": 4}
	sort.SliceStable(projects, func(i, j int) bool {
		oi, okI := stageOrd[anyStr(projects[i]["stage"])]
		if !okI {
			oi = 9
		}
		oj, okJ := stageOrd[anyStr(projects[j]["stage"])]
		if !okJ {
			oj = 9
		}
		if oi != oj {
			return oi < oj
		}
		return anyInt64(projects[i]["last_action"]) > anyInt64(projects[j]["last_action"])
	})

	waiting := make([]map[string]any, 0)
	totalWaiting := 0
	for _, sess := range sessions {
		if anyStr(sess["state"]) == "waiting" {
			totalWaiting++
			if now-anyInt64(sess["last_active"]) <= plane.WaitingWindow {
				waiting = append(waiting, sess)
			}
		}
	}
	sort.SliceStable(waiting, func(i, j int) bool {
		return anyInt64(waiting[i]["last_active"]) > anyInt64(waiting[j]["last_active"])
	})

	stalled := make([]map[string]any, 0)
	for _, p := range projects {
		if anyStr(p["stage"]) == "stalled" {
			stalled = append(stalled, p)
		}
	}

	allRows := append(append([]map[string]any{}, projects...), sessions...)
	collectedAt, stale := freshnessOf(allRows, now)

	return map[string]any{
		"items": projects,
		"count": len(projects),
		"attention": map[string]any{
			"waiting":       waiting,
			"stalled":       stalled,
			"waiting_older": totalWaiting - len(waiting),
		},
		"collected_at": collectedAt,
		"stale":        stale,
	}, nil
}

func (s *Server) handlePlaneProjects(w http.ResponseWriter, r *http.Request) {
	board, err := s.buildProjectsBoard(r.Context(), s.nowFn().Unix())
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, board)
}

func (s *Server) handlePlaneSessions(w http.ResponseWriter, r *http.Request) {
	project := strings.TrimSpace(r.URL.Query().Get("project"))
	state := strings.TrimSpace(r.URL.Query().Get("state"))
	limit := parseIntQuery(r, "limit", 200, 1, 2000)
	now := s.nowFn().Unix()

	st, err := s.getPlaneRO(r.Context())
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"items": []any{}, "count": 0, "collected_at": nil, "stale": true,
		})
		return
	}
	rows, err := st.ListResources(r.Context(), plane.ResourceFilter{Kind: "session", Source: plane.SessionsCollector})
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}
	all := make([]map[string]any, 0, len(rows))
	matched := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		item := flattenSessionResource(row)
		all = append(all, item)
		if project != "" && anyStr(item["project"]) != project {
			continue
		}
		if state != "" && anyStr(item["state"]) != state {
			continue
		}
		matched = append(matched, item)
	}
	sort.SliceStable(matched, func(i, j int) bool {
		return anyInt64(matched[i]["last_active"]) > anyInt64(matched[j]["last_active"])
	})
	total := len(matched)
	if len(matched) > limit {
		matched = matched[:limit]
	}
	collectedAt, stale := freshnessOf(all, now)
	writeJSON(w, http.StatusOK, map[string]any{
		"items": matched, "count": total, "collected_at": collectedAt, "stale": stale,
	})
}

// ── Services, Logs & Fares (`/api/plane/services*`) ───────────────────────────

func openIncidentsMap(ctx context.Context, st *plane.Store) map[string][]map[string]any {
	out := make(map[string][]map[string]any)
	list, err := st.ListIncidents(ctx, plane.IncidentFilter{OpenOnly: true, Limit: 2000})
	if err != nil {
		return out
	}
	for _, inc := range list {
		out[inc.ResourceID] = append(out[inc.ResourceID], map[string]any{
			"id": inc.ID, "rule": inc.Rule, "severity": inc.Severity,
			"summary": inc.Summary, "opened_at": inc.OpenedAt,
		})
	}
	return out
}

func latestSignalDetail(ctx context.Context, st *plane.Store, rid string) map[string]any {
	sigs, err := st.ListSignals(ctx, rid, nil, nil, 1)
	if err != nil || len(sigs) == 0 || sigs[0].Detail == nil {
		return map[string]any{}
	}
	return sigs[0].Detail
}

func lastRestartTS(ctx context.Context, st *plane.Store, rid string, started any, now int64) any {
	if v := anyInt64(started); v > 0 {
		return v
	}
	since := now - 7*plane.Day
	sigs, err := st.ListSignals(ctx, rid, &since, nil, 500)
	if err != nil {
		return nil
	}
	var prevPID *int64
	var restart *int64
	for _, sig := range sigs {
		if sig.Detail == nil {
			continue
		}
		if rawPID, ok := sig.Detail["pid"]; ok && rawPID != nil {
			pid := anyInt64(rawPID)
			if prevPID != nil && pid != *prevPID {
				ts := sig.TS
				restart = &ts
			}
			p := pid
			prevPID = &p
		}
	}
	if restart != nil {
		return *restart
	}
	return nil
}

func (s *Server) buildServicesPayload(ctx context.Context, st *plane.Store, now int64) map[string]any {
	openBy := openIncidentsMap(ctx, st)
	resources, _ := st.ListResources(ctx, plane.ResourceFilter{Kind: "service", Source: "services"})

	portsOf := make(map[string][]map[string]any)
	rows := make([]map[string]any, 0, len(resources))

	for _, r := range resources {
		a := r.Attrs
		d := latestSignalDetail(ctx, st, r.ID)
		grp := anyStr(a["group"])
		if grp == "" {
			grp = "system"
		}
		cmd := a["command"]
		if cmd == nil {
			if cmds := stringSlice(a["commands"]); len(cmds) > 0 {
				cmd = strings.Join(cmds, "/")
			}
		}
		incs := openBy[r.ID]
		if incs == nil {
			incs = []map[string]any{}
		}
		var statusVal any
		if r.Status != nil {
			statusVal = *r.Status
		}
		var statusTS any
		if r.StatusTS != nil {
			statusTS = *r.StatusTS
		}
		logsSlice, _ := a["logs"].([]any)
		reg, _ := a["registered"].(bool)
		alert, _ := a["alert"].(bool)
		inferred, _ := a["inferred"].(bool)

		item := map[string]any{
			"id": r.ID, "name": r.Name, "manager": a["manager"],
			"label": a["label"], "port": a["port"], "group": grp,
			"status": statusVal, "status_ts": statusTS,
			"about": anyStr(a["about"]), "repo": anyStr(a["repo"]),
			"registered": reg, "alert": alert,
			"mode": a["mode"], "loaded": a["loaded"],
			"command": cmd, "pid": d["pid"], "pids": d["pids"],
			"last_exit": d["last_exit"], "runs": d["runs"], "health": d["health"],
			"expected_port": a["port"], "addresses": a["addresses"], "exposed": a["exposed"],
			"inferred": inferred, "owner": a["owner"],
			"has_log": len(logsSlice) > 0, "first_seen": r.FirstSeen,
			"incidents":    incs,
			"last_restart": lastRestartTS(ctx, st, r.ID, d["started"], now),
		}
		if anyStr(a["manager"]) == "port" && anyStr(a["owner"]) != "" && !reg {
			ownerKey := "service:launchd:" + anyStr(a["owner"])
			portsOf[ownerKey] = append(portsOf[ownerKey], item)
		} else {
			rows = append(rows, item)
		}
	}

	for _, item := range rows {
		id := anyStr(item["id"])
		own := portsOf[id]
		delete(portsOf, id)
		ports := make([]map[string]any, 0, len(own))
		incs, _ := item["incidents"].([]map[string]any)
		for _, p := range own {
			pIncs, _ := p["incidents"].([]map[string]any)
			ports = append(ports, map[string]any{
				"port": p["port"], "addresses": p["addresses"], "exposed": p["exposed"],
				"id": p["id"], "incidents": pIncs,
			})
			incs = append(incs, pIncs...)
		}
		item["ports"] = ports
		item["incidents"] = incs
	}
	for _, left := range portsOf {
		for _, p := range left {
			p["ports"] = []any{}
			rows = append(rows, p)
		}
	}

	sort.SliceStable(rows, func(i, j int) bool {
		incI, _ := rows[i]["incidents"].([]map[string]any)
		incJ, _ := rows[j]["incidents"].([]map[string]any)
		if (len(incI) == 0) != (len(incJ) == 0) {
			return len(incI) > 0
		}
		ri, okI := worstStatusRank[anyStr(rows[i]["status"])]
		if !okI {
			ri = 9
		}
		rj, okJ := worstStatusRank[anyStr(rows[j]["status"])]
		if !okJ {
			rj = 9
		}
		if ri != rj {
			return ri < rj
		}
		regI, _ := rows[i]["registered"].(bool)
		regJ, _ := rows[j]["registered"].(bool)
		if regI != regJ {
			return regI
		}
		return strings.ToLower(anyStr(rows[i]["name"])) < strings.ToLower(anyStr(rows[j]["name"]))
	})

	groups := map[string][]map[string]any{
		"mine":   {},
		"tool":   {},
		"system": {},
	}
	statuses := map[string]int{"down": 0, "degraded": 0, "unknown": 0, "asleep": 0, "up": 0}
	totalInc := 0
	for _, row := range rows {
		g := anyStr(row["group"])
		if _, ok := groups[g]; ok {
			groups[g] = append(groups[g], row)
		}
		if stKey := anyStr(row["status"]); stKey != "" {
			if _, ok := statuses[stKey]; ok {
				statuses[stKey]++
			}
		}
		if incs, ok := row["incidents"].([]map[string]any); ok {
			totalInc += len(incs)
		}
	}

	var maxCollected int64
	for _, r := range resources {
		if r.StatusTS != nil && *r.StatusTS > maxCollected {
			maxCollected = *r.StatusTS
		}
	}
	var collected any
	if maxCollected > 0 {
		collected = maxCollected
	}

	return map[string]any{
		"groups":       groups,
		"count":        len(rows),
		"collected_at": collected,
		"incidents":    totalInc,
		"statuses":     statuses,
		"remote":       buildRemoteServices(ctx, st, openBy),
		"fares":        buildFares(ctx, st, now),
	}
}

func buildRemoteServices(ctx context.Context, st *plane.Store, openBy map[string][]map[string]any) []map[string]any {
	resources, _ := st.ListResources(ctx, plane.ResourceFilter{Kind: "service", Source: "remote"})
	out := make([]map[string]any, 0, len(resources))
	for _, r := range resources {
		a := r.Attrs
		d := latestSignalDetail(ctx, st, r.ID)
		push, _ := d["push"].(map[string]any)
		reachable := true
		if v, ok := d["reachable"].(bool); ok {
			reachable = v
		}
		pushFailing, _ := push["failing"].(bool)
		incs := openBy[r.ID]
		if incs == nil {
			incs = []map[string]any{}
		}
		var statusVal, statusTS any
		if r.Status != nil {
			statusVal = *r.Status
		}
		if r.StatusTS != nil {
			statusTS = *r.StatusTS
		}
		out = append(out, map[string]any{
			"id": r.ID, "name": r.Name, "host": a["host"], "label": a["label"],
			"about": anyStr(a["about"]), "repo": anyStr(a["repo"]),
			"status": statusVal, "status_ts": statusTS,
			"reachable": reachable, "reason": d["reason"], "pid": d["pid"], "runs": d["runs"],
			"heartbeat_age_s": d["heartbeat_age_s"],
			"push_last":       push["last"], "push_failing": pushFailing,
			"incidents": incs,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		incI, _ := out[i]["incidents"].([]map[string]any)
		incJ, _ := out[j]["incidents"].([]map[string]any)
		if (len(incI) == 0) != (len(incJ) == 0) {
			return len(incI) > 0
		}
		ri, okI := worstStatusRank[anyStr(out[i]["status"])]
		if !okI {
			ri = 9
		}
		rj, okJ := worstStatusRank[anyStr(out[j]["status"])]
		if !okJ {
			rj = 9
		}
		if ri != rj {
			return ri < rj
		}
		hi, hj := anyStr(out[i]["host"]), anyStr(out[j]["host"])
		if hi != hj {
			return hi < hj
		}
		return strings.ToLower(anyStr(out[i]["name"])) < strings.ToLower(anyStr(out[j]["name"]))
	})
	return out
}

func buildFares(ctx context.Context, st *plane.Store, now int64) []map[string]any {
	type fareKey struct{ from, to, depart, ret string }
	resources, _ := st.ListResources(ctx, plane.ResourceFilter{Kind: "service", Source: "remote"})
	out := make([]map[string]any, 0)

	for _, r := range resources {
		latest := latestSignalDetail(ctx, st, r.ID)
		routes := sliceOfMaps(latest, "routes")
		if len(routes) == 0 {
			continue
		}
		current := make(map[fareKey]map[string]any)
		for _, f := range sliceOfMaps(latest, "fares") {
			k := fareKey{anyStr(f["from_city"]), anyStr(f["to_city"]), anyStr(f["depart_date"]), anyStr(f["ret_date"])}
			current[k] = f
		}
		since := now - fareTrendDays*plane.Day
		hourly := make(map[fareKey]map[int64]float64)
		if sigs, err := st.ListSignals(ctx, r.ID, &since, nil, 0); err == nil {
			for _, sig := range sigs {
				if sig.Detail == nil {
					continue
				}
				for _, f := range sliceOfMaps(sig.Detail, "fares") {
					price, ok := anyFloatOK(f["price"])
					if !ok {
						continue
					}
					k := fareKey{anyStr(f["from_city"]), anyStr(f["to_city"]), anyStr(f["depart_date"]), anyStr(f["ret_date"])}
					hour := sig.TS - sig.TS%plane.Hour
					if hourly[k] == nil {
						hourly[k] = make(map[int64]float64)
					}
					if prev, exists := hourly[k][hour]; !exists || price < prev {
						hourly[k][hour] = price
					}
				}
			}
		}

		for _, route := range routes {
			fromCode := anyStr(route["from"])
			toCode := anyStr(route["to"])
			fromName := anyStr(route["from_name"])
			if fromName == "" {
				fromName = fromCode
			}
			toName := anyStr(route["to_name"])
			if toName == "" {
				toName = toCode
			}
			budget := anyFloat(route["budget"])
			linksMap, _ := route["links"].(map[string]any)
			dates := stringSlice(route["dates"])
			retDates := stringSlice(route["ret_dates"])
			if len(retDates) == 0 {
				retDates = []string{""}
			}

			for _, dep := range dates {
				for _, ret := range retDates {
					k := fareKey{fromCode, toCode, dep, ret}
					f := current[k]
					var priceVal any
					var gapVal any
					if p, ok := anyFloatOK(f["price"]); ok {
						priceVal = p
						if budget > 0 {
							gapVal = p - budget
						}
					}
					var retVal any
					if ret != "" {
						retVal = ret
					}
					var budgetVal any
					if budget > 0 {
						budgetVal = budget
					}
					links := linksMap[dep+"|"+ret]
					if links == nil {
						links = []any{}
					}
					trend := make([][2]any, 0, len(hourly[k]))
					hours := make([]int64, 0, len(hourly[k]))
					for h := range hourly[k] {
						hours = append(hours, h)
					}
					sort.Slice(hours, func(i, j int) bool { return hours[i] < hours[j] })
					for _, h := range hours {
						trend = append(trend, [2]any{h, hourly[k][h]})
					}
					out = append(out, map[string]any{
						"service":    r.ID,
						"host":       r.Attrs["host"],
						"label":      fromName + "→" + toName,
						"from":       fromCode,
						"to":         toCode,
						"depart":     dep,
						"return":     retVal,
						"budget":     budgetVal,
						"price":      priceVal,
						"platform":   f["platform"],
						"flight_no":  f["flight_no"],
						"fetched_at": f["fetched_at"],
						"gap":        gapVal,
						"links":      links,
						"trend":      trend,
					})
				}
			}
		}
	}

	sort.SliceStable(out, func(i, j int) bool {
		gi, okI := anyFloatOK(out[i]["gap"])
		gj, okJ := anyFloatOK(out[j]["gap"])
		if okI != okJ {
			return okI
		}
		if okI && gi != gj {
			return gi < gj
		}
		di, dj := anyStr(out[i]["depart"]), anyStr(out[j]["depart"])
		if di != dj {
			return di < dj
		}
		return anyStr(out[i]["label"]) < anyStr(out[j]["label"])
	})
	return out
}

func (s *Server) handlePlaneServices(w http.ResponseWriter, r *http.Request) {
	st, err := s.getPlaneRO(r.Context())
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"groups":       map[string]any{"mine": []any{}, "tool": []any{}, "system": []any{}},
			"count":        0,
			"collected_at": nil,
			"incidents":    0,
			"statuses":     map[string]int{"down": 0, "degraded": 0, "unknown": 0, "asleep": 0, "up": 0},
			"remote":       []any{},
			"fares":        []any{},
		})
		return
	}
	writeJSON(w, http.StatusOK, s.buildServicesPayload(r.Context(), st, s.nowFn().Unix()))
}

func (s *Server) handleServiceSubroute(w http.ResponseWriter, r *http.Request) {
	escaped := r.URL.EscapedPath()
	rest := strings.TrimPrefix(escaped, "/api/plane/services/")
	if !strings.HasSuffix(rest, "/log") {
		writeDetailError(w, http.StatusNotFound, "未找到服务子接口")
		return
	}
	rawID := strings.TrimSuffix(rest, "/log")
	rid, err := url.PathUnescape(rawID)
	if err != nil || rid == "" {
		writeDetailError(w, http.StatusBadRequest, "无效的服务 id")
		return
	}
	lines := parseIntQuery(r, "lines", 20, 1, 200)

	st, err := s.getPlaneRO(r.Context())
	if err != nil {
		writeDetailError(w, http.StatusNotFound, "没有服务 "+rid)
		return
	}
	item, err := st.GetResource(r.Context(), rid)
	if err != nil || item == nil || item.Source != "services" {
		writeDetailError(w, http.StatusNotFound, "没有服务 "+rid)
		return
	}
	files := make([]map[string]any, 0)
	for _, rawLog := range stringSlice(item.Attrs["logs"]) {
		entry := map[string]any{"path": rawLog, "lines": []string{}}
		if !filepath.IsAbs(rawLog) {
			entry["error"] = "plist 里的日志路径不是绝对路径"
		} else if fi, stErr := os.Stat(rawLog); stErr != nil || fi.IsDir() {
			entry["error"] = "文件不存在"
		} else {
			tailLines, tErr := tailFileLines(rawLog, lines)
			if tErr != nil {
				entry["error"] = "读不了：" + tErr.Error()
			} else {
				redacted := make([]string, len(tailLines))
				for i, ln := range tailLines {
					redacted[i] = core.Redact(ln)
				}
				entry["lines"] = redacted
				entry["modified"] = fi.ModTime().Unix()
			}
		}
		files = append(files, entry)
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": rid, "files": files, "redacted": true})
}

func tailFileLines(path string, maxLines int) ([]string, error) {
	fh, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer fh.Close()
	fi, err := fh.Stat()
	if err != nil {
		return nil, err
	}
	size := fi.Size()
	start := size - logTailBytes
	if start < 0 {
		start = 0
	}
	if start > 0 {
		if _, err := fh.Seek(start, io.SeekStart); err != nil {
			return nil, err
		}
	}
	chunk, err := io.ReadAll(fh)
	if err != nil {
		return nil, err
	}
	out := strings.Split(strings.ReplaceAll(string(chunk), "\r\n", "\n"), "\n")
	if len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	if size > logTailBytes && len(out) > 0 {
		out = out[1:]
	}
	if len(out) > maxLines {
		out = out[len(out)-maxLines:]
	}
	return out, nil
}

func (s *Server) handleFareBudget(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Service string  `json:"service"`
		Budget  float64 `json:"budget"`
		All     bool    `json:"all"`
		From    string  `json:"from"`
		To      string  `json:"to"`
		Depart  string  `json:"depart"`
		Return  string  `json:"return"`
	}
	if err := decodeJSONBody(r, &body, 64*1024); err != nil {
		writeDetailError(w, http.StatusBadRequest, "无效的 JSON 请求体")
		return
	}
	if strings.TrimSpace(body.Service) == "" || body.Budget < 0 || body.Budget > 200000 {
		writeDetailError(w, http.StatusUnprocessableEntity, "service 或 budget 参数不合法")
		return
	}
	if !fareDateRE.MatchString(body.Depart) || !fareDateRE.MatchString(body.Return) {
		writeDetailError(w, http.StatusUnprocessableEntity, "日期格式必须是 YYYY-MM-DD")
		return
	}
	if !body.All && (body.From == "" || body.To == "" || body.Depart == "") {
		writeDetailError(w, http.StatusUnprocessableEntity, "要么 all，要么给齐 from、to、depart")
		return
	}

	remCfg, err := core.LoadRemoteConfig(s.paths.VaultRoot)
	if err != nil {
		writeDetailError(w, http.StatusBadGateway, err.Error())
		return
	}
	var hostSSH, svcDir, svcPy string
	found := false
	for hostName, hostCfg := range remCfg.Hosts {
		for label, svc := range hostCfg.Services {
			rid, _ := plane.MakeID("service", "remote", hostName, label)
			if rid == body.Service {
				hostSSH = hostCfg.SSH
				if hostSSH == "" {
					hostSSH = hostName
				}
				svcDir = svc.Dir
				if svc.Routes != nil {
					svcPy = resolveRemotePath(svc.Dir, svc.Routes.Python)
				}
				found = true
				break
			}
		}
		if found {
			break
		}
	}
	if !found {
		writeDetailError(w, http.StatusBadGateway, "remote.yaml 里没有 "+body.Service)
		return
	}
	if svcDir == "" || svcPy == "" {
		writeDetailError(w, http.StatusBadGateway, body.Service+" 没配 dir 和 routes.python，改不了心理价")
		return
	}

	args := []string{"budget", "--budget", strconv.FormatFloat(body.Budget, 'g', -1, 64)}
	if body.All {
		args = append(args, "--all")
	} else {
		args = append(args, "--from", body.From, "--to", body.To, "--depart", body.Depart)
		if body.Return != "" {
			args = append(args, "--return", body.Return)
		}
	}
	quotedArgs := make([]string, len(args))
	for i, a := range args {
		quotedArgs[i] = shQuote(a)
	}
	script := fmt.Sprintf("cd %s && %s -m core.routes_api %s", shQuoteHome(svcDir), shQuoteHome(svcPy), strings.Join(quotedArgs, " "))

	cmdCtx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	out, cmdErr := exec.CommandContext(
		cmdCtx, "ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=8", hostSSH,
		"/bin/sh -c "+shQuote(script),
	).CombinedOutput()
	if cmdErr != nil {
		writeDetailError(w, http.StatusBadGateway, fmt.Sprintf("连不上远端：%v (%s)", cmdErr, strings.TrimSpace(string(out))))
		return
	}
	var answer map[string]any
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if json.Unmarshal([]byte(lines[i]), &answer) == nil && answer != nil {
			break
		}
	}
	if answer == nil {
		writeDetailError(w, http.StatusBadGateway, "远端没有回 JSON："+clipRunes(strings.TrimSpace(string(out)), 200))
		return
	}
	if okVal, _ := answer["ok"].(bool); !okVal {
		msg := anyStr(answer["err"])
		if msg == "" {
			msg = "没改成"
		}
		writeDetailError(w, http.StatusBadGateway, msg)
		return
	}

	var fares []map[string]any
	if st, stErr := s.getPlaneRO(r.Context()); stErr == nil {
		fares = buildFares(r.Context(), st, s.nowFn().Unix())
	} else {
		fares = []map[string]any{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"changed": anyInt(answer["changed"]),
		"fares":   fares,
	})
}

func resolveRemotePath(base, raw string) string {
	if raw == "" || strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "~") || base == "" {
		return raw
	}
	return strings.TrimRight(base, "/") + "/" + raw
}

func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func shQuoteHome(p string) string {
	if strings.HasPrefix(p, "~/") {
		return `"$HOME"/` + shQuote(p[2:])
	}
	return shQuote(p)
}

// ── Egress (`/api/plane/egress`) ──────────────────────────────────────────────

type egressObs struct {
	ts      int64
	status  string
	fault   *string
	reason  string
	totalMS *int
	tlsMS   *int
	nodeMS  any
	exitIP  string
	loc     any
	colo    any
	wokeAt  *int64
}

type classifiedObs struct {
	obs       egressObs
	status    string
	fault     *string
	reason    string
	postWake  bool
	wakeStart bool
	promoted  bool
}

func isProbeSignal(sig plane.Signal) bool {
	if sig.Samples != 0 || sig.Detail == nil {
		return false
	}
	return anyStr(sig.Detail["kind"]) == "probe"
}

func assessSignal(sig plane.Signal) (string, *string, string) {
	d := sig.Detail
	if d == nil {
		return sig.Status, nil, ""
	}
	segs, _ := d["segments"].(map[string]any)
	segStatus := func(name string) (string, string, bool) {
		m, ok := segs[name].(map[string]any)
		if !ok {
			return "", "", false
		}
		return anyStr(m["status"]), anyStr(m["reason"]), true
	}
	pSt, pReason, pOK := segStatus("local_port")
	if pOK && pSt == "down" {
		f := "proxy_process"
		return "down", &f, pReason
	}
	iSt, iReason, iOK := segStatus("identity")
	if iOK && iSt == "down" {
		f := "upstream"
		return "down", &f, iReason
	}
	if iOK && iSt == "up" {
		if ipOK, has := d["ip_ok"].(bool); has && !ipOK {
			f := "identity_mismatch"
			return "down", &f, "出口身份与期望不符"
		}
	}
	tSt, tReason, tOK := segStatus("target")
	if tOK && tSt == "down" {
		f := "target"
		return "down", &f, tReason
	}
	if !(iOK && iSt == "up") && !(tOK && tSt == "up") {
		if len(segs) == 0 {
			var fp *string
			if f := anyStr(d["fault"]); f != "" {
				fp = &f
			}
			return sig.Status, fp, anyStr(d["reason"])
		}
		return "unknown", nil, "没有数据面探测结果"
	}
	aSt, aReason, aOK := segStatus("proxy_api")
	if aOK && aSt != "up" {
		f := "proxy_api"
		return "degraded", &f, aReason
	}
	return "up", nil, ""
}

func classifyEgressSignals(probes []plane.Signal) ([]classifiedObs, int64) {
	interval := int64(60)
	for i := len(probes) - 1; i >= 0; i-- {
		if v := anyInt64(probes[i].Detail["interval_s"]); v > 0 {
			interval = v
			break
		}
	}
	if interval <= 0 {
		ts := make([]int64, len(probes))
		for i, p := range probes {
			ts[i] = p.TS
		}
		interval = plane.InferPeriod(ts, 60)
	}

	wakeSet := make(map[int64]struct{})
	for _, p := range probes {
		if w := anyInt64(p.Detail["woke_at"]); w > 0 {
			wakeSet[w] = struct{}{}
		}
	}
	wakes := make([]int64, 0, len(wakeSet))
	for w := range wakeSet {
		wakes = append(wakes, w)
	}
	sort.Slice(wakes, func(i, j int) bool { return wakes[i] < wakes[j] })

	wokeBetween := func(after *int64, at int64) bool {
		for _, w := range wakes {
			if (after == nil || w > *after) && at-w >= 0 && at-w <= egressWakeGrace {
				return true
			}
		}
		return false
	}

	gapLimit := egressGapFactor * float64(interval)
	out := make([]classifiedObs, 0, len(probes))
	var prevTS *int64

	for _, sig := range probes {
		st, fault, reason := assessSignal(sig)
		var totalMS, tlsMS *int
		if v, ok := anyFloatOK(sig.Detail["total_ms"]); ok {
			iv := int(v)
			totalMS = &iv
		}
		if v, ok := anyFloatOK(sig.Detail["tls_ms"]); ok {
			iv := int(v)
			tlsMS = &iv
		}
		var wokeAt *int64
		if w := anyInt64(sig.Detail["woke_at"]); w > 0 {
			wokeAt = &w
		}
		obs := egressObs{
			ts: sig.TS, status: st, fault: fault, reason: reason,
			totalMS: totalMS, tlsMS: tlsMS, nodeMS: sig.Detail["node_delay_ms"],
			exitIP: anyStr(sig.Detail["exit_ip"]), loc: sig.Detail["loc"], colo: sig.Detail["colo"],
			wokeAt: wokeAt,
		}

		slept := prevTS != nil && float64(sig.TS-*prevTS) > gapLimit
		woke := wokeBetween(prevTS, sig.TS)
		wakeStart := slept || woke
		inGrace := wokeBetween(nil, sig.TS)
		postWake := wakeStart || (len(out) > 0 && out[len(out)-1].postWake && inGrace)

		finalSt := st
		isIdentMismatch := fault != nil && *fault == "identity_mismatch"
		if finalSt == "down" && postWake && !isIdentMismatch {
			finalSt = "asleep"
		} else if finalSt == "down" && !isIdentMismatch {
			// Promote trailing asleep post-wake probes back to down.
			for i := len(out) - 1; i >= 0 && out[i].status == "asleep"; i-- {
				out[i].status = "down"
				out[i].promoted = true
				if out[i].wakeStart {
					break
				}
			}
		}

		out = append(out, classifiedObs{
			obs: obs, status: finalSt, fault: fault, reason: reason,
			postWake: postWake, wakeStart: wakeStart,
		})
		ts := sig.TS
		prevTS = &ts
	}
	return out, interval
}

func buildEgressSpans(classified []classifiedObs, interval, start, end int64) []map[string]any {
	type span struct {
		from   int64
		to     int64
		status string
	}
	gapLimit := int64(egressGapFactor * float64(interval))
	var raw []span
	cursor := start
	for i, c := range classified {
		ts := c.obs.ts
		if ts >= end {
			break
		}
		var nxt *int64
		if i+1 < len(classified) {
			v := classified[i+1].obs.ts
			nxt = &v
		}
		if ts > cursor {
			st := "nodata"
			if len(raw) > 0 && c.wakeStart {
				st = "asleep"
			}
			raw = append(raw, span{cursor, ts, st})
		}
		coverEnd := ts + interval
		if nxt != nil && *nxt-ts <= gapLimit {
			coverEnd = *nxt
		}
		if coverEnd > end {
			coverEnd = end
		}
		from := ts
		if cursor > from {
			from = cursor
		}
		if coverEnd > from {
			raw = append(raw, span{from, coverEnd, c.status})
		}
		if coverEnd > cursor {
			cursor = coverEnd
		}
	}
	if cursor < end {
		raw = append(raw, span{cursor, end, "nodata"})
	}
	var merged []span
	for _, sp := range raw {
		if sp.to <= sp.from {
			continue
		}
		if len(merged) > 0 && merged[len(merged)-1].status == sp.status && merged[len(merged)-1].to == sp.from {
			merged[len(merged)-1].to = sp.to
		} else {
			merged = append(merged, sp)
		}
	}
	out := make([]map[string]any, len(merged))
	for i, sp := range merged {
		out[i] = map[string]any{"from": sp.from, "to": sp.to, "status": sp.status}
	}
	return out
}

func egressAvailabilityDict(classified []classifiedObs, interval int64, target float64, now, windowS int64) map[string]any {
	start := now - windowS
	var good, bad, excluded int64
	for _, c := range classified {
		if c.obs.ts <= start || c.obs.ts > now {
			continue
		}
		switch c.status {
		case "up", "degraded":
			good += interval
		case "down":
			bad += interval
		default:
			excluded += interval
		}
	}
	counted := good + bad
	budget := (1.0 - target) * float64(counted)
	budgetLeft := budget - float64(bad)
	var ratio any
	if counted > 0 {
		ratio = float64(good) / float64(counted)
	}
	var leftRatio any
	if budget > 0 {
		leftRatio = budgetLeft / budget
	}
	return map[string]any{
		"target":            target,
		"window_s":          windowS,
		"ratio":             ratio,
		"good_s":            good,
		"bad_s":             bad,
		"excluded_s":        excluded,
		"budget_s":          budget,
		"budget_left_s":     budgetLeft,
		"budget_left_ratio": leftRatio,
	}
}

func percentileFloat(sorted []float64, q float64) any {
	n := len(sorted)
	if n == 0 {
		return nil
	}
	if n == 1 {
		return sorted[0]
	}
	pos := (q / 100.0) * float64(n-1)
	lo := int(math.Floor(pos))
	hi := int(math.Ceil(pos))
	if lo == hi {
		return sorted[lo]
	}
	return sorted[lo] + (pos-float64(lo))*(sorted[hi]-sorted[lo])
}

func (s *Server) handlePlaneEgress(w http.ResponseWriter, r *http.Request) {
	hours := parseIntQuery(r, "hours", 24, 1, 24*7)
	now := s.nowFn().Unix()
	if rawNow := strings.TrimSpace(r.URL.Query().Get("now")); rawNow != "" {
		if v, err := strconv.ParseInt(rawNow, 10, 64); err == nil {
			now = v
		}
	}

	st, err := s.getPlaneRO(r.Context())
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"now": now, "hours": hours, "lines": []any{}})
		return
	}
	resList, err := st.ListResources(r.Context(), plane.ResourceFilter{Kind: "egress"})
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}

	lines := make([]map[string]any, 0)
	for _, res := range resList {
		if strings.HasSuffix(res.ID, ":purity") {
			continue
		}
		since := now - egressAvailDays*plane.Day
		rawSigs, _ := st.ListSignals(r.Context(), res.ID, &since, &now, egressMaxSignals)
		probes := make([]plane.Signal, 0, len(rawSigs))
		for _, sig := range rawSigs {
			if isProbeSignal(sig) {
				probes = append(probes, sig)
			}
		}
		classified, interval := classifyEgressSignals(probes)
		start := now - int64(hours)*3600

		recent := make([]classifiedObs, 0)
		recentSigs := make([]plane.Signal, 0)
		for i, c := range classified {
			if c.obs.ts >= start {
				recent = append(recent, c)
				recentSigs = append(recentSigs, probes[i])
			}
		}

		target := 0.995
		if t, ok := anyFloatOK(res.Attrs["availability_target"]); ok && t > 0 {
			target = t
		}

		var lastStatus, lastFault, lastReason, lastTS, segments, node any
		if len(classified) > 0 {
			last := classified[len(classified)-1]
			lastStatus = last.status
			if last.fault != nil {
				lastFault = *last.fault
			}
			lastReason = last.reason
			lastTS = last.obs.ts
		}
		if len(probes) > 0 && probes[len(probes)-1].Detail != nil {
			segments = probes[len(probes)-1].Detail["segments"]
			node = probes[len(probes)-1].Detail["node"]
		}

		latency := make([]map[string]any, 0, len(recent))
		upLat := make([]float64, 0, len(recent))
		for _, c := range recent {
			var tms, tlsms any
			if c.obs.totalMS != nil {
				tms = *c.obs.totalMS
				if c.status == "up" && *c.obs.totalMS > 0 {
					upLat = append(upLat, float64(*c.obs.totalMS))
				}
			}
			if c.obs.tlsMS != nil {
				tlsms = *c.obs.tlsMS
			}
			latency = append(latency, map[string]any{
				"ts": c.obs.ts, "total_ms": tms, "tls_ms": tlsms,
				"node_ms": c.obs.nodeMS, "status": c.status,
			})
		}
		sort.Float64s(upLat)
		var maxLat any
		if len(upLat) > 0 {
			maxLat = upLat[len(upLat)-1]
		}
		latStats := map[string]any{
			"p50":   percentileFloat(upLat, 50),
			"p95":   percentileFloat(upLat, 95),
			"max":   maxLat,
			"count": len(upLat),
		}

		// Exit history runs.
		exits := make([]map[string]any, 0)
		for _, sig := range recentSigs {
			ip := anyStr(sig.Detail["exit_ip"])
			if ip == "" {
				continue
			}
			loc := sig.Detail["loc"]
			colo := sig.Detail["colo"]
			if len(exits) > 0 && exits[len(exits)-1]["exit_ip"] == ip &&
				exits[len(exits)-1]["loc"] == loc && exits[len(exits)-1]["colo"] == colo {
				exits[len(exits)-1]["to"] = sig.TS
				exits[len(exits)-1]["probes"] = anyInt(exits[len(exits)-1]["probes"]) + 1
			} else {
				exits = append(exits, map[string]any{
					"exit_ip": ip, "loc": loc, "colo": colo,
					"from": sig.TS, "to": sig.TS, "probes": 1,
				})
			}
		}

		// Purity + 24h IP stability.
		purityID := res.ID + ":purity"
		purityRows, _ := st.ListSignals(r.Context(), purityID, nil, &now, 48)
		checks := make(map[string]any)
		var checkedAt, puritySt any
		for _, pr := range purityRows {
			if cm, ok := pr.Detail["checks"].(map[string]any); ok {
				for k, v := range cm {
					checks[k] = v
				}
			}
			checkedAt = pr.TS
			puritySt = pr.Status
		}
		checks["ip_stability"] = computeIPStability(probes, now)

		// Incidents open at `now`.
		var openIncs []plane.Incident
		for _, targetRID := range []string{res.ID, purityID} {
			list, _ := st.ListIncidents(r.Context(), plane.IncidentFilter{ResourceID: targetRID, Limit: 200})
			for _, inc := range list {
				if inc.OpenedAt <= now && (inc.ClosedAt == nil || *inc.ClosedAt > now) {
					openIncs = append(openIncs, inc)
				}
			}
		}
		if openIncs == nil {
			openIncs = []plane.Incident{}
		}

		lines = append(lines, map[string]any{
			"id":               res.ID,
			"name":             res.Name,
			"attrs":            res.Attrs,
			"interval_s":       interval,
			"status":           lastStatus,
			"fault":            lastFault,
			"reason":           lastReason,
			"last_ts":          lastTS,
			"segments":         segments,
			"node":             node,
			"bar":              buildEgressSpans(recent, interval, start, now),
			"latency":          latency,
			"latency_stats":    latStats,
			"exits":            exits,
			"purity":           map[string]any{"checks": checks, "checked_at": checkedAt, "status": puritySt},
			"availability":     egressAvailabilityDict(classified, interval, target, now, egressAvailDays*plane.Day),
			"availability_24h": egressAvailabilityDict(classified, interval, target, now, plane.Day),
			"incidents":        openIncs,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"now": now, "hours": hours, "lines": lines})
}

func computeIPStability(probes []plane.Signal, now int64) map[string]any {
	var ips []string
	var lastTS any
	for _, p := range probes {
		if p.TS > now-plane.Day {
			lastTS = p.TS
			if ip := anyStr(p.Detail["exit_ip"]); ip != "" {
				ips = append(ips, ip)
			}
		}
	}
	if len(ips) == 0 {
		return map[string]any{
			"status": "unknown", "checked_at": lastTS,
			"summary": "24 小时内没有成功的出口探测",
			"detail":  map[string]int{"ips": 0, "changes": 0},
		}
	}
	changes := 0
	uniq := map[string]struct{}{ips[0]: {}}
	for i := 1; i < len(ips); i++ {
		uniq[ips[i]] = struct{}{}
		if ips[i] != ips[i-1] {
			changes++
		}
	}
	status := "ok"
	summary := "24 小时内出口 IP 没变"
	if len(uniq) > 1 {
		status = "warn"
		summary = fmt.Sprintf("24 小时内出现 %d 个出口 IP，变化 %d 次", len(uniq), changes)
	}
	return map[string]any{
		"status": status, "checked_at": lastTS, "summary": summary,
		"detail": map[string]int{"ips": len(uniq), "changes": changes},
	}
}

// ── Artifacts (`/api/artifacts`, `/api/plane/artifacts`, `.../preview`) ───────

func (s *Server) artifactPreviewRoots() ([]string, string) {
	cfg, err := core.LoadArtifactsConfig(s.paths.VaultRoot)
	if err != nil || cfg == nil {
		return nil, ""
	}
	seen := make(map[string]struct{})
	var roots []string
	addRoot := func(raw string) {
		p := core.ExpandUser(raw)
		if p == "" {
			return
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(s.paths.VaultRoot, p)
		}
		if realP, err := filepath.EvalSymlinks(p); err == nil {
			p = realP
		} else {
			p = filepath.Clean(p)
		}
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			roots = append(roots, p)
		}
	}
	for _, l := range cfg.Local {
		addRoot(l.Path)
	}
	for _, pr := range cfg.PreviewRoots {
		addRoot(pr)
	}
	claudeImp := core.ExpandUser(cfg.Claude.Import)
	if claudeImp != "" && !filepath.IsAbs(claudeImp) {
		claudeImp = filepath.Join(s.paths.VaultRoot, claudeImp)
	}
	return roots, claudeImp
}

func resolveAllowedArtifactFile(filePath string, roots []string) string {
	if strings.TrimSpace(filePath) == "" || len(roots) == 0 {
		return ""
	}
	realPath, err := filepath.EvalSymlinks(filePath)
	if err != nil {
		return ""
	}
	fi, err := os.Stat(realPath)
	if err != nil || fi.IsDir() {
		return ""
	}
	for _, r := range roots {
		if isWithinDir(realPath, r) {
			return realPath
		}
	}
	return ""
}

func (s *Server) buildArtifactsListing(ctx context.Context, includeGone bool) map[string]any {
	roots, claudeImp := s.artifactPreviewRoots()
	if roots == nil {
		roots = []string{}
	}
	empty := map[string]any{
		"items": []any{}, "count": 0, "roots": roots,
		"claude_import": map[string]bool{"exists": claudeImp != "" && fileExists(claudeImp)},
	}
	st, err := s.getPlaneRO(ctx)
	if err != nil {
		return empty
	}
	openBy := openIncidentsMap(ctx, st)
	resources, err := st.ListResources(ctx, plane.ResourceFilter{Kind: "artifact", IncludeGone: includeGone})
	if err != nil {
		return empty
	}
	items := make([]map[string]any, 0, len(resources))
	for _, r := range resources {
		d := latestSignalDetail(ctx, st, r.ID)
		localFile := anyStr(r.Attrs["local_file"])
		hits := d["hits"]
		if hits == nil {
			hits = []any{}
		}
		incs := openBy[r.ID]
		if incs == nil {
			incs = []map[string]any{}
		}
		var statusVal, statusTS, goneAt any
		if r.Status != nil {
			statusVal = *r.Status
		}
		if r.StatusTS != nil {
			statusTS = *r.StatusTS
		}
		if r.GoneAt != nil {
			goneAt = *r.GoneAt
		}
		items = append(items, map[string]any{
			"id": r.ID, "name": r.Name, "attrs": r.Attrs,
			"status": statusVal, "status_ts": statusTS,
			"first_seen": r.FirstSeen, "last_seen": r.LastSeen, "gone_at": goneAt,
			"sensitive":   d["sensitive"],
			"hits":        hits,
			"previewable": localFile != "" && resolveAllowedArtifactFile(localFile, roots) != "",
			"incidents":   incs,
		})
	}
	sort.SliceStable(items, func(i, j int) bool {
		ai, _ := items[i]["attrs"].(map[string]any)
		aj, _ := items[j]["attrs"].(map[string]any)
		ti := anyInt64(ai["updated_at"])
		if ti == 0 {
			ti = anyInt64(items[i]["first_seen"])
		}
		tj := anyInt64(aj["updated_at"])
		if tj == 0 {
			tj = anyInt64(items[j]["first_seen"])
		}
		return ti > tj
	})
	return map[string]any{
		"items": items, "count": len(items), "roots": roots,
		"claude_import": map[string]bool{"exists": claudeImp != "" && fileExists(claudeImp)},
	}
}

func (s *Server) handleArtifactsList(w http.ResponseWriter, r *http.Request) {
	gone := parseBoolQuery(r, "gone")
	writeJSON(w, http.StatusOK, s.buildArtifactsListing(r.Context(), gone))
}

func (s *Server) handleArtifactsPreview(w http.ResponseWriter, r *http.Request) {
	rid := strings.TrimSpace(r.URL.Query().Get("id"))
	if rid == "" {
		writeDetailError(w, http.StatusBadRequest, "缺少工件 id")
		return
	}
	st, err := s.getPlaneRO(r.Context())
	if err != nil {
		writeDetailError(w, http.StatusNotFound, "没有工件 "+rid)
		return
	}
	item, err := st.GetResource(r.Context(), rid)
	if err != nil || item == nil || item.Kind != "artifact" {
		writeDetailError(w, http.StatusNotFound, "没有工件 "+rid)
		return
	}
	localFile := anyStr(item.Attrs["local_file"])
	if localFile == "" {
		writeDetailError(w, http.StatusNotFound, "这个工件没有本地文件")
		return
	}
	roots, _ := s.artifactPreviewRoots()
	realPath := resolveAllowedArtifactFile(localFile, roots)
	if realPath == "" {
		writeDetailError(w, http.StatusForbidden, "本地文件不在登记目录里，不提供预览")
		return
	}
	ext := strings.ToLower(filepath.Ext(realPath))
	media, ok := previewTypes[ext]
	if !ok {
		writeDetailError(w, http.StatusUnsupportedMediaType, "不预览 "+ext+" 文件")
		return
	}
	w.Header().Set("Content-Type", media+"; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'; img-src data: blob:; style-src 'unsafe-inline'; font-src data:")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cache-Control", "no-store")
	http.ServeFile(w, r, realPath)
}

// ── Incidents & Heal (`/api/plane/incidents*`, `/api/plane/heal/undo`) ────────

func (s *Server) handlePlaneIncidents(w http.ResponseWriter, r *http.Request) {
	openOnly := parseBoolQuery(r, "open")
	resource := strings.TrimSpace(r.URL.Query().Get("resource"))
	limit := parseIntQuery(r, "limit", 200, 1, 2000)

	st, err := s.getPlaneRO(r.Context())
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"items": []any{}, "count": 0})
		return
	}
	items, err := st.ListIncidents(r.Context(), plane.IncidentFilter{
		OpenOnly: openOnly, ResourceID: resource, Limit: limit,
	})
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if items == nil {
		items = []plane.Incident{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "count": len(items)})
}

type healAuditEntry struct {
	ID       string         `json:"id"`
	At       int64          `json:"at"`
	Incident *int64         `json:"incident"`
	Action   string         `json:"action"`
	Mode     string         `json:"mode"`
	Result   string         `json:"result"`
	Target   string         `json:"target"`
	Detail   map[string]any `json:"detail"`
	Undo     string         `json:"undo"`
	UndoOf   *string        `json:"undo_of"`
}

func readHealAudit(vaultRoot string) []healAuditEntry {
	p := filepath.Join(core.VaultPaths(vaultRoot).PlaneDir, "heal-audit.jsonl")
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	var out []healAuditEntry
	for _, ln := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(ln) == "" {
			continue
		}
		var e healAuditEntry
		if json.Unmarshal([]byte(ln), &e) == nil {
			if e.Detail == nil {
				e.Detail = map[string]any{}
			}
			out = append(out, e)
		}
	}
	return out
}

func readActiveSilences(vaultRoot string, now int64) []map[string]any {
	p := filepath.Join(core.VaultPaths(vaultRoot).PlaneDir, "silence.json")
	raw, err := os.ReadFile(p)
	if err != nil {
		return []map[string]any{}
	}
	var m map[string]map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return []map[string]any{}
	}
	out := make([]map[string]any, 0, len(m))
	for _, v := range m {
		if anyInt64(v["until"]) > now {
			out = append(out, v)
		}
	}
	return out
}

func readIndexStaleStatus(vaultRoot string) map[string]any {
	p := filepath.Join(retrieval.IndexDir(vaultRoot), "status.json")
	out := map[string]any{"stale": false, "since": nil, "reason": "", "incident": nil, "updated_at": nil}
	raw, err := os.ReadFile(p)
	if err != nil {
		return out
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return out
	}
	if b, ok := m["stale"].(bool); ok {
		out["stale"] = b
	}
	out["since"] = m["since"]
	out["reason"] = anyStr(m["reason"])
	out["incident"] = m["incident"]
	out["updated_at"] = m["updated_at"]
	return out
}

func (s *Server) handlePlaneIncidentsBoard(w http.ResponseWriter, r *http.Request) {
	days := parseIntQuery(r, "days", 7, 1, 90)
	limit := parseIntQuery(r, "limit", 50, 1, 200)
	now := s.nowFn().Unix()

	auditEntries := readHealAudit(s.paths.VaultRoot)
	undone := make(map[string]struct{})
	for _, e := range auditEntries {
		if e.UndoOf != nil && *e.UndoOf != "" && e.Result == "done" {
			undone[*e.UndoOf] = struct{}{}
		}
	}

	base := map[string]any{
		"open":     []any{},
		"closed":   []any{},
		"silenced": readActiveSilences(s.paths.VaultRoot, now),
		"index":    readIndexStaleStatus(s.paths.VaultRoot),
		"now":      now,
	}

	st, err := s.getPlaneRO(r.Context())
	if err != nil {
		writeJSON(w, http.StatusOK, base)
		return
	}

	names := make(map[string]string)
	if resList, err := st.ListResources(r.Context(), plane.ResourceFilter{IncludeGone: true}); err == nil {
		for _, res := range resList {
			names[res.ID] = res.Name
		}
	}

	cutoff := now - int64(days)*plane.Day
	allInc, err := st.ListIncidents(r.Context(), plane.IncidentFilter{Limit: 500})
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}

	tz := capture.ShanghaiTZ()
	openViews := make([]map[string]any, 0)
	closedViews := make([]map[string]any, 0)
	count := 0

	for _, inc := range allInc {
		if inc.ClosedAt != nil && *inc.ClosedAt < cutoff {
			continue
		}
		if count >= limit {
			break
		}
		count++

		end := now
		if inc.ClosedAt != nil {
			end = *inc.ClosedAt
		}
		if end < inc.OpenedAt {
			end = inc.OpenedAt
		}
		since := inc.OpenedAt - 1800
		until := end + 600
		sigs, _ := st.ListSignals(r.Context(), inc.ResourceID, &since, &until, 500)

		timeline := buildTimelineRuns(sigs, tz)
		actions := make([]map[string]any, 0)
		for _, ae := range auditEntries {
			if ae.Incident != nil && *ae.Incident == inc.ID {
				_, isUndone := undone[ae.ID]
				undoable := ae.Result == "done" && (ae.UndoOf == nil || *ae.UndoOf == "") && !isUndone &&
					(ae.Action == "pause_capability" || ae.Action == "index_stale" || ae.Action == "silence")
				actions = append(actions, map[string]any{
					"id": ae.ID, "at": ae.At, "incident": ae.Incident, "action": ae.Action,
					"mode": ae.Mode, "result": ae.Result, "target": ae.Target,
					"detail": ae.Detail, "undo": ae.Undo, "undo_of": ae.UndoOf,
					"undone": isUndone, "undoable": undoable,
				})
			}
		}

		var entryPath any
		if inc.EntryID != nil && *inc.EntryID != "" {
			if f := retrieval.FindEntryFile(s.paths.VaultRoot, *inc.EntryID); f != "" {
				baseRoot := s.paths.VaultRoot
				if rr, err := filepath.EvalSymlinks(baseRoot); err == nil {
					baseRoot = rr
				}
				if rel, rErr := filepath.Rel(baseRoot, f); rErr == nil {
					entryPath = filepath.ToSlash(rel)
				}
			}
		}
		var closedReason any
		if closedMap, ok := inc.Evidence["closed"].(map[string]any); ok {
			closedReason = closedMap["reason"]
		}

		view := map[string]any{
			"id":            inc.ID,
			"rule":          inc.Rule,
			"resource_id":   inc.ResourceID,
			"resource_name": names[inc.ResourceID],
			"severity":      inc.Severity,
			"summary":       inc.Summary,
			"opened_at":     inc.OpenedAt,
			"closed_at":     inc.ClosedAt,
			"started_at":    inc.Evidence["started_at"],
			"minutes":       int(math.Round(float64(end-inc.OpenedAt) / 60.0)),
			"closed_reason": closedReason,
			"entry_id":      inc.EntryID,
			"entry_path":    entryPath,
			"timeline":      timeline,
			"actions":       actions,
		}
		if inc.ClosedAt == nil {
			openViews = append(openViews, view)
		} else {
			closedViews = append(closedViews, view)
		}
	}

	base["open"] = openViews
	base["closed"] = closedViews
	writeJSON(w, http.StatusOK, base)
}

func buildTimelineRuns(sigs []plane.Signal, tz *time.Location) []map[string]any {
	out := make([]map[string]any, 0)
	for _, s := range sigs {
		reason := anyStr(s.Detail["reason"])
		if reason == "" {
			reason = anyStr(s.Detail["fault"])
		}
		tsStr := time.Unix(s.TS, 0).In(tz).Format(time.RFC3339)
		if len(out) > 0 && out[len(out)-1]["status"] == s.Status {
			last := out[len(out)-1]
			last["to"] = tsStr
			last["count"] = anyInt(last["count"]) + 1
			if reason != "" {
				reasons, _ := last["reasons"].([]string)
				found := false
				for _, r := range reasons {
					if r == reason {
						found = true
						break
					}
				}
				if !found && len(reasons) < 3 {
					last["reasons"] = append(reasons, reason)
				}
			}
			continue
		}
		reasons := []string{}
		if reason != "" {
			reasons = append(reasons, reason)
		}
		out = append(out, map[string]any{
			"from": tsStr, "to": tsStr, "status": s.Status, "count": 1, "reasons": reasons,
		})
	}
	return out
}

func (s *Server) handlePlaneHealUndo(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID string `json:"id"`
	}
	if err := decodeJSONBody(r, &body, 64*1024); err != nil {
		writeDetailError(w, http.StatusBadRequest, "无效的 JSON 请求体")
		return
	}
	if strings.TrimSpace(body.ID) == "" {
		writeDetailError(w, http.StatusBadRequest, "要给审计 id")
		return
	}
	entries := readHealAudit(s.paths.VaultRoot)
	var target *healAuditEntry
	for i := range entries {
		if entries[i].ID == body.ID {
			target = &entries[i]
			break
		}
	}
	if target == nil {
		writeDetailError(w, http.StatusConflict, "找不到审计记录 "+body.ID)
		return
	}
	for _, e := range entries {
		if e.UndoOf != nil && *e.UndoOf == body.ID && e.Result == "done" {
			writeDetailError(w, http.StatusConflict, "这条操作已经撤销过了")
			return
		}
	}
	now := s.nowFn().Unix()
	var text string
	switch target.Action {
	case "index_stale":
		p := filepath.Join(retrieval.IndexDir(s.paths.VaultRoot), "status.json")
		merged := map[string]any{}
		if raw, err := os.ReadFile(p); err == nil {
			_ = json.Unmarshal(raw, &merged)
		}
		merged["stale"] = false
		merged["since"] = nil
		merged["reason"] = ""
		merged["incident"] = nil
		merged["updated_at"] = now
		raw, _ := json.MarshalIndent(merged, "", " ")
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		_ = os.WriteFile(p+".tmp", raw, 0o644)
		_ = os.Rename(p+".tmp", p)
		text = "已清除索引过期标记"
	case "silence":
		p := filepath.Join(s.paths.VaultRoot, ".kg", "plane", "silence.json")
		m := map[string]map[string]any{}
		if raw, err := os.ReadFile(p); err == nil {
			_ = json.Unmarshal(raw, &m)
		}
		delete(m, target.Target)
		raw, _ := json.MarshalIndent(m, "", " ")
		_ = os.WriteFile(p+".tmp", raw, 0o644)
		_ = os.Rename(p+".tmp", p)
		text = "已取消静默 " + target.Target
	case "pause_capability":
		if _, err := s.callHubAPI(r.Context(), http.MethodPost, "/v1/requires/"+url.PathEscape(target.Target)+"/resume", map[string]any{}); err != nil {
			writeDetailError(w, http.StatusBadGateway, err.Error())
			return
		}
		text = "已恢复能力 " + target.Target
	default:
		writeDetailError(w, http.StatusConflict, "不支持撤销操作 "+target.Action)
		return
	}

	auditID := fmt.Sprintf("h%d-%s", now, randomHex(2))
	undoOf := target.ID
	rec := healAuditEntry{
		ID: auditID, At: now, Incident: target.Incident,
		Action: "undo_" + target.Action, Mode: "owner", Result: "done",
		Target: target.Target, Detail: map[string]any{}, UndoOf: &undoOf,
	}
	auditPath := filepath.Join(s.paths.VaultRoot, ".kg", "plane", "heal-audit.jsonl")
	_ = os.MkdirAll(filepath.Dir(auditPath), 0o755)
	if fh, err := os.OpenFile(auditPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
		raw, _ := json.Marshal(rec)
		_, _ = fh.Write(append(raw, '\n'))
		_ = fh.Close()
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "text": text, "audit": auditID})
}

// ── Shared dynamic JSON helpers ───────────────────────────────────────────────

func anyStr(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func anyInt(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	default:
		return 0
	}
}

func anyInt64(v any) int64 {
	switch x := v.(type) {
	case int:
		return int64(x)
	case int64:
		return x
	case float64:
		return int64(x)
	default:
		return 0
	}
}

func anyFloat(v any) float64 {
	f, _ := anyFloatOK(v)
	return f
}

func anyFloatOK(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	default:
		return 0, false
	}
}

func parseAnyUnix(v any) int64 {
	if n := anyInt64(v); n > 0 {
		return n
	}
	if s, ok := v.(string); ok && s != "" {
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
			if t, err := time.Parse(layout, s); err == nil {
				return t.Unix()
			}
		}
	}
	return 0
}

func sliceOfMaps(m map[string]any, key string) []map[string]any {
	if m == nil {
		return nil
	}
	switch x := m[key].(type) {
	case []map[string]any:
		return x
	case []any:
		out := make([]map[string]any, 0, len(x))
		for _, item := range x {
			if mm, ok := item.(map[string]any); ok {
				out = append(out, mm)
			}
		}
		return out
	default:
		return nil
	}
}

func stringSlice(v any) []string {
	switch x := v.(type) {
	case []string:
		return x
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func clipRunes(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max])
}
