package capture

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
)

const (
	// ResultFile marks a completed capture inbox batch.
	ResultFile = "result.md"

	progressLimit = 300
	errorsPerTurn = 3
)

var (
	editTools = map[string]struct{}{
		"Edit": {}, "Write": {}, "MultiEdit": {}, "NotebookEdit": {},
		"apply_patch": {}, "edit_file": {}, "write_file": {},
		"replace_file_content": {}, "multi_replace_file_content": {},
	}
	shellTools = map[string]struct{}{
		"Bash": {}, "exec": {}, "exec_command": {}, "shell": {},
		"local_shell": {}, "run_command": {},
	}
	lookupTools = map[string]struct{}{
		"WebSearch": {}, "WebFetch": {}, "web_search": {}, "Grep": {},
		"search_web": {}, "read_file": {}, "grep_search": {}, "find_by_name": {},
	}
)

// ShanghaiTZ returns Asia/Shanghai (falling back to UTC+8 if tzdata is absent).
func ShanghaiTZ() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return time.FixedZone("CST", 8*3600)
	}
	return loc
}

// AllowRoot mirrors kg/capture/scan.py::AllowRoot.
type AllowRoot struct {
	Path      string
	Container bool
	Exact     bool
}

// Config is the resolved capture configuration ready for scanning and brief collection.
type Config struct {
	VaultRoot string
	RootDir   string
	InboxDir  string
	Sources   map[string]string // raw expanded path (may contain glob wildcards)
	Allow     []AllowRoot
	Deny      []string
	StartDate time.Time
	Budget    core.CaptureBudgetConfig
	BriefRaw  map[string]any
}

// LoadConfig reads `<vault>/.kg/capture/config.yaml` strictly (fails if file missing),
// matching kg/capture/scan.py::load_capture_config.
func LoadConfig(vaultRoot string) (*Config, error) {
	paths := core.VaultPaths(vaultRoot)
	rawBytes, err := os.ReadFile(paths.CaptureConfig)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("缺少 %s，照 capture.yaml.example 写一份: %w", paths.CaptureConfig, err)
		}
		return nil, err
	}

	rawMap := make(map[string]any)
	if len(strings.TrimSpace(string(rawBytes))) > 0 {
		if err := yaml.Unmarshal(rawBytes, &rawMap); err != nil {
			return nil, fmt.Errorf("parse %s: %w", paths.CaptureConfig, err)
		}
	}
	parsed, err := core.LoadCaptureConfig(vaultRoot)
	if err != nil {
		return nil, err
	}

	allow := make([]AllowRoot, 0, len(parsed.Allow))
	for _, r := range parsed.Allow {
		p, err := expandConfigPath(r.Path)
		if err != nil {
			return nil, err
		}
		allow = append(allow, AllowRoot{Path: p, Container: r.Container, Exact: r.Exact})
	}

	deny := make([]string, 0, len(parsed.Deny))
	for _, d := range parsed.Deny {
		p, err := expandConfigPath(d)
		if err != nil {
			return nil, err
		}
		deny = append(deny, p)
	}

	sources := make(map[string]string, len(parsed.Sources))
	for name, rawPath := range parsed.Sources {
		p, err := expandConfigPath(rawPath)
		if err != nil {
			return nil, err
		}
		sources[name] = p
	}
	if len(sources) == 0 {
		pClaude, _ := expandConfigPath("~/.claude/projects")
		pCodex, _ := expandConfigPath("~/.codex/sessions")
		sources["claude"] = pClaude
		sources["codex"] = pCodex
	}

	tz := ShanghaiTZ()
	var startDate time.Time
	if strings.TrimSpace(parsed.StartDate) != "" {
		t, parseErr := time.ParseInLocation("2006-01-02", strings.TrimSpace(parsed.StartDate), tz)
		if parseErr != nil {
			return nil, fmt.Errorf("invalid start_date %q: %w", parsed.StartDate, parseErr)
		}
		startDate = t
	} else {
		now := time.Now().In(tz)
		startDate = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, tz).AddDate(0, 0, -14)
	}

	briefRaw, _ := rawMap["brief"].(map[string]any)
	if briefRaw == nil {
		briefRaw = map[string]any{}
	}

	return &Config{
		VaultRoot: paths.VaultRoot,
		RootDir:   paths.CaptureDir,
		InboxDir:  paths.CaptureInbox,
		Sources:   sources,
		Allow:     allow,
		Deny:      deny,
		StartDate: startDate,
		Budget:    parsed.Budget,
		BriefRaw:  briefRaw,
	}, nil
}

func hasGlob(s string) bool {
	return strings.ContainsAny(s, "*?[")
}

func expandConfigPath(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New(`配置里有空路径；主目录要写成带引号的 "~"`)
	}
	expanded := core.ExpandUser(trimmed)
	if hasGlob(expanded) {
		return filepath.Clean(expanded), nil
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

func isAGYSource(source string) bool {
	return source == "agy" || source == "orca_agy"
}

type agyRoot struct {
	brainDir    string
	summariesDB string
}

func agyPathsFor(folder string) agyRoot {
	brainChild := filepath.Join(folder, "brain")
	if info, err := os.Stat(brainChild); err == nil && info.IsDir() {
		return agyRoot{brainDir: brainChild, summariesDB: filepath.Join(folder, "conversation_summaries.db")}
	}
	if filepath.Base(folder) == "brain" {
		return agyRoot{brainDir: folder, summariesDB: filepath.Join(filepath.Dir(folder), "conversation_summaries.db")}
	}
	directDB := filepath.Join(folder, "conversation_summaries.db")
	if info, err := os.Stat(directDB); err == nil && !info.IsDir() {
		return agyRoot{brainDir: folder, summariesDB: directDB}
	}
	return agyRoot{brainDir: folder, summariesDB: filepath.Join(filepath.Dir(folder), "conversation_summaries.db")}
}

// expandAGYRoots handles single AGY CLI brain dir, parent Orca AGY sessions dir,
// and glob patterns such as `~/Library/Application Support/orca/agy-sessions/*/brain`.
func expandAGYRoots(folder string) []agyRoot {
	if hasGlob(folder) {
		matches, err := filepath.Glob(folder)
		if err != nil {
			return nil
		}
		sort.Strings(matches)
		var out []agyRoot
		for _, m := range matches {
			if info, err := os.Stat(m); err == nil && info.IsDir() {
				resolved := m
				if r, err := filepath.EvalSymlinks(m); err == nil {
					resolved = r
				}
				out = append(out, agyPathsFor(resolved))
			}
		}
		return out
	}
	info, err := os.Stat(folder)
	if err != nil || !info.IsDir() {
		return nil
	}
	if fi, err := os.Stat(filepath.Join(folder, "brain")); err == nil && fi.IsDir() {
		return []agyRoot{agyPathsFor(folder)}
	}
	if filepath.Base(folder) == "brain" {
		return []agyRoot{agyPathsFor(folder)}
	}
	if fi, err := os.Stat(filepath.Join(folder, "conversation_summaries.db")); err == nil && !fi.IsDir() {
		return []agyRoot{agyPathsFor(folder)}
	}
	entries, err := os.ReadDir(folder)
	if err != nil {
		return []agyRoot{agyPathsFor(folder)}
	}
	var children []agyRoot
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		child := filepath.Join(folder, ent.Name())
		if fi, err := os.Stat(filepath.Join(child, "brain")); err == nil && fi.IsDir() {
			children = append(children, agyPathsFor(child))
		}
	}
	if len(children) > 0 {
		return children
	}
	return []agyRoot{agyPathsFor(folder)}
}

func pathWithin(target, root string) bool {
	t := filepath.Clean(target)
	r := filepath.Clean(root)
	if t == r {
		return true
	}
	rel, err := filepath.Rel(r, t)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func pathDepth(p string) int {
	cleaned := filepath.Clean(p)
	if cleaned == string(filepath.Separator) {
		return 1
	}
	return len(strings.Split(strings.Trim(cleaned, string(filepath.Separator)), string(filepath.Separator))) + 1
}

// ProjectFor resolves the allowed project name for a session's cwd, or "" if denied/unmatched.
func ProjectFor(cwd string, cfg *Config) string {
	if strings.TrimSpace(cwd) == "" || cfg == nil {
		return ""
	}
	abs, err := filepath.Abs(core.ExpandUser(cwd))
	if err != nil {
		return ""
	}
	resolved := filepath.Clean(abs)
	if r, err := filepath.EvalSymlinks(abs); err == nil {
		resolved = filepath.Clean(r)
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
		if matched {
			d := pathDepth(root.Path)
			if best == nil || d > bestDepth {
				best = root
				bestDepth = d
			}
		}
	}
	if best == nil {
		return ""
	}
	if best.Container && resolved != best.Path {
		if rel, err := filepath.Rel(best.Path, resolved); err == nil {
			parts := strings.Split(rel, string(filepath.Separator))
			if len(parts) > 0 && parts[0] != "" && parts[0] != "." {
				return parts[0]
			}
		}
	}
	name := filepath.Base(best.Path)
	if name == "" || name == string(filepath.Separator) || name == "." {
		return "home"
	}
	return name
}

// FileState persists per-session-file scan progress in `.kg/capture/state.json`.
type FileState struct {
	Offset    int64  `json:"offset"`
	SessionID string `json:"session_id"`
	CWD       string `json:"cwd"`
	Branch    string `json:"branch"`
	Skip      string `json:"skip"`
}

func (fs FileState) info(source string) SessionInfo {
	return SessionInfo{
		Source:    source,
		SessionID: fs.SessionID,
		CWD:       fs.CWD,
		Branch:    fs.Branch,
		Skip:      fs.Skip,
	}
}

// Part is one captured session slice written as a markdown digest in an inbox batch.
type Part struct {
	Source    string
	File      string
	Info      SessionInfo
	Project   string
	Start     int64
	End       int64
	Text      string
	First     string
	Last      string
	UserChars int
}

// ScanResult reports what one `Scan` call produced.
type ScanResult struct {
	BatchID   string
	Parts     []Part
	Skipped   map[string]int
	Remaining int
	Pending   []string
}

// ScanOptions configures Scan.
type ScanOptions struct {
	Now    time.Time
	DryRun bool
}

type agyMeta struct {
	conversationID string
	cwd            string
	isSubagent     bool
}

func agyConversationID(file string) string {
	logsDir := filepath.Dir(file)
	sysGen := filepath.Dir(logsDir)
	convDir := filepath.Dir(sysGen)
	if filepath.Base(logsDir) == "logs" && filepath.Base(sysGen) == ".system_generated" {
		return filepath.Base(convDir)
	}
	return ""
}

func extractLocalPath(item string) string {
	text := strings.TrimSpace(item)
	if text == "" {
		return ""
	}
	u, err := url.Parse(text)
	if err == nil && u.Scheme == "file" {
		if u.Host != "" && u.Host != "localhost" {
			return ""
		}
		unescaped, err := url.PathUnescape(u.Path)
		if err != nil {
			return u.Path
		}
		return unescaped
	}
	if (err != nil || u.Scheme == "") && !strings.HasPrefix(text, "[") && !strings.HasPrefix(text, "{") {
		return text
	}
	return ""
}

func parseAGYWorkspace(raw string) string {
	text := strings.TrimSpace(raw)
	if text == "" {
		return ""
	}
	var cands []string
	var arr []string
	if err := json.Unmarshal([]byte(text), &arr); err == nil {
		cands = arr
	} else {
		var single string
		if err := json.Unmarshal([]byte(text), &single); err == nil {
			cands = []string{single}
		} else {
			cands = []string{text}
		}
	}
	for _, c := range cands {
		if p := extractLocalPath(c); p != "" {
			return p
		}
	}
	return ""
}

func loadAGYMetadata(ctx context.Context, folder string) map[string]agyMeta {
	meta := make(map[string]agyMeta)
	for _, root := range expandAGYRoots(folder) {
		info, err := os.Stat(root.summariesDB)
		if err != nil || info.IsDir() {
			continue
		}
		db, err := core.OpenRO(ctx, root.summariesDB)
		if err != nil {
			continue
		}
		parentIDs := make(map[string]struct{})
		if pRows, err := db.QueryContext(ctx, "SELECT conversation_id FROM conversation_parents"); err == nil {
			for pRows.Next() {
				var cid sql.NullString
				if pRows.Scan(&cid) == nil && strings.TrimSpace(cid.String) != "" {
					parentIDs[cid.String] = struct{}{}
				}
			}
			_ = pRows.Close()
		}
		rows, err := db.QueryContext(
			ctx,
			"SELECT conversation_id, workspace_uris, parent_conversation_id, nesting_depth FROM conversation_summaries",
		)
		if err == nil {
			for rows.Next() {
				var (
					convID, wsURIs, parentID sql.NullString
					nestingDepth             sql.NullInt64
				)
				if rows.Scan(&convID, &wsURIs, &parentID, &nestingDepth) != nil {
					continue
				}
				cid := strings.TrimSpace(convID.String)
				if cid == "" {
					continue
				}
				_, inParents := parentIDs[cid]
				isSub := strings.TrimSpace(parentID.String) != "" || nestingDepth.Int64 > 0 || inParents
				meta[cid] = agyMeta{
					conversationID: cid,
					cwd:            parseAGYWorkspace(wsURIs.String),
					isSubagent:     isSub,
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

// PendingBatches returns sorted batch IDs in inbox that have manifest.json but no result.md.
func PendingBatches(cfg *Config) []string {
	entries, err := os.ReadDir(cfg.InboxDir)
	if err != nil {
		return nil
	}
	var out []string
	for _, ent := range entries {
		name := ent.Name()
		if strings.HasPrefix(name, ".") || !ent.IsDir() {
			continue
		}
		dir := filepath.Join(cfg.InboxDir, name)
		if fileExists(filepath.Join(dir, "manifest.json")) && !fileExists(filepath.Join(dir, ResultFile)) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func fileExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}

// LoadState reads `.kg/capture/state.json`.
func LoadState(cfg *Config) map[string]FileState {
	path := filepath.Join(cfg.RootDir, "state.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return make(map[string]FileState)
	}
	var parsed struct {
		Files map[string]FileState `json:"files"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed.Files == nil {
		return make(map[string]FileState)
	}
	return parsed.Files
}

func saveState(cfg *Config, states map[string]FileState) error {
	if err := os.MkdirAll(cfg.RootDir, 0o755); err != nil {
		return err
	}
	path := filepath.Join(cfg.RootDir, "state.json")
	raw, err := json.MarshalIndent(map[string]any{"files": states}, "", " ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

type dispatchState struct {
	Attempts      int    `json:"attempts"`
	LastEmittedAt string `json:"last_emitted_at"`
	Status        string `json:"status"`
}

func saveDispatch(path string, attempts int, moment time.Time, deadLetter bool) error {
	st := "pending"
	if deadLetter {
		st = "dead_letter"
	}
	raw, err := json.MarshalIndent(dispatchState{
		Attempts:      attempts,
		LastEmittedAt: moment.Format(time.RFC3339),
		Status:        st,
	}, "", " ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// RetryPendingBatch decides whether a pending batch is in cooldown, should retry, or dead-letter.
func RetryPendingBatch(cfg *Config, batchID string, dryRun bool) (action string, attempts int) {
	tz := ShanghaiTZ()
	now := time.Now().In(tz)
	folder := filepath.Join(cfg.InboxDir, batchID)
	dPath := filepath.Join(folder, "dispatch.json")

	var lastEmitted time.Time
	var closed bool
	if raw, err := os.ReadFile(dPath); err == nil {
		var d dispatchState
		if json.Unmarshal(raw, &d) == nil {
			attempts = d.Attempts
			lastEmitted = parseTimeTZ(d.LastEmittedAt, tz)
			closed = d.Status == "dead_letter"
		}
	} else {
		attempts = 1
		lastEmitted = legacyDispatchTime(folder, tz)
	}

	cooldown := time.Duration(cfg.Budget.RetryCooldownMinutes) * time.Minute
	if !closed && now.Sub(lastEmitted) < cooldown {
		return "cooldown", attempts
	}
	if closed || attempts >= cfg.Budget.MaxDispatchAttempts {
		if !dryRun {
			_ = saveDispatch(dPath, attempts, lastEmitted, true)
			msg := fmt.Sprintf("# 批次 %s 整理失败（超过重试上限）\n\n已派发 %d 次仍未收到整理结果，停止自动重派；原始摘要保留供排查。\n", batchID, attempts)
			resPath := filepath.Join(folder, ResultFile)
			_ = os.WriteFile(resPath+".tmp", []byte(msg), 0o644)
			_ = os.Rename(resPath+".tmp", resPath)
		}
		return "dead_letter", attempts
	}
	if !dryRun {
		_ = saveDispatch(dPath, attempts+1, now, false)
	}
	return "retry", attempts + 1
}

func parseTimeTZ(stamp string, tz *time.Location) time.Time {
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05"} {
		if t, err := time.Parse(layout, stamp); err == nil {
			return t.In(tz)
		}
		if t, err := time.ParseInLocation(layout, stamp, tz); err == nil {
			return t
		}
	}
	return time.Time{}
}

func legacyDispatchTime(folder string, tz *time.Location) time.Time {
	if raw, err := os.ReadFile(filepath.Join(folder, "manifest.json")); err == nil {
		var m struct {
			Created string `json:"created"`
		}
		if json.Unmarshal(raw, &m) == nil && m.Created != "" {
			if t := parseTimeTZ(m.Created, tz); !t.IsZero() {
				return t
			}
		}
	}
	if fi, err := os.Stat(folder); err == nil {
		return fi.ModTime().In(tz)
	}
	return time.Now().In(tz)
}

func stampShort(raw string) string {
	tz := ShanghaiTZ()
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.In(tz).Format("01-02 15:04")
		}
	}
	return ""
}

func clipPlain(text string, limit int) string {
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	return strings.TrimRight(string([]rune(text)[:limit]), " \t\n\r") + " …"
}

func renderOperations(tools []string) string {
	var changed, commands, lookups []string
	others := make(map[string]int)
	for _, tool := range tools {
		name, arg, _ := strings.Cut(tool, ": ")
		if _, ok := editTools[name]; ok {
			for _, a := range strings.Split(arg, ",") {
				if t := strings.TrimSpace(a); t != "" {
					changed = append(changed, t)
				}
			}
		} else if _, ok := shellTools[name]; ok {
			commands = append(commands, arg)
		} else if _, ok := lookupTools[name]; ok && arg != "" {
			lookups = append(lookups, arg)
		} else {
			others[name]++
		}
	}
	var parts []string
	if len(changed) > 0 {
		seen := make(map[string]struct{})
		var files []string
		for _, f := range changed {
			base := filepath.Base(f)
			if _, ok := seen[base]; !ok {
				seen[base] = struct{}{}
				files = append(files, base)
			}
		}
		shown := files
		more := ""
		if len(files) > 8 {
			shown = files[:8]
			more = fmt.Sprintf(" 等 %d 个文件", len(files))
		}
		parts = append(parts, "改了 "+strings.Join(shown, "、")+more)
	}
	if len(commands) > 0 {
		uniq := dedupStrings(commands)
		limit := len(uniq)
		if limit > 2 {
			limit = 2
		}
		ex := make([]string, limit)
		for i := range limit {
			ex[i] = clipPlain(uniq[i], 80)
		}
		parts = append(parts, fmt.Sprintf("跑了 %d 条命令（如 %s）", len(commands), strings.Join(ex, "；")))
	}
	if len(lookups) > 0 {
		uniq := dedupStrings(lookups)
		limit := len(uniq)
		if limit > 3 {
			limit = 3
		}
		ex := make([]string, limit)
		for i := range limit {
			ex[i] = clipPlain(uniq[i], 80)
		}
		parts = append(parts, "查了 "+strings.Join(ex, "；"))
	}
	if len(others) > 0 {
		type kv struct {
			name  string
			count int
		}
		list := make([]kv, 0, len(others))
		for k, v := range others {
			list = append(list, kv{k, v})
		}
		sort.Slice(list, func(i, j int) bool {
			if list[i].count != list[j].count {
				return list[i].count > list[j].count
			}
			return list[i].name < list[j].name
		})
		if len(list) > 5 {
			list = list[:5]
		}
		strs := make([]string, len(list))
		for i, item := range list {
			strs[i] = fmt.Sprintf("%s×%d", item.name, item.count)
		}
		parts = append(parts, strings.Join(strs, "、"))
	}
	if len(parts) == 0 {
		return ""
	}
	return "[操作] " + strings.Join(parts, "；")
}

func dedupStrings(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	return out
}

func renderTurn(blocks []Block) string {
	finalIdx := -1
	scheduled := false
	for i, b := range blocks {
		if b.Role == "user" && b.Text == Heartbeat {
			scheduled = true
		}
		if b.Role == "assistant" {
			finalIdx = i
		}
	}
	if scheduled {
		finalIdx = -1
	}

	var lines, errs, tools []string
	for i, b := range blocks {
		switch b.Role {
		case "user":
			lines = append(lines, fmt.Sprintf("[用户 %s] %s", stampShort(b.Timestamp), b.Text))
		case "assistant":
			txt := b.Text
			if i != finalIdx {
				txt = clipPlain(txt, progressLimit)
			}
			lines = append(lines, "[助手] "+txt)
		case "error":
			if len(errs) < errorsPerTurn {
				errs = append(errs, "[报错] "+b.Text)
			}
		case "tool":
			tools = append(tools, b.Text)
		}
	}
	lines = append(lines, errs...)
	if ops := renderOperations(tools); ops != "" {
		lines = append(lines, ops)
	}
	return strings.Join(lines, "\n")
}

type candidateFile struct {
	mtime  time.Time
	size   int64
	path   string
	source string
}

func findCandidates(cfg *Config, states map[string]FileState, now time.Time) []candidateFile {
	earliest := cfg.StartDate
	idleBefore := now.Add(-time.Duration(cfg.Budget.IdleMinutes) * time.Minute)
	seen := make(map[string]struct{})
	var found []candidateFile

	sourceNames := make([]string, 0, len(cfg.Sources))
	for name := range cfg.Sources {
		sourceNames = append(sourceNames, name)
	}
	sort.Strings(sourceNames)

	for _, source := range sourceNames {
		folder := cfg.Sources[source]
		var files []string
		if isAGYSource(source) {
			for _, root := range expandAGYRoots(folder) {
				matches, _ := filepath.Glob(filepath.Join(root.brainDir, "*", ".system_generated", "logs", "transcript.jsonl"))
				files = append(files, matches...)
			}
		} else {
			if info, err := os.Stat(folder); err != nil || !info.IsDir() {
				continue
			}
			_ = filepath.WalkDir(folder, func(path string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil || d.IsDir() {
					return nil
				}
				if strings.HasSuffix(d.Name(), ".jsonl") {
					files = append(files, path)
				}
				return nil
			})
		}

		for _, file := range files {
			cleanPath := filepath.Clean(file)
			if _, ok := seen[cleanPath]; ok {
				continue
			}
			seen[cleanPath] = struct{}{}
			if source == "claude" && hasPathSegment(cleanPath, "subagents") {
				continue
			}
			fi, err := os.Stat(cleanPath)
			if err != nil || fi.IsDir() {
				continue
			}
			mt := fi.ModTime()
			if mt.Before(earliest) || mt.After(idleBefore) {
				continue
			}
			if st, ok := states[cleanPath]; ok && (st.Skip != "" || st.Offset >= fi.Size()) {
				continue
			}
			found = append(found, candidateFile{
				mtime:  mt,
				size:   fi.Size(),
				path:   cleanPath,
				source: source,
			})
		}
	}

	sort.Slice(found, func(i, j int) bool {
		if !found[i].mtime.Equal(found[j].mtime) {
			return found[i].mtime.Before(found[j].mtime)
		}
		return found[i].path < found[j].path
	})
	return found
}

func hasPathSegment(path, segment string) bool {
	for _, part := range strings.Split(filepath.ToSlash(path), "/") {
		if part == segment {
			return true
		}
	}
	return false
}

func readPart(source, file string, state FileState, cfg *Config, room int) (*Part, FileState, error) {
	fi, err := os.Stat(file)
	if err != nil {
		return nil, state, err
	}
	size := fi.Size()
	shrank := state.Offset > size
	start := state.Offset
	if shrank {
		start = 0
	}
	fh, err := os.Open(file)
	if err != nil {
		return nil, state, err
	}
	defer fh.Close()
	if start > 0 {
		if _, err := fh.Seek(start, io.SeekStart); err != nil {
			return nil, state, err
		}
	}
	data, err := io.ReadAll(fh)
	if err != nil {
		return nil, state, err
	}

	info := state.info(source)
	if shrank && source != "agy" {
		info = SessionInfo{Source: source}
	}

	blocks, err := IterBlocks(source, data, start, &info)
	if err != nil {
		return nil, state, err
	}

	var turns []string
	var stamps []string
	length := 0
	userChars := 0
	end := start
	consumed := start
	var current []Block
	full := false

	closeTurn := func() bool {
		if len(current) == 0 {
			end = consumed
			return true
		}
		text := renderTurn(current)
		textRunes := utf8.RuneCountInString(text)
		if len(turns) > 0 && length+textRunes > room {
			return false
		}
		if len(turns) == 0 && textRunes > room {
			text = clipPlain(text, room)
			textRunes = utf8.RuneCountInString(text)
		}
		turns = append(turns, text)
		length += textRunes + 2
		for _, b := range current {
			if b.Role == "user" && b.Text != Heartbeat {
				userChars += utf8.RuneCountInString(b.Text)
			}
			if b.Timestamp != "" {
				stamps = append(stamps, b.Timestamp)
			}
		}
		current = nil
		end = consumed
		return true
	}

	for _, b := range blocks {
		if info.Skip != "" {
			break
		}
		if b.Role == "user" && len(current) > 0 && !closeTurn() {
			full = true
			break
		}
		if b.Role != "" {
			current = append(current, b)
		}
		consumed = b.EndOffset
	}
	if info.Skip == "" && !full {
		closeTurn()
	}
	if info.Skip != "" {
		if idx := bytes.LastIndexByte(data, '\n'); idx >= 0 {
			end = start + int64(idx) + 1
		} else {
			end = start
		}
	}

	moved := FileState{
		Offset:    end,
		SessionID: info.SessionID,
		CWD:       info.CWD,
		Branch:    info.Branch,
		Skip:      info.Skip,
	}
	if info.Skip != "" || len(turns) == 0 {
		return nil, moved, nil
	}
	first, last := "", ""
	if len(stamps) > 0 {
		first = stamps[0]
		last = stamps[len(stamps)-1]
	}
	return &Part{
		Source:    source,
		File:      file,
		Info:      info,
		Project:   ProjectFor(info.CWD, cfg),
		Start:     start,
		End:       end,
		Text:      strings.Join(turns, "\n\n"),
		First:     first,
		Last:      last,
		UserChars: userChars,
	}, moved, nil
}

// Scan reads the next budgeted batch of allowed sessions (Claude, Codex, AGY CLI, Orca AGY),
// scrubs secrets via core.Scrubber, and writes an atomic inbox batch.
func Scan(ctx context.Context, cfg *Config, opts ScanOptions) (*ScanResult, error) {
	tz := ShanghaiTZ()
	now := opts.Now
	if now.IsZero() {
		now = time.Now().In(tz)
	} else {
		now = now.In(tz)
	}

	res := &ScanResult{
		Skipped: make(map[string]int),
		Pending: PendingBatches(cfg),
	}
	if len(res.Pending) >= cfg.Budget.MaxPendingBatches {
		return res, nil
	}

	states := LoadState(cfg)
	budget := cfg.Budget
	room := budget.MaxCharsPerBatch
	moved := make(map[string]FileState)

	agyMetaMap := make(map[string]agyMeta)
	for srcName, srcFolder := range cfg.Sources {
		if isAGYSource(srcName) {
			for k, v := range loadAGYMetadata(ctx, srcFolder) {
				agyMetaMap[k] = v
			}
		}
	}

	scrubber := core.ScrubberFor(cfg.VaultRoot)
	candidates := findCandidates(cfg, states, now)

	markSkipped := func(cand candidateFile, cursor FileState, reason string) FileState {
		res.Skipped[reason]++
		offset := cursor.Offset
		if cand.size > offset {
			offset = cand.size
		}
		return FileState{
			Offset:    offset,
			SessionID: cursor.SessionID,
			CWD:       cursor.CWD,
			Branch:    cursor.Branch,
			Skip:      reason,
		}
	}

	for idx, cand := range candidates {
		if room <= 0 || len(res.Parts) >= budget.MaxSessionsPerBatch {
			res.Remaining = len(candidates) - idx
			break
		}
		source := cand.source
		if isAGYSource(source) {
			source = "agy"
		}
		state := states[cand.path]

		if source == "agy" {
			convID := state.SessionID
			if convID == "" {
				convID = agyConversationID(cand.path)
			}
			meta, hasMeta := agyMetaMap[convID]
			if hasMeta && meta.isSubagent {
				seed := state
				seed.SessionID = convID
				if meta.cwd != "" {
					seed.CWD = meta.cwd
				}
				moved[cand.path] = markSkipped(cand, seed, "subagent")
				continue
			}
			cwd := state.CWD
			if hasMeta && meta.cwd != "" {
				cwd = meta.cwd
			}
			if cwd == "" {
				seed := state
				seed.SessionID = convID
				seed.CWD = ""
				moved[cand.path] = markSkipped(cand, seed, "no-workspace")
				continue
			}
			state.SessionID = convID
			state.CWD = cwd
		}

		if state.CWD != "" && ProjectFor(state.CWD, cfg) == "" {
			moved[cand.path] = markSkipped(cand, state, "not-allowed")
			continue
		}

		partRoom := room
		if budget.MaxCharsPerSession > 0 && budget.MaxCharsPerSession < partRoom {
			partRoom = budget.MaxCharsPerSession
		}
		part, cursor, err := readPart(source, cand.path, state, cfg, partRoom)
		if err != nil {
			continue
		}
		if cursor.Skip != "" {
			moved[cand.path] = markSkipped(cand, cursor, cursor.Skip)
			continue
		}
		if cursor.CWD != "" && ProjectFor(cursor.CWD, cfg) == "" {
			moved[cand.path] = markSkipped(cand, cursor, "not-allowed")
			continue
		}
		if part == nil {
			moved[cand.path] = cursor
			continue
		}
		whole := state.Offset == 0 && cursor.Offset >= cand.size
		if whole && part.UserChars < budget.MinUserChars {
			moved[cand.path] = markSkipped(cand, cursor, "too-short")
			continue
		}
		part.Text = scrubber.Text(part.Text)
		res.Parts = append(res.Parts, *part)
		moved[cand.path] = cursor
		room -= utf8.RuneCountInString(part.Text)
	}

	if opts.DryRun {
		return res, nil
	}

	if len(res.Parts) > 0 {
		res.BatchID = now.Format("20060102-150405")
		if err := writeBatch(cfg, res.BatchID, res.Parts, now, scrubber); err != nil {
			return nil, err
		}
	}
	if len(moved) > 0 {
		for k, v := range moved {
			states[k] = v
		}
		if err := saveState(cfg, states); err != nil {
			return nil, err
		}
	}
	return res, nil
}

func writeBatch(cfg *Config, batchID string, parts []Part, now time.Time, scrubber *core.Scrubber) error {
	if err := os.MkdirAll(cfg.InboxDir, 0o755); err != nil {
		return err
	}
	folder := filepath.Join(cfg.InboxDir, batchID)
	tmp := filepath.Join(cfg.InboxDir, "."+batchID+".tmp")
	_ = os.RemoveAll(tmp)
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		return err
	}

	manifestParts := make([]map[string]any, 0, len(parts))
	for i := range parts {
		part := &parts[i]
		sid := part.Info.SessionID
		if len(sid) > 8 {
			sid = sid[:8]
		}
		if sid == "" {
			sid = "unknown"
		}
		name := fmt.Sprintf("%02d-%s-%s.md", i+1, part.Source, sid)
		cleanText := scrubber.Text(part.Text)
		part.Text = cleanText

		header := yaml.Node{Kind: yaml.MappingNode}
		addKV := func(k, v string) {
			header.Content = append(header.Content,
				&yaml.Node{Kind: yaml.ScalarNode, Value: k},
				&yaml.Node{Kind: yaml.ScalarNode, Value: v},
			)
		}
		fromStamp := stampShort(part.First)
		toStamp := stampShort(part.Last)
		bytesRange := strconv.FormatInt(part.Start, 10) + "-" + strconv.FormatInt(part.End, 10)
		addKV("source", part.Source)
		addKV("session", part.Info.SessionID)
		addKV("project", part.Project)
		addKV("cwd", part.Info.CWD)
		addKV("branch", part.Info.Branch)
		addKV("from", fromStamp)
		addKV("to", toStamp)
		addKV("file", part.File)
		addKV("bytes", bytesRange)

		fmBytes, err := yaml.Marshal(&header)
		if err != nil {
			return err
		}
		doc := "---\n" + string(fmBytes) + "---\n\n" + cleanText + "\n"
		if err := os.WriteFile(filepath.Join(tmp, name), []byte(doc), 0o644); err != nil {
			return err
		}
		manifestParts = append(manifestParts, map[string]any{
			"source":  part.Source,
			"session": part.Info.SessionID,
			"project": part.Project,
			"cwd":     part.Info.CWD,
			"branch":  part.Info.Branch,
			"from":    fromStamp,
			"to":      toStamp,
			"file":    part.File,
			"bytes":   bytesRange,
			"digest":  name,
			"chars":   utf8.RuneCountInString(cleanText),
		})
	}

	manifest := map[string]any{
		"batch":   batchID,
		"created": now.Format(time.RFC3339),
		"parts":   manifestParts,
	}
	mRaw, err := json.MarshalIndent(manifest, "", " ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(tmp, "manifest.json"), mRaw, 0o644); err != nil {
		return err
	}
	if err := saveDispatch(filepath.Join(tmp, "dispatch.json"), 1, now, false); err != nil {
		return err
	}
	return os.Rename(tmp, folder)
}
