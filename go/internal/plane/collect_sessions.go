package plane

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	planeStore "github.com/Zzhihon/knowledge-graph/go/internal/store/plane"
)

const (
	SessionsSource        = "sessions"
	SessionCursorVersion  = 2
	DefaultSessionDays    = 7
	CursorKeepDays        = 30
	MaxReposPerProject    = 6
	WritingWindowS        = 10 * 60
	ActiveWindowS         = 3600
	WaitingWindowS        = 3 * planeStore.Day
	StallAfterS           = 3 * planeStore.Day
	SessionUserLimit      = 4000
	SessionAssistantLimit = 3000
	SessionToolArgLimit   = 160
	SessionErrorLimit     = 240
	DigestUserChars       = 300
	DigestAgentChars      = 600
	DigestTailChars       = 400
	QuestionTailChars     = 360
	ShortReplyChars       = 500
	AutoloopPromptPrefix  = "Agent 自动化中台按规则"
	CospanDelegationMark  = "[cospan delegation context]"
	CodexHeartbeatText    = "（定时触发）"
	CodexImportedPrefix   = "[external_agent_tool_call"
	TruncatedSuffix       = "…[截断]"
	DefaultGitHubSnapshot = "~/.agent-autoloop/work/github-digest/input.json"
)

var (
	sessionAskTools = []string{"AskUserQuestion", "ExitPlanMode", "request_user_input"}
	codexImportMark = []string{"[external unsupported block", "<command-name>", "<local-command-", "<command-message>"}
	codexPreambles  = []string{
		"# AGENTS.md instructions", "<environment_context>", "<user_instructions>",
		"<INSTRUCTIONS>", "<turn_aborted>", "<recommended_plugins>", "<in-app-browser-context",
	}
	noiseUserPrefixes = []string{
		"[Request interrupted by user",
		"This session is being continued from a previous",
		"<task-notification",
		"<artifact-content-",
	}
	noiseAssistantPrefixes = []string{"API Error:"}

	sessionStatusMap = map[string]string{
		"working":     "up",
		"waiting":     "degraded",
		"done":        "asleep",
		"interrupted": "unknown",
	}
	projectStageLabels = map[string]string{
		"waiting": "等你",
		"active":  "活跃",
		"stalled": "停滞",
		"idle":    "歇着",
		"done":    "已收尾",
	}
	projectStageStatus = map[string]string{
		"waiting": "degraded",
		"active":  "up",
		"stalled": "degraded",
		"idle":    "asleep",
		"done":    "asleep",
	}

	kgBriefTagRE  = regexp.MustCompile(`(?s)<kg-brief\b[^>]*>.*?</kg-brief>`)
	sysReminderRE = regexp.MustCompile(`(?s)<system-reminder>.*?</system-reminder>`)
	cmdNameTagRE  = regexp.MustCompile(`(?s)<command-name>(.*?)</command-name>`)
	cmdArgsTagRE  = regexp.MustCompile(`(?s)<command-args>(.*?)</command-args>`)
	pasteTagRE    = regexp.MustCompile(`(?s)<pasted_content[^>]*>(.*?)(?:</pasted_content>|$)`)
	patchFileRE   = regexp.MustCompile(`(?m)^\*\*\* (?:Add|Update|Delete) File: (.+)$`)
	localTagREs   = []*regexp.Regexp{
		regexp.MustCompile(`(?s)<local-command-stdout>.*?</local-command-stdout>`),
		regexp.MustCompile(`(?s)<local-command-stderr>.*?</local-command-stderr>`),
		regexp.MustCompile(`(?s)<command-message>.*?</command-message>`),
		regexp.MustCompile(`(?s)<command-args>.*?</command-args>`),
		regexp.MustCompile(`(?s)<command-name>.*?</command-name>`),
	}
	trailerTagREs = []*regexp.Regexp{
		regexp.MustCompile(`(?s)<oai-mem-citation>.*?(?:</oai-mem-citation>|$)`),
		regexp.MustCompile(`(?s)<citation_entries>.*?(?:</citation_entries>|$)`),
		regexp.MustCompile(`(?s)<rollout_ids>.*?(?:</rollout_ids>|$)`),
	}
	openerRE      = regexp.MustCompile(`(?i)^(?:hi|hello|hey|你好|您好|在吗|在不在|test|测试|ping|exit|quit|/?clear|/?login)[\s!！。.?？~～]*$`)
	codeFenceRE   = regexp.MustCompile("(?s)```.*?(?:```|$)")
	multiSpacesRE = regexp.MustCompile(`[ \t]+`)
	multiBlanksRE = regexp.MustCompile(`\n\s*\n+`)
	askChoicesRE  = regexp.MustCompile(`[?？]\s*(?:可选|选项|选项如下|供你选|你定|你选|请选)[:：]?[^\n]{0,200}$`)
	endsAskingRE  = regexp.MustCompile("[?？]\\s*(?:[)）\\]】*_`\"'”’]|[\\x{1F300}-\\x{1FAFF}\\x{2600}-\\x{27BF}])*\\s*$")
	asksPhraseRE  = regexp.MustCompile(
		`要不要|需不需要|是否(?:要|需要|继续|同意|可以|先|现在|由你|让我)|` +
			`你(?:想|要不要|希望|看|觉得|决定|来定|选|拍板|确认|批准|同意)|` +
			`请(?:你)?(?:确认|选择|决定|回复|告诉我|拍板|批准|过目|提供|给我)|` +
			`等你(?:的)?(?:确认|决定|回复|回答|批准|拍板|选择|指示|消息)|` +
			`需要你(?:先|来)?(?:确认|决定|拍板|选|回答|提供|批准|同意|给|做|手动|登录|授权|处理)|` +
			`(?:等|待)你(?:来)?处理|直接说要做什么|` +
			`(?:你|您)(?:拍板|定一下|说一声|回个)|(?:可以|行|好)吗|选哪|哪(?:个|种|一个)(?:更|好|合适)|` +
			`(?i:\bshould i\b|\bdo you want\b|\bwould you like\b|\bshall i\b|\bplease confirm\b|\bwhich (?:one|option)\b|\bwaiting for (?:your|you)\b)`,
	)
	tellMeRE       = regexp.MustCompile(`(?:发我|告诉我|跟我说|贴给我|回我|说一声|(?i:\blet me know\b|\btell me\b))`)
	optionalRE     = regexp.MustCompile(`的话|如果|若|需要的话|想要?|有需要|可以再|(?i:\bif\b)`)
	askHeadingsRE  = regexp.MustCompile(`(?m)^\s*(?:#+\s*)?(?:\*\*)?(?:需要你(?:来)?(?:拍板|决定|确认|做|处理)|你需要(?:决定|拍板|确认|做)|待你(?:拍板|决定|确认|处理)|等你(?:拍板|决定|确认|处理)|请你(?:决定|确认)|需要拍板|待拍板|决策点|要你决定)`)
	handOverRE     = regexp.MustCompile(`(?:建议|需要|请|得)(?:你|您)(?:自己|手动|本人|亲自)|(?i:\brun it yourself\b)`)
	questionUserRE = regexp.MustCompile(`[^。！？!?\n]*(?:你|您|(?i:\byou\b))[^。！？!?\n]*[?？]`)
	githubRemoteRE = regexp.MustCompile(`(?i)github\.com[:/]+([^/\s]+)/([^/\s]+?)(?:\.git)?/?$`)
	currentStateRE = regexp.MustCompile(`^##\s+(?:Current State|当前状态)\b`)
	calloutHeadRE  = regexp.MustCompile(`^\[!\w+\][-+]?\s*(.*)$`)
	stageLineRE    = regexp.MustCompile(`\*\*阶段\*\*\s*[:：]\s*(.+)`)
	cloudKeyRE     = regexp.MustCompile(`\b(?:LTAI[0-9A-Za-z]{12,}|AKID[0-9A-Za-z]{16,})\b`)
)

// ── Capture allow/deny rules & settings ───────────────────────────────────────

type AllowRoot struct {
	Path      string
	Container bool
	Exact     bool
}

type SessionCaptureCfg struct {
	Sources map[string]string
	Allow   []AllowRoot
	Deny    []string
}

type SessionSettings struct {
	Days           int
	GitHubSnapshot string
	Resume         map[string]string
	Orca           bool
}

func resolveAbsReal(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New(`配置里有空路径；主目录要写成带引号的 "~"`)
	}
	expanded := core.ExpandUser(trimmed)
	if strings.ContainsAny(expanded, "*?[") {
		return expanded, nil
	}
	abs, err := filepath.Abs(expanded)
	if err != nil {
		return "", err
	}
	if realPath, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(realPath), nil
	}
	return filepath.Clean(abs), nil
}

// LoadSessionCaptureConfig loads `<vault>/.kg/capture/config.yaml` with allow/deny/sources.
func LoadSessionCaptureConfig(vault string) (*SessionCaptureCfg, error) {
	cfgPath := core.VaultPaths(vault).CaptureConfig
	rawBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("缺少 %s，照 capture.yaml.example 写一份", cfgPath)
		}
		return nil, err
	}
	var parsed core.CaptureConfig
	if len(strings.TrimSpace(string(rawBytes))) > 0 {
		if err := yaml.Unmarshal(rawBytes, &parsed); err != nil {
			return nil, fmt.Errorf("parse capture config: %w", err)
		}
	}
	out := &SessionCaptureCfg{
		Sources: map[string]string{},
	}
	if len(parsed.Sources) == 0 {
		if p, err := resolveAbsReal("~/.claude/projects"); err == nil {
			out.Sources["claude"] = p
		}
		if p, err := resolveAbsReal("~/.codex/sessions"); err == nil {
			out.Sources["codex"] = p
		}
	} else {
		for k, v := range parsed.Sources {
			p, err := resolveAbsReal(v)
			if err != nil {
				return nil, err
			}
			out.Sources[k] = p
		}
	}
	for _, rule := range parsed.Allow {
		p, err := resolveAbsReal(rule.Path)
		if err != nil {
			return nil, err
		}
		out.Allow = append(out.Allow, AllowRoot{
			Path:      p,
			Container: rule.Container,
			Exact:     rule.Exact,
		})
	}
	for _, d := range parsed.Deny {
		p, err := resolveAbsReal(d)
		if err != nil {
			return nil, err
		}
		out.Deny = append(out.Deny, p)
	}
	return out, nil
}

func pathWithin(target, root string) bool {
	if target == root {
		return true
	}
	prefix := strings.TrimRight(root, string(os.PathSeparator)) + string(os.PathSeparator)
	return strings.HasPrefix(target, prefix)
}

// ProjectFor resolves a cwd against capture allow/deny rules, matching kg/capture/scan.py::project_for.
func ProjectFor(cwd string, cfg *SessionCaptureCfg) string {
	if strings.TrimSpace(cwd) == "" || cfg == nil {
		return ""
	}
	resolved, err := resolveAbsReal(cwd)
	if err != nil {
		return ""
	}
	for _, denied := range cfg.Deny {
		if pathWithin(resolved, denied) {
			return ""
		}
	}
	var best *AllowRoot
	bestDepth := -1
	for i := range cfg.Allow {
		root := &cfg.Allow[i]
		matched := false
		if root.Exact {
			matched = resolved == root.Path
		} else {
			matched = pathWithin(resolved, root.Path)
		}
		if !matched {
			continue
		}
		depth := len(strings.Split(filepath.Clean(root.Path), string(os.PathSeparator)))
		if best == nil || depth > bestDepth {
			best = root
			bestDepth = depth
		}
	}
	if best == nil {
		return ""
	}
	if best.Container && resolved != best.Path {
		if rel, err := filepath.Rel(best.Path, resolved); err == nil {
			parts := strings.Split(rel, string(os.PathSeparator))
			if len(parts) > 0 && parts[0] != "" && parts[0] != "." {
				return parts[0]
			}
		}
	}
	name := filepath.Base(best.Path)
	if name == "" || name == string(os.PathSeparator) || name == "." {
		return "home"
	}
	return name
}

func loadSessionSettings(vault string) SessionSettings {
	s := SessionSettings{
		Days:           DefaultSessionDays,
		GitHubSnapshot: DefaultGitHubSnapshot,
		Resume: map[string]string{
			"claude": "claude --resume {id}",
			"codex":  "codex resume {id}",
		},
		Orca: true,
	}
	rawBytes, err := os.ReadFile(core.VaultPaths(vault).PlaneConfig)
	if err != nil {
		return s
	}
	var parsed map[string]any
	if err := yaml.Unmarshal(rawBytes, &parsed); err != nil || parsed == nil {
		return s
	}
	sec, ok := parsed["sessions"].(map[string]any)
	if !ok {
		return s
	}
	if d, ok := mapInt(sec, "days"); ok && d > 0 {
		s.Days = d
	}
	if rawSnap, exists := sec["github_snapshot"]; exists {
		if rawSnap == nil || fmt.Sprint(rawSnap) == "" {
			s.GitHubSnapshot = ""
		} else {
			s.GitHubSnapshot = fmt.Sprint(rawSnap)
		}
	}
	if resMap, ok := sec["resume"].(map[string]any); ok {
		for k, v := range resMap {
			s.Resume[k] = fmt.Sprint(v)
		}
	}
	if b, ok := mapBool(sec, "orca"); ok {
		s.Orca = b
	}
	return s
}

// ── Text scrubbing, excerpting, and question detection ────────────────────────

func scrubSessionText(text string, scrubber *core.Scrubber) string {
	out := cloudKeyRE.ReplaceAllString(text, core.Mask)
	if scrubber != nil {
		return scrubber.Text(out)
	}
	return core.Redact(out)
}

func excerptText(text string, limit int, tail bool) string {
	cleaned := strings.ReplaceAll(text, "\r", "")
	cleaned = multiSpacesRE.ReplaceAllString(cleaned, " ")
	cleaned = multiBlanksRE.ReplaceAllString(cleaned, "\n")
	cleaned = strings.TrimSpace(cleaned)
	runes := []rune(cleaned)
	if len(runes) <= limit {
		return cleaned
	}
	if tail {
		return "…" + strings.TrimLeft(string(runes[len(runes)-limit:]), " \t\n")
	}
	return strings.TrimRight(string(runes[:limit]), " \t\n") + "…"
}

// QuestionReason reports why an assistant reply counts as waiting on the user, or "".
func QuestionReason(text string) string {
	body := codeFenceRE.ReplaceAllString(text, " ")
	for _, re := range trailerTagREs {
		body = re.ReplaceAllString(body, " ")
	}
	body = strings.TrimSpace(body)
	if body == "" {
		return ""
	}
	runes := []rune(body)
	tail := body
	if len(runes) > QuestionTailChars {
		tail = string(runes[len(runes)-QuestionTailChars:])
	}
	if endsAskingRE.MatchString(body) {
		return "结尾是问句"
	}
	if askChoicesRE.MatchString(tail) {
		return "结尾是问句，后面只是选项"
	}
	if m := askHeadingsRE.FindString(tail); m != "" {
		return fmt.Sprintf("有小标题「%s」", strings.Trim(strings.TrimSpace(m), "#* "))
	}
	if len(runes) <= ShortReplyChars && questionUserRE.MatchString(body) {
		return "回复很短，里面在问你"
	}
	var nonEmpty []string
	for _, line := range strings.Split(tail, "\n") {
		if strings.TrimSpace(line) != "" {
			nonEmpty = append(nonEmpty, line)
		}
	}
	lastLines := nonEmpty
	if len(lastLines) > 3 {
		lastLines = lastLines[len(lastLines)-3:]
	}
	for _, line := range lastLines {
		if m := asksPhraseRE.FindString(line); m != "" {
			return fmt.Sprintf("最后几行在问你：「%s」", m)
		}
	}
	for _, line := range lastLines {
		if m := tellMeRE.FindString(line); m != "" && !optionalRE.MatchString(line) {
			return fmt.Sprintf("要你动手后回话：「%s」", m)
		}
	}
	wideTail := body
	if len(runes) > 4*QuestionTailChars {
		wideTail = string(runes[len(runes)-4*QuestionTailChars:])
	}
	for _, line := range strings.Split(wideTail, "\n") {
		if m := handOverRE.FindString(line); m != "" && !optionalRE.MatchString(line) {
			return fmt.Sprintf("要你自己动手：「%s」", m)
		}
	}
	return ""
}

// SessionState classifies one session into working | waiting | done | interrupted.
func SessionState(lastEvent string, lastQuestion bool, mtime float64, now int64) string {
	asking := lastEvent == "ask" || (lastEvent == "assistant" && lastQuestion)
	if asking {
		return "waiting"
	}
	if float64(now)-mtime <= float64(WritingWindowS) {
		return "working"
	}
	if lastEvent == "assistant" {
		return "done"
	}
	return "interrupted"
}

// ProjectStage holds the evaluated stage of a project.
type ProjectStage struct {
	Stage      string
	Reason     string
	LastAction *int64
}

// JudgeProject classifies a project into waiting | active | stalled | idle | done.
func JudgeProject(now int64, sessions []map[string]any, repos []map[string]any, openPRs *int, otherActivity *int64) ProjectStage {
	var last *int64
	updateMax := func(t int64) {
		if t <= 0 {
			return
		}
		if last == nil || t > *last {
			v := t
			last = &v
		}
	}
	waitingCount := 0
	hasWorking := false
	for _, s := range sessions {
		la, _ := mapInt64(s, "last_active")
		updateMax(la)
		st := mapString(s, "state")
		if st == "waiting" && now-la <= WaitingWindowS {
			waitingCount++
		}
		if st == "working" {
			hasWorking = true
		}
	}
	dirty := 0
	for _, r := range repos {
		if lc, ok := mapInt64(r, "last_commit"); ok {
			updateMax(lc)
		}
		if d, ok := mapInt(r, "dirty"); ok {
			dirty += d
		}
	}
	if otherActivity != nil {
		updateMax(*otherActivity)
	}

	if waitingCount > 0 {
		return ProjectStage{Stage: "waiting", Reason: fmt.Sprintf("%d 个会话在等你回答", waitingCount), LastAction: last}
	}
	if hasWorking {
		return ProjectStage{Stage: "active", Reason: "有会话正在写", LastAction: last}
	}
	if last != nil && now-*last <= ActiveWindowS {
		return ProjectStage{Stage: "active", Reason: "1 小时内有动作", LastAction: last}
	}
	var openBits []string
	if dirty > 0 {
		openBits = append(openBits, fmt.Sprintf("%d 处未提交改动", dirty))
	}
	if openPRs != nil && *openPRs > 0 {
		openBits = append(openBits, fmt.Sprintf("%d 个未合并 PR", *openPRs))
	}
	if last != nil && now-*last >= StallAfterS && len(openBits) > 0 {
		days := (now - *last) / planeStore.Day
		return ProjectStage{Stage: "stalled", Reason: fmt.Sprintf("%d 天没动，%s", days, strings.Join(openBits, "、")), LastAction: last}
	}
	if len(openBits) == 0 {
		return ProjectStage{Stage: "done", Reason: "没有未提交改动和未合并 PR", LastAction: last}
	}
	return ProjectStage{Stage: "idle", Reason: "3 天内动过，" + strings.Join(openBits, "、"), LastAction: last}
}

// ── Incremental JSONL session reader + cursor v2 ─────────────────────────────

type SessionDigest struct {
	Source        string  `json:"source"`
	File          string  `json:"file"`
	SessionID     string  `json:"session_id"`
	CWD           string  `json:"cwd"`
	Branch        string  `json:"branch"`
	Skip          string  `json:"skip"`
	Offset        int64   `json:"offset"`
	Size          int64   `json:"size"`
	MTime         float64 `json:"mtime"`
	Started       *int64  `json:"started"`
	LastTS        *int64  `json:"last_ts"`
	Turns         int     `json:"turns"`
	Scheduled     bool    `json:"scheduled"`
	LastUser      string  `json:"last_user"`
	LastUserTS    *int64  `json:"last_user_ts"`
	LastAgent     string  `json:"last_agent"`
	LastAgentTail string  `json:"last_agent_tail"`
	LastAgentTS   *int64  `json:"last_agent_ts"`
	LastQuestion  bool    `json:"last_question"`
	LastReason    string  `json:"last_reason"`
	LastEvent     string  `json:"last_event"`
	LastTool      string  `json:"last_tool"`
}

type sessionBlock struct {
	role      string
	text      string
	timestamp string
	fullText  string
}

type sessionInfo struct {
	source    string
	sessionID string
	cwd       string
	branch    string
	skip      string
}

func clipSessionText(text string, limit int) string {
	trimmed := strings.TrimSpace(text)
	runes := []rune(trimmed)
	if len(runes) <= limit {
		return trimmed
	}
	return strings.TrimRight(string(runes[:limit]), " \t\n") + " " + TruncatedSuffix
}

func foldPastes(text string) string {
	return pasteTagRE.ReplaceAllStringFunc(text, func(match string) string {
		sub := pasteTagRE.FindStringSubmatch(match)
		if len(sub) < 2 {
			return match
		}
		body := strings.TrimSpace(sub[1])
		runes := []rune(body)
		if len(runes) <= 160 {
			return fmt.Sprintf("〔粘贴：%s〕", body)
		}
		head := strings.ReplaceAll(string(runes[:160]), "\n", " ")
		return fmt.Sprintf("〔粘贴 %d 字：%s…〕", len(runes), head)
	})
}

func stripKGBrief(text string) string {
	return strings.TrimSpace(kgBriefTagRE.ReplaceAllString(text, ""))
}

func cleanUserText(text string) string {
	out := foldPastes(stripKGBrief(text))
	if m := cmdNameTagRE.FindStringSubmatch(out); len(m) >= 2 {
		args := ""
		if am := cmdArgsTagRE.FindStringSubmatch(out); len(am) >= 2 {
			args = strings.TrimSpace(am[1])
		}
		out = strings.TrimSpace(m[1]) + " " + args
	}
	out = sysReminderRE.ReplaceAllString(out, "")
	for _, re := range localTagREs {
		out = re.ReplaceAllString(out, "")
	}
	return strings.TrimSpace(out)
}

func contentText(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []any:
		parts := make([]string, 0, len(x))
		for _, item := range x {
			if m, ok := item.(map[string]any); ok {
				if s, ok := m["text"].(string); ok {
					parts = append(parts, s)
				}
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

func toolSummary(name string, args any) string {
	if s, ok := args.(string); ok {
		var parsed any
		if err := json.Unmarshal([]byte(s), &parsed); err == nil {
			args = parsed
		} else {
			matches := patchFileRE.FindAllStringSubmatch(s, -1)
			if len(matches) > 0 {
				files := make([]string, 0, len(matches))
				for _, m := range matches {
					files = append(files, m[1])
				}
				return name + ": " + strings.Join(files, ", ")
			}
			return name + ": " + clipSessionText(s, SessionToolArgLimit)
		}
	}
	m, ok := args.(map[string]any)
	if !ok {
		return name
	}
	for _, k := range []string{
		"file_path", "path", "Path", "TargetFile", "AbsolutePath",
		"command", "CommandLine", "cmd", "pattern", "url", "Url",
		"query", "Query", "description", "toolSummary",
	} {
		val, exists := m[k]
		if !exists || val == nil {
			continue
		}
		var str string
		if list, ok := val.([]any); ok {
			parts := make([]string, 0, len(list))
			for _, item := range list {
				parts = append(parts, fmt.Sprint(item))
			}
			str = strings.Join(parts, " ")
		} else if s, ok := val.(string); ok {
			str = s
		}
		if strings.TrimSpace(str) != "" {
			return name + ": " + clipSessionText(strings.ReplaceAll(str, "\n", " "), SessionToolArgLimit)
		}
	}
	return name
}

func hasAnyStringPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

func parseClaudeRecord(rec map[string]any, info *sessionInfo) []sessionBlock {
	kind := mapString(rec, "type")
	if kind != "user" && kind != "assistant" {
		return nil
	}
	if info.sessionID == "" {
		info.sessionID = mapString(rec, "sessionId")
	}
	if info.cwd == "" {
		info.cwd = mapString(rec, "cwd")
	}
	if info.branch == "" {
		info.branch = mapString(rec, "gitBranch")
	}
	if mapString(rec, "entrypoint") == "sdk-cli" && info.skip == "" {
		info.skip = "headless"
	}
	if b, _ := mapBool(rec, "isMeta"); b {
		return nil
	}
	if b, _ := mapBool(rec, "isSidechain"); b {
		return nil
	}
	if b, _ := mapBool(rec, "isApiErrorMessage"); b {
		return nil
	}
	if b, _ := mapBool(rec, "isCompactSummary"); b {
		return nil
	}
	stamp := mapString(rec, "timestamp")
	msg, _ := rec["message"].(map[string]any)
	var parts []any
	switch c := msg["content"].(type) {
	case string:
		parts = []any{map[string]any{"type": "text", "text": c}}
	case []any:
		parts = c
	}
	var blocks []sessionBlock
	for _, pAny := range parts {
		p, ok := pAny.(map[string]any)
		if !ok {
			continue
		}
		switch mapString(p, "type") {
		case "text":
			raw := mapString(p, "text")
			if kind == "user" {
				txt := cleanUserText(raw)
				if txt == "" || hasAnyStringPrefix(txt, noiseUserPrefixes) {
					continue
				}
				if strings.HasPrefix(txt, AutoloopPromptPrefix) && info.skip == "" {
					info.skip = "autoloop"
				}
				blocks = append(blocks, sessionBlock{role: "user", text: clipSessionText(txt, SessionUserLimit), timestamp: stamp})
			} else {
				cleaned := stripKGBrief(raw)
				if cleaned != "" && !hasAnyStringPrefix(cleaned, noiseAssistantPrefixes) {
					blocks = append(blocks, sessionBlock{role: "assistant", text: clipSessionText(cleaned, SessionAssistantLimit), timestamp: stamp, fullText: cleaned})
				}
			}
		case "tool_use":
			blocks = append(blocks, sessionBlock{
				role:      "tool",
				text:      toolSummary(mapString(p, "name"), p["input"]),
				timestamp: stamp,
			})
		case "tool_result":
			if isErr, _ := mapBool(p, "is_error"); isErr {
				txt := contentText(p["content"])
				if strings.TrimSpace(txt) != "" && !strings.Contains(txt, "doesn't want to proceed") {
					blocks = append(blocks, sessionBlock{role: "error", text: clipSessionText(txt, SessionErrorLimit), timestamp: stamp})
				}
			}
		}
	}
	return blocks
}

func parseCodexRecord(rec map[string]any, info *sessionInfo) []sessionBlock {
	kind := mapString(rec, "type")
	payload, _ := rec["payload"].(map[string]any)
	stamp := mapString(rec, "timestamp")
	if kind == "session_meta" {
		info.sessionID = mapString(payload, "id")
		info.cwd = mapString(payload, "cwd")
		if git, ok := payload["git"].(map[string]any); ok {
			info.branch = mapString(git, "branch")
		}
		if mapString(payload, "thread_source") == "subagent" {
			info.skip = "subagent"
		}
		if mapString(payload, "originator") == "codex_exec" || mapString(payload, "source") == "exec" {
			info.skip = "headless"
		}
		return nil
	}
	if kind != "response_item" {
		return nil
	}
	ptype := mapString(payload, "type")
	if ptype == "message" {
		role := mapString(payload, "role")
		txt := stripKGBrief(contentText(payload["content"]))
		if role == "user" {
			if strings.HasPrefix(txt, "<heartbeat>") {
				return []sessionBlock{{role: "user", text: CodexHeartbeatText, timestamp: stamp}}
			}
			if txt == "" || hasAnyStringPrefix(txt, codexPreambles) || hasAnyStringPrefix(txt, noiseUserPrefixes) {
				return nil
			}
			txt = foldPastes(txt)
			if strings.HasPrefix(txt, AutoloopPromptPrefix) && info.skip == "" {
				info.skip = "autoloop"
			}
			return []sessionBlock{{role: "user", text: clipSessionText(txt, SessionUserLimit), timestamp: stamp}}
		}
		if role == "assistant" {
			if strings.HasPrefix(txt, CodexImportedPrefix) {
				if info.skip == "" {
					info.skip = "imported"
				}
				return nil
			}
			if txt != "" && !hasAnyStringPrefix(txt, noiseAssistantPrefixes) {
				return []sessionBlock{{role: "assistant", text: clipSessionText(txt, SessionAssistantLimit), timestamp: stamp, fullText: txt}}
			}
		}
		return nil
	}
	if ptype == "function_call" || ptype == "custom_tool_call" {
		args := payload["arguments"]
		if ptype == "custom_tool_call" {
			args = payload["input"]
		}
		return []sessionBlock{{role: "tool", text: toolSummary(mapString(payload, "name"), args), timestamp: stamp}}
	}
	return nil
}

func parseAgyRecord(rec map[string]any, info *sessionInfo) []sessionBlock {
	kind := mapString(rec, "type")
	src := mapString(rec, "source")
	stamp := mapString(rec, "created_at")

	if kind == "ERROR_MESSAGE" {
		for _, k := range []string{"content", "error", "message"} {
			if s := mapString(rec, k); strings.TrimSpace(s) != "" {
				return []sessionBlock{{role: "error", text: clipSessionText(s, SessionErrorLimit), timestamp: stamp}}
			}
			if m, ok := rec[k].(map[string]any); ok {
				for _, nk := range []string{"message", "error", "content"} {
					if s := mapString(m, nk); strings.TrimSpace(s) != "" {
						return []sessionBlock{{role: "error", text: clipSessionText(s, SessionErrorLimit), timestamp: stamp}}
					}
				}
			}
		}
		return nil
	}
	if kind == "SYSTEM_MESSAGE" || src == "SYSTEM" || kind == "GENERIC" {
		return nil
	}
	if kind == "USER_INPUT" && src == "USER_EXPLICIT" {
		txt := strings.TrimSpace(foldPastes(stripKGBrief(contentText(rec["content"]))))
		if txt == "" || hasAnyStringPrefix(txt, noiseUserPrefixes) {
			return nil
		}
		if strings.HasPrefix(txt, AutoloopPromptPrefix) && info.skip == "" {
			info.skip = "autoloop"
		}
		if strings.Contains(txt, CospanDelegationMark) && info.skip == "" {
			info.skip = "cospan"
		}
		return []sessionBlock{{role: "user", text: clipSessionText(txt, SessionUserLimit), timestamp: stamp}}
	}
	if kind == "PLANNER_RESPONSE" && src == "MODEL" {
		var blocks []sessionBlock
		if c, ok := rec["content"].(string); ok {
			cleaned := stripKGBrief(c)
			if cleaned != "" && !hasAnyStringPrefix(cleaned, noiseAssistantPrefixes) {
				blocks = append(blocks, sessionBlock{role: "assistant", text: clipSessionText(cleaned, SessionAssistantLimit), timestamp: stamp, fullText: cleaned})
			}
		}
		if calls, ok := rec["tool_calls"].([]any); ok {
			for _, tcAny := range calls {
				if tc, ok := tcAny.(map[string]any); ok {
					blocks = append(blocks, sessionBlock{
						role:      "tool",
						text:      toolSummary(mapString(tc, "name"), tc["args"]),
						timestamp: stamp,
					})
				}
			}
		}
		return blocks
	}
	return nil
}

func parseISOEpoch(stamp string) *int64 {
	s := strings.TrimSpace(stamp)
	if s == "" {
		return nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05.999999999-0700", "2006-01-02T15:04:05-0700"} {
		if t, err := time.Parse(layout, s); err == nil {
			v := t.Unix()
			return &v
		}
	}
	return nil
}

func foldSessionBlock(d *SessionDigest, b sessionBlock, scrubber *core.Scrubber) string {
	ts := parseISOEpoch(b.timestamp)
	if ts != nil {
		if d.Started == nil {
			v := *ts
			d.Started = &v
		}
		if d.LastTS == nil || *ts > *d.LastTS {
			v := *ts
			d.LastTS = &v
		}
	}
	if b.role == "user" && d.Source == "codex" {
		for _, mark := range codexImportMark {
			if strings.Contains(b.text, mark) {
				return "imported"
			}
		}
	}
	switch b.role {
	case "user":
		if b.text == CodexHeartbeatText {
			d.Scheduled = true
		} else {
			d.Turns++
		}
		d.LastUser = excerptText(scrubSessionText(b.text, scrubber), DigestUserChars, false)
		d.LastUserTS = ts
		d.LastEvent = "user"
		d.LastTool = ""
	case "assistant":
		full := strings.TrimSpace(b.fullText)
		if full == "" {
			full = b.text
		}
		scrubbed := scrubSessionText(full, scrubber)
		d.LastAgent = excerptText(scrubbed, DigestAgentChars, false)
		d.LastAgentTail = excerptText(scrubbed, DigestTailChars, true)
		d.LastAgentTS = ts
		d.LastReason = QuestionReason(full)
		d.LastQuestion = d.LastReason != ""
		d.LastEvent = "assistant"
		d.LastTool = ""
	case "tool":
		name, _, _ := strings.Cut(b.text, ":")
		name = strings.TrimSpace(name)
		if hasAnyStringPrefix(name, sessionAskTools) {
			d.LastEvent = "ask"
		} else {
			d.LastEvent = "tool"
		}
		d.LastTool = name
	case "error":
		d.LastEvent = "error"
	}
	return ""
}

// ReadSessionFile incrementally reads a JSONL session file, updating or building a SessionDigest.
func ReadSessionFile(
	source string,
	filePath string,
	previous *SessionDigest,
	allowed func(string) bool,
	scrubber *core.Scrubber,
	seedSessionID string,
	seedCWD string,
) (*SessionDigest, error) {
	st, err := os.Stat(filePath)
	if err != nil {
		return nil, err
	}
	size := st.Size()
	mtime := float64(st.ModTime().UnixNano()) / 1e9

	if previous != nil && previous.Size == size && previous.MTime == mtime {
		return previous, nil
	}
	if previous != nil && previous.Skip != "" && previous.Skip != "not-allowed" && size >= previous.Size {
		cp := *previous
		cp.Size = size
		cp.MTime = mtime
		cp.Offset = size
		return &cp, nil
	}

	fresh := previous == nil || previous.Offset > size || previous.Skip == "not-allowed"
	var digest SessionDigest
	if fresh {
		digest = SessionDigest{Source: source, File: filePath, SessionID: seedSessionID, CWD: seedCWD}
	} else {
		digest = *previous
		if digest.SessionID == "" {
			digest.SessionID = seedSessionID
		}
		if digest.CWD == "" {
			digest.CWD = seedCWD
		}
	}

	info := sessionInfo{
		source:    source,
		sessionID: digest.SessionID,
		cwd:       digest.CWD,
		branch:    digest.Branch,
	}
	if allowed != nil && info.cwd != "" && !allowed(info.cwd) {
		digest.Skip = "not-allowed"
		digest.Offset = size
		digest.Size = size
		digest.MTime = mtime
		return &digest, nil
	}

	f, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	start := int64(0)
	if !fresh {
		start = digest.Offset
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return nil, err
	}

	reader := bufio.NewReaderSize(f, 256*1024)
	pos := start
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) == 0 && readErr != nil {
			break
		}
		// Leave incomplete trailing line unread for the next poll.
		if !bytes.HasSuffix(line, []byte("\n")) {
			break
		}
		nextPos := pos + int64(len(line))
		pos = nextPos

		var rec map[string]any
		if json.Unmarshal(bytes.TrimSpace(line), &rec) == nil && rec != nil {
			var blocks []sessionBlock
			switch source {
			case "claude":
				blocks = parseClaudeRecord(rec, &info)
			case "codex":
				blocks = parseCodexRecord(rec, &info)
			case "agy", "orca_agy":
				blocks = parseAgyRecord(rec, &info)
			}
			if info.skip != "" {
				break
			}
			if allowed != nil && info.cwd != "" && !allowed(info.cwd) {
				info.skip = "not-allowed"
				break
			}
			for _, b := range blocks {
				if skip := foldSessionBlock(&digest, b, scrubber); skip != "" {
					info.skip = skip
					break
				}
			}
			if info.skip != "" {
				break
			}
		}
		digest.Offset = pos
		if readErr != nil {
			break
		}
	}

	if info.sessionID != "" {
		digest.SessionID = info.sessionID
	}
	if digest.SessionID == "" {
		digest.SessionID = strings.TrimSuffix(filepath.Base(filePath), filepath.Ext(filePath))
	}
	if info.cwd != "" {
		digest.CWD = info.cwd
	}
	if info.branch != "" {
		digest.Branch = info.branch
	}
	digest.Size = size
	digest.MTime = mtime
	if info.skip != "" {
		digest.Skip = info.skip
		digest.Offset = size
	}
	return &digest, nil
}

// ── Cursor persistence (.kg/plane/sessions-cursor.json) ───────────────────────

func SessionCursorPath(vault string) string {
	return filepath.Join(core.VaultPaths(vault).PlaneDir, "sessions-cursor.json")
}

func LoadSessionCursor(cursorPath string) map[string]*SessionDigest {
	raw, err := os.ReadFile(cursorPath)
	if err != nil {
		return map[string]*SessionDigest{}
	}
	var payload struct {
		Version int                       `json:"version"`
		Files   map[string]*SessionDigest `json:"files"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil || payload.Version != SessionCursorVersion || payload.Files == nil {
		return map[string]*SessionDigest{}
	}
	return payload.Files
}

func SaveSessionCursor(cursorPath string, digests map[string]*SessionDigest) error {
	payload := map[string]any{
		"version": SessionCursorVersion,
		"files":   digests,
	}
	return writeJSONAtomic(cursorPath, payload)
}

// ── AGY CLI & Orca AGY discovery + read-only metadata ─────────────────────────

type agyMeta struct {
	conversationID string
	cwd            string
	isSubagent     bool
}

func isAgySource(source string) bool {
	return source == "agy" || source == "orca_agy"
}

func agyPathsFor(folder string) (brainDir, dbPath string) {
	childBrain := filepath.Join(folder, "brain")
	if info, err := os.Stat(childBrain); err == nil && info.IsDir() {
		return childBrain, filepath.Join(folder, "conversation_summaries.db")
	}
	if filepath.Base(folder) == "brain" {
		return folder, filepath.Join(filepath.Dir(folder), "conversation_summaries.db")
	}
	directDB := filepath.Join(folder, "conversation_summaries.db")
	if info, err := os.Stat(directDB); err == nil && !info.IsDir() {
		return folder, directDB
	}
	return folder, filepath.Join(filepath.Dir(folder), "conversation_summaries.db")
}

func agyRootsFor(folder string) [][2]string {
	if strings.ContainsAny(folder, "*?[") {
		matches, _ := filepath.Glob(folder)
		sort.Strings(matches)
		var out [][2]string
		for _, m := range matches {
			if info, err := os.Stat(m); err == nil && info.IsDir() {
				b, d := agyPathsFor(m)
				out = append(out, [2]string{b, d})
			}
		}
		return out
	}
	info, err := os.Stat(folder)
	if err != nil || !info.IsDir() {
		return nil
	}
	if _, err := os.Stat(filepath.Join(folder, "brain")); err == nil {
		b, d := agyPathsFor(folder)
		return [][2]string{{b, d}}
	}
	if filepath.Base(folder) == "brain" {
		b, d := agyPathsFor(folder)
		return [][2]string{{b, d}}
	}
	if _, err := os.Stat(filepath.Join(folder, "conversation_summaries.db")); err == nil {
		b, d := agyPathsFor(folder)
		return [][2]string{{b, d}}
	}
	entries, err := os.ReadDir(folder)
	if err != nil {
		return nil
	}
	var out [][2]string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		child := filepath.Join(folder, e.Name())
		if bInfo, err := os.Stat(filepath.Join(child, "brain")); err == nil && bInfo.IsDir() {
			b, d := agyPathsFor(child)
			out = append(out, [2]string{b, d})
		}
	}
	if len(out) == 0 {
		b, d := agyPathsFor(folder)
		return [][2]string{{b, d}}
	}
	return out
}

func agyConversationID(filePath string) string {
	logsDir := filepath.Dir(filePath)
	sysGen := filepath.Dir(logsDir)
	convDir := filepath.Dir(sysGen)
	if filepath.Base(logsDir) == "logs" && filepath.Base(sysGen) == ".system_generated" {
		return filepath.Base(convDir)
	}
	return ""
}

func parseAgyWorkspace(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var cands []string
	var parsed any
	if json.Unmarshal([]byte(trimmed), &parsed) == nil {
		switch x := parsed.(type) {
		case []any:
			for _, it := range x {
				if s, ok := it.(string); ok {
					cands = append(cands, s)
				}
			}
		case string:
			cands = []string{x}
		}
	} else {
		cands = []string{trimmed}
	}
	for _, c := range cands {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		if strings.HasPrefix(c, "file://") {
			u, err := url.Parse(c)
			if err == nil && (u.Host == "" || u.Host == "localhost") {
				if p, err := url.PathUnescape(u.Path); err == nil && p != "" {
					return p
				}
			}
		} else if !strings.Contains(c, "://") && !strings.HasPrefix(c, "[") && !strings.HasPrefix(c, "{") {
			return c
		}
	}
	return ""
}

func loadAgyMetadata(ctx context.Context, folder string) map[string]agyMeta {
	meta := map[string]agyMeta{}
	for _, pair := range agyRootsFor(folder) {
		dbPath := pair[1]
		if info, err := os.Stat(dbPath); err != nil || info.IsDir() {
			continue
		}
		db, err := core.OpenRO(ctx, dbPath)
		if err != nil {
			continue
		}
		parentIDs := map[string]bool{}
		if rows, err := db.QueryContext(ctx, "SELECT conversation_id FROM conversation_parents"); err == nil {
			for rows.Next() {
				var cid string
				if rows.Scan(&cid) == nil && cid != "" {
					parentIDs[cid] = true
				}
			}
			_ = rows.Close()
		}
		if rows, err := db.QueryContext(ctx, "SELECT conversation_id, workspace_uris, parent_conversation_id, nesting_depth FROM conversation_summaries"); err == nil {
			for rows.Next() {
				var cid, uris, parentCID string
				var depth int
				var uNull, pNull *string
				var dNull *int
				if rows.Scan(&cid, &uNull, &pNull, &dNull) != nil || cid == "" {
					continue
				}
				if uNull != nil {
					uris = *uNull
				}
				if pNull != nil {
					parentCID = *pNull
				}
				if dNull != nil {
					depth = *dNull
				}
				meta[cid] = agyMeta{
					conversationID: cid,
					cwd:            parseAgyWorkspace(uris),
					isSubagent:     strings.TrimSpace(parentCID) != "" || depth > 0 || parentIDs[cid],
				}
			}
			_ = rows.Close()
		}
		for cid := range parentIDs {
			if _, ok := meta[cid]; !ok {
				meta[cid] = agyMeta{conversationID: cid, isSubagent: true}
			}
		}
		_ = db.Close()
	}
	return meta
}

// ── Git, Orca, GitHub snapshot, and KB project pages ─────────────────────────

type GitStatusInfo struct {
	Branch    string
	Upstream  string
	Ahead     *int
	Behind    *int
	Changed   int
	Untracked int
	Conflicts int
}

func (g GitStatusInfo) Dirty() int { return g.Changed + g.Untracked + g.Conflicts }

// ParseGitStatus parses `git status --porcelain=v2 --branch`.
func ParseGitStatus(text string) GitStatusInfo {
	var out GitStatusInfo
	for _, line := range strings.Split(text, "\n") {
		switch {
		case strings.HasPrefix(line, "# branch.head "):
			head := strings.TrimSpace(line[len("# branch.head "):])
			if head != "(detached)" {
				out.Branch = head
			}
		case strings.HasPrefix(line, "# branch.upstream "):
			out.Upstream = strings.TrimSpace(line[len("# branch.upstream "):])
		case strings.HasPrefix(line, "# branch.ab "):
			parts := strings.Fields(line)
			if len(parts) >= 4 {
				if a, err := strconv.Atoi(strings.TrimPrefix(parts[2], "+")); err == nil {
					out.Ahead = &a
				}
				if b, err := strconv.Atoi(strings.TrimPrefix(parts[3], "-")); err == nil {
					if b < 0 {
						b = -b
					}
					out.Behind = &b
				}
			}
		case strings.HasPrefix(line, "1 "), strings.HasPrefix(line, "2 "):
			out.Changed++
		case strings.HasPrefix(line, "u "):
			out.Conflicts++
		case strings.HasPrefix(line, "? "):
			out.Untracked++
		}
	}
	return out
}

func parseGitHubRepo(remoteURL string) string {
	m := githubRemoteRE.FindStringSubmatch(strings.TrimSpace(remoteURL))
	if len(m) < 3 {
		return ""
	}
	return strings.ToLower(m[1] + "/" + m[2])
}

type orcaWorktree struct {
	path         string
	repo         string
	repoID       string
	branch       string
	status       string
	live         int
	unread       bool
	lastOutput   *int64
	lastActivity *int64
	agents       []map[string]string
}

func msToUnixSec(v any) *int64 {
	f, ok := mapFloat(map[string]any{"v": v}, "v")
	if !ok || f <= 0 {
		return nil
	}
	sec := int64(f) / 1000
	return &sec
}

func parseOrcaPS(raw map[string]any) []orcaWorktree {
	res := raw
	if inner, ok := raw["result"].(map[string]any); ok {
		res = inner
	}
	wts, _ := res["worktrees"].([]any)
	var out []orcaWorktree
	for _, wAny := range wts {
		w, ok := wAny.(map[string]any)
		if !ok {
			continue
		}
		if arch, _ := mapBool(w, "isArchived"); arch {
			continue
		}
		p := mapString(w, "path")
		if p == "" {
			continue
		}
		branch := strings.TrimPrefix(mapString(w, "branch"), "refs/heads/")
		live, _ := mapInt(w, "liveTerminalCount")
		unread, _ := mapBool(w, "unread")
		var agents []map[string]string
		if rawAgents, ok := w["agents"].([]any); ok {
			for _, aAny := range rawAgents {
				if a, ok := aAny.(map[string]any); ok {
					agents = append(agents, map[string]string{
						"type":  mapString(a, "agentType"),
						"state": mapString(a, "state"),
					})
				}
			}
		}
		if agents == nil {
			agents = []map[string]string{}
		}
		out = append(out, orcaWorktree{
			path:         p,
			repo:         mapString(w, "repo"),
			repoID:       mapString(w, "repoId"),
			branch:       branch,
			status:       mapString(w, "status"),
			live:         live,
			unread:       unread,
			lastOutput:   msToUnixSec(w["lastOutputAt"]),
			lastActivity: msToUnixSec(w["lastActivityAt"]),
			agents:       agents,
		})
	}
	return out
}

func parseOrcaProjects(raw map[string]any) map[string]string {
	res := raw
	if inner, ok := raw["result"].(map[string]any); ok {
		res = inner
	}
	projs, _ := res["projects"].([]any)
	out := map[string]string{}
	for _, pAny := range projs {
		p, ok := pAny.(map[string]any)
		if !ok {
			continue
		}
		ident, _ := p["providerIdentity"].(map[string]any)
		if mapString(ident, "provider") != "github" {
			continue
		}
		owner := mapString(ident, "owner")
		repo := mapString(ident, "repo")
		if owner == "" || repo == "" {
			continue
		}
		slug := strings.ToLower(owner + "/" + repo)
		for _, rid := range toStringList(p["sourceRepoIds"]) {
			out[rid] = slug
		}
	}
	return out
}

type githubSnapshot struct {
	repo   string
	readAt string
	mine   []map[string]any
}

func readGitHubSnapshot(rawPath string, notes *[]string) *githubSnapshot {
	if strings.TrimSpace(rawPath) == "" {
		return nil
	}
	fullPath := core.ExpandUser(rawPath)
	rawBytes, err := os.ReadFile(fullPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		*notes = append(*notes, "GitHub 汇总快照读不了，未合并 PR 记为未知")
		return nil
	}
	var parsed map[string]any
	if err := json.Unmarshal(rawBytes, &parsed); err != nil {
		*notes = append(*notes, "GitHub 汇总快照读不了，未合并 PR 记为未知")
		return nil
	}
	me := mapString(parsed, "me")
	var mine []map[string]any
	if prs, ok := parsed["prs"].([]any); ok {
		for _, pAny := range prs {
			p, ok := pAny.(map[string]any)
			if !ok {
				continue
			}
			isMine, _ := mapBool(p, "mine")
			if !isMine && (me == "" || mapString(p, "author") != me) {
				continue
			}
			draft, _ := mapBool(p, "isDraft")
			mine = append(mine, map[string]any{
				"number":  p["number"],
				"title":   mapString(p, "title"),
				"draft":   draft,
				"updated": mapString(p, "updatedAt"),
			})
		}
	}
	if mine == nil {
		mine = []map[string]any{}
	}
	return &githubSnapshot{
		repo:   strings.ToLower(mapString(parsed, "prsRepo")),
		readAt: mapString(parsed, "readAt"),
		mine:   mine,
	}
}

type kbProjectPage struct {
	relPath string
	id      string
	title   string
	status  string
	updated string
	state   string
	asOf    string
	keys    map[string]bool
}

func extractCurrentState(markdown string, limit int, scrubber *core.Scrubber) (string, string) {
	lines := strings.Split(strings.ReplaceAll(markdown, "\r\n", "\n"), "\n")
	start := -1
	for i, line := range lines {
		if currentStateRE.MatchString(strings.TrimSpace(line)) {
			start = i
			break
		}
	}
	if start < 0 {
		return "", ""
	}
	var body []string
	for _, line := range lines[start+1:] {
		if strings.HasPrefix(line, "## ") || strings.HasPrefix(line, "```") {
			break
		}
		body = append(body, strings.TrimSpace(strings.TrimLeft(line, "> ")))
	}
	note := ""
	var textLines []string
	for _, line := range body {
		if m := calloutHeadRE.FindStringSubmatch(line); len(m) >= 2 {
			note = strings.TrimSpace(m[1])
			continue
		}
		if line != "" {
			textLines = append(textLines, line)
		}
	}
	chosen := ""
	for _, line := range textLines {
		if m := stageLineRE.FindStringSubmatch(line); len(m) >= 2 {
			chosen = m[1]
			break
		}
	}
	if chosen == "" && len(textLines) > 0 {
		chosen = textLines[0]
	}
	chosen = strings.ReplaceAll(chosen, "**", "")
	chosen = strings.ReplaceAll(chosen, "`", "")
	chosen = strings.TrimSpace(chosen)
	first := firstSentence(chosen)
	return excerptText(scrubSessionText(first, scrubber), limit, false), note
}

func firstSentence(s string) string {
	for i, r := range s {
		if r == '。' || r == '！' || r == '？' || r == '!' || r == '?' {
			end := i + utf8.RuneLen(r)
			return strings.TrimSpace(s[:end])
		}
	}
	return strings.TrimSpace(s)
}

func readProjectPages(vault string, scrubber *core.Scrubber) []kbProjectPage {
	dir := filepath.Join(vault, "07-Projects")
	matches, err := filepath.Glob(filepath.Join(dir, "proj-*.md"))
	if err != nil || len(matches) == 0 {
		return nil
	}
	sort.Strings(matches)
	var pages []kbProjectPage
	for _, path := range matches {
		doc, err := core.ParseFile(path)
		if err != nil {
			continue
		}
		pid := doc.Meta.ID
		if pid == "" {
			pid = strings.TrimSuffix(filepath.Base(path), ".md")
		}
		keys := map[string]bool{
			strings.ToLower(pid):                              true,
			strings.TrimPrefix(strings.ToLower(pid), "proj-"): true,
		}
		if doc.Meta.Repo != "" {
			keys[strings.ToLower(filepath.Base(doc.Meta.Repo))] = true
		}
		for _, alias := range doc.Meta.Aliases {
			keys[strings.ToLower(alias)] = true
		}
		state, asOf := extractCurrentState(doc.Body, 140, scrubber)
		rel, err := filepath.Rel(vault, path)
		if err != nil {
			rel = filepath.Join("07-Projects", filepath.Base(path))
		}
		pages = append(pages, kbProjectPage{
			relPath: filepath.ToSlash(rel),
			id:      pid,
			title:   doc.Meta.Title,
			status:  doc.Meta.Status,
			updated: doc.Meta.Updated,
			state:   state,
			asOf:    asOf,
			keys:    keys,
		})
	}
	return pages
}

func matchProjectPage(name string, pages []kbProjectPage) *kbProjectPage {
	low := strings.ToLower(name)
	var best *kbProjectPage
	for i := range pages {
		p := &pages[i]
		if !p.keys[low] {
			continue
		}
		if best == nil {
			best = p
			continue
		}
		pActive := p.status == "active"
		bActive := best.status == "active"
		if (pActive && !bActive) || (pActive == bActive && p.updated > best.updated) {
			best = p
		}
	}
	return best
}

// ── Sessions Collector ────────────────────────────────────────────────────────

type SessionsCollector struct{}

func (c *SessionsCollector) Name() string { return SessionsSource }

func isTrivialDigest(d *SessionDigest) bool {
	if d.LastAgent == "" {
		return true
	}
	return d.Turns <= 3 && openerRE.MatchString(strings.TrimSpace(d.LastUser))
}

func formatResumeCommand(d *SessionDigest, templates map[string]string) string {
	tmpl := templates[d.Source]
	if tmpl == "" {
		return ""
	}
	cmd := strings.ReplaceAll(tmpl, "{id}", d.SessionID)
	if d.CWD != "" {
		return "cd " + shQuote(d.CWD) + " && " + cmd
	}
	return cmd
}

func buildWaitingReason(d *SessionDigest) string {
	if d.LastEvent == "ask" {
		return fmt.Sprintf("Agent 用提问工具等你选（%s）", d.LastTool)
	}
	if d.LastReason != "" {
		return d.LastReason
	}
	return "Agent 最后一条是提问"
}

func buildSessionView(d *SessionDigest, project string, now int64, templates map[string]string) map[string]any {
	state := SessionState(d.LastEvent, d.LastQuestion, d.MTime, now)
	var lastActive int64
	if d.LastTS != nil && *d.LastTS > lastActive {
		lastActive = *d.LastTS
	}
	if d.LastAgentTS != nil && *d.LastAgentTS > lastActive {
		lastActive = *d.LastAgentTS
	}
	if lastActive == 0 {
		lastActive = int64(d.MTime)
	}
	writing := float64(now)-d.MTime <= float64(WritingWindowS)
	waitReason := ""
	if state == "waiting" {
		waitReason = buildWaitingReason(d)
	}
	return map[string]any{
		"source":          d.Source,
		"session_id":      d.SessionID,
		"project":         project,
		"cwd":             d.CWD,
		"branch":          d.Branch,
		"started":         d.Started,
		"last_active":     lastActive,
		"turns":           d.Turns,
		"scheduled":       d.Scheduled,
		"last_user":       d.LastUser,
		"last_user_ts":    d.LastUserTS,
		"last_agent":      d.LastAgent,
		"last_agent_tail": d.LastAgentTail,
		"last_agent_ts":   d.LastAgentTS,
		"last_event":      d.LastEvent,
		"last_tool":       d.LastTool,
		"writing":         writing,
		"state":           state,
		"waiting":         state == "waiting",
		"waiting_reason":  waitReason,
		"resume":          formatResumeCommand(d, templates),
	}
}

type discoveredSessionFile struct {
	source        string
	path          string
	seedSessionID string
	seedCWD       string
	skipReason    string
}

func discoverSessionFiles(ctx context.Context, cfg *SessionCaptureCfg, sinceUnix float64) []discoveredSessionFile {
	var found []discoveredSessionFile
	seen := map[string]bool{}

	srcNames := make([]string, 0, len(cfg.Sources))
	for k := range cfg.Sources {
		srcNames = append(srcNames, k)
	}
	sort.Strings(srcNames)

	for _, source := range srcNames {
		folder := cfg.Sources[source]
		if isAgySource(source) {
			agyMetaMap := loadAgyMetadata(ctx, folder)
			for _, pair := range agyRootsFor(folder) {
				brainDir := pair[0]
				matches, _ := filepath.Glob(filepath.Join(brainDir, "*", ".system_generated", "logs", "transcript.jsonl"))
				sort.Strings(matches)
				for _, fpath := range matches {
					if seen[fpath] {
						continue
					}
					info, err := os.Stat(fpath)
					if err != nil || info.IsDir() {
						continue
					}
					if float64(info.ModTime().UnixNano())/1e9 < sinceUnix {
						continue
					}
					seen[fpath] = true
					convID := agyConversationID(fpath)
					meta, hasMeta := agyMetaMap[convID]
					skip := ""
					cwd := ""
					if hasMeta {
						if meta.isSubagent {
							skip = "subagent"
						}
						cwd = meta.cwd
					}
					if skip == "" && cwd == "" {
						skip = "no-workspace"
					}
					found = append(found, discoveredSessionFile{
						source:        source,
						path:          fpath,
						seedSessionID: convID,
						seedCWD:       cwd,
						skipReason:    skip,
					})
				}
			}
			continue
		}

		info, err := os.Stat(folder)
		if err != nil || !info.IsDir() {
			continue
		}
		_ = filepath.WalkDir(folder, func(p string, d os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			if d.IsDir() {
				if source == "claude" && d.Name() == "subagents" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(d.Name(), ".jsonl") || seen[p] {
				return nil
			}
			fi, err := d.Info()
			if err != nil {
				return nil
			}
			if float64(fi.ModTime().UnixNano())/1e9 < sinceUnix {
				return nil
			}
			seen[p] = true
			found = append(found, discoveredSessionFile{source: source, path: p})
			return nil
		})
	}
	return found
}

type gitInspector struct {
	ctx      CollectContext
	mu       sync.Mutex
	tops     map[string]string
	repos    map[string]map[string]any
	failures int
}

func newGitInspector(ctx CollectContext) *gitInspector {
	return &gitInspector{
		ctx:   ctx,
		tops:  map[string]string{},
		repos: map[string]map[string]any{},
	}
}

func (g *gitInspector) toplevel(dir string) string {
	g.mu.Lock()
	if top, ok := g.tops[dir]; ok {
		g.mu.Unlock()
		return top
	}
	g.mu.Unlock()

	top := ""
	if dir != "" {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			if out, err := g.ctx.run([]string{"git", "-C", dir, "rev-parse", "--show-toplevel"}, 10*time.Second); err == nil {
				top = strings.TrimSpace(out)
			}
		}
	}
	g.mu.Lock()
	g.tops[dir] = top
	g.mu.Unlock()
	return top
}

func (g *gitInspector) repoView(top, githubHint string) map[string]any {
	g.mu.Lock()
	if view, ok := g.repos[top]; ok {
		g.mu.Unlock()
		return view
	}
	g.mu.Unlock()

	statusTxt, err := g.ctx.run([]string{"git", "-C", top, "status", "--porcelain=v2", "--branch"}, 20*time.Second)
	if err != nil {
		g.mu.Lock()
		g.failures++
		g.repos[top] = nil
		g.mu.Unlock()
		return nil
	}
	st := ParseGitStatus(statusTxt)
	var lastCommit any
	if logTxt, err := g.ctx.run([]string{"git", "-C", top, "log", "-1", "--format=%ct"}, 10*time.Second); err == nil {
		if v, pErr := strconv.ParseInt(strings.TrimSpace(logTxt), 10, 64); pErr == nil {
			lastCommit = v
		}
	}
	gh := githubHint
	if remoteTxt, err := g.ctx.run([]string{"git", "-C", top, "config", "--get", "remote.origin.url"}, 5*time.Second); err == nil {
		if parsed := parseGitHubRepo(remoteTxt); parsed != "" {
			gh = parsed
		}
	}
	view := map[string]any{
		"path":        top,
		"name":        filepath.Base(top),
		"branch":      st.Branch,
		"upstream":    st.Upstream,
		"ahead":       derefIntOrNil(st.Ahead),
		"behind":      derefIntOrNil(st.Behind),
		"dirty":       st.Dirty(),
		"changed":     st.Changed,
		"untracked":   st.Untracked,
		"conflicts":   st.Conflicts,
		"last_commit": lastCommit,
		"github":      gh,
	}
	g.mu.Lock()
	g.repos[top] = view
	g.mu.Unlock()
	return view
}

func (c *SessionsCollector) Collect(ctx CollectContext) (Collection, error) {
	out := Collection{}
	if ctx.Vault == "" {
		out.Scopes = []string{}
		out.Notes = append(out.Notes, "没有知识库路径，跳过")
		return out, nil
	}
	captureCfg, err := LoadSessionCaptureConfig(ctx.Vault)
	if err != nil {
		out.Scopes = []string{}
		out.Notes = append(out.Notes, fmt.Sprintf("读不到会话白名单：%v", err))
		return out, nil
	}

	now := ctx.now()
	settings := loadSessionSettings(ctx.Vault)
	scrubber := core.ScrubberFor(ctx.Vault)
	cursorPath := SessionCursorPath(ctx.Vault)
	cursor := LoadSessionCursor(cursorPath)

	allowed := func(cwd string) bool { return ProjectFor(cwd, captureCfg) != "" }
	since := float64(now - int64(settings.Days)*planeStore.Day)
	files := discoverSessionFiles(ctx.context(), captureCfg, since)

	var digests []*SessionDigest
	failedReads := 0
	for _, f := range files {
		prev := cursor[f.path]
		if prev != nil && prev.Skip == "not-allowed" && allowed(prev.CWD) {
			prev = nil
		}
		if f.skipReason != "" {
			if st, sErr := os.Stat(f.path); sErr == nil {
				d := &SessionDigest{
					Source:    f.source,
					File:      f.path,
					SessionID: f.seedSessionID,
					CWD:       f.seedCWD,
					Skip:      f.skipReason,
					Offset:    st.Size(),
					Size:      st.Size(),
					MTime:     float64(st.ModTime().UnixNano()) / 1e9,
				}
				cursor[f.path] = d
				digests = append(digests, d)
			}
			continue
		}
		d, rErr := ReadSessionFile(f.source, f.path, prev, allowed, scrubber, f.seedSessionID, f.seedCWD)
		if rErr != nil {
			failedReads++
			continue
		}
		cursor[f.path] = d
		digests = append(digests, d)
	}

	keepBefore := float64(now - CursorKeepDays*planeStore.Day)
	for k, d := range cursor {
		if d == nil || d.MTime < keepBefore {
			delete(cursor, k)
		}
	}
	if !ctx.DryRun {
		_ = SaveSessionCursor(cursorPath, cursor)
	}
	if failedReads > 0 {
		out.Notes = append(out.Notes, fmt.Sprintf("%d 个会话文件读不了", failedReads))
	}

	// Build visible sessions list.
	var sessions []map[string]any
	silent := 0
	for _, d := range digests {
		if d.Skip != "" {
			continue
		}
		proj := ProjectFor(d.CWD, captureCfg)
		if proj == "" {
			continue
		}
		view := buildSessionView(d, proj, now, settings.Resume)
		writing, _ := mapBool(view, "writing")
		lastActive, _ := mapInt64(view, "last_active")
		if writing {
			sessions = append(sessions, view)
		} else if now-lastActive > int64(settings.Days)*planeStore.Day {
			continue
		} else if isTrivialDigest(d) {
			silent++
		} else {
			sessions = append(sessions, view)
		}
	}

	// Optional Orca worktree status.
	orcaKnown := false
	var worktrees []orcaWorktree
	orcaRepos := map[string]string{}
	if settings.Orca {
		if psTxt, err := ctx.run([]string{"orca", "worktree", "ps", "--json"}, 20*time.Second); err != nil {
			out.Notes = append(out.Notes, "Orca 读不到，终端数记为未知："+truncateStr(err.Error(), 120))
		} else {
			var parsed map[string]any
			if err := json.Unmarshal([]byte(psTxt), &parsed); err != nil {
				out.Notes = append(out.Notes, "Orca 读不到，终端数记为未知："+truncateStr(err.Error(), 120))
			} else {
				orcaKnown = true
				worktrees = parseOrcaPS(parsed)
				if prTxt, err := ctx.run([]string{"orca", "project", "list", "--json"}, 20*time.Second); err == nil {
					var projParsed map[string]any
					if json.Unmarshal([]byte(prTxt), &projParsed) == nil {
						orcaRepos = parseOrcaProjects(projParsed)
					}
				}
			}
		}
	}

	byProjectWT := map[string][]orcaWorktree{}
	hiddenWT := 0
	for _, w := range worktrees {
		proj := ProjectFor(w.path, captureCfg)
		if proj == "" {
			hiddenWT++
			continue
		}
		recent := w.lastActivity != nil && *w.lastActivity >= now-int64(settings.Days)*planeStore.Day
		if w.live > 0 || recent {
			byProjectWT[proj] = append(byProjectWT[proj], w)
		}
	}
	for _, s := range sessions {
		proj := mapString(s, "project")
		cwd := mapString(s, "cwd")
		bestPath := ""
		for _, w := range byProjectWT[proj] {
			if pathWithin(cwd, w.path) && len(w.path) > len(bestPath) {
				bestPath = w.path
			}
		}
		if bestPath != "" {
			s["orca_worktree"] = bestPath
		} else {
			s["orca_worktree"] = nil
		}
	}

	prs := readGitHubSnapshot(settings.GitHubSnapshot, &out.Notes)
	pages := readProjectPages(ctx.Vault, scrubber)
	git := newGitInspector(ctx)

	projSet := map[string]bool{}
	for _, s := range sessions {
		projSet[mapString(s, "project")] = true
	}
	for p := range byProjectWT {
		projSet[p] = true
	}
	names := sortedKeys(projSet)

	prOwner := ""
	if prs != nil && prs.repo != "" {
		_, repoPart, _ := strings.Cut(prs.repo, "/")
		for _, n := range names {
			if strings.ToLower(n) == repoPart {
				prOwner = repoPart
				break
			}
		}
	}

	for _, name := range names {
		rid := "project:" + name
		if !planeStore.IsValidID(rid) {
			out.Notes = append(out.Notes, fmt.Sprintf("项目名 %q 不能做资源 id，跳过", name))
			continue
		}
		var mine []map[string]any
		for _, s := range sessions {
			if mapString(s, "project") == name {
				mine = append(mine, s)
			}
		}
		sort.SliceStable(mine, func(i, j int) bool {
			li, _ := mapInt64(mine[i], "last_active")
			lj, _ := mapInt64(mine[j], "last_active")
			return li > lj
		})
		wts := byProjectWT[name]
		var ownsPRs *githubSnapshot
		if prs != nil && (prOwner == "" || strings.ToLower(name) == prOwner) {
			ownsPRs = prs
		}
		attrs := buildProjectAttrs(name, mine, wts, orcaKnown, orcaRepos, ownsPRs, pages, git, now)
		out.Resources = append(out.Resources, planeStore.Resource{
			ID:     rid,
			Kind:   "project",
			Name:   name,
			Source: c.Name(),
			Attrs:  attrs,
		})
		stage := mapString(attrs, "stage")
		sessCounts, _ := attrs["sessions"].(map[string]any)
		recentF, _ := mapFloat(sessCounts, "recent")
		unit := "sessions"
		out.Signals = append(out.Signals, planeStore.Signal{
			ResourceID: rid,
			TS:         now,
			Status:     projectStageStatus[stage],
			Value:      &recentF,
			Unit:       &unit,
			Detail: map[string]any{
				"stage":    stage,
				"reason":   attrs["reason"],
				"dirty":    attrs["dirty"],
				"open_prs": attrs["open_prs"],
			},
		})
	}

	for _, s := range sessions {
		src := mapString(s, "source")
		sid := mapString(s, "session_id")
		rid := fmt.Sprintf("session:%s:%s", src, sid)
		if !planeStore.IsValidID(rid) {
			continue
		}
		label := truncateStr(sid, 8)
		if lu := mapString(s, "last_user"); lu != "" {
			firstLine, _, _ := strings.Cut(lu, "\n")
			label = truncateStr(firstLine, 40)
		}
		out.Resources = append(out.Resources, planeStore.Resource{
			ID:     rid,
			Kind:   "session",
			Name:   fmt.Sprintf("%s · %s", mapString(s, "project"), label),
			Source: c.Name(),
			Attrs:  s,
		})
		turnsF, _ := mapFloat(s, "turns")
		unit := "turns"
		st := mapString(s, "state")
		sigStatus := sessionStatusMap[st]
		if sigStatus == "" {
			sigStatus = "unknown"
		}
		out.Signals = append(out.Signals, planeStore.Signal{
			ResourceID: rid,
			TS:         now,
			Status:     sigStatus,
			Value:      &turnsF,
			Unit:       &unit,
			Detail:     map[string]any{"state": st},
		})
	}

	if git.failures > 0 {
		out.Notes = append(out.Notes, fmt.Sprintf("%d 个仓库 git status 失败", git.failures))
	}
	if silent > 0 {
		out.Notes = append(out.Notes, fmt.Sprintf("%d 个会话没聊起来（没有回复或只打了招呼），不展示", silent))
	}
	if hiddenWT > 0 {
		out.Notes = append(out.Notes, fmt.Sprintf("%d 个 Orca 工作区不在白名单，不展示", hiddenWT))
	}
	return out, nil
}

func buildProjectAttrs(
	name string,
	sessions []map[string]any,
	worktrees []orcaWorktree,
	orcaKnown bool,
	orcaRepos map[string]string,
	prs *githubSnapshot,
	pages []kbProjectPage,
	git *gitInspector,
	now int64,
) map[string]any {
	type place struct {
		ts   int64
		path string
		hint string
	}
	places := make([]place, 0, len(sessions)+len(worktrees))
	for _, s := range sessions {
		la, _ := mapInt64(s, "last_active")
		places = append(places, place{ts: la, path: mapString(s, "cwd")})
	}
	for _, w := range worktrees {
		ts := int64(0)
		if w.lastOutput != nil {
			ts = *w.lastOutput
		} else if w.lastActivity != nil {
			ts = *w.lastActivity
		}
		places = append(places, place{ts: ts, path: w.path, hint: orcaRepos[w.repoID]})
	}
	sort.SliceStable(places, func(i, j int) bool { return places[i].ts > places[j].ts })

	seenTop := map[string]bool{}
	var repoViews []map[string]any
	for _, p := range places {
		top := git.toplevel(p.path)
		if top == "" || seenTop[top] {
			continue
		}
		seenTop[top] = true
		if view := git.repoView(top, p.hint); view != nil {
			repoViews = append(repoViews, view)
		}
		if len(repoViews) >= MaxReposPerProject {
			break
		}
	}
	if repoViews == nil {
		repoViews = []map[string]any{}
	}

	var openPRs *int
	prItems := []map[string]any{}
	if prs != nil && prs.repo != "" {
		for _, r := range repoViews {
			if mapString(r, "github") == prs.repo {
				prItems = prs.mine
				n := len(prItems)
				openPRs = &n
				break
			}
		}
	}

	var termOut *int64
	for _, w := range worktrees {
		if w.lastOutput != nil && (termOut == nil || *w.lastOutput > *termOut) {
			v := *w.lastOutput
			termOut = &v
		}
	}

	stage := JudgeProject(now, sessions, repoViews, openPRs, termOut)
	counts := map[string]int{"working": 0, "waiting": 0, "done": 0, "interrupted": 0}
	recentCount := 0
	var conclusion map[string]any
	for _, s := range sessions {
		st := mapString(s, "state")
		counts[st]++
		if la, _ := mapInt64(s, "last_active"); now-la <= planeStore.Day {
			recentCount++
		}
		if conclusion == nil && mapString(s, "last_agent") != "" {
			ts, _ := mapInt64(s, "last_agent_ts")
			if ts == 0 {
				ts, _ = mapInt64(s, "last_active")
			}
			conclusion = map[string]any{
				"text":    mapString(s, "last_agent"),
				"ts":      ts,
				"session": mapString(s, "session_id"),
				"source":  mapString(s, "source"),
			}
		}
	}

	dirty := 0
	for _, r := range repoViews {
		if d, ok := mapInt(r, "dirty"); ok {
			dirty += d
		}
	}

	var orcaVal any
	if orcaKnown {
		live, unread := 0, 0
		sortedWTs := make([]orcaWorktree, len(worktrees))
		copy(sortedWTs, worktrees)
		sort.SliceStable(sortedWTs, func(i, j int) bool { return sortedWTs[i].live > sortedWTs[j].live })
		wtViews := make([]map[string]any, 0, len(sortedWTs))
		for _, w := range sortedWTs {
			live += w.live
			if w.unread {
				unread++
			}
			wtViews = append(wtViews, map[string]any{
				"path":        w.path,
				"name":        filepath.Base(w.path),
				"branch":      w.branch,
				"live":        w.live,
				"unread":      w.unread,
				"status":      w.status,
				"last_output": w.lastOutput,
				"agents":      w.agents,
			})
		}
		orcaVal = map[string]any{
			"live":      live,
			"unread":    unread,
			"worktrees": wtViews,
		}
	}

	var kbVal any
	if page := matchProjectPage(name, pages); page != nil {
		kbVal = map[string]any{
			"path":    page.relPath,
			"title":   page.title,
			"status":  page.status,
			"state":   page.state,
			"as_of":   page.asOf,
			"updated": page.updated,
		}
	}

	var prsReadAt any
	if prs != nil && openPRs != nil {
		prsReadAt = prs.readAt
	}
	var lastActionVal any
	if stage.LastAction != nil {
		lastActionVal = *stage.LastAction
	}

	return map[string]any{
		"name":        name,
		"stage":       stage.Stage,
		"stage_label": projectStageLabels[stage.Stage],
		"reason":      stage.Reason,
		"last_action": lastActionVal,
		"sessions": map[string]any{
			"total":       len(sessions),
			"recent":      recentCount,
			"working":     counts["working"],
			"waiting":     counts["waiting"],
			"done":        counts["done"],
			"interrupted": counts["interrupted"],
		},
		"last_conclusion": conclusion,
		"repos":           repoViews,
		"dirty":           dirty,
		"open_prs":        derefIntOrNil(openPRs),
		"prs":             prItems,
		"prs_read_at":     prsReadAt,
		"orca":            orcaVal,
		"kb":              kbVal,
		"collected_at":    now,
	}
}

// ── Project rule ──────────────────────────────────────────────────────────────

func ruleProjectStalled(history []planeStore.Signal) *Verdict {
	if len(history) == 0 {
		return nil
	}
	last := history[len(history)-1]
	stage := mapString(last.Detail, "stage")
	if stage == "" {
		return nil
	}
	if stage == "stalled" {
		return &Verdict{
			Firing:   true,
			Severity: "info",
			Summary:  "项目停滞：" + mapString(last.Detail, "reason"),
			Evidence: map[string]any{
				"ts":       last.TS,
				"dirty":    last.Detail["dirty"],
				"open_prs": last.Detail["open_prs"],
			},
		}
	}
	return &Verdict{
		Firing:   false,
		Summary:  fmt.Sprintf("不再停滞（%s）", projectStageLabels[stage]),
		Evidence: map[string]any{"ts": last.TS},
	}
}

func init() {
	RegisterCollector(&SessionsCollector{})
	RegisterRule(Rule{Kind: "project", Name: "project.stalled", Window: 1, Fn: ruleProjectStalled})
}
