package server

import (
	"fmt"
	"net/netip"
	"sort"
	"strings"

	"split-vpn-webui/internal/routing"
)

// The inspector uses the live sets, including empty ones. Caches and saved
// selectors can outlive their actual ipset membership and are not evidence.
func compileFlowRules(groups []routing.DomainGroup, snapshots map[string]ipsetSnapshot, withEvidence bool) []compiledFlowRule {
	groups = append([]routing.DomainGroup(nil), groups...)
	sort.Slice(groups, func(i, j int) bool { return groups[i].Name < groups[j].Name })
	var rules []compiledFlowRule
	for _, group := range groups {
		if !group.IsEnabled() {
			continue
		}
		for index, rule := range group.Rules {
			if !ruleHasAnySelectors(rule) {
				continue
			}
			names := routing.RuleSetNames(group.Name, index)
			name := strings.TrimSpace(rule.Name)
			if name == "" {
				name = fmt.Sprintf("Rule %d", index+1)
			}
			compiled := compiledFlowRule{
				Match:                             vpnFlowRuleMatch{Group: group.Name, Name: name},
				EgressVPN:                         group.EgressVPN,
				SourceInterfaces:                  makeSelectorSet(rule.SourceInterfaces),
				SourceMACs:                        makeMACSet(rule.SourceMACs),
				ExcludedSourceMACs:                makeMACSet(rule.ExcludedSourceMACs),
				DestinationPorts:                  rule.DestinationPorts,
				ExcludedDestinationPorts:          rule.ExcludedDestinationPorts,
				ExcludeMulticast:                  routing.RuleExcludeMulticastEnabled(rule),
				RequiresSourcePrefix:              len(rule.SourceCIDRs) > 0,
				RequiresExcludedSourcePrefix:      len(rule.ExcludedSourceCIDRs) > 0,
				RequiresDestinationPrefix:         len(rule.DestinationCIDRs)+len(rule.DestinationASNs)+len(rule.Domains)+len(rule.WildcardDomains)+len(rule.RemoteLists) > 0,
				RequiresExcludedDestinationPrefix: len(rule.ExcludedDestinationCIDRs)+len(rule.ExcludedDestinationASNs) > 0,
				DomainHints:                       collectRuleDomainHints(rule),
			}
			if withEvidence {
				compiled.TracePrefix = routing.RuleTracePrefix(group, index)
			}
			for _, selector := range []struct {
				required bool
				v4, v6   string
				target   *flowPrefixSet
			}{
				{compiled.RequiresSourcePrefix, names.SourceV4, names.SourceV6, &compiled.SourcePrefixes},
				{compiled.RequiresExcludedSourcePrefix, names.ExcludedSourceV4, names.ExcludedSourceV6, &compiled.ExcludedSourcePrefixes},
				{compiled.RequiresDestinationPrefix, names.DestinationV4, names.DestinationV6, &compiled.DestinationPrefixes},
				{compiled.RequiresExcludedDestinationPrefix, names.ExcludedDestinationV4, names.ExcludedDestinationV6, &compiled.ExcludedDestinationPrefixes},
			} {
				if !selector.required {
					continue
				}
				v4, ok4 := snapshots[selector.v4]
				v6, ok6 := snapshots[selector.v6]
				*selector.target = makeFlowPrefixSet(v4.Members, v6.Members)
				selector.target.readyV4 = ok4
				selector.target.readyV6 = ok6
			}
			rules = append(rules, compiled)
		}
	}
	return rules
}

// Index membership by prefix and test only lengths present for this family.
// Runtime cost does not scale with the number of CDN/ASN entries in a set.
type flowPrefixSet struct {
	members              map[netip.Prefix]struct{}
	v4Lengths, v6Lengths []int
	readyV4, readyV6     bool
}

func makeFlowPrefixSet(lists ...[]string) flowPrefixSet {
	var out flowPrefixSet
	var v4, v6 [129]bool
	for _, values := range lists {
		for _, value := range values {
			prefix, ok := parsePrefix(value)
			if !ok {
				continue
			}
			if out.members == nil {
				out.members = make(map[netip.Prefix]struct{})
			}
			out.members[prefix] = struct{}{}
			if prefix.Addr().Is4() {
				v4[prefix.Bits()] = true
			} else {
				v6[prefix.Bits()] = true
			}
		}
	}
	for length := range v4 {
		if v4[length] {
			out.v4Lengths = append(out.v4Lengths, length)
		}
		if v6[length] {
			out.v6Lengths = append(out.v6Lengths, length)
		}
	}
	return out
}

func prefixContains(set flowPrefixSet, address netip.Addr) bool {
	lengths := set.v6Lengths
	if address.Is4() {
		lengths = set.v4Lengths
	}
	for _, length := range lengths {
		if _, ok := set.members[netip.PrefixFrom(address, length).Masked()]; ok {
			return true
		}
	}
	return false
}

func ruleHasAnySelectors(rule routing.RoutingRule) bool {
	return len(rule.SourceInterfaces) > 0 ||
		len(rule.SourceCIDRs) > 0 ||
		len(rule.ExcludedSourceCIDRs) > 0 ||
		len(rule.SourceMACs) > 0 ||
		len(rule.ExcludedSourceMACs) > 0 ||
		len(rule.DestinationCIDRs) > 0 ||
		len(rule.DestinationPorts) > 0 ||
		len(rule.ExcludedDestinationCIDRs) > 0 ||
		len(rule.ExcludedDestinationPorts) > 0 ||
		len(rule.DestinationASNs) > 0 ||
		len(rule.ExcludedDestinationASNs) > 0 ||
		len(rule.Domains) > 0 ||
		len(rule.WildcardDomains) > 0 ||
		len(rule.RemoteLists) > 0
}

func makeSelectorSet(values []string) map[string]struct{} {
	if len(values) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(values))
	for _, value := range values {
		trimmed := strings.ToLower(strings.TrimSpace(value))
		if trimmed == "" {
			continue
		}
		out[trimmed] = struct{}{}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func makeMACSet(values []string) map[string]struct{} {
	if len(values) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(values))
	for _, value := range values {
		candidate := strings.TrimSpace(value)
		if commentIndex := strings.Index(candidate, "#"); commentIndex >= 0 {
			candidate = strings.TrimSpace(candidate[:commentIndex])
		}
		if candidate == "" {
			continue
		}
		normalized := normalizeMAC(candidate)
		if normalized == "" {
			normalized = strings.ToLower(candidate)
		}
		if normalized == "" {
			continue
		}
		out[normalized] = struct{}{}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func collectRuleDomainHints(rule routing.RoutingRule) []string {
	hints := make([]string, 0, len(rule.Domains)+len(rule.WildcardDomains))
	seen := make(map[string]struct{}, len(rule.Domains)+len(rule.WildcardDomains))
	for _, domain := range rule.Domains {
		trimmed := strings.TrimSpace(domain)
		if trimmed == "" {
			continue
		}
		if _, exists := seen[trimmed]; exists {
			continue
		}
		seen[trimmed] = struct{}{}
		hints = append(hints, trimmed)
	}
	for _, wildcard := range rule.WildcardDomains {
		trimmed := strings.TrimSpace(wildcard)
		if trimmed == "" {
			continue
		}
		if _, exists := seen[trimmed]; exists {
			continue
		}
		seen[trimmed] = struct{}{}
		hints = append(hints, trimmed)
	}
	return hints
}
