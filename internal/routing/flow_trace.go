package routing

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"

	"split-vpn-webui/internal/flowtrace"
)

// RuleTracePrefix identifies the installed rule, not just its current position.
// Never interpolate group names, selectors or user-entered text into NFLOG.
func RuleTracePrefix(group DomainGroup, index int) string {
	if index < 0 || index >= len(group.Rules) {
		return ""
	}
	raw, err := json.Marshal([]any{group.ID, group.Name, group.EgressVPN, index, group.Rules[index]})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return "svpn:" + hex.EncodeToString(sum[:16])
}

// These chains are linked backwards. The first true selector in reverse
// order is exactly the last MARK in the original order: no selector depends
// on a previous mark. --goto never pushes a return address. Exclusions and
// misses tail-call the previous binding; a hit returns from the generation
// after one unconditional MARK, even when its sample is rate-limited.
func (m *RuleManager) traceTargets(tool, chain string, binding RouteBinding, index int, mark string) (miss, hit []string, err error) {
	v6 := tool == "ip6tables"
	current := generationRuleChainName(chain, index, v6)
	action := current + "_H"
	miss = []string{"-j", "RETURN"}
	if index > 0 {
		miss = []string{"-g", generationRuleChainName(chain, index-1, v6)}
	}
	hit = []string{"-g", action}
	size := "24" // IPv4 base header + ports; no application data
	if v6 {
		size = "44"
	}
	for _, args := range [][]string{
		{"-N", action},
		{"-A", action, "-j", "MARK", "--set-mark", mark},
		{"-A", action, "-m", "conntrack", "--ctdir", "ORIGINAL", "--ctstatus", "CONFIRMED",
			"-m", "limit", "--limit", "20/second", "--limit-burst", "10",
			"-j", "NFLOG", "--nflog-group", strconv.Itoa(flowtrace.Group), "--nflog-prefix", binding.TracePrefix,
			"--nflog-size", size, "--nflog-threshold", "1"},
	} {
		if err := m.exec.Run(tool, append([]string{"-t", "mangle"}, args...)...); err != nil {
			return nil, nil, fmt.Errorf("prepare %s sampled action %s: %w", tool, action, err)
		}
	}
	return miss, hit, nil
}
