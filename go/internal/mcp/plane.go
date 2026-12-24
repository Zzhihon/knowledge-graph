package mcp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	"github.com/Zzhihon/knowledge-graph/go/internal/store/memory"
	"github.com/Zzhihon/knowledge-graph/go/internal/store/plane"
	"github.com/Zzhihon/knowledge-graph/go/internal/store/vault"
)

// ROPool caches shared read-only SQLite store handles for the multiplexed UDS daemon.
// It detects replaced database files via os.SameFile so rebuilds/rotations reopen cleanly
// and missing databases are never created on disk.
type ROPool struct {
	mu     sync.Mutex
	planes map[string]*cachedPlane
	vaults map[string]*cachedVault
	mems   map[string]*cachedMemory
	closed bool
}

type cachedPlane struct {
	store *plane.Store
	info  os.FileInfo
}

type cachedVault struct {
	store *vault.Store
	info  os.FileInfo
}

type cachedMemory struct {
	store *memory.Store
	info  os.FileInfo
}

// NewROPool constructs an empty shared read-only pool.
func NewROPool() *ROPool {
	return &ROPool{
		planes: make(map[string]*cachedPlane),
		vaults: make(map[string]*cachedVault),
		mems:   make(map[string]*cachedMemory),
	}
}

// Close closes all cached read-only database pools.
func (p *ROPool) Close() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	var firstErr error
	for k, c := range p.planes {
		if err := c.store.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		delete(p.planes, k)
	}
	for k, c := range p.vaults {
		if err := c.store.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		delete(p.vaults, k)
	}
	for k, c := range p.mems {
		if err := c.store.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		delete(p.mems, k)
	}
	return firstErr
}

func (p *ROPool) openPlaneRO(ctx context.Context, dbPath string) (*plane.Store, error) {
	info, err := os.Stat(dbPath)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, errors.New("read-only pool closed")
	}
	if cached, ok := p.planes[dbPath]; ok {
		if os.SameFile(cached.info, info) {
			return cached.store, nil
		}
		_ = cached.store.Close()
		delete(p.planes, dbPath)
	}
	st, err := plane.OpenReadOnly(ctx, dbPath)
	if err != nil {
		return nil, err
	}
	p.planes[dbPath] = &cachedPlane{store: st, info: info}
	return st, nil
}

func (p *ROPool) openVaultRO(ctx context.Context, dbPath string) (*vault.Store, error) {
	info, err := os.Stat(dbPath)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, errors.New("read-only pool closed")
	}
	if cached, ok := p.vaults[dbPath]; ok {
		if os.SameFile(cached.info, info) {
			return cached.store, nil
		}
		_ = cached.store.Close()
		delete(p.vaults, dbPath)
	}
	st, err := vault.OpenReadOnly(ctx, dbPath)
	if err != nil {
		return nil, err
	}
	p.vaults[dbPath] = &cachedVault{store: st, info: info}
	return st, nil
}

func (p *ROPool) openMemoryRO(ctx context.Context, dbPath string) (*memory.Store, error) {
	info, err := os.Stat(dbPath)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, errors.New("read-only pool closed")
	}
	if cached, ok := p.mems[dbPath]; ok {
		if os.SameFile(cached.info, info) {
			return cached.store, nil
		}
		_ = cached.store.Close()
		delete(p.mems, dbPath)
	}
	st, err := memory.OpenReadOnly(ctx, dbPath)
	if err != nil {
		return nil, err
	}
	p.mems[dbPath] = &cachedMemory{store: st, info: info}
	return st, nil
}

// Plane binds all runtime paths and optional dependencies for MCP tool execution.
type Plane struct {
	Vault       string
	StateDB     string
	MemoryDB    string
	CWD         string
	PinnedCWD   string
	SearchFn    SearchFn
	Clock       func() int64
	Scrubber    *core.Scrubber
	ModelClient *ModelClient
	Pool        *ROPool

	mcOnce sync.Once
	mcInst *ModelClient
	scOnce sync.Once
	scInst *core.Scrubber
}

// NewPlane constructs a Plane with canonical vault paths filled in.
func NewPlane(vaultRoot, stateDB, memoryDB, cwd, pinnedCWD string) *Plane {
	vp := core.VaultPaths(vaultRoot)
	if strings.TrimSpace(stateDB) == "" {
		stateDB = vp.StateDB
	} else if abs, err := filepath.Abs(core.ExpandUser(stateDB)); err == nil {
		stateDB = abs
	}
	if strings.TrimSpace(memoryDB) == "" {
		memoryDB = vp.MemoryDB
	} else if abs, err := filepath.Abs(core.ExpandUser(memoryDB)); err == nil {
		memoryDB = abs
	}
	return &Plane{
		Vault:     vp.VaultRoot,
		StateDB:   stateDB,
		MemoryDB:  memoryDB,
		CWD:       cleanAbsPath(cwd),
		PinnedCWD: cleanAbsPath(pinnedCWD),
	}
}

func cleanAbsPath(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	abs, err := filepath.Abs(core.ExpandUser(trimmed))
	if err != nil {
		return filepath.Clean(core.ExpandUser(trimmed))
	}
	if realPath, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(realPath)
	}
	return filepath.Clean(abs)
}

// Now returns the current Unix timestamp (seconds), using Clock if configured.
func (p *Plane) Now() int64 {
	if p != nil && p.Clock != nil {
		return p.Clock()
	}
	return time.Now().Unix()
}

// ScrubberInstance returns the configured or lazily constructed vault scrubber.
func (p *Plane) ScrubberInstance() *core.Scrubber {
	if p.Scrubber != nil {
		return p.Scrubber
	}
	p.scOnce.Do(func() {
		p.scInst = core.ScrubberFor(p.Vault)
	})
	return p.scInst
}

func (p *Plane) modelClient() *ModelClient {
	if p.ModelClient != nil {
		return p.ModelClient
	}
	p.mcOnce.Do(func() {
		url := ResolveModelServerURL(p.Vault)
		if url != "" {
			p.mcInst = NewModelClient(url)
		}
	})
	return p.mcInst
}

// Search executes a knowledge or artifact search via injectable SearchFn or vault.db.
func (p *Plane) Search(ctx context.Context, query string, topK int, filters SearchFilters, rerank bool) (*SearchResult, error) {
	if p.SearchFn != nil {
		return p.SearchFn(ctx, query, topK, filters, rerank)
	}
	return p.searchVaultIndex(ctx, query, topK, filters, rerank)
}

// EffectiveCWD resolves the active working directory while strictly enforcing PinnedCWD
// so callers cannot escape a locked workspace trust boundary.
func (p *Plane) EffectiveCWD(requested string) (string, error) {
	req := strings.TrimSpace(requested)
	if p.PinnedCWD != "" {
		pinned := cleanAbsPath(p.PinnedCWD)
		if req == "" {
			return pinned, nil
		}
		target := cleanAbsPath(req)
		cfg, err := core.LoadBoundariesConfig(p.Vault)
		if err != nil {
			return "", fmt.Errorf("%w: %v", memory.ErrBoundaryViolation, err)
		}
		pinnedMatch := memory.ResolveCWD(pinned, cfg)
		targetMatch := memory.ResolveCWD(target, cfg)
		if pinnedMatch == nil || targetMatch == nil || pinnedMatch.Boundary != targetMatch.Boundary {
			return "", fmt.Errorf("%w: 禁止跨过已锁定的工作区信任边界访问记忆", memory.ErrBoundaryViolation)
		}
		return target, nil
	}
	if req != "" {
		return cleanAbsPath(req), nil
	}
	if p.CWD != "" {
		return cleanAbsPath(p.CWD), nil
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return cleanAbsPath(wd), nil
}

func (p *Plane) openPlaneRO(ctx context.Context) (*plane.Store, func(), bool, error) {
	if !fileExists(p.StateDB) {
		st, err := plane.OpenReadOnly(ctx, ":memory:")
		if err != nil {
			return nil, func() {}, false, err
		}
		return st, func() { _ = st.Close() }, false, nil
	}
	if p.Pool != nil {
		st, err := p.Pool.openPlaneRO(ctx, p.StateDB)
		if err != nil {
			return nil, func() {}, true, err
		}
		return st, func() {}, true, nil
	}
	st, err := plane.OpenReadOnly(ctx, p.StateDB)
	if err != nil {
		return nil, func() {}, true, err
	}
	return st, func() { _ = st.Close() }, true, nil
}

func (p *Plane) openVaultRO(ctx context.Context, dbPath string) (*vault.Store, func(), error) {
	if p.Pool != nil {
		st, err := p.Pool.openVaultRO(ctx, dbPath)
		if err != nil {
			return nil, func() {}, err
		}
		return st, func() {}, nil
	}
	st, err := vault.OpenReadOnly(ctx, dbPath)
	if err != nil {
		return nil, func() {}, err
	}
	return st, func() { _ = st.Close() }, nil
}

func (p *Plane) openMemoryRO(ctx context.Context) (*memory.Store, func(), error) {
	if p.Pool != nil {
		st, err := p.Pool.openMemoryRO(ctx, p.MemoryDB)
		if err != nil {
			return nil, func() {}, err
		}
		return st, func() {}, nil
	}
	st, err := memory.OpenReadOnly(ctx, p.MemoryDB)
	if err != nil {
		return nil, func() {}, err
	}
	return st, func() { _ = st.Close() }, nil
}

func fileExists(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	fi, err := os.Stat(path)
	return err == nil && !fi.IsDir()
}

func errMap(code, message, hint string) map[string]any {
	return map[string]any{
		"code":    code,
		"message": message,
		"hint":    hint,
	}
}

func formatISO(ts int64) any {
	if ts <= 0 {
		return nil
	}
	return time.Unix(ts, 0).In(time.Local).Format("2006-01-02T15:04-07:00")
}

func formatISOPtr(ts *int64) any {
	if ts == nil || *ts <= 0 {
		return nil
	}
	return formatISO(*ts)
}

func cutText(raw any, limit int) string {
	if raw == nil {
		return ""
	}
	s := strings.TrimSpace(fmt.Sprint(raw))
	if limit <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	return strings.TrimRight(string(runes[:limit]), " \t\n\r") + "…"
}
