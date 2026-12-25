package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"split-vpn-webui/internal/config"
	"split-vpn-webui/internal/flowtrace"
	"split-vpn-webui/internal/latency"
	"split-vpn-webui/internal/settings"
	"split-vpn-webui/internal/stats"
)

func TestFlowRuleTrackingSetting(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(path, []byte(`{"listenInterface":"br0","wanInterface":"eth8","resolverParallelism":8,"resolverAsnEnabled":false,"authToken":"private-token","authPasswordHash":"private-hash"}`), 0600); err != nil {
		t.Fatal(err)
	}
	s := &Server{settings: settings.NewManager(path), configManager: config.NewManager(dir), latency: latency.NewMonitor(time.Second), stats: stats.NewCollector("eth8", time.Second, 10)}
	read := func(want bool) {
		t.Helper()
		rec := httptest.NewRecorder()
		s.handleGetSettings(rec, httptest.NewRequest(http.MethodGet, "/api/settings", nil))
		var body struct {
			Settings map[string]any `json:"settings"`
		}
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &body) != nil || body.Settings["flowRuleTracking"] != want || strings.Contains(rec.Body.String(), "private-") {
			t.Fatalf("unexpected settings response: status=%d tracking=%v", rec.Code, body.Settings["flowRuleTracking"])
		}
	}
	save := func(body string, wantStatus int) {
		t.Helper()
		rec := httptest.NewRecorder()
		s.handleSaveSettings(rec, httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(body)))
		if rec.Code != wantStatus {
			t.Fatalf("%s: status=%d: %s", body, rec.Code, rec.Body.String())
		}
		s.settings = settings.NewManager(path)
	}
	read(false)
	orig, err := s.settings.Get()
	if err != nil {
		t.Fatal(err)
	}
	save(`{"flowRuleTracking":true}`, 200)
	read(true)
	expected := orig
	expected.FlowRuleTracking = true
	assertStored := func() {
		t.Helper()
		got, err := s.settings.Get()
		if err != nil || !reflect.DeepEqual(got, expected) {
			t.Fatalf("unrelated preference or credential changed: %v", err)
		}
	}
	assertStored()
	for _, body := range []string{`{"flowRuleTracking":null}`, `{"flowRuleTracking":1}`, `{"flowRuleTracking":"false"}`, `{"flowRuleTracking":{}}`, `{"flowRuleTracking":false} {}`, `{"flowRuleTracking":`} {
		save(body, 400)
		assertStored()
	}
	save(`{"listenInterface":"br0","wanInterface":"eth8","resolverParallelism":12,"resolverAsnEnabled":false}`, 200)
	expected.ResolverParallelism = 12
	assertStored()
	read(true)
	save(`{"flowRuleTracking":false}`, 200)
	expected.FlowRuleTracking = false
	read(false)
	assertStored()
}

type settingTraceStub struct {
	fail   bool
	closed bool
}

func (*settingTraceStub) Receive() ([]flowtrace.Event, error) {
	panic("saving settings must not start capture")
}
func (stub *settingTraceStub) Close() error { stub.closed = true; return nil }
func (stub *settingTraceStub) SetFlowRuleTracking(on bool) error {
	if on {
		panic("saving settings must not activate capture")
	}
	if stub.fail {
		return errors.New("temporary cleanup failure")
	}
	return nil
}

func TestTrackingSaveAppliesAfterPersistenceAndReportsPendingCleanup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	s := &Server{settings: settings.NewManager(path)}
	stub := &settingTraceStub{fail: true}
	runner := &tracedRunner{routes: stub, enabled: func() bool {
		stored, err := settings.NewManager(path).Get()
		if err != nil {
			t.Fatal(err)
		}
		return stored.FlowRuleTracking
	}}
	s.flowRunner = runner
	t.Cleanup(func() { stub.fail = false; _ = runner.stop() })
	save := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.handleSaveSettings(rec, httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(body)))
		return rec
	}
	if rec := save(`{"flowRuleTracking":true}`); rec.Code != 200 || runner.reader != nil || !runner.enabled() {
		t.Fatal("enabling should only grant permission")
	}
	runner.reader = stub
	const disable = `{"flowRuleTracking":false}`
	rec := save(disable)
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), "Settings saved") || runner.enabled() || !runner.closing || stub.closed {
		t.Fatal("failed cleanup not distinguished from failed save")
	}
	stub.fail = false
	if rec := save(disable); rec.Code != 200 || !stub.closed || runner.reader != nil {
		t.Fatal("retry must detach the reader immediately")
	}
}

func TestTrackingCleanupFailureWithInterfaceChange(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(path, []byte(`{"listenInterface":"br0","wanInterface":"eth8","flowRuleTracking":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	stub := &settingTraceStub{fail: true}
	runner := &tracedRunner{routes: stub, reader: stub, enabled: func() bool { return false }}
	t.Cleanup(func() {
		runner.poll.Lock()
		defer runner.poll.Unlock()
		stub.fail = false
		_ = runner.stopLocked()
	})
	s := &Server{
		settings: settings.NewManager(path), configManager: config.NewManager(dir),
		latency: latency.NewMonitor(time.Second), stats: stats.NewCollector("eth8", time.Second, 10),
		flowRunner: runner,
	}
	const body = `{"listenInterface":"br1","wanInterface":"eth9","flowRuleTracking":false}`
	save := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.handleSaveSettings(rec, httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(body)))
		return rec
	}
	rec := save()
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), "Settings saved") || !strings.Contains(rec.Body.String(), "Restart the service manually") {
		t.Errorf("combined save must warn that a retry alone cannot apply the interface change: %d %s", rec.Code, rec.Body.String())
	}
	if got := s.statsWAN(); got != "eth9" {
		t.Errorf("cleanup failure prevented live WAN refresh: got %q", got)
	}
	cfg, err := settings.NewManager(path).Get()
	if err != nil || cfg.FlowRuleTracking || cfg.ListenInterface != "br1" || cfg.WANInterface != "eth9" {
		t.Fatalf("combined settings did not persist: %v", err)
	}
	runner.poll.Lock()
	stub.fail = false
	runner.poll.Unlock()
	if rec := save(); rec.Code != 200 || !stub.closed {
		t.Fatalf("retry did not complete cleanup: %d %s", rec.Code, rec.Body.String())
	}
}
