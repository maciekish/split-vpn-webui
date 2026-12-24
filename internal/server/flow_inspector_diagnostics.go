package server

import (
	"fmt"
	"net/netip"
	"sort"
	"strings"
)

type flowNoMatchReason string

const (
	flowNoMatchUnknown           flowNoMatchReason = "unknown"
	flowNoMatchSourcePrefix      flowNoMatchReason = "source-prefix"
	flowNoMatchSourceInterface   flowNoMatchReason = "source-interface"
	flowNoMatchSourceMAC         flowNoMatchReason = "source-mac"
	flowNoMatchDestinationPrefix flowNoMatchReason = "destination-prefix"
	flowNoMatchDestinationPort   flowNoMatchReason = "destination-port"
	flowNoMatchExcluded          flowNoMatchReason = "excluded"
)

func detectFlowNoMatchReason(
	rules []compiledFlowRule,
	flow conntrackFlowSample,
	sourceAddr netip.Addr,
	destinationAddr netip.Addr,
	sourceMAC string,
	sourceInterface string,
) flowNoMatchReason {
	sourceMAC = strings.ToLower(strings.TrimSpace(sourceMAC))
	sourceInterface = strings.ToLower(strings.TrimSpace(sourceInterface))
	counts := map[flowNoMatchReason]int{}
	for _, rule := range rules {
		if rule.RequiresSourcePrefix && !prefixContains(rule.SourcePrefixes, sourceAddr) {
			counts[flowNoMatchSourcePrefix]++
			continue
		}
		if len(rule.SourceInterfaces) > 0 {
			if sourceInterface == "" {
				counts[flowNoMatchSourceInterface]++
				continue
			}
			if _, ok := rule.SourceInterfaces[sourceInterface]; !ok {
				counts[flowNoMatchSourceInterface]++
				continue
			}
		}
		if len(rule.SourceMACs) > 0 {
			if sourceMAC == "" {
				counts[flowNoMatchSourceMAC]++
				continue
			}
			if _, ok := rule.SourceMACs[sourceMAC]; !ok {
				counts[flowNoMatchSourceMAC]++
				continue
			}
		}
		if rule.RequiresExcludedSourcePrefix && prefixContains(rule.ExcludedSourcePrefixes, sourceAddr) {
			counts[flowNoMatchExcluded]++
			continue
		}
		if _, excluded := rule.ExcludedSourceMACs[sourceMAC]; excluded {
			counts[flowNoMatchExcluded]++
			continue
		}
		if rule.RequiresDestinationPrefix && !prefixContains(rule.DestinationPrefixes, destinationAddr) {
			counts[flowNoMatchDestinationPrefix]++
			continue
		}
		if len(rule.DestinationPorts) > 0 && !matchDestinationPort(rule.DestinationPorts, flow.Protocol, flow.DestinationPort) {
			counts[flowNoMatchDestinationPort]++
			continue
		}
		if rule.RequiresExcludedDestinationPrefix && prefixContains(rule.ExcludedDestinationPrefixes, destinationAddr) {
			counts[flowNoMatchExcluded]++
			continue
		}
		if len(rule.ExcludedDestinationPorts) > 0 && matchDestinationPort(rule.ExcludedDestinationPorts, flow.Protocol, flow.DestinationPort) {
			counts[flowNoMatchExcluded]++
			continue
		}
		if rule.ExcludeMulticast && isMulticastAddress(destinationAddr) {
			counts[flowNoMatchExcluded]++
			continue
		}
	}
	if len(counts) == 0 {
		return flowNoMatchUnknown
	}
	return dominantFlowNoMatchReason(counts)
}

func dominantFlowNoMatchReason(counts map[flowNoMatchReason]int) flowNoMatchReason {
	if len(counts) == 0 {
		return flowNoMatchUnknown
	}
	bestReason := flowNoMatchUnknown
	bestCount := -1
	for _, reason := range []flowNoMatchReason{
		flowNoMatchSourcePrefix,
		flowNoMatchSourceInterface,
		flowNoMatchSourceMAC,
		flowNoMatchDestinationPrefix,
		flowNoMatchDestinationPort,
		flowNoMatchExcluded,
		flowNoMatchUnknown,
	} {
		count := counts[reason]
		if count > bestCount {
			bestCount = count
			bestReason = reason
		}
	}
	if bestCount <= 0 {
		return flowNoMatchUnknown
	}
	return bestReason
}

func formatFlowNoMatchReasons(counts map[flowNoMatchReason]int) string {
	if len(counts) == 0 {
		return ""
	}
	ordered := make([]flowNoMatchReason, 0, len(counts))
	for reason := range counts {
		ordered = append(ordered, reason)
	}
	sort.Slice(ordered, func(i, j int) bool {
		leftCount := counts[ordered[i]]
		rightCount := counts[ordered[j]]
		if leftCount == rightCount {
			return ordered[i] < ordered[j]
		}
		return leftCount > rightCount
	})
	parts := make([]string, 0, len(ordered))
	for _, reason := range ordered {
		parts = append(parts, fmt.Sprintf("%s=%d", reason, counts[reason]))
	}
	return strings.Join(parts, ",")
}
