package eval

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Zzhihon/knowledge-graph/go/internal/retrieval"
)

// AllModes lists the canonical retrieval evaluation modes in display order.
var AllModes = []string{"bm25", "vector", "hybrid", "hybrid-rerank"}

// Case is one labelled (or unlabelled abstention) query in `.kg/eval/retrieval.jsonl`.
type Case struct {
	Q        string   `json:"q"`
	Expected []string `json:"expected"`
	Source   string   `json:"source,omitempty"`
	Note     string   `json:"note,omitempty"`
}

// CaseResult records per-case rank, recall@10, and latency in ms.
type CaseResult struct {
	Index    int     `json:"i"`
	Rank     *int    `json:"rank"` // 1-based first expected hit; nil=miss; -1=error
	Recall10 float64 `json:"recall10"`
	MS       float64 `json:"ms"`
}

// Miss records a missed or failed query for diagnostic inspection.
type Miss struct {
	Q        string   `json:"q"`
	Expected []string `json:"expected,omitempty"`
	Got      []string `json:"got,omitempty"`
	Error    string   `json:"error,omitempty"`
}

// Score mirrors kg/eval/retrieval.py::Score JSON contract.
type Score struct {
	Retriever string       `json:"retriever"`
	Cases     int          `json:"cases"`
	Hit1      float64      `json:"hit1"`
	Recall5   float64      `json:"recall5"`
	Recall10  float64      `json:"recall10"`
	MRR10     float64      `json:"mrr10"`
	Errors    int          `json:"errors"`
	Seconds   float64      `json:"seconds"`
	Misses    []Miss       `json:"misses"`
	PerCase   []CaseResult `json:"per_case"`
	P50MS     *float64     `json:"p50_ms"`
	P95MS     *float64     `json:"p95_ms"`
}

// RetrieverFunc returns up to k ranked entry IDs for query q.
type RetrieverFunc func(ctx context.Context, query string, k int) ([]string, error)

// Options configures RunRetrievalEval.
type Options struct {
	DatasetPath string
	Mode        string // bm25 | vector | hybrid | hybrid-rerank | all
	TopK        int
	ModelClient *retrieval.ModelClient
	Clock       func() time.Time
}

// MultiReport bundles results across one or more evaluated modes.
type MultiReport struct {
	Dataset string  `json:"dataset"`
	Mode    string  `json:"mode"`
	Results []Score `json:"results"`
}

// DefaultDatasetPath returns `<vault>/.kg/eval/retrieval.jsonl`.
func DefaultDatasetPath(vaultRoot string) string {
	return filepath.Join(vaultRoot, ".kg", "eval", "retrieval.jsonl")
}

// LoadCases parses a JSONL retrieval evaluation file.
func LoadCases(path string) ([]Case, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var cases []Case
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var c Case
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			return nil, fmt.Errorf("parse %s line %d: %w", path, lineNo, err)
		}
		if c.Expected == nil {
			c.Expected = []string{}
		}
		cases = append(cases, c)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return cases, nil
}

// Percentile computes the nearest-rank percentile matching Python kg/eval/retrieval.py::_percentile.
func Percentile(values []float64, q float64) *float64 {
	if len(values) == 0 {
		return nil
	}
	ordered := append([]float64(nil), values...)
	sort.Float64s(ordered)
	// Nearest-rank: ceil(q * len), clamped to [1, len].
	rank := int(math.Ceil(q*float64(len(ordered)) - 1e-12))
	if rank < 1 {
		rank = 1
	}
	if rank > len(ordered) {
		rank = len(ordered)
	}
	val := round1(ordered[rank-1])
	return &val
}

// ScoreCases evaluates retriever against all labelled cases (those with non-empty Expected),
// computing exact Hit@1, Recall@5, Recall@10, MRR@10, and per-case p50/p95 ms (excluding errors).
func ScoreCases(ctx context.Context, name string, retriever RetrieverFunc, cases []Case, k int, clock func() time.Time) Score {
	if k <= 0 {
		k = 10
	}
	if clock == nil {
		clock = time.Now
	}

	labelled := make([]Case, 0, len(cases))
	for _, c := range cases {
		if len(c.Expected) > 0 {
			labelled = append(labelled, c)
		}
	}

	var (
		hit1    float64
		r5      float64
		r10     float64
		mrr     float64
		errCnt  int
		misses  = make([]Miss, 0)
		perCase = make([]CaseResult, 0, len(labelled))
		okTimes = make([]float64, 0, len(labelled))
	)

	started := clock()
	for idx, c := range labelled {
		failed := false
		t0 := clock()
		got, err := retriever(ctx, c.Q, k)
		ms := round1(float64(clock().Sub(t0).Microseconds()) / 1000.0)
		if err != nil {
			errCnt++
			failed = true
			got = nil
			errMsg := err.Error()
			if len([]rune(errMsg)) > 200 {
				errMsg = string([]rune(errMsg)[:200])
			}
			misses = append(misses, Miss{
				Q:     c.Q,
				Error: errMsg,
			})
		}

		want := make(map[string]struct{}, len(c.Expected))
		for _, eid := range c.Expected {
			want[eid] = struct{}{}
		}
		wantLen := float64(len(want))

		limit := len(got)
		if limit > k {
			limit = k
		}
		var ranks []int
		matched5 := make(map[string]struct{})
		matched10 := make(map[string]struct{})
		for i := 0; i < limit; i++ {
			eid := got[i]
			if _, ok := want[eid]; ok {
				ranks = append(ranks, i)
				matched10[eid] = struct{}{}
				if i < 5 {
					matched5[eid] = struct{}{}
				}
			}
		}

		var rankPtr *int
		if failed {
			neg := -1
			rankPtr = &neg
		} else if len(ranks) > 0 {
			r := ranks[0] + 1
			rankPtr = &r
		}

		recall10 := 0.0
		if wantLen > 0 {
			recall10 = float64(len(matched10)) / wantLen
		}
		perCase = append(perCase, CaseResult{
			Index:    idx,
			Rank:     rankPtr,
			Recall10: recall10,
			MS:       ms,
		})
		if !failed {
			okTimes = append(okTimes, ms)
		}

		if len(ranks) > 0 && ranks[0] == 0 {
			hit1 += 1.0
		}
		if wantLen > 0 {
			r5 += float64(len(matched5)) / wantLen
			r10 += recall10
		}
		if len(ranks) > 0 {
			mrr += 1.0 / float64(ranks[0]+1)
		}
		if len(ranks) == 0 && !failed {
			gotPreview := got
			if len(gotPreview) > 5 {
				gotPreview = gotPreview[:5]
			}
			if gotPreview == nil {
				gotPreview = []string{}
			}
			misses = append(misses, Miss{
				Q:        c.Q,
				Expected: append([]string(nil), c.Expected...),
				Got:      append([]string(nil), gotPreview...),
			})
		}
	}

	denom := float64(len(labelled))
	if denom < 1 {
		denom = 1
	}

	return Score{
		Retriever: name,
		Cases:     len(labelled),
		Hit1:      hit1 / denom,
		Recall5:   r5 / denom,
		Recall10:  r10 / denom,
		MRR10:     mrr / denom,
		Errors:    errCnt,
		Seconds:   round1(clock().Sub(started).Seconds()),
		Misses:    misses,
		PerCase:   perCase,
		P50MS:     Percentile(okTimes, 0.5),
		P95MS:     Percentile(okTimes, 0.95),
	}
}

// ExpandModes validates a mode string and returns the ordered list of modes to evaluate.
func ExpandModes(mode string) ([]string, error) {
	m := strings.ToLower(strings.TrimSpace(mode))
	if m == "" {
		m = "hybrid"
	}
	switch m {
	case "all":
		return append([]string(nil), AllModes...), nil
	case "bm25", "jieba-bm25":
		return []string{"bm25"}, nil
	case "vector", "hybrid", "hybrid-rerank":
		return []string{m}, nil
	default:
		return nil, fmt.Errorf("invalid eval mode %q (expected bm25|vector|hybrid|hybrid-rerank|all)", mode)
	}
}

// RunRetrievalEval loads the dataset and evaluates one or all retrieval modes over vault.db.
func RunRetrievalEval(ctx context.Context, vaultRoot string, opts Options) (*MultiReport, error) {
	modes, err := ExpandModes(opts.Mode)
	if err != nil {
		return nil, err
	}
	dataset := strings.TrimSpace(opts.DatasetPath)
	if dataset == "" {
		dataset = DefaultDatasetPath(vaultRoot)
	}
	cases, err := LoadCases(dataset)
	if err != nil {
		return nil, err
	}
	topK := opts.TopK
	if topK <= 0 {
		topK = 10
	}

	searcher := retrieval.NewSearcher(vaultRoot, nil, opts.ModelClient)
	results := make([]Score, 0, len(modes))

	for _, modeName := range modes {
		searchMode := modeName
		rerank := false
		if modeName == "hybrid-rerank" {
			searchMode = "hybrid"
			rerank = true
		}

		fn := func(callCtx context.Context, query string, k int) ([]string, error) {
			res, sErr := searcher.Search(callCtx, retrieval.SearchOptions{
				Query:  query,
				TopK:   k,
				Mode:   searchMode,
				Rerank: rerank,
			})
			if sErr != nil {
				return nil, sErr
			}
			ids := make([]string, len(res.Hits))
			for i, h := range res.Hits {
				ids[i] = h.ID
			}
			return ids, nil
		}

		// Warm up once before timing so per-query latency reflects steady state.
		_, _ = fn(ctx, "预热", topK)

		sc := ScoreCases(ctx, modeName, fn, cases, topK, opts.Clock)
		results = append(results, sc)
	}

	modeLabel := strings.ToLower(strings.TrimSpace(opts.Mode))
	if modeLabel == "" {
		modeLabel = "hybrid"
	}
	return &MultiReport{
		Dataset: dataset,
		Mode:    modeLabel,
		Results: results,
	}, nil
}

// WriteReportJSON writes a Score (single mode) or MultiReport (all modes) atomically to outPath.
func WriteReportJSON(outPath string, rep *MultiReport) error {
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return err
	}
	var payload any = rep
	if len(rep.Results) == 1 && rep.Mode != "all" {
		payload = rep.Results[0]
	}
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp := outPath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, outPath)
}

func round1(v float64) float64 {
	return math.Round(v*10) / 10
}
