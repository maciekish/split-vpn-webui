package routing

import (
	"fmt"
	"strings"
)

// Read entire tables so a missing root is distinguishable from a failed
// inspection. After a partial cutover neither generation may be safe to flush.
func (m *RuleManager) detectActiveVariant() (string, error) {
	active := ""
	for _, tool := range []string{"iptables", "ip6tables"} {
		for _, table := range []string{"mangle", "nat"} {
			out, err := m.exec.Output(tool, "-t", table, "-S")
			if err != nil {
				return "", fmt.Errorf("read %s %s generation: %w", tool, table, err)
			}
			seen := map[string]bool{}
			for _, line := range strings.Split(string(out), "\n") {
				if !strings.HasPrefix(line, "-A SVPN_") {
					continue
				}
				f := strings.Fields(line)
				if len(f) < 2 {
					continue
				}
				root := f[1]
				if root != markChainName && root != mssChainName && root != natChainName {
					continue
				}
				// Old installations have inline MARK/MASQUERADE/TCPMSS rules.
				if !strings.Contains(line, root+"_") {
					continue
				}
				if len(f) != 4 || f[2] != "-j" || seen[root] || (f[3] != root+"_A" && f[3] != root+"_B") {
					return "", fmt.Errorf("unexpected or duplicate %s %s generation jump", tool, root)
				}
				seen[root] = true
				variant := markChainName + strings.TrimPrefix(f[3], root)
				if active != "" && active != variant {
					return "", fmt.Errorf("split firewall generations at %s %s; refusing to flush either", tool, root)
				}
				active = variant
			}
		}
	}
	return active, nil
}
