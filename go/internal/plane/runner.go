package plane

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"

	planeStore "github.com/Zzhihon/knowledge-graph/go/internal/store/plane"
)

// CommandError indicates a collector subprocess failed, timed out, or was missing.
type CommandError struct {
	Command string
	Message string
	Err     error
}

func (e *CommandError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Err != nil {
		return fmt.Sprintf("%s: %v", e.Command, e.Err)
	}
	return e.Command + ": command failed"
}

func (e *CommandError) Unwrap() error { return e.Err }

// CommandRunner executes a read-only external command and returns stdout.
type CommandRunner func(ctx context.Context, argv []string, timeout time.Duration) (string, error)

// RunCommand executes argv with a bounded timeout, matching kg/plane/collectors/__init__.py::run_command.
// Non-zero exit codes that still produce stdout return stdout (matching macOS utilities like lsof).
func RunCommand(ctx context.Context, argv []string, timeout time.Duration) (string, error) {
	if len(argv) == 0 {
		return "", &CommandError{Command: "", Message: "empty command"}
	}
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, argv[0], argv[1:]...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	if err != nil {
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			return "", &CommandError{
				Command: argv[0],
				Message: fmt.Sprintf("%s: timeout after %s", argv[0], timeout),
				Err:     runCtx.Err(),
			}
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			if stdout.Len() > 0 {
				return stdout.String(), nil
			}
			errText := strings.TrimSpace(stderr.String())
			if len(errText) > 200 {
				errText = errText[:200]
			}
			return "", &CommandError{
				Command: argv[0],
				Message: fmt.Sprintf("%s 退出码 %d: %s", argv[0], exitErr.ExitCode(), errText),
				Err:     err,
			}
		}
		return "", &CommandError{
			Command: argv[0],
			Message: fmt.Sprintf("%s: %v", argv[0], err),
			Err:     err,
		}
	}
	return stdout.String(), nil
}

// CollectContext provides runtime dependencies for a single collector run.
type CollectContext struct {
	Ctx    context.Context
	Now    int64
	Vault  string
	Run    CommandRunner
	DryRun bool
}

func (c CollectContext) context() context.Context {
	if c.Ctx != nil {
		return c.Ctx
	}
	return context.Background()
}

func (c CollectContext) run(argv []string, timeout time.Duration) (string, error) {
	runner := c.Run
	if runner == nil {
		runner = RunCommand
	}
	return runner(c.context(), argv, timeout)
}

func (c CollectContext) now() int64 {
	if c.Now > 0 {
		return c.Now
	}
	return time.Now().Unix()
}

// Collection is the pure output of a collector before writing to state.db.
//
// Scopes controls MarkGone behavior:
//   - Scopes == nil: this run covered every resource owned by this collector.
//   - Scopes != nil && len(Scopes) == 0: nothing was covered (mark nothing gone).
//   - len(Scopes) > 0: only resources matching at least one prefix may be marked gone.
type Collection struct {
	Resources []planeStore.Resource
	Signals   []planeStore.Signal
	Scopes    []string
	Notes     []string
}

// Collector reads local or remote machine state without touching SQLite directly.
type Collector interface {
	Name() string
	Collect(ctx CollectContext) (Collection, error)
}

var (
	collectorMu sync.RWMutex
	collectors  = map[string]Collector{}
)

// RegisterCollector registers a named collector in the process registry.
func RegisterCollector(c Collector) {
	if c == nil || c.Name() == "" {
		return
	}
	collectorMu.Lock()
	defer collectorMu.Unlock()
	collectors[c.Name()] = c
}

// CollectorNames returns registered collector names sorted alphabetically.
func CollectorNames() []string {
	collectorMu.RLock()
	defer collectorMu.RUnlock()
	names := make([]string, 0, len(collectors))
	for k := range collectors {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// GetCollector looks up a registered collector by name.
func GetCollector(name string) (Collector, error) {
	collectorMu.RLock()
	defer collectorMu.RUnlock()
	c, ok := collectors[name]
	if !ok {
		names := make([]string, 0, len(collectors))
		for k := range collectors {
			names = append(names, k)
		}
		sort.Strings(names)
		avail := strings.Join(names, ", ")
		if avail == "" {
			avail = "无"
		}
		return nil, fmt.Errorf("没有叫 %s 的采集器，可选：%s", name, avail)
	}
	return c, nil
}

// RunOptions configures RunCollector behavior.
type RunOptions struct {
	DryRun       bool
	CompactAfter bool
}

// RunResult summarizes what a collector run wrote (or would write on DryRun).
type RunResult struct {
	Collector string                    `json:"collector"`
	Now       int64                     `json:"now"`
	DryRun    bool                      `json:"dry_run"`
	Resources int                       `json:"resources"`
	Signals   int                       `json:"signals"`
	Statuses  map[string]int            `json:"statuses"`
	New       []string                  `json:"new,omitempty"`
	Returned  []string                  `json:"returned,omitempty"`
	Gone      []string                  `json:"gone,omitempty"`
	Changes   []Change                  `json:"changes,omitempty"`
	Compacted *planeStore.CompactResult `json:"compacted,omitempty"`
	Notes     []string                  `json:"notes,omitempty"`
}

// AutoloopEvent matches agent-autoloop receipt event schema.
type AutoloopEvent struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Subject string `json:"subject"`
	Summary string `json:"summary"`
	Detail  string `json:"detail,omitempty"`
}

// closeGone closes any open incidents on resources that were just marked gone.
func closeGone(ctx context.Context, st *planeStore.Store, gone []string, now int64) ([]Change, error) {
	var changes []Change
	for _, rid := range gone {
		openIncs, err := st.ListIncidents(ctx, planeStore.IncidentFilter{
			OpenOnly:   true,
			ResourceID: rid,
		})
		if err != nil {
			return changes, err
		}
		for _, inc := range openIncs {
			iid, closed, err := st.CloseIncident(ctx, rid, inc.Rule, now, map[string]any{
				"ts":     now,
				"reason": "gone",
			})
			if err != nil {
				return changes, err
			}
			if closed {
				changes = append(changes, Change{
					Action:     "close",
					IncidentID: iid,
					ResourceID: rid,
					Rule:       inc.Rule,
					TS:         now,
					Severity:   inc.Severity,
					Summary:    "资源已消失",
				})
			}
		}
	}
	return changes, nil
}

// openDryRunStore builds an isolated in-memory store pre-populated with only the
// existing rows needed to evaluate resources, gone detection, rules, and open
// incidents — without ever creating or writing to dbPath.
func openDryRunStore(ctx context.Context, dbPath string, source string, resources []planeStore.Resource) (*planeStore.Store, error) {
	mem, err := planeStore.Open(ctx, ":memory:")
	if err != nil {
		return nil, err
	}
	if dbPath == "" || dbPath == ":memory:" {
		return mem, nil
	}
	if _, statErr := os.Stat(dbPath); errors.Is(statErr, os.ErrNotExist) {
		return mem, nil
	}
	ro, err := planeStore.OpenReadOnly(ctx, dbPath)
	if err != nil {
		_ = mem.Close()
		return nil, err
	}
	defer ro.Close()

	// Seed existing resources owned by this source plus any IDs being upserted.
	existingBySource, err := ro.ListResources(ctx, planeStore.ResourceFilter{
		Source:      source,
		IncludeGone: true,
	})
	if err != nil {
		_ = mem.Close()
		return nil, err
	}
	seedRes := make(map[string]planeStore.Resource, len(existingBySource)+len(resources))
	for _, r := range existingBySource {
		seedRes[r.ID] = r
	}
	for _, r := range resources {
		if _, ok := seedRes[r.ID]; ok {
			continue
		}
		if existing, gErr := ro.GetResource(ctx, r.ID); gErr == nil && existing != nil {
			seedRes[existing.ID] = *existing
		}
	}

	memDB := mem.DB()
	for _, r := range seedRes {
		attrsRaw, err := json.Marshal(nonNilMap(r.Attrs))
		if err != nil {
			_ = mem.Close()
			return nil, err
		}
		var goneVal any
		if r.GoneAt != nil {
			goneVal = *r.GoneAt
		}
		if _, err := memDB.ExecContext(
			ctx,
			`INSERT OR REPLACE INTO resource(id, kind, name, source, attrs, first_seen, last_seen, gone_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			r.ID, r.Kind, r.Name, r.Source, string(attrsRaw), r.FirstSeen, r.LastSeen, goneVal,
		); err != nil {
			_ = mem.Close()
			return nil, err
		}
	}

	// Seed recent signals (up to max rule window per resource) for collected resources.
	for _, r := range resources {
		window := maxRuleWindow(r.Kind)
		if window <= 0 {
			continue
		}
		sigs, err := ro.ListSignals(ctx, r.ID, nil, nil, window)
		if err != nil {
			_ = mem.Close()
			return nil, err
		}
		if len(sigs) > 0 {
			if _, err := mem.AppendSignals(ctx, sigs, false); err != nil {
				_ = mem.Close()
				return nil, err
			}
		}
	}

	// Seed open incidents for any seeded or collected resource.
	openIncs, err := ro.ListIncidents(ctx, planeStore.IncidentFilter{OpenOnly: true, Limit: 1000})
	if err != nil {
		_ = mem.Close()
		return nil, err
	}
	for _, inc := range openIncs {
		if _, ok := seedRes[inc.ResourceID]; !ok {
			found := false
			for _, r := range resources {
				if r.ID == inc.ResourceID {
					found = true
					break
				}
			}
			if !found {
				continue
			}
		}
		var evVal any
		if inc.Evidence != nil {
			raw, mErr := json.Marshal(inc.Evidence)
			if mErr == nil {
				evVal = string(raw)
			}
		}
		var entryVal any
		if inc.EntryID != nil {
			entryVal = *inc.EntryID
		}
		if _, err := memDB.ExecContext(
			ctx,
			`INSERT INTO incident(id, resource_id, rule, opened_at, closed_at, severity, summary, evidence, entry_id)
			 VALUES (?, ?, ?, ?, NULL, ?, ?, ?, ?)`,
			inc.ID, inc.ResourceID, inc.Rule, inc.OpenedAt, inc.Severity, inc.Summary, evVal, entryVal,
		); err != nil {
			_ = mem.Close()
			return nil, err
		}
	}

	return mem, nil
}

// RunCollector executes collector once and applies its resources, signals, rules,
// gone-resource closures, and optional compaction against state.db.
func RunCollector(ctx context.Context, dbPath string, collector Collector, collectCtx CollectContext, opts RunOptions) (RunResult, error) {
	now := collectCtx.now()
	collectCtx.Now = now
	collectCtx.Ctx = ctx
	collectCtx.DryRun = opts.DryRun

	collection, err := collector.Collect(collectCtx)
	if err != nil {
		return RunResult{Collector: collector.Name(), Now: now, DryRun: opts.DryRun}, err
	}

	var st *planeStore.Store
	if opts.DryRun {
		st, err = openDryRunStore(ctx, dbPath, collector.Name(), collection.Resources)
		if err != nil {
			return RunResult{Collector: collector.Name(), Now: now, DryRun: true}, err
		}
		defer st.Close()
	} else {
		st, err = planeStore.Open(ctx, dbPath)
		if err != nil {
			return RunResult{Collector: collector.Name(), Now: now}, err
		}
		defer st.Close()
	}

	return ApplyCollection(ctx, st, collector.Name(), collection, now, opts)
}

// ApplyCollection writes a Collection into an open Store and runs anomaly rules.
func ApplyCollection(ctx context.Context, st *planeStore.Store, collectorName string, collection Collection, now int64, opts RunOptions) (RunResult, error) {
	if now <= 0 {
		now = time.Now().Unix()
	}
	resources := make([]planeStore.Resource, len(collection.Resources))
	kinds := make(map[string]string, len(collection.Resources))
	seenIDs := make([]string, 0, len(collection.Resources))
	for i, r := range collection.Resources {
		r.Source = collectorName
		resources[i] = r
		if _, exists := kinds[r.ID]; !exists {
			seenIDs = append(seenIDs, r.ID)
		}
		kinds[r.ID] = r.Kind
	}

	var stray []string
	straySeen := map[string]struct{}{}
	for _, s := range collection.Signals {
		if _, ok := kinds[s.ResourceID]; !ok {
			if _, dup := straySeen[s.ResourceID]; !dup {
				straySeen[s.ResourceID] = struct{}{}
				stray = append(stray, s.ResourceID)
			}
		}
	}
	if len(stray) > 0 {
		sort.Strings(stray)
		if len(stray) > 5 {
			stray = stray[:5]
		}
		return RunResult{}, fmt.Errorf("%s 给没上报的资源写了信号：%s", collectorName, strings.Join(stray, ", "))
	}

	sortedSignals := make([]planeStore.Signal, len(collection.Signals))
	copy(sortedSignals, collection.Signals)
	sort.SliceStable(sortedSignals, func(i, j int) bool {
		return sortedSignals[i].TS < sortedSignals[j].TS
	})

	latest := make(map[string]planeStore.Signal, len(resources))
	signalCounts := make(map[string]int, len(resources))
	for _, s := range sortedSignals {
		latest[s.ResourceID] = s
		signalCounts[s.ResourceID]++
	}
	statuses := make(map[string]int)
	for _, s := range latest {
		statuses[s.Status]++
	}

	result := RunResult{
		Collector: collectorName,
		Now:       now,
		DryRun:    opts.DryRun,
		Resources: len(resources),
		Signals:   len(sortedSignals),
		Statuses:  statuses,
		Notes:     append([]string(nil), collection.Notes...),
	}

	upserted, err := st.UpsertResources(ctx, resources, now)
	if err != nil {
		return result, err
	}
	result.New = upserted.New
	result.Returned = upserted.Returned

	// Mirror Python scopes semantics:
	//   nil           -> mark all unseen resources of this source gone
	//   empty non-nil -> mark nothing gone (collector skipped / unreadable)
	//   non-empty     -> mark only unseen resources matching any scope prefix gone
	if collection.Scopes == nil {
		gone, err := st.MarkGone(ctx, collectorName, seenIDs, now, nil)
		if err != nil {
			return result, err
		}
		result.Gone = gone
	} else if len(collection.Scopes) > 0 {
		gone, err := st.MarkGone(ctx, collectorName, seenIDs, now, collection.Scopes)
		if err != nil {
			return result, err
		}
		result.Gone = gone
	}

	if _, err := st.AppendSignals(ctx, sortedSignals, true); err != nil {
		return result, err
	}

	changes, err := Evaluate(ctx, st, signalCounts, kinds)
	if err != nil {
		return result, err
	}
	goneChanges, err := closeGone(ctx, st, result.Gone, now)
	if err != nil {
		return result, err
	}
	result.Changes = append(changes, goneChanges...)

	if opts.CompactAfter && !opts.DryRun {
		compacted, err := st.Compact(ctx, planeStore.CompactOptions{Now: now})
		if err != nil {
			return result, err
		}
		result.Compacted = &compacted
	}
	return result, nil
}

// RunAllCollectors runs all registered collectors (collecting concurrently, applying
// sequentially to state.db to avoid write lock contention).
func RunAllCollectors(ctx context.Context, dbPath string, collectCtx CollectContext, opts RunOptions) ([]RunResult, error) {
	names := CollectorNames()
	now := collectCtx.now()
	collectCtx.Now = now
	collectCtx.Ctx = ctx
	collectCtx.DryRun = opts.DryRun

	type collectedItem struct {
		name       string
		collection Collection
		err        error
	}
	items := make([]collectedItem, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		c, err := GetCollector(name)
		if err != nil {
			items[i] = collectedItem{name: name, err: err}
			continue
		}
		wg.Add(1)
		go func(idx int, col Collector) {
			defer wg.Done()
			coll, cErr := col.Collect(collectCtx)
			items[idx] = collectedItem{name: col.Name(), collection: coll, err: cErr}
		}(i, c)
	}
	wg.Wait()

	results := make([]RunResult, 0, len(names))
	var firstErr error
	for i, item := range items {
		if item.err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("%s: %w", item.name, item.err)
			}
			results = append(results, RunResult{
				Collector: item.name,
				Now:       now,
				DryRun:    opts.DryRun,
				Statuses:  map[string]int{},
				Notes:     []string{item.err.Error()},
			})
			continue
		}
		// Only compact once on the last collector in `collect all`.
		itemOpts := opts
		itemOpts.CompactAfter = opts.CompactAfter && i == len(items)-1
		var (
			st  *planeStore.Store
			err error
		)
		if opts.DryRun {
			st, err = openDryRunStore(ctx, dbPath, item.name, item.collection.Resources)
		} else {
			st, err = planeStore.Open(ctx, dbPath)
		}
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		res, applyErr := ApplyCollection(ctx, st, item.name, item.collection, now, itemOpts)
		_ = st.Close()
		if applyErr != nil && firstErr == nil {
			firstErr = applyErr
		}
		results = append(results, res)
	}
	return results, firstErr
}

// FormatSummary formats a one-line Chinese summary matching kg/interfaces/cli/commands/plane.py::_summary.
func FormatSummary(result RunResult) string {
	keys := make([]string, 0, len(result.Statuses))
	for k := range result.Statuses {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	statusParts := make([]string, 0, len(keys))
	for _, k := range keys {
		statusParts = append(statusParts, fmt.Sprintf("%s %d", k, result.Statuses[k]))
	}
	statuses := "无"
	if len(statusParts) > 0 {
		statuses = strings.Join(statusParts, "，")
	}

	line := fmt.Sprintf("%s：%d 个资源（%s）", result.Collector, result.Resources, statuses)
	var moved []string
	if len(result.New) > 0 {
		moved = append(moved, fmt.Sprintf("新增 %d", len(result.New)))
	}
	if len(result.Gone) > 0 {
		moved = append(moved, fmt.Sprintf("消失 %d", len(result.Gone)))
	}
	if len(result.Returned) > 0 {
		moved = append(moved, fmt.Sprintf("重新出现 %d", len(result.Returned)))
	}
	if len(moved) > 0 {
		line += "；" + strings.Join(moved, "，")
	}
	opened, closed := 0, 0
	for _, c := range result.Changes {
		if c.Action == "open" {
			opened++
		} else if c.Action == "close" {
			closed++
		}
	}
	line += fmt.Sprintf("；事故 新开 %d、关闭 %d", opened, closed)
	if len(result.Notes) > 0 {
		line += "；注意：" + strings.Join(result.Notes, "；")
	}
	return line
}

// AutoloopEvents converts incident open/close changes into agent-autoloop receipt events.
func AutoloopEvents(changes []Change) []AutoloopEvent {
	events := make([]AutoloopEvent, 0, len(changes))
	for _, c := range changes {
		verb := "closed"
		prefix := "恢复"
		if c.Action == "open" {
			verb = "opened"
			prefix = "出事"
		}
		summary := strings.TrimSpace(fmt.Sprintf("%s：%s %s", prefix, c.ResourceID, c.Summary))
		events = append(events, AutoloopEvent{
			ID:      fmt.Sprintf("plane-incident-%d-%s", c.IncidentID, verb),
			Type:    "plane.incident." + verb,
			Subject: c.ResourceID,
			Summary: summary,
		})
	}
	return events
}

// FormatAutoloopReceipt wraps a JSON payload in the agent-autoloop fenced block.
func FormatAutoloopReceipt(payload any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(payload); err != nil {
		return "", err
	}
	raw := strings.TrimRight(buf.String(), "\n")
	return "```agent-autoloop\n" + raw + "\n```", nil
}

func nonNilMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}
