package server

import (
	"math/bits"
	"net"
	"net/netip"
	"sort"
	"strings"

	"split-vpn-webui/internal/routing"
)

type compiledFlowRule struct {
	TracePrefix                       string
	Match                             vpnFlowRuleMatch
	EgressVPN                         string
	SourcePrefixes                    flowPrefixSet
	ExcludedSourcePrefixes            flowPrefixSet
	DestinationPrefixes               flowPrefixSet
	ExcludedDestinationPrefixes       flowPrefixSet
	SourceInterfaces                  map[string]struct{}
	SourceMACs                        map[string]struct{}
	ExcludedSourceMACs                map[string]struct{}
	DestinationPorts                  []routing.PortRange
	ExcludedDestinationPorts          []routing.PortRange
	ExcludeMulticast                  bool
	RequiresSourcePrefix              bool
	RequiresExcludedSourcePrefix      bool
	RequiresDestinationPrefix         bool
	RequiresExcludedDestinationPrefix bool
	DomainHints                       []string
}

type domainPrefixHint struct {
	Prefix netip.Prefix
	Domain string
}

type interfacePrefix struct {
	Name    string
	Prefix  netip.Prefix
	Address netip.Addr
}

func parsePrefix(raw string) (netip.Prefix, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return netip.Prefix{}, false
	}
	if parsed, err := netip.ParsePrefix(trimmed); err == nil {
		return parsed.Masked(), true
	}
	addr, ok := parseIPToAddr(trimmed)
	if !ok {
		return netip.Prefix{}, false
	}
	if addr.Is4() {
		return netip.PrefixFrom(addr, 32), true
	}
	return netip.PrefixFrom(addr, 128), true
}

func parseIPToAddr(raw string) (netip.Addr, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return netip.Addr{}, false
	}
	if index := strings.Index(trimmed, "%"); index >= 0 {
		trimmed = trimmed[:index]
	}
	if addr, err := netip.ParseAddr(trimmed); err == nil {
		return addr.Unmap(), true
	}
	ip := net.ParseIP(trimmed)
	if ip == nil {
		return netip.Addr{}, false
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

func isMulticastAddress(addr netip.Addr) bool {
	if !addr.IsValid() {
		return false
	}
	return addr.IsMulticast()
}

// A VPN may be inferred even if its exact rule is ambiguous, but only when
// a definite rule exists and every higher-priority possibility selects it too.
type flowPolicyMatch struct {
	VPN  string
	Rule *compiledFlowRule
}

func matchFlowPolicy(rules []compiledFlowRule, flow conntrackFlowSample, source, destination netip.Addr, sourceMAC string) flowPolicyMatch {
	possibleVPN := ""
	// Last match wins across VPNs. Sampled generations implement the same
	// priority with a reverse walk and a single final action.
	for i := len(rules) - 1; i >= 0; i-- {
		rule := &rules[i]
		matches, certain := matchFlowSelectors(rule, flow, source, destination, sourceMAC)
		if !matches {
			continue
		}
		if possibleVPN != "" && possibleVPN != rule.EgressVPN {
			return flowPolicyMatch{}
		}
		if !certain {
			possibleVPN = rule.EgressVPN
			continue
		}
		if possibleVPN != "" {
			return flowPolicyMatch{VPN: rule.EgressVPN}
		}
		return flowPolicyMatch{VPN: rule.EgressVPN, Rule: rule}
	}
	// Only possible rules matched; unmarked/default egress is also possible.
	return flowPolicyMatch{}
}

func matchFlowSelectors(rule *compiledFlowRule, flow conntrackFlowSample, source, destination netip.Addr, sourceMAC string) (possible, certain bool) {
	if len(rule.DestinationPorts) > 0 && !matchDestinationPort(rule.DestinationPorts, flow.Protocol, flow.DestinationPort) ||
		len(rule.ExcludedDestinationPorts) > 0 && matchDestinationPort(rule.ExcludedDestinationPorts, flow.Protocol, flow.DestinationPort) ||
		rule.ExcludeMulticast && isMulticastAddress(destination) {
		return false, false
	}
	_, macMatches := rule.SourceMACs[sourceMAC]
	_, macExcluded := rule.ExcludedSourceMACs[sourceMAC]
	if (sourceMAC != "" && len(rule.SourceMACs) > 0 && !macMatches) || macExcluded {
		return false, false
	}
	// Conntrack has no ingress interface. The subnet-derived interface shown in
	// the UI is a hint, not sufficient to prove or reject a source-interface rule.
	certain = len(rule.SourceInterfaces) == 0 &&
		(sourceMAC != "" || len(rule.SourceMACs)+len(rule.ExcludedSourceMACs) == 0)
	for _, selector := range []struct {
		set              flowPrefixSet
		address          netip.Addr
		required, negate bool
	}{
		{rule.SourcePrefixes, source, rule.RequiresSourcePrefix, false},
		{rule.ExcludedSourcePrefixes, source, rule.RequiresExcludedSourcePrefix, true},
		{rule.DestinationPrefixes, destination, rule.RequiresDestinationPrefix, false},
		{rule.ExcludedDestinationPrefixes, destination, rule.RequiresExcludedDestinationPrefix, true},
	} {
		if !selector.required {
			continue
		}
		v4 := selector.address.Is4()
		if (v4 && !selector.set.readyV4) || (!v4 && !selector.set.readyV6) {
			certain = false
			continue
		}
		if prefixContains(selector.set, selector.address) == selector.negate {
			return false, false
		}
	}
	return true, certain
}

// Prefer an exact allocation. A composite mark is usable only when its
// low bits identify one configured VPN, not one candidate per open inspector.
func resolveFlowMark(mark uint32, allocations map[string]uint32) string {
	if mark == 0 {
		return ""
	}
	var exact, masked string
	var exactCount, maskedCount int
	for name, allocated := range allocations {
		if !flowMarkMatchesVPN(mark, allocated) {
			continue
		}
		if mark == allocated {
			exact, exactCount = name, exactCount+1
		} else {
			masked, maskedCount = name, maskedCount+1
		}
	}
	if exactCount == 1 {
		return exact
	}
	if exactCount == 0 && maskedCount == 1 {
		return masked
	}
	return ""
}

func flowMarkMatchesVPN(flowMark uint32, vpnMark uint32) bool {
	if flowMark == 0 || vpnMark < 200 {
		return false
	}
	if flowMark == vpnMark {
		return true
	}
	mask := flowMarkMask(vpnMark)
	if mask == 0 {
		return false
	}
	return (flowMark & mask) == vpnMark
}

func flowMarkMask(vpnMark uint32) uint32 {
	if vpnMark == 0 {
		return 0
	}
	bitLen := bits.Len32(vpnMark)
	switch {
	case bitLen <= 8:
		return 0xff
	case bitLen <= 16:
		return 0xffff
	case bitLen <= 24:
		return 0xffffff
	default:
		return 0xffffffff
	}
}

func matchDestinationPort(ports []routing.PortRange, protocol string, destinationPort int) bool {
	if destinationPort <= 0 {
		return false
	}
	protocol = strings.ToLower(strings.TrimSpace(protocol))
	for _, port := range ports {
		rangeProtocol := strings.ToLower(strings.TrimSpace(port.Protocol))
		if rangeProtocol == "" {
			rangeProtocol = "both"
		}
		if rangeProtocol != "both" && rangeProtocol != protocol {
			continue
		}
		start := port.Start
		end := port.End
		if end <= 0 {
			end = start
		}
		if destinationPort >= start && destinationPort <= end {
			return true
		}
	}
	return false
}

func buildDomainPrefixHints(snapshot map[routing.ResolverSelector]routing.ResolverValues) []domainPrefixHint {
	hints := make([]domainPrefixHint, 0, len(snapshot))
	seen := make(map[string]struct{})
	for selector, values := range snapshot {
		selectorType := strings.ToLower(strings.TrimSpace(selector.Type))
		if selectorType != "domain" && selectorType != "wildcard" {
			continue
		}
		label := strings.TrimSpace(selector.Key)
		if label == "" {
			continue
		}
		for _, cidr := range values.V4 {
			prefix, ok := parsePrefix(cidr)
			if !ok {
				continue
			}
			key := prefix.String() + "|" + label
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			hints = append(hints, domainPrefixHint{Prefix: prefix, Domain: label})
		}
		for _, cidr := range values.V6 {
			prefix, ok := parsePrefix(cidr)
			if !ok {
				continue
			}
			key := prefix.String() + "|" + label
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			hints = append(hints, domainPrefixHint{Prefix: prefix, Domain: label})
		}
	}
	sort.Slice(hints, func(i, j int) bool {
		if hints[i].Prefix.Bits() == hints[j].Prefix.Bits() {
			if hints[i].Prefix.String() == hints[j].Prefix.String() {
				return hints[i].Domain < hints[j].Domain
			}
			return hints[i].Prefix.String() < hints[j].Prefix.String()
		}
		return hints[i].Prefix.Bits() > hints[j].Prefix.Bits()
	})
	return hints
}

func lookupDestinationDomain(hints []domainPrefixHint, destination netip.Addr) string {
	for _, hint := range hints {
		if hint.Prefix.Contains(destination) {
			return hint.Domain
		}
	}
	return ""
}

func listLocalInterfacePrefixes() []interfacePrefix {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	prefixes := make([]interfacePrefix, 0, len(interfaces)*2)
	for _, iface := range interfaces {
		if strings.TrimSpace(iface.Name) == "" {
			continue
		}
		addresses, addrErr := iface.Addrs()
		if addrErr != nil {
			continue
		}
		for _, address := range addresses {
			network, ok := address.(*net.IPNet)
			if !ok || network == nil {
				continue
			}
			ipAddr, ok := netip.AddrFromSlice(network.IP)
			if !ok {
				continue
			}
			bits, _ := network.Mask.Size()
			prefix := netip.PrefixFrom(ipAddr.Unmap(), bits).Masked()
			prefixes = append(prefixes, interfacePrefix{
				Name:    strings.ToLower(strings.TrimSpace(iface.Name)),
				Prefix:  prefix,
				Address: ipAddr.Unmap(),
			})
		}
	}
	sort.Slice(prefixes, func(i, j int) bool {
		if prefixes[i].Prefix.Bits() == prefixes[j].Prefix.Bits() {
			return prefixes[i].Name < prefixes[j].Name
		}
		return prefixes[i].Prefix.Bits() > prefixes[j].Prefix.Bits()
	})
	return prefixes
}

func resolveSourceInterface(prefixes []interfacePrefix, address netip.Addr) string {
	for _, entry := range prefixes {
		if entry.Prefix.Contains(address) {
			return entry.Name
		}
	}
	return ""
}
