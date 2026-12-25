package ops

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	"github.com/Zzhihon/knowledge-graph/go/internal/retrieval"
	"github.com/Zzhihon/knowledge-graph/go/internal/store/plane"
)

const (
	defaultRadarDays     = 7
	freshnessWindowDays  = 90
	strongDomainMinScore = 0.7
	weakDomainMaxScore   = 0.4
)

// RadarOptions configures weekly vault & control-plane radar reporting.
type RadarOptions struct {
	Days     int
	DryRun   bool
	Notify   bool
	Now      func() time.Time
	NotifyFn NotifyFunc
	LogPath  string
}

// RadarEntry represents an entry created or updated within the radar window.
type RadarEntry struct {
	ID         string   `json:"id"`
	Title      string   `json:"title"`
	Type       string   `json:"type"`
	Domains    []string `json:"domains"`
	Path       string   `json:"path"`
	Date       string   `json:"date"`
	DateSource string   `json:"date_source"`
	Action     string   `json:"action"` // "created" | "updated"
}

// DomainStrength holds per-domain strength metrics matching agents/radar.py
// (fixing the legacy `count` vs `total_entries` key mismatch bug).
type DomainStrength struct {
	Key           string  `json:"key"`
	Label         string  `json:"label"`
	Icon          string  `json:"icon,omitempty"`
	TotalEntries  int     `json:"total_entries"`
	RecentEntries int     `json:"recent_entries"`
	Coverage      float64 `json:"coverage"`
	DepthScore    float64 `json:"depth_score"`
	Freshness     float64 `json:"freshness"`
	AvgConfidence float64 `json:"avg_confidence"`
	Overall       float64 `json:"overall"`
}

// ProjectActivityItem tracks recent activity for one `07-Projects/*.md` page.
type ProjectActivityItem struct {
	ID             string `json:"id"`
	Title          string `json:"title"`
	Path           string `json:"path"`
	Status         string `json:"status"`
	LastDate       string `json:"last_date"`
	DateSource     string `json:"date_source"`
	ActiveInWindow bool   `json:"active_in_window"`
}

// PlaneWeeklyHealth summarizes read-only control plane state over the window.
type PlaneWeeklyHealth struct {
	Available             bool           `json:"available"`
	TotalResources        int            `json:"total_resources"`
	ResourcesByStatus     map[string]int `json:"resources_by_status"`
	OpenIncidents         int            `json:"open_incidents"`
	CriticalOpen          int            `json:"critical_open"`
	WindowOpenedIncidents int            `json:"window_opened_incidents"`
	WindowClosedIncidents int            `json:"window_closed_incidents"`
}

// RadarReport bundles weekly vault growth, domain strengths, project activity, and plane health.
type RadarReport struct {
	WindowDays         int                   `json:"window_days"`
	SinceDate          string                `json:"since_date"`
	UntilDate          string                `json:"until_date"`
	TotalEntries       int                   `json:"total_entries"`
	NewEntries         int                   `json:"new_entries"`
	UpdatedEntries     int                   `json:"updated_entries"`
	RecentItems        []RadarEntry          `json:"recent_items"`
	RecentByDomain     []DomainCount         `json:"recent_by_domain"`
	DomainDistribution []DomainStrength      `json:"domain_distribution"`
	StrongDomains      []string              `json:"strong_domains"`
	WeakDomains        []string              `json:"weak_domains"`
	TotalProjects      int                   `json:"total_projects"`
	ActiveProjects     int                   `json:"active_projects"`
	ProjectActivity    []ProjectActivityItem `json:"project_activity"`
	PlaneHealth        PlaneWeeklyHealth     `json:"plane_health"`
	Summary            string                `json:"summary"`
	DryRun             bool                  `json:"dry_run"`
	Notified           bool                  `json:"notified"`
	NotifyError        string                `json:"notify_error,omitempty"`
}

type scannedEntry struct {
	id         string
	title      string
	typ        string
	path       string
	status     string
	domains    []string
	tags       []string
	subDomain  string
	depth      string
	confidence float64
	created    time.Time
	hasCreated bool
	updated    time.Time
	hasUpdated bool
	mtimeDay   time.Time
	mtime      time.Time
}

// RunRadar scans the real vault (frontmatter dates + mtimes) and read-only plane state.db
// to build a weekly activity & domain strength radar report.
func RunRadar(ctx context.Context, vaultRoot string, opts RadarOptions) (*RadarReport, error) {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	tz := shanghaiLocation()
	nowLocal := nowFn().In(tz)
	todayUTC := time.Date(nowLocal.Year(), nowLocal.Month(), nowLocal.Day(), 0, 0, 0, 0, time.UTC)

	days := opts.Days
	if days <= 0 {
		days = defaultRadarDays
	}
	sinceUTC := todayUTC.AddDate(0, 0, -(days - 1))
	freshCutoffUTC := todayUTC.AddDate(0, 0, -freshnessWindowDays)

	cfg, _ := core.LoadProjectConfig(vaultRoot)

	files := retrieval.IterEntryFiles(vaultRoot)
	entries := make([]scannedEntry, 0, len(files))

	recentItems := make([]RadarEntry, 0)
	recentDomainCounts := make(map[string]int)
	projectItems := make([]ProjectActivityItem, 0)
	newCount := 0
	updatedCount := 0

	for _, fullPath := range files {
		fi, statErr := os.Stat(fullPath)
		if statErr != nil {
			continue
		}
		doc, parseErr := core.ParseFile(fullPath)
		if parseErr != nil {
			continue
		}
		fm := doc.Meta
		rel, err := filepath.Rel(vaultRoot, fullPath)
		if err != nil {
			rel = fullPath
		}
		relPosix := filepath.ToSlash(rel)
		stem := strings.TrimSuffix(filepath.Base(fullPath), filepath.Ext(fullPath))

		id := strings.TrimSpace(fm.ID)
		if id == "" {
			id = stem
		}
		title := strings.TrimSpace(fm.Title)
		if title == "" {
			title = id
		}

		created, hasCreated := parseDateLoose(fm.Created)
		if !hasCreated {
			created, hasCreated = parseDateLoose(fm.Source.Date)
		}
		updated, hasUpdated := parseDateLoose(fm.Updated)

		mtimeLocal := fi.ModTime().In(tz)
		mtimeDay := time.Date(mtimeLocal.Year(), mtimeLocal.Month(), mtimeLocal.Day(), 0, 0, 0, 0, time.UTC)

		subDom, _ := fm.Raw["sub_domain"].(string)
		depth, _ := fm.Raw["depth"].(string)
		conf := 0.5
		if fm.Confidence != nil {
			conf = *fm.Confidence
		}

		se := scannedEntry{
			id:         id,
			title:      title,
			typ:        fm.Type,
			path:       relPosix,
			status:     fm.Status,
			domains:    append([]string{}, fm.Domain...),
			tags:       append([]string{}, fm.Tags...),
			subDomain:  strings.TrimSpace(subDom),
			depth:      strings.TrimSpace(depth),
			confidence: conf,
			created:    created,
			hasCreated: hasCreated,
			updated:    updated,
			hasUpdated: hasUpdated,
			mtimeDay:   mtimeDay,
			mtime:      fi.ModTime(),
		}
		entries = append(entries, se)

		// Determine if created or updated within [sinceUTC, todayUTC].
		// Explicit frontmatter dates take precedence over filesystem mtime (which can
		// be touched by git checkout/sync); mtime is used as fallback when dates are absent.
		action := ""
		activityDate := time.Time{}
		dateSource := ""
		if hasCreated && !created.Before(sinceUTC) {
			action = "created"
			activityDate = created
			dateSource = "created"
			newCount++
		} else if hasUpdated && !updated.Before(sinceUTC) {
			action = "updated"
			activityDate = updated
			dateSource = "updated"
			updatedCount++
		} else if !hasCreated && !hasUpdated && !mtimeDay.Before(sinceUTC) {
			action = "updated"
			activityDate = mtimeDay
			dateSource = "mtime"
			updatedCount++
		}

		if action != "" {
			recentItems = append(recentItems, RadarEntry{
				ID:         id,
				Title:      title,
				Type:       fm.Type,
				Domains:    se.domains,
				Path:       relPosix,
				Date:       activityDate.Format("2006-01-02"),
				DateSource: dateSource,
				Action:     action,
			})
			if len(se.domains) == 0 {
				recentDomainCounts["uncategorized"]++
			} else {
				for _, d := range se.domains {
					recentDomainCounts[d]++
				}
			}
		}

		// Project page activity (`07-Projects/`).
		if strings.HasPrefix(relPosix, "07-Projects/") {
			projDate := mtimeDay
			projSrc := "mtime"
			if hasUpdated {
				projDate = updated
				projSrc = "updated"
			} else if hasCreated {
				projDate = created
				projSrc = "created"
			}
			projectItems = append(projectItems, ProjectActivityItem{
				ID:             id,
				Title:          title,
				Path:           relPosix,
				Status:         fm.Status,
				LastDate:       projDate.Format("2006-01-02"),
				DateSource:     projSrc,
				ActiveInWindow: !projDate.Before(sinceUTC),
			})
		}
	}

	sort.Slice(recentItems, func(i, j int) bool {
		if recentItems[i].Date != recentItems[j].Date {
			return recentItems[i].Date > recentItems[j].Date
		}
		return recentItems[i].ID < recentItems[j].ID
	})

	sort.Slice(projectItems, func(i, j int) bool {
		if projectItems[i].ActiveInWindow != projectItems[j].ActiveInWindow {
			return projectItems[i].ActiveInWindow
		}
		if projectItems[i].LastDate != projectItems[j].LastDate {
			return projectItems[i].LastDate > projectItems[j].LastDate
		}
		return projectItems[i].ID < projectItems[j].ID
	})
	activeProjects := 0
	for _, p := range projectItems {
		if p.ActiveInWindow {
			activeProjects++
		}
	}

	// Build domain strength & distribution across configured + discovered domains.
	domainKeys := make(map[string]struct{})
	if cfg != nil {
		for k := range cfg.Domains {
			domainKeys[k] = struct{}{}
		}
	}
	for _, e := range entries {
		for _, d := range e.domains {
			domainKeys[d] = struct{}{}
		}
	}

	domainStats := make([]DomainStrength, 0, len(domainKeys))
	strongDomains := make([]string, 0)
	weakDomains := make([]string, 0)

	for key := range domainKeys {
		var dc *core.DomainConfig
		if cfg != nil {
			if found, ok := cfg.Domains[key]; ok {
				copyDC := found
				dc = &copyDC
			}
		}
		ds := computeDomainStrength(key, dc, entries, freshCutoffUTC, recentDomainCounts[key])
		domainStats = append(domainStats, ds)
		if ds.TotalEntries > 0 && ds.Overall >= strongDomainMinScore {
			strongDomains = append(strongDomains, ds.Key)
		} else if ds.Overall < weakDomainMaxScore {
			weakDomains = append(weakDomains, ds.Key)
		}
	}
	sort.Slice(domainStats, func(i, j int) bool {
		if domainStats[i].TotalEntries != domainStats[j].TotalEntries {
			return domainStats[i].TotalEntries > domainStats[j].TotalEntries
		}
		return domainStats[i].Key < domainStats[j].Key
	})
	sort.Strings(strongDomains)
	sort.Strings(weakDomains)

	// Read-only plane weekly health from state.db (never creates DB if missing).
	planeHealth := collectPlaneWeeklyHealth(ctx, vaultRoot, nowFn().Unix()-int64(days)*86400)

	summary := buildRadarSummary(days, len(entries), newCount, updatedCount, activeProjects, len(projectItems), planeHealth, len(strongDomains), len(weakDomains))

	rep := &RadarReport{
		WindowDays:         days,
		SinceDate:          sinceUTC.Format("2006-01-02"),
		UntilDate:          todayUTC.Format("2006-01-02"),
		TotalEntries:       len(entries),
		NewEntries:         newCount,
		UpdatedEntries:     updatedCount,
		RecentItems:        recentItems,
		RecentByDomain:     sortDomainCounts(recentDomainCounts, 0),
		DomainDistribution: domainStats,
		StrongDomains:      strongDomains,
		WeakDomains:        weakDomains,
		TotalProjects:      len(projectItems),
		ActiveProjects:     activeProjects,
		ProjectActivity:    projectItems,
		PlaneHealth:        planeHealth,
		Summary:            summary,
		DryRun:             opts.DryRun,
	}

	if opts.Notify && !opts.DryRun {
		notifyFn := opts.NotifyFn
		if notifyFn == nil {
			notifyFn = SendDesktopNotification
		}
		if err := notifyFn(ctx, "Knowledge Graph 周报", summary); err != nil {
			rep.NotifyError = err.Error()
		} else {
			rep.Notified = true
		}
		logPath := opts.LogPath
		if logPath == "" {
			logPath = filepath.Join(vaultRoot, "scripts", ".radar.log")
		}
		_ = appendLogLine(logPath, fmt.Sprintf("[%s] %s", rep.UntilDate, summary))
	}

	return rep, nil
}

func computeDomainStrength(
	key string,
	dc *core.DomainConfig,
	all []scannedEntry,
	freshCutoff time.Time,
	recentCount int,
) DomainStrength {
	label := key
	icon := ""
	var subDomains []string
	if dc != nil {
		if dc.Label != "" {
			label = dc.Label
		}
		icon = dc.Icon
		subDomains = dc.SubDomains
	}

	var matched []scannedEntry
	for _, e := range all {
		for _, d := range e.domains {
			if strings.EqualFold(d, key) {
				matched = append(matched, e)
				break
			}
		}
	}
	total := len(matched)
	if total == 0 {
		return DomainStrength{
			Key:           key,
			Label:         label,
			Icon:          icon,
			RecentEntries: recentCount,
		}
	}

	// Coverage
	coverage := 1.0
	if len(subDomains) > 0 {
		covered := make(map[string]struct{})
		for _, e := range matched {
			subLower := strings.ToLower(e.subDomain)
			tagSet := make(map[string]struct{}, len(e.tags))
			for _, t := range e.tags {
				tagSet[strings.ToLower(t)] = struct{}{}
			}
			for _, sd := range subDomains {
				sdLower := strings.ToLower(sd)
				if subLower == sdLower {
					covered[sdLower] = struct{}{}
					continue
				}
				if _, ok := tagSet[sdLower]; ok {
					covered[sdLower] = struct{}{}
				}
			}
		}
		coverage = float64(len(covered)) / float64(len(subDomains))
	}

	// Depth
	depthSum := 0
	freshCount := 0
	confSum := 0.0
	for _, e := range matched {
		switch strings.ToLower(e.depth) {
		case "deep":
			depthSum += 3
		case "intermediate":
			depthSum += 2
		default:
			depthSum += 1
		}

		refDate := e.mtimeDay
		if e.hasUpdated {
			refDate = e.updated
		} else if e.hasCreated {
			refDate = e.created
		}
		if !refDate.Before(freshCutoff) {
			freshCount++
		}
		confSum += e.confidence
	}

	depthScore := float64(depthSum) / float64(total*3)
	freshness := float64(freshCount) / float64(total)
	avgConf := confSum / float64(total)
	overall := coverage*0.3 + depthScore*0.3 + freshness*0.2 + avgConf*0.2

	return DomainStrength{
		Key:           key,
		Label:         label,
		Icon:          icon,
		TotalEntries:  total,
		RecentEntries: recentCount,
		Coverage:      round4(coverage),
		DepthScore:    round4(depthScore),
		Freshness:     round4(freshness),
		AvgConfidence: round4(avgConf),
		Overall:       round4(overall),
	}
}

func collectPlaneWeeklyHealth(ctx context.Context, vaultRoot string, sinceTS int64) PlaneWeeklyHealth {
	out := PlaneWeeklyHealth{
		ResourcesByStatus: make(map[string]int),
	}
	statePath := core.VaultPaths(vaultRoot).StateDB
	fi, err := os.Stat(statePath)
	if err != nil || fi.IsDir() {
		return out
	}

	st, err := plane.OpenReadOnly(ctx, statePath)
	if err != nil {
		return out
	}
	defer st.Close()

	out.Available = true
	if resources, err := st.ListResources(ctx, plane.ResourceFilter{}); err == nil {
		out.TotalResources = len(resources)
		for _, r := range resources {
			status := "unknown"
			if r.Status != nil && *r.Status != "" {
				status = *r.Status
			}
			out.ResourcesByStatus[status]++
		}
	}
	if incidents, err := st.ListIncidents(ctx, plane.IncidentFilter{Limit: 500}); err == nil {
		for _, inc := range incidents {
			if inc.ClosedAt == nil {
				out.OpenIncidents++
				if strings.EqualFold(inc.Severity, "critical") {
					out.CriticalOpen++
				}
			}
			if inc.OpenedAt >= sinceTS {
				out.WindowOpenedIncidents++
			}
			if inc.ClosedAt != nil && *inc.ClosedAt >= sinceTS {
				out.WindowClosedIncidents++
			}
		}
	}
	return out
}

func buildRadarSummary(
	days, totalEntries, newCount, updatedCount, activeProjects, totalProjects int,
	planeHealth PlaneWeeklyHealth,
	strongCount, weakCount int,
) string {
	parts := []string{
		fmt.Sprintf("近%d天 新增 %d / 更新 %d（全库 %d 条）", days, newCount, updatedCount, totalEntries),
	}
	if totalProjects > 0 {
		parts = append(parts, fmt.Sprintf("活跃项目 %d/%d", activeProjects, totalProjects))
	}
	if strongCount > 0 || weakCount > 0 {
		parts = append(parts, fmt.Sprintf("%d 域强势, %d 域薄弱", strongCount, weakCount))
	}
	if planeHealth.Available {
		parts = append(parts, fmt.Sprintf("管控面未关闭事故 %d（本周新开 %d/关闭 %d）",
			planeHealth.OpenIncidents, planeHealth.WindowOpenedIncidents, planeHealth.WindowClosedIncidents))
	}
	return truncateRunes(strings.Join(parts, " | "), maxNotificationRunes)
}

func round4(v float64) float64 {
	return math.Round(v*10000) / 10000
}
