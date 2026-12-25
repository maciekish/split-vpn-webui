package routing

import (
	"context"
	"slices"
	"testing"

	"split-vpn-webui/internal/vpn"
)

func TestGroupEnableDisable(t *testing.T) {
	ctx := context.Background()
	manager, ipset, dns, applier := newRoutingTestManager(t, &mockVPNLister{profiles: []*vpn.VPNProfile{{
		Name: "wg-test", RouteTable: 201, FWMark: 201, InterfaceName: "wg-test",
	}}})
	config := DomainGroup{Name: "Example", EgressVPN: "wg-test", Domains: []string{"example.com"}}
	group, err := manager.CreateGroup(ctx, config)
	if err != nil || !group.IsEnabled() || len(applier.bindings) != 1 {
		t.Fatalf("legacy create should enable routing: group=%+v err=%v", group, err)
	}
	id := group.ID
	config.Enabled = boolPointer(false)
	group, err = manager.UpdateGroup(ctx, id, config)
	if err != nil || group.IsEnabled() || len(group.Rules) != 1 {
		t.Fatalf("disable should preserve selectors: group=%+v err=%v", group, err)
	}
	if applier.flushCount != 1 || len(dns.lastGenerated) != 0 || len(ipset.Sets) != 0 {
		t.Fatal("disabling last group must remove its marks, DNS mappings and both ipsets")
	}
	if err := manager.UpsertResolverSnapshot(ctx, nil); err != nil || len(ipset.Sets) != 0 {
		t.Fatalf("resolver refresh must not recreate disabled sets: %v", err)
	}
	config.Enabled = nil
	group, err = manager.UpdateGroup(ctx, id, config)
	if err != nil || group.IsEnabled() {
		t.Fatalf("legacy update must not reset state: group=%+v err=%v", group, err)
	}
	groups, err := manager.ListGroupsRaw(ctx)
	if err != nil || len(groups) != 1 || groups[0].IsEnabled() {
		t.Fatalf("disabled group must be visible in editor and backup: groups=%+v err=%v", groups, err)
	}
	config.Enabled = boolPointer(true)
	group, err = manager.UpdateGroup(ctx, id, config)
	v4, v6 := GroupSetNames(config.Name)
	if err != nil || !group.IsEnabled() || len(applier.bindings) != 1 ||
		len(dns.lastGenerated) != 1 || ipset.Sets[v4] != "inet" || ipset.Sets[v6] != "inet6" {
		t.Fatalf("re-enable must restore DNS and both families: err=%v", err)
	}
}

func TestApplyRulesReleasesInactiveGenerationIPSetReferences(t *testing.T) {
	mock := &MockExec{Outputs: map[string][]byte{
		"ip6tables -t mangle -S SVPN_MARK": []byte("-A SVPN_MARK -j SVPN_MARK_A\n"),
		"iptables -t mangle -S SVPN_MARK":  []byte("-A SVPN_MARK -j SVPN_MARK_A\n"),
		"iptables -t mangle -S":            []byte("-A SVPN_MARK -j SVPN_MARK_A\n-N SVPNA_001_4\n-N SVPNA_002_4\n"),
		"ip6tables -t mangle -S":           []byte("-A SVPN_MARK -j SVPN_MARK_A\n-N SVPNA_001_6\n-N SVPNA_002_6\n"),
	}}
	err := NewRuleManager(mock).ApplyRules([]RouteBinding{{
		GroupName: "Remaining", HasDestination: true,
		DestinationSetV4: "svpn_remaining_r1d4", DestinationSetV6: "svpn_remaining_r1d6",
		Mark: 201, RouteTable: 201, Interface: "wg-test",
	}})
	if err != nil {
		t.Fatal(err)
	}
	calls := joinCalls(mock.RunCalls)
	for i, tool := range []string{"iptables", "ip6tables"} {
		family := []string{"4", "6"}[i]
		detach := slices.Index(calls, tool+" -t mangle -R SVPN_MARK 1 -j SVPN_MARK_B")
		flush := slices.Index(calls, tool+" -t mangle -F SVPNA_002_"+family)
		if detach < 0 || flush <= detach {
			t.Fatalf("%s: stale rule subchain must release its sets after cutover", tool)
		}
	}
}
