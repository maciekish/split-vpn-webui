package server

import (
	"fmt"
	"net/netip"
	"split-vpn-webui/internal/flowtrace"
	"testing"
	"time"
)

func TestTraceBracketsAndExpiresSamples(t *testing.T) {
	now := time.Unix(1700000000, 0)
	for _, tc := range []struct {
		name     string
		prev, id uint32
		at       time.Duration
		observed bool
	}{
		{"inside", 1, 1, time.Second, true}, {"reused", 1, 2, time.Second, false}, {"no ID", 0, 0, time.Second, false}, {"future", 1, 1, 3 * time.Second, false}, {"older than first dump", 1, 1, -time.Second, false}, {"at boundary", 1, 1, 2 * time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var w traceWindow
			const key = "udp|2001:db8::1|8070|2001:db8::2|443"
			w.advance([]conntrackFlowSample{{Key: key, ID: tc.prev}}, now, now)
			e := flowtrace.Event{Protocol: "udp", Source: netip.MustParseAddrPort("[2001:db8::1]:8070"), Destination: netip.MustParseAddrPort("[2001:db8::2]:443"), At: now.Add(tc.at), Mark: 201}
			w.record(e)
			e.Protocol = "tcp"
			w.record(e)
			flows := []conntrackFlowSample{{Key: key, ID: tc.id}}
			w.advance(flows, now.Add(2*time.Second), now.Add(3*time.Second))
			if hit := flows[0].Hit; (hit != nil) != tc.observed || hit != nil && hit.Protocol != "udp" {
				t.Fatalf("bad evidence: %+v", hit)
			}
			w.advance(flows, now.Add(20*time.Second), now.Add(21*time.Second))
			if flows[0].Hit != nil {
				t.Fatal("retained expired observation")
			}
		})
	}
}
func TestTraceWindowBound(t *testing.T) {
	var w traceWindow
	flows := make([]conntrackFlowSample, traceCapacity+1)
	for i := range flows {
		flows[i] = conntrackFlowSample{Key: fmt.Sprint(i), ID: uint32(i + 1)}
	}
	now := time.Now()
	w.advance(flows, now, now)
	if len(w.ids) != traceCapacity {
		t.Fatal(len(w.ids))
	}
	w.hits["0"] = flowtrace.Event{At: now}
	flows[0], flows[traceCapacity] = flows[traceCapacity], flows[0]
	w.advance(flows, now.Add(time.Second), now.Add(time.Second))
	if len(w.ids) > traceCapacity || len(w.hits) > traceCapacity {
		t.Fatal("unbounded state")
	}
}
func TestTraceConntrackID(t *testing.T) {
	line := "ipv4 2 udp 17 30 src=192.0.2.1 dst=192.0.2.2 sport=8000 dport=443 mark=2 use=1"
	for suffix, want := range map[string]uint32{" id=4294967295": 4294967295, " id=4294967296": 0, " id=3 extra=4": 3, " id=invalid": 0, "": 0, " badid=5": 0} {
		f, ok := parseConntrackLine(line + suffix)
		if !ok || f.ID != want {
			t.Fatalf("suffix %s: %v", suffix, f.ID)
		}
	}
	f := parseConntrackSnapshot(line + " id=21\n" + line + " id=22")
	if len(f) != 1 || f[0].ID != 0 {
		t.Fatal("ambiguous ID retained")
	}
}
func TestTraceProofNeedsInstalledRuleAndPacketMark(t *testing.T) {
	rule := &compiledFlowRule{EgressVPN: "tunnel"}
	index := map[string]*compiledFlowRule{"tag": rule}
	marks := map[string]uint32{"tunnel": 201}
	hit := &flowtrace.Event{Mark: 201, Prefix: "tag"}
	if got := observedPolicy(hit, index, marks); got.Rule != rule || got.VPN != "tunnel" {
		t.Fatal(got)
	}
	for _, stale := range []*flowtrace.Event{nil, {Mark: 201, Prefix: "old"}, {Mark: 204, Prefix: "tag"}, {Mark: 0x100c9, Prefix: "tag"}} {
		if observedPolicy(stale, index, marks).Rule != nil {
			t.Fatal("accepted stale or unverified sample")
		}
	}
	marks["another"] = 201
	if observedPolicy(hit, index, marks).Rule != nil {
		t.Fatal("ambiguous allocation")
	}
}
