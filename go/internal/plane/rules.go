package plane

import (
	"context"
	"sort"
	"sync"

	planeStore "github.com/Zzhihon/knowledge-graph/go/internal/store/plane"
)

// Verdict is the pure decision returned by an anomaly rule.
// A nil *Verdict means "indeterminate, keep current incident state".
type Verdict struct {
	Firing   bool
	Severity string
	Summary  string
	Evidence map[string]any
}

// RuleFunc inspects the latest N signals (oldest-first) of one resource.
type RuleFunc func(history []planeStore.Signal) *Verdict

// Rule binds a pure RuleFunc to a resource kind and sliding window size.
type Rule struct {
	Kind   string
	Name   string
	Window int
	Fn     RuleFunc
}

// Change records an incident opened or closed during rule evaluation.
type Change struct {
	Action     string `json:"action"` // "open" | "close"
	IncidentID int64  `json:"incident_id"`
	ResourceID string `json:"resource_id"`
	Rule       string `json:"rule"`
	TS         int64  `json:"ts"`
	Severity   string `json:"severity"`
	Summary    string `json:"summary"`
}

// ReplayEvent records an open/close action and timestamp during pure Replay.
type ReplayEvent struct {
	Action string
	TS     int64
}

var (
	ruleMu    sync.RWMutex
	ruleMap   = map[string]Rule{}
	ruleOrder []string
)

// RegisterRule registers an anomaly rule. Window must be >= 1.
func RegisterRule(r Rule) {
	if r.Name == "" || r.Fn == nil || r.Window < 1 {
		panic("plane.RegisterRule: invalid rule definition")
	}
	ruleMu.Lock()
	defer ruleMu.Unlock()
	if _, exists := ruleMap[r.Name]; !exists {
		ruleOrder = append(ruleOrder, r.Name)
	}
	ruleMap[r.Name] = r
}

// RulesFor returns all registered rules for a resource kind in registration order.
func RulesFor(kind string) []Rule {
	ruleMu.RLock()
	defer ruleMu.RUnlock()
	var out []Rule
	for _, name := range ruleOrder {
		r := ruleMap[name]
		if r.Kind == kind {
			out = append(out, r)
		}
	}
	return out
}

// AllRules returns all registered anomaly rules in registration order.
func AllRules() []Rule {
	ruleMu.RLock()
	defer ruleMu.RUnlock()
	out := make([]Rule, 0, len(ruleOrder))
	for _, name := range ruleOrder {
		out = append(out, ruleMap[name])
	}
	return out
}

func maxRuleWindow(kind string) int {
	rules := RulesFor(kind)
	maxW := 0
	for _, r := range rules {
		if r.Window > maxW {
			maxW = r.Window
		}
	}
	return maxW
}

func stepRule(r Rule, history []planeStore.Signal, isOpen bool) (string, *Verdict) {
	start := 0
	if len(history) > r.Window {
		start = len(history) - r.Window
	}
	verdict := r.Fn(history[start:])
	if verdict == nil {
		return "", nil
	}
	if verdict.Firing && !isOpen {
		return "open", verdict
	}
	if !verdict.Firing && isOpen {
		return "close", verdict
	}
	return "", verdict
}

// Replay evaluates a single rule across an entire signal series one signal at a time.
func Replay(r Rule, signals []planeStore.Signal) []ReplayEvent {
	ordered := make([]planeStore.Signal, len(signals))
	copy(ordered, signals)
	sort.SliceStable(ordered, func(i, j int) bool {
		return ordered[i].TS < ordered[j].TS
	})
	isOpen := false
	var events []ReplayEvent
	for i := range ordered {
		action, _ := stepRule(r, ordered[:i+1], isOpen)
		if action != "" {
			isOpen = action == "open"
			events = append(events, ReplayEvent{Action: action, TS: ordered[i].TS})
		}
	}
	return events
}

// Evaluate applies every registered rule matching each resource's kind to the
// signals appended during this run, matching kg/plane/rules.py::evaluate.
func Evaluate(ctx context.Context, st *planeStore.Store, newSignals map[string]int, kinds map[string]string) ([]Change, error) {
	rids := make([]string, 0, len(newSignals))
	for rid := range newSignals {
		rids = append(rids, rid)
	}
	sort.Strings(rids)

	var changes []Change
	for _, rid := range rids {
		count := newSignals[rid]
		if count <= 0 {
			continue
		}
		rules := RulesFor(kinds[rid])
		if len(rules) == 0 {
			continue
		}
		width := 0
		for _, r := range rules {
			if r.Window > width {
				width = r.Window
			}
		}
		history, err := st.ListSignals(ctx, rid, nil, nil, width+count-1)
		if err != nil {
			return changes, err
		}
		start := len(history) - count
		if start < 0 {
			start = 0
		}
		for _, r := range rules {
			for i := start; i < len(history); i++ {
				current, err := st.GetOpenIncident(ctx, rid, r.Name)
				if err != nil {
					return changes, err
				}
				action, verdict := stepRule(r, history[:i+1], current != nil)
				if action == "" || verdict == nil {
					continue
				}
				ts := history[i].TS
				if action == "open" {
					sev := verdict.Severity
					if sev == "" {
						sev = "warning"
					}
					iid, opened, err := st.OpenIncident(ctx, planeStore.Incident{
						ResourceID: rid,
						Rule:       r.Name,
						OpenedAt:   ts,
						Severity:   sev,
						Summary:    verdict.Summary,
						Evidence:   verdict.Evidence,
					})
					if err != nil {
						return changes, err
					}
					if opened {
						changes = append(changes, Change{
							Action:     "open",
							IncidentID: iid,
							ResourceID: rid,
							Rule:       r.Name,
							TS:         ts,
							Severity:   sev,
							Summary:    verdict.Summary,
						})
					}
				} else {
					iid, closed, err := st.CloseIncident(ctx, rid, r.Name, ts, verdict.Evidence)
					if err != nil {
						return changes, err
					}
					if closed && current != nil {
						summary := verdict.Summary
						if summary == "" {
							summary = current.Summary
						}
						changes = append(changes, Change{
							Action:     "close",
							IncidentID: iid,
							ResourceID: rid,
							Rule:       r.Name,
							TS:         ts,
							Severity:   current.Severity,
							Summary:    summary,
						})
					}
				}
			}
		}
	}
	return changes, nil
}

// Register built-in index.failed rule (matches kg/plane/collectors/index_build.py).
func init() {
	RegisterRule(Rule{
		Kind:   "index",
		Name:   "index.failed",
		Window: 1,
		Fn:     ruleIndexFailed,
	})
}

func ruleIndexFailed(history []planeStore.Signal) *Verdict {
	if len(history) == 0 {
		return nil
	}
	last := history[len(history)-1]
	action := "更新"
	if act := mapString(last.Detail, "action"); act == "rebuild" {
		action = "重建"
	}
	if last.Status == "down" {
		code := mapString(last.Detail, "code")
		if code == "" {
			code = "index_failed"
		}
		return &Verdict{
			Firing:   true,
			Severity: "warning",
			Summary:  "检索索引" + action + "失败（" + code + "）",
			Evidence: map[string]any{
				"ts":      last.TS,
				"code":    code,
				"message": mapString(last.Detail, "message"),
			},
		}
	}
	if last.Status == "up" || last.Status == "degraded" {
		return &Verdict{
			Firing:  false,
			Summary: "检索索引" + action + "成功",
			Evidence: map[string]any{
				"ts":     last.TS,
				"status": last.Status,
			},
		}
	}
	return nil
}

func mapString(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if s, ok := m[key].(string); ok {
		return s
	}
	return ""
}

func mapBool(m map[string]any, key string) (bool, bool) {
	if m == nil {
		return false, false
	}
	v, ok := m[key]
	if !ok || v == nil {
		return false, false
	}
	b, ok := v.(bool)
	return b, ok
}

func mapInt(m map[string]any, key string) (int, bool) {
	if m == nil {
		return 0, false
	}
	v, ok := m[key]
	if !ok || v == nil {
		return 0, false
	}
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		return int(x), true
	default:
		return 0, false
	}
}

func mapInt64(m map[string]any, key string) (int64, bool) {
	if m == nil {
		return 0, false
	}
	v, ok := m[key]
	if !ok || v == nil {
		return 0, false
	}
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int64:
		return x, true
	case float64:
		return int64(x), true
	default:
		return 0, false
	}
}

func mapFloat(m map[string]any, key string) (float64, bool) {
	if m == nil {
		return 0, false
	}
	v, ok := m[key]
	if !ok || v == nil {
		return 0, false
	}
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	default:
		return 0, false
	}
}
