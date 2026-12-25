package routing

import (
	"errors"
	"strings"
	"testing"
)

type overlayMock struct {
	*MockExec
	commands            []string
	failStart, failStop string
}

func (m *overlayMock) restore(tool, body string) error {
	m.commands = append(m.commands, tool+" "+body)
	if strings.Contains(body, "-I ") && m.failStart == tool || strings.Contains(body, "-D ") && m.failStop == tool {
		return errors.New("mock restore failed")
	}
	return nil
}

func overlayFixture(t *testing.T) (*RuleManager, *overlayMock) {
	t.Helper()
	mock := &overlayMock{MockExec: &MockExec{Outputs: map[string][]byte{}}}
	b := RouteBinding{GroupName: "Demo", TracePrefix: "svpn:01234567890123456789012345678901", Mark: 201, RouteTable: 2201, Interface: "wg-x", SourceInterfaces: []string{"br0"}, ExcludedSourceMACs: []string{"02:00:00:00:00:01"}}
	m := NewRuleManager(mock)
	if err := m.ApplyRules([]RouteBinding{b, b}); err != nil {
		t.Fatal(err)
	}
	if len(mock.commands) != 0 || strings.Contains(strings.Join(joinCalls(mock.RunCalls), "\n"), "NFLOG") {
		t.Fatal("non-idle path at apply")
	}
	for _, tool := range []string{"iptables", "ip6tables"} {
		mock.Outputs[tool+" -t mangle -S SVPN_MARK"] = []byte("-N SVPN_MARK\n-A SVPN_MARK -j SVPN_MARK_A\n")
	}
	return m, mock
}

func TestTraceOverlayOnlyOnDemand(t *testing.T) {
	m, mock := overlayFixture(t)
	for _, on := range []bool{false, true, true, false, false} {
		if err := m.SetFlowRuleTracking(on); err != nil {
			t.Fatal(err)
		}
	}
	if len(mock.commands) != 4 {
		t.Fatal("multiple polls reconfigured tracking", mock.commands)
	}
	joined := strings.Join(mock.commands, "\n")
	for _, want := range []string{
		"-I SVPN_MARK_A 1 -g SVPNA_T002_4",
		"-A SVPNA_T002_6 -m mac --mac-source 02:00:00:00:00:01 -g SVPNA_T001_6",
		"-A SVPNA_T002_4 -i br0 -g SVPNA_T002_4_H",
		"-A SVPNA_T002_4_H -j MARK --set-mark 0xc9",
		"--nflog-size 24", "--nflog-size 44", "-D SVPN_MARK_A -g SVPNA_T002_6", "-X SVPNA_T001_4_H",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in %s", want, joined)
		}
	}
	for _, bad := range []string{"-F SVPN_MARK", "-F SVPNA_0", "*nat", "CONNMARK"} {
		if strings.Contains(joined, bad) {
			t.Fatal("unexpected modification", bad)
		}
	}
}

func TestTraceRollbackAndRetry(t *testing.T) {
	m, mock := overlayFixture(t)
	mock.failStart = "ip6tables"
	if err := m.SetFlowRuleTracking(true); err == nil {
		t.Fatal("expected failure")
	}
	if !strings.Contains(strings.Join(mock.commands, "\n"), "iptables *mangle\n-D SVPN_MARK_A") || len(m.overlay.families) > 0 {
		t.Fatal("partial attach was not undone")
	}
	mock.failStart = ""
	if err := m.SetFlowRuleTracking(true); err != nil {
		t.Fatal(err)
	}
	mock.failStop = "iptables"
	if err := m.SetFlowRuleTracking(false); err == nil {
		t.Fatal("unverified cleanup reported success")
	}
	mock.failStop = ""
	n := len(mock.commands)
	if err := m.SetFlowRuleTracking(false); err != nil || len(mock.commands) != n+1 || len(m.overlay.families) > 0 {
		t.Fatalf("retry must only remove remaining hook: %v", err)
	}
}

func TestTraceOverlayRejectsUnsafeOrStaleInputs(t *testing.T) {
	m, mock := overlayFixture(t)
	m.overlay.bindings[0].SourceInterfaces = []string{"br0\nCOMMIT"}
	if m.SetFlowRuleTracking(true) == nil || len(mock.commands) > 0 {
		t.Fatal("unsafe batch accepted")
	}
	m.overlay.bindings[0].SourceInterfaces = []string{"br0"}
	mock.Outputs["ip6tables -t mangle -S SVPN_MARK"] = []byte("-N SVPN_MARK\n-A SVPN_MARK -j SVPN_MARK_B\n")
	if m.SetFlowRuleTracking(true) == nil || len(mock.commands) > 0 {
		t.Fatal("stale generation accepted")
	}
}

func TestTraceDetachAfterFirewallReload(t *testing.T) {
	for _, tc := range []struct {
		name, listing    string
		readErr, wantErr bool
	}{
		{"external flush", "-P PREROUTING ACCEPT\n", false, false},
		{"already detached", "-P PREROUTING ACCEPT\n-N SVPN_MARK_A\n-N SVPNA_T002_4\n-A SVPNA_T002_4 -g SVPNA_T002_4_H\n-A SVPNA_T002_4_H -j MARK --set-mark 0xc9\n", false, false},
		{"live hook", "-P PREROUTING ACCEPT\n-A SVPN_MARK_A -g SVPNA_T002_4\n", false, true},
		{"unreadable", "", true, true},
		{"empty response", "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, mock := overlayFixture(t)
			if err := m.SetFlowRuleTracking(true); err != nil {
				t.Fatal(err)
			}
			mock.failStop = "iptables"
			const key = "iptables -t mangle -S"
			mock.Outputs[key] = []byte(tc.listing)
			if tc.readErr {
				mock.OutputErrors = map[string]error{key: errors.New("busy")}
			}
			err := m.SetFlowRuleTracking(false)
			if (err != nil) != tc.wantErr || (len(m.overlay.families) != 0) != tc.wantErr {
				t.Fatalf("unexpected detach status: %v", err)
			}
		})
	}
}
