package plane

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	planeStore "github.com/Zzhihon/knowledge-graph/go/internal/store/plane"
)

const (
	OptionHandled     = "已处理"
	OptionSilence     = "忽略一周"
	OptionInvestigate = "交给 Agent 查"
	SuggestPrefix     = "照建议做"
	InvestigateEvent  = "plane.incident.investigate"
)

var (
	notifyEventIDRE   = regexp.MustCompile(`^plane-incident-(\d+)-(opened|closed)$`)
	answerIncidentRE  = regexp.MustCompile(`^incident:(\d+)`)
	timerRecheckRE    = regexp.MustCompile(`^plane-recheck-(\d+)$`)
	notifiedCardKinds = map[string]bool{"ask": true, "notice": true, "skipped-closed": true}
)

// NotifyReceipt builds the structured agent-autoloop receipt for one notify round.
type NotifyReceipt struct {
	Ask     []map[string]any `json:"ask,omitempty"`
	Notice  []map[string]any `json:"notice,omitempty"`
	Resolve []map[string]any `json:"resolve,omitempty"`
	Later   []map[string]any `json:"later,omitempty"`
	Events  []AutoloopEvent  `json:"events,omitempty"`
	Lines   []string         `json:"-"`
}

func (r NotifyReceipt) Empty() bool {
	return len(r.Ask) == 0 && len(r.Notice) == 0 && len(r.Resolve) == 0 && len(r.Later) == 0 && len(r.Events) == 0
}

func (r NotifyReceipt) Body() map[string]any {
	out := map[string]any{}
	if len(r.Ask) > 0 {
		out["ask"] = r.Ask
	}
	if len(r.Notice) > 0 {
		out["notice"] = r.Notice
	}
	if len(r.Resolve) > 0 {
		out["resolve"] = r.Resolve
	}
	if len(r.Later) > 0 {
		out["later"] = r.Later
	}
	if len(r.Events) > 0 {
		out["events"] = r.Events
	}
	return out
}

func (r NotifyReceipt) Render() string {
	if r.Empty() {
		tail := strings.Join(r.Lines, "；")
		if tail == "" {
			tail = "没有要通知的事故"
		}
		return "没事可做：" + tail
	}
	head := strings.Join(r.Lines, "；")
	if head == "" {
		head = "事故通知"
	}
	block, err := FormatAutoloopReceipt(r.Body())
	if err != nil {
		return head
	}
	return head + "\n\n" + block
}

// NotifiedPath returns `<vault>/.kg/plane/notified.json`.
func NotifiedPath(vault string) string {
	return filepath.Join(core.VaultPaths(vault).PlaneDir, "notified.json")
}

func loadNotifiedState(vault string) map[string]map[string]any {
	raw, err := os.ReadFile(NotifiedPath(vault))
	if err != nil {
		return map[string]map[string]any{}
	}
	out := map[string]map[string]any{}
	if json.Unmarshal(raw, &out) != nil || out == nil {
		return map[string]map[string]any{}
	}
	return out
}

func saveNotifiedState(vault string, state map[string]map[string]any) {
	_ = writeJSONAtomic(NotifiedPath(vault), state)
}

func cardTag(incidentID int64) string {
	return fmt.Sprintf("[事故 #%d]", incidentID)
}

func durationMinutes(seconds int64) int {
	m := int(math.Round(float64(seconds) / 60.0))
	if m < 1 {
		return 1
	}
	return m
}

// ReadNotifyContext reads the agent-autoloop context JSON file (returns empty map when path is empty).
func ReadNotifyContext(path string) (map[string]any, error) {
	if strings.TrimSpace(path) == "" {
		return map[string]any{}, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var data map[string]any
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, err
	}
	if data == nil {
		return map[string]any{}, nil
	}
	return data, nil
}

// WebhookSender dispatches an optional webhook notification payload.
type WebhookSender func(ctx context.Context, webhookURL string, payload map[string]any) error

func defaultWebhookSend(ctx context.Context, webhookURL string, payload map[string]any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, webhookURL, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("webhook status %d", resp.StatusCode)
	}
	return nil
}

// Notifier processes plane.incident.* events, card answers, and recheck timers into one receipt.
type Notifier struct {
	Ctx      context.Context
	Store    *planeStore.Store
	Vault    string
	Config   HealConfig
	Now      int64
	RunID    string
	Hub      HubActions
	Runner   CommandRunner
	Webhook  WebhookSender
	DryRun   bool
	Scrubber *core.Scrubber
	State    map[string]map[string]any
	Heal     HealContext
	Receipt  NotifyReceipt
}

func NewNotifier(ctx context.Context, st *planeStore.Store, vault string, cfg HealConfig, now int64, runID string, hub HubActions, runner CommandRunner, dryRun bool) *Notifier {
	if now <= 0 {
		now = time.Now().Unix()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return &Notifier{
		Ctx:      ctx,
		Store:    st,
		Vault:    vault,
		Config:   cfg,
		Now:      now,
		RunID:    runID,
		Hub:      hub,
		Runner:   runner,
		DryRun:   dryRun,
		Scrubber: core.ScrubberFor(vault),
		State:    loadNotifiedState(vault),
		Heal: HealContext{
			Ctx:    ctx,
			Vault:  vault,
			Config: cfg,
			Now:    now,
			Hub:    hub,
			Run:    runner,
			DryRun: dryRun,
		},
	}
}

func (n *Notifier) slot(incidentID int64) map[string]any {
	key := strconv.FormatInt(incidentID, 10)
	s, ok := n.State[key]
	if !ok || s == nil {
		s = map[string]any{}
		n.State[key] = s
	}
	return s
}

func (n *Notifier) doneBefore(incidentID int64, step string) bool {
	seen, ok := n.slot(incidentID)[step].(map[string]any)
	if !ok || seen == nil {
		return false
	}
	return mapString(seen, "run") != n.RunID
}

func (n *Notifier) inCooldown(rule, resourceID string) bool {
	if n.Config.CooldownS <= 0 {
		return false
	}
	for _, slot := range n.State {
		opened, ok := slot["opened"].(map[string]any)
		if !ok {
			continue
		}
		if mapString(opened, "rule") == rule && mapString(opened, "resource") == resourceID {
			if at, ok := mapInt64(opened, "at"); ok && n.Now-at < int64(n.Config.CooldownS) {
				if mapString(opened, "run") != n.RunID {
					return true
				}
			}
		}
	}
	return false
}

func (n *Notifier) mark(incidentID int64, step string, info map[string]any) {
	entry := map[string]any{"run": n.RunID, "at": n.Now}
	for k, v := range info {
		entry[k] = v
	}
	n.slot(incidentID)[step] = entry
}

func (n *Notifier) baseText(inc planeStore.Incident, res *planeStore.Resource) []string {
	name := ""
	if res != nil {
		name = res.Name
	}
	resLine := "资源：" + inc.ResourceID
	if name != "" && !strings.Contains(inc.ResourceID, name) {
		resLine += fmt.Sprintf("（%s）", name)
	}
	op := inc.OpenedAt
	lines := []string{
		resLine,
		fmt.Sprintf("规则：%s · %s · %s 开始", inc.Rule, inc.Severity, formatShanghaiHM(&op)),
	}
	if started, ok := mapInt64(inc.Evidence, "started_at"); ok && started > 0 && started != inc.OpenedAt {
		lines = append(lines, fmt.Sprintf("第一次失败：%s", formatShanghaiHM(&started)))
	}
	return lines
}

func (n *Notifier) addAsk(inc planeStore.Incident, res *planeStore.Resource, outcomes []HealOutcome, title, key string) {
	rawLines := n.baseText(inc, res)
	for _, o := range outcomes {
		if o.Text != "" {
			rawLines = append(rawLines, o.Text)
		}
	}
	textLines := make([]string, 0, len(rawLines)+1)
	for _, l := range rawLines {
		textLines = append(textLines, ScrubRetroText(l, n.Scrubber))
	}
	if prev, err := PreviousRetro(n.Ctx, n.Store, inc, 365); err == nil && prev != nil && prev.EntryID != nil {
		op := prev.OpenedAt
		textLines = append(textLines, fmt.Sprintf("上次同类事故 #%d（%s）的复盘：%s", prev.ID, formatShanghaiHM(&op), EntryRef(n.Vault, *prev.EntryID)))
	}
	options := []string{OptionHandled, OptionSilence, OptionInvestigate}
	suggestion := ""
	for _, o := range outcomes {
		if o.Option != "" {
			suggestion = o.Option
			break
		}
	}
	recommend := 0
	if suggestion != "" {
		options = append(options, suggestion)
		recommend = len(options) - 1
	}
	scrubTitle := ScrubRetroText(title, n.Scrubber)
	scrubBody := strings.Join(textLines, "\n")
	n.Receipt.Ask = append(n.Receipt.Ask, map[string]any{
		"title":     scrubTitle,
		"text":      scrubBody,
		"options":   options,
		"recommend": recommend,
		"about":     fmt.Sprintf("incident:%d", inc.ID),
		"key":       key,
	})
	n.sendDesktop(scrubTitle)
	n.sendWebhook(scrubTitle, scrubBody, inc)
}

func (n *Notifier) addNotice(title string, lines []string, key string) {
	scrubTitle := ScrubRetroText(title, n.Scrubber)
	scrubBody := ScrubRetroText(strings.Join(lines, "\n"), n.Scrubber)
	n.Receipt.Notice = append(n.Receipt.Notice, map[string]any{
		"title": scrubTitle,
		"text":  scrubBody,
		"key":   key,
	})
}

func (n *Notifier) sendDesktop(title string) {
	if !n.Config.Desktop || n.DryRun {
		return
	}
	runner := n.Runner
	if runner == nil {
		runner = RunCommand
	}
	argv := []string{
		"osascript",
		"-e", "on run argv",
		"-e", "display notification (item 2 of argv) with title (item 1 of argv)",
		"-e", "end run",
		"--", "管控面事故", title,
	}
	if _, err := runner(n.Ctx, argv, 10*time.Second); err != nil {
		n.Receipt.Lines = append(n.Receipt.Lines, "桌面通知没发出去")
	}
}

func (n *Notifier) sendWebhook(title, text string, inc planeStore.Incident) {
	if n.Config.WebhookURL == "" || n.DryRun {
		return
	}
	sender := n.Webhook
	if sender == nil {
		sender = defaultWebhookSend
	}
	payload := map[string]any{
		"incident_id": inc.ID,
		"resource_id": inc.ResourceID,
		"rule":        inc.Rule,
		"severity":    inc.Severity,
		"title":       title,
		"text":        text,
		"ts":          n.Now,
	}
	if err := sender(n.Ctx, n.Config.WebhookURL, payload); err != nil {
		n.Receipt.Lines = append(n.Receipt.Lines, "Webhook 通知没发出去")
	}
}

func formatLaterItem(item map[string]any) map[string]any {
	atTS, _ := mapInt64(item, "at_ts")
	return map[string]any{
		"key":   mapString(item, "key"),
		"at":    time.Unix(atTS, 0).In(shanghaiTZ).Format(time.RFC3339),
		"about": mapString(item, "about"),
	}
}

func (n *Notifier) Opened(incidentID int64) {
	inc, err := GetIncident(n.Ctx, n.Store, incidentID)
	if err != nil || inc == nil || n.doneBefore(incidentID, "opened") {
		return
	}
	res, _ := n.Store.GetResource(n.Ctx, inc.ResourceID)
	if inc.ClosedAt != nil {
		n.mark(incidentID, "opened", map[string]any{"card": "skipped-closed", "rule": inc.Rule, "resource": inc.ResourceID})
		return
	}
	outcomes := HealOnOpen(n.Heal, *inc, res)
	if !n.Config.Notifies(inc.Severity, inc.Rule) {
		n.mark(incidentID, "opened", map[string]any{"card": "quiet", "rule": inc.Rule, "resource": inc.ResourceID})
		n.Receipt.Lines = append(n.Receipt.Lines, fmt.Sprintf("#%d 不发卡片（%s）", incidentID, inc.Severity))
		return
	}
	if hush := IsSilenced(n.Vault, inc.Rule, inc.ResourceID, n.Now); hush != nil {
		until, _ := mapInt64(hush, "until")
		n.mark(incidentID, "opened", map[string]any{"card": "silenced", "until": until, "rule": inc.Rule, "resource": inc.ResourceID})
		n.Receipt.Lines = append(n.Receipt.Lines, fmt.Sprintf("#%d 静默到 %s", incidentID, formatShanghaiHM(&until)))
		return
	}
	if n.inCooldown(inc.Rule, inc.ResourceID) {
		n.mark(incidentID, "opened", map[string]any{"card": "cooldown", "rule": inc.Rule, "resource": inc.ResourceID})
		n.Receipt.Lines = append(n.Receipt.Lines, fmt.Sprintf("#%d 冷却期内跳过通知", incidentID))
		return
	}

	summary := inc.Summary
	if summary == "" {
		summary = inc.Rule
	}
	var deferred []HealOutcome
	for _, o := range outcomes {
		if o.DeferCard && o.Result == AuditDone {
			deferred = append(deferred, o)
		}
	}
	if len(deferred) > 0 {
		lines := n.baseText(*inc, res)
		for _, o := range outcomes {
			if o.Text != "" {
				lines = append(lines, o.Text)
			}
		}
		n.addNotice(fmt.Sprintf("%s 正在自愈：%s", cardTag(incidentID), summary), lines, fmt.Sprintf("plane-incident-%d", incidentID))
		for _, o := range deferred {
			if o.Later != nil {
				n.Receipt.Later = append(n.Receipt.Later, formatLaterItem(o.Later))
			}
		}
		n.mark(incidentID, "opened", map[string]any{"card": "notice", "rule": inc.Rule, "resource": inc.ResourceID})
	} else {
		n.addAsk(*inc, res, outcomes, fmt.Sprintf("%s 出事：%s", cardTag(incidentID), summary), fmt.Sprintf("plane-incident-%d", incidentID))
		n.mark(incidentID, "opened", map[string]any{"card": "ask", "rule": inc.Rule, "resource": inc.ResourceID})
	}
	n.Receipt.Lines = append(n.Receipt.Lines, fmt.Sprintf("#%d 出事：%s", incidentID, inc.ResourceID))
}

func (n *Notifier) Closed(incidentID int64, openCards []map[string]any) {
	inc, err := GetIncident(n.Ctx, n.Store, incidentID)
	if err != nil || inc == nil || inc.ClosedAt == nil || n.doneBefore(incidentID, "closed") {
		return
	}
	outcomes := HealOnClose(n.Heal, *inc)
	card := ""
	if openedSlot, ok := n.slot(incidentID)["opened"].(map[string]any); ok {
		card = mapString(openedSlot, "card")
	}
	length := *inc.ClosedAt - inc.OpenedAt
	mins := durationMinutes(length)
	if notifiedCardKinds[card] {
		reason := ""
		if closedMap, ok := inc.Evidence["closed"].(map[string]any); ok {
			reason = mapString(closedMap, "reason")
		}
		summary := inc.Summary
		if summary == "" {
			summary = inc.Rule
		}
		op := inc.OpenedAt
		lines := []string{
			fmt.Sprintf("%s：%s", inc.ResourceID, summary),
			fmt.Sprintf("%s → %s，持续 %d 分钟", formatShanghaiHM(&op), formatShanghaiHM(inc.ClosedAt), mins),
		}
		if reason == "gone" {
			lines = append(lines, "资源已消失，事故随之关闭")
		}
		for _, o := range outcomes {
			if o.Text != "" {
				lines = append(lines, o.Text)
			}
		}
		n.addNotice(fmt.Sprintf("%s 已恢复，持续 %d 分钟", cardTag(incidentID), mins), lines, fmt.Sprintf("plane-incident-%d-closed", incidentID))
		tag := cardTag(incidentID)
		for _, c := range openCards {
			if strings.Contains(mapString(c, "title"), tag) {
				if cardID, ok := mapInt(c, "card"); ok {
					n.Receipt.Resolve = append(n.Receipt.Resolve, map[string]any{
						"card":   cardID,
						"reason": fmt.Sprintf("状态库里事故 #%d 已关闭", incidentID),
					})
				}
			}
		}
	}

	for _, e := range AuditForIncident(n.Vault, incidentID) {
		if e.Action == "kickstart" && e.Result == AuditDone {
			n.Receipt.Later = append(n.Receipt.Later, map[string]any{
				"key":    RecheckKey(incidentID),
				"cancel": true,
			})
			break
		}
	}

	why, _ := ShouldRetro(n.Ctx, n.Store, *inc, n.Config)
	if why != "" {
		data, bErr := BuildRetroInput(n.Ctx, n.Store, n.Vault, *inc, n.Config, why, n.notesFor(incidentID))
		if bErr == nil {
			file := filepath.Join(IncidentDir(n.Vault, incidentID), "retro-input.json")
			if !n.DryRun {
				if written, wErr := WriteRetroInput(n.Vault, incidentID, data); wErr == nil {
					file = written
				}
			}
			n.Receipt.Events = append(n.Receipt.Events, RetroEvent(*inc, file, n.Vault))
		}
	}

	var whyVal any
	if why != "" {
		whyVal = why
	}
	n.mark(incidentID, "closed", map[string]any{"retro": whyVal})
	line := fmt.Sprintf("#%d 恢复（%d 分钟）", incidentID, mins)
	if why != "" {
		line += "，写复盘：" + why
	}
	n.Receipt.Lines = append(n.Receipt.Lines, line)
}

func (n *Notifier) notesFor(incidentID int64) []map[string]any {
	type kv struct {
		step string
		at   int64
		m    map[string]any
	}
	var items []kv
	for k, v := range n.slot(incidentID) {
		m, ok := v.(map[string]any)
		if !ok {
			continue
		}
		if at, ok := mapInt64(m, "at"); ok {
			items = append(items, kv{step: k, at: at, m: m})
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].at < items[j].at })
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		at := it.at
		out = append(out, map[string]any{
			"step":   it.step,
			"at":     formatShanghaiISO(&at),
			"card":   it.m["card"],
			"answer": it.m["answer"],
		})
	}
	return out
}

func (n *Notifier) Answer(ans map[string]any) {
	m := answerIncidentRE.FindStringSubmatch(mapString(ans, "about"))
	if len(m) < 2 {
		return
	}
	incidentID, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return
	}
	options := toStringList(ans["options"])
	picked := ""
	if choice, ok := mapInt(ans, "choice"); ok && choice >= 0 && choice < len(options) {
		picked = options[choice]
	}
	step := fmt.Sprintf("answer-%v", ans["card"])
	if n.doneBefore(incidentID, step) {
		return
	}
	inc, err := GetIncident(n.Ctx, n.Store, incidentID)
	if err != nil || inc == nil {
		return
	}
	answerVal := picked
	if answerVal == "" {
		answerVal = truncateStr(mapString(ans, "text"), 200)
	}
	n.mark(incidentID, step, map[string]any{"answer": answerVal})

	switch {
	case picked == OptionSilence:
		idCopy := incidentID
		var until int64
		if n.DryRun {
			until = n.Now + int64(n.Config.SilenceDays)*planeStore.Day
		} else {
			item := AddSilence(n.Vault, inc.Rule, inc.ResourceID, n.Now, n.Config.SilenceDays, "卡片上选了忽略一周", &idCopy)
			until, _ = mapInt64(item, "until")
			RecordAudit(n.Vault, n.Now, &idCopy, "silence", "owner", AuditDone, inc.Rule+" "+inc.ResourceID, map[string]any{
				"rule": inc.Rule, "resource": inc.ResourceID, "until": until,
			}, "取消静默（kg plane heal undo <id>）", nil)
		}
		n.Receipt.Lines = append(n.Receipt.Lines, fmt.Sprintf("#%d 静默到 %s", incidentID, formatShanghaiHM(&until)))

	case picked == OptionInvestigate:
		data, bErr := BuildRetroInput(n.Ctx, n.Store, n.Vault, *inc, n.Config, "本人交给 Agent 查", n.notesFor(incidentID))
		if bErr == nil {
			file := filepath.Join(IncidentDir(n.Vault, incidentID), "investigate-input.json")
			if !n.DryRun {
				_ = writeJSONAtomic(file, data)
			}
			rel, _ := filepath.Rel(n.Vault, file)
			n.Receipt.Events = append(n.Receipt.Events, AutoloopEvent{
				ID:      fmt.Sprintf("plane-investigate-%d-%v", incidentID, ans["card"]),
				Type:    InvestigateEvent,
				Subject: fmt.Sprintf("incident:%d", incidentID),
				Summary: fmt.Sprintf("事故 #%d 交给 Agent 查", incidentID),
				Detail:  filepath.ToSlash(rel),
			})
		}
		n.Receipt.Lines = append(n.Receipt.Lines, fmt.Sprintf("#%d 交给 Agent 查", incidentID))

	case strings.HasPrefix(picked, SuggestPrefix):
		res, _ := n.Store.GetResource(n.Ctx, inc.ResourceID)
		outs := HealRunSuggestion(n.Heal, *inc, res)
		var texts []string
		for _, o := range outs {
			if o.Later != nil {
				n.Receipt.Later = append(n.Receipt.Later, formatLaterItem(o.Later))
			}
			if o.Text != "" {
				texts = append(texts, o.Text)
			}
		}
		n.addNotice(fmt.Sprintf("%s 照建议做了", cardTag(incidentID)), texts, fmt.Sprintf("plane-incident-%d-%s", incidentID, step))
		n.Receipt.Lines = append(n.Receipt.Lines, fmt.Sprintf("#%d 照建议做：%s", incidentID, strings.Join(texts, "；")))

	default:
		label := picked
		if label == "" {
			label = "写了说明"
		}
		n.Receipt.Lines = append(n.Receipt.Lines, fmt.Sprintf("#%d 本人：%s", incidentID, label))
	}
}

func (n *Notifier) Timer(item map[string]any) {
	m := timerRecheckRE.FindStringSubmatch(mapString(item, "key"))
	if len(m) < 2 {
		return
	}
	incidentID, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return
	}
	inc, err := GetIncident(n.Ctx, n.Store, incidentID)
	if err != nil || inc == nil || n.doneBefore(incidentID, "recheck") {
		return
	}
	n.mark(incidentID, "recheck", map[string]any{"still_open": inc.ClosedAt == nil})
	if inc.ClosedAt != nil {
		return
	}
	res, _ := n.Store.GetResource(n.Ctx, inc.ResourceID)
	when := "之前"
	for _, e := range AuditForIncident(n.Vault, incidentID) {
		if e.Action == "kickstart" && e.Result == AuditDone {
			at := e.At
			when = formatShanghaiHM(&at)
			break
		}
	}
	note := HealOutcome{
		Action: HealActionRestart,
		Mode:   "auto",
		Result: "escalated",
		Text:   fmt.Sprintf("%s 自动重启过，%d 分钟后仍没恢复，交给你", when, n.Config.RecheckMinutes),
	}
	summary := inc.Summary
	if summary == "" {
		summary = inc.Rule
	}
	n.addAsk(*inc, res, []HealOutcome{note}, fmt.Sprintf("%s 自动重启后仍挂：%s", cardTag(incidentID), summary), fmt.Sprintf("plane-incident-%d-escalate", incidentID))
	n.Receipt.Lines = append(n.Receipt.Lines, fmt.Sprintf("#%d 重启后仍挂，升级为人工", incidentID))
}

func asMapSlice(v any) []map[string]any {
	switch x := v.(type) {
	case []map[string]any:
		return x
	case []any:
		out := make([]map[string]any, 0, len(x))
		for _, item := range x {
			if m, ok := item.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	default:
		return nil
	}
}

// Handle processes one complete round of events, answers, and timers.
func (n *Notifier) Handle(ctxData map[string]any) NotifyReceipt {
	type evKey struct {
		id   int64
		verb int // 0 = opened, 1 = closed
	}
	seen := map[evKey]bool{}
	var found []evKey
	for _, em := range asMapSlice(ctxData["events"]) {
		m := notifyEventIDRE.FindStringSubmatch(mapString(em, "id"))
		if len(m) < 3 {
			continue
		}
		id, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil {
			continue
		}
		verb := 1
		if m[2] == "opened" {
			verb = 0
		}
		k := evKey{id: id, verb: verb}
		if !seen[k] {
			seen[k] = true
			found = append(found, k)
		}
	}
	sort.Slice(found, func(i, j int) bool {
		if found[i].id != found[j].id {
			return found[i].id < found[j].id
		}
		return found[i].verb < found[j].verb
	})

	openCards := asMapSlice(ctxData["open"])

	for _, ev := range found {
		if ev.verb == 0 {
			n.Opened(ev.id)
		} else {
			n.Closed(ev.id, openCards)
		}
	}
	for _, am := range asMapSlice(ctxData["answers"]) {
		n.Answer(am)
	}
	for _, tm := range asMapSlice(ctxData["timers"]) {
		n.Timer(tm)
	}
	if !n.DryRun {
		saveNotifiedState(n.Vault, n.State)
	}
	return n.Receipt
}

// RunNotify executes `kg plane notify [--autoloop] [--dry-run] [--context FILE]`.
func RunNotify(ctx context.Context, vault, contextFile string, dryRun bool, hub HubActions, runner CommandRunner, now int64) (string, NotifyReceipt, error) {
	if contextFile == "" {
		contextFile = os.Getenv("AGENT_AUTOLOOP_CONTEXT")
	}
	data, err := ReadNotifyContext(contextFile)
	if err != nil {
		return "", NotifyReceipt{}, err
	}
	cfg, err := LoadHealSpec(vault)
	if err != nil {
		return "", NotifyReceipt{}, err
	}
	dbPath := core.VaultPaths(vault).StateDB
	if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
		return "没事可做：状态库还没建", NotifyReceipt{}, nil
	}
	var st *planeStore.Store
	if dryRun {
		st, err = planeStore.OpenReadOnly(ctx, dbPath)
	} else {
		st, err = planeStore.Open(ctx, dbPath)
	}
	if err != nil {
		return "", NotifyReceipt{}, err
	}
	defer st.Close()

	if hub == nil {
		hub = HTTPHubActions{
			ConfigFile: cfg.HubConfig,
			Timeout:    time.Duration(cfg.HubTimeoutS * float64(time.Second)),
		}
	}
	notifier := NewNotifier(ctx, st, vault, cfg, now, os.Getenv("AGENT_AUTOLOOP_RUN"), hub, runner, dryRun)
	receipt := notifier.Handle(data)
	return receipt.Render(), receipt, nil
}
