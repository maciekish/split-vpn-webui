//go:build linux && integration

package routing

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"split-vpn-webui/internal/flowtrace"
)

// Run only inside a disposable unshare -n namespace with loopback up.
func TestTraceIsolated(t *testing.T) {
	host, err := os.Readlink("/proc/1/ns/net")
	self, err2 := os.Readlink("/proc/self/ns/net")
	if err != nil || err2 != nil || host == self || os.Getenv("SVPN_ISOLATED") != "1" {
		t.Skip("requires clean private netns and SVPN_ISOLATED=1")
	}
	for _, family := range []string{"-4", "-6"} {
		routes, err := exec.Command("ip", family, "route", "show", "default").Output()
		if err != nil || len(routes) > 0 {
			t.Fatal("unexpected default route")
		}
	}
	m := NewRuleManager(nil)

	bindings := []RouteBinding{
		{GroupName: "Earlier", Mark: 201, RouteTable: 2201, Interface: "wg-e", TracePrefix: fmt.Sprintf("svpn:%032x", 1), SourceInterfaces: []string{"lo"}},
		{GroupName: "Later", Mark: 202, RouteTable: 2202, Interface: "wg-l", TracePrefix: fmt.Sprintf("svpn:%032x", 2), SourceInterfaces: []string{"lo"}, ExcludedDestinationPorts: []PortRange{{Protocol: "udp", Start: 37203, End: 37203}}},
	}
	for i := 0; i < 3; i++ {
		t.Logf("generation %d", i)
		if err := m.ApplyRules(bindings); err != nil {
			t.Fatal(err)
		}
	}
	dump := func() string {
		var state strings.Builder
		for _, tool := range []string{"iptables", "ip6tables"} {
			for _, table := range []string{"mangle", "nat"} {
				rules, err := exec.Command(tool, "-t", table, "-S").Output()
				if err != nil {
					t.Fatal(err)
				}
				state.Write(rules)
			}
		}
		for _, f := range []string{"-4", "-6"} {
			rules, err := exec.Command("ip", f, "rule", "show").Output()
			if err != nil {
				t.Fatal(err)
			}
			state.Write(rules)
		}
		return state.String()
	}
	baseline := dump()
	if strings.Contains(baseline, "NFLOG") || strings.Contains(baseline, "--limit ") {
		t.Fatal("tracking installed while idle")
	}
	reader, err := flowtrace.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if second, err := flowtrace.Open(); err == nil {
		second.Close()
		t.Fatal("second listener accepted")
	}
	for i := 0; i < 3; i++ {
		at := time.Now()
		if err := m.SetFlowRuleTracking(true); err != nil {
			t.Fatal(err)
		}
		activate := time.Since(at)
		if err := m.SetFlowRuleTracking(true); err != nil {
			t.Fatal(err)
		}
		if got := dump(); strings.Count(got, "-j NFLOG") != 4 || strings.Contains(got, "SVPNB_") {
			t.Fatal("invalid overlay: " + got)
		}
		at = time.Now()
		if err := m.SetFlowRuleTracking(false); err != nil {
			t.Fatal(err)
		}
		t.Logf("dual-stack attach %v detach %v", activate, time.Since(at))
		if dump() != baseline {
			t.Fatal("baseline not restored after close")
		}
	}
	if err := m.SetFlowRuleTracking(true); err != nil {
		t.Fatal(err)
	}
	events := make(chan flowtrace.Event, 10)
	go func() {
		for {
			batch, err := reader.Receive()
			if err != nil {
				return
			}
			for _, e := range batch {
				events <- e
			}
		}
	}()
	for _, host := range []string{"127.0.0.1", "::1"} {
		for index, port := range []int{37203, 37204} {
			addr := &net.UDPAddr{IP: net.ParseIP(host), Port: port}
			rx, err := net.ListenUDP("udp", addr)
			if err != nil {
				t.Fatal(err)
			}
			tx, err := net.DialUDP("udp", nil, addr)
			if err != nil {
				t.Fatal(err)
			}
			started := time.Now()
			if _, err := tx.Write([]byte("ok")); err != nil {
				t.Fatal(err)
			}
			select {
			case event := <-events:
				if event.Mark != bindings[index].Mark || event.Prefix != bindings[index].TracePrefix || int(event.Destination.Port()) != port || event.At.Before(started) || event.Source.String() != tx.LocalAddr().String() {
					t.Fatalf("unexpected event: %+v", event)
				}
				t.Logf("%s %d -> %s mark %d", host, port, bindings[index].GroupName, event.Mark)
			case <-time.After(1200 * time.Millisecond):
				t.Fatal("no kernel sample")
			}
			tx.Close()
			rx.Close()
		}
	}
	select {
	case e := <-events:
		t.Fatalf("duplicate hit: %+v", e)
	case <-time.After(50 * time.Millisecond):
	}
	if err := m.ApplyRules(bindings); err != nil {
		t.Fatal(err)
	}
	if got := dump(); strings.Contains(got, "NFLOG") || strings.Contains(got, "SVPNA_") {
		t.Fatal("stale overlay after policy refresh: " + got)
	}
	if err := m.SetFlowRuleTracking(true); err != nil {
		t.Fatal(err)
	}
	// Simulate a service crash: no memory of either live hook.
	m = NewRuleManager(nil)
	if err := m.ApplyRules(bindings); err != nil {
		t.Fatal(err)
	}
	if got := dump(); strings.Contains(got, "NFLOG") || strings.Contains(got, "SVPNB_") {
		t.Fatal("stale overlay after restart: " + got)
	}
	if err := m.SetFlowRuleTracking(true); err != nil {
		t.Fatal(err)
	}
	// A firewall reload can remove an active generation independently.
	// Remove only this test's own chains in the disposable namespace.
	for _, tool := range []string{"iptables", "ip6tables"} {
		for _, args := range [][]string{
			{"-F", markChainName}, {"-F", markChainA}, {"-X", markChainA},
		} {
			if out, err := exec.Command(tool, append([]string{"-t", "mangle"}, args...)...).CombinedOutput(); err != nil {
				t.Fatalf("%s: %s: %v", tool, out, err)
			}
		}
	}
	if err := m.ApplyRules(bindings); err != nil {
		t.Fatal(err)
	}
	if got := dump(); strings.Contains(got, "NFLOG") || strings.Contains(got, "SVPNA_") {
		t.Fatal("stale overlay after external firewall reset: " + got)
	}
	if err := m.SetFlowRuleTracking(true); err != nil {
		t.Fatal(err)
	}
	if err := m.FlushRules(); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"iptables", "ip6tables"} {
		rules, err := exec.Command(tool, "-t", "mangle", "-S").CombinedOutput()
		if err != nil || strings.Contains(string(rules), "SVPN") {
			t.Fatalf("incomplete cleanup: %s (%v)", rules, err)
		}
	}
}
