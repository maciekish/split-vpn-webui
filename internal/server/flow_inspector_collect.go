package server

import (
	"context"
	"net/netip"
	"strings"
	"time"
)

const flowInspectorIPSetTimeout = 4 * time.Second

func (s *Server) collectVPNFlowSamples(ctx context.Context, vpnName string) ([]flowInspectorSample, string, error) {
	if s.routingManager == nil || s.flowRunner == nil {
		return nil, "", nil
	}
	groups, err := s.routingManager.ListGroups(ctx)
	if err != nil {
		return nil, "", err
	}
	resolved, err := s.routingManager.LoadResolverSnapshot(ctx)
	if err != nil {
		return nil, "", err
	}
	setSnapshots, err := readIPSetSnapshots(flowInspectorIPSetTimeout)
	if err != nil {
		return nil, "", err
	}
	conntrackFlows, err := s.flowRunner.Snapshot(ctx)
	if err != nil {
		return nil, "", err
	}
	if s.diagLog != nil {
		s.diagLog.Debugf("flow_inspector collect snapshot vpn=%s conntrack_flows=%d groups=%d", vpnName, len(conntrackFlows), len(groups))
	}

	interfaceName := ""
	marks := map[string]uint32{}
	if cfg, cfgErr := s.configManager.Get(vpnName); cfgErr == nil && cfg != nil {
		interfaceName = strings.TrimSpace(cfg.InterfaceName)
	}
	if s.vpnManager != nil {
		profiles, err := s.vpnManager.List()
		if err != nil {
			return nil, "", err
		}
		for _, profile := range profiles {
			marks[profile.Name] = profile.FWMark
		}
	}
	vpnMark := marks[vpnName]
	// Ordinary inferred snapshots need neither fingerprints nor an index.
	var ruleByPrefix map[string]*compiledFlowRule
	for i := range conntrackFlows {
		if conntrackFlows[i].Hit != nil {
			ruleByPrefix = make(map[string]*compiledFlowRule)
			break
		}
	}
	compiledRules := compileFlowRules(groups, setSnapshots, ruleByPrefix != nil)
	domainHints := buildDomainPrefixHints(resolved)
	localInterfacePrefixes := listLocalInterfacePrefixes()
	addressOwners := flowAddressOwners(localInterfacePrefixes)
	var vpnRules []compiledFlowRule
	for i := range compiledRules {
		rule := &compiledRules[i]
		if rule.TracePrefix != "" {
			if _, dup := ruleByPrefix[rule.TracePrefix]; dup {
				ruleByPrefix[rule.TracePrefix] = nil
			} else {
				ruleByPrefix[rule.TracePrefix] = rule
			}
		}
		if rule.EgressVPN == vpnName {
			vpnRules = append(vpnRules, *rule)
		}
	}
	devices := loadDeviceDirectory(ctx)
	result := make([]flowInspectorSample, 0, len(conntrackFlows))
	seen := make(map[string]struct{}, len(conntrackFlows))
	sourceParsed := 0
	matched := 0
	matchedByMark := 0
	eligibleByMark := 0
	unmatchedReasons := map[flowNoMatchReason]int{}

	for _, flow := range conntrackFlows {
		sourceAddr, sourceOK := parseIPToAddr(flow.SourceIP)
		destinationAddr, destinationOK := parseIPToAddr(flow.DestinationIP)
		if !sourceOK || !destinationOK {
			continue
		}
		sourceParsed++
		sourceMAC := strings.ToLower(strings.TrimSpace(devices.lookupIPMAC(flow.SourceIP)))
		sourceDevice := strings.TrimSpace(devices.lookupIP(flow.SourceIP))
		if sourceDevice == "" && sourceMAC != "" {
			if name, _ := devices.lookupMAC(sourceMAC); strings.TrimSpace(name) != "" {
				sourceDevice = strings.TrimSpace(name)
			}
		}
		sourceInterface := resolveSourceInterface(localInterfacePrefixes, sourceAddr)
		observed := observedPolicy(flow.Hit, ruleByPrefix, marks)
		policy := observed
		if observed.Rule == nil {
			policy = matchFlowPolicy(compiledRules, flow, sourceAddr, destinationAddr, sourceMAC)
		}
		egress := observedFlowEgress(flow, sourceAddr, addressOwners)
		markedVPN := resolveFlowMark(flow.Mark, marks)
		viaMark := markedVPN == vpnName
		if viaMark {
			eligibleByMark++
		}
		show, rule := flowAttribution(vpnName, interfaceName, egress, markedVPN, policy)
		if !show {
			reason := detectFlowNoMatchReason(vpnRules, flow, sourceAddr, destinationAddr, sourceMAC, sourceInterface)
			unmatchedReasons[reason]++
			continue
		}
		matched++
		if rule == nil && viaMark {
			matchedByMark++
		}

		destinationDomain := lookupDestinationDomain(domainHints, destinationAddr)
		var ruleMatch *vpnFlowRuleMatch
		if rule != nil {
			match := rule.Match
			if rule == observed.Rule {
				match.ObservedAt = &flow.Hit.At
			}
			ruleMatch = &match
			if destinationDomain == "" && len(rule.DomainHints) > 0 {
				destinationDomain = rule.DomainHints[0]
			}
		}

		if _, exists := seen[flow.Key]; exists {
			continue
		}
		seen[flow.Key] = struct{}{}
		result = append(result, flowInspectorSample{
			Key:               flow.Key,
			Protocol:          flow.Protocol,
			SourceIP:          flow.SourceIP,
			SourcePort:        flow.SourcePort,
			SourceMAC:         sourceMAC,
			SourceDeviceName:  sourceDevice,
			SourceInterface:   sourceInterface,
			DestinationIP:     flow.DestinationIP,
			DestinationPort:   flow.DestinationPort,
			DestinationDomain: destinationDomain,
			RuleMatch:         ruleMatch,
			UploadBytes:       flow.UploadBytes,
			DownloadBytes:     flow.DownloadBytes,
		})
	}
	if s.diagLog != nil {
		s.diagLog.Debugf(
			"flow_inspector collect vpn=%s interface=%s compiled_rules=%d parsed=%d matched=%d emitted=%d",
			vpnName,
			interfaceName,
			len(compiledRules),
			sourceParsed,
			matched,
			len(result),
		)
		if matchedByMark > 0 {
			s.diagLog.Debugf("flow_inspector collect vpn=%s matched_via_conntrack_mark=%d mark=0x%x", vpnName, matchedByMark, vpnMark)
		}
		if vpnMark >= 200 {
			s.diagLog.Debugf("flow_inspector collect vpn=%s mark_candidates=%d vpn_mark=0x%x", vpnName, eligibleByMark, vpnMark)
		}
		if len(unmatchedReasons) > 0 {
			s.diagLog.Debugf("flow_inspector collect vpn=%s unmatched_reasons=%s", vpnName, formatFlowNoMatchReasons(unmatchedReasons))
		}
		if matched == 0 && sourceParsed > 0 {
			s.diagLog.Warnf(
				"flow_inspector collect vpn=%s produced zero matches from %d parsed flows (compiled_rules=%d, unmatched=%s)",
				vpnName,
				sourceParsed,
				len(compiledRules),
				formatFlowNoMatchReasons(unmatchedReasons),
			)
		}
	}
	return result, interfaceName, nil
}

// MASQUERADE makes the reply destination the gateway's tunnel address.
// A duplicate address across interfaces cannot prove an egress.
func flowAddressOwners(prefixes []interfacePrefix) map[netip.Addr]string {
	owners := make(map[netip.Addr]string, len(prefixes))
	for _, entry := range prefixes {
		if !entry.Address.IsValid() || entry.Address.IsLinkLocalUnicast() {
			continue
		}
		if previous, exists := owners[entry.Address]; exists && previous != entry.Name {
			owners[entry.Address] = ""
			continue
		}
		owners[entry.Address] = entry.Name
	}
	return owners
}

func observedFlowEgress(flow conntrackFlowSample, source netip.Addr, owners map[netip.Addr]string) string {
	if reply, ok := parseIPToAddr(flow.ReplyDestinationIP); ok && reply != source {
		return owners[reply]
	}
	return ""
}

// The translated address can corroborate a tunnel under SplitVPN MASQUERADE,
// but custom SNAT can use an address not assigned to the actual egress. When
// it conflicts with the current policy, keep independently marked flows
// without naming a rule. Never use a mark or translated address as a rule ID.
func flowAttribution(vpnName, iface, natIface, markedVPN string, policy flowPolicyMatch) (bool, *compiledFlowRule) {
	if markedVPN != "" && markedVPN != vpnName {
		return false, nil
	}
	viaMark := markedVPN == vpnName
	natKnown := iface != "" && natIface != ""
	natAgrees := natKnown && strings.EqualFold(natIface, iface)
	if natKnown && !natAgrees {
		return viaMark, nil
	}
	if policy.VPN == vpnName {
		return true, policy.Rule
	}
	return natAgrees || viaMark, nil
}
