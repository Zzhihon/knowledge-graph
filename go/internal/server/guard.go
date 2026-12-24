package server

import (
	"encoding/json"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
)

var (
	loopbackHosts = map[string]struct{}{
		"127.0.0.1": {},
		"localhost": {},
		"[::1]":     {},
		"::1":       {},
	}
	mutatingMethods = map[string]struct{}{
		http.MethodPost:   {},
		http.MethodPut:    {},
		http.MethodPatch:  {},
		http.MethodDelete: {},
	}
	nonJSONMutatingPaths = map[string]struct{}{
		"/api/ingest":       {},
		"/api/ingest/batch": {},
	}
	allowedCORSOrigins = map[string]struct{}{
		"http://localhost:5173": {},
		"http://localhost:8765": {},
		"http://127.0.0.1:5173": {},
		"http://127.0.0.1:8765": {},
	}
)

func extractHostname(netloc string) string {
	s := strings.ToLower(strings.TrimSpace(netloc))
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "[") {
		if idx := strings.IndexByte(s, ']'); idx >= 0 {
			return s[:idx+1]
		}
		return s
	}
	if host, _, err := net.SplitHostPort(s); err == nil {
		return host
	}
	if idx := strings.LastIndexByte(s, ':'); idx >= 0 && strings.Count(s, ":") == 1 {
		return s[:idx]
	}
	return s
}

// IsLoopbackHost reports whether a Host header value names a loopback host.
func IsLoopbackHost(host string) bool {
	_, ok := loopbackHosts[extractHostname(host)]
	return ok
}

// IsLoopbackRemoteAddr reports whether RemoteAddr represents a loopback peer.
// Empty RemoteAddr (e.g. unit test without peer address) is allowed ONLY when
// explicitly empty; any non-empty non-loopback IP is rejected.
func IsLoopbackRemoteAddr(remoteAddr string) bool {
	trimmed := strings.TrimSpace(remoteAddr)
	if trimmed == "" {
		return true
	}
	host := trimmed
	if h, _, err := net.SplitHostPort(trimmed); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	return addr.IsLoopback()
}

func isNonJSONMutating(method, path string) bool {
	if method == http.MethodDelete {
		return true
	}
	trimmed := strings.TrimRight(path, "/")
	if _, ok := nonJSONMutatingPaths[trimmed]; ok {
		return true
	}
	return strings.HasSuffix(trimmed, "/cancel")
}

func writeGuardError(w http.ResponseWriter, status int, detail string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"detail": detail})
}

// CheckLocalAPI validates a request against global local_guard rules
// (100% parity with agents/local_guard.py and tests/test_api_security.py).
// Returns (statusCode, detailMessage); statusCode == 0 means allowed.
func CheckLocalAPI(r *http.Request) (int, string) {
	if !IsLoopbackHost(r.Host) || !IsLoopbackRemoteAddr(r.RemoteAddr) {
		return http.StatusForbidden, "只接受本机访问"
	}

	if _, mutating := mutatingMethods[r.Method]; !mutating {
		return 0, ""
	}

	hostLower := strings.ToLower(strings.TrimSpace(r.Host))
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		origin = strings.TrimSpace(r.Header.Get("Referer"))
	}
	if origin == "" || origin == "null" {
		return http.StatusForbidden, "只接受本页面发起的请求"
	}
	u, err := url.Parse(origin)
	if err != nil || strings.ToLower(strings.TrimSpace(u.Host)) != hostLower {
		return http.StatusForbidden, "只接受本页面发起的请求"
	}

	secFetchSite := strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))
	if secFetchSite != "" && secFetchSite != "same-origin" && secFetchSite != "none" {
		return http.StatusForbidden, "只接受本页面发起的请求"
	}

	if !isNonJSONMutating(r.Method, r.URL.Path) {
		ct := strings.ToLower(strings.TrimSpace(strings.Split(r.Header.Get("Content-Type"), ";")[0]))
		if ct != "application/json" {
			return http.StatusUnsupportedMediaType, "只接受 JSON 请求（Content-Type: application/json）"
		}
	}
	return 0, ""
}

// LocalGuardMiddleware enforces global loopback Host/RemoteAddr + same-origin CSRF
// + JSON Content-Type guards across 100% of `/api/*` routes.
func LocalGuardMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Mirror FastAPI CORSMiddleware for local Vite dev / local web UI origins.
		if origin := r.Header.Get("Origin"); origin != "" {
			if _, ok := allowedCORSOrigins[origin]; ok {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Set("Access-Control-Allow-Credentials", "true")
				w.Header().Set("Vary", "Origin")
				if r.Method == http.MethodOptions {
					if !IsLoopbackHost(r.Host) || !IsLoopbackRemoteAddr(r.RemoteAddr) {
						writeGuardError(w, http.StatusForbidden, "只接受本机访问")
						return
					}
					w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
					w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
					w.WriteHeader(http.StatusNoContent)
					return
				}
			}
		}

		if status, detail := CheckLocalAPI(r); status != 0 {
			writeGuardError(w, status, detail)
			return
		}
		next.ServeHTTP(w, r)
	})
}
