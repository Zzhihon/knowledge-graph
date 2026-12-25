package ops

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	"github.com/Zzhihon/knowledge-graph/go/internal/retrieval"
)

const (
	defaultRemindLimit       = 10
	defaultUnreviewedMaxDays = 7
	defaultRemindTopDomains  = 5
	maxNotificationRunes     = 220
)

var excludedRemindStatuses = map[string]struct{}{
	"superseded": {},
	"archived":   {},
	"completed":  {},
	"concluded":  {},
	"dropped":    {},
}

// RemindOptions controls vault spaced-repetition / confidence review scanning.
type RemindOptions struct {
	Limit               int
	ConfidenceThreshold float64
	UnreviewedDays      int
	DryRun              bool
	Notify              bool
	Now                 func() time.Time
	NotifyFn            NotifyFunc
	LogPath             string
}

// RemindItem describes one prioritized knowledge entry due for review.
type RemindItem struct {
	ID          string   `json:"id"`
	Title       string   `json:"title"`
	Path        string   `json:"path"`
	Type        string   `json:"type"`
	Domains     []string `json:"domains"`
	Status      string   `json:"status"`
	Confidence  *float64 `json:"confidence,omitempty"`
	ReviewDate  string   `json:"review_date,omitempty"`
	LastDate    string   `json:"last_date,omitempty"`
	OverdueDays int      `json:"overdue_days"`
	Reason      string   `json:"reason"`
	Priority    float64  `json:"priority"`
}

// RemindReport summarizes due entries, capping Items to Limit to prevent alert fatigue.
type RemindReport struct {
	Date         string        `json:"date"`
	TotalScanned int           `json:"total_scanned"`
	TotalDue     int           `json:"total_due"`
	Limit        int           `json:"limit"`
	Items        []RemindItem  `json:"items"`
	TopDomains   []DomainCount `json:"top_domains"`
	Summary      string        `json:"summary"`
	DryRun       bool          `json:"dry_run"`
	Notified     bool          `json:"notified"`
	NotifyError  string        `json:"notify_error,omitempty"`
}

// RunRemind scans vault entries due for review, prioritizes the top N most urgent items,
// and optionally emits a bounded macOS desktop notification.
func RunRemind(ctx context.Context, vaultRoot string, opts RemindOptions) (*RemindReport, error) {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	nowLocal := nowFn().In(shanghaiLocation())
	todayUTC := time.Date(nowLocal.Year(), nowLocal.Month(), nowLocal.Day(), 0, 0, 0, 0, time.UTC)

	limit := opts.Limit
	if limit <= 0 {
		limit = defaultRemindLimit
	}
	unreviewedDays := opts.UnreviewedDays
	if unreviewedDays <= 0 {
		unreviewedDays = defaultUnreviewedMaxDays
	}

	confThreshold := opts.ConfidenceThreshold
	if confThreshold <= 0 {
		confThreshold = 0.7
		if cfg, err := core.LoadProjectConfig(vaultRoot); err == nil && cfg.Agent.ConfidenceThreshold > 0 {
			confThreshold = cfg.Agent.ConfidenceThreshold
		}
	}

	files := retrieval.IterEntryFiles(vaultRoot)
	dueAll := make([]RemindItem, 0)
	domainCounts := make(map[string]int)

	for _, fullPath := range files {
		doc, err := core.ParseFile(fullPath)
		if err != nil {
			continue
		}
		fm := doc.Meta
		if _, excluded := excludedRemindStatuses[strings.ToLower(strings.TrimSpace(fm.Status))]; excluded {
			continue
		}

		reviewDate, hasReview := parseDateLoose(fm.Raw["review_date"])
		createdDate, hasCreated := parseDateLoose(fm.Created)
		updatedDate, hasUpdated := parseDateLoose(fm.Updated)
		if !hasCreated {
			createdDate, hasCreated = parseDateLoose(fm.Source.Date)
		}

		lastDate := updatedDate
		hasLast := hasUpdated
		if !hasLast && hasCreated {
			lastDate = createdDate
			hasLast = true
		}

		var (
			reasons     []string
			overdueDays int
			priority    float64
		)

		// 1. Explicit spaced-repetition review_date <= today (highest urgency).
		if hasReview && !reviewDate.After(todayUTC) {
			days := int(todayUTC.Sub(reviewDate).Hours() / 24)
			if days < 0 {
				days = 0
			}
			overdueDays = days
			reasons = append(reasons, "review_date_overdue")
			priority += 1000.0 + math.Min(float64(days), 365.0)
		}

		// 2. Low-confidence entry below configured threshold.
		if fm.Confidence != nil && *fm.Confidence < confThreshold {
			reasons = append(reasons, "low_confidence")
			deficit := confThreshold - *fm.Confidence
			ageBonus := 0.0
			if hasLast {
				age := int(todayUTC.Sub(lastDate).Hours() / 24)
				if age > 0 {
					ageBonus = math.Min(float64(age), 365.0) * 0.5
					if overdueDays == 0 {
						overdueDays = age
					}
				}
			}
			priority += 500.0 + deficit*400.0 + ageBonus
		}

		// 3. Never-reviewed entry older than UnreviewedDays (legacy review-reminder behavior).
		if !hasReview && hasLast {
			age := int(todayUTC.Sub(lastDate).Hours() / 24)
			if age > unreviewedDays {
				extra := age - unreviewedDays
				if overdueDays == 0 {
					overdueDays = extra
				}
				reasons = append(reasons, "stale_unreviewed")
				priority += math.Min(float64(extra), 365.0)
				if strings.EqualFold(fm.Status, "draft") {
					priority += 50.0
				}
			}
		}

		if len(reasons) == 0 {
			continue
		}

		rel, relErr := filepath.Rel(vaultRoot, fullPath)
		if relErr != nil {
			rel = fullPath
		}
		stem := strings.TrimSuffix(filepath.Base(fullPath), filepath.Ext(fullPath))
		id := strings.TrimSpace(fm.ID)
		if id == "" {
			id = stem
		}
		title := strings.TrimSpace(fm.Title)
		if title == "" {
			title = id
		}
		domains := append([]string{}, fm.Domain...)
		for _, d := range domains {
			domainCounts[d]++
		}

		revStr := ""
		if hasReview {
			revStr = reviewDate.Format("2006-01-02")
		}
		lastStr := ""
		if hasLast {
			lastStr = lastDate.Format("2006-01-02")
		}

		dueAll = append(dueAll, RemindItem{
			ID:          id,
			Title:       title,
			Path:        filepath.ToSlash(rel),
			Type:        fm.Type,
			Domains:     domains,
			Status:      fm.Status,
			Confidence:  fm.Confidence,
			ReviewDate:  revStr,
			LastDate:    lastStr,
			OverdueDays: overdueDays,
			Reason:      strings.Join(reasons, "+"),
			Priority:    math.Round(priority*10) / 10,
		})
	}

	// Deterministic urgency sort: highest priority -> longest overdue -> lowest confidence -> ID.
	sort.Slice(dueAll, func(i, j int) bool {
		if dueAll[i].Priority != dueAll[j].Priority {
			return dueAll[i].Priority > dueAll[j].Priority
		}
		if dueAll[i].OverdueDays != dueAll[j].OverdueDays {
			return dueAll[i].OverdueDays > dueAll[j].OverdueDays
		}
		ci := confidenceSortVal(dueAll[i].Confidence)
		cj := confidenceSortVal(dueAll[j].Confidence)
		if ci != cj {
			return ci < cj
		}
		return dueAll[i].ID < dueAll[j].ID
	})

	totalDue := len(dueAll)
	topItems := dueAll
	if len(topItems) > limit {
		topItems = topItems[:limit]
	}

	topDomains := sortDomainCounts(domainCounts, defaultRemindTopDomains)
	summary := buildRemindSummary(totalDue, topItems, topDomains, len(domainCounts))

	rep := &RemindReport{
		Date:         todayUTC.Format("2006-01-02"),
		TotalScanned: len(files),
		TotalDue:     totalDue,
		Limit:        limit,
		Items:        topItems,
		TopDomains:   topDomains,
		Summary:      summary,
		DryRun:       opts.DryRun,
	}

	if opts.Notify && !opts.DryRun && totalDue > 0 {
		notifyFn := opts.NotifyFn
		if notifyFn == nil {
			notifyFn = SendDesktopNotification
		}
		if err := notifyFn(ctx, "Knowledge Graph 复习提醒", summary); err != nil {
			rep.NotifyError = err.Error()
		} else {
			rep.Notified = true
		}
		logPath := opts.LogPath
		if logPath == "" {
			logPath = filepath.Join(vaultRoot, "scripts", ".reminder.log")
		}
		_ = appendLogLine(logPath, fmt.Sprintf("[%s] %s", rep.Date, summary))
	}

	return rep, nil
}

func confidenceSortVal(c *float64) float64 {
	if c == nil {
		return 1.0
	}
	return *c
}

func sortDomainCounts(counts map[string]int, max int) []DomainCount {
	list := make([]DomainCount, 0, len(counts))
	for d, c := range counts {
		list = append(list, DomainCount{Domain: d, Count: c})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].Count != list[j].Count {
			return list[i].Count > list[j].Count
		}
		return list[i].Domain < list[j].Domain
	})
	if max > 0 && len(list) > max {
		list = list[:max]
	}
	return list
}

func buildRemindSummary(totalDue int, topItems []RemindItem, topDomains []DomainCount, totalDomains int) string {
	if totalDue == 0 {
		return "暂无待复习条目"
	}
	domParts := make([]string, 0, min(len(topDomains), 3))
	for i := 0; i < len(topDomains) && i < 3; i++ {
		domParts = append(domParts, fmt.Sprintf("%s(%d)", topDomains[i].Domain, topDomains[i].Count))
	}
	domSummary := strings.Join(domParts, ", ")
	if totalDomains > len(domParts) {
		domSummary += fmt.Sprintf(" 等%d域", totalDomains)
	}

	titleParts := make([]string, 0, min(len(topItems), 2))
	for i := 0; i < len(topItems) && i < 2; i++ {
		titleParts = append(titleParts, truncateRunes(topItems[i].Title, 28))
	}

	msg := fmt.Sprintf("共 %d 条待复习（优先 %d 条）", totalDue, len(topItems))
	if domSummary != "" {
		msg += " | " + domSummary
	}
	if len(titleParts) > 0 {
		msg += " | 优先: " + strings.Join(titleParts, " / ")
	}
	return truncateRunes(msg, maxNotificationRunes)
}
