package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	storemem "github.com/Zzhihon/knowledge-graph/go/internal/store/memory"
)

const (
	duplicateCosineThreshold      = 0.94
	duplicateJaccardThreshold     = 0.85
	defaultConflictCosineThresh   = 0.85
	defaultConflictJaccardThresh  = 0.65
	subsetMinChars                = 12
	subsetMinRatio                = 0.65
	promotionMinIndependentSource = 2
)

var (
	winHomeRE       = regexp.MustCompile(`[A-Za-z]:\\Users\\[^\\\s"'` + "`" + `]+`)
	unixHomeRE      = regexp.MustCompile(`/(?:Users|home)/[^/\s"'` + "`" + `]+`)
	pemStartRE      = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)
	pemEndRE        = regexp.MustCompile(`-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	negTokenRE      = regexp.MustCompile(`[a-z']+|[一-鿿]+`)
	tagSplitRE      = regexp.MustCompile(`[,，;；\s]+`)
	tagNormSepRE    = regexp.MustCompile(`[\s_]+`)
	multiHyphenRE   = regexp.MustCompile(`-{2,}`)
	bulletLeadRE    = regexp.MustCompile(`^(?:[-*+]|\d+[.)])\s+`)
	slugSepRE       = regexp.MustCompile(`[\s_/\\]+`)
	skillSourceDirs = []string{"10-Experience", "03-Debug"}

	negationTokens = map[string]struct{}{
		"not": {}, "never": {}, "no": {}, "dont": {}, "don't": {},
		"avoid": {}, "forbid": {}, "forbidden": {}, "ban": {}, "banned": {},
		"disable": {}, "disabled": {},
		"不要": {}, "禁止": {}, "严禁": {}, "避免": {}, "勿": {},
		"禁用": {}, "取消": {}, "不能": {}, "不可": {}, "别用": {}, "不用": {},
	}
	negationSubstrings = []string{"不要", "禁止", "严禁", "避免", "禁用", "不能", "不可", "别用", "不用"}

	genericSkillTags = map[string]struct{}{
		"debug": {}, "experience": {}, "bug": {}, "fix": {}, "notes": {}, "note": {},
		"todo": {}, "draft": {}, "work": {}, "personal": {}, "misc": {}, "general": {},
		"other": {}, "summary": {}, "til": {}, "log": {}, "daily": {},
		"troubleshooting": {}, "排障": {}, "经验": {}, "笔记": {}, "草稿": {},
	}

	excludedEntryStatuses = map[string]struct{}{
		"superseded": {}, "outdated": {}, "invalid": {},
	}
	statusPriority = map[string]int{
		"validated": 0, "published": 1, "review": 2, "draft": 3,
	}

	prereqHeadingKeywords = []string{
		"前置", "背景", "环境", "前提", "依赖", "prereq", "context", "background", "setup",
	}
	stepHeadingKeywords = []string{
		"做法", "步骤", "修复", "排查", "根因", "解决", "方案", "操作", "清单", "避免",
		"step", "fix", "solution", "checklist", "workflow", "root cause", "runbook",
	}
	verifyHeadingKeywords = []string{
		"验证", "测试", "效果", "检查", "验收", "判据", "verify", "validation", "test", "check", "result",
	}
)

// ── Public Report Types ───────────────────────────────────────────────────────

// ConflictProposal mirrors kg/memory/dreaming.py::ConflictProposal.
type ConflictProposal struct {
	Boundary     string  `json:"boundary"`
	Scope        string  `json:"scope"`
	Kind         string  `json:"kind"`
	ItemAID      string  `json:"item_a_id"`
	ItemBID      string  `json:"item_b_id"`
	ItemAContent string  `json:"item_a_content"`
	ItemBContent string  `json:"item_b_content"`
	Reason       string  `json:"reason"`
	Similarity   float64 `json:"similarity"`
	FlaggedID    *string `json:"flagged_id"`
}

// DuplicateProposal mirrors kg/memory/dreaming.py::DuplicateProposal.
type DuplicateProposal struct {
	Boundary         string  `json:"boundary"`
	Scope            string  `json:"scope"`
	Kind             string  `json:"kind"`
	KeepID           string  `json:"keep_id"`
	DuplicateID      string  `json:"duplicate_id"`
	Similarity       float64 `json:"similarity"`
	Reason           string  `json:"reason"`
	KeepContent      string  `json:"keep_content"`
	DuplicateContent string  `json:"duplicate_content"`
}

// DemotionRecord mirrors kg/memory/dreaming.py::DemotionRecord.
type DemotionRecord struct {
	MemoryID       string  `json:"memory_id"`
	Boundary       string  `json:"boundary"`
	Scope          string  `json:"scope"`
	Content        string  `json:"content"`
	ReviewAfter    int64   `json:"review_after"`
	ReviewAfterISO *string `json:"review_after_iso"`
	Applied        bool    `json:"applied"`
}

// PromotionProposal mirrors kg/memory/dreaming.py::PromotionProposal.
type PromotionProposal struct {
	MemoryID           string `json:"memory_id"`
	Boundary           string `json:"boundary"`
	Scope              string `json:"scope"`
	Kind               string `json:"kind"`
	Content            string `json:"content"`
	IndependentSources int    `json:"independent_sources"`
	Pinned             bool   `json:"pinned"`
	Reason             string `json:"reason"`
	Status             string `json:"status"`
}

// SkillProposal mirrors kg/memory/dreaming.py::SkillProposal.
type SkillProposal struct {
	Slug        string   `json:"slug"`
	Title       string   `json:"title"`
	Path        string   `json:"path"`
	TriggerTag  string   `json:"trigger_tag"`
	EntryIDs    []string `json:"entry_ids"`
	EntryTitles []string `json:"entry_titles"`
	Written     bool     `json:"written"`
}

// DreamCounts holds aggregate counts in DreamReport.
type DreamCounts struct {
	Demotions          int `json:"demotions"`
	PromotionProposals int `json:"promotion_proposals"`
	Duplicates         int `json:"duplicates"`
	Conflicts          int `json:"conflicts"`
	SkillProposals     int `json:"skill_proposals"`
	Errors             int `json:"errors"`
}

// DreamReport mirrors kg/memory/dreaming.py::DreamReport.
type DreamReport struct {
	RanAt              int64               `json:"ran_at"`
	RanAtISO           *string             `json:"ran_at_iso"`
	DryRun             bool                `json:"dry_run"`
	BoundariesScanned  []string            `json:"boundaries_scanned"`
	Counts             DreamCounts         `json:"counts"`
	Demotions          []DemotionRecord    `json:"demotions"`
	PromotionProposals []PromotionProposal `json:"promotion_proposals"`
	Duplicates         []DuplicateProposal `json:"duplicates"`
	Conflicts          []ConflictProposal  `json:"conflicts"`
	SkillProposals     []SkillProposal     `json:"skill_proposals"`
	Errors             []string            `json:"errors"`
}

// DreamOptions configures RunDream.
type DreamOptions struct {
	DBPath           string
	DryRun           bool
	Consolidate      *bool // nil defaults to true
	DemoteStale      *bool // nil defaults to true
	ProposeSkills    *bool // nil defaults to true
	MinCluster       int   // <=0 defaults to 3
	CosineThreshold  float64
	JaccardThreshold float64
	Clock            func() int64
	Lease            *LeaseSpec
	SaveReport       *bool // nil defaults to !DryRun
	Actor            string
}

func (r *DreamReport) refreshCounts() {
	r.Counts = DreamCounts{
		Demotions:          len(r.Demotions),
		PromotionProposals: len(r.PromotionProposals),
		Duplicates:         len(r.Duplicates),
		Conflicts:          len(r.Conflicts),
		SkillProposals:     len(r.SkillProposals),
		Errors:             len(r.Errors),
	}
}

func round4(v float64) float64 {
	return math.Round(v*1e4) / 1e4
}

// ── Consolidation Internals ───────────────────────────────────────────────────

type consolidationItem struct {
	id           string
	lineageID    string
	version      int
	boundary     string
	scope        string
	kind         string
	status       string
	tier         string
	pinned       bool
	content      string
	canonicalKey string
	contentSHA   string
	tokensSet    map[string]struct{}
	embedding    []float32
	createdAt    int64
	confirmedAt  *int64
}

func scanConsolidationItem(sc rowScanner) (consolidationItem, error) {
	var (
		it          consolidationItem
		pinned      int
		canonKey    sql.NullString
		rawTokens   sql.NullString
		embBlob     []byte
		embDim      sql.NullInt64
		confirmedAt sql.NullInt64
	)
	if err := sc.Scan(
		&it.id, &it.lineageID, &it.version, &it.boundary, &it.scope, &it.kind,
		&it.status, &it.tier, &pinned, &it.content, &canonKey, &it.contentSHA,
		&rawTokens, &embBlob, &embDim, &it.createdAt, &confirmedAt,
	); err != nil {
		return consolidationItem{}, err
	}
	it.pinned = pinned != 0
	if canonKey.Valid {
		it.canonicalKey = strings.ToLower(strings.TrimSpace(canonKey.String))
	}
	it.confirmedAt = nullI64(confirmedAt)

	tokStr := strings.TrimSpace(rawTokens.String)
	if tokStr == "" {
		tokStr = core.ComputeMemoryTokens(it.content)
	}
	it.tokensSet = make(map[string]struct{})
	for _, tok := range strings.Fields(tokStr) {
		if t := strings.ToLower(strings.TrimSpace(tok)); t != "" {
			it.tokensSet[t] = struct{}{}
		}
	}
	if len(embBlob) > 0 {
		exp := 0
		if embDim.Valid {
			exp = int(embDim.Int64)
		}
		if vec, err := core.DecodeVectorDim(embBlob, exp); err == nil {
			it.embedding = vec
		}
	}
	return it, nil
}

func areComparable(a, b consolidationItem) bool {
	if a.boundary != b.boundary || a.kind != b.kind {
		return false
	}
	if a.scope == b.scope {
		return true
	}
	if strings.HasPrefix(a.scope, "project:") && strings.HasPrefix(b.scope, "project:") {
		return false
	}
	return a.canonicalKey != "" && a.canonicalKey == b.canonicalKey
}

func hasNegation(text string) bool {
	norm := strings.ToLower(storemem.NormalizeContent(text))
	for _, tok := range negTokenRE.FindAllString(norm, -1) {
		if _, ok := negationTokens[tok]; ok {
			return true
		}
	}
	for _, sub := range negationSubstrings {
		if strings.Contains(norm, sub) {
			return true
		}
	}
	return false
}

func hasNegationPolarityMismatch(a, b string) bool {
	return hasNegation(a) != hasNegation(b)
}

func isNormalizedSubset(a, b string) bool {
	normA := strings.ToLower(storemem.NormalizeContent(a))
	normB := strings.ToLower(storemem.NormalizeContent(b))
	if normA == "" || normB == "" {
		return false
	}
	if normA == normB {
		return true
	}
	shorter, longer := normA, normB
	if utf8.RuneCountInString(normA) > utf8.RuneCountInString(normB) {
		shorter, longer = normB, normA
	}
	sLen := utf8.RuneCountInString(shorter)
	lLen := utf8.RuneCountInString(longer)
	if sLen < subsetMinChars {
		return false
	}
	if float64(sLen)/float64(lLen) < subsetMinRatio {
		return false
	}
	if !strings.Contains(longer, shorter) {
		return false
	}
	return !hasNegationPolarityMismatch(a, b)
}

func pairSimilarity(a, b consolidationItem) (float64, string) {
	if len(a.embedding) > 0 && len(a.embedding) == len(b.embedding) {
		return core.CosineSimilarity(a.embedding, b.embedding), "cosine"
	}
	if len(a.tokensSet) == 0 && len(b.tokensSet) == 0 {
		if a.contentSHA == b.contentSHA {
			return 1.0, "jaccard"
		}
		return 0.0, "jaccard"
	}
	inter := 0
	for k := range a.tokensSet {
		if _, ok := b.tokensSet[k]; ok {
			inter++
		}
	}
	union := len(a.tokensSet) + len(b.tokensSet) - inter
	if union == 0 {
		return 0.0, "jaccard"
	}
	return float64(inter) / float64(union), "jaccard"
}

func authoritativeLess(a, b consolidationItem) bool {
	stA, stB := 1, 1
	if a.status == "active" {
		stA = 0
	}
	if b.status == "active" {
		stB = 0
	}
	if stA != stB {
		return stA < stB
	}
	tA, tB := 1, 1
	if a.tier == "L0" {
		tA = 0
	}
	if b.tier == "L0" {
		tB = 0
	}
	if tA != tB {
		return tA < tB
	}
	pA, pB := 1, 1
	if a.pinned {
		pA = 0
	}
	if b.pinned {
		pB = 0
	}
	if pA != pB {
		return pA < pB
	}
	if a.version != b.version {
		return a.version > b.version
	}
	tsA, tsB := a.createdAt, b.createdAt
	if a.confirmedAt != nil {
		tsA = *a.confirmedAt
	}
	if b.confirmedAt != nil {
		tsB = *b.confirmedAt
	}
	if tsA != tsB {
		return tsA < tsB
	}
	return a.id <= b.id
}

func olderActiveLess(a, b consolidationItem) bool {
	tsA, tsB := a.createdAt, b.createdAt
	if a.confirmedAt != nil {
		tsA = *a.confirmedAt
	}
	if b.confirmedAt != nil {
		tsB = *b.confirmedAt
	}
	if tsA != tsB {
		return tsA < tsB
	}
	if a.createdAt != b.createdAt {
		return a.createdAt < b.createdAt
	}
	return a.id <= b.id
}

func orderPair(a, b consolidationItem) (consolidationItem, consolidationItem) {
	if authoritativeLess(a, b) {
		return a, b
	}
	return b, a
}

// ── DB Phase Helpers ──────────────────────────────────────────────────────────

func runDemotions(ctx context.Context, q sqlQuerier, conn *sql.Conn, nowTS int64, dryRun bool, actor string) ([]DemotionRecord, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT id, lineage_id, boundary, scope, content, review_after
		FROM memory_item
		WHERE status = 'active'
		  AND tier = 'L0'
		  AND pinned = 0
		  AND review_after IS NOT NULL
		  AND review_after < ?
		ORDER BY boundary ASC, review_after ASC, id ASC
	`, nowTS)
	if err != nil {
		return nil, err
	}

	type demoteCand struct {
		id, lineageID, boundary, scope, content string
		reviewAfter                             int64
	}
	var cands []demoteCand
	for rows.Next() {
		var c demoteCand
		if err := rows.Scan(&c.id, &c.lineageID, &c.boundary, &c.scope, &c.content, &c.reviewAfter); err != nil {
			_ = rows.Close()
			return nil, err
		}
		cands = append(cands, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	out := make([]DemotionRecord, 0, len(cands))
	for _, c := range cands {
		applied := false
		if !dryRun && conn != nil {
			res, err := conn.ExecContext(ctx, `
				UPDATE memory_item
				SET tier = 'L1'
				WHERE id = ? AND status = 'active' AND tier = 'L0' AND pinned = 0
			`, c.id)
			if err != nil {
				return nil, err
			}
			if n, _ := res.RowsAffected(); n == 1 {
				applied = true
				mid, lid, bnd := c.id, c.lineageID, c.boundary
				if err := appendEventTx(ctx, conn, nowTS, actor, "auto_demote_l0", &mid, &lid, &bnd, map[string]any{
					"from_tier":    "L0",
					"to_tier":      "L1",
					"review_after": c.reviewAfter,
					"scope":        c.scope,
				}); err != nil {
					return nil, err
				}
			}
		}
		ra := c.reviewAfter
		out = append(out, DemotionRecord{
			MemoryID:       c.id,
			Boundary:       c.boundary,
			Scope:          c.scope,
			Content:        c.content,
			ReviewAfter:    c.reviewAfter,
			ReviewAfterISO: tsToISO(&ra),
			Applied:        applied,
		})
	}
	return out, nil
}

func maybeFlagConflict(
	ctx context.Context,
	conn *sql.Conn,
	itemA, itemB consolidationItem,
	sameKey bool,
	reason string,
	similarity float64,
	scopeLabel string,
	nowTS int64,
	dryRun bool,
	actor string,
	flaggedIDs map[string]struct{},
) (*string, error) {
	if dryRun || conn == nil {
		return nil, nil
	}
	var target, other *consolidationItem
	switch {
	case itemA.status == "active" && itemB.status == "candidate":
		target, other = &itemB, &itemA
	case itemB.status == "active" && itemA.status == "candidate":
		target, other = &itemA, &itemB
	case itemA.status == "active" && itemB.status == "active" && sameKey:
		if olderActiveLess(itemA, itemB) {
			other, target = &itemA, &itemB
		} else {
			other, target = &itemB, &itemA
		}
	}
	if target == nil || other == nil {
		return nil, nil
	}
	if _, already := flaggedIDs[target.id]; already {
		idCopy := target.id
		return &idCopy, nil
	}
	res, err := conn.ExecContext(ctx, `
		UPDATE memory_item
		SET status = 'disputed'
		WHERE id = ? AND status IN ('candidate', 'active')
	`, target.id)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		flaggedIDs[target.id] = struct{}{}
		mid, lid, bnd := target.id, target.lineageID, target.boundary
		var ck any
		if target.canonicalKey != "" {
			ck = target.canonicalKey
		} else if other.canonicalKey != "" {
			ck = other.canonicalKey
		}
		if err := appendEventTx(ctx, conn, nowTS, actor, "dream_flag_disputed", &mid, &lid, &bnd, map[string]any{
			"conflicting_with": other.id,
			"reason":           reason,
			"similarity":       round4(similarity),
			"scope":            scopeLabel,
			"canonical_key":    ck,
		}); err != nil {
			return nil, err
		}
		idCopy := target.id
		return &idCopy, nil
	}
	return nil, nil
}

func runConsolidation(
	ctx context.Context,
	q sqlQuerier,
	conn *sql.Conn,
	nowTS int64,
	dryRun bool,
	cosThresh, jacThresh float64,
	actor string,
) ([]DuplicateProposal, []ConflictProposal, map[string]struct{}, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT
			id, lineage_id, version, boundary, scope, kind, status, tier, pinned,
			content, canonical_key, content_sha, tokens, embedding, embedding_dim,
			created_at, confirmed_at
		FROM memory_item
		WHERE status IN ('active', 'candidate')
		ORDER BY boundary ASC, kind ASC, scope ASC, created_at ASC, id ASC
	`)
	if err != nil {
		return nil, nil, nil, err
	}

	type bucketKey struct {
		boundary string
		kind     string
	}
	buckets := make(map[bucketKey][]consolidationItem)
	var keys []bucketKey
	for rows.Next() {
		it, sErr := scanConsolidationItem(rows)
		if sErr != nil {
			_ = rows.Close()
			return nil, nil, nil, sErr
		}
		bk := bucketKey{boundary: it.boundary, kind: it.kind}
		if _, ok := buckets[bk]; !ok {
			keys = append(keys, bk)
		}
		buckets[bk] = append(buckets[bk], it)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, nil, nil, err
	}
	_ = rows.Close()

	sort.Slice(keys, func(i, j int) bool {
		if keys[i].boundary != keys[j].boundary {
			return keys[i].boundary < keys[j].boundary
		}
		return keys[i].kind < keys[j].kind
	})

	duplicates := make([]DuplicateProposal, 0)
	conflicts := make([]ConflictProposal, 0)
	flaggedIDs := make(map[string]struct{})

	for _, bk := range keys {
		items := buckets[bk]
		if len(items) < 2 {
			continue
		}
		for i := 0; i < len(items); i++ {
			for j := i + 1; j < len(items); j++ {
				first := items[i]
				second := items[j]
				if !areComparable(first, second) {
					continue
				}

				sameKey := first.canonicalKey != "" && first.canonicalKey == second.canonicalKey
				sameSHA := first.contentSHA == second.contentSHA
				sim, metric := pairSimilarity(first, second)
				scopeLabel := first.scope
				if first.scope != second.scope {
					scopeLabel = first.scope + " / " + second.scope
				}

				// 1. Exact same non-empty canonical_key with different content -> ALWAYS conflict!
				if sameKey && !sameSHA {
					var itemA, itemB consolidationItem
					if first.status == "active" && second.status == "active" {
						if olderActiveLess(first, second) {
							itemA, itemB = first, second
						} else {
							itemA, itemB = second, first
						}
					} else {
						itemA, itemB = orderPair(first, second)
					}
					reason := fmt.Sprintf("同 canonical_key 冲突（%s）", first.canonicalKey)
					flaggedID, fErr := maybeFlagConflict(ctx, conn, itemA, itemB, true, reason, sim, scopeLabel, nowTS, dryRun, actor, flaggedIDs)
					if fErr != nil {
						return nil, nil, nil, fErr
					}
					conflicts = append(conflicts, ConflictProposal{
						Boundary:     itemA.boundary,
						Scope:        scopeLabel,
						Kind:         itemA.kind,
						ItemAID:      itemA.id,
						ItemBID:      itemB.id,
						ItemAContent: itemA.content,
						ItemBContent: itemB.content,
						Reason:       reason,
						Similarity:   round4(sim),
						FlaggedID:    flaggedID,
					})
					continue
				}

				// 2. Exact duplicate or very high similarity -> DuplicateProposal (NEVER auto-delete!)
				polarityMismatch := hasNegationPolarityMismatch(first.content, second.content)
				isHighSimDup := (metric == "cosine" && sim >= duplicateCosineThreshold) ||
					(metric == "jaccard" && sim >= duplicateJaccardThreshold)
				if sameSHA || (!polarityMismatch && (isHighSimDup || isNormalizedSubset(first.content, second.content))) {
					keep, dup := orderPair(first, second)
					var dupReason string
					var dupSim float64
					switch {
					case sameSHA:
						dupReason = "内容完全一致（content_sha 相同）"
						dupSim = 1.0
					case isHighSimDup:
						dupReason = fmt.Sprintf("极高相似度（%s=%.2f），建议人工合并", metric, sim)
						dupSim = sim
					default:
						dupReason = "归一化文本包含关系，建议人工合并"
						dupSim = math.Max(sim, 0.85)
					}
					duplicates = append(duplicates, DuplicateProposal{
						Boundary:         keep.boundary,
						Scope:            scopeLabel,
						Kind:             keep.kind,
						KeepID:           keep.id,
						DuplicateID:      dup.id,
						Similarity:       round4(dupSim),
						Reason:           dupReason,
						KeepContent:      keep.content,
						DuplicateContent: dup.content,
					})
					continue
				}

				// 3. Medium-high similarity (or high similarity with polarity mismatch) -> Conflict
				inConflictBand := (metric == "cosine" && sim >= cosThresh) ||
					(metric == "jaccard" && sim >= jacThresh)
				if !sameSHA && inConflictBand {
					itemA, itemB := orderPair(first, second)
					var reason string
					if polarityMismatch {
						reason = fmt.Sprintf("语义相近但极性相反（%s=%.2f）", metric, sim)
					} else {
						reason = fmt.Sprintf("高相似度但表述分歧（%s=%.2f）", metric, sim)
					}
					flaggedID, fErr := maybeFlagConflict(ctx, conn, itemA, itemB, false, reason, sim, scopeLabel, nowTS, dryRun, actor, flaggedIDs)
					if fErr != nil {
						return nil, nil, nil, fErr
					}
					conflicts = append(conflicts, ConflictProposal{
						Boundary:     itemA.boundary,
						Scope:        scopeLabel,
						Kind:         itemA.kind,
						ItemAID:      itemA.id,
						ItemBID:      itemB.id,
						ItemAContent: itemA.content,
						ItemBContent: itemB.content,
						Reason:       reason,
						Similarity:   round4(sim),
						FlaggedID:    flaggedID,
					})
				}
			}
		}
	}

	return duplicates, conflicts, flaggedIDs, nil
}

func collectPromotionProposals(
	ctx context.Context,
	q sqlQuerier,
	nowTS int64,
	cfg *core.BoundariesConfig,
	excludedIDs map[string]struct{},
) ([]PromotionProposal, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT id, lineage_id, boundary, scope, kind, status, content, pinned
		FROM memory_item
		WHERE tier = 'L1'
		  AND status IN ('candidate', 'active')
		  AND (review_after IS NULL OR review_after >= ?)
		ORDER BY pinned DESC, boundary ASC, created_at ASC, id ASC
	`, nowTS)
	if err != nil {
		return nil, err
	}

	type promoRow struct {
		id, lineageID, boundary, scope, kind, status, content string
		pinned                                                bool
	}
	var cands []promoRow
	for rows.Next() {
		var r promoRow
		var pInt int
		if err := rows.Scan(&r.id, &r.lineageID, &r.boundary, &r.scope, &r.kind, &r.status, &r.content, &pInt); err != nil {
			_ = rows.Close()
			return nil, err
		}
		r.pinned = pInt != 0
		cands = append(cands, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	proposals := make([]PromotionProposal, 0)
	for _, r := range cands {
		if _, excl := excludedIDs[r.id]; excl {
			continue
		}
		if cfg != nil {
			if pol, ok := cfg.Boundaries[r.boundary]; ok && !pol.AllowL0 {
				continue
			}
		}
		indSources, err := countIndependentSourcesQ(ctx, q, r.lineageID)
		if err != nil {
			return nil, err
		}
		var reason string
		switch {
		case indSources >= promotionMinIndependentSource && r.pinned:
			reason = fmt.Sprintf("已置顶且来自 %d 个独立用户会话印证，建议人工确认晋升至 L0", indSources)
		case indSources >= promotionMinIndependentSource:
			reason = fmt.Sprintf("来自 %d 个独立用户会话重复印证，建议人工确认晋升至 L0", indSources)
		case r.pinned:
			reason = "已置顶（pinned）但仍位于 L1，建议人工确认晋升至 L0"
		default:
			continue
		}
		proposals = append(proposals, PromotionProposal{
			MemoryID:           r.id,
			Boundary:           r.boundary,
			Scope:              r.scope,
			Kind:               r.kind,
			Content:            r.content,
			IndependentSources: indSources,
			Pinned:             r.pinned,
			Reason:             reason,
			Status:             r.status,
		})
	}

	sort.Slice(proposals, func(i, j int) bool {
		if proposals[i].Pinned != proposals[j].Pinned {
			return proposals[i].Pinned
		}
		if proposals[i].IndependentSources != proposals[j].IndependentSources {
			return proposals[i].IndependentSources > proposals[j].IndependentSources
		}
		if proposals[i].Boundary != proposals[j].Boundary {
			return proposals[i].Boundary < proposals[j].Boundary
		}
		return proposals[i].MemoryID < proposals[j].MemoryID
	})
	return proposals, nil
}

// ── Procedural Memory -> Scrubbed Skill Proposals ─────────────────────────────

type vaultProcedureEntry struct {
	entryID   string
	title     string
	entryType string
	status    string
	tags      []string
	relPath   string
	content   string
}

func slugifyText(text string, maxLen int) string {
	s := slugSepRE.ReplaceAllString(text, "-")
	var b strings.Builder
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' ||
			(r >= 0x4E00 && r <= 0x9FFF) || (r >= 0x3400 && r <= 0x4DBF) {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	out := multiHyphenRE.ReplaceAllString(b.String(), "-")
	out = strings.Trim(out, "-")
	runes := []rune(out)
	if maxLen > 0 && len(runes) > maxLen {
		trunc := string(runes[:maxLen])
		if idx := strings.LastIndex(trunc, "-"); idx > maxLen/2 {
			trunc = trunc[:idx]
		}
		out = strings.TrimRight(trunc, "-")
	}
	return out
}

func normalizeSkillTag(raw string) string {
	cleaned := strings.ToLower(strings.TrimLeft(strings.TrimSpace(raw), "#"))
	cleaned = tagNormSepRE.ReplaceAllString(cleaned, "-")
	cleaned = multiHyphenRE.ReplaceAllString(cleaned, "-")
	return strings.Trim(cleaned, "-")
}

func extractSkillTags(rawTags []string) []string {
	seen := make(map[string]struct{})
	var out []string
	for _, raw := range rawTags {
		for _, part := range tagSplitRE.Split(raw, -1) {
			tag := normalizeSkillTag(part)
			if utf8.RuneCountInString(tag) < 2 {
				continue
			}
			if _, generic := genericSkillTags[tag]; generic {
				continue
			}
			if _, dup := seen[tag]; dup {
				continue
			}
			seen[tag] = struct{}{}
			out = append(out, tag)
		}
	}
	return out
}

func scanProcedureEntries(vault string) []vaultProcedureEntry {
	var entries []vaultProcedureEntry
	for _, dirName := range skillSourceDirs {
		dirPath := filepath.Join(vault, dirName)
		info, err := os.Stat(dirPath)
		if err != nil || !info.IsDir() {
			continue
		}
		defaultType := "debug"
		if dirName == "10-Experience" {
			defaultType = "experience"
		}
		var files []string
		_ = filepath.WalkDir(dirPath, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			if d.IsDir() {
				if p != dirPath && strings.HasPrefix(d.Name(), ".") {
					return filepath.SkipDir
				}
				return nil
			}
			if strings.HasPrefix(d.Name(), ".") || !strings.HasSuffix(strings.ToLower(d.Name()), ".md") {
				return nil
			}
			files = append(files, p)
			return nil
		})
		sort.Strings(files)

		for _, mdFile := range files {
			doc, err := core.ParseFile(mdFile)
			if err != nil {
				continue
			}
			status := strings.ToLower(strings.TrimSpace(doc.Meta.Status))
			if status == "" {
				status = "draft"
			}
			if _, excl := excludedEntryStatuses[status]; excl {
				continue
			}
			tags := extractSkillTags(doc.Meta.Tags)
			if len(tags) == 0 {
				continue
			}
			stem := strings.TrimSuffix(filepath.Base(mdFile), filepath.Ext(mdFile))
			entryID := strings.TrimSpace(doc.Meta.ID)
			if entryID == "" {
				entryID = stem
			}
			title := strings.TrimSpace(doc.Meta.Title)
			if title == "" {
				title = entryID
			}
			entryType := strings.ToLower(strings.TrimSpace(doc.Meta.Type))
			if entryType == "" {
				entryType = defaultType
			}
			rel, _ := filepath.Rel(vault, mdFile)
			entries = append(entries, vaultProcedureEntry{
				entryID:   entryID,
				title:     title,
				entryType: entryType,
				status:    status,
				tags:      tags,
				relPath:   filepath.ToSlash(rel),
				content:   doc.Body,
			})
		}
	}
	return entries
}

func isCredentialLine(line string, scrubber *core.Scrubber) bool {
	if pemStartRE.MatchString(line) {
		return true
	}
	for _, r := range core.CheckSensitiveContent(line, scrubber) {
		switch r {
		case "private_key", "bearer_token", "credential_kv", "known_secret_prefix", "scanner:credential":
			return true
		}
	}
	return false
}

func scrubSkillLine(line string, scrubber *core.Scrubber, omitCredentials bool) (string, bool) {
	if omitCredentials && isCredentialLine(line, scrubber) {
		return "", false
	}
	cleaned := scrubber.Text(line)
	cleaned = winHomeRE.ReplaceAllString(cleaned, "~")
	cleaned = unixHomeRE.ReplaceAllString(cleaned, "~")
	if len(scrubber.Scanner.Scan(cleaned)) > 0 {
		cleaned = scrubber.Scanner.Redact(cleaned)
	}
	if len(scrubber.Scanner.Scan(cleaned)) > 0 ||
		pemStartRE.MatchString(cleaned) ||
		unixHomeRE.MatchString(cleaned) ||
		winHomeRE.MatchString(cleaned) {
		return "", false
	}
	for _, r := range core.CheckSensitiveContent(cleaned, scrubber) {
		if r == "known_secret_prefix" || r == "private_key" {
			return "", false
		}
	}
	return cleaned, true
}

func scrubSkillMarkdown(text, vault string) string {
	scrubber := core.ScrubberFor(vault)
	baseline := core.NewScanner()

	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	out := make([]string, 0, len(lines))
	inPEM := false
	inFM := false
	fmSeen := false

	for idx, rawLine := range lines {
		stripped := strings.TrimSpace(rawLine)
		if idx == 0 && stripped == "---" {
			inFM = true
			fmSeen = true
			out = append(out, "---")
			continue
		}
		if inFM && stripped == "---" {
			inFM = false
			out = append(out, "---")
			continue
		}
		if pemStartRE.MatchString(rawLine) {
			inPEM = true
			continue
		}
		if inPEM {
			if pemEndRE.MatchString(rawLine) {
				inPEM = false
			}
			continue
		}

		cleaned, ok := scrubSkillLine(rawLine, scrubber, !inFM)
		if !ok {
			if inFM && strings.Contains(rawLine, ":") {
				k, _, _ := strings.Cut(rawLine, ":")
				out = append(out, k+": '[已脱敏]'")
			}
			continue
		}
		if len(baseline.Scan(cleaned)) > 0 {
			cleaned = baseline.Redact(cleaned)
		}
		if len(baseline.Scan(cleaned)) > 0 {
			if !inFM {
				continue
			}
			cleaned = "[已脱敏]"
		}
		out = append(out, cleaned)
	}

	result := strings.TrimRight(strings.Join(out, "\n"), "\n") + "\n"
	if len(scrubber.Scanner.Scan(result)) > 0 {
		result = scrubber.Scanner.Redact(result)
	}
	if len(baseline.Scan(result)) > 0 {
		result = baseline.Redact(result)
	}
	result = unixHomeRE.ReplaceAllString(winHomeRE.ReplaceAllString(result, "~"), "~")
	if fmSeen && !strings.HasPrefix(result, "---\n") {
		result = "---\n" + result
	}
	return result
}

func extractSectionBullets(body string, keywords []string, maxItems int) []string {
	lines := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	inTarget := false
	inFence := false
	var extracted []string

	for _, raw := range lines {
		stripped := strings.TrimSpace(raw)
		if strings.HasPrefix(stripped, "```") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		if strings.HasPrefix(stripped, "#") {
			heading := strings.ToLower(strings.TrimSpace(strings.TrimLeft(stripped, "#")))
			inTarget = false
			for _, kw := range keywords {
				if strings.Contains(heading, kw) {
					inTarget = true
					break
				}
			}
			continue
		}
		if !inTarget || stripped == "" {
			continue
		}
		if strings.HasPrefix(stripped, "|") || strings.HasPrefix(stripped, "---") || strings.HasPrefix(stripped, "<!--") {
			continue
		}
		bullet := strings.TrimSpace(bulletLeadRE.ReplaceAllString(stripped, ""))
		if runes := []rune(bullet); len(runes) >= 4 {
			if len(runes) > 220 {
				bullet = string(runes[:220])
			}
			extracted = append(extracted, bullet)
			if len(extracted) >= maxItems {
				break
			}
		}
	}
	return extracted
}

func extractFallbackPoints(body string, maxItems int) []string {
	lines := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	inFence := false
	var points []string
	for _, raw := range lines {
		stripped := strings.TrimSpace(raw)
		if strings.HasPrefix(stripped, "```") {
			inFence = !inFence
			continue
		}
		if inFence || stripped == "" ||
			strings.HasPrefix(stripped, "#") ||
			strings.HasPrefix(stripped, "|") ||
			strings.HasPrefix(stripped, "---") ||
			strings.HasPrefix(stripped, "<!--") ||
			strings.HasPrefix(stripped, ">") {
			continue
		}
		bullet := strings.TrimSpace(bulletLeadRE.ReplaceAllString(stripped, ""))
		if runes := []rune(bullet); len(runes) >= 6 {
			if len(runes) > 220 {
				bullet = string(runes[:220])
			}
			points = append(points, bullet)
			if len(points) >= maxItems {
				break
			}
		}
	}
	return points
}

func skillProposalsRoot(vault string) string {
	return filepath.Clean(filepath.Join(vault, ".kg", "memory", "skill-proposals"))
}

// AssertSafeSkillPath ensures targetPath stays strictly inside `<vault>/.kg/memory/skill-proposals/`
// and never writes into `~/.agents/skills/` or vault entry folders.
func AssertSafeSkillPath(vault, targetPath string) (string, error) {
	resolvedVault := resolvePathWithSymlinks(vault)
	propRoot := skillProposalsRoot(resolvedVault)
	resolvedTarget := resolvePathWithSymlinks(targetPath)

	if resolvedTarget == propRoot || !pathWithinDir(resolvedTarget, propRoot) {
		return "", fmt.Errorf("%w: Skill 草案路径越界：必须位于 %s 内部，实际为 %s", ErrBoundaryViolation, propRoot, resolvedTarget)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		agentsSkills := resolvePathWithSymlinks(filepath.Join(home, ".agents", "skills"))
		if pathWithinDir(resolvedTarget, agentsSkills) {
			return "", fmt.Errorf("%w: 禁止将 Skill 草案直接写入 ~/.agents/skills/", ErrBoundaryViolation)
		}
	}
	for _, entryDir := range core.VaultEntryDirs {
		forbidden := filepath.Clean(filepath.Join(resolvedVault, entryDir))
		if pathWithinDir(resolvedTarget, forbidden) {
			return "", fmt.Errorf("%w: 禁止将 Skill 草案写入知识库条目目录：%s", ErrBoundaryViolation, entryDir)
		}
	}
	return resolvedTarget, nil
}

type skillFrontmatterYAML struct {
	Name          string   `yaml:"name"`
	Description   string   `yaml:"description"`
	GeneratedBy   string   `yaml:"generated_by"`
	Status        string   `yaml:"status"`
	TriggerTag    string   `yaml:"trigger_tag"`
	SourceEntries []string `yaml:"source_entries"`
}

func renderSkillDraft(vault, slug, tag string, entries []vaultProcedureEntry) (string, string, []string) {
	scrubber := core.ScrubberFor(vault)
	cleanShort := func(text, fallback string) string {
		cleaned, ok := scrubSkillLine(text, scrubber, true)
		if !ok || strings.TrimSpace(cleaned) == "" {
			return fallback
		}
		return strings.TrimSpace(cleaned)
	}

	safeTag := cleanShort(tag, slug)
	title := safeTag + " 实践与排障技能草案"
	typeSet := make(map[string]struct{})
	entryIDs := make([]string, 0, len(entries))
	for _, e := range entries {
		typeSet[e.entryType] = struct{}{}
		entryIDs = append(entryIDs, e.entryID)
	}
	types := make([]string, 0, len(typeSet))
	for t := range typeSet {
		types = append(types, t)
	}
	sort.Strings(types)
	typeLabel := strings.Join(types, " / ")

	description := fmt.Sprintf(
		"基于 %d 篇知识库 %s 条目（标签：%s）自动整理的操作与排障技能草案，供人工复核后启用。",
		len(entries), typeLabel, safeTag,
	)

	fmBytes, _ := yaml.Marshal(skillFrontmatterYAML{
		Name:          slug,
		Description:   description,
		GeneratedBy:   "kg-dream",
		Status:        "proposal",
		TriggerTag:    safeTag,
		SourceEntries: entryIDs,
	})

	var (
		prereqs       []string
		steps         []string
		verifications []string
		scrubTitles   = make([]string, 0, len(entries))
	)
	containsStr := func(list []string, val string) bool {
		for _, x := range list {
			if x == val {
				return true
			}
		}
		return false
	}

	for _, e := range entries {
		cleanTitle := cleanShort(e.title, e.entryID)
		scrubTitles = append(scrubTitles, cleanTitle)

		for _, item := range extractSectionBullets(e.content, prereqHeadingKeywords, 2) {
			if cleaned, ok := scrubSkillLine(item, scrubber, true); ok && cleaned != "" && !containsStr(prereqs, cleaned) {
				prereqs = append(prereqs, cleaned)
			}
		}
		eSteps := extractSectionBullets(e.content, stepHeadingKeywords, 3)
		if len(eSteps) == 0 {
			eSteps = extractFallbackPoints(e.content, 2)
		}
		for _, item := range eSteps {
			if cleaned, ok := scrubSkillLine(item, scrubber, true); ok && cleaned != "" {
				labeled := fmt.Sprintf("[%s] %s", cleanTitle, cleaned)
				if !containsStr(steps, labeled) {
					steps = append(steps, labeled)
				}
			}
		}
		for _, item := range extractSectionBullets(e.content, verifyHeadingKeywords, 2) {
			if cleaned, ok := scrubSkillLine(item, scrubber, true); ok && cleaned != "" && !containsStr(verifications, cleaned) {
				verifications = append(verifications, cleaned)
			}
		}
	}

	if len(prereqs) == 0 {
		prereqs = []string{
			fmt.Sprintf("确认当前任务涉及 `%s` 相关场景，并明确目标仓库、环境与变更边界。", safeTag),
			"执行任何写操作前先备份或以只读/预演方式核对当前状态。",
		}
	}
	if len(steps) == 0 {
		steps = []string{
			fmt.Sprintf("对照来源条目逐项排查 `%s` 已知坑点与标准操作流程。", safeTag),
			"定位根因后再执行最小范围变更，避免跳过前置校验。",
		}
	}
	if len(verifications) == 0 {
		verifications = []string{
			"复核关键命令退出码、测试结果或日志输出，确认现象已消除且无回归。",
			"如沉淀出新的通用结论，反向更新来源条目或知识库记录。",
		}
	}

	lines := []string{
		"---",
		strings.TrimRight(string(fmBytes), "\n"),
		"---",
		"",
		"# " + title,
		"",
		"> 本文件由 `kg-dream` 自动聚合生成（`status: proposal`），人工审阅确认前不会自动生效。",
		"",
		"## 适用场景",
		"",
		fmt.Sprintf("- 触发主题标签：`%s`（聚类自 %d 篇 `%s` 条目）", safeTag, len(entries), typeLabel),
	}
	for i, e := range entries {
		lines = append(lines, fmt.Sprintf("- 覆盖案例：%s（`%s` / `%s`）", scrubTitles[i], e.entryType, e.status))
	}
	lines = append(lines, "", "## 前置条件", "")
	for i, item := range prereqs {
		if i >= 6 {
			break
		}
		lines = append(lines, "- "+item)
	}
	lines = append(lines, "", "## 核心操作步骤 / 排查清单", "")
	for i, item := range steps {
		if i >= 12 {
			break
		}
		lines = append(lines, fmt.Sprintf("%d. %s", i+1, item))
	}
	lines = append(lines, "", "## 验证判据", "")
	for i, item := range verifications {
		if i >= 6 {
			break
		}
		lines = append(lines, "- [ ] "+item)
	}
	lines = append(lines, "", "## 来源条目引用", "")
	for i, e := range entries {
		lines = append(lines, fmt.Sprintf("- `[[%s]]` — %s (`%s`)", e.entryID, scrubTitles[i], e.relPath))
	}

	rawDoc := strings.TrimRight(strings.Join(lines, "\n"), "\n") + "\n"
	scrubbed := scrubSkillMarkdown(rawDoc, vault)
	return title, scrubbed, scrubTitles
}

func proposeSkills(vault string, dryRun bool, minCluster int) ([]SkillProposal, error) {
	entries := scanProcedureEntries(vault)
	if len(entries) == 0 {
		return []SkillProposal{}, nil
	}
	byTag := make(map[string][]vaultProcedureEntry)
	for _, e := range entries {
		for _, tag := range e.tags {
			byTag[tag] = append(byTag[tag], e)
		}
	}

	threshold := minCluster
	if threshold < 1 {
		threshold = 1
	}

	type tagCluster struct {
		tag     string
		entries []vaultProcedureEntry
	}
	var clusters []tagCluster
	for tag, list := range byTag {
		if len(list) < threshold {
			continue
		}
		sorted := append([]vaultProcedureEntry(nil), list...)
		sort.Slice(sorted, func(i, j int) bool {
			pi, ok := statusPriority[sorted[i].status]
			if !ok {
				pi = 9
			}
			pj, ok := statusPriority[sorted[j].status]
			if !ok {
				pj = 9
			}
			if pi != pj {
				return pi < pj
			}
			return sorted[i].entryID < sorted[j].entryID
		})
		clusters = append(clusters, tagCluster{tag: tag, entries: sorted})
	}
	sort.Slice(clusters, func(i, j int) bool {
		if len(clusters[i].entries) != len(clusters[j].entries) {
			return len(clusters[i].entries) > len(clusters[j].entries)
		}
		return clusters[i].tag < clusters[j].tag
	})

	propRoot := skillProposalsRoot(vault)
	seenEntrySets := make(map[string]struct{})
	usedSlugs := make(map[string]struct{})
	proposals := make([]SkillProposal, 0)

	for _, cl := range clusters {
		ids := make([]string, len(cl.entries))
		for i, e := range cl.entries {
			ids[i] = e.entryID
		}
		sortedIDs := append([]string(nil), ids...)
		sort.Strings(sortedIDs)
		setKey := strings.Join(sortedIDs, "\x00")
		if _, dup := seenEntrySets[setKey]; dup {
			continue
		}
		seenEntrySets[setKey] = struct{}{}

		baseSlug := slugifyText(cl.tag, 48)
		if baseSlug == "" || baseSlug == "." || baseSlug == ".." {
			continue
		}
		slug := baseSlug
		suffix := 2
		for {
			if _, used := usedSlugs[slug]; !used {
				break
			}
			slug = fmt.Sprintf("%s-%d", baseSlug, suffix)
			suffix++
		}
		usedSlugs[slug] = struct{}{}

		targetPath, err := AssertSafeSkillPath(vault, filepath.Join(propRoot, slug, "SKILL.md"))
		if err != nil {
			return nil, err
		}
		relPath, _ := filepath.Rel(vault, targetPath)
		relPath = filepath.ToSlash(relPath)

		title, scrubbedMD, scrubbedTitles := renderSkillDraft(vault, slug, cl.tag, cl.entries)
		written := false
		if !dryRun {
			if err := atomicWriteFile(targetPath, []byte(scrubbedMD), 0o600); err != nil {
				return nil, err
			}
			written = true
		}
		proposals = append(proposals, SkillProposal{
			Slug:        slug,
			Title:       title,
			Path:        relPath,
			TriggerTag:  cl.tag,
			EntryIDs:    ids,
			EntryTitles: scrubbedTitles,
			Written:     written,
		})
	}
	return proposals, nil
}

// ── Report Persistence & Read-Only Queries ────────────────────────────────────

func dreamDir(vault string) string {
	return filepath.Clean(filepath.Join(vault, ".kg", "memory", "dream"))
}

func saveDreamReport(vault string, report *DreamReport) (string, error) {
	dir := dreamDir(vault)
	raw, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return "", err
	}
	raw = append(raw, '\n')
	stamp := time.Unix(report.RanAt, 0).UTC().Format("20060102-150405")
	archivePath := filepath.Join(dir, fmt.Sprintf("dream-%s.json", stamp))
	latestPath := filepath.Join(dir, "latest.json")
	if err := atomicWriteFile(archivePath, raw, 0o600); err != nil {
		return "", err
	}
	if err := atomicWriteFile(latestPath, raw, 0o600); err != nil {
		return "", err
	}
	return latestPath, nil
}

// LoadLatestDream reads `<vault>/.kg/memory/dream/latest.json` read-only, or returns nil if absent.
func LoadLatestDream(vault string) map[string]any {
	paths := core.VaultPaths(vault)
	raw, err := os.ReadFile(filepath.Join(dreamDir(paths.VaultRoot), "latest.json"))
	if err != nil {
		return nil
	}
	var parsed map[string]any
	if json.Unmarshal(raw, &parsed) != nil {
		return nil
	}
	return parsed
}

// ListSkillProposals lists drafted `SKILL.md` proposals under `.kg/memory/skill-proposals/` read-only.
func ListSkillProposals(vault string) []map[string]any {
	paths := core.VaultPaths(vault)
	resolvedVault := paths.VaultRoot
	if realV, err := filepath.EvalSymlinks(resolvedVault); err == nil {
		resolvedVault = filepath.Clean(realV)
	}
	root := skillProposalsRoot(resolvedVault)
	entries, err := os.ReadDir(root)
	if err != nil {
		return []map[string]any{}
	}

	scrubber := core.ScrubberFor(resolvedVault)
	cleanField := func(val any, def string) string {
		text := def
		if val != nil {
			if s := strings.TrimSpace(fmt.Sprint(val)); s != "" && s != "<nil>" {
				text = s
			}
		}
		if cleaned, ok := scrubSkillLine(text, scrubber, true); ok && strings.TrimSpace(cleaned) != "" {
			return strings.TrimSpace(cleaned)
		}
		return def
	}

	var dirs []string
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			dirs = append(dirs, e.Name())
		}
	}
	sort.Strings(dirs)

	results := make([]map[string]any, 0)
	for _, name := range dirs {
		skillFile := filepath.Join(root, name, "SKILL.md")
		fi, statErr := os.Stat(skillFile)
		if statErr != nil || fi.IsDir() {
			continue
		}
		safeFile, safeErr := AssertSafeSkillPath(resolvedVault, skillFile)
		if safeErr != nil {
			continue
		}
		rawBytes, readErr := os.ReadFile(safeFile)
		if readErr != nil {
			continue
		}
		scrubbedMD := scrubSkillMarkdown(string(rawBytes), resolvedVault)
		doc, parseErr := core.ParseDocument([]byte(scrubbedMD))
		meta := map[string]any{}
		body := scrubbedMD
		if parseErr == nil {
			if doc.Meta.Raw != nil {
				meta = doc.Meta.Raw
			}
			body = doc.Body
		}

		title := name
		for _, ln := range strings.Split(body, "\n") {
			trimmed := strings.TrimSpace(ln)
			if strings.HasPrefix(trimmed, "# ") {
				if t := strings.TrimSpace(trimmed[2:]); t != "" {
					title = t
				}
				break
			}
		}

		sourceEntries := make([]string, 0)
		if rawSrc, ok := meta["source_entries"].([]any); ok {
			for _, elem := range rawSrc {
				if ce := cleanField(elem, ""); ce != "" {
					sourceEntries = append(sourceEntries, ce)
				}
			}
		}

		var previewParts []string
		for _, ln := range strings.Split(body, "\n") {
			trimmed := strings.TrimSpace(ln)
			if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ">") {
				continue
			}
			previewParts = append(previewParts, trimmed)
			if len(previewParts) >= 3 {
				break
			}
		}
		preview := strings.Join(previewParts, " ")
		if runes := []rune(preview); len(runes) > 240 {
			preview = string(runes[:240])
		}

		upd := fi.ModTime().Unix()
		relPath, _ := filepath.Rel(resolvedVault, safeFile)
		results = append(results, map[string]any{
			"slug":           name,
			"name":           cleanField(meta["name"], name),
			"title":          cleanField(title, name),
			"description":    cleanField(meta["description"], ""),
			"status":         cleanField(meta["status"], "proposal"),
			"generated_by":   cleanField(meta["generated_by"], "kg-dream"),
			"trigger_tag":    cleanField(meta["trigger_tag"], name),
			"source_entries": sourceEntries,
			"path":           filepath.ToSlash(relPath),
			"updated_at":     upd,
			"updated_at_iso": tsToISO(&upd),
			"preview":        preview,
			"content":        scrubbedMD,
		})
	}
	return results
}

// ── Main Dreaming Entrypoint ──────────────────────────────────────────────────

// RunDream runs offline memory consolidation, stale non-pinned L0 demotion,
// L0 promotion proposals (suggestions only — NEVER auto-promotes!), and scrubbed
// SKILL.md drafting with 100% parity to `kg/memory/dreaming.py::run_dream`.
func RunDream(ctx context.Context, vault string, opts DreamOptions) (*DreamReport, error) {
	paths := core.VaultPaths(vault)
	resolvedVault := paths.VaultRoot
	if realV, err := filepath.EvalSymlinks(resolvedVault); err == nil {
		resolvedVault = filepath.Clean(realV)
	}
	dbPath := opts.DBPath
	if strings.TrimSpace(dbPath) == "" {
		dbPath = filepath.Join(resolvedVault, ".kg", "memory", "memory.db")
	}

	nowTS := time.Now().Unix()
	if opts.Clock != nil {
		nowTS = opts.Clock()
	}
	consolidate := true
	if opts.Consolidate != nil {
		consolidate = *opts.Consolidate
	}
	demoteStale := true
	if opts.DemoteStale != nil {
		demoteStale = *opts.DemoteStale
	}
	proposeSkillsFlag := true
	if opts.ProposeSkills != nil {
		proposeSkillsFlag = *opts.ProposeSkills
	}
	minCluster := opts.MinCluster
	if minCluster <= 0 {
		minCluster = 3
	}
	cosThresh := opts.CosineThreshold
	if cosThresh <= 0 {
		cosThresh = defaultConflictCosineThresh
	}
	jacThresh := opts.JaccardThreshold
	if jacThresh <= 0 {
		jacThresh = defaultConflictJaccardThresh
	}
	actor := strings.TrimSpace(opts.Actor)
	if actor == "" {
		actor = "dream"
	}

	report := &DreamReport{
		RanAt:              nowTS,
		RanAtISO:           tsToISO(&nowTS),
		DryRun:             opts.DryRun,
		BoundariesScanned:  []string{},
		Demotions:          []DemotionRecord{},
		PromotionProposals: []PromotionProposal{},
		Duplicates:         []DuplicateProposal{},
		Conflicts:          []ConflictProposal{},
		SkillProposals:     []SkillProposal{},
		Errors:             []string{},
	}

	boundariesCfg, cfgErr := core.LoadBoundariesConfig(resolvedVault)
	if cfgErr != nil {
		boundariesCfg = &core.BoundariesConfig{Boundaries: make(map[string]core.BoundaryPolicy)}
		report.Errors = append(report.Errors, fmt.Sprintf("boundaries.yaml 解析失败：%v", cfgErr))
	}

	// 1. Database phase
	if opts.DryRun {
		roStore, openErr := storemem.OpenReadOnly(ctx, dbPath)
		if openErr != nil {
			if errors.Is(openErr, os.ErrNotExist) {
				if opts.Lease != nil {
					return nil, fmt.Errorf("%w: 记忆数据库不存在，无法校验任务租约", ErrVersionConflict)
				}
			} else {
				return nil, openErr
			}
		} else {
			defer roStore.Close()
			if opts.Lease != nil {
				ok, err := verifyLeaseQ(ctx, roStore.DB(), opts.Lease)
				if err != nil {
					return nil, err
				}
				if !ok {
					return nil, fmt.Errorf("%w: 任务 #%d 租约已失效，拒绝执行 dream 预演（owner=%q, generation=%d）",
						ErrVersionConflict, opts.Lease.JobID, opts.Lease.Owner, opts.Lease.Generation)
				}
			}
			bScanned, err := distinctBoundaries(ctx, roStore.DB())
			if err != nil {
				return nil, err
			}
			report.BoundariesScanned = bScanned
			if demoteStale {
				dems, err := runDemotions(ctx, roStore.DB(), nil, nowTS, true, actor)
				if err != nil {
					return nil, err
				}
				report.Demotions = dems
			}
			flagged := make(map[string]struct{})
			if consolidate {
				dups, confs, fl, err := runConsolidation(ctx, roStore.DB(), nil, nowTS, true, cosThresh, jacThresh, actor)
				if err != nil {
					return nil, err
				}
				report.Duplicates = dups
				report.Conflicts = confs
				flagged = fl
			}
			promos, err := collectPromotionProposals(ctx, roStore.DB(), nowTS, boundariesCfg, flagged)
			if err != nil {
				return nil, err
			}
			report.PromotionProposals = promos
		}
	} else {
		dbExists := dbPath == ":memory:"
		if !dbExists {
			if _, statErr := os.Stat(dbPath); statErr == nil {
				dbExists = true
			}
		}
		if dbExists || opts.Lease != nil {
			rwStore, openErr := storemem.Open(ctx, dbPath)
			if openErr != nil {
				return nil, openErr
			}
			defer rwStore.Close()

			txErr := core.WithImmediateTx(ctx, rwStore.DB(), func(ctx context.Context, conn *sql.Conn) error {
				if opts.Lease != nil {
					ok, err := verifyLeaseQ(ctx, conn, opts.Lease)
					if err != nil {
						return err
					}
					if !ok {
						return fmt.Errorf("%w: 任务 #%d 租约已失效，拒绝执行 dream（owner=%q, generation=%d）",
							ErrVersionConflict, opts.Lease.JobID, opts.Lease.Owner, opts.Lease.Generation)
					}
				}
				bScanned, err := distinctBoundaries(ctx, conn)
				if err != nil {
					return err
				}
				report.BoundariesScanned = bScanned
				if demoteStale {
					dems, err := runDemotions(ctx, conn, conn, nowTS, false, actor)
					if err != nil {
						return err
					}
					report.Demotions = dems
				}
				flagged := make(map[string]struct{})
				if consolidate {
					dups, confs, fl, err := runConsolidation(ctx, conn, conn, nowTS, false, cosThresh, jacThresh, actor)
					if err != nil {
						return err
					}
					report.Duplicates = dups
					report.Conflicts = confs
					flagged = fl
				}
				promos, err := collectPromotionProposals(ctx, conn, nowTS, boundariesCfg, flagged)
				if err != nil {
					return err
				}
				report.PromotionProposals = promos
				return nil
			})
			if txErr != nil {
				return nil, txErr
			}
		}
	}

	// 2. Procedural memory -> scrubbed SKILL.md drafts
	if proposeSkillsFlag {
		skills, sErr := proposeSkills(resolvedVault, opts.DryRun, minCluster)
		if sErr != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("技能草案生成失败：%v", sErr))
		} else {
			report.SkillProposals = skills
		}
	}

	report.refreshCounts()

	// 3. Persist latest.json + timestamped archive when applying or explicitly requested.
	shouldSave := !opts.DryRun
	if opts.SaveReport != nil {
		shouldSave = *opts.SaveReport
	}
	if shouldSave {
		if _, err := saveDreamReport(resolvedVault, report); err != nil {
			return nil, err
		}
	}

	return report, nil
}

func distinctBoundaries(ctx context.Context, q sqlQuerier) ([]string, error) {
	rows, err := q.QueryContext(ctx, "SELECT DISTINCT boundary FROM memory_item ORDER BY boundary ASC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]string, 0)
	for rows.Next() {
		var b string
		if err := rows.Scan(&b); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// FormatDreamAutoloop formats the exact single-line Chinese agent-autoloop receipt
// matching Python `kg/memory/dreaming.py::format_dream_autoloop` and live hub.db state.
func FormatDreamAutoloop(report *DreamReport) string {
	if report == nil ||
		(len(report.Demotions) == 0 &&
			len(report.PromotionProposals) == 0 &&
			len(report.Duplicates) == 0 &&
			len(report.Conflicts) == 0 &&
			len(report.SkillProposals) == 0 &&
			len(report.Errors) == 0) {
		return "没事可做：本次 Dreaming 未发现待降级、冲突、晋升或技能草案"
	}
	if report.DryRun {
		return fmt.Sprintf(
			"Dreaming 预演：待降级 %d，L0 晋升建议 %d，重复 %d，冲突 %d，技能草案 %d，错误 %d",
			len(report.Demotions),
			len(report.PromotionProposals),
			len(report.Duplicates),
			len(report.Conflicts),
			len(report.SkillProposals),
			len(report.Errors),
		)
	}
	demotedApplied := 0
	for _, d := range report.Demotions {
		if d.Applied {
			demotedApplied++
		}
	}
	flaggedConflicts := 0
	for _, c := range report.Conflicts {
		if c.FlaggedID != nil && *c.FlaggedID != "" {
			flaggedConflicts++
		}
	}
	writtenSkills := 0
	for _, s := range report.SkillProposals {
		if s.Written {
			writtenSkills++
		}
	}
	return fmt.Sprintf(
		"Dreaming 完成：降级 %d/%d，L0 晋升建议 %d，重复 %d，冲突标争议 %d/%d，技能草案 %d/%d，错误 %d",
		demotedApplied, len(report.Demotions),
		len(report.PromotionProposals),
		len(report.Duplicates),
		flaggedConflicts, len(report.Conflicts),
		writtenSkills, len(report.SkillProposals),
		len(report.Errors),
	)
}
