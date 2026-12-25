package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Zzhihon/knowledge-graph/go/internal/ask"
	"github.com/Zzhihon/knowledge-graph/go/internal/core"
	"github.com/Zzhihon/knowledge-graph/go/internal/retrieval"
	"github.com/Zzhihon/knowledge-graph/go/internal/store/memory"
	"github.com/Zzhihon/knowledge-graph/go/internal/store/plane"
	"github.com/Zzhihon/knowledge-graph/go/internal/store/vault"
)

// Options configures the Go Phase G3 HTTP/SSE API and Web UI server (`kg serve`).
type Options struct {
	VaultRoot      string
	Host           string
	Port           int
	StaticDir      string
	AssetsDir      string
	LegacyUpstream string
	ModelClient    *retrieval.ModelClient
	AskClient      *ask.StreamClient
	HubConfigPath  string
	HubRulesPath   string
	HubDBPath      string
	HubAuditPath   string
	HubHTTPClient  *http.Client
	Now            func() time.Time
}

// Server owns separate read-only (`OpenRO`, MaxOpenConns=4) and read-write
// (`OpenRW`, MaxOpenConns=1) SQLite connection pools plus all HTTP/SSE handlers.
type Server struct {
	opts           Options
	paths          core.Paths
	staticDir      string
	assetsDir      string
	legacyUpstream string
	legacyProxy    *httputil.ReverseProxy
	modelClient    *retrieval.ModelClient
	nowFn          func() time.Time

	poolMu   sync.Mutex
	planeRO  *plane.Store
	planeRW  *plane.Store
	vaultRO  *vault.Store
	memoryRO *memory.Store
	memoryRW *memory.Store
	chatRW   *sql.DB

	libMu    sync.RWMutex
	libCache map[string]cachedCard

	hubWriteMu sync.Mutex
}

// New constructs a Server ready to serve HTTP requests via Handler() or ListenAndServe().
func New(opts Options) (*Server, error) {
	vaultRoot := opts.VaultRoot
	if vaultRoot == "" {
		discovered, err := core.DiscoverVault("")
		if err != nil {
			return nil, err
		}
		vaultRoot = discovered
	}
	paths := core.VaultPaths(vaultRoot)

	if opts.Host == "" {
		opts.Host = "127.0.0.1"
	}
	if opts.Port <= 0 {
		opts.Port = 8765
	}

	staticDir := resolveStaticDir(paths.VaultRoot, opts.StaticDir)
	assetsDir := opts.AssetsDir
	if assetsDir == "" {
		assetsDir = filepath.Join(paths.VaultRoot, "Assets")
	}

	modelClient := opts.ModelClient
	if modelClient == nil {
		modelClient = retrieval.NewModelClient(retrieval.ModelClientOptions{
			BaseURL: retrieval.ModelServerURL(paths.VaultRoot),
		})
	}

	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	s := &Server{
		opts:           opts,
		paths:          paths,
		staticDir:      staticDir,
		assetsDir:      assetsDir,
		legacyUpstream: strings.TrimRight(strings.TrimSpace(opts.LegacyUpstream), "/"),
		modelClient:    modelClient,
		nowFn:          nowFn,
		libCache:       make(map[string]cachedCard),
	}

	if s.legacyUpstream != "" {
		u, err := url.Parse(s.legacyUpstream)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return nil, fmt.Errorf("invalid --legacy-upstream URL %q", opts.LegacyUpstream)
		}
		proxy := httputil.NewSingleHostReverseProxy(u)
		proxy.FlushInterval = -1 // immediate flush for SSE streams
		proxy.Transport = ask.NewTransportForBaseURL(s.legacyUpstream)
		proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, proxyErr error) {
			writeJSON(w, http.StatusBadGateway, map[string]any{
				"error":  "legacy_upstream_error",
				"detail": fmt.Sprintf("旧版服务转发失败：%v", proxyErr),
			})
		}
		s.legacyProxy = proxy
	}

	return s, nil
}

// Close closes all open read-only and read-write SQLite pools cleanly.
func (s *Server) Close() error {
	s.poolMu.Lock()
	defer s.poolMu.Unlock()
	var firstErr error
	recordErr := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if s.planeRO != nil {
		recordErr(s.planeRO.Close())
		s.planeRO = nil
	}
	if s.planeRW != nil {
		recordErr(s.planeRW.Close())
		s.planeRW = nil
	}
	if s.vaultRO != nil {
		recordErr(s.vaultRO.Close())
		s.vaultRO = nil
	}
	if s.memoryRO != nil {
		recordErr(s.memoryRO.Close())
		s.memoryRO = nil
	}
	if s.memoryRW != nil {
		recordErr(s.memoryRW.Close())
		s.memoryRW = nil
	}
	if s.chatRW != nil {
		recordErr(s.chatRW.Close())
		s.chatRW = nil
	}
	return firstErr
}

// ── Separate RO (`MaxOpenConns=4`) and RW (`MaxOpenConns=1`) SQLite Pools ────

func (s *Server) getPlaneRO(ctx context.Context) (*plane.Store, error) {
	s.poolMu.Lock()
	defer s.poolMu.Unlock()
	if s.planeRO != nil {
		return s.planeRO, nil
	}
	st, err := plane.OpenReadOnly(ctx, s.paths.StateDB)
	if err != nil {
		return nil, err
	}
	s.planeRO = st
	return st, nil
}

func (s *Server) getPlaneRW(ctx context.Context) (*plane.Store, error) {
	s.poolMu.Lock()
	defer s.poolMu.Unlock()
	if s.planeRW != nil {
		return s.planeRW, nil
	}
	st, err := plane.Open(ctx, s.paths.StateDB)
	if err != nil {
		return nil, err
	}
	s.planeRW = st
	return st, nil
}

func (s *Server) getVaultRO(ctx context.Context) (*vault.Store, error) {
	s.poolMu.Lock()
	defer s.poolMu.Unlock()
	if s.vaultRO != nil {
		return s.vaultRO, nil
	}
	dbPath := filepath.Join(retrieval.IndexDir(s.paths.VaultRoot), "vault.db")
	st, err := vault.OpenReadOnly(ctx, dbPath)
	if err != nil {
		return nil, err
	}
	s.vaultRO = st
	return st, nil
}

func (s *Server) resetVaultRO() {
	s.poolMu.Lock()
	defer s.poolMu.Unlock()
	if s.vaultRO != nil {
		_ = s.vaultRO.Close()
		s.vaultRO = nil
	}
}

func (s *Server) getMemoryRO(ctx context.Context) (*memory.Store, error) {
	s.poolMu.Lock()
	defer s.poolMu.Unlock()
	if s.memoryRO != nil {
		return s.memoryRO, nil
	}
	st, err := memory.OpenReadOnly(ctx, s.paths.MemoryDB)
	if err != nil {
		return nil, err
	}
	s.memoryRO = st
	return st, nil
}

func (s *Server) getMemoryRW(ctx context.Context) (*memory.Store, error) {
	s.poolMu.Lock()
	defer s.poolMu.Unlock()
	if s.memoryRW != nil {
		return s.memoryRW, nil
	}
	st, err := memory.Open(ctx, s.paths.MemoryDB)
	if err != nil {
		return nil, err
	}
	s.memoryRW = st
	return st, nil
}

func (s *Server) getChatRW(ctx context.Context) (*sql.DB, error) {
	s.poolMu.Lock()
	defer s.poolMu.Unlock()
	if s.chatRW != nil {
		return s.chatRW, nil
	}
	chatPath := filepath.Join(s.paths.VaultRoot, "indexes", "chat.db")
	db, err := core.OpenRW(ctx, chatPath)
	if err != nil {
		return nil, err
	}
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS conversations (
			id TEXT PRIMARY KEY,
			title TEXT NOT NULL,
			mode TEXT NOT NULL DEFAULT 'ask',
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS messages (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			conversation_id TEXT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
			role TEXT NOT NULL,
			content TEXT NOT NULL,
			sources_json TEXT,
			created_at TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_messages_conv ON messages(conversation_id)`,
	}
	for _, stmt := range stmts {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			_ = db.Close()
			return nil, err
		}
	}
	s.chatRW = db
	return db, nil
}

// ── Router Wiring ─────────────────────────────────────────────────────────────

// Handler constructs the complete HTTP handler with global `/api/*` local_guard,
// native Go API routes, optional `--legacy-upstream` proxy, `/vault-assets/` safe
// file serving, and SPA static frontend fallback.
func (s *Server) Handler() http.Handler {
	apiMux := http.NewServeMux()
	s.registerVaultRoutes(apiMux)
	s.registerSearchRoutes(apiMux)
	s.registerPlaneRoutes(apiMux)
	s.registerMemoryRoutes(apiMux)
	s.registerHubRoutes(apiMux)
	s.registerEvalRoutes(apiMux)
	s.registerLegacyRoutes(apiMux)

	// Catch-all for unknown `/api/*` returns clean 404 JSON.
	apiMux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		writeDetailError(w, http.StatusNotFound, fmt.Sprintf("未找到接口：%s %s", r.Method, r.URL.Path))
	})

	guardedAPI := LocalGuardMiddleware(apiMux)

	root := http.NewServeMux()
	root.Handle("/api/", guardedAPI)
	root.Handle("/api", guardedAPI)
	root.HandleFunc("/", s.handleStaticFrontend)

	// Intercept /vault-assets/ before ServeMux cleans ".." into a 301 redirect so
	// path-traversal attempts always fail closed with 403 Forbidden.
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.EscapedPath(), "/vault-assets/") || strings.HasPrefix(r.URL.Path, "/vault-assets/") {
			s.handleVaultAssets(w, r)
			return
		}
		root.ServeHTTP(w, r)
	})
}

// ListenAndServe runs the HTTP server until ctx is cancelled, then gracefully shuts down.
func (s *Server) ListenAndServe(ctx context.Context) error {
	addr := net.JoinHostPort(s.opts.Host, fmt.Sprintf("%d", s.opts.Port))
	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
		_ = s.Close()
		return nil
	case err := <-errCh:
		_ = s.Close()
		return err
	}
}

// ── Legacy Reverse Proxy / Structured 501 ─────────────────────────────────────

var legacyPrefixes = []string{
	"/api/quiz",
	"/api/exam",
	"/api/interview",
	"/api/rss",
	"/api/course",
	"/api/courses",
	"/api/problems",
	"/api/ingest",
	"/api/integrate",
	"/api/distill",
	"/api/export",
}

func (s *Server) registerLegacyRoutes(mux *http.ServeMux) {
	for _, prefix := range legacyPrefixes {
		mux.HandleFunc(prefix, s.handleLegacyProxy)
		mux.HandleFunc(prefix+"/", s.handleLegacyProxy)
	}
}

func (s *Server) handleLegacyProxy(w http.ResponseWriter, r *http.Request) {
	if s.legacyProxy != nil {
		s.legacyProxy.ServeHTTP(w, r)
		return
	}
	writeJSON(w, http.StatusNotImplemented, map[string]any{
		"error":  "legacy_endpoint_not_enabled",
		"detail": fmt.Sprintf("旧版学习/导入接口 %s 未启用（Go 精简服务端）", r.URL.Path),
		"hint":   "启动 kg serve 时传入 --legacy-upstream http://127.0.0.1:8766 可透传旧版 Python 接口",
	})
}

// ── Static Assets & SPA Serving (Path-Traversal Safe) ─────────────────────────

func (s *Server) handleVaultAssets(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeDetailError(w, http.StatusMethodNotAllowed, "仅支持 GET/HEAD")
		return
	}
	// Reject raw traversal tokens before cleaning so encoded/escaped attempts fail closed.
	rawPath := r.URL.EscapedPath()
	lowerRaw := strings.ToLower(rawPath)
	if strings.Contains(lowerRaw, "..") || strings.Contains(lowerRaw, "%2e") || strings.Contains(lowerRaw, "%5c") || strings.Contains(rawPath, "\\") {
		writeDetailError(w, http.StatusForbidden, "禁止路径穿越")
		return
	}
	rel := strings.TrimPrefix(r.URL.Path, "/vault-assets/")
	if rel == "" || strings.HasPrefix(rel, "/") || strings.Contains(rel, "..") {
		writeDetailError(w, http.StatusForbidden, "无效资源路径")
		return
	}

	realRoot, err := filepath.EvalSymlinks(s.assetsDir)
	if err != nil {
		writeDetailError(w, http.StatusNotFound, "Assets 目录不存在")
		return
	}
	cand := filepath.Join(realRoot, filepath.FromSlash(rel))
	realTarget, err := filepath.EvalSymlinks(cand)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeDetailError(w, http.StatusNotFound, "资源不存在")
			return
		}
		writeDetailError(w, http.StatusForbidden, "无法访问资源")
		return
	}
	if !isWithinDir(realTarget, realRoot) {
		writeDetailError(w, http.StatusForbidden, "禁止访问目录外文件")
		return
	}
	info, err := os.Stat(realTarget)
	if err != nil || info.IsDir() {
		writeDetailError(w, http.StatusNotFound, "资源不存在")
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeFile(w, r, realTarget)
}

func (s *Server) handleStaticFrontend(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeDetailError(w, http.StatusMethodNotAllowed, "仅支持 GET/HEAD")
		return
	}
	info, err := os.Stat(s.staticDir)
	if err != nil || !info.IsDir() {
		writeDetailError(w, http.StatusNotFound, "前端构建产物未找到（请运行 cd web && npm run build）")
		return
	}
	realRoot, err := filepath.EvalSymlinks(s.staticDir)
	if err != nil {
		writeDetailError(w, http.StatusNotFound, "前端目录不可用")
		return
	}

	cleaned := strings.TrimPrefix(filepath.Clean("/"+r.URL.Path), "/")
	if cleaned != "" {
		cand := filepath.Join(realRoot, filepath.FromSlash(cleaned))
		if realTarget, err := filepath.EvalSymlinks(cand); err == nil && isWithinDir(realTarget, realRoot) {
			if fi, stErr := os.Stat(realTarget); stErr == nil && !fi.IsDir() {
				http.ServeFile(w, r, realTarget)
				return
			}
		}
	}

	indexFile := filepath.Join(realRoot, "index.html")
	if fi, err := os.Stat(indexFile); err == nil && !fi.IsDir() {
		http.ServeFile(w, r, indexFile)
		return
	}
	writeDetailError(w, http.StatusNotFound, "index.html 不存在")
}

// resolveStaticDir picks the built frontend static directory:
//  1. explicit --static-dir override if non-empty
//  2. <vault>/web/dist if it exists (preferred Pure-Go + Vite layout)
//  3. <vault>/agents/static fallback during zero-downtime transition
//  4. <vault>/web/dist default when neither exists yet
func resolveStaticDir(vaultRoot, explicit string) string {
	if s := strings.TrimSpace(explicit); s != "" {
		return s
	}
	webDist := filepath.Join(vaultRoot, "web", "dist")
	if fi, err := os.Stat(webDist); err == nil && fi.IsDir() {
		return webDist
	}
	legacyStatic := filepath.Join(vaultRoot, "agents", "static")
	if fi, err := os.Stat(legacyStatic); err == nil && fi.IsDir() {
		return legacyStatic
	}
	return webDist
}

func isWithinDir(target, root string) bool {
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

// ── JSON Helpers ──────────────────────────────────────────────────────────────

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeDetailError(w http.ResponseWriter, status int, detail string) {
	writeJSON(w, status, map[string]string{"detail": detail})
}

func decodeJSONBody(r *http.Request, dst any, maxBytes int64) error {
	if maxBytes <= 0 {
		maxBytes = 2 << 20
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBytes))
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	return json.Unmarshal(raw, dst)
}
