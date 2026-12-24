package plane

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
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

var (
	shanghaiTZ       = loadShanghaiTZ()
	entryIDRE        = regexp.MustCompile(`^ke-\d{8}-[a-z0-9][a-z0-9-]{1,80}$`)
	resultEntryRE    = regexp.MustCompile(`\[\[(ke-\d{8}-[^\]|#\s]+)`)
	retroIPv4RE      = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`)
	loopbackIPv4RE   = regexp.MustCompile(`\b127\.\d+\.\d+\.\d+\b`)
	retroHomePathRE  = regexp.MustCompile(`/(?:Users|home)/[^/\s"']+`)
	mermaidFlowRE    = regexp.MustCompile("(?ms)^```mermaid\\s*\\n.*?(?:flowchart|graph)\\b.*?^```")
	mdHeadingRE      = regexp.MustCompile(`(?m)^#{2,3}\s+(.+)$`)
	slugNonAlnumRE   = regexp.MustCompile(`[^a-z0-9]+`)
	requiredFMFields = []string{
		"id", "title", "type", "domain", "tags", "status", "scope", "source",
		"confidence", "created", "updated",
	}
	requiredRetroSections = []string{"现象", "根因", "修复"}
)

const RetroEventType = "incident.retro.ready"

func loadShanghaiTZ() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return time.FixedZone("CST", 8*3600)
	}
	return loc
}

// IncidentDir returns `<vault>/.kg/plane/incidents/<id>`.
func IncidentDir(vault string, incidentID int64) string {
	return filepath.Join(core.VaultPaths(vault).PlaneDir, "incidents", strconv.FormatInt(incidentID, 10))
}

// ScrubRetroText scrubs credentials, links, non-loopback IPv4 addresses, and home paths.
func ScrubRetroText(text string, scrubber *core.Scrubber) string {
	out := core.Redact(text)
	if scrubber != nil {
		out = scrubber.Text(out)
	}
	out = retroIPv4RE.ReplaceAllStringFunc(out, func(m string) string {
		if strings.HasPrefix(m, "127.") {
			return m
		}
		return "‹IP›"
	})
	return retroHomePathRE.ReplaceAllString(out, "~")
}

// ScrubRetroValue recursively scrubs strings and map keys in JSON-like data.
func ScrubRetroValue(v any, scrubber *core.Scrubber) any {
	switch x := v.(type) {
	case string:
		return ScrubRetroText(x, scrubber)
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[ScrubRetroText(k, scrubber)] = ScrubRetroValue(val, scrubber)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = ScrubRetroValue(item, scrubber)
		}
		return out
	case []string:
		out := make([]string, len(x))
		for i, item := range x {
			out[i] = ScrubRetroText(item, scrubber)
		}
		return out
	case []map[string]any:
		out := make([]map[string]any, len(x))
		for i, item := range x {
			out[i] = ScrubRetroValue(item, scrubber).(map[string]any)
		}
		return out
	default:
		return v
	}
}

func formatShanghaiISO(ts *int64) any {
	if ts == nil {
		return nil
	}
	return time.Unix(*ts, 0).In(shanghaiTZ).Format(time.RFC3339)
}

func formatShanghaiHM(ts *int64) string {
	if ts == nil {
		return "—"
	}
	return time.Unix(*ts, 0).In(shanghaiTZ).Format("01-02 15:04")
}

func scanIncidentRow(row interface{ Scan(dest ...any) error }) (*planeStore.Incident, error) {
	var (
		inc      planeStore.Incident
		closedAt sql.NullInt64
		evRaw    sql.NullString
		entryID  sql.NullString
	)
	if err := row.Scan(
		&inc.ID, &inc.ResourceID, &inc.Rule, &inc.OpenedAt, &closedAt,
		&inc.Severity, &inc.Summary, &evRaw, &entryID,
	); err != nil {
		return nil, err
	}
	if closedAt.Valid {
		v := closedAt.Int64
		inc.ClosedAt = &v
	}
	if evRaw.Valid && strings.TrimSpace(evRaw.String) != "" {
		m := map[string]any{}
		if err := json.Unmarshal([]byte(evRaw.String), &m); err == nil {
			inc.Evidence = m
		}
	}
	if entryID.Valid {
		v := entryID.String
		inc.EntryID = &v
	}
	return &inc, nil
}

// GetIncident fetches an incident by ID, returning (nil, nil) if absent.
func GetIncident(ctx context.Context, st *planeStore.Store, incidentID int64) (*planeStore.Incident, error) {
	row := st.DB().QueryRowContext(
		ctx,
		"SELECT id, resource_id, rule, opened_at, closed_at, severity, summary, evidence, entry_id FROM incident WHERE id = ?",
		incidentID,
	)
	inc, err := scanIncidentRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return inc, err
}

// ListSameKindIncidents returns earlier incidents of the same (resource_id, rule) within `days`.
func ListSameKindIncidents(ctx context.Context, st *planeStore.Store, inc planeStore.Incident, days int) ([]planeStore.Incident, error) {
	since := inc.OpenedAt - int64(days)*planeStore.Day
	rows, err := st.DB().QueryContext(
		ctx,
		`SELECT id, resource_id, rule, opened_at, closed_at, severity, summary, evidence, entry_id
		 FROM incident
		 WHERE resource_id = ? AND rule = ? AND id != ? AND opened_at < ? AND opened_at >= ?
		 ORDER BY opened_at DESC`,
		inc.ResourceID, inc.Rule, inc.ID, inc.OpenedAt, since,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []planeStore.Incident
	for rows.Next() {
		item, err := scanIncidentRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *item)
	}
	return out, rows.Err()
}

// ListOverlappingIncidents returns incidents overlapping [startTS, endTS).
func ListOverlappingIncidents(ctx context.Context, st *planeStore.Store, startTS, endTS int64) ([]planeStore.Incident, error) {
	rows, err := st.DB().QueryContext(
		ctx,
		`SELECT id, resource_id, rule, opened_at, closed_at, severity, summary, evidence, entry_id
		 FROM incident
		 WHERE opened_at < ? AND (closed_at IS NULL OR closed_at > ?)
		 ORDER BY opened_at ASC, id ASC`,
		endTS, startTS,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []planeStore.Incident
	for rows.Next() {
		item, err := scanIncidentRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *item)
	}
	return out, rows.Err()
}

// PreviousRetro returns the most recent earlier incident of the same kind that already has an entry_id.
func PreviousRetro(ctx context.Context, st *planeStore.Store, inc planeStore.Incident, days int) (*planeStore.Incident, error) {
	if days <= 0 {
		days = 365
	}
	earlier, err := ListSameKindIncidents(ctx, st, inc, days)
	if err != nil {
		return nil, err
	}
	for i := range earlier {
		if earlier[i].EntryID != nil && *earlier[i].EntryID != "" {
			return &earlier[i], nil
		}
	}
	return nil, nil
}

// ShouldRetro determines whether a closed incident warrants a retro note, returning the reason or "".
func ShouldRetro(ctx context.Context, st *planeStore.Store, inc planeStore.Incident, cfg HealConfig) (string, error) {
	if inc.ClosedAt == nil || (inc.EntryID != nil && *inc.EntryID != "") {
		return "", nil
	}
	if closedMap, ok := inc.Evidence["closed"].(map[string]any); ok {
		if mapString(closedMap, "reason") == "gone" {
			return "", nil
		}
	}
	length := *inc.ClosedAt - inc.OpenedAt
	earlier, err := ListSameKindIncidents(ctx, st, inc, cfg.RetroRepeatDays)
	if err != nil {
		return "", err
	}
	if len(earlier) > 0 {
		return fmt.Sprintf("同类第 %d 次", len(earlier)+1), nil
	}
	if length >= int64(cfg.RetroMinMinutes)*60 {
		return fmt.Sprintf("持续 %d 分钟", length/60), nil
	}
	return "", nil
}

// TimelineRuns folds consecutive signals with the same status into compact runs.
func TimelineRuns(signals []planeStore.Signal) []map[string]any {
	var out []map[string]any
	for _, s := range signals {
		reason := mapString(s.Detail, "reason")
		if reason == "" {
			reason = mapString(s.Detail, "fault")
		}
		ts := s.TS
		stamp := formatShanghaiISO(&ts)
		if len(out) > 0 && out[len(out)-1]["status"] == s.Status {
			last := out[len(out)-1]
			last["to"] = stamp
			last["count"] = last["count"].(int) + 1
			reasons := last["reasons"].([]string)
			if reason != "" && len(reasons) < 3 && !sliceContains(reasons, reason) {
				last["reasons"] = append(reasons, reason)
			}
			continue
		}
		var reasons []string
		if reason != "" {
			reasons = []string{reason}
		} else {
			reasons = []string{}
		}
		out = append(out, map[string]any{
			"from":    stamp,
			"to":      stamp,
			"status":  s.Status,
			"count":   1,
			"reasons": reasons,
		})
	}
	return out
}

// SuggestedEntryID builds `ke-YYYYMMDD-<rule-slug>-incident-<id>`.
func SuggestedEntryID(inc planeStore.Incident) string {
	day := time.Unix(inc.OpenedAt, 0).In(shanghaiTZ).Format("20060102")
	slug := strings.Trim(slugNonAlnumRE.ReplaceAllString(strings.ToLower(inc.Rule), "-"), "-")
	return fmt.Sprintf("ke-%s-%s-incident-%d", day, slug, inc.ID)
}

// BuildRetroInput constructs the scrubbed retro-input JSON document for an incident.
func BuildRetroInput(
	ctx context.Context,
	st *planeStore.Store,
	vault string,
	inc planeStore.Incident,
	cfg HealConfig,
	why string,
	notes []map[string]any,
) (map[string]any, error) {
	opened := inc.OpenedAt
	end := opened
	if inc.ClosedAt != nil {
		end = *inc.ClosedAt
	}
	evidence := nonNilMap(inc.Evidence)
	startedAt := opened
	if v, ok := mapInt64(evidence, "started_at"); ok && v > 0 {
		startedAt = v
	}
	since := startedAt - 30*60
	until := end + 10*60
	signals, err := st.ListSignals(ctx, inc.ResourceID, &since, &until, 0)
	if err != nil {
		return nil, err
	}
	res, err := st.GetResource(ctx, inc.ResourceID)
	if err != nil {
		return nil, err
	}
	attrs := map[string]any{}
	resMap := map[string]any{"id": nil, "kind": nil, "name": nil, "attrs": attrs}
	if res != nil {
		for _, k := range []string{"manager", "label", "group", "mode", "port", "about", "owner"} {
			if v, ok := res.Attrs[k]; ok {
				attrs[k] = v
			}
		}
		resMap = map[string]any{
			"id":    res.ID,
			"kind":  res.Kind,
			"name":  res.Name,
			"attrs": attrs,
		}
	}

	auditEntries := AuditForIncident(vault, inc.ID)
	actionsList := make([]map[string]any, 0, len(auditEntries))
	for _, e := range auditEntries {
		at := e.At
		actionsList = append(actionsList, map[string]any{
			"at":      formatShanghaiISO(&at),
			"action":  e.Action,
			"mode":    e.Mode,
			"result":  e.Result,
			"target":  e.Target,
			"detail":  e.Detail,
			"undo_of": e.UndoOf,
		})
	}

	sameKind, err := ListSameKindIncidents(ctx, st, inc, cfg.RetroRepeatDays)
	if err != nil {
		return nil, err
	}
	earlier := make([]map[string]any, 0, len(sameKind))
	for _, item := range sameKind {
		op := item.OpenedAt
		earlier = append(earlier, map[string]any{
			"id":        item.ID,
			"opened_at": formatShanghaiISO(&op),
			"closed_at": formatShanghaiISO(item.ClosedAt),
			"summary":   item.Summary,
			"entry_id":  item.EntryID,
		})
	}

	var durMin any
	if inc.ClosedAt != nil {
		durMin = float64(int64(float64(end-opened)/60.0*10+0.5)) / 10.0
	}
	var firstFailure any
	if v, ok := mapInt64(evidence, "started_at"); ok && v > 0 {
		firstFailure = formatShanghaiISO(&v)
	}
	if notes == nil {
		notes = []map[string]any{}
	}

	data := map[string]any{
		"incident": map[string]any{
			"id":               inc.ID,
			"rule":             inc.Rule,
			"severity":         inc.Severity,
			"resource":         inc.ResourceID,
			"summary":          inc.Summary,
			"opened_at":        formatShanghaiISO(&opened),
			"closed_at":        formatShanghaiISO(inc.ClosedAt),
			"duration_minutes": durMin,
			"first_failure_at": firstFailure,
		},
		"why_retro":     why,
		"resource":      resMap,
		"timeline":      TimelineRuns(signals),
		"evidence":      evidence,
		"actions":       actionsList,
		"notifications": notes,
		"earlier":       earlier,
	}

	scrubber := core.ScrubberFor(vault)
	scrubbed := ScrubRetroValue(data, scrubber).(map[string]any)

	entryID := SuggestedEntryID(inc)
	resultRel, err := filepath.Rel(vault, filepath.Join(IncidentDir(vault, inc.ID), "result.md"))
	if err != nil {
		resultRel = filepath.Join(".kg", "plane", "incidents", strconv.FormatInt(inc.ID, 10), "result.md")
	}
	scrubbed["write"] = map[string]any{
		"entry_id":    entryID,
		"entry_path":  "03-Debug/" + entryID + ".md",
		"result_path": filepath.ToSlash(resultRel),
	}
	return scrubbed, nil
}

// WriteRetroInput atomically writes `<vault>/.kg/plane/incidents/<id>/retro-input.json`.
func WriteRetroInput(vault string, incidentID int64, data map[string]any) (string, error) {
	dir := IncidentDir(vault, incidentID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	target := filepath.Join(dir, "retro-input.json")
	if err := writeJSONAtomic(target, data); err != nil {
		return "", err
	}
	return target, nil
}

// RetroEvent creates the `incident.retro.ready` autoloop event for a written retro-input file.
func RetroEvent(inc planeStore.Incident, filePath, vault string) AutoloopEvent {
	rel, err := filepath.Rel(vault, filePath)
	if err != nil {
		rel = filePath
	}
	return AutoloopEvent{
		ID:      fmt.Sprintf("plane-retro-%d", inc.ID),
		Type:    RetroEventType,
		Subject: fmt.Sprintf("incident:%d", inc.ID),
		Summary: fmt.Sprintf("事故 #%d 待写复盘：%s", inc.ID, inc.ResourceID),
		Detail:  filepath.ToSlash(rel),
	}
}

// ValidateRetroEntry checks frontmatter, required debug sections, Mermaid diagram,
// and IPv4 redaction on a retro markdown note. Returns empty slice when valid.
func ValidateRetroEntry(text string) []string {
	doc, err := core.ParseDocument([]byte(text))
	if err != nil {
		return []string{fmt.Sprintf("frontmatter 解析不了：%v", err)}
	}
	if !doc.HasFrontmatter || len(doc.Meta.Raw) == 0 {
		return []string{"没有 frontmatter"}
	}
	meta := doc.Meta.Raw
	var problems []string
	for _, field := range requiredFMFields {
		val, exists := meta[field]
		if !exists || isEmptyMetaValue(val) {
			problems = append(problems, "缺 "+field)
		}
	}
	if idStr, ok := meta["id"].(string); ok && idStr != "" && !entryIDRE.MatchString(idStr) {
		problems = append(problems, fmt.Sprintf("id %s 不是 ke-YYYYMMDD-短名", idStr))
	}
	if typ, ok := meta["type"]; ok && typ != nil && fmt.Sprint(typ) != "debug" {
		problems = append(problems, fmt.Sprintf("type 应该是 debug，不是 %v", typ))
	}
	for _, name := range []string{"domain", "tags"} {
		if val, exists := meta[name]; exists && val != nil {
			if _, isSlice := val.([]any); !isSlice {
				problems = append(problems, name+" 应该是列表")
			}
		}
	}
	if _, hasOld := meta["related_topics"]; hasOld {
		problems = append(problems, "用 related，不要写 related_topics")
	}
	if src, exists := meta["source"]; exists && src != nil {
		srcMap, ok := src.(map[string]any)
		if !ok {
			problems = append(problems, "source 应该是对象")
		} else {
			for _, name := range []string{"type", "date", "context"} {
				if isEmptyMetaValue(srcMap[name]) {
					problems = append(problems, "缺 source."+name)
				}
			}
			if isEmptyMetaValue(srcMap["incident"]) {
				problems = append(problems, "缺 source.incident（事故编号）")
			}
		}
	}
	if conf, exists := meta["confidence"]; exists && conf != nil {
		v, ok := toFloatStrict(conf)
		if !ok || v < 0 || v > 1 {
			problems = append(problems, "confidence 要在 0 到 1 之间")
		}
	}
	if !mermaidFlowRE.MatchString(doc.Body) {
		problems = append(problems, "没有 mermaid 因果图（```mermaid flowchart）")
	}
	matches := mdHeadingRE.FindAllStringSubmatch(doc.Body, -1)
	headingParts := make([]string, 0, len(matches))
	for _, m := range matches {
		headingParts = append(headingParts, m[1])
	}
	headings := strings.Join(headingParts, " ")
	for _, section := range requiredRetroSections {
		if !strings.Contains(headings, section) {
			problems = append(problems, fmt.Sprintf("缺「%s」一节", section))
		}
	}
	stripped := loopbackIPv4RE.ReplaceAllString(text, "")
	if retroIPv4RE.MatchString(stripped) {
		problems = append(problems, "正文里有 IP 地址，要脱敏")
	}
	return problems
}

func isEmptyMetaValue(v any) bool {
	if v == nil {
		return true
	}
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x) == ""
	case []any:
		return len(x) == 0
	case []string:
		return len(x) == 0
	case map[string]any:
		return len(x) == 0
	default:
		return false
	}
}

func toFloatStrict(v any) (float64, bool) {
	switch x := v.(type) {
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case float64:
		return x, true
	case float32:
		return float64(x), true
	default:
		return 0, false
	}
}

// FindEntry looks up `<vault>/03-Debug/<entry_id>.md` or `<vault>/*/<entry_id>.md`.
func FindEntry(vault, entryID string) string {
	direct := filepath.Join(vault, "03-Debug", entryID+".md")
	if info, err := os.Stat(direct); err == nil && !info.IsDir() {
		return direct
	}
	matches, err := filepath.Glob(filepath.Join(vault, "*", entryID+".md"))
	if err != nil || len(matches) == 0 {
		return ""
	}
	sort.Strings(matches)
	for _, m := range matches {
		if info, sErr := os.Stat(m); sErr == nil && !info.IsDir() {
			return m
		}
	}
	return ""
}

// EntryRef formats `[[entry_id]]（relative/path.md）` for notification cards.
func EntryRef(vault, entryID string) string {
	found := FindEntry(vault, entryID)
	where := "03-Debug/" + entryID + ".md"
	if found != "" {
		if rel, err := filepath.Rel(vault, found); err == nil {
			where = filepath.ToSlash(rel)
		}
	}
	return fmt.Sprintf("[[%s]]（%s）", entryID, where)
}

// LinkEntry writes entry_id back to incident.entry_id in state.db without touching retro files.
func LinkEntry(ctx context.Context, st *planeStore.Store, incidentID int64, entryID string) error {
	if !entryIDRE.MatchString(entryID) {
		return fmt.Errorf("条目 id %s 不是 ke-YYYYMMDD-短名", entryID)
	}
	return core.WithImmediateTx(ctx, st.DB(), func(ctx context.Context, conn *sql.Conn) error {
		var exists int64
		err := conn.QueryRowContext(ctx, "SELECT id FROM incident WHERE id = ?", incidentID).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("没有事故 #%d", incidentID)
		}
		if err != nil {
			return err
		}
		_, err = conn.ExecContext(ctx, "UPDATE incident SET entry_id = ? WHERE id = ?", entryID, incidentID)
		return err
	})
}

// LinkIncidentResult describes the result of `kg plane incident link`.
type LinkIncidentResult struct {
	OK       bool     `json:"ok"`
	Linked   []string `json:"linked,omitempty"`
	Problems []string `json:"problems,omitempty"`
	Head     string   `json:"head"`
	Output   string   `json:"output"`
}

// LinkSingleIncident validates and links one incident to a retro entry.
func LinkSingleIncident(ctx context.Context, vault string, incidentID int64, entryID string, force bool) (LinkIncidentResult, error) {
	entryPath := FindEntry(vault, entryID)
	if entryPath == "" && !force {
		msg := fmt.Sprintf("知识库里找不到条目 %s（先写条目，或加 --force）", entryID)
		return LinkIncidentResult{OK: false, Problems: []string{msg}, Head: msg, Output: msg}, nil
	}
	if entryPath != "" && !force {
		raw, err := os.ReadFile(entryPath)
		if err != nil {
			return LinkIncidentResult{}, err
		}
		if problems := ValidateRetroEntry(string(raw)); len(problems) > 0 {
			msg := "条目没通过格式校验：" + strings.Join(problems, "；")
			return LinkIncidentResult{OK: false, Problems: problems, Head: msg, Output: msg}, nil
		}
	}
	st, err := planeStore.Open(ctx, core.VaultPaths(vault).StateDB)
	if err != nil {
		return LinkIncidentResult{}, err
	}
	defer st.Close()

	inc, err := GetIncident(ctx, st, incidentID)
	if err != nil {
		return LinkIncidentResult{}, err
	}
	if inc == nil {
		msg := fmt.Sprintf("没有事故 #%d", incidentID)
		return LinkIncidentResult{OK: false, Problems: []string{msg}, Head: msg, Output: msg}, nil
	}
	if err := LinkEntry(ctx, st, incidentID, entryID); err != nil {
		msg := err.Error()
		return LinkIncidentResult{OK: false, Problems: []string{msg}, Head: msg, Output: msg}, nil
	}
	msg := fmt.Sprintf("事故 #%d → %s", incidentID, entryID)
	return LinkIncidentResult{OK: true, Linked: []string{fmt.Sprintf("#%d → %s", incidentID, entryID)}, Head: msg, Output: msg}, nil
}

// LinkPendingIncidents links finished retro notes (from `.kg/plane/incidents/<id>/result.md`
// or matching unlinked `03-Debug/ke-*-incident-<id>.md` notes when no result.md exists)
// back to their incidents in state.db without ever rewriting existing retro files.
func LinkPendingIncidents(ctx context.Context, vault string, autoloop bool) (LinkIncidentResult, error) {
	root := filepath.Dir(IncidentDir(vault, 0))
	st, err := planeStore.Open(ctx, core.VaultPaths(vault).StateDB)
	if err != nil {
		return LinkIncidentResult{}, err
	}
	defer st.Close()

	var (
		linked   []string
		problems []string
		seenIDs  = map[int64]bool{}
	)

	// 1. Primary path: `.kg/plane/incidents/<id>/result.md` (100% parity with Python kg-retro contract).
	if dirEntries, err := os.ReadDir(root); err == nil {
		var ids []int64
		for _, de := range dirEntries {
			if !de.IsDir() {
				continue
			}
			id, parseErr := strconv.ParseInt(de.Name(), 10, 64)
			if parseErr != nil || id < 0 {
				continue
			}
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

		for _, iid := range ids {
			resultFile := filepath.Join(root, strconv.FormatInt(iid, 10), "result.md")
			info, statErr := os.Stat(resultFile)
			if statErr != nil || info.IsDir() {
				continue
			}
			inc, err := GetIncident(ctx, st, iid)
			if err != nil {
				return LinkIncidentResult{}, err
			}
			if inc == nil || (inc.EntryID != nil && *inc.EntryID != "") {
				continue
			}
			seenIDs[iid] = true
			rawResult, err := os.ReadFile(resultFile)
			if err != nil {
				problems = append(problems, fmt.Sprintf("事故 #%d 的 result.md 读不了：%v", iid, err))
				continue
			}
			m := resultEntryRE.FindStringSubmatch(string(rawResult))
			if len(m) < 2 {
				problems = append(problems, fmt.Sprintf("事故 #%d 的 result.md 里没有 [[条目 id]]", iid))
				continue
			}
			entryID := m[1]
			entryPath := FindEntry(vault, entryID)
			if entryPath == "" {
				problems = append(problems, fmt.Sprintf("事故 #%d 的复盘条目 %s 在知识库里找不到", iid, entryID))
				continue
			}
			entryRaw, err := os.ReadFile(entryPath)
			if err != nil {
				problems = append(problems, fmt.Sprintf("事故 #%d 的复盘条目 %s 读不了", iid, entryID))
				continue
			}
			if errs := ValidateRetroEntry(string(entryRaw)); len(errs) > 0 {
				problems = append(problems, fmt.Sprintf("事故 #%d 的复盘条目 %s 没通过格式校验：%s", iid, entryID, strings.Join(errs, "；")))
				continue
			}
			if err := LinkEntry(ctx, st, iid, entryID); err != nil {
				problems = append(problems, fmt.Sprintf("事故 #%d 挂回失败：%v", iid, err))
				continue
			}
			linked = append(linked, fmt.Sprintf("#%d → %s", iid, entryID))
		}
	}

	// 2. Fallback: match unlinked incidents directly against existing valid 03-Debug/ notes
	// whose frontmatter `source.incident` matches the incident ID (never rewrites any note).
	debugDir := filepath.Join(vault, "03-Debug")
	if mdFiles, err := filepath.Glob(filepath.Join(debugDir, "ke-*.md")); err == nil && len(mdFiles) > 0 {
		sort.Strings(mdFiles)
		byIncident := map[int64]string{}
		for _, path := range mdFiles {
			raw, rErr := os.ReadFile(path)
			if rErr != nil {
				continue
			}
			doc, pErr := core.ParseDocument(raw)
			if pErr != nil || !doc.HasFrontmatter {
				continue
			}
			srcMap, ok := doc.Meta.Raw["source"].(map[string]any)
			if !ok {
				continue
			}
			incNum, ok := mapInt64(srcMap, "incident")
			if !ok || incNum <= 0 || seenIDs[incNum] {
				continue
			}
			entryID := doc.Meta.ID
			if entryID == "" {
				entryID = strings.TrimSuffix(filepath.Base(path), ".md")
			}
			if !entryIDRE.MatchString(entryID) {
				continue
			}
			if errs := ValidateRetroEntry(string(raw)); len(errs) > 0 {
				continue
			}
			if _, exists := byIncident[incNum]; !exists {
				byIncident[incNum] = entryID
			}
		}
		var fallbackIDs []int64
		for id := range byIncident {
			fallbackIDs = append(fallbackIDs, id)
		}
		sort.Slice(fallbackIDs, func(i, j int) bool { return fallbackIDs[i] < fallbackIDs[j] })
		for _, iid := range fallbackIDs {
			inc, err := GetIncident(ctx, st, iid)
			if err != nil || inc == nil || (inc.EntryID != nil && *inc.EntryID != "") {
				continue
			}
			entryID := byIncident[iid]
			if err := LinkEntry(ctx, st, iid, entryID); err == nil {
				linked = append(linked, fmt.Sprintf("#%d → %s", iid, entryID))
			}
		}
	}

	var head string
	switch {
	case len(problems) > 0:
		head = "待你处理：" + strings.Join(problems, "；")
	case len(linked) > 0:
		head = "复盘挂回事故：" + strings.Join(linked, "、")
	default:
		head = "没事可做：没有等着挂回事故的复盘"
	}

	output := head
	if autoloop && len(problems) > 0 {
		text := strings.Join(problems, "；")
		runes := []rune(text)
		if len(runes) > 300 {
			text = string(runes[:300])
		}
		receipt, err := FormatAutoloopReceipt(map[string]any{
			"notice": []map[string]any{
				{"title": "有复盘没能挂回事故", "text": text},
			},
		})
		if err != nil {
			return LinkIncidentResult{}, err
		}
		output = head + "\n" + receipt
	}

	return LinkIncidentResult{
		OK:       len(problems) == 0,
		Linked:   linked,
		Problems: problems,
		Head:     head,
		Output:   output,
	}, nil
}

func sliceContains(items []string, target string) bool {
	for _, s := range items {
		if s == target {
			return true
		}
	}
	return false
}

func writeJSONAtomic(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", " ")
	if err := enc.Encode(v); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
	if err := os.WriteFile(tmp, buf.Bytes(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
