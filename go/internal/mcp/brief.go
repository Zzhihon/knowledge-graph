package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	"github.com/Zzhihon/knowledge-graph/go/internal/store/memory"
	planeStore "github.com/Zzhihon/knowledge-graph/go/internal/store/plane"
)

// SessionStart brief budgets matching kg/mcp/brief.py.
const (
	MaxBriefLines    = 20
	MaxL0BriefLines  = 25
	MaxL0BriefChars  = 2400
	MaxL0StatusLines = 12
	MaxL0MemoryChars = 1400
	quickGitTimeout  = 300 * time.Millisecond
)

// BriefOptions configures `kg mcp brief`.
type BriefOptions struct {
	Vault    string
	StateDB  string
	MemoryDB string
	CWD      string
	Boundary string // optional explicit boundary override
	Clock    func() int64
}

// GitSummary captures a fast local `git status --porcelain=v2 --branch` snapshot.
type GitSummary struct {
	Name      string
	Branch    string
	Upstream  string
	Ahead     int
	Behind    int
	Changed   int
	Untracked int
	Conflicts int
}

// Dirty returns total modified, untracked, and conflicted paths.
func (g GitSummary) Dirty() int {
	return g.Changed + g.Untracked + g.Conflicts
}

// ParseGitPorcelainV2 parses `git status --porcelain=v2 --branch` output.
func ParseGitPorcelainV2(raw, repoName string) GitSummary {
	out := GitSummary{Name: repoName}
	for _, line := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		switch {
		case strings.HasPrefix(line, "# branch.head "):
			head := strings.TrimSpace(strings.TrimPrefix(line, "# branch.head "))
			if head != "(detached)" {
				out.Branch = head
			}
		case strings.HasPrefix(line, "# branch.upstream "):
			out.Upstream = strings.TrimSpace(strings.TrimPrefix(line, "# branch.upstream "))
		case strings.HasPrefix(line, "# branch.ab "):
			parts := strings.Fields(line)
			if len(parts) >= 4 {
				if a, err := strconv.Atoi(strings.TrimPrefix(parts[2], "+")); err == nil {
					out.Ahead = a
				}
				if b, err := strconv.Atoi(parts[3]); err == nil {
					if b < 0 {
						b = -b
					}
					out.Behind = b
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

// QuickGitStatus runs `git -C <dir> status --porcelain=v2 --branch` with a tight timeout.
// Returns (summary, true) if dir is inside a git worktree and git succeeds quickly.
func QuickGitStatus(ctx context.Context, dir string) (GitSummary, bool) {
	if strings.TrimSpace(dir) == "" {
		return GitSummary{}, false
	}
	if _, err := os.Stat(dir); err != nil {
		return GitSummary{}, false
	}
	gitCtx, cancel := context.WithTimeout(ctx, quickGitTimeout)
	defer cancel()

	cmd := exec.CommandContext(gitCtx, "git", "-C", dir, "status", "--porcelain=v2", "--branch")
	out, err := cmd.Output()
	if err != nil {
		return GitSummary{}, false
	}
	repoName := filepath.Base(cleanAbsPath(dir))
	return ParseGitPorcelainV2(string(out), repoName), true
}

func pathWithinDir(target, root string) bool {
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

func pathDepthCount(p string) int {
	cleaned := filepath.Clean(p)
	if cleaned == string(filepath.Separator) {
		return 1
	}
	parts := strings.Split(strings.Trim(cleaned, string(filepath.Separator)), string(filepath.Separator))
	return len(parts) + 1
}

// ProjectForCWD maps a directory to its board project name using `.kg/capture/config.yaml`
// allow/deny rules (parity with kg/capture/scan.py::project_for).
func ProjectForCWD(vaultRoot, cwd string) string {
	if strings.TrimSpace(cwd) == "" {
		return ""
	}
	cfg, err := core.LoadCaptureConfig(vaultRoot)
	if err != nil || cfg == nil || len(cfg.Allow) == 0 {
		return ""
	}
	target := cleanAbsPath(cwd)
	for _, rawDeny := range cfg.Deny {
		if strings.TrimSpace(rawDeny) == "" {
			continue
		}
		if pathWithinDir(target, cleanAbsPath(rawDeny)) {
			return ""
		}
	}

	var (
		bestRoot  *core.PathRule
		bestPath  string
		bestDepth = -1
	)
	for i := range cfg.Allow {
		rule := cfg.Allow[i]
		if strings.TrimSpace(rule.Path) == "" {
			continue
		}
		rootPath := cleanAbsPath(rule.Path)
		var matched bool
		if rule.Exact {
			matched = target == rootPath
		} else {
			matched = pathWithinDir(target, rootPath)
		}
		if !matched {
			continue
		}
		depth := pathDepthCount(rootPath)
		if depth > bestDepth {
			rCopy := rule
			bestRoot = &rCopy
			bestPath = rootPath
			bestDepth = depth
		}
	}
	if bestRoot == nil {
		return ""
	}
	if bestRoot.Container && target != bestPath {
		if rel, err := filepath.Rel(bestPath, target); err == nil {
			parts := strings.Split(rel, string(filepath.Separator))
			if len(parts) > 0 && parts[0] != "" && parts[0] != "." {
				return parts[0]
			}
		}
	}
	name := filepath.Base(bestPath)
	if name == "" || name == "." || name == string(filepath.Separator) {
		return "home"
	}
	return name
}

func briefSingleLine(v any, limit int) string {
	return strings.Join(strings.Fields(cutText(v, limit)), " ")
}

type briefOpenIncident struct {
	ID          int64
	Severity    string
	Summary     string
	MinutesOpen int64
}

// openBriefIncidents reads only currently open incidents from state.db without
// scanning the raw signal table (unlike PlaneHealth, which computes 24h rollups).
func (p *Plane) openBriefIncidents(ctx context.Context) []briefOpenIncident {
	st, closeFn, hasDB, err := p.openPlaneRO(ctx)
	if err != nil || !hasDB {
		if closeFn != nil {
			closeFn()
		}
		return nil
	}
	defer closeFn()

	incidents, err := st.ListIncidents(ctx, planeStore.IncidentFilter{
		OpenOnly: true,
		Limit:    200,
	})
	if err != nil || len(incidents) == 0 {
		return nil
	}
	now := p.Now()
	out := make([]briefOpenIncident, 0, len(incidents))
	for _, inc := range incidents {
		mins := (now - inc.OpenedAt) / 60
		if mins < 0 {
			mins = 0
		}
		out = append(out, briefOpenIncident{
			ID:          inc.ID,
			Severity:    inc.Severity,
			Summary:     inc.Summary,
			MinutesOpen: mins,
		})
	}
	return out
}

// BuildProjectBrief builds the live project status section matching kg/mcp/brief.py::brief.
func BuildProjectBrief(ctx context.Context, p *Plane, project string, maxLines int) []string {
	if maxLines <= 0 {
		maxLines = MaxBriefLines
	}
	status := p.ProjectStatus(ctx, project)
	if _, hasErr := status["error"]; hasErr {
		return nil
	}

	collected := "未采集"
	if c, ok := status["collected_at"].(string); ok && c != "" {
		collected = c
	}
	lines := []string{
		fmt.Sprintf("## kg：%v 的现状（%s）", status["project"], collected),
	}

	stageLabel := "?"
	if sl, ok := status["stage_label"].(string); ok && sl != "" {
		stageLabel = sl
	}
	reason := ""
	if r, ok := status["reason"].(string); ok {
		reason = r
	}
	head := fmt.Sprintf("- 阶段：%s，%s", stageLabel, reason)
	lines = append(lines, strings.TrimRight(head, "，"))

	if kb, ok := status["kb"].(map[string]any); ok {
		if state, ok := kb["state"].(string); ok && state != "" {
			lines = append(lines, fmt.Sprintf("- 项目页：%s（%v）", state, kb["path"]))
		}
	}

	var lastText string
	if last, ok := status["last_conclusion"].(map[string]any); ok {
		if txt, ok := last["text"].(string); ok && txt != "" {
			lastText = txt
			lines = append(lines, fmt.Sprintf("- 上次结论（%v）：%s", last["ts"], briefSingleLine(txt, 240)))
		}
	}

	if actives, ok := status["active_sessions"].([]any); ok {
		for _, item := range actives {
			sm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if sm["state"] == "waiting" {
				ref := sm["resume"]
				if ref == nil || fmt.Sprint(ref) == "" {
					ref = sm["id"]
				}
				lines = append(lines, fmt.Sprintf(
					"- 有会话在等你回答：%s（%v）",
					briefSingleLine(sm["last_user"], 80), ref,
				))
			}
		}
	}

	repoLinesAdded := 0
	if rawRepos, ok := status["repos"].([]any); ok {
		for _, item := range rawRepos {
			rm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			dirty, _ := anyToInt64(rm["dirty"])
			ahead, _ := anyToInt64(rm["ahead"])
			behind, _ := anyToInt64(rm["behind"])
			if dirty == 0 && ahead == 0 {
				continue
			}
			lines = append(lines, fmt.Sprintf(
				"- 仓库 %v（%v）：%d 处未提交，领先 %d、落后 %d",
				rm["name"], rm["branch"], dirty, ahead, behind,
			))
			repoLinesAdded++
			if repoLinesAdded >= 3 {
				break
			}
		}
	}

	// Fast local git fallback when state.db had no repo telemetry for this project.
	if repoLinesAdded == 0 && p.CWD != "" {
		if rawRepos, ok := status["repos"].([]any); !ok || len(rawRepos) == 0 {
			if gs, ok := QuickGitStatus(ctx, p.CWD); ok && (gs.Dirty() > 0 || gs.Ahead > 0 || gs.Behind > 0) {
				branch := gs.Branch
				if branch == "" {
					branch = "detached"
				}
				lines = append(lines, fmt.Sprintf(
					"- 仓库 %s（%s）：%d 处未提交，领先 %d、落后 %d",
					gs.Name, branch, gs.Dirty(), gs.Ahead, gs.Behind,
				))
			}
		}
	}

	if openPRs, ok := anyToInt64(status["open_prs"]); ok && openPRs > 0 {
		var titles []string
		if rawPRs, ok := status["prs"].([]any); ok {
			for i := 0; i < len(rawPRs) && i < 3; i++ {
				if pm, ok := rawPRs[i].(map[string]any); ok {
					titles = append(titles, fmt.Sprintf("#%v %v", pm["number"], pm["title"]))
				}
			}
		}
		lines = append(lines, fmt.Sprintf("- 未合并 PR %d 个：%s", openPRs, strings.Join(titles, "；")))
	}

	for _, inc := range p.openBriefIncidents(ctx) {
		if inc.Severity == "critical" || inc.Severity == "warning" {
			lines = append(lines, fmt.Sprintf(
				"- 未关闭事故 #%d（%s）：%s，已 %d 分钟",
				inc.ID, inc.Severity, inc.Summary, inc.MinutesOpen,
			))
		}
	}

	if lastText != "" {
		past := p.SimilarIncidents(ctx, lastText, 2, false)
		if incs, ok := past["incidents"].([]any); ok {
			for _, item := range incs {
				im, ok := item.(map[string]any)
				if !ok {
					continue
				}
				isOpen, _ := im["open"].(bool)
				score, _ := im["score"].(float64)
				if !isOpen && score >= 3.0 {
					line := fmt.Sprintf("- 以前遇到过：#%v %v", im["id"], im["summary"])
					if retro, ok := im["retro"].(map[string]any); ok {
						if rp, ok := retro["path"].(string); ok && rp != "" {
							line += "，复盘 " + rp
						}
					}
					lines = append(lines, line)
				}
			}
		}
	}

	if warn, ok := status["warning"].(string); ok && warn != "" {
		lines = append(lines, "- 注意："+warn)
	}
	lines = append(lines, "细节用 kg MCP 工具 project_status / memory_recall / similar_incidents 查。")

	if len(lines) > maxLines {
		lines = lines[:maxLines]
	}
	return lines
}

func loadL0Snapshot(ctx context.Context, opts BriefOptions, now int64) *memory.L0Snapshot {
	cfg, err := core.LoadBoundariesConfig(opts.Vault)
	if err != nil || cfg == nil || len(cfg.Boundaries) == 0 {
		return nil
	}

	var (
		boundary string
		project  string
		allowL0  bool
	)
	explicitBoundary := strings.TrimSpace(opts.Boundary)
	if strings.TrimSpace(opts.CWD) != "" {
		match := memory.ResolveCWD(opts.CWD, cfg)
		if match != nil {
			if explicitBoundary != "" && explicitBoundary != match.Boundary {
				return nil
			}
			boundary = match.Boundary
			project = match.Project
			allowL0 = match.AllowL0
		} else if explicitBoundary != "" {
			policy, ok := cfg.Boundaries[explicitBoundary]
			if !ok {
				return nil
			}
			boundary = policy.Name
			allowL0 = policy.AllowL0
		} else {
			return nil
		}
	} else if explicitBoundary != "" {
		policy, ok := cfg.Boundaries[explicitBoundary]
		if !ok {
			return nil
		}
		boundary = policy.Name
		allowL0 = policy.AllowL0
	} else {
		return nil
	}

	if !allowL0 || boundary == "" {
		return nil
	}

	memDB := strings.TrimSpace(opts.MemoryDB)
	if memDB == "" {
		memDB = core.VaultPaths(opts.Vault).MemoryDB
	}
	mStore, err := memory.OpenReadOnly(ctx, memDB)
	if err != nil {
		return nil
	}
	defer mStore.Close()

	snap, err := mStore.BuildL0Snapshot(ctx, boundary, project, 8, 8, MaxL0MemoryChars, now)
	if err != nil || strings.TrimSpace(snap.RenderedText) == "" {
		return nil
	}
	return &snap
}

func trimLinesToBudget(lines []string, maxLines, maxChars int) []string {
	kept := make([]string, 0, min(len(lines), maxLines))
	used := 0
	for _, line := range lines {
		if len(kept) >= maxLines {
			break
		}
		lineRunes := utf8.RuneCountInString(line)
		sep := 0
		if len(kept) > 0 {
			sep = 1
		}
		if used+lineRunes+sep > maxChars {
			remaining := maxChars - used - sep
			if remaining >= 16 {
				r := []rune(line)
				trimmed := strings.TrimRight(string(r[:remaining-1]), " \t\n\r")
				kept = append(kept, trimmed+"…")
			}
			break
		}
		kept = append(kept, line)
		used += lineRunes + sep
	}
	return kept
}

// RunBrief generates the scrubbed SessionStart brief matching kg/mcp/brief.py::run.
func RunBrief(ctx context.Context, opts BriefOptions) string {
	vp := core.VaultPaths(opts.Vault)
	opts.Vault = vp.VaultRoot
	if strings.TrimSpace(opts.StateDB) == "" {
		opts.StateDB = vp.StateDB
	}
	if strings.TrimSpace(opts.MemoryDB) == "" {
		opts.MemoryDB = vp.MemoryDB
	}
	if strings.TrimSpace(opts.CWD) != "" {
		opts.CWD = cleanAbsPath(opts.CWD)
	}

	now := time.Now().Unix()
	if opts.Clock != nil {
		now = opts.Clock()
	}

	snap := loadL0Snapshot(ctx, opts, now)

	var statusLines []string
	project := ProjectForCWD(opts.Vault, opts.CWD)
	if fileExists(opts.StateDB) && project != "" {
		p := NewPlane(opts.Vault, opts.StateDB, opts.MemoryDB, opts.CWD, "")
		p.Clock = func() int64 { return now }
		maxLines := MaxBriefLines
		if snap != nil {
			maxLines = MaxL0StatusLines
		}
		statusLines = BuildProjectBrief(ctx, p, project, maxLines)
	} else if snap != nil {
		// Lightweight fallback when state.db is absent or unmapped: project page + live git status.
		projName := project
		if projName == "" {
			projName = snap.Project
		}
		var fallback []string
		if projName != "" {
			if page := MatchProjectPage(projName, ReadProjectPages(opts.Vault)); page != nil && page.State != "" {
				fallback = append(fallback, fmt.Sprintf("- 项目页：%s（%s）", page.State, page.Path))
			}
		}
		if opts.CWD != "" {
			if gs, ok := QuickGitStatus(ctx, opts.CWD); ok {
				branch := gs.Branch
				if branch == "" {
					branch = "detached"
				}
				if gs.Dirty() > 0 || gs.Ahead > 0 || gs.Behind > 0 {
					fallback = append(fallback, fmt.Sprintf(
						"- 仓库 %s（%s）：%d 处未提交，领先 %d、落后 %d",
						gs.Name, branch, gs.Dirty(), gs.Ahead, gs.Behind,
					))
				}
			}
		}
		if fileExists(opts.StateDB) {
			p := NewPlane(opts.Vault, opts.StateDB, opts.MemoryDB, opts.CWD, "")
			p.Clock = func() int64 { return now }
			for _, inc := range p.openBriefIncidents(ctx) {
				if inc.Severity == "critical" || inc.Severity == "warning" {
					fallback = append(fallback, fmt.Sprintf(
						"- 未关闭事故 #%d（%s）：%s，已 %d 分钟",
						inc.ID, inc.Severity, inc.Summary, inc.MinutesOpen,
					))
				}
			}
		}
		if len(fallback) > MaxL0StatusLines {
			fallback = fallback[:MaxL0StatusLines]
		}
		statusLines = fallback
	}

	scrubber := core.ScrubberFor(opts.Vault)

	if snap == nil {
		if len(statusLines) == 0 {
			return ""
		}
		return scrubber.Text(strings.Join(statusLines, "\n"))
	}

	var bodyLines []string
	for _, ln := range strings.Split(snap.RenderedText, "\n") {
		if strings.TrimSpace(ln) != "" {
			bodyLines = append(bodyLines, ln)
		}
	}
	if len(statusLines) > 0 {
		bodyLines = append(bodyLines, statusLines...)
	}

	innerLines := trimLinesToBudget(bodyLines, MaxL0BriefLines-2, MaxL0BriefChars-80)
	inner := strings.Join(innerLines, "\n")
	sum := sha256.Sum256([]byte(inner))
	digest := hex.EncodeToString(sum[:])[:8]
	wrapped := fmt.Sprintf("<kg-brief snapshot=%s boundary=%s>\n%s\n</kg-brief>", digest, snap.Boundary, inner)
	return scrubber.Text(wrapped)
}

// ParseHarnessCWD extracts the workspace cwd from a Claude/Codex/AGY SessionStart hook JSON payload.
func ParseHarnessCWD(harness string, r io.Reader) string {
	if r == nil {
		return ""
	}
	raw, err := io.ReadAll(io.LimitReader(r, 1<<20))
	if err != nil || len(raw) == 0 {
		return ""
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil || payload == nil {
		return ""
	}
	if harness == "agy" {
		if paths, ok := payload["workspacePaths"].([]any); ok {
			for _, item := range paths {
				if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
					return s
				}
			}
		}
		return ""
	}
	if cwd, ok := payload["cwd"].(string); ok && strings.TrimSpace(cwd) != "" {
		return cwd
	}
	return ""
}

// FormatHarnessBrief formats brief output according to the target harness SessionStart protocol.
func FormatHarnessBrief(harness, text string) (string, error) {
	switch harness {
	case "agy":
		var payload any = map[string]any{}
		if text != "" {
			payload = map[string]any{
				"injectSteps": []any{
					map[string]any{
						"systemMessage": map[string]any{
							"systemMessage": text,
						},
					},
				},
			}
		}
		raw, err := MarshalCompactJSON(payload)
		if err != nil {
			return "", err
		}
		return string(raw), nil
	case "claude", "codex":
		if text == "" {
			return "", nil
		}
		raw, err := MarshalCompactJSON(map[string]any{
			"hookSpecificOutput": map[string]any{
				"hookEventName":     "SessionStart",
				"additionalContext": text,
			},
		})
		if err != nil {
			return "", err
		}
		return string(raw), nil
	default:
		return text, nil
	}
}
