package server

import (
	"encoding/json"
	"net/netip"
	"strings"
	"testing"

	"split-vpn-webui/internal/routing"
)

func TestFlowRuleAttributionUsesLastEligibleBinding(t *testing.T) {
	const mediaMAC = "02:00:00:00:00:01"
	const phoneMAC = "02:00:00:00:00:02"
	disabled := false
	groups := []routing.DomainGroup{
		{Name: "Paused", Enabled: &disabled, EgressVPN: "vpn-paused", Rules: []routing.RoutingRule{{Name: "Paused policy", SourceInterfaces: []string{"br0"}}}},
		{Name: "Games", EgressVPN: "vpn-games", Rules: []routing.RoutingRule{
			{Name: "Same CDN", DestinationCIDRs: []string{"203.0.113.0/24", "2001:db8:1::/48"}, ExcludedSourceMACs: []string{mediaMAC, phoneMAC}},
			{Name: "Games HTTPS", DestinationCIDRs: []string{"203.0.113.0/24", "2001:db8:1::/48"}, ExcludedSourceMACs: []string{mediaMAC, phoneMAC}, DestinationPorts: []routing.PortRange{{Protocol: "tcp", Start: 443, End: 443}}},
		}},
		{Name: "Media", EgressVPN: "vpn-media", Rules: []routing.RoutingRule{{Name: "Media device", SourceMACs: []string{mediaMAC}}}},
		{Name: "EmptyRemoteList", EgressVPN: "vpn-games", Rules: []routing.RoutingRule{{Name: "Do not overmatch", RemoteLists: []string{"empty"}}}},
	}
	snapshots := map[string]ipsetSnapshot{}
	for ruleIndex := range groups[1].Rules {
		names := routing.RuleSetNames("Games", ruleIndex)
		snapshots[names.DestinationV4] = ipsetSnapshot{Members: []string{"203.0.113.0/24"}}
		snapshots[names.DestinationV6] = ipsetSnapshot{Members: []string{"2001:db8:1::/48"}}
	}
	emptyNames := routing.RuleSetNames("EmptyRemoteList", 0)
	snapshots[emptyNames.DestinationV4] = ipsetSnapshot{}
	snapshots[emptyNames.DestinationV6] = ipsetSnapshot{}
	rules := compileFlowRules(groups, snapshots, false)
	if len(rules) != 4 {
		t.Fatalf("expected four active rules; got %d", len(rules))
	}
	for _, tc := range []struct {
		name, src, dest, mac, protocol, wantVPN, wantRule string
		unambiguous                                       bool
	}{
		{"media IPv4", "192.0.2.3", "203.0.113.10", mediaMAC, "tcp", "vpn-media", "Media device", true},
		{"media IPv6", "2001:db8:2::3", "2001:db8:1::4", mediaMAC, "tcp", "vpn-media", "Media device", true},
		{"phone excluded", "2001:db8:2::4", "2001:db8:1::4", phoneMAC, "tcp", "", "", false},
		{"later rule wins in group", "192.0.2.3", "203.0.113.10", "02:00:00:00:00:03", "tcp", "vpn-games", "Games HTTPS", true},
		{"port mismatch leaves earlier rule", "2001:db8:2::3", "2001:db8:1::4", "02:00:00:00:00:03", "udp", "vpn-games", "Same CDN", true},
		{"unknown MAC can change VPN", "192.0.2.3", "203.0.113.10", "", "tcp", "", "", false},
		{"empty list and paused group do not route", "192.0.2.3", "198.51.100.10", "02:00:00:00:00:03", "tcp", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			match := matchFlowPolicy(rules, conntrackFlowSample{Protocol: tc.protocol, DestinationPort: 443},
				netip.MustParseAddr(tc.src), netip.MustParseAddr(tc.dest), tc.mac)
			var name string
			if match.Rule != nil {
				name = match.Rule.Match.Name
			}
			if match.VPN != tc.wantVPN || name != tc.wantRule || (match.Rule != nil) != tc.unambiguous {
				t.Fatalf("unexpected match: vpn=%q, rule=%q", match.VPN, name)
			}
		})
	}

	// Later groups also override earlier ones when both match the same flow.
	groups[1].Rules[0].ExcludedSourceMACs = nil
	groups[1].Rules[1].ExcludedSourceMACs = nil
	match := matchFlowPolicy(compileFlowRules(groups, snapshots, false), conntrackFlowSample{Protocol: "tcp", DestinationPort: 443},
		netip.MustParseAddr("192.0.2.3"), netip.MustParseAddr("203.0.113.10"), mediaMAC)
	if match.VPN != "vpn-media" || match.Rule == nil {
		t.Fatalf("later group did not win: %+v", match)
	}

	// A populated saved selector is not proof of membership in today's live set.
	names := routing.RuleSetNames("Games", 1)
	snapshots[names.DestinationV4] = ipsetSnapshot{}
	match = matchFlowPolicy(compileFlowRules(groups, snapshots, false), conntrackFlowSample{Protocol: "tcp", DestinationPort: 443},
		netip.MustParseAddr("192.0.2.3"), netip.MustParseAddr("203.0.113.10"), phoneMAC)
	if match.Rule == nil || match.Rule.Match.Name != "Same CDN" {
		t.Fatalf("empty live set was not respected: %+v", match)
	}
}

func TestFlowAttributionConsidersObservedEgress(t *testing.T) {
	rule := &compiledFlowRule{Match: vpnFlowRuleMatch{Group: "Media", Name: "Television"}, EgressVPN: "vpn-media"}
	concrete := flowPolicyMatch{VPN: "vpn-media", Rule: rule}
	ambiguous := flowPolicyMatch{VPN: "vpn-media"}
	other := flowPolicyMatch{VPN: "vpn-games"}
	unknown := flowPolicyMatch{}
	for _, tc := range []struct {
		name, observed, markedVPN string
		policy                    flowPolicyMatch
		show, label               bool
	}{
		{"observed NAT and matching rule", "wg-media", "", concrete, true, true},
		{"inferred match only", "", "", concrete, true, true},
		{"custom NAT does not veto independent mark", "eth8", "vpn-media", concrete, true, false},
		{"conflicting address and no independent mark", "eth8", "", concrete, false, false},
		{"observed NAT and current policy disagree", "wg-media", "", other, true, false},
		{"a different VPN won policy evaluation", "", "", other, false, false},
		{"no rule but observed tunnel address", "wg-media", "", unknown, true, false},
		{"mark only", "", "vpn-media", unknown, true, false},
		{"exact mark for another VPN vetoes current policy", "", "vpn-games", concrete, false, false},
		{"another VPN mark takes precedence over conflicting NAT inference", "wg-media", "vpn-games", concrete, false, false},
		{"active VPN with policy conflict stays visible without rule", "", "vpn-media", other, true, false},
		{"ambiguous rule but definite VPN", "", "", ambiguous, true, false},
		{"ambiguous VPN without egress evidence", "", "", unknown, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			show, match := flowAttribution("vpn-media", "wg-media", tc.observed, tc.markedVPN, tc.policy)
			if show != tc.show || (match != nil) != tc.label || (match != nil && match != rule) {
				t.Fatalf("got show=%t, rule=%+v", show, match)
			}
		})
	}
}

func TestFlowPolicyMissingSetsAndIngressRemainUncertain(t *testing.T) {
	const mac = "02:00:00:00:00:01"
	groups := []routing.DomainGroup{
		{Name: "Early", EgressVPN: "vpn-early", Rules: []routing.RoutingRule{{Name: "Device", SourceMACs: []string{mac}}}},
		{Name: "Late", EgressVPN: "vpn-late", Rules: []routing.RoutingRule{{Name: "CDN", Domains: []string{"cdn.example"}}}},
	}
	names := routing.RuleSetNames("Late", 0)
	// The available (empty) v4 set is conclusive; v6 was not read.
	snapshots := map[string]ipsetSnapshot{names.DestinationV4: {}}
	flow := conntrackFlowSample{Protocol: "tcp", DestinationPort: 443}
	v4Src, v4Dst := netip.MustParseAddr("192.0.2.3"), netip.MustParseAddr("203.0.113.10")
	v6Src, v6Dst := netip.MustParseAddr("2001:db8:2::3"), netip.MustParseAddr("2001:db8:1::4")
	policy := matchFlowPolicy(compileFlowRules(groups, snapshots, false), flow, v4Src, v4Dst, mac)
	if policy.Rule == nil || policy.VPN != "vpn-early" {
		t.Fatalf("known-empty IPv4 set not respected: %+v", policy)
	}
	policy = matchFlowPolicy(compileFlowRules(groups, snapshots, false), flow, v6Src, v6Dst, mac)
	if policy.VPN != "" || policy.Rule != nil {
		t.Fatalf("missing higher-priority IPv6 set hid uncertainty: %+v", policy)
	}
	groups[1].EgressVPN = "vpn-early"
	groups[1].Rules[0] = routing.RoutingRule{Name: "Ingress-only", SourceInterfaces: []string{"br3"}}
	policy = matchFlowPolicy(compileFlowRules(groups, snapshots, false), flow, v4Src, v4Dst, mac)
	if policy.VPN != "vpn-early" || policy.Rule != nil {
		t.Fatalf("unknown ingress should preserve the VPN but not name a rule: %+v", policy)
	}
}

func TestObservedEgressFromReplyTuple(t *testing.T) {
	line := "ipv6 10 udp 17 27 src=2001:db8:1::20 dst=2001:db8:2::30 sport=50123 dport=443 src=2001:db8:2::30 dst=fd12:3456::3 sport=443 dport=50123 mark=0 use=1"
	flow, ok := parseConntrackLine(line)
	if !ok {
		t.Fatal("could not parse IPv6 reply tuple")
	}
	src, translated := netip.MustParseAddr(flow.SourceIP), netip.MustParseAddr("fd12:3456::3")
	interfaces := []interfacePrefix{{Name: "br0", Address: src}, {Name: "wg-media", Address: translated}}
	if got := observedFlowEgress(flow, src, flowAddressOwners(interfaces)); got != "wg-media" {
		t.Fatalf("wrong tunnel owner: %q", got)
	}
	shared := append(interfaces, interfacePrefix{Name: "wg-other", Address: translated})
	if got := observedFlowEgress(flow, src, flowAddressOwners(shared)); got != "" {
		t.Fatalf("a shared NAT address cannot identify egress: %q", got)
	}
	flow.ReplyDestinationIP = flow.SourceIP
	if got := observedFlowEgress(flow, src, flowAddressOwners(interfaces)); got != "" {
		t.Fatalf("untranslated flow cannot prove egress from reply tuple: %q", got)
	}
}

func TestFlowSnapshotPublishesAndClearsRuleMatch(t *testing.T) {
	inspector := newVPNFlowInspector()
	id, err := inspector.startSession("vpn-media", "wg-media")
	if err != nil {
		t.Fatal(err)
	}
	sample := flowInspectorSample{Key: "flow", RuleMatch: &vpnFlowRuleMatch{Group: "Media", Name: "Television"}}
	for _, wantLabel := range []bool{true, false} {
		snapshot, err := inspector.updateAndSnapshot("vpn-media", id, []flowInspectorSample{sample})
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := json.Marshal(snapshot.Flows[0])
		if err != nil {
			t.Fatal(err)
		}
		if wantLabel && !strings.Contains(string(encoded), `"ruleMatch":{"group":"Media","name":"Television"}`) ||
			!wantLabel && strings.Contains(string(encoded), `"ruleMatch"`) {
			t.Fatalf("incorrect ruleMatch serialization: %s", encoded)
		}
		sample.RuleMatch = nil
	}
}

func TestFlowRuleFingerprintOnlyForPacketEvidence(t *testing.T) {
	groups := []routing.DomainGroup{{Name: "Demo", EgressVPN: "vpn", Rules: []routing.RoutingRule{{Name: "Media", SourceInterfaces: []string{"br0"}}}}}
	off := compileFlowRules(groups, nil, false)
	on := compileFlowRules(groups, nil, true)
	if len(off) != 1 || len(on) != 1 || off[0].TracePrefix != "" || on[0].TracePrefix == "" || on[0].TracePrefix != routing.RuleTracePrefix(groups[0], 0) {
		t.Fatalf("incorrect fingerprint gating: off=%+v on=%+v", off, on)
	}
}
