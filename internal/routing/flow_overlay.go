package routing

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// SetFlowRuleTracking serializes inspector transitions with policy rebuilds.
// No ipset, DNS or policy-route updates are needed. A rebuild retires the
// overlay; the next active poll can attach one using the new bindings.
func (m *Manager) SetFlowRuleTracking(on bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	controller, ok := m.rules.(interface{ SetFlowRuleTracking(bool) error })
	if !ok {
		return errors.New("routing backend does not support flow tracking")
	}
	return controller.SetFlowRuleTracking(on)
}

type tableRestorer interface{ restore(tool, body string) error }

func (osExec) restore(tool, body string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, tool+"-restore", "--noflush", "--wait", "2")
	cmd.Stdin = strings.NewReader(body)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s-restore: %w", tool, err)
	}
	return nil
}

// A -g (not -j) at the head of the regular generation tail-calls the
// sampled policy. Both matches and misses bypass the original generation.
// Removing that one goto restores the untouched ordinary rules and counters.
type overlayFamily struct {
	tool, target string
	add, remove  string
	attached     bool
}

type flowOverlay struct {
	generation string
	bindings   []RouteBinding
	families   []overlayFamily
}

// The same selector compiler emits the normal argv calls and the temporary
// restore batch. Only single, safe xtables tokens may enter restore input.
type traceBatch struct {
	lines  strings.Builder
	chains []string
}

var traceToken = regexp.MustCompile(`^[a-zA-Z0-9_.:/+-]+$`)

func (b *traceBatch) Output(string, ...string) ([]byte, error) {
	return nil, errors.New("trace compiler cannot read system state")
}
func (b *traceBatch) Run(_ string, args ...string) error {
	if len(args) < 4 || args[0] != "-t" || args[1] != "mangle" || (args[2] != "-N" && args[2] != "-A") {
		return errors.New("unexpected trace command")
	}
	for _, token := range args[2:] {
		if !traceToken.MatchString(token) {
			return errors.New("invalid trace argument")
		}
	}
	if args[2] == "-N" {
		b.chains = append(b.chains, args[3])
	}
	b.lines.WriteString(strings.Join(args[2:], " ") + "\n")
	return nil
}

func (o *flowOverlay) compile(tool string) (overlayFamily, error) {
	var batch traceBatch
	compiler := RuleManager{exec: &batch}
	traceGen := o.generation + "_T"
	for i, b := range o.bindings {
		if b.TracePrefix == "" {
			return overlayFamily{}, errors.New("missing installed rule identity")
		}
		if err := compiler.addMarkRulesByFamily(tool, traceGen, b, i, fmt.Sprintf("0x%x", b.Mark)); err != nil {
			return overlayFamily{}, err
		}
	}
	last := generationRuleChainName(traceGen, len(o.bindings)-1, tool == "ip6tables")
	add := "*mangle\n" + batch.lines.String() + "-I " + o.generation + " 1 -g " + last + "\nCOMMIT\n"
	var undo strings.Builder
	fmt.Fprintf(&undo, "*mangle\n-D %s -g %s\n", o.generation, last)
	for _, action := range []string{"-F", "-X"} {
		for _, name := range batch.chains {
			fmt.Fprintf(&undo, "%s %s\n", action, name)
		}
	}
	undo.WriteString("COMMIT\n")
	return overlayFamily{tool: tool, target: last, add: add, remove: undo.String()}, nil
}

func (m *RuleManager) SetFlowRuleTracking(on bool) error {
	o := &m.overlay
	if !on && len(o.families) == 0 {
		return nil
	}
	if on && len(o.families) == 2 && o.families[0].attached && o.families[1].attached {
		return nil
	}
	restorer, ok := m.exec.(tableRestorer)
	if !ok {
		return errors.New("firewall batch update unavailable")
	}
	if len(o.families) != 0 {
		if err := m.detachOverlay(restorer); err != nil {
			return err
		}
	}
	if !on {
		return nil
	}
	if len(o.bindings) == 0 || (o.generation != markChainA && o.generation != markChainB) {
		return errors.New("no installed SplitVPN rules")
	}
	var families []overlayFamily
	for _, tool := range []string{"iptables", "ip6tables"} {
		root, err := m.exec.Output(tool, "-t", "mangle", "-S", markChainName)
		if err != nil || strings.TrimSpace(string(root)) != "-N "+markChainName+"\n-A "+markChainName+" -j "+o.generation {
			return fmt.Errorf("%s policy generation changed", tool)
		}
		family, err := o.compile(tool)
		if err != nil {
			return err
		}
		families = append(families, family)
	}
	o.families = families
	for i := range o.families {
		family := &o.families[i]
		family.attached = true // A timeout may race COMMIT; reconcile on failure.
		if err := restorer.restore(family.tool, family.add); err != nil {
			return errors.Join(err, m.detachOverlay(restorer))
		}
		family.add = ""
	}
	return nil
}

func (m *RuleManager) detachOverlay(restorer tableRestorer) error {
	var failures []error
	for i := range m.overlay.families {
		f := &m.overlay.families[i]
		if !f.attached {
			continue
		}
		if err := restorer.restore(f.tool, f.remove); err != nil {
			// A rejected install or an external firewall reset may have
			// removed the generation itself. A failed chain-specific read
			// can't distinguish that from an unreadable firewall.
			rules, readErr := m.exec.Output(f.tool, "-t", "mangle", "-S")
			if readErr != nil || !detachedFromMangle(string(rules), f.target) {
				failures = append(failures, fmt.Errorf("remove temporary %s rules: %w", f.tool, err))
				continue
			}
		}
		f.attached = false
	}
	if len(failures) == 0 {
		m.overlay.families = nil
	}
	return errors.Join(failures...)
}

// Require a readable table and no remaining references to the temporary
// entry point. An unattached chain declaration isn't a live rule.
func detachedFromMangle(listing, target string) bool {
	seenPolicy := false
	for _, line := range strings.Split(listing, "\n") {
		if strings.HasPrefix(line, "-P PREROUTING ") {
			seenPolicy = true
		}
		if !strings.HasPrefix(line, "-A ") {
			continue
		}
		fields := strings.Fields(line)
		for i := 2; i+1 < len(fields); i++ {
			if (fields[i] == "-g" || fields[i] == "-j") && fields[i+1] == target {
				return false
			}
		}
	}
	return seenPolicy
}
