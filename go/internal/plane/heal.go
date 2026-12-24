package plane

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	planeStore "github.com/Zzhihon/knowledge-graph/go/internal/store/plane"
)

const (
	AuditDone        = "done"
	AuditSuggested   = "suggested"
	AuditSuggestOnly = "suggest-only"
	AuditSkipped     = "skipped"
	AuditFailed      = "failed"

	HealActionEgress  = "egress_pause"
	HealActionRestart = "service_restart"
	HealActionIndex   = "index_stale"
)

var (
	validHealModes   = map[string]bool{"off": true, "suggest": true, "auto": true}
	validHealActions = map[string]bool{HealActionEgress: true, HealActionRestart: true, HealActionIndex: true}
	severityOrder    = map[string]int{"info": 0, "warning": 1, "critical": 2}
)

// ── Heal config (.kg/plane/heal.yaml) ─────────────────────────────────────────

type HealConfig struct {
	Actions          map[string]string
	HubConfig        string
	HubTimeoutS      float64
	MinSeverity      string
	MuteRules        []string
	SilenceDays      int
	Desktop          bool
	WebhookURL       string
	CooldownS        int
	EgressRules      []string
	EgressCapability string
	MaxPauseHours    float64
	RestartRules     []string
	RestartGroups    []string
	RestartModes     []string
	RestartPerHour   int
	RecheckMinutes   int
	IndexRulePrefix  string
	RetroMinMinutes  int
	RetroRepeatDays  int
	SLO              map[string]float64
}

func DefaultHealConfig() HealConfig {
	return HealConfig{
		Actions: map[string]string{
			HealActionEgress:  "suggest",
			HealActionRestart: "suggest",
			HealActionIndex:   "suggest",
		},
		HubConfig:        "~/.agent-autoloop/config.json",
		HubTimeoutS:      15.0,
		MinSeverity:      "warning",
		SilenceDays:      7,
		Desktop:          false,
		EgressRules:      []string{"egress.outage"},
		EgressCapability: "egress",
		MaxPauseHours:    6.0,
		RestartRules:     []string{"service.down", "service.health"},
		RestartGroups:    []string{"mine"},
		RestartModes:     []string{"keepalive"},
		RestartPerHour:   2,
		RecheckMinutes:   10,
		IndexRulePrefix:  "index.",
		RetroMinMinutes:  10,
		RetroRepeatDays:  90,
		SLO: map[string]float64{
			"default": 0.99,
			"egress":  0.995,
		},
	}
}

func (c HealConfig) Mode(action string) string {
	if m, ok := c.Actions[action]; ok && m != "" {
		return m
	}
	return "suggest"
}

func (c HealConfig) SLOFor(kind string) float64 {
	if v, ok := c.SLO[kind]; ok && v > 0 {
		return v
	}
	if v, ok := c.SLO["default"]; ok && v > 0 {
		return v
	}
	return 0.99
}

func (c HealConfig) Notifies(severity, rule string) bool {
	if sliceContains(c.MuteRules, rule) {
		return false
	}
	sevRank, ok := severityOrder[severity]
	if !ok {
		sevRank = 1
	}
	minRank, ok := severityOrder[c.MinSeverity]
	if !ok {
		minRank = 1
	}
	return sevRank >= minRank
}

func parseHealList(v any, def []string) []string {
	if v == nil {
		return append([]string(nil), def...)
	}
	switch x := v.(type) {
	case string:
		return []string{x}
	case []any:
		return toStringList(x)
	case []string:
		return append([]string(nil), x...)
	default:
		return append([]string(nil), def...)
	}
}

// LoadHealSpec loads `<vault>/.kg/plane/heal.yaml` (or KG_HEAL_CONFIG / KG_HUB_CONFIG).
func LoadHealSpec(vault string) (HealConfig, error) {
	cfg := DefaultHealConfig()
	cfgPath := ""
	if env := strings.TrimSpace(os.Getenv("KG_HEAL_CONFIG")); env != "" {
		cfgPath = core.ExpandUser(env)
	} else if vault != "" {
		cfgPath = core.VaultPaths(vault).HealConfig
	}
	if cfgPath != "" {
		if rawBytes, err := os.ReadFile(cfgPath); err == nil && len(strings.TrimSpace(string(rawBytes))) > 0 {
			var raw map[string]any
			if err := yaml.Unmarshal(rawBytes, &raw); err != nil {
				return cfg, fmt.Errorf("parse heal.yaml: %w", err)
			}
			parsed, err := ParseHealSpec(raw)
			if err != nil {
				return cfg, err
			}
			cfg = parsed
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return cfg, err
		}
	}
	if envHub := strings.TrimSpace(os.Getenv("KG_HUB_CONFIG")); envHub != "" {
		cfg.HubConfig = envHub
	}
	return cfg, nil
}

// ParseHealSpec parses raw YAML map into HealConfig with strict mode validation.
func ParseHealSpec(raw map[string]any) (HealConfig, error) {
	cfg := DefaultHealConfig()
	if raw == nil {
		return cfg, nil
	}
	if acts, ok := raw["actions"].(map[string]any); ok {
		for name, modeAny := range acts {
			if !validHealActions[name] {
				return cfg, fmt.Errorf("heal.yaml：不认识的动作 %s", name)
			}
			mode := ""
			if b, ok := modeAny.(bool); ok && !b {
				mode = "off"
			} else {
				mode = fmt.Sprint(modeAny)
			}
			if !validHealModes[mode] {
				return cfg, fmt.Errorf("heal.yaml：%s 只能是 off / suggest / auto，不是 %s", name, mode)
			}
			cfg.Actions[name] = mode
		}
	}
	if hub, ok := raw["hub"].(map[string]any); ok {
		if cf := mapString(hub, "config_file"); cf != "" {
			cfg.HubConfig = cf
		}
		if to, ok := mapFloat(hub, "timeout"); ok && to > 0 {
			cfg.HubTimeoutS = to
		}
	}
	if notify, ok := raw["notify"].(map[string]any); ok {
		if ms := mapString(notify, "min_severity"); ms != "" {
			if _, ok := severityOrder[ms]; !ok {
				return cfg, fmt.Errorf("heal.yaml：notify.min_severity 不合法：%s", ms)
			}
			cfg.MinSeverity = ms
		}
		cfg.MuteRules = parseHealList(notify["mute_rules"], cfg.MuteRules)
		if sd, ok := mapInt(notify, "silence_days"); ok && sd > 0 {
			cfg.SilenceDays = sd
		}
		if d, ok := mapBool(notify, "desktop"); ok {
			cfg.Desktop = d
		}
		if wu := mapString(notify, "webhook_url"); wu != "" {
			cfg.WebhookURL = wu
		}
		if cs, ok := mapInt(notify, "cooldown_s"); ok && cs >= 0 {
			cfg.CooldownS = cs
		}
	}
	if eg, ok := raw["egress"].(map[string]any); ok {
		cfg.EgressRules = parseHealList(eg["rules"], cfg.EgressRules)
		if capStr := mapString(eg, "capability"); capStr != "" {
			cfg.EgressCapability = capStr
		}
		if mp, ok := mapFloat(eg, "max_pause_hours"); ok && mp > 0 {
			cfg.MaxPauseHours = mp
		}
	}
	if sr, ok := raw["service_restart"].(map[string]any); ok {
		cfg.RestartRules = parseHealList(sr["rules"], cfg.RestartRules)
		cfg.RestartGroups = parseHealList(sr["groups"], cfg.RestartGroups)
		cfg.RestartModes = parseHealList(sr["modes"], cfg.RestartModes)
		if ph, ok := mapInt(sr, "per_hour"); ok && ph > 0 {
			cfg.RestartPerHour = ph
		}
		if rm, ok := mapInt(sr, "recheck_minutes"); ok && rm > 0 {
			cfg.RecheckMinutes = rm
		}
	}
	if idx, ok := raw["index"].(map[string]any); ok {
		if p := mapString(idx, "rule_prefix"); p != "" {
			cfg.IndexRulePrefix = p
		}
	}
	if retro, ok := raw["retro"].(map[string]any); ok {
		if mm, ok := mapInt(retro, "min_minutes"); ok && mm >= 0 {
			cfg.RetroMinMinutes = mm
		}
		if rd, ok := mapInt(retro, "repeat_days"); ok && rd > 0 {
			cfg.RetroRepeatDays = rd
		}
	}
	if slo, ok := raw["slo"].(map[string]any); ok {
		for k, v := range slo {
			if f, ok := mapFloat(map[string]any{"v": v}, "v"); ok {
				cfg.SLO[k] = f
			}
		}
	}
	return cfg, nil
}

// ── Audit log (.kg/plane/heal-audit.jsonl) ───────────────────────────────────

type AuditEntry struct {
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

func AuditPath(vault string) string {
	return filepath.Join(core.VaultPaths(vault).PlaneDir, "heal-audit.jsonl")
}

func newAuditID(now int64) string {
	var b [2]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("h%d-%s", now, hex.EncodeToString(b[:]))
}

func AppendAudit(vault string, entry AuditEntry) (AuditEntry, error) {
	if entry.Detail == nil {
		entry.Detail = map[string]any{}
	}
	p := AuditPath(vault)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return entry, err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(entry); err != nil {
		return entry, err
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return entry, err
	}
	defer f.Close()
	_, err = f.Write(buf.Bytes())
	return entry, err
}

func RecordAudit(vault string, now int64, incident *int64, action, mode, result, target string, detail map[string]any, undo string, undoOf *string) AuditEntry {
	id := newAuditID(now)
	entry := AuditEntry{
		ID:       id,
		At:       now,
		Incident: incident,
		Action:   action,
		Mode:     mode,
		Result:   result,
		Target:   target,
		Detail:   nonNilMap(detail),
		Undo:     strings.ReplaceAll(undo, "<id>", id),
		UndoOf:   undoOf,
	}
	_, _ = AppendAudit(vault, entry)
	return entry
}

func ReadAudit(vault string) []AuditEntry {
	raw, err := os.ReadFile(AuditPath(vault))
	if err != nil {
		return nil
	}
	var out []AuditEntry
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var e AuditEntry
		if json.Unmarshal([]byte(line), &e) == nil && e.ID != "" {
			if e.Detail == nil {
				e.Detail = map[string]any{}
			}
			out = append(out, e)
		}
	}
	return out
}

func UndoneAuditIDs(entries []AuditEntry) map[string]bool {
	out := map[string]bool{}
	for _, e := range entries {
		if e.UndoOf != nil && *e.UndoOf != "" && e.Result == AuditDone {
			out[*e.UndoOf] = true
		}
	}
	return out
}

func AuditForIncident(vault string, incidentID int64) []AuditEntry {
	var out []AuditEntry
	for _, e := range ReadAudit(vault) {
		if e.Incident != nil && *e.Incident == incidentID {
			out = append(out, e)
		}
	}
	return out
}

func ActiveAudit(vault string, incidentID int64, action string) []AuditEntry {
	entries := ReadAudit(vault)
	undone := UndoneAuditIDs(entries)
	var out []AuditEntry
	for _, e := range entries {
		if e.Incident != nil && *e.Incident == incidentID &&
			e.Action == action && e.Result == AuditDone &&
			!undone[e.ID] && (e.UndoOf == nil || *e.UndoOf == "") {
			out = append(out, e)
		}
	}
	return out
}

func AuditEntryView(e AuditEntry, undone map[string]bool) map[string]any {
	isUndone := undone[e.ID]
	undoable := e.Result == AuditDone && (e.UndoOf == nil || *e.UndoOf == "") && !isUndone &&
		(e.Action == "pause_capability" || e.Action == "index_stale" || e.Action == "silence")
	return map[string]any{
		"id":       e.ID,
		"at":       e.At,
		"incident": e.Incident,
		"action":   e.Action,
		"mode":     e.Mode,
		"result":   e.Result,
		"target":   e.Target,
		"detail":   e.Detail,
		"undo":     e.Undo,
		"undo_of":  e.UndoOf,
		"undone":   isUndone,
		"undoable": undoable,
	}
}

// ── Silence (.kg/plane/silence.json) ──────────────────────────────────────────

func SilencePath(vault string) string {
	return filepath.Join(core.VaultPaths(vault).PlaneDir, "silence.json")
}

func silenceKey(rule, resourceID string) string { return rule + "|" + resourceID }

func readSilenceFile(vault string) map[string]map[string]any {
	raw, err := os.ReadFile(SilencePath(vault))
	if err != nil {
		return map[string]map[string]any{}
	}
	out := map[string]map[string]any{}
	if json.Unmarshal(raw, &out) != nil || out == nil {
		return map[string]map[string]any{}
	}
	return out
}

func ActiveSilences(vault string, now int64) map[string]map[string]any {
	out := map[string]map[string]any{}
	for k, v := range readSilenceFile(vault) {
		if until, ok := mapInt64(v, "until"); ok && until > now {
			out[k] = v
		}
	}
	return out
}

func IsSilenced(vault, rule, resourceID string, now int64) map[string]any {
	return ActiveSilences(vault, now)[silenceKey(rule, resourceID)]
}

func AddSilence(vault, rule, resourceID string, now int64, days int, reason string, incident *int64) map[string]any {
	data := ActiveSilences(vault, now)
	item := map[string]any{
		"rule":     rule,
		"resource": resourceID,
		"since":    now,
		"until":    now + int64(days)*planeStore.Day,
		"reason":   reason,
		"incident": incident,
	}
	data[silenceKey(rule, resourceID)] = item
	_ = writeJSONAtomic(SilencePath(vault), data)
	return item
}

func RemoveSilence(vault, rule, resourceID string, now int64) bool {
	data := ActiveSilences(vault, now)
	key := silenceKey(rule, resourceID)
	_, existed := data[key]
	delete(data, key)
	_ = writeJSONAtomic(SilencePath(vault), data)
	return existed
}

// ── Index status (.kg/index/status.json) ──────────────────────────────────────

type IndexStatus struct {
	Stale     bool   `json:"stale"`
	Since     *int64 `json:"since"`
	Reason    string `json:"reason"`
	Incident  *int64 `json:"incident"`
	UpdatedAt *int64 `json:"updated_at"`
}

func IndexStatusPath(vault string) string {
	return filepath.Join(core.VaultPaths(vault).IndexDir, "status.json")
}

func ReadIndexStatus(vault string) IndexStatus {
	raw, err := os.ReadFile(IndexStatusPath(vault))
	if err != nil {
		return IndexStatus{}
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return IndexStatus{}
	}
	stale, _ := mapBool(m, "stale")
	var since, inc, upd *int64
	if v, ok := mapInt64(m, "since"); ok {
		since = &v
	}
	if v, ok := mapInt64(m, "incident"); ok {
		inc = &v
	}
	if v, ok := mapInt64(m, "updated_at"); ok {
		upd = &v
	}
	return IndexStatus{
		Stale:     stale,
		Since:     since,
		Reason:    mapString(m, "reason"),
		Incident:  inc,
		UpdatedAt: upd,
	}
}

func writeIndexStatusMerged(vault string, st IndexStatus) IndexStatus {
	p := IndexStatusPath(vault)
	merged := map[string]any{}
	if raw, err := os.ReadFile(p); err == nil {
		_ = json.Unmarshal(raw, &merged)
	}
	merged["stale"] = st.Stale
	merged["since"] = st.Since
	merged["reason"] = st.Reason
	merged["incident"] = st.Incident
	merged["updated_at"] = st.UpdatedAt
	_ = writeJSONAtomic(p, merged)
	return st
}

func MarkIndexStale(vault, reason string, incident *int64, now int64) IndexStatus {
	cur := ReadIndexStatus(vault)
	since := now
	if cur.Stale && cur.Since != nil && *cur.Since > 0 {
		since = *cur.Since
	}
	u := now
	return writeIndexStatusMerged(vault, IndexStatus{
		Stale: true, Since: &since, Reason: reason, Incident: incident, UpdatedAt: &u,
	})
}

func MarkIndexFresh(vault string, now int64) IndexStatus {
	u := now
	return writeIndexStatusMerged(vault, IndexStatus{
		Stale: false, Since: nil, Reason: "", Incident: nil, UpdatedAt: &u,
	})
}

// ── Hub actions interface & HTTP implementation ───────────────────────────────

type HubErrorKind int

const (
	HubErrGeneral HubErrorKind = iota
	HubErrUnsupported
	HubErrNothingRequires
)

type HubActionError struct {
	Kind    HubErrorKind
	Status  int
	Message string
}

func (e *HubActionError) Error() string { return e.Message }

type HubRuleRef struct {
	Name      string
	Scheduled bool
	Paused    bool
	SkippedAt *int64
}

type HubActions interface {
	PauseCapability(ctx context.Context, capName, reason string, until *int64) (map[string]any, error)
	ResumeCapability(ctx context.Context, capName string) (map[string]any, error)
	RunRule(ctx context.Context, name, reason string) (map[string]any, error)
	ListRulesRequiring(ctx context.Context, capName string) ([]HubRuleRef, error)
}

type HTTPHubActions struct {
	ConfigFile string
	Timeout    time.Duration
}

func (h HTTPHubActions) readConfig() (string, string, error) {
	raw, err := os.ReadFile(core.ExpandUser(h.ConfigFile))
	if errors.Is(err, os.ErrNotExist) {
		return "", "", &HubActionError{Status: 503, Message: "找不到中台的 config.json"}
	}
	if err != nil {
		return "", "", &HubActionError{Status: 503, Message: fmt.Sprintf("读不了中台的 config.json：%v", err)}
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return "", "", &HubActionError{Status: 503, Message: "读不了中台的 config.json：JSON 解析失败"}
	}
	baseURL := strings.TrimRight(mapString(cfg, "url"), "/")
	owner := mapString(cfg, "owner")
	if baseURL == "" || owner == "" {
		return "", "", &HubActionError{Status: 503, Message: "中台的 config.json 里没有地址或本人的密钥"}
	}
	return baseURL, owner, nil
}

func scrubHubSecret(text, secret string) string {
	if secret == "" {
		return text
	}
	return strings.ReplaceAll(text, secret, "***")
}

func (h HTTPHubActions) call(ctx context.Context, method, reqPath string, body map[string]any) (any, error) {
	baseURL, owner, err := h.readConfig()
	if err != nil {
		return nil, err
	}
	timeout := h.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	var bodyReader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		bodyReader = bytes.NewReader(b)
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, method, baseURL+reqPath, bodyReader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+owner)
	req.Header.Set("Content-Type", "application/json")

	tr := &http.Transport{Proxy: nil, DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: timeout}

	resp, err := client.Do(req)
	if err != nil {
		return nil, &HubActionError{Status: 502, Message: scrubHubSecret(fmt.Sprintf("中台没响应：%v", err), owner)}
	}
	defer resp.Body.Close()
	rawResp, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	text := scrubHubSecret(string(rawResp), owner)
	if resp.StatusCode >= 400 {
		msg := text
		var errObj map[string]any
		if json.Unmarshal([]byte(text), &errObj) == nil {
			if e := mapString(errObj, "error"); e != "" {
				msg = e
			}
		}
		if msg == "" {
			msg = fmt.Sprintf("中台返回 %d", resp.StatusCode)
		}
		msg = scrubHubSecret(truncateStr(msg, 500), owner)
		if resp.StatusCode == 404 && strings.Contains(msg, "requires") {
			return nil, &HubActionError{Kind: HubErrNothingRequires, Status: 404, Message: msg}
		}
		if resp.StatusCode == 404 && !strings.Contains(msg, "规则") {
			parts := strings.Split(reqPath, "/")
			seg := ""
			if len(parts) > 2 {
				seg = parts[2]
			}
			return nil, &HubActionError{
				Kind:    HubErrUnsupported,
				Status:  404,
				Message: fmt.Sprintf("中台没有 %s 接口（版本旧）：%s", seg, msg),
			}
		}
		return nil, &HubActionError{Status: resp.StatusCode, Message: msg}
	}
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	var parsed any
	if err := json.Unmarshal([]byte(text), &parsed); err != nil {
		return nil, &HubActionError{Status: 502, Message: "中台返回的不是 JSON：" + truncateStr(text, 200)}
	}
	return parsed, nil
}

func (h HTTPHubActions) PauseCapability(ctx context.Context, capName, reason string, until *int64) (map[string]any, error) {
	body := map[string]any{"reason": truncateStr(reason, 200)}
	if until != nil {
		body["until"] = time.Unix(*until, 0).Local().Format(time.RFC3339)
	}
	res, err := h.call(ctx, http.MethodPost, "/v1/requires/"+url.PathEscape(capName)+"/pause", body)
	if err != nil {
		return nil, err
	}
	m, _ := res.(map[string]any)
	return nonNilMap(m), nil
}

func (h HTTPHubActions) ResumeCapability(ctx context.Context, capName string) (map[string]any, error) {
	res, err := h.call(ctx, http.MethodPost, "/v1/requires/"+url.PathEscape(capName)+"/resume", map[string]any{})
	if err != nil {
		return nil, err
	}
	m, _ := res.(map[string]any)
	return nonNilMap(m), nil
}

func (h HTTPHubActions) RunRule(ctx context.Context, name, reason string) (map[string]any, error) {
	res, err := h.call(ctx, http.MethodPost, "/v1/rules/"+url.PathEscape(name)+"/run", map[string]any{"reason": truncateStr(reason, 200)})
	if err != nil {
		return nil, err
	}
	m, _ := res.(map[string]any)
	return nonNilMap(m), nil
}

func (h HTTPHubActions) ListRulesRequiring(ctx context.Context, capName string) ([]HubRuleRef, error) {
	res, err := h.call(ctx, http.MethodGet, "/v1/state", nil)
	if err != nil {
		return nil, err
	}
	state, _ := res.(map[string]any)
	linesRaw, _ := state["lines"].([]any)
	hasRequires := false
	for _, lAny := range linesRaw {
		if lm, ok := lAny.(map[string]any); ok {
			if _, exists := lm["requires"]; exists {
				hasRequires = true
				break
			}
		}
	}
	if len(linesRaw) > 0 && !hasRequires {
		return nil, &HubActionError{Kind: HubErrUnsupported, Status: 404, Message: "中台的 /v1/state 没有 requires（版本旧）"}
	}
	skipped := map[string]int64{}
	if skRaw, ok := state["skipped"].([]any); ok {
		for _, evAny := range skRaw {
			ev, ok := evAny.(map[string]any)
			if !ok {
				continue
			}
			at := parseISOEpoch(mapString(ev, "receivedAt"))
			if at == nil {
				continue
			}
			for _, name := range toStringList(ev["rules"]) {
				if *at > skipped[name] {
					skipped[name] = *at
				}
			}
		}
	}
	var out []HubRuleRef
	for _, lAny := range linesRaw {
		line, ok := lAny.(map[string]any)
		if !ok {
			continue
		}
		if !sliceContains(toStringList(line["requires"]), capName) {
			continue
		}
		name := mapString(line, "name")
		if name == "" {
			name = mapString(line, "id")
		}
		var lastSkip *int64
		if cronAt := parseISOEpoch(mapString(line, "skippedAt")); cronAt != nil {
			v := *cronAt
			lastSkip = &v
		}
		if evAt, ok := skipped[name]; ok && (lastSkip == nil || evAt > *lastSkip) {
			v := evAt
			lastSkip = &v
		}
		paused, _ := mapBool(line, "paused")
		out = append(out, HubRuleRef{
			Name:      name,
			Scheduled: line["every"] != nil && fmt.Sprint(line["every"]) != "",
			Paused:    paused,
			SkippedAt: lastSkip,
		})
	}
	return out, nil
}

// ── Heal actions engine ───────────────────────────────────────────────────────

type HealContext struct {
	Ctx    context.Context
	Vault  string
	Config HealConfig
	Now    int64
	Hub    HubActions
	Run    CommandRunner
	UID    int
	DryRun bool
}

func (h HealContext) context() context.Context {
	if h.Ctx != nil {
		return h.Ctx
	}
	return context.Background()
}

type HealOutcome struct {
	Action    string
	Mode      string
	Result    string
	Text      string
	AuditID   string
	Option    string
	Later     map[string]any
	DeferCard bool
}

func RecheckKey(incidentID int64) string {
	return fmt.Sprintf("plane-recheck-%d", incidentID)
}

func RestartLabel(cfg HealConfig, res *planeStore.Resource) string {
	if res == nil || res.Kind != "service" {
		return ""
	}
	if !sliceContains(cfg.RestartGroups, mapString(res.Attrs, "group")) {
		return ""
	}
	if mapString(res.Attrs, "manager") == "launchd" {
		if !sliceContains(cfg.RestartModes, mapString(res.Attrs, "mode")) {
			return ""
		}
		return mapString(res.Attrs, "label")
	}
	return mapString(res.Attrs, "owner")
}

func HealKindOf(cfg HealConfig, inc planeStore.Incident, res *planeStore.Resource) string {
	if sliceContains(cfg.EgressRules, inc.Rule) {
		return HealActionEgress
	}
	if strings.HasPrefix(inc.Rule, cfg.IndexRulePrefix) {
		return HealActionIndex
	}
	if sliceContains(cfg.RestartRules, inc.Rule) && RestartLabel(cfg, res) != "" {
		return HealActionRestart
	}
	return ""
}

func (h HealContext) record(incID int64, action, mode, result, target string, detail map[string]any, undo string, undoOf *string) AuditEntry {
	idCopy := incID
	if h.DryRun {
		id := newAuditID(h.Now)
		return AuditEntry{ID: id, At: h.Now, Incident: &idCopy, Action: action, Mode: mode, Result: result, Target: target, Detail: nonNilMap(detail), Undo: strings.ReplaceAll(undo, "<id>", id), UndoOf: undoOf}
	}
	return RecordAudit(h.Vault, h.Now, &idCopy, action, mode, result, target, detail, undo, undoOf)
}

func suggestedBefore(vault string, incID int64, action string) bool {
	for _, e := range AuditForIncident(vault, incID) {
		if e.Action == action && e.Result == AuditSuggested {
			return true
		}
	}
	return false
}

func healPause(h HealContext, inc planeStore.Incident, mode string) HealOutcome {
	capName := h.Config.EgressCapability
	if active := ActiveAudit(h.Vault, inc.ID, "pause_capability"); len(active) > 0 {
		rules := toStringList(active[0].Detail["rules"])
		return HealOutcome{
			Action:  HealActionEgress,
			Mode:    mode,
			Result:  AuditDone,
			Text:    fmt.Sprintf("已暂停 %d 条依赖出口的规则：%s", len(rules), strings.Join(rules, "、")),
			AuditID: active[0].ID,
		}
	}
	if h.Hub == nil {
		e := h.record(inc.ID, "pause_capability", mode, AuditSuggestOnly, capName, map[string]any{"why": "没有配置中台"}, "", nil)
		return HealOutcome{Action: HealActionEgress, Mode: mode, Result: AuditSuggestOnly, Text: "建议手动暂停依赖出口的规则（没有配置中台）", AuditID: e.ID}
	}
	until := h.Now + int64(h.Config.MaxPauseHours*3600)
	if h.DryRun {
		return HealOutcome{Action: HealActionEgress, Mode: mode, Result: AuditDone, Text: fmt.Sprintf("（演练）将暂停 requires %s 的规则", capName)}
	}
	ans, err := h.Hub.PauseCapability(h.context(), capName, fmt.Sprintf("事故 #%d：出口断线", inc.ID), &until)
	if err != nil {
		var he *HubActionError
		if errors.As(err, &he) {
			if he.Kind == HubErrUnsupported {
				e := h.record(inc.ID, "pause_capability", mode, AuditSuggestOnly, capName, map[string]any{"why": he.Message}, "", nil)
				return HealOutcome{Action: HealActionEgress, Mode: mode, Result: AuditSuggestOnly, Text: "中台不支持按能力暂停，只能建议：手动运行 agent-autoloop pause --requires " + capName, AuditID: e.ID}
			}
			if he.Kind == HubErrNothingRequires {
				e := h.record(inc.ID, "pause_capability", mode, AuditSkipped, capName, map[string]any{"why": "没有规则写了 requires " + capName}, "", nil)
				return HealOutcome{Action: HealActionEgress, Mode: mode, Result: AuditSkipped, Text: fmt.Sprintf("没有规则写 requires %s，不用暂停", capName), AuditID: e.ID}
			}
		}
		e := h.record(inc.ID, "pause_capability", mode, AuditFailed, capName, map[string]any{"why": err.Error()}, "", nil)
		return HealOutcome{Action: HealActionEgress, Mode: mode, Result: AuditFailed, Text: fmt.Sprintf("暂停依赖出口的规则没成功：%v", err), AuditID: e.ID}
	}
	rules := toStringList(ans["rules"])
	e := h.record(inc.ID, "pause_capability", mode, AuditDone, capName, map[string]any{"rules": rules, "until": until}, fmt.Sprintf("恢复 requires %s 的规则（kg plane heal undo <id>）", capName), nil)
	joined := strings.Join(rules, "、")
	if joined == "" {
		joined = "无"
	}
	return HealOutcome{
		Action:  HealActionEgress,
		Mode:    mode,
		Result:  AuditDone,
		Text:    fmt.Sprintf("已暂停 %d 条依赖出口的规则：%s（最多停到 %g 小时后）", len(rules), joined, h.Config.MaxPauseHours),
		AuditID: e.ID,
	}
}

func healKickstart(h HealContext, inc planeStore.Incident, label, mode string) HealOutcome {
	entries := ReadAudit(h.Vault)
	for _, e := range entries {
		if e.Incident != nil && *e.Incident == inc.ID && e.Action == "kickstart" && e.Result == AuditDone {
			return HealOutcome{Action: HealActionRestart, Mode: mode, Result: AuditDone, Text: fmt.Sprintf("已经重启过 %s，等复查", label), DeferCard: true}
		}
	}
	recent := 0
	for _, e := range entries {
		if e.Action == "kickstart" && e.Target == label && e.Result == AuditDone && e.At > h.Now-3600 {
			recent++
		}
	}
	if recent >= h.Config.RestartPerHour {
		e := h.record(inc.ID, "kickstart", mode, AuditSkipped, label, map[string]any{"why": fmt.Sprintf("1 小时内已重启 %d 次", recent)}, "", nil)
		return HealOutcome{Action: HealActionRestart, Mode: mode, Result: AuditSkipped, Text: fmt.Sprintf("1 小时内已经自动重启 %s %d 次，不再重启，交给你", label, recent), AuditID: e.ID}
	}
	uid := h.UID
	if uid == 0 {
		uid = os.Getuid()
	}
	argv := []string{"launchctl", "kickstart", "-k", fmt.Sprintf("gui/%d/%s", uid, label)}
	if h.DryRun {
		return HealOutcome{Action: HealActionRestart, Mode: mode, Result: AuditDone, Text: fmt.Sprintf("（演练）将重启 %s，%d 分钟后复查", label, h.Config.RecheckMinutes), DeferCard: true}
	}
	runner := h.Run
	if runner == nil {
		runner = RunCommand
	}
	if _, err := runner(h.context(), argv, 20*time.Second); err != nil {
		e := h.record(inc.ID, "kickstart", mode, AuditFailed, label, map[string]any{"why": truncateStr(err.Error(), 300)}, "", nil)
		return HealOutcome{Action: HealActionRestart, Mode: mode, Result: AuditFailed, Text: fmt.Sprintf("重启 %s 没成功：%s", label, truncateStr(err.Error(), 200)), AuditID: e.ID}
	}
	e := h.record(inc.ID, "kickstart", mode, AuditDone, label, map[string]any{"argv": argv[:3]}, "重启不能撤销", nil)
	mins := h.Config.RecheckMinutes
	return HealOutcome{
		Action:    HealActionRestart,
		Mode:      mode,
		Result:    AuditDone,
		Text:      fmt.Sprintf("已重启 %s，%d 分钟后复查", label, mins),
		AuditID:   e.ID,
		DeferCard: true,
		Later: map[string]any{
			"key":   RecheckKey(inc.ID),
			"at_ts": h.Now + int64(mins)*60,
			"about": fmt.Sprintf("incident:%d 重启后复查", inc.ID),
		},
	}
}

func healMarkIndexStale(h HealContext, inc planeStore.Incident, mode string) HealOutcome {
	active := ActiveAudit(h.Vault, inc.ID, "index_stale")
	if len(active) == 0 {
		reason := inc.Summary
		if reason == "" {
			reason = inc.Rule
		}
		if !h.DryRun {
			idCopy := inc.ID
			MarkIndexStale(h.Vault, reason, &idCopy, h.Now)
		}
		e := h.record(inc.ID, "index_stale", mode, AuditDone, "index:kg:main", nil, "把索引标回正常（kg plane heal undo <id>）", nil)
		active = []AuditEntry{e}
	}
	return HealOutcome{
		Action:  HealActionIndex,
		Mode:    mode,
		Result:  AuditDone,
		Text:    "已把索引标成过期，检索会提示结果可能不全",
		AuditID: active[0].ID,
	}
}

func HealOnOpen(h HealContext, inc planeStore.Incident, res *planeStore.Resource) []HealOutcome {
	kind := HealKindOf(h.Config, inc, res)
	switch kind {
	case HealActionEgress:
		mode := h.Config.Mode(HealActionEgress)
		if mode == "off" {
			return nil
		}
		if mode == "auto" {
			return []HealOutcome{healPause(h, inc, "auto")}
		}
		var names []string
		why := ""
		if h.Hub == nil {
			why = "没有配置中台"
		} else {
			refs, err := h.Hub.ListRulesRequiring(h.context(), h.Config.EgressCapability)
			if err != nil {
				why = err.Error()
			} else {
				for _, r := range refs {
					names = append(names, r.Name)
				}
				if len(names) == 0 {
					return nil
				}
			}
		}
		which := ""
		if len(names) > 0 {
			which = fmt.Sprintf(" %d 条（%s）", len(names), strings.Join(names, "、"))
		}
		text := fmt.Sprintf("建议：暂停依赖出口的规则%s，恢复后补跑", which)
		if why != "" {
			text += fmt.Sprintf("（%s）", why)
		}
		if !suggestedBefore(h.Vault, inc.ID, "pause_capability") {
			h.record(inc.ID, "pause_capability", "suggest", AuditSuggested, h.Config.EgressCapability, map[string]any{"rules": names}, "", nil)
		}
		return []HealOutcome{{Action: HealActionEgress, Mode: "suggest", Result: AuditSuggested, Text: text, Option: "照建议做：暂停依赖出口的规则"}}

	case HealActionRestart:
		mode := h.Config.Mode(HealActionRestart)
		label := RestartLabel(h.Config, res)
		if mode == "off" || label == "" {
			return nil
		}
		if mode == "auto" {
			return []HealOutcome{healKickstart(h, inc, label, "auto")}
		}
		if !suggestedBefore(h.Vault, inc.ID, "kickstart") {
			h.record(inc.ID, "kickstart", "suggest", AuditSuggested, label, nil, "", nil)
		}
		return []HealOutcome{{
			Action: HealActionRestart,
			Mode:   "suggest",
			Result: AuditSuggested,
			Text:   fmt.Sprintf("建议：launchctl kickstart -k gui/<uid>/%s", label),
			Option: "照建议做：重启 " + label,
		}}

	case HealActionIndex:
		mode := h.Config.Mode(HealActionIndex)
		if mode == "off" {
			return nil
		}
		if mode == "suggest" {
			if !suggestedBefore(h.Vault, inc.ID, "index_stale") {
				h.record(inc.ID, "index_stale", "suggest", AuditSuggested, "index:kg:main", nil, "", nil)
			}
			return []HealOutcome{{
				Action: HealActionIndex,
				Mode:   "suggest",
				Result: AuditSuggested,
				Text:   "建议：把索引标成过期，检索提示结果可能不全",
				Option: "照建议做：标记索引过期",
			}}
		}
		return []HealOutcome{healMarkIndexStale(h, inc, mode)}
	}
	return nil
}

func HealRunSuggestion(h HealContext, inc planeStore.Incident, res *planeStore.Resource) []HealOutcome {
	if inc.ClosedAt != nil {
		return []HealOutcome{{Mode: "owner", Result: AuditSkipped, Text: "事故已经恢复，不用再做"}}
	}
	switch HealKindOf(h.Config, inc, res) {
	case HealActionEgress:
		return []HealOutcome{healPause(h, inc, "owner")}
	case HealActionRestart:
		label := RestartLabel(h.Config, res)
		if label == "" {
			return nil
		}
		return []HealOutcome{healKickstart(h, inc, label, "owner")}
	case HealActionIndex:
		return []HealOutcome{healMarkIndexStale(h, inc, "owner")}
	}
	return nil
}

func healResume(h HealContext, inc planeStore.Incident, pause AuditEntry, mode, why string) []HealOutcome {
	capName := pause.Target
	if h.Hub == nil {
		return []HealOutcome{{Action: HealActionEgress, Mode: mode, Result: AuditFailed, Text: "没有配置中台，没法恢复规则"}}
	}
	if h.DryRun {
		return []HealOutcome{{Action: HealActionEgress, Mode: mode, Result: AuditDone, Text: fmt.Sprintf("（演练）将恢复 requires %s 的规则", capName)}}
	}
	ans, err := h.Hub.ResumeCapability(h.context(), capName)
	if err != nil {
		h.record(inc.ID, "resume_capability", mode, AuditFailed, capName, map[string]any{"why": err.Error()}, "", nil)
		return []HealOutcome{{Action: HealActionEgress, Mode: mode, Result: AuditFailed, Text: fmt.Sprintf("恢复依赖出口的规则没成功：%v", err)}}
	}
	still := toStringList(ans["stillPaused"])
	undoOf := pause.ID
	e := h.record(inc.ID, "resume_capability", mode, AuditDone, capName, map[string]any{
		"why":         why,
		"rules":       ans["rules"],
		"stillPaused": still,
	}, "", &undoOf)
	txt := fmt.Sprintf("已恢复 requires %s 的规则", capName)
	if len(still) > 0 {
		txt += fmt.Sprintf("（仍单独暂停：%s）", strings.Join(still, "、"))
	}
	out := []HealOutcome{{Action: HealActionEgress, Mode: mode, Result: AuditDone, Text: txt, AuditID: e.ID}}
	out = append(out, healCatchUp(h, inc, pause, mode)...)
	return out
}

func healCatchUp(h HealContext, inc planeStore.Incident, pause AuditEntry, mode string) []HealOutcome {
	already := map[string]bool{}
	for _, e := range AuditForIncident(h.Vault, inc.ID) {
		if e.Action == "run_rule" && e.Result == AuditDone {
			already[e.Target] = true
		}
	}
	refs, err := h.Hub.ListRulesRequiring(h.context(), pause.Target)
	if err != nil {
		return []HealOutcome{{Action: HealActionEgress, Mode: mode, Result: AuditFailed, Text: fmt.Sprintf("读不到错过了哪些规则，没有补跑：%v", err)}}
	}
	var ran []string
	var out []HealOutcome
	for _, ref := range refs {
		if ref.SkippedAt == nil || *ref.SkippedAt < pause.At || already[ref.Name] {
			continue
		}
		if ref.Paused {
			h.record(inc.ID, "run_rule", mode, AuditSkipped, ref.Name, map[string]any{"why": "还在暂停"}, "", nil)
			continue
		}
		ans, rErr := h.Hub.RunRule(h.context(), ref.Name, fmt.Sprintf("事故 #%d 恢复后补跑", inc.ID))
		if rErr != nil {
			h.record(inc.ID, "run_rule", mode, AuditFailed, ref.Name, map[string]any{"why": rErr.Error()}, "", nil)
			out = append(out, HealOutcome{Action: HealActionEgress, Mode: mode, Result: AuditFailed, Text: fmt.Sprintf("补跑 %s 没成功：%v", ref.Name, rErr)})
			continue
		}
		h.record(inc.ID, "run_rule", mode, AuditDone, ref.Name, map[string]any{"skipped_at": *ref.SkippedAt, "run": ans["run"]}, "", nil)
		ran = append(ran, ref.Name)
	}
	if len(ran) > 0 {
		out = append(out, HealOutcome{Action: HealActionEgress, Mode: mode, Result: AuditDone, Text: fmt.Sprintf("补跑了 %d 条：%s", len(ran), strings.Join(ran, "、"))})
	}
	return out
}

func HealOnClose(h HealContext, inc planeStore.Incident) []HealOutcome {
	var out []HealOutcome
	for _, pause := range ActiveAudit(h.Vault, inc.ID, "pause_capability") {
		out = append(out, healResume(h, inc, pause, pause.Mode, "事故恢复")...)
	}
	for _, stale := range ActiveAudit(h.Vault, inc.ID, "index_stale") {
		if !h.DryRun {
			MarkIndexFresh(h.Vault, h.Now)
		}
		undoOf := stale.ID
		e := h.record(inc.ID, "index_fresh", stale.Mode, AuditDone, stale.Target, nil, "", &undoOf)
		out = append(out, HealOutcome{Action: HealActionIndex, Mode: stale.Mode, Result: AuditDone, Text: "索引标回正常", AuditID: e.ID})
	}
	return out
}

// UndoHeal undoes a single audited action by audit ID.
func UndoHeal(h HealContext, auditID string) (HealOutcome, error) {
	entries := ReadAudit(h.Vault)
	var target *AuditEntry
	for i := range entries {
		if entries[i].ID == auditID {
			target = &entries[i]
			break
		}
	}
	if target == nil {
		return HealOutcome{}, fmt.Errorf("审计记录里没有 %s", auditID)
	}
	if target.Result != AuditDone || (target.UndoOf != nil && *target.UndoOf != "") {
		return HealOutcome{}, fmt.Errorf("%s 没有实际执行（%s），不用撤销", auditID, target.Result)
	}
	if UndoneAuditIDs(entries)[target.ID] {
		return HealOutcome{}, fmt.Errorf("%s 已经撤销过了", auditID)
	}
	var incID int64
	if target.Incident != nil {
		incID = *target.Incident
	}
	inc := planeStore.Incident{ID: incID}
	undoOf := target.ID
	switch target.Action {
	case "pause_capability":
		outs := healResume(h, inc, *target, "owner", "本人撤销")
		return outs[0], nil
	case "index_stale":
		if !h.DryRun {
			MarkIndexFresh(h.Vault, h.Now)
		}
		e := h.record(incID, "index_fresh", "owner", AuditDone, target.Target, nil, "", &undoOf)
		return HealOutcome{Action: HealActionIndex, Mode: "owner", Result: AuditDone, Text: "索引标回正常", AuditID: e.ID}, nil
	case "silence":
		rule := mapString(target.Detail, "rule")
		resource := mapString(target.Detail, "resource")
		if !h.DryRun {
			RemoveSilence(h.Vault, rule, resource, h.Now)
		}
		e := h.record(incID, "unsilence", "owner", AuditDone, target.Target, nil, "", &undoOf)
		return HealOutcome{Action: "silence", Mode: "owner", Result: AuditDone, Text: fmt.Sprintf("取消静默 %s %s", rule, resource), AuditID: e.ID}, nil
	default:
		why := target.Undo
		if why == "" {
			why = "已经发生的事收不回来"
		}
		return HealOutcome{}, fmt.Errorf("%s 不能撤销（%s）", target.Action, why)
	}
}

// ListHealAudit returns up to `limit` audit views filtered optionally by incident ID.
func ListHealAudit(vault string, incidentID *int64, limit int) []map[string]any {
	entries := ReadAudit(vault)
	undone := UndoneAuditIDs(entries)
	var picked []AuditEntry
	for _, e := range entries {
		if incidentID != nil && (e.Incident == nil || *e.Incident != *incidentID) {
			continue
		}
		picked = append(picked, e)
	}
	if limit > 0 && len(picked) > limit {
		picked = picked[len(picked)-limit:]
	}
	out := make([]map[string]any, 0, len(picked))
	for _, e := range picked {
		out = append(out, AuditEntryView(e, undone))
	}
	sort.SliceStable(out, func(i, j int) bool {
		ai, _ := mapInt64(out[i], "at")
		aj, _ := mapInt64(out[j], "at")
		return ai < aj
	})
	return out
}
