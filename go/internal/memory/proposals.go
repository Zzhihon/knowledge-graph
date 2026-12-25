package memory

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	storemem "github.com/Zzhihon/knowledge-graph/go/internal/store/memory"
)

var (
	proposalProjectSlugRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	userRequiredKinds     = map[string]struct{}{"preference": {}, "rule": {}}
)

// ProposalIngestReport mirrors kg/memory/proposals.py::ProposalIngestReport.
type ProposalIngestReport struct {
	BatchID                  string                  `json:"batch_id"`
	Path                     string                  `json:"path"`
	DryRun                   bool                    `json:"dry_run"`
	Total                    int                     `json:"total"`
	Created                  int                     `json:"created"`
	DeduplicatedOriginsAdded int                     `json:"deduplicated_origins_added"`
	SkippedDuplicate         int                     `json:"skipped_duplicate"`
	SkippedNonUser           int                     `json:"skipped_non_user"`
	SkippedBoundary          int                     `json:"skipped_boundary"`
	SkippedSensitive         int                     `json:"skipped_sensitive"`
	SkippedTombstoned        int                     `json:"skipped_tombstoned"`
	Errors                   []string                `json:"errors"`
	Records                  []storemem.MemoryRecord `json:"records"`
	Decisions                []map[string]any        `json:"decisions"`
}

// IngestOptions configures IngestProposals.
type IngestOptions struct {
	DryRun bool
	Lease  *LeaseSpec
}

// ParseProposalBatchStrict strictly validates a `proposals.json` document with 100%
// parity to Pydantic's `ProposalBatch` (`extra="forbid"`, required `batch_id`,
// required non-null `proposals`, required `origins[*].session_id`, no trailing tokens).
func ParseProposalBatchStrict(raw []byte) (*storemem.ProposalBatch, error) {
	// First check top-level JSON structure for required keys & non-null array / origin session_id.
	var topObj map[string]json.RawMessage
	decRaw := json.NewDecoder(bytes.NewReader(raw))
	if err := decRaw.Decode(&topObj); err != nil {
		return nil, fmt.Errorf("%w: invalid JSON: %v", ErrSchemaValidation, err)
	}
	// Reject trailing tokens after the JSON object.
	var extra any
	if err := decRaw.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("%w: trailing data after JSON object", ErrSchemaValidation)
	}
	if topObj == nil {
		return nil, fmt.Errorf("%w: proposals payload must be a JSON object", ErrSchemaValidation)
	}
	rawBatchID, hasBatch := topObj["batch_id"]
	if !hasBatch || bytes.Equal(bytes.TrimSpace(rawBatchID), []byte("null")) {
		return nil, fmt.Errorf("%w: missing required field batch_id", ErrSchemaValidation)
	}
	rawProposals, hasProposals := topObj["proposals"]
	if !hasProposals || bytes.Equal(bytes.TrimSpace(rawProposals), []byte("null")) {
		return nil, fmt.Errorf("%w: missing required field proposals", ErrSchemaValidation)
	}
	var rawPropElems []map[string]json.RawMessage
	if err := json.Unmarshal(rawProposals, &rawPropElems); err != nil {
		return nil, fmt.Errorf("%w: proposals must be a JSON array of objects: %v", ErrSchemaValidation, err)
	}
	for i, propMap := range rawPropElems {
		if propMap == nil {
			return nil, fmt.Errorf("%w: proposals[%d] must be an object", ErrSchemaValidation, i)
		}
		if rawOrigins, hasOrigins := propMap["origins"]; hasOrigins && !bytes.Equal(bytes.TrimSpace(rawOrigins), []byte("null")) {
			var originObjs []map[string]json.RawMessage
			if err := json.Unmarshal(rawOrigins, &originObjs); err != nil {
				return nil, fmt.Errorf("%w: proposals[%d].origins must be an array: %v", ErrSchemaValidation, i, err)
			}
			for j, origMap := range originObjs {
				if origMap == nil {
					return nil, fmt.Errorf("%w: proposals[%d].origins[%d] must be an object", ErrSchemaValidation, i, j)
				}
				rawSID, hasSID := origMap["session_id"]
				if !hasSID || bytes.Equal(bytes.TrimSpace(rawSID), []byte("null")) {
					return nil, fmt.Errorf("%w: proposals[%d].origins[%d].session_id is required", ErrSchemaValidation, i, j)
				}
			}
		}
	}

	// Delegate strict DisallowUnknownFields + content/kind/role/length checks to store/memory.
	batch, err := storemem.ParseProposalBatch(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSchemaValidation, err)
	}
	// Strip optional string pointer fields matching Pydantic _strip_optional.
	for i := range batch.Proposals {
		p := &batch.Proposals[i]
		p.CWD = cleanOptStr(p.CWD)
		p.Project = cleanOptStr(p.Project)
		p.Scope = cleanOptStr(p.Scope)
		p.CanonicalKey = cleanOptStr(p.CanonicalKey)
		p.EvidenceRef = cleanOptStr(p.EvidenceRef)
		p.ValidFrom = cleanOptStr(p.ValidFrom)
		p.ValidUntil = cleanOptStr(p.ValidUntil)
		p.IdempotencyKey = cleanOptStr(p.IdempotencyKey)
	}
	return batch, nil
}

func hasInteractiveUserOrigin(origins []storemem.ProposalOrigin) bool {
	for _, o := range origins {
		if o.Role == "user" && !o.Headless && strings.TrimSpace(o.SessionID) != "" {
			return true
		}
	}
	return false
}

func toOriginRecords(origins []storemem.ProposalOrigin) []storemem.OriginRecord {
	out := make([]storemem.OriginRecord, 0, len(origins))
	for _, o := range origins {
		quoteSHA := ""
		if o.Quote != "" {
			sum := sha256.Sum256([]byte(strings.ToLower(storemem.NormalizeContent(o.Quote))))
			quoteSHA = hex.EncodeToString(sum[:])
		}
		out = append(out, storemem.OriginRecord{
			Source:    o.Source,
			SessionID: o.SessionID,
			Locator:   o.Locator,
			Role:      o.Role,
			QuoteSHA:  quoteSHA,
			Verified:  false,
		})
	}
	return out
}

func resolveProjectBoundary(projectSlug string, cfg *core.BoundariesConfig) *core.BoundaryMatch {
	if cfg == nil || !proposalProjectSlugRE.MatchString(projectSlug) {
		return nil
	}
	matched := make(map[string]*core.BoundaryMatch)
	for _, policy := range cfg.Boundaries {
		for _, root := range policy.Roots {
			if root.Exact {
				continue
			}
			if root.Container {
				cand := filepath.Join(root.Path, projectSlug)
				info, err := os.Stat(cand)
				if err != nil || !info.IsDir() {
					continue
				}
				resolved := storemem.ResolveCWD(cand, cfg)
				if resolved != nil && resolved.Boundary == policy.Name && resolved.Project == projectSlug {
					matched[policy.Name] = resolved
				}
			} else if filepath.Base(root.Path) == projectSlug {
				resolved := storemem.ResolveCWD(root.Path, cfg)
				if resolved != nil && resolved.Boundary == policy.Name {
					matched[policy.Name] = resolved
				}
			}
		}
	}
	if len(matched) != 1 {
		return nil
	}
	for _, m := range matched {
		return m
	}
	return nil
}

func resolveProposalTarget(p storemem.MemoryProposal, cfg *core.BoundariesConfig) (string, string, bool) {
	var (
		match          *core.BoundaryMatch
		requestedScope string
	)
	if p.Scope != nil {
		requestedScope = *p.Scope
	}

	if p.CWD != nil {
		match = storemem.ResolveCWD(*p.CWD, cfg)
		if match == nil || !match.AllowWrite {
			return "", "", false
		}
		if requestedScope == "" {
			if p.Project != nil {
				requestedScope = "project:" + *p.Project
			} else {
				requestedScope = storemem.DefaultScope(match)
			}
		}
	} else {
		slug := ""
		if p.Project != nil {
			slug = *p.Project
		} else if strings.HasPrefix(requestedScope, "project:") {
			slug = strings.TrimSpace(strings.TrimPrefix(requestedScope, "project:"))
		}
		if slug == "" {
			return "", "", false
		}
		match = resolveProjectBoundary(slug, cfg)
		if match == nil || !match.AllowWrite {
			return "", "", false
		}
		if requestedScope == "" {
			requestedScope = "project:" + slug
		}
	}

	canonScope, _, err := storemem.ValidateScope(requestedScope, match)
	if err != nil {
		return "", "", false
	}
	return match.Boundary, canonScope, true
}

func dryRunExistingState(ctx context.Context, db *sql.DB, boundary, scope, contentSHA string) (string, map[originQuad]struct{}) {
	existing := make(map[originQuad]struct{})
	if db == nil {
		return "", existing
	}
	var dupID, lineageID string
	err := db.QueryRowContext(ctx, `
		SELECT id, lineage_id FROM memory_item
		WHERE boundary = ? AND scope = ? AND content_sha = ?
		  AND status IN ('active', 'candidate')
		ORDER BY created_at ASC, id ASC
		LIMIT 1
	`, boundary, scope, contentSHA).Scan(&dupID, &lineageID)
	if err != nil {
		return "", existing
	}
	rows, err := db.QueryContext(ctx, `
		SELECT mo.source, mo.session_id, mo.locator, mo.role
		FROM memory_origin mo
		JOIN memory_item mi ON mo.memory_id = mi.id
		WHERE mi.lineage_id = ?
	`, lineageID)
	if err != nil {
		return dupID, existing
	}
	defer rows.Close()
	for rows.Next() {
		var q originQuad
		if rows.Scan(&q.source, &q.sessionID, &q.locator, &q.role) == nil {
			existing[q] = struct{}{}
		}
	}
	return dupID, existing
}

type batchDedupKey struct {
	boundary   string
	scope      string
	contentSHA string
}

// IngestProposals validates and ingests a structured `proposals.json` batch into candidate memories.
// Returns wrapped ErrSchemaValidation on malformed JSON/schema and ErrVersionConflict immediately
// if opts.Lease is fenced.
func IngestProposals(ctx context.Context, svc *Service, path string, opts IngestOptions) (*ProposalIngestReport, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	batch, err := ParseProposalBatchStrict(raw)
	if err != nil {
		return nil, err
	}

	report := &ProposalIngestReport{
		BatchID:   batch.BatchID,
		Path:      path,
		DryRun:    opts.DryRun,
		Total:     len(batch.Proposals),
		Errors:    []string{},
		Records:   []storemem.MemoryRecord{},
		Decisions: []map[string]any{},
	}

	cfg, err := svc.BoundariesConfig()
	if err != nil {
		return nil, err
	}
	scrubber := svc.Scrubber()

	var (
		roStore      *storemem.Store
		roDB         *sql.DB
		seenDryItems = make(map[batchDedupKey]map[originQuad]struct{})
	)
	if opts.DryRun {
		if st, openErr := storemem.OpenReadOnly(ctx, svc.DBPath()); openErr == nil {
			roStore = st
			roDB = st.DB()
			defer roStore.Close()
		}
	}

	for idx, prop := range batch.Proposals {
		if _, reqUser := userRequiredKinds[prop.Kind]; reqUser && !hasInteractiveUserOrigin(prop.Origins) {
			report.SkippedNonUser++
			report.Decisions = append(report.Decisions, map[string]any{
				"index":  idx,
				"action": "skipped",
				"reason": "non_user_origin_rejected",
				"kind":   prop.Kind,
			})
			continue
		}

		boundary, scope, ok := resolveProposalTarget(prop, cfg)
		if !ok {
			report.SkippedBoundary++
			report.Decisions = append(report.Decisions, map[string]any{
				"index":  idx,
				"action": "skipped",
				"reason": "boundary_denied",
				"kind":   prop.Kind,
			})
			continue
		}

		if reasons := core.CheckSensitiveContent(prop.Content, scrubber); len(reasons) > 0 {
			report.SkippedSensitive++
			report.Decisions = append(report.Decisions, map[string]any{
				"index":   idx,
				"action":  "skipped",
				"reason":  "sensitive_content",
				"details": reasons,
			})
			continue
		}

		originRecords := toOriginRecords(prop.Origins)

		if opts.DryRun {
			contentSHA := storemem.ComputeContentSHA(prop.Content)
			_, _, embVec := svc.embedSingle(ctx, prop.Content)
			if roDB != nil {
				var lowerKey *string
				if prop.CanonicalKey != nil {
					k := strings.ToLower(*prop.CanonicalKey)
					lowerKey = &k
				}
				tomb, matchType, _ := findBlockingTombstoneQ(ctx, roDB, boundary, contentSHA, lowerKey, originRecords, embVec)
				if tomb != nil {
					report.SkippedTombstoned++
					report.Decisions = append(report.Decisions, map[string]any{
						"index":      idx,
						"action":     "skipped",
						"reason":     "tombstoned",
						"match_type": matchType,
					})
					continue
				}
			}

			bKey := batchDedupKey{boundary: boundary, scope: scope, contentSHA: contentSHA}
			incoming := make(map[originQuad]struct{}, len(originRecords))
			for _, o := range originRecords {
				incoming[originQuad{source: o.Source, sessionID: o.SessionID, locator: o.Locator, role: o.Role}] = struct{}{}
			}

			if prevSet, seen := seenDryItems[bKey]; seen {
				newCount := 0
				for k := range incoming {
					if _, exists := prevSet[k]; !exists {
						prevSet[k] = struct{}{}
						newCount++
					}
				}
				if newCount > 0 {
					report.DeduplicatedOriginsAdded++
					report.Decisions = append(report.Decisions, map[string]any{
						"index":    idx,
						"action":   "deduplicated_origins_added",
						"boundary": boundary,
						"scope":    scope,
					})
				} else {
					report.SkippedDuplicate++
					report.Decisions = append(report.Decisions, map[string]any{
						"index":  idx,
						"action": "skipped",
						"reason": "duplicate",
					})
				}
				continue
			}

			dupID, existingSet := dryRunExistingState(ctx, roDB, boundary, scope, contentSHA)
			if dupID != "" {
				merged := make(map[originQuad]struct{}, len(existingSet)+len(incoming))
				for k := range existingSet {
					merged[k] = struct{}{}
				}
				newCount := 0
				for k := range incoming {
					if _, exists := existingSet[k]; !exists {
						newCount++
					}
					merged[k] = struct{}{}
				}
				seenDryItems[bKey] = merged
				if newCount > 0 {
					report.DeduplicatedOriginsAdded++
					report.Decisions = append(report.Decisions, map[string]any{
						"index":     idx,
						"action":    "deduplicated_origins_added",
						"memory_id": dupID,
						"boundary":  boundary,
						"scope":     scope,
					})
				} else {
					report.SkippedDuplicate++
					report.Decisions = append(report.Decisions, map[string]any{
						"index":     idx,
						"action":    "skipped",
						"reason":    "duplicate",
						"memory_id": dupID,
					})
				}
			} else {
				seenDryItems[bKey] = incoming
				report.Created++
				report.Decisions = append(report.Decisions, map[string]any{
					"index":    idx,
					"action":   "created",
					"boundary": boundary,
					"scope":    scope,
					"kind":     prop.Kind,
				})
			}
			continue
		}

		scopeCopy := scope
		meta, writeErr := svc.addExtractedWithMeta(ctx, prop.Content, ExtractedOptions{
			Kind:           prop.Kind,
			Boundary:       boundary,
			Scope:          &scopeCopy,
			CanonicalKey:   prop.CanonicalKey,
			EvidenceRef:    prop.EvidenceRef,
			ValidFrom:      prop.ValidFrom,
			ValidUntil:     prop.ValidUntil,
			IdempotencyKey: prop.IdempotencyKey,
			Origins:        originRecords,
			Actor:          "proposal_ingestor",
			Lease:          opts.Lease,
		})
		if writeErr != nil {
			// Re-surface lease fencing immediately!
			if errors.Is(writeErr, ErrVersionConflict) {
				return nil, writeErr
			}
			var tombErr *TombstoneError
			if errors.As(writeErr, &tombErr) {
				report.SkippedTombstoned++
				report.Decisions = append(report.Decisions, map[string]any{
					"index":      idx,
					"action":     "skipped",
					"reason":     "tombstoned",
					"match_type": tombErr.MatchType,
				})
				continue
			}
			var sensErr *SensitiveError
			if errors.As(writeErr, &sensErr) {
				report.SkippedSensitive++
				report.Decisions = append(report.Decisions, map[string]any{
					"index":   idx,
					"action":  "skipped",
					"reason":  "sensitive_content",
					"details": sensErr.Reasons,
				})
				continue
			}
			if errors.Is(writeErr, ErrBoundaryViolation) {
				report.SkippedBoundary++
				report.Decisions = append(report.Decisions, map[string]any{
					"index":  idx,
					"action": "skipped",
					"reason": "boundary_denied",
				})
				continue
			}
			report.Errors = append(report.Errors, fmt.Sprintf("proposal[%d]: %v", idx, writeErr))
			report.Decisions = append(report.Decisions, map[string]any{
				"index":  idx,
				"action": "error",
				"error":  writeErr.Error(),
			})
			continue
		}

		rec := meta.record
		if meta.created {
			report.Created++
			report.Records = append(report.Records, rec)
			report.Decisions = append(report.Decisions, map[string]any{
				"index":               idx,
				"action":              "created",
				"memory_id":           rec.ID,
				"lineage_id":          rec.LineageID,
				"independent_sources": meta.independentSources,
				"boundary":            rec.Boundary,
				"scope":               rec.Scope,
			})
		} else if meta.originsAdded > 0 {
			report.DeduplicatedOriginsAdded++
			report.Records = append(report.Records, rec)
			report.Decisions = append(report.Decisions, map[string]any{
				"index":               idx,
				"action":              "deduplicated_origins_added",
				"memory_id":           rec.ID,
				"lineage_id":          rec.LineageID,
				"origins_added":       meta.originsAdded,
				"independent_sources": meta.independentSources,
				"boundary":            rec.Boundary,
				"scope":               rec.Scope,
			})
		} else {
			report.SkippedDuplicate++
			report.Decisions = append(report.Decisions, map[string]any{
				"index":               idx,
				"action":              "skipped",
				"reason":              "duplicate",
				"memory_id":           rec.ID,
				"lineage_id":          rec.LineageID,
				"independent_sources": meta.independentSources,
			})
		}
	}

	return report, nil
}
