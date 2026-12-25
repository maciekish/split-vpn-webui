package routing

import (
	"errors"
	"strings"
	"testing"
)

func TestRuleTraceIdentity(t *testing.T) {
	g := DomainGroup{Name: "Media", EgressVPN: "tunnel", Rules: []RoutingRule{{Name: "Example", Domains: []string{"example.org"}}}}
	orig := RuleTracePrefix(g, 0)
	if len(orig) != 37 || orig != RuleTracePrefix(g, 0) || strings.Contains(orig, "Media") {
		t.Fatal(orig)
	}
	g.Rules[0].Domains[0] = "example.net"
	if orig == RuleTracePrefix(g, 0) {
		t.Fatal("selector edit aliased previous identity")
	}
}
func TestMarkRootCannotRunTwoGenerations(t *testing.T) {
	const cmd = "iptables -t mangle -S SVPN_MARK"
	for _, out := range []string{"error", "-A SVPN_MARK -j SVPN_MARK_A\n-A SVPN_MARK -j SVPN_MARK_B", "-A SVPN_MARK -j FOREIGN"} {
		m := &MockExec{Outputs: map[string][]byte{cmd: []byte(out)}}
		if out == "error" {
			m.OutputErrors = map[string]error{cmd: errors.New("busy")}
		}
		if err := NewRuleManager(m).switchRootJump("iptables", "mangle", markChainName, markChainB, markChainA); err == nil || len(m.RunCalls) > 0 {
			t.Fatal("unsafe switch", out, m.RunCalls)
		}
	}
}
func TestApplyPreflightProtectsBothFamilies(t *testing.T) {
	const v4 = "iptables -t mangle -S"
	const v6 = "ip6tables -t mangle -S"
	const a = "-A SVPN_MARK -j SVPN_MARK_A\n"
	const b = "-A SVPN_MARK -j SVPN_MARK_B\n"
	for _, tc := range []struct{ name, four, six, readError string }{
		{"split", b, a, ""},
		{"duplicate", a + b, a, ""},
		{"unreadable v4", "", b, v4},
		{"unreadable v6", a, "", v6},
		{"partial MSS", a + "-A SVPN_MSS -j SVPN_MSS_B\n", a, ""},
		{"partial NAT", a, a, "ip6tables -t nat -S"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock := &MockExec{Outputs: map[string][]byte{v4: []byte(tc.four), v6: []byte(tc.six)}, OutputErrors: map[string]error{tc.readError: errors.New("read failed")}}
			if err := NewRuleManager(mock).ApplyRules(nil); err == nil || len(mock.RunCalls) > 0 {
				t.Fatalf("unsafe preparation: err=%v writes=%d", err, len(mock.RunCalls))
			}
		})
	}
}
