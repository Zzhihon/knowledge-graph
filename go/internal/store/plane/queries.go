package plane

import (
	"context"
	"math"
	"sort"
	"strings"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
)

// Query constants matching kg/plane/queries.py and kg/plane/progress.py.
const (
	DefaultPeriod     = int64(300)
	MinPeriod         = int64(60)
	StalePeriods      = int64(2)
	SessionsCollector = "sessions"
	SessionsPeriod    = int64(300)
	WaitingWindow     = 3 * Day
)

var stageOrder = map[string]int{
	"waiting": 0,
	"active":  1,
	"stalled": 2,
	"idle":    3,
	"done":    4,
}

var statusWords = map[string]string{
	"up":      "正常",
	"down":    "异常",
	"asleep":  "休眠",
	"unknown": "未知",
	"stale":   "过期",
}

// HealthGroup represents one overview health pill (egress / services).
type HealthGroup struct {
	ID           string   `json:"id"`
	Label        string   `json:"label"`
	Count        int      `json:"count"`
	Status       string   `json:"status"`
	Text         string   `json:"text"`
	Down         []string `json:"down,omitempty"`
	Availability *float64 `json:"availability"`
	Last         *int64   `json:"last"`
	Period       int64    `json:"period,omitempty"`
	Stale        bool     `json:"stale"`
	Reason       string   `json:"reason,omitempty"`
}

// ProjectsAttention highlights sessions/projects needing user attention.
type ProjectsAttention struct {
	Waiting      []Session `json:"waiting"`
	Stalled      []Project `json:"stalled"`
	WaitingOlder int       `json:"waiting_older"`
}

// ProjectsView matches kg/plane/queries.py::query_projects.
type ProjectsView struct {
	Items       []Project         `json:"items"`
	Count       int               `json:"count"`
	Attention   ProjectsAttention `json:"attention"`
	CollectedAt *int64            `json:"collected_at"`
	Stale       bool              `json:"stale"`
}

// SessionFilter filters QuerySessions results.
type SessionFilter struct {
	Project string
	State   string
	Limit   int
}

// SessionsView matches kg/plane/queries.py::query_sessions.
type SessionsView struct {
	Items       []Session `json:"items"`
	Count       int       `json:"count"`
	CollectedAt *int64    `json:"collected_at"`
	Stale       bool      `json:"stale"`
}

// ArtifactHit is a ranked artifact result from FindArtifacts.
type ArtifactHit struct {
	Artifact Artifact `json:"artifact"`
	Score    int      `json:"score"`
}

// Availability computes the share of `up` readings among `up`/`down`/`degraded`
// readings (ignoring `asleep`/`unknown`), weighting coalesced tips and hourly
// rollups by `max(s.Samples, 1)` and rounding to 4 decimal places.
// Exact parity with kg/plane/queries.py::availability.
func Availability(signals []Signal) *float64 {
	var up, total int
	for _, s := range signals {
		weight := s.Samples
		if weight <= 0 {
			weight = 1
		}
		switch s.Status {
		case "up":
			up += weight
			total += weight
		case "down", "degraded":
			total += weight
		}
	}
	if total == 0 {
		return nil
	}
	val := math.Round(float64(up)/float64(total)*10000) / 10000
	return &val
}

// ReportAvailability computes unrounded availability (`up`/`degraded` vs `down`)
// and total weighted samples in [startTS, endTS), matching kg/plane/heal/report.py::_availability.
func (s *Store) ReportAvailability(ctx context.Context, resourceID string, startTS, endTS int64) (*float64, int, error) {
	rows, err := s.db.QueryContext(
		ctx,
		"SELECT status, samples FROM signal WHERE resource_id = ? AND ts >= ? AND ts < ?",
		resourceID, startTS, endTS,
	)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var good, bad int
	for rows.Next() {
		var (
			status  string
			samples int
		)
		if err := rows.Scan(&status, &samples); err != nil {
			return nil, 0, err
		}
		n := samples
		if n <= 0 {
			n = 1
		}
		switch status {
		case "up", "degraded":
			good += n
		case "down":
			bad += n
		}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	total := good + bad
	if total == 0 {
		return nil, 0, nil
	}
	ratio := float64(good) / float64(total)
	return &ratio, total, nil
}

// GroupStatus folds resource statuses into a single pill status:
// any down/degraded -> "down"; all asleep -> "asleep"; any up -> "up"; else "unknown".
func GroupStatus(statuses []string) string {
	hasDown := false
	hasUp := false
	allAsleep := len(statuses) > 0
	for _, st := range statuses {
		if st == "" {
			st = "unknown"
		}
		if st == "down" || st == "degraded" {
			hasDown = true
		}
		if st == "up" {
			hasUp = true
		}
		if st != "asleep" {
			allAsleep = false
		}
	}
	if hasDown {
		return "down"
	}
	if allAsleep {
		return "asleep"
	}
	if hasUp {
		return "up"
	}
	return "unknown"
}

// InferPeriod computes the median positive gap between sorted distinct timestamps,
// clamped to at least MinPeriod.
func InferPeriod(timestamps []int64, defaultPeriod int64) int64 {
	if defaultPeriod <= 0 {
		defaultPeriod = DefaultPeriod
	}
	if len(timestamps) < 2 {
		return defaultPeriod
	}
	seen := make(map[int64]struct{}, len(timestamps))
	uniq := make([]int64, 0, len(timestamps))
	for _, t := range timestamps {
		if _, ok := seen[t]; !ok {
			seen[t] = struct{}{}
			uniq = append(uniq, t)
		}
	}
	sort.Slice(uniq, func(i, j int) bool { return uniq[i] < uniq[j] })
	var gaps []int64
	for i := 1; i < len(uniq); i++ {
		if d := uniq[i] - uniq[i-1]; d > 0 {
			gaps = append(gaps, d)
		}
	}
	if len(gaps) == 0 {
		return defaultPeriod
	}
	sort.Slice(gaps, func(i, j int) bool { return gaps[i] < gaps[j] })
	mid := len(gaps) / 2
	var med int64
	if len(gaps)%2 == 1 {
		med = gaps[mid]
	} else {
		med = (gaps[mid-1] + gaps[mid]) / 2
	}
	if med < MinPeriod {
		return MinPeriod
	}
	return med
}

// IsStale reports whether a collector has missed more than StalePeriods cycles.
func IsStale(last *int64, period, now int64) bool {
	if last == nil || *last <= 0 {
		return true
	}
	return now-*last > StalePeriods*period
}

// BuildHealthPill builds one overview health group pill from resources and their 24h signals.
func BuildHealthPill(id, label string, resources []Resource, signalsByID map[string][]Signal, now int64) HealthGroup {
	pill := HealthGroup{
		ID:    id,
		Label: label,
		Count: len(resources),
	}
	if len(resources) == 0 {
		pill.Status = "unknown"
		pill.Text = statusWords["unknown"]
		pill.Reason = "还没有采集数据"
		return pill
	}

	statuses := make([]string, 0, len(resources))
	var bad []string
	var flat []Signal
	var timestamps []int64
	var last int64

	for _, r := range resources {
		st := "unknown"
		if r.Status != nil && *r.Status != "" {
			st = *r.Status
		}
		statuses = append(statuses, st)
		if st == "down" || st == "degraded" {
			name := r.Name
			if name == "" {
				name = r.ID
			}
			if len(bad) < 5 {
				bad = append(bad, name)
			}
		}
		candidateLast := r.LastSeen
		if r.StatusTS != nil && *r.StatusTS > 0 {
			candidateLast = *r.StatusTS
		}
		if candidateLast > last {
			last = candidateLast
		}
		for _, sig := range signalsByID[r.ID] {
			flat = append(flat, sig)
			timestamps = append(timestamps, sig.TS)
		}
	}

	st := GroupStatus(statuses)
	period := InferPeriod(timestamps, DefaultPeriod)
	var lastPtr *int64
	if last > 0 {
		l := last
		lastPtr = &l
	}

	pill.Status = st
	pill.Text = statusWords[st]
	pill.Down = bad
	pill.Availability = Availability(flat)
	pill.Last = lastPtr
	pill.Period = period
	pill.Stale = IsStale(lastPtr, period, now)
	return pill
}

func matchesResourcePattern(rid string, patterns []string) bool {
	for _, p := range patterns {
		if rid == p || strings.HasPrefix(rid, p) {
			return true
		}
	}
	return false
}

// QueryHealth returns the egress and key local service health pills over the last 24 hours.
func (s *Store) QueryHealth(ctx context.Context, keyServicePatterns []string, now int64) ([]HealthGroup, error) {
	ts := nowOr(now)
	since := ts - Day

	egress, err := s.ListResources(ctx, ResourceFilter{Kind: "egress"})
	if err != nil {
		return nil, err
	}
	services, err := s.ListResources(ctx, ResourceFilter{Kind: "service"})
	if err != nil {
		return nil, err
	}
	if len(keyServicePatterns) > 0 {
		filtered := make([]Resource, 0, len(services))
		for _, r := range services {
			if matchesResourcePattern(r.ID, keyServicePatterns) {
				filtered = append(filtered, r)
			}
		}
		services = filtered
	}

	build := func(id, label string, res []Resource) (HealthGroup, error) {
		sigMap := make(map[string][]Signal, len(res))
		for _, r := range res {
			sigs, err := s.listHealthSignalsSince(ctx, r.ID, since)
			if err != nil {
				return HealthGroup{}, err
			}
			sigMap[r.ID] = sigs
		}
		return BuildHealthPill(id, label, res, sigMap, ts), nil
	}

	egressPill, err := build("egress", "出口", egress)
	if err != nil {
		return nil, err
	}
	svcPill, err := build("services", "本地服务", services)
	if err != nil {
		return nil, err
	}
	return []HealthGroup{egressPill, svcPill}, nil
}

// listHealthSignalsSince reads only the three columns (ts, status, samples) needed by
// BuildHealthPill, avoiding JSON unmarshaling of thousands of signal `detail` blobs.
func (s *Store) listHealthSignalsSince(ctx context.Context, resourceID string, since int64) ([]Signal, error) {
	rows, err := s.db.QueryContext(
		ctx,
		"SELECT ts, status, samples FROM signal WHERE resource_id = ? AND ts >= ? ORDER BY ts ASC, rowid ASC",
		resourceID, since,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Signal
	for rows.Next() {
		var sig Signal
		sig.ResourceID = resourceID
		if err := rows.Scan(&sig.TS, &sig.Status, &sig.Samples); err != nil {
			return nil, err
		}
		out = append(out, sig)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func projectFromResource(r Resource) Project {
	name := asStr(r.Attrs["name"])
	if name == "" {
		name = r.Name
	}
	dirty, _ := r.Attrs["dirty"].(bool)
	var openPRs *int
	if raw, ok := r.Attrs["open_prs"]; ok && raw != nil {
		n := asInt(raw)
		openPRs = &n
	}
	st := ""
	if r.Status != nil {
		st = *r.Status
	}
	return Project{
		ID:         r.ID,
		Name:       name,
		Stage:      asStr(r.Attrs["stage"]),
		StageLabel: asStr(r.Attrs["stage_label"]),
		Reason:     asStr(r.Attrs["reason"]),
		LastAction: asInt64(r.Attrs["last_action"]),
		LastSeen:   r.LastSeen,
		Dirty:      dirty,
		OpenPRs:    openPRs,
		Status:     st,
		Attrs:      r.Attrs,
	}
}

func sessionFromResource(r Resource) Session {
	st := ""
	if r.Status != nil {
		st = *r.Status
	}
	return Session{
		ID:            r.ID,
		Source:        asStr(r.Attrs["source"]),
		Project:       asStr(r.Attrs["project"]),
		State:         asStr(r.Attrs["state"]),
		Branch:        asStr(r.Attrs["branch"]),
		Started:       r.Attrs["started"],
		LastActive:    asInt64(r.Attrs["last_active"]),
		LastSeen:      r.LastSeen,
		Turns:         asInt(r.Attrs["turns"]),
		LastUser:      asStr(r.Attrs["last_user"]),
		LastAgent:     asStr(r.Attrs["last_agent"]),
		LastAgentTail: asStr(r.Attrs["last_agent_tail"]),
		WaitingReason: asStr(r.Attrs["waiting_reason"]),
		Resume:        asStr(r.Attrs["resume"]),
		Status:        st,
		Attrs:         r.Attrs,
	}
}

func artifactFromResource(r Resource) Artifact {
	title := asStr(r.Attrs["title"])
	if title == "" {
		title = r.Name
	}
	var updatedAt, expiresAt *int64
	if raw, ok := r.Attrs["updated_at"]; ok && raw != nil {
		v := asInt64(raw)
		if v > 0 {
			updatedAt = &v
		}
	}
	if raw, ok := r.Attrs["expires_at"]; ok && raw != nil {
		v := asInt64(raw)
		if v > 0 {
			expiresAt = &v
		}
	}
	sensitive, _ := r.Attrs["sensitive"].(bool)
	st := ""
	if r.Status != nil {
		st = *r.Status
	}
	return Artifact{
		ID:         r.ID,
		Title:      title,
		Origin:     asStr(r.Attrs["origin"]),
		Visibility: asStr(r.Attrs["visibility"]),
		URL:        asStr(r.Attrs["url"]),
		LocalFile:  asStr(r.Attrs["local_file"]),
		Project:    asStr(r.Attrs["project"]),
		UpdatedAt:  updatedAt,
		ExpiresAt:  expiresAt,
		FirstSeen:  r.FirstSeen,
		Status:     st,
		Sensitive:  sensitive,
		Attrs:      r.Attrs,
	}
}

func computeFreshness(lastSeens []int64, now int64) (*int64, bool) {
	var collected int64
	for _, ts := range lastSeens {
		if ts > collected {
			collected = ts
		}
	}
	if collected == 0 {
		return nil, true
	}
	c := collected
	stale := now-collected > 2*SessionsPeriod+60
	return &c, stale
}

// QueryProjects returns projects sorted by stage priority & recency, plus
// attention lists (waiting sessions within WAITING_WINDOW and stalled projects).
func (s *Store) QueryProjects(ctx context.Context, now int64) (*ProjectsView, error) {
	ts := nowOr(now)
	projRows, err := s.ListResources(ctx, ResourceFilter{Kind: "project", Source: SessionsCollector})
	if err != nil {
		return nil, err
	}
	sessRows, err := s.ListResources(ctx, ResourceFilter{Kind: "session", Source: SessionsCollector})
	if err != nil {
		return nil, err
	}

	projects := make([]Project, 0, len(projRows))
	lastSeens := make([]int64, 0, len(projRows)+len(sessRows))
	for _, r := range projRows {
		projects = append(projects, projectFromResource(r))
		lastSeens = append(lastSeens, r.LastSeen)
	}
	sessions := make([]Session, 0, len(sessRows))
	for _, r := range sessRows {
		sessions = append(sessions, sessionFromResource(r))
		lastSeens = append(lastSeens, r.LastSeen)
	}

	sort.SliceStable(projects, func(i, j int) bool {
		oi, okI := stageOrder[projects[i].Stage]
		if !okI {
			oi = 9
		}
		oj, okJ := stageOrder[projects[j].Stage]
		if !okJ {
			oj = 9
		}
		if oi != oj {
			return oi < oj
		}
		return projects[i].LastAction > projects[j].LastAction
	})

	var waiting []Session
	totalWaiting := 0
	for _, sess := range sessions {
		if sess.State == "waiting" {
			totalWaiting++
			if ts-sess.LastActive <= WaitingWindow {
				waiting = append(waiting, sess)
			}
		}
	}
	sort.SliceStable(waiting, func(i, j int) bool {
		return waiting[i].LastActive > waiting[j].LastActive
	})

	var stalled []Project
	for _, p := range projects {
		if p.Stage == "stalled" {
			stalled = append(stalled, p)
		}
	}

	collectedAt, stale := computeFreshness(lastSeens, ts)
	return &ProjectsView{
		Items: projects,
		Count: len(projects),
		Attention: ProjectsAttention{
			Waiting:      waiting,
			Stalled:      stalled,
			WaitingOlder: totalWaiting - len(waiting),
		},
		CollectedAt: collectedAt,
		Stale:       stale,
	}, nil
}

// QuerySessions returns sessions filtered by project/state, most recently active first.
func (s *Store) QuerySessions(ctx context.Context, filter SessionFilter, now int64) (*SessionsView, error) {
	ts := nowOr(now)
	rows, err := s.ListResources(ctx, ResourceFilter{Kind: "session", Source: SessionsCollector})
	if err != nil {
		return nil, err
	}
	lastSeens := make([]int64, 0, len(rows))
	var matched []Session
	for _, r := range rows {
		lastSeens = append(lastSeens, r.LastSeen)
		sess := sessionFromResource(r)
		if filter.Project != "" && sess.Project != filter.Project {
			continue
		}
		if filter.State != "" && sess.State != filter.State {
			continue
		}
		matched = append(matched, sess)
	}
	sort.SliceStable(matched, func(i, j int) bool {
		return matched[i].LastActive > matched[j].LastActive
	})
	total := len(matched)
	limit := filter.Limit
	if limit <= 0 {
		limit = 200
	}
	if len(matched) > limit {
		matched = matched[:limit]
	}
	collectedAt, stale := computeFreshness(lastSeens, ts)
	return &SessionsView{
		Items:       matched,
		Count:       total,
		CollectedAt: collectedAt,
		Stale:       stale,
	}, nil
}

// FindArtifacts searches `kind="artifact"` resources in state.db by tokenized
// query terms across name, title, origin, project, and url.
func (s *Store) FindArtifacts(ctx context.Context, query string, limit int) ([]ArtifactHit, error) {
	rows, err := s.ListResources(ctx, ResourceFilter{Kind: "artifact"})
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 10
	}
	phrase := strings.ToLower(strings.TrimSpace(query))
	terms := core.Tokenize(query)
	if len(terms) == 0 && phrase != "" {
		terms = strings.Fields(phrase)
	}
	if len(terms) == 0 {
		return nil, nil
	}

	var hits []ArtifactHit
	for _, r := range rows {
		art := artifactFromResource(r)
		head := strings.ToLower(strings.Join([]string{
			r.Name, art.Title, art.Origin, art.Project, art.URL,
		}, " "))
		score := 0
		for _, t := range terms {
			if strings.Contains(head, t) {
				score += 3
			}
		}
		if phrase != "" && strings.Contains(head, phrase) {
			score += 5
		}
		if score > 0 {
			hits = append(hits, ArtifactHit{Artifact: art, Score: score})
		}
	}

	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		ti := hits[i].Artifact.FirstSeen
		if hits[i].Artifact.UpdatedAt != nil {
			ti = *hits[i].Artifact.UpdatedAt
		}
		tj := hits[j].Artifact.FirstSeen
		if hits[j].Artifact.UpdatedAt != nil {
			tj = *hits[j].Artifact.UpdatedAt
		}
		return ti > tj
	})
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits, nil
}
