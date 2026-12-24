package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

	"github.com/Zzhihon/knowledge-graph/go/internal/ask"
	"github.com/Zzhihon/knowledge-graph/go/internal/core"
)

var (
	backupStampRE = regexp.MustCompile(`^\d{8}-\d{6}(-\d+)?$`)
	ansiEscapeRE  = regexp.MustCompile(`\x1b\[[0-9;]*m`)
)

func (s *Server) registerHubRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/hub/state", s.handleHubState)
	mux.HandleFunc("GET /api/hub/status", s.handleHubState)
	mux.HandleFunc("GET /api/hub/runs", s.handleHubRuns)
	mux.HandleFunc("GET /api/hub/runs/{id}/why", s.handleHubRunWhy)
	mux.HandleFunc("POST /api/hub/cards/{id}/answer", s.handleHubCardAnswer)

	mux.HandleFunc("GET /api/hub/rules", s.handleHubRules)
	mux.HandleFunc("GET /api/hub/rules/audit", s.handleHubRulesAudit)
	mux.HandleFunc("POST /api/hub/rules/check", s.handleHubRulesCheck)
	mux.HandleFunc("POST /api/hub/rules/save", s.handleHubRulesSave)
	mux.HandleFunc("PUT /api/hub/rules/text", s.handleHubRulesText)
	mux.HandleFunc("POST /api/hub/rules/rollback", s.handleHubRulesRollback)
	mux.HandleFunc("POST /api/hub/rules/control", s.handleHubRulesControl)
}

type hubPaths struct {
	configFile string
	rulesFile  string
	dbFile     string
	auditFile  string
	cli        []string
	timeout    time.Duration
}

func (s *Server) resolveHubPaths() hubPaths {
	homeBase := core.ExpandUser("~/.agent-autoloop")
	hp := hubPaths{
		configFile: filepath.Join(homeBase, "config.json"),
		rulesFile:  filepath.Join(homeBase, "rules.json"),
		dbFile:     filepath.Join(homeBase, "hub.db"),
		auditFile:  filepath.Join(s.paths.PlaneDir, "hub-audit.jsonl"),
		cli:        []string{"agent-autoloop"},
		timeout:    15 * time.Second,
	}

	resolveRel := func(raw string) string {
		p := core.ExpandUser(raw)
		if !filepath.IsAbs(p) {
			return filepath.Join(s.paths.VaultRoot, p)
		}
		return p
	}

	// Optional `<vault>/.kg/hub.json` overrides.
	if raw, err := os.ReadFile(filepath.Join(s.paths.KGDir, "hub.json")); err == nil {
		var m map[string]any
		if json.Unmarshal(raw, &m) == nil {
			if v := anyStr(m["config_file"]); v != "" {
				hp.configFile = resolveRel(v)
			}
			if v := anyStr(m["rules_file"]); v != "" {
				hp.rulesFile = resolveRel(v)
			}
			if v := anyStr(m["audit_file"]); v != "" {
				hp.auditFile = resolveRel(v)
			}
			if v := anyStr(m["cli"]); v != "" {
				hp.cli = strings.Fields(v)
			} else if arr := stringSlice(m["cli"]); len(arr) > 0 {
				hp.cli = arr
			}
		}
	}
	if v := strings.TrimSpace(os.Getenv("KG_HUB_CONFIG")); v != "" {
		hp.configFile = resolveRel(v)
	}
	if v := strings.TrimSpace(os.Getenv("KG_HUB_RULES")); v != "" {
		hp.rulesFile = resolveRel(v)
	}
	if v := strings.TrimSpace(os.Getenv("KG_HUB_AUDIT")); v != "" {
		hp.auditFile = resolveRel(v)
	}
	if v := strings.TrimSpace(os.Getenv("KG_HUB_CLI")); v != "" {
		hp.cli = strings.Fields(v)
	}

	if s.opts.HubConfigPath != "" {
		hp.configFile = s.opts.HubConfigPath
	}
	if s.opts.HubRulesPath != "" {
		hp.rulesFile = s.opts.HubRulesPath
	}
	if s.opts.HubDBPath != "" {
		hp.dbFile = s.opts.HubDBPath
	}
	if s.opts.HubAuditPath != "" {
		hp.auditFile = s.opts.HubAuditPath
	}
	return hp
}

type hubAPIError struct {
	status  int
	message string
}

func (e *hubAPIError) Error() string { return e.message }

func (s *Server) callHubAPI(ctx context.Context, method, path string, body any) (any, error) {
	hp := s.resolveHubPaths()
	rawCfg, err := os.ReadFile(hp.configFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, &hubAPIError{http.StatusServiceUnavailable, "找不到中台的 config.json：agent-autoloop 装好了吗？"}
		}
		return nil, &hubAPIError{http.StatusServiceUnavailable, "读不了中台的 config.json：" + err.Error()}
	}
	var cfg struct {
		URL   string `json:"url"`
		Owner string `json:"owner"`
	}
	if err := json.Unmarshal(rawCfg, &cfg); err != nil || cfg.URL == "" || cfg.Owner == "" {
		return nil, &hubAPIError{http.StatusServiceUnavailable, "中台的 config.json 里没有地址或本人的密钥"}
	}
	base := strings.TrimRight(cfg.URL, "/")

	var bodyReader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		bodyReader = bytes.NewReader(b)
	}

	reqCtx, cancel := context.WithTimeout(ctx, hp.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, method, base+path, bodyReader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+cfg.Owner)
	req.Header.Set("Content-Type", "application/json")

	client := s.opts.HubHTTPClient
	if client == nil {
		client = &http.Client{
			Transport: ask.NewTransportForBaseURL(base),
			Timeout:   hp.timeout,
		}
	}

	scrubSecret := func(txt string) string {
		if cfg.Owner == "" {
			return txt
		}
		return strings.ReplaceAll(txt, cfg.Owner, "***")
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, &hubAPIError{http.StatusBadGateway, scrubSecret("中台没响应：" + err.Error())}
	}
	defer resp.Body.Close()

	rawResp, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	text := scrubSecret(string(rawResp))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := text
		var errObj map[string]any
		if json.Unmarshal([]byte(text), &errObj) == nil {
			if e := anyStr(errObj["error"]); e != "" {
				msg = e
			}
		}
		if msg == "" {
			msg = fmt.Sprintf("中台返回 %d", resp.StatusCode)
		}
		return nil, &hubAPIError{resp.StatusCode, clipRunes(msg, 2000)}
	}
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	var out any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		return nil, &hubAPIError{http.StatusBadGateway, "中台返回的不是 JSON：" + clipRunes(text, 300)}
	}
	return out, nil
}

func (s *Server) fetchHubStateRaw(ctx context.Context, before int) (map[string]any, error) {
	path := "/v1/state"
	if before > 0 {
		path = fmt.Sprintf("/v1/state?before=%d", before)
	}
	raw, err := s.callHubAPI(ctx, http.MethodGet, path, nil)
	if err == nil {
		if m, ok := raw.(map[string]any); ok {
			return m, nil
		}
	}
	// Read-only fallback to `~/.agent-autoloop/hub.db` if present.
	if dbState, dbErr := s.readHubDBState(ctx, before); dbErr == nil && dbState != nil {
		return dbState, nil
	}
	return nil, err
}

func (s *Server) readHubDBState(ctx context.Context, before int) (map[string]any, error) {
	hp := s.resolveHubPaths()
	if !fileExists(hp.dbFile) {
		return nil, os.ErrNotExist
	}
	db, err := core.OpenRO(ctx, hp.dbFile)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	loadCollection := func(col string, limit int) []map[string]any {
		rows, qErr := db.QueryContext(ctx, "SELECT data FROM projections WHERE collection = ? LIMIT ?", col, limit)
		if qErr != nil {
			return []map[string]any{}
		}
		defer rows.Close()
		out := make([]map[string]any, 0)
		for rows.Next() {
			var raw string
			if rows.Scan(&raw) == nil {
				var m map[string]any
				if json.Unmarshal([]byte(raw), &m) == nil && m != nil {
					out = append(out, m)
				}
			}
		}
		return out
	}

	rawRuns := loadCollection("runs", 200)
	sort.Slice(rawRuns, func(i, j int) bool {
		return anyInt64(rawRuns[i]["id"]) > anyInt64(rawRuns[j]["id"])
	})
	if before > 0 {
		filtered := make([]map[string]any, 0, len(rawRuns))
		for _, rn := range rawRuns {
			if anyInt(rn["id"]) < before {
				filtered = append(filtered, rn)
			}
		}
		rawRuns = filtered
	}
	if len(rawRuns) > 50 {
		rawRuns = rawRuns[:50]
	}

	rawCards := loadCollection("cards", 200)
	openCards := make([]map[string]any, 0)
	recentCards := make([]map[string]any, 0)
	for _, c := range rawCards {
		if anyStr(c["state"]) == "open" {
			openCards = append(openCards, c)
		} else {
			recentCards = append(recentCards, c)
		}
	}
	pauses := loadCollection("pauses", 100)

	today := s.nowFn().Format("2006-01-02")
	var running, queued, done, doneToday int
	for _, rn := range rawRuns {
		switch anyStr(rn["state"]) {
		case "running":
			running++
		case "queued":
			queued++
		case "done":
			done++
			if strings.HasPrefix(anyStr(rn["finished_at"]), today) {
				doneToday++
			}
		}
	}

	return map[string]any{
		"now":         s.nowFn().Format(time.RFC3339),
		"timezone":    "Asia/Shanghai",
		"source":      "hub.db",
		"spending":    map[string]any{"today": map[string]any{"rounds": doneToday, "tokens": 0, "cost": 0, "missingTokens": 0, "missingCost": 0}, "week": map[string]any{"rounds": done, "tokens": 0, "cost": 0, "missingTokens": 0, "missingCost": 0}},
		"totals":      map[string]any{"running": running, "queued": queued, "retrying": 0, "unknown": 0, "done": done, "doneToday": doneToday, "nothing": 0, "attention": len(openCards), "usage": map[string]any{}},
		"cards":       openCards,
		"recentCards": recentCards,
		"sources":     []any{},
		"lines":       []any{},
		"elsewhere":   []any{},
		"agents":      []any{},
		"channels":    []any{},
		"runs":        rawRuns,
		"hasMore":     false,
		"nextBefore":  nil,
		"pauses":      pauses,
	}, nil
}

func (s *Server) handleHubState(w http.ResponseWriter, r *http.Request) {
	before := parseIntQuery(r, "before", 0, 0, 1<<30)
	data, err := s.fetchHubStateRaw(r.Context(), before)
	if err != nil {
		writeHubError(w, err)
		return
	}
	hp := s.resolveHubPaths()
	schedules := make(map[string]string)
	if raw, rErr := os.ReadFile(hp.rulesFile); rErr == nil {
		var doc struct {
			Rules []struct {
				Name string         `json:"name"`
				When map[string]any `json:"when"`
			} `json:"rules"`
		}
		if json.Unmarshal(raw, &doc) == nil {
			for _, rl := range doc.Rules {
				if cron := anyStr(rl.When["cron"]); cron != "" && rl.Name != "" {
					schedules[rl.Name] = cron
				}
			}
		}
	}
	data["schedules"] = schedules
	data["control"] = hubControlSummary(data)
	writeJSON(w, http.StatusOK, data)
}

func hubControlSummary(state map[string]any) map[string]any {
	if _, hasPauses := state["pauses"]; !hasPauses {
		return map[string]any{
			"available": false,
			"reason":    "中台版本不支持暂停 / 恢复 / 立即运行，需要升级 agent-autoloop",
			"paused":    map[string]any{},
		}
	}
	paused := make(map[string]any)
	for _, ln := range sliceOfMaps(state, "lines") {
		if p, ok := ln["paused"]; ok && p != nil {
			if arr, ok := p.([]any); ok && len(arr) > 0 {
				paused[anyStr(ln["name"])] = arr
			}
		}
	}
	return map[string]any{"available": true, "reason": nil, "paused": paused}
}

func (s *Server) handleHubRuns(w http.ResponseWriter, r *http.Request) {
	before := parseIntQuery(r, "before", 0, 0, 1<<30)
	limit := parseIntQuery(r, "limit", 50, 1, 500)
	data, err := s.fetchHubStateRaw(r.Context(), before)
	if err != nil {
		writeHubError(w, err)
		return
	}
	runs := sliceOfMaps(data, "runs")
	if len(runs) > limit {
		runs = runs[:limit]
	}
	if runs == nil {
		runs = []map[string]any{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": runs, "count": len(runs)})
}

func (s *Server) handleHubRunWhy(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "编号不正确"})
		return
	}
	out, err := s.callHubAPI(r.Context(), http.MethodGet, fmt.Sprintf("/v1/runs/%d/why", id), nil)
	if err != nil {
		writeHubError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleHubCardAnswer(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "编号不正确"})
		return
	}
	var body struct {
		Choice *int   `json:"choice"`
		Text   string `json:"text"`
	}
	if err := decodeJSONBody(r, &body, 64*1024); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "无效的 JSON 请求体"})
		return
	}
	text := strings.TrimSpace(body.Text)
	if (body.Choice == nil) == (text == "") {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "选一个选项，或者写一句话（二选一）"})
		return
	}
	payload := map[string]any{}
	if body.Choice != nil {
		payload["choice"] = *body.Choice
	} else {
		payload["text"] = text
	}
	out, err := s.callHubAPI(r.Context(), http.MethodPost, fmt.Sprintf("/v1/cards/%d/answer", id), payload)
	if err != nil {
		writeHubError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// ── Rules File Management ─────────────────────────────────────────────────────

func sha16(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])[:16]
}

func listRulesBackups(rulesFile string, limit int) []map[string]any {
	dir := filepath.Dir(rulesFile)
	prefix := filepath.Base(rulesFile) + ".bak-"
	entries, err := os.ReadDir(dir)
	if err != nil {
		return []map[string]any{}
	}
	type bak struct {
		name  string
		size  int64
		mtime float64
		ours  bool
	}
	var ours, others []bak
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasPrefix(ent.Name(), prefix) {
			continue
		}
		fi, err := ent.Info()
		if err != nil {
			continue
		}
		suffix := strings.TrimPrefix(ent.Name(), prefix)
		b := bak{
			name:  ent.Name(),
			size:  fi.Size(),
			mtime: float64(fi.ModTime().UnixNano()) / 1e9,
			ours:  backupStampRE.MatchString(suffix),
		}
		if b.ours {
			ours = append(ours, b)
		} else {
			others = append(others, b)
		}
	}
	sort.Slice(ours, func(i, j int) bool { return ours[i].name > ours[j].name })
	sort.Slice(others, func(i, j int) bool { return others[i].mtime > others[j].mtime })
	all := append(ours, others...)
	if len(all) > limit {
		all = all[:limit]
	}
	out := make([]map[string]any, len(all))
	for i, b := range all {
		out[i] = map[string]any{"name": b.name, "size": b.size, "mtime": b.mtime, "ours": b.ours}
	}
	return out
}

func (s *Server) handleHubRules(w http.ResponseWriter, _ *http.Request) {
	hp := s.resolveHubPaths()
	raw, err := os.ReadFile(hp.rulesFile)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "找不到规则文件：" + hp.rulesFile})
		return
	}
	text := string(raw)
	var data map[string]any
	var parseErr any
	if err := json.Unmarshal(raw, &data); err != nil || data == nil {
		data = nil
		parseErr = "rules.json 现在不是合法的 JSON 对象"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"file":       hp.rulesFile,
		"version":    sha16(raw),
		"text":       text,
		"data":       data,
		"parseError": parseErr,
		"backups":    listRulesBackups(hp.rulesFile, 30),
	})
}

func (s *Server) handleHubRulesAudit(w http.ResponseWriter, r *http.Request) {
	limit := parseIntQuery(r, "limit", 50, 1, 500)
	hp := s.resolveHubPaths()
	raw, err := os.ReadFile(hp.auditFile)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"entries": []any{}})
		return
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) > limit {
		lines = lines[len(lines)-limit:]
	}
	out := make([]map[string]any, 0, len(lines))
	for i := len(lines) - 1; i >= 0; i-- {
		var m map[string]any
		if json.Unmarshal([]byte(lines[i]), &m) == nil && m != nil {
			out = append(out, m)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": out})
}

func (s *Server) validateRulesText(ctx context.Context, hp hubPaths, text string) ([]string, int, string) {
	var parsed map[string]any
	if err := json.Unmarshal([]byte(text), &parsed); err != nil || parsed == nil {
		return []string{"JSON 解析失败：" + err.Error()}, 0, ""
	}
	if len(hp.cli) == 0 {
		return nil, 0, ""
	}
	if _, err := exec.LookPath(hp.cli[0]); err != nil {
		return nil, http.StatusServiceUnavailable, fmt.Sprintf("找不到 %s 命令，没法校验，所以没写入", hp.cli[0])
	}
	tmpDir, err := os.MkdirTemp("", "kg-rules-check-")
	if err != nil {
		return nil, http.StatusServiceUnavailable, err.Error()
	}
	defer os.RemoveAll(tmpDir)
	cand := filepath.Join(tmpDir, "rules.json")
	if err := os.WriteFile(cand, []byte(text), 0o644); err != nil {
		return nil, http.StatusServiceUnavailable, err.Error()
	}

	cCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	args := append(append([]string{}, hp.cli[1:]...), "check", cand)
	cmd := exec.CommandContext(cCtx, hp.cli[0], args...)
	cmd.Dir = tmpDir
	out, runErr := cmd.CombinedOutput()
	if runErr == nil {
		return nil, 0, ""
	}
	cleaned := ansiEscapeRE.ReplaceAllString(string(out), "")
	var issues []string
	for _, ln := range strings.Split(cleaned, "\n") {
		t := strings.TrimSpace(ln)
		if t == "" || strings.HasPrefix(t, "rules.json 有问题") {
			continue
		}
		issues = append(issues, strings.ReplaceAll(t, cand, "候选文件"))
	}
	if len(issues) == 0 {
		issues = []string{"校验没通过：" + runErr.Error()}
	}
	return issues, 0, ""
}

func buildRuleCandidate(rulesFile string, original *string, rule map[string]any) (string, error) {
	raw, err := os.ReadFile(rulesFile)
	if err != nil {
		return "", err
	}
	var data map[string]any
	if err := json.Unmarshal(raw, &data); err != nil || data == nil {
		return "", errors.New("rules.json 现在不是合法的 JSON 对象")
	}
	name := strings.TrimSpace(anyStr(rule["name"]))
	if name == "" {
		return "", errors.New("规则要有名字")
	}
	rules := sliceOfMaps(data, "rules")
	idxMap := make(map[string]int, len(rules))
	for i, r := range rules {
		idxMap[anyStr(r["name"])] = i
	}
	if original == nil || *original == "" {
		if _, exists := idxMap[name]; exists {
			return "", fmt.Errorf("已经有一条叫「%s」的规则", name)
		}
		rules = append(rules, rule)
	} else {
		origIdx, ok := idxMap[*original]
		if !ok {
			return "", fmt.Errorf("没有叫「%s」的规则", *original)
		}
		if name != *original {
			if _, exists := idxMap[name]; exists {
				return "", fmt.Errorf("已经有一条叫「%s」的规则", name)
			}
		}
		rules[origIdx] = rule
	}
	data["rules"] = rules
	b, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return "", err
	}
	return string(b) + "\n", nil
}

func (s *Server) writeRulesFile(ctx context.Context, text, version, action, note string) (map[string]any, int, map[string]any) {
	s.hubWriteMu.Lock()
	defer s.hubWriteMu.Unlock()

	hp := s.resolveHubPaths()
	current, err := os.ReadFile(hp.rulesFile)
	if err != nil {
		return nil, http.StatusNotFound, map[string]any{"error": "找不到规则文件：" + hp.rulesFile}
	}
	if version != sha16(current) {
		return nil, http.StatusConflict, map[string]any{"error": "rules.json 在你打开之后被改过了，刷新后再改"}
	}
	issues, unavailCode, unavailMsg := s.validateRulesText(ctx, hp, text)
	if unavailCode != 0 {
		return nil, unavailCode, map[string]any{"error": unavailMsg}
	}
	if len(issues) > 0 {
		return nil, http.StatusUnprocessableEntity, map[string]any{"error": "校验没通过，没有写入", "issues": issues}
	}

	stamp := s.nowFn().Format("20060102-150405")
	bakName := filepath.Base(hp.rulesFile) + ".bak-" + stamp
	bakPath := filepath.Join(filepath.Dir(hp.rulesFile), bakName)
	for n := 2; fileExists(bakPath); n++ {
		bakName = fmt.Sprintf("%s.bak-%s-%d", filepath.Base(hp.rulesFile), stamp, n)
		bakPath = filepath.Join(filepath.Dir(hp.rulesFile), bakName)
	}
	if err := os.WriteFile(bakPath, current, 0o644); err != nil {
		return nil, http.StatusInternalServerError, map[string]any{"error": err.Error()}
	}
	tmpPath := filepath.Join(filepath.Dir(hp.rulesFile), "."+filepath.Base(hp.rulesFile)+".kg-tmp")
	if err := os.WriteFile(tmpPath, []byte(text), 0o644); err != nil {
		return nil, http.StatusInternalServerError, map[string]any{"error": err.Error()}
	}
	if err := os.Rename(tmpPath, hp.rulesFile); err != nil {
		return nil, http.StatusInternalServerError, map[string]any{"error": err.Error()}
	}

	afterVer := sha16([]byte(text))
	entry := map[string]any{
		"at":      s.nowFn().Format(time.RFC3339),
		"by":      "kg-web",
		"action":  action,
		"note":    note,
		"backup":  bakName,
		"before":  sha16(current),
		"after":   afterVer,
		"changes": map[string]any{"added": []string{}, "removed": []string{}, "changed": map[string]any{}, "sections": []string{}},
		"diff":    "",
	}
	_ = os.MkdirAll(filepath.Dir(hp.auditFile), 0o755)
	if fh, err := os.OpenFile(hp.auditFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
		raw, _ := json.Marshal(entry)
		_, _ = fh.Write(append(raw, '\n'))
		_ = fh.Close()
	}
	return map[string]any{"version": afterVer, "backup": bakName, "audit": entry}, 0, nil
}

func (s *Server) handleHubRulesCheck(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Text     *string        `json:"text"`
		Original *string        `json:"original"`
		Rule     map[string]any `json:"rule"`
	}
	if err := decodeJSONBody(r, &body, 2<<20); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "无效的 JSON 请求体"})
		return
	}
	hp := s.resolveHubPaths()
	var text string
	if body.Rule != nil {
		cand, err := buildRuleCandidate(hp.rulesFile, body.Original, body.Rule)
		if err != nil {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": "校验没通过，没有写入", "issues": []string{err.Error()}})
			return
		}
		text = cand
	} else if body.Text != nil {
		text = *body.Text
	} else {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "要给 text 或 rule"})
		return
	}
	issues, unavailCode, unavailMsg := s.validateRulesText(r.Context(), hp, text)
	if unavailCode != 0 {
		writeJSON(w, unavailCode, map[string]any{"error": unavailMsg})
		return
	}
	if issues == nil {
		issues = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": len(issues) == 0, "issues": issues})
}

func (s *Server) handleHubRulesSave(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Original *string        `json:"original"`
		Rule     map[string]any `json:"rule"`
		Version  string         `json:"version"`
	}
	if err := decodeJSONBody(r, &body, 2<<20); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "无效的 JSON 请求体"})
		return
	}
	hp := s.resolveHubPaths()
	text, err := buildRuleCandidate(hp.rulesFile, body.Original, body.Rule)
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": "校验没通过，没有写入", "issues": []string{err.Error()}})
		return
	}
	action := "edit"
	note := "修改规则"
	if body.Original == nil || *body.Original == "" {
		action = "create"
		note = fmt.Sprintf("新建「%s」", anyStr(body.Rule["name"]))
	} else {
		note = fmt.Sprintf("修改「%s」", *body.Original)
	}
	res, status, errObj := s.writeRulesFile(r.Context(), text, body.Version, action, note)
	if status != 0 {
		writeJSON(w, status, errObj)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleHubRulesText(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Text    string `json:"text"`
		Version string `json:"version"`
	}
	if err := decodeJSONBody(r, &body, 2<<20); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "无效的 JSON 请求体"})
		return
	}
	res, status, errObj := s.writeRulesFile(r.Context(), body.Text, body.Version, "edit-file", "直接改整个文件")
	if status != 0 {
		writeJSON(w, status, errObj)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleHubRulesRollback(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Version string `json:"version"`
		Backup  string `json:"backup"`
	}
	if err := decodeJSONBody(r, &body, 64*1024); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "无效的 JSON 请求体"})
		return
	}
	hp := s.resolveHubPaths()
	baks := listRulesBackups(hp.rulesFile, 1000)
	chosen := strings.TrimSpace(body.Backup)
	validNames := make(map[string]bool)
	firstOurs := ""
	for _, b := range baks {
		name := anyStr(b["name"])
		validNames[name] = true
		if ours, _ := b["ours"].(bool); ours && firstOurs == "" {
			firstOurs = name
		}
	}
	if chosen == "" {
		chosen = firstOurs
	}
	if chosen == "" || !validNames[chosen] {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": "校验没通过，没有写入", "issues": []string{"没有这个备份：" + chosen}})
		return
	}
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(hp.rulesFile), chosen))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	res, status, errObj := s.writeRulesFile(r.Context(), string(raw), body.Version, "rollback", "回滚到 "+chosen)
	if status != 0 {
		writeJSON(w, status, errObj)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleHubRulesControl(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name    string  `json:"name"`
		Action  string  `json:"action"`
		Scope   string  `json:"scope"`
		Reason  string  `json:"reason"`
		Until   *string `json:"until"`
		Subject string  `json:"subject"`
	}
	if err := decodeJSONBody(r, &body, 64*1024); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "无效的 JSON 请求体"})
		return
	}
	if body.Scope == "" {
		body.Scope = "rule"
	}
	if body.Name == "" || (body.Action != "pause" && body.Action != "resume" && body.Action != "run") {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "参数不合法"})
		return
	}
	seg := url.PathEscape(body.Name)
	payload := map[string]any{}
	var targetPath string
	if body.Scope == "requires" {
		if body.Action == "run" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "能力没法立即运行，只能暂停或恢复写了它的规则"})
			return
		}
		targetPath = fmt.Sprintf("/v1/requires/%s/%s", seg, body.Action)
		if body.Action == "pause" {
			if body.Reason != "" {
				payload["reason"] = strings.TrimSpace(body.Reason)
			}
			if body.Until != nil && *body.Until != "" {
				payload["until"] = *body.Until
			}
		}
	} else {
		targetPath = fmt.Sprintf("/v1/rules/%s/%s", seg, body.Action)
		if body.Action == "pause" {
			if body.Reason != "" {
				payload["reason"] = strings.TrimSpace(body.Reason)
			}
			if body.Until != nil && *body.Until != "" {
				payload["until"] = *body.Until
			}
		} else if body.Action == "run" {
			if body.Reason != "" {
				payload["reason"] = strings.TrimSpace(body.Reason)
			}
			if body.Subject != "" {
				payload["subject"] = strings.TrimSpace(body.Subject)
			}
		}
	}
	out, err := s.callHubAPI(r.Context(), http.MethodPost, targetPath, payload)
	if err != nil {
		var he *hubAPIError
		if errors.As(err, &he) && he.status == 404 && he.message == "没有这个地址" {
			writeJSON(w, http.StatusNotImplemented, map[string]any{"error": "中台版本不支持规则控制，请升级 agent-autoloop", "upgrade": true})
			return
		}
		writeHubError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func writeHubError(w http.ResponseWriter, err error) {
	var he *hubAPIError
	if errors.As(err, &he) {
		writeJSON(w, he.status, map[string]any{"error": he.message, "source": "hub"})
		return
	}
	writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error(), "source": "hub"})
}
