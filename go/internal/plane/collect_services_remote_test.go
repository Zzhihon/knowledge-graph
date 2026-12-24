package plane

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	planeStore "github.com/Zzhihon/knowledge-graph/go/internal/store/plane"
)

func TestServicesCollectorFilteringHealthCoalescingAndRules(t *testing.T) {
	var healthStatus atomic.Int32
	healthStatus.Store(200)
	healthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(int(healthStatus.Load()))
	}))
	defer healthSrv.Close()

	vault := t.TempDir()
	planeDir := filepath.Join(vault, ".kg", "plane")
	agentsDir := filepath.Join(vault, "LaunchAgents")
	if err := os.MkdirAll(planeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Write XML plist for kg-web (keepalive).
	plistXML := `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
  <key>Label</key><string>kg-web</string>
  <key>KeepAlive</key><true/>
  <key>ProgramArguments</key><array><string>/usr/local/bin/kg</string><string>serve</string></array>
  <key>StandardOutPath</key><string>/tmp/kg-web.log</string>
</dict></plist>`
	if err := os.WriteFile(filepath.Join(agentsDir, "kg-web.plist"), []byte(plistXML), 0o644); err != nil {
		t.Fatal(err)
	}

	servicesYAML := fmt.Sprintf(`groups:
  mine: [kg-]
ignore:
  labels: [com.custom.ignore]
  filter_noisy: true
services:
  kg-web:
    about: 知识库 Web
    group: mine
    port: 8765
    health:
      url: %s/health
      timeout: 3
  kg-steady:
    about: 稳定后台服务
    group: mine
`, healthSrv.URL)
	if err := os.WriteFile(filepath.Join(planeDir, "services.yaml"), []byte(servicesYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	fakeRunner := func(_ context.Context, argv []string, _ time.Duration) (string, error) {
		switch {
		case len(argv) >= 2 && argv[0] == "launchctl" && argv[1] == "list":
			return strings.Join([]string{
				"PID\tStatus\tLabel",
				"101\t0\tkg-web",
				"102\t0\tkg-steady",
				"201\t0\tcom.microsoft.OneDriveLauncher.123",
				"202\t0\tcom.apple.Finder",
				"203\t0\tcom.custom.ignore.agent",
				"204\t0\tcom.rogue.arkaudiod",
			}, "\n"), nil
		case len(argv) >= 2 && argv[0] == "launchctl" && argv[1] == "print":
			return "    runs = 1\n", nil
		case argv[0] == "ps":
			return "101 1 01:00:00\n102 1 02:00:00\n301 1 00:10:00\n", nil
		case argv[0] == "lsof":
			return strings.Join([]string{
				"p101", "ckg", "n127.0.0.1:8765",
				"p301", "cnode", "n*:3000",
			}, "\n"), nil
		default:
			return "", &CommandError{Command: argv[0], Message: "unexpected"}
		}
	}

	uid := 501
	collector := &ServicesCollector{
		LaunchAgentsDir: agentsDir,
		UID:             &uid,
	}
	dbPath := filepath.Join(planeDir, "state.db")

	// Run 4 steady ticks within the same hour bucket to test Wave 1 coalescing & noisy filtering.
	baseTS := int64(1762300800) // aligned hour boundary
	for i := 0; i < 4; i++ {
		res, err := RunCollector(context.Background(), dbPath, collector, CollectContext{
			Now:   baseTS + int64(i)*120,
			Vault: vault,
			Run:   fakeRunner,
		}, RunOptions{})
		if err != nil {
			t.Fatalf("tick %d failed: %v", i, err)
		}
		if i == 0 {
			// Should have kg-web, kg-steady, port:8765, port:3000 (NO OneDrive/arkaudiod/com.apple/custom ignore!).
			if res.Resources != 4 {
				t.Fatalf("expected 4 filtered resources, got %d (notes=%v)", res.Resources, res.Notes)
			}
			// Exposed node listener on *:3000 opens service.exposed warning.
			if len(res.Changes) != 1 || res.Changes[0].Rule != "service.exposed" || res.Changes[0].Action != "open" {
				t.Fatalf("expected service.exposed open on *:3000, got %+v", res.Changes)
			}
		}
	}

	// Verify noisy launchd jobs were filtered out AND kg-steady was coalesced in state.db!
	st, err := planeStore.OpenReadOnly(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if r, _ := st.GetResource(context.Background(), "service:launchd:com.microsoft.OneDriveLauncher.123"); r != nil {
		t.Fatal("noisy OneDriveLauncher should have been filtered out")
	}
	if r, _ := st.GetResource(context.Background(), "service:launchd:com.rogue.arkaudiod"); r != nil {
		t.Fatal("noisy arkaudiod should have been filtered out")
	}
	steadySigs, err := st.ListSignals(context.Background(), "service:launchd:kg-steady", nil, nil, 10)
	if err != nil {
		t.Fatal(err)
	}
	// 4 steady polls in one hour bucket -> 2 rows: anchor (samples=0) + coalesced tip (samples=3).
	if len(steadySigs) != 2 || steadySigs[0].Samples != 0 || steadySigs[1].Samples != 3 {
		t.Fatalf("expected coalesced steady signals [samples=0, samples=3], got %+v", steadySigs)
	}
	_ = st.Close()

	// Make kg-web health endpoint return 503 twice -> opens service.health critical incident.
	healthStatus.Store(503)
	res1, err := RunCollector(context.Background(), dbPath, collector, CollectContext{
		Now: baseTS + 600, Vault: vault, Run: fakeRunner,
	}, RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res1.Changes) != 0 {
		t.Fatalf("1st health failure should not open incident yet, got %+v", res1.Changes)
	}
	res2, err := RunCollector(context.Background(), dbPath, collector, CollectContext{
		Now: baseTS + 720, Vault: vault, Run: fakeRunner,
	}, RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res2.Changes) != 1 || res2.Changes[0].Rule != "service.health" || res2.Changes[0].Action != "open" {
		t.Fatalf("expected service.health open on 2nd failure, got %+v", res2.Changes)
	}

	// Recover health endpoint -> closes service.health.
	healthStatus.Store(200)
	res3, err := RunCollector(context.Background(), dbPath, collector, CollectContext{
		Now: baseTS + 840, Vault: vault, Run: fakeRunner,
	}, RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res3.Changes) != 1 || res3.Changes[0].Rule != "service.health" || res3.Changes[0].Action != "close" {
		t.Fatalf("expected service.health close on recovery, got %+v", res3.Changes)
	}
}

func TestRemoteCollectorSSHProbesFaresAndRules(t *testing.T) {
	vault := t.TempDir()
	planeDir := filepath.Join(vault, ".kg", "plane")
	if err := os.MkdirAll(planeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	remoteYAML := `hosts:
  mac-air:
    ssh: mac-air
    services:
      local.ticket-monitor:
        about: 机票监控
        repo: ticket-monitoring
        dir: ~/apps/ticket-monitoring
        heartbeat: { path: data/.heartbeat, max_age_s: 180 }
        push:
          ledger: logs/push_history.jsonl
          channels: [telegram]
          fail_after: 2
        fares_db: data/prices.db
        routes: { config: config.yaml, python: .venv/bin/python }
  sleep-laptop:
    ssh: sleep-laptop
    services:
      local.worker:
        about: 休眠机
`
	if err := os.WriteFile(filepath.Join(planeDir, "remote.yaml"), []byte(remoteYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	now := int64(1762301000)
	sshOutput := fmt.Sprintf(`@@now %d
@@launchd local.ticket-monitor
	state = running
	pid = 4321
	runs = 5
	last exit code = 0
@@heartbeat local.ticket-monitor
%d
@@push local.ticket-monitor
{"ts":"2026-12-24T10:00:00+08:00","ok":false,"ch":"telegram"}
{"ts":"2026-12-24T10:05:00+08:00","ok":false,"ch":"telegram"}
@@fares local.ticket-monitor
[{"from_city":"CAN","to_city":"TYO","depart_date":"2026-12-30","ret_date":null,"price":1280,"platform":"ctrip","airline":"ANA","flight_no":"NH934","fetched_at":"2026-12-24 10:00:00"},{"from_city":"CAN","to_city":"TYO","depart_date":"2026-12-30","ret_date":"2027-01-04","price":2450,"platform":"ctrip","airline":"ANA","flight_no":"NH934","fetched_at":"2026-12-24 10:00:00"}]
@@routes local.ticket-monitor
[{"from":"CAN","to":"TYO","from_name":"广州","to_name":"东京","dates":["2026-12-30"],"ret_dates":["2027-01-04"],"alert_direct":2600,"links":{"2026-12-30|2027-01-04":[{"plat":"ctrip","name":"携程","url":"https://flights.example.com/rt"}]}}]
@@end -
`, now, now-30)

	fakeSSH := func(_ context.Context, argv []string, _ time.Duration) (string, error) {
		if len(argv) < 6 || argv[0] != "ssh" || argv[2] != "BatchMode=yes" || argv[4] != "ConnectTimeout=8" {
			return "", fmt.Errorf("unexpected ssh argv: %v", argv)
		}
		if argv[5] == "mac-air" {
			return sshOutput, nil
		}
		return "", &CommandError{Command: "ssh", Message: "ssh 退出码 255: Operation timed out"}
	}

	dbPath := filepath.Join(planeDir, "state.db")
	res, err := RunCollector(context.Background(), dbPath, &RemoteCollector{}, CollectContext{
		Now: now, Vault: vault, Run: fakeSSH,
	}, RunOptions{})
	if err != nil {
		t.Fatalf("RunCollector remote failed: %v", err)
	}
	if res.Resources != 2 {
		t.Fatalf("expected 2 remote resources, got %d", res.Resources)
	}
	if res.Statuses["degraded"] != 1 || res.Statuses["unknown"] != 1 {
		t.Fatalf("expected degraded=1 & unknown=1, got %+v", res.Statuses)
	}
	// Failing pushes open remote.push_failing; unreachable host must NOT open any incident.
	if len(res.Changes) != 1 || res.Changes[0].Rule != RemotePushFailingRule || res.Changes[0].Action != "open" {
		t.Fatalf("expected remote.push_failing open only, got %+v", res.Changes)
	}

	// Verify stored fares (one-way + round-trip) and budget comparison helper.
	st, err := planeStore.OpenReadOnly(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sigs, err := st.ListSignals(context.Background(), "service:remote:mac-air:local.ticket-monitor", nil, nil, 1)
	if err != nil || len(sigs) != 1 {
		t.Fatalf("expected 1 remote signal, got %d (err=%v)", len(sigs), err)
	}
	rawFares, _ := sigs[0].Detail["fares"].([]any)
	rawRoutes, _ := sigs[0].Detail["routes"].([]any)
	if len(rawFares) != 2 || len(rawRoutes) != 1 {
		t.Fatalf("expected 2 fares & 1 route, got fares=%d routes=%d", len(rawFares), len(rawRoutes))
	}
	faresSlice := make([]map[string]any, len(rawFares))
	for i, v := range rawFares {
		faresSlice[i] = v.(map[string]any)
	}
	routesSlice := make([]map[string]any, len(rawRoutes))
	for i, v := range rawRoutes {
		routesSlice[i] = v.(map[string]any)
	}
	compared := CompareFaresBudget(faresSlice, routesSlice)
	if compared[0]["trip_type"] != "OW" || compared[1]["trip_type"] != "RT" {
		t.Fatalf("expected OW and RT trip types, got %+v", compared)
	}
	if under, _ := mapBool(compared[1], "under_budget"); !under {
		t.Fatalf("expected RT price 2450 <= budget 2600, got %+v", compared[1])
	}
}
