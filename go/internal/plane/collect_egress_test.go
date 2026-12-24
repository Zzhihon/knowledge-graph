package plane

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	planeStore "github.com/Zzhihon/knowledge-graph/go/internal/store/plane"
)

func TestEgressRealTransportHTTPProxyAndController(t *testing.T) {
	// Mock target + trace server.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") != EgressUserAgent {
			t.Errorf("unexpected User-Agent: %q", r.Header.Get("User-Agent"))
		}
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Errorf("outbound egress probe must not send credentials")
		}
		switch {
		case strings.HasPrefix(r.URL.Path, "/cdn-cgi/trace"):
			_, _ = io.WriteString(w, "ip=203.0.113.10\nloc=US\ncolo=SJC\n")
		case r.Method == http.MethodHead:
			w.WriteHeader(http.StatusUnauthorized) // 401 counts as reachable
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer upstream.Close()

	// Mock forward HTTP proxy that forwards requests to upstream.
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := r.RequestURI
		if !strings.HasPrefix(target, "http://") && !strings.HasPrefix(target, "https://") {
			target = upstream.URL + r.URL.RequestURI()
		}
		req, err := http.NewRequestWithContext(r.Context(), r.Method, target, nil)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		req.Header.Set("User-Agent", r.Header.Get("User-Agent"))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		w.WriteHeader(resp.StatusCode)
		if r.Method != http.MethodHead {
			_, _ = io.Copy(w, resp.Body)
		}
	}))
	defer proxySrv.Close()

	// Mock loopback proxy controller API.
	controllerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-ctl-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/proxies/GLOBAL":
			_, _ = io.WriteString(w, `{"now":"US-Node-1"}`)
		case "/proxies/US-Node-1":
			_, _ = io.WriteString(w, `{"history":[{"delay":42}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer controllerSrv.Close()

	t.Setenv("TEST_EGRESS_CTL_SECRET", "test-ctl-secret")

	vault := t.TempDir()
	planeDir := filepath.Join(vault, ".kg", "plane")
	if err := os.MkdirAll(planeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	egressYAML := fmt.Sprintf(`interval_s: 60
availability_target: 0.995
lines:
  - name: main
    proxy: %s
    controller:
      url: %s
      group: GLOBAL
      secret_env: TEST_EGRESS_CTL_SECRET
    trace_url: %s/cdn-cgi/trace
    expect_ips: [203.0.113.10]
    target_hosts: [%s]
purity:
  enabled: false
`, proxySrv.URL, controllerSrv.URL, upstream.URL, upstream.URL)
	if err := os.WriteFile(filepath.Join(planeDir, "egress.yaml"), []byte(egressYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	collector := &EgressCollector{Transport: RealEgressTransport{TCPTimeout: 2 * time.Second}}
	dbPath := filepath.Join(planeDir, "state.db")
	res, err := RunCollector(context.Background(), dbPath, collector, CollectContext{
		Now:   1762300000,
		Vault: vault,
		Run: func(_ context.Context, _ []string, _ time.Duration) (string, error) {
			return "{ sec = 1762200000, usec = 0 }", nil
		},
	}, RunOptions{CompactAfter: false})
	if err != nil {
		t.Fatalf("RunCollector egress failed: %v", err)
	}
	if res.Resources != 1 || res.Signals != 1 {
		t.Fatalf("expected 1 resource & 1 signal, got %+v", res)
	}
	if res.Statuses["up"] != 1 {
		t.Fatalf("expected status up=1, got %+v", res.Statuses)
	}
	if len(res.Changes) != 0 {
		t.Fatalf("expected 0 incident changes on healthy probe, got %+v", res.Changes)
	}

	st, err := planeStore.OpenReadOnly(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sigs, err := st.ListSignals(context.Background(), "egress:main", nil, nil, 5)
	if err != nil || len(sigs) != 1 {
		t.Fatalf("expected 1 stored signal, got %d (err=%v)", len(sigs), err)
	}
	if mapString(sigs[0].Detail, "exit_ip") != "203.0.113.10" {
		t.Fatalf("expected exit_ip 203.0.113.10, got %+v", sigs[0].Detail)
	}
	if mapString(sigs[0].Detail, "node") != "US-Node-1" {
		t.Fatalf("expected controller node US-Node-1, got %+v", sigs[0].Detail)
	}
}

func TestEgressSOCKS5Dialer(t *testing.T) {
	// Target HTTP server on loopback.
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ip=198.51.100.7\nloc=JP\ncolo=NRT\n")
	}))
	defer targetSrv.Close()

	// Minimal in-test RFC 1928 SOCKS5 server (no-auth).
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				hdr := make([]byte, 2)
				if _, err := io.ReadFull(conn, hdr); err != nil {
					return
				}
				methods := make([]byte, hdr[1])
				if _, err := io.ReadFull(conn, methods); err != nil {
					return
				}
				_, _ = conn.Write([]byte{0x05, 0x00})

				req := make([]byte, 4)
				if _, err := io.ReadFull(conn, req); err != nil {
					return
				}
				var host string
				switch req[3] {
				case 0x01:
					ip := make([]byte, 4)
					_, _ = io.ReadFull(conn, ip)
					host = net.IP(ip).String()
				case 0x03:
					lb := make([]byte, 1)
					_, _ = io.ReadFull(conn, lb)
					dom := make([]byte, lb[0])
					_, _ = io.ReadFull(conn, dom)
					host = string(dom)
				default:
					return
				}
				pb := make([]byte, 2)
				_, _ = io.ReadFull(conn, pb)
				port := binary.BigEndian.Uint16(pb)

				up, err := net.DialTimeout("tcp", fmt.Sprintf("%s:%d", host, port), 2*time.Second)
				if err != nil {
					_, _ = conn.Write([]byte{0x05, 0x05, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
					return
				}
				defer up.Close()
				_, _ = conn.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0})
				go func() { _, _ = io.Copy(up, conn) }()
				_, _ = io.Copy(conn, up)
			}(c)
		}
	}()

	tr := RealEgressTransport{TCPTimeout: 2 * time.Second}
	res := tr.ProxyHTTP(context.Background(), "socks5://"+ln.Addr().String(), targetSrv.URL, false, 3*time.Second)
	if res.RC != 0 || res.HTTPCode == nil || *res.HTTPCode != 200 {
		t.Fatalf("expected SOCKS5 probe 200, got %+v", res)
	}
	if !strings.Contains(res.Body, "ip=198.51.100.7") {
		t.Fatalf("unexpected SOCKS5 body: %q", res.Body)
	}

	// Non-loopback controller URL must be refused.
	if _, _, _, err := tr.LocalGet(context.Background(), "http://192.0.2.5:9090/proxies/GLOBAL", "sec", time.Second); err == nil {
		t.Fatal("expected non-loopback controller URL to be refused")
	}
	// Verify url parsing helper handles socks5 default port.
	line := EgressLineSpec{Name: "s5", Proxy: "socks5://127.0.0.1"}
	h, p := line.ProxyHostPort()
	if h != "127.0.0.1" || p != 1080 {
		t.Fatalf("unexpected socks5 host/port: %s:%d", h, p)
	}
}

type mockEgressTransport struct {
	tcpOK      bool
	traceBody  string
	traceCode  int
	traceRC    int
	profileMap map[string]string
}

func (m *mockEgressTransport) TCP(_ context.Context, _ string, _ int) (bool, string, *int) {
	if !m.tcpOK {
		return false, "ECONNREFUSED", nil
	}
	ms := 2
	return true, "", &ms
}

func (m *mockEgressTransport) ProxyHTTP(_ context.Context, _, targetURL string, _ bool, _ time.Duration) HTTPProbeResult {
	if strings.Contains(targetURL, "ip-api.com") {
		code := 200
		return HTTPProbeResult{RC: 0, HTTPCode: &code, Body: m.profileMap["profile"]}
	}
	if m.traceRC != 0 {
		return HTTPProbeResult{RC: m.traceRC}
	}
	code := m.traceCode
	if code == 0 {
		code = 200
	}
	ms := 120
	return HTTPProbeResult{RC: 0, HTTPCode: &code, Body: m.traceBody, TotalMS: &ms}
}

func (m *mockEgressTransport) LocalGet(_ context.Context, _, _ string, _ time.Duration) (*int, any, *int, error) {
	code := 200
	ms := 3
	return &code, map[string]any{}, &ms, nil
}

func TestEgressOutageIdentityAndSleepPromotionRules(t *testing.T) {
	vault := t.TempDir()
	planeDir := filepath.Join(vault, ".kg", "plane")
	if err := os.MkdirAll(planeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	egressYAML := `interval_s: 60
recheck_delay_s: 60
wake_grace_s: 120
lines:
  - name: main
    proxy: http://127.0.0.1:7897
    expect_ips: [203.0.113.10]
purity:
  enabled: false
`
	if err := os.WriteFile(filepath.Join(planeDir, "egress.yaml"), []byte(egressYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	tr := &mockEgressTransport{tcpOK: false}
	now := int64(1762300000)
	collector := &EgressCollector{
		Transport: tr,
		Sleep:     func(time.Duration) {},
		Clock:     func() time.Time { return time.Unix(now+60, 0) },
	}
	dbPath := filepath.Join(planeDir, "state.db")
	noWakeRun := func(_ context.Context, _ []string, _ time.Duration) (string, error) {
		return "{ sec = 1762000000, usec = 0 }", nil
	}

	// 3 consecutive 1-minute failures cover 180s -> opens egress.outage on 3rd probe.
	var opened bool
	for i := 0; i < 3; i++ {
		now = 1762300000 + int64(i)*60
		res, err := RunCollector(context.Background(), dbPath, collector, CollectContext{
			Now: now, Vault: vault, Run: noWakeRun,
		}, RunOptions{})
		if err != nil {
			t.Fatalf("probe %d failed: %v", i, err)
		}
		if i < 2 && len(res.Changes) != 0 {
			t.Fatalf("probe %d should not open outage yet, got %+v", i, res.Changes)
		}
		if i == 2 {
			if len(res.Changes) != 1 || res.Changes[0].Action != "open" || res.Changes[0].Rule != EgressOutageRule {
				t.Fatalf("expected egress.outage open on 3rd failure, got %+v", res.Changes)
			}
			opened = true
		}
	}
	if !opened {
		t.Fatal("outage was never opened")
	}

	// Next probe recovers with wrong IP -> identity mismatch opens egress.identity, does NOT close outage.
	tr.tcpOK = true
	tr.traceBody = "ip=203.0.113.99\nloc=DE\ncolo=FRA\n"
	now += 60
	resBadIP, err := RunCollector(context.Background(), dbPath, collector, CollectContext{
		Now: now, Vault: vault, Run: noWakeRun,
	}, RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(resBadIP.Changes) != 1 || resBadIP.Changes[0].Action != "open" || resBadIP.Changes[0].Rule != EgressIdentityRule {
		t.Fatalf("expected egress.identity open, got %+v", resBadIP.Changes)
	}

	// Next probe returns expected IP -> closes BOTH egress.outage and egress.identity!
	tr.traceBody = "ip=203.0.113.10\nloc=US\ncolo=SJC\n"
	now += 60
	resRecover, err := RunCollector(context.Background(), dbPath, collector, CollectContext{
		Now: now, Vault: vault, Run: noWakeRun,
	}, RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(resRecover.Changes) != 2 {
		t.Fatalf("expected 2 close changes on full recovery, got %+v", resRecover.Changes)
	}
	for _, c := range resRecover.Changes {
		if c.Action != "close" {
			t.Fatalf("expected close action, got %+v", c)
		}
	}
}
