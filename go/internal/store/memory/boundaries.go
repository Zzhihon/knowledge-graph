package memory

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
)

var projectSlugRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

func pathWithin(target, root string) bool {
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

func pathDepth(p string) int {
	cleaned := filepath.Clean(p)
	if cleaned == string(filepath.Separator) {
		return 1
	}
	parts := strings.Split(strings.Trim(cleaned, string(filepath.Separator)), string(filepath.Separator))
	return len(parts) + 1
}

// ResolveCWD resolves cwd against config, returning nil when denied or unmatched (fail-closed).
// 100% parity with kg/memory/boundaries.py::resolve_cwd.
func ResolveCWD(cwd string, cfg *core.BoundariesConfig) *core.BoundaryMatch {
	if cfg == nil || len(cfg.Boundaries) == 0 {
		return nil
	}
	trimmed := strings.TrimSpace(cwd)
	if trimmed == "" {
		return nil
	}
	expanded := filepath.Clean(core.ExpandUser(trimmed))
	abs, err := filepath.Abs(expanded)
	if err != nil {
		return nil
	}
	resolved := abs
	if realPath, err := filepath.EvalSymlinks(abs); err == nil {
		resolved = filepath.Clean(realPath)
	}

	for _, denied := range cfg.Deny {
		if pathWithin(resolved, denied) {
			return nil
		}
	}

	var (
		bestPolicy *core.BoundaryPolicy
		bestRoot   *core.BoundaryRoot
		bestDepth  = -1
		bestExact  = -1
	)

	for name := range cfg.Boundaries {
		policy := cfg.Boundaries[name]
		for i := range policy.Roots {
			root := policy.Roots[i]
			var matched bool
			if root.Exact {
				matched = resolved == root.Path
			} else {
				matched = pathWithin(resolved, root.Path)
			}
			if !matched {
				continue
			}
			depth := pathDepth(root.Path)
			exactRank := 0
			if root.Exact {
				exactRank = 1
			}
			if depth > bestDepth || (depth == bestDepth && exactRank > bestExact) {
				pCopy := policy
				rCopy := root
				bestPolicy = &pCopy
				bestRoot = &rCopy
				bestDepth = depth
				bestExact = exactRank
			}
		}
	}

	if bestPolicy == nil || bestRoot == nil {
		return nil
	}

	var project string
	switch {
	case bestRoot.Exact:
		project = ""
	case bestRoot.Container:
		if resolved != bestRoot.Path {
			if rel, err := filepath.Rel(bestRoot.Path, resolved); err == nil {
				parts := strings.Split(rel, string(filepath.Separator))
				if len(parts) > 0 && parts[0] != "" && parts[0] != "." {
					project = parts[0]
				}
			}
		}
	default:
		base := filepath.Base(bestRoot.Path)
		if base != "." && base != string(filepath.Separator) {
			project = base
		}
	}

	return &core.BoundaryMatch{
		Boundary:   bestPolicy.Name,
		Project:    project,
		Exportable: bestPolicy.Exportable,
		AllowWrite: bestPolicy.AllowWrite,
		AllowL0:    bestPolicy.AllowL0,
	}
}

// DefaultScope returns the default storage scope for a resolved boundary match.
func DefaultScope(match *core.BoundaryMatch) string {
	if match == nil {
		return ""
	}
	if match.Project != "" {
		return "project:" + match.Project
	}
	return "boundary:" + match.Boundary
}

// ValidateScope validates scope against the caller's BoundaryMatch, returning
// (canonicalScope, projectSlug) or ErrBoundaryViolation.
func ValidateScope(scope string, match *core.BoundaryMatch) (string, string, error) {
	if match == nil {
		return "", "", fmt.Errorf("%w: 当前目录未命中任何已配置的信任边界，已拒绝访问", ErrBoundaryViolation)
	}
	cleaned := strings.TrimSpace(scope)
	if cleaned == "" {
		return "", "", fmt.Errorf("%w: scope 不能为空", ErrBoundaryViolation)
	}
	if cleaned == "global" {
		if match.Boundary != "personal" {
			return "", "", fmt.Errorf("%w: 跨边界访问被拒绝：边界 %q 不允许使用 scope='global'", ErrBoundaryViolation, match.Boundary)
		}
		return "boundary:personal", "", nil
	}
	if strings.HasPrefix(cleaned, "boundary:") {
		target := strings.TrimSpace(strings.TrimPrefix(cleaned, "boundary:"))
		if target == "" || target != match.Boundary {
			return "", "", fmt.Errorf("%w: 跨边界访问被拒绝：当前边界为 %q，不能访问 %q", ErrBoundaryViolation, match.Boundary, cleaned)
		}
		return "boundary:" + match.Boundary, "", nil
	}
	if strings.HasPrefix(cleaned, "project:") {
		slug := strings.TrimSpace(strings.TrimPrefix(cleaned, "project:"))
		if slug == "" || !projectSlugRE.MatchString(slug) {
			return "", "", fmt.Errorf("%w: 无效的项目作用域：%q", ErrBoundaryViolation, cleaned)
		}
		return "project:" + slug, slug, nil
	}
	return "", "", fmt.Errorf("%w: 无效的 scope：%q；仅允许 boundary:<name>、project:<slug> 或 personal 下的 global", ErrBoundaryViolation, cleaned)
}
