package routing

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"sort"
	"strings"
	"sync"

	"split-vpn-webui/internal/vpn"
)

// VPNLister provides VPN profiles for routing decisions.
type VPNLister interface {
	List() ([]*vpn.VPNProfile, error)
}

// DNSManager abstracts dnsmasq operations for tests.
type DNSManager interface {
	GenerateDnsmasqConf(groups []DomainGroup) string
	WriteDnsmasqConf(content string) error
	ReloadDnsmasq() error
}

// RuleApplier abstracts iptables/ip rule operations for tests.
type RuleApplier interface {
	ApplyRules(bindings []RouteBinding) error
	FlushRules() error
}

// Manager orchestrates group persistence and runtime routing state.
type Manager struct {
	store     *Store
	ipset     IPSetOperator
	dnsmasq   DNSManager
	rules     RuleApplier
	vpnLister VPNLister
	mu        sync.Mutex

	remoteMu    sync.RWMutex
	remoteLists RemoteListProvider
}

// NewManager creates a routing manager with concrete dependencies.
func NewManager(db *sql.DB, vpnLister VPNLister) (*Manager, error) {
	store, err := NewStore(db)
	if err != nil {
		return nil, err
	}
	dnsmasq, err := NewDnsmasqManager(nil)
	if err != nil {
		return nil, err
	}
	return &Manager{
		store:     store,
		ipset:     NewIPSetManager(nil),
		dnsmasq:   dnsmasq,
		rules:     NewRuleManager(nil),
		vpnLister: vpnLister,
	}, nil
}

// NewManagerWithDeps creates a manager with injected dependencies for tests.
func NewManagerWithDeps(store *Store, ipset IPSetOperator, dnsmasq DNSManager, rules RuleApplier, vpnLister VPNLister) (*Manager, error) {
	switch {
	case store == nil:
		return nil, fmt.Errorf("store is required")
	case ipset == nil:
		return nil, fmt.Errorf("ipset manager is required")
	case dnsmasq == nil:
		return nil, fmt.Errorf("dnsmasq manager is required")
	case rules == nil:
		return nil, fmt.Errorf("rule manager is required")
	case vpnLister == nil:
		return nil, fmt.Errorf("vpn lister is required")
	}
	return &Manager{store: store, ipset: ipset, dnsmasq: dnsmasq, rules: rules, vpnLister: vpnLister}, nil
}

// SetRemoteListProvider registers the source of remote list contents. Rules
// referencing a remote list are expanded with its entries on every read that
// drives runtime routing state.
func (m *Manager) SetRemoteListProvider(provider RemoteListProvider) {
	m.remoteMu.Lock()
	defer m.remoteMu.Unlock()
	m.remoteLists = provider
}

func (m *Manager) remoteListProvider() RemoteListProvider {
	m.remoteMu.RLock()
	defer m.remoteMu.RUnlock()
	return m.remoteLists
}

// ListGroups returns enabled groups with remote list references expanded into
// concrete selectors. Use ListGroupsRaw for saved configuration.
func (m *Manager) ListGroups(ctx context.Context) ([]DomainGroup, error) {
	groups, err := m.store.List(ctx)
	if err != nil {
		return nil, err
	}
	active := groups[:0]
	for _, group := range groups {
		if group.IsEnabled() {
			active = append(active, group)
		}
	}
	return m.expandGroups(ctx, active)
}

// ListGroupsRaw returns persisted groups exactly as stored, without remote list
// expansion. Use it for editing and backup, never for applying routing state.
func (m *Manager) ListGroupsRaw(ctx context.Context) ([]DomainGroup, error) {
	return m.store.List(ctx)
}

// RemoteListReferences returns the names of groups whose rules reference the
// given remote list.
func (m *Manager) RemoteListReferences(ctx context.Context, listName string) ([]string, error) {
	target := strings.ToLower(strings.TrimSpace(listName))
	if target == "" {
		return nil, nil
	}
	groups, err := m.store.List(ctx)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{})
	names := make([]string, 0)
	for _, group := range groups {
		for _, rule := range group.Rules {
			for _, name := range rule.RemoteLists {
				if strings.ToLower(strings.TrimSpace(name)) != target {
					continue
				}
				if _, exists := seen[group.Name]; exists {
					continue
				}
				seen[group.Name] = struct{}{}
				names = append(names, group.Name)
			}
		}
	}
	sort.Strings(names)
	return names, nil
}

func (m *Manager) expandGroups(ctx context.Context, groups []DomainGroup) ([]DomainGroup, error) {
	provider := m.remoteListProvider()
	if provider == nil {
		return groups, nil
	}
	contents, err := provider.RemoteListContents(ctx)
	if err != nil {
		return nil, err
	}
	return expandGroupsWithRemoteLists(groups, contents), nil
}

func (m *Manager) LoadResolverSnapshot(ctx context.Context) (map[ResolverSelector]ResolverValues, error) {
	return m.store.LoadResolverSnapshot(ctx)
}

func (m *Manager) LoadPrewarmSnapshot(ctx context.Context) (map[string]ResolverValues, error) {
	return m.store.LoadPrewarmSnapshot(ctx)
}

// ReplaceResolverSnapshot refreshes resolver cache rows and applies destination set updates.
func (m *Manager) ReplaceResolverSnapshot(ctx context.Context, snapshot map[ResolverSelector]ResolverValues) error {
	return m.UpsertResolverSnapshot(ctx, snapshot)
}

// UpsertResolverSnapshot refreshes resolver cache rows and applies destination set updates.
func (m *Manager) UpsertResolverSnapshot(ctx context.Context, snapshot map[ResolverSelector]ResolverValues) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.applyResolverSnapshotLocked(ctx, snapshot)
}

// UpsertPrewarmSnapshot refreshes pre-warm cache rows and applies destination set updates.
func (m *Manager) UpsertPrewarmSnapshot(ctx context.Context, snapshot map[string]ResolverValues) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.applyPrewarmSnapshotLocked(ctx, snapshot)
}

// ClearResolverCache removes cached resolver rows and reapplies destination sets.
func (m *Manager) ClearResolverCache(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.store.ClearResolverCache(ctx); err != nil {
		return err
	}
	return m.applyCachedDestinationSetsLocked(ctx)
}

// ClearPrewarmCache removes cached pre-warm rows and reapplies destination sets.
func (m *Manager) ClearPrewarmCache(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.store.ClearPrewarmCache(ctx); err != nil {
		return err
	}
	return m.applyCachedDestinationSetsLocked(ctx)
}

func (m *Manager) GetGroup(ctx context.Context, id int64) (*DomainGroup, error) {
	return m.store.Get(ctx, id)
}

func (m *Manager) CreateGroup(ctx context.Context, group DomainGroup) (*DomainGroup, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.validateEgressVPN(group.EgressVPN); err != nil {
		return nil, err
	}
	if err := m.validateRemoteLists(ctx, group); err != nil {
		return nil, err
	}

	created, err := m.store.Create(ctx, group)
	if err != nil {
		return nil, err
	}
	if err := m.applyLocked(ctx); err != nil {
		return nil, err
	}
	return created, nil
}

func (m *Manager) UpdateGroup(ctx context.Context, id int64, group DomainGroup) (*DomainGroup, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.validateEgressVPN(group.EgressVPN); err != nil {
		return nil, err
	}
	if err := m.validateRemoteLists(ctx, group); err != nil {
		return nil, err
	}

	updated, err := m.store.Update(ctx, id, group)
	if err != nil {
		return nil, err
	}
	if err := m.applyLocked(ctx); err != nil {
		return nil, err
	}
	return updated, nil
}

func (m *Manager) DeleteGroup(ctx context.Context, id int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.store.Delete(ctx, id); err != nil {
		return err
	}
	if err := m.applyLocked(ctx); err != nil {
		return err
	}
	return nil
}

// Apply makes runtime routing state match the persisted groups.
func (m *Manager) Apply(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.applyLocked(ctx)
}

// ReplaceState replaces persisted groups and resolver snapshot, then applies runtime state once.
func (m *Manager) ReplaceState(
	ctx context.Context,
	groups []DomainGroup,
	snapshot map[ResolverSelector]ResolverValues,
) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	for _, group := range groups {
		if err := m.validateEgressVPN(group.EgressVPN); err != nil {
			return err
		}
	}
	if err := m.store.ReplaceAll(ctx, groups, snapshot); err != nil {
		return err
	}
	return m.applyLocked(ctx)
}

func (m *Manager) applyLocked(ctx context.Context) error {
	groups, err := m.ListGroups(ctx)
	if err != nil {
		return err
	}

	if len(groups) == 0 {
		if err := m.rules.FlushRules(); err != nil {
			return err
		}
		if err := m.cleanupStaleSets(map[string]struct{}{}); err != nil {
			return err
		}
		content := m.dnsmasq.GenerateDnsmasqConf(groups)
		if err := m.dnsmasq.WriteDnsmasqConf(content); err != nil {
			return err
		}
		if err := m.dnsmasq.ReloadDnsmasq(); err != nil {
			return err
		}
		return nil
	}

	profiles, err := m.vpnLister.List()
	if err != nil {
		return err
	}
	vpnByName := make(map[string]*vpn.VPNProfile, len(profiles))
	for _, profile := range profiles {
		if profile == nil {
			continue
		}
		vpnByName[profile.Name] = profile
	}

	if err := m.store.PurgeExpiredResolverCache(ctx); err != nil {
		return err
	}
	if err := m.store.PurgeExpiredPrewarmCache(ctx); err != nil {
		return err
	}

	resolved, err := m.store.LoadResolverSnapshot(ctx)
	if err != nil {
		return err
	}
	prewarmed, err := m.store.LoadPrewarmSnapshot(ctx)
	if err != nil {
		return err
	}

	activeSets := make(map[string]struct{})
	desiredSets := make(map[string]desiredSetDefinition)
	bindings := make([]RouteBinding, 0)
	sort.Slice(groups, func(i, j int) bool { return groups[i].Name < groups[j].Name })
	for _, group := range groups {
		profile, ok := vpnByName[group.EgressVPN]
		if !ok {
			return fmt.Errorf("group %q references missing egress vpn %q", group.Name, group.EgressVPN)
		}
		if profile.RouteTable < 200 {
			return fmt.Errorf("group %q references vpn %q with invalid route table %d", group.Name, profile.Name, profile.RouteTable)
		}
		if profile.FWMark < 200 {
			return fmt.Errorf("group %q references vpn %q with invalid fwmark %d", group.Name, profile.Name, profile.FWMark)
		}
		if strings.TrimSpace(profile.InterfaceName) == "" {
			return fmt.Errorf("group %q references vpn %q with empty interface", group.Name, profile.Name)
		}

		for ruleIndex, rule := range group.Rules {
			if !ruleHasSelectors(rule) {
				// Comment-only or disabled rule: persist for editing, but do not
				// create runtime bindings.
				continue
			}
			binding, err := m.buildBinding(group, rule, ruleIndex, profile, resolved, prewarmed, activeSets, desiredSets)
			if err != nil {
				return err
			}
			bindings = append(bindings, binding)
		}
	}
	if err := m.applyDesiredSets(desiredSets); err != nil {
		return err
	}

	content := m.dnsmasq.GenerateDnsmasqConf(groups)
	if err := m.dnsmasq.WriteDnsmasqConf(content); err != nil {
		return err
	}
	if err := m.dnsmasq.ReloadDnsmasq(); err != nil {
		return err
	}
	if err := m.rules.ApplyRules(bindings); err != nil {
		return err
	}
	if err := m.cleanupStaleSets(activeSets); err != nil {
		return err
	}
	return nil
}

func (m *Manager) buildBinding(
	group DomainGroup,
	rule RoutingRule,
	ruleIndex int,
	profile *vpn.VPNProfile,
	resolved map[ResolverSelector]ResolverValues,
	prewarmed map[string]ResolverValues,
	activeSets map[string]struct{},
	desiredSets map[string]desiredSetDefinition,
) (RouteBinding, error) {
	pair := RuleSetNames(group.Name, ruleIndex)
	needsSource := len(rule.SourceCIDRs) > 0
	needsExcludedSource := len(rule.ExcludedSourceCIDRs) > 0
	needsDestination := ruleNeedsDestinationSet(rule)
	needsExcludedDestination := ruleNeedsExcludedDestinationSet(rule)

	if needsSource {
		sourceV4, sourceV6 := splitCIDRsByFamily(rule.SourceCIDRs)
		queueDesiredSet(desiredSets, activeSets, pair.SourceV4, "inet", sourceV4, 0)
		queueDesiredSet(desiredSets, activeSets, pair.SourceV6, "inet6", sourceV6, 0)
	}
	if needsExcludedSource {
		sourceV4, sourceV6 := splitCIDRsByFamily(rule.ExcludedSourceCIDRs)
		queueDesiredSet(desiredSets, activeSets, pair.ExcludedSourceV4, "inet", sourceV4, 0)
		queueDesiredSet(desiredSets, activeSets, pair.ExcludedSourceV6, "inet6", sourceV6, 0)
	}

	if needsDestination {
		destEntries := mergeResolvedDestinations(rule, resolved)
		destEntries = append(destEntries, mergePrewarmedDestinations(pair, prewarmed)...)
		destEntries = dedupeSortedStrings(destEntries)
		destV4, destV6 := splitCIDRsByFamily(destEntries)
		queueDesiredSet(desiredSets, activeSets, pair.DestinationV4, "inet", destV4, defaultIPSetTimeoutSeconds)
		queueDesiredSet(desiredSets, activeSets, pair.DestinationV6, "inet6", destV6, defaultIPSetTimeoutSeconds)
	}
	if needsExcludedDestination {
		destEntries := mergeResolvedDestinationExclusions(rule, resolved)
		destEntries = dedupeSortedStrings(destEntries)
		destV4, destV6 := splitCIDRsByFamily(destEntries)
		queueDesiredSet(desiredSets, activeSets, pair.ExcludedDestinationV4, "inet", destV4, defaultIPSetTimeoutSeconds)
		queueDesiredSet(desiredSets, activeSets, pair.ExcludedDestinationV6, "inet6", destV6, defaultIPSetTimeoutSeconds)
	}

	return RouteBinding{
		TracePrefix:              RuleTracePrefix(group, ruleIndex),
		GroupName:                group.Name,
		RuleIndex:                ruleIndex,
		RuleName:                 rule.Name,
		SourceInterfaces:         append([]string(nil), rule.SourceInterfaces...),
		SourceSetV4:              pair.SourceV4,
		SourceSetV6:              pair.SourceV6,
		ExcludedSourceSetV4:      pair.ExcludedSourceV4,
		ExcludedSourceSetV6:      pair.ExcludedSourceV6,
		SourceMACs:               append([]string(nil), rule.SourceMACs...),
		ExcludedSourceMACs:       append([]string(nil), rule.ExcludedSourceMACs...),
		DestinationSetV4:         pair.DestinationV4,
		DestinationSetV6:         pair.DestinationV6,
		ExcludedDestinationSetV4: pair.ExcludedDestinationV4,
		ExcludedDestinationSetV6: pair.ExcludedDestinationV6,
		HasSource:                needsSource,
		HasExcludedSource:        needsExcludedSource,
		HasDestination:           needsDestination,
		HasExcludedDestination:   needsExcludedDestination,
		DestinationPorts:         append([]PortRange(nil), rule.DestinationPorts...),
		ExcludedDestinationPorts: append([]PortRange(nil), rule.ExcludedDestinationPorts...),
		ExcludeMulticast:         RuleExcludeMulticastEnabled(rule),
		Mark:                     profile.FWMark,
		RouteTable:               profile.RouteTable,
		Interface:                profile.InterfaceName,
		EgressVPN:                group.EgressVPN,
		MSSClampV4:               profile.MSSClampV4,
		MSSClampV6:               profile.MSSClampV6,
	}, nil
}

func (m *Manager) cleanupStaleSets(active map[string]struct{}) error {
	existing, err := m.ipset.ListSets(setPrefix)
	if err != nil {
		return err
	}
	for _, setName := range existing {
		if _, keep := active[setName]; keep {
			continue
		}
		if err := m.ipset.DestroySet(setName); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) validateRemoteLists(ctx context.Context, group DomainGroup) error {
	referenced := make([]string, 0)
	for _, rule := range group.Rules {
		referenced = append(referenced, rule.RemoteLists...)
	}
	if len(referenced) == 0 {
		return nil
	}
	provider := m.remoteListProvider()
	if provider == nil {
		return fmt.Errorf("%w: remote lists are unavailable", ErrGroupValidation)
	}
	// Validated against every configured list, not just the enabled ones: a
	// disabled list is a valid reference that simply contributes no entries.
	names, err := provider.RemoteListNames(ctx)
	if err != nil {
		return err
	}
	for _, name := range referenced {
		if _, ok := names[strings.ToLower(strings.TrimSpace(name))]; !ok {
			return fmt.Errorf("%w: remote list %q not found", ErrGroupValidation, name)
		}
	}
	return nil
}

func (m *Manager) validateEgressVPN(name string) error {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return fmt.Errorf("%w: egress vpn is required", ErrGroupValidation)
	}
	vpns, err := m.vpnLister.List()
	if err != nil {
		return err
	}
	for _, profile := range vpns {
		if profile == nil || profile.Name != trimmed {
			continue
		}
		if profile.RouteTable < 200 {
			return fmt.Errorf("%w: egress vpn %q has invalid route table %d", ErrGroupValidation, trimmed, profile.RouteTable)
		}
		if profile.FWMark < 200 {
			return fmt.Errorf("%w: egress vpn %q has invalid fwmark %d", ErrGroupValidation, trimmed, profile.FWMark)
		}
		if strings.TrimSpace(profile.InterfaceName) == "" {
			return fmt.Errorf("%w: egress vpn %q has empty interface", ErrGroupValidation, trimmed)
		}
		return nil
	}
	return fmt.Errorf("%w: egress vpn %q not found", ErrGroupValidation, trimmed)
}

func isIPv6CIDR(value string) bool {
	if strings.Contains(value, ":") {
		return true
	}
	if ip := net.ParseIP(value); ip != nil {
		return ip.To4() == nil
	}
	ip, _, err := net.ParseCIDR(value)
	if err != nil {
		return false
	}
	return ip.To4() == nil
}

func dedupeSortedStrings(raw []string) []string {
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		trimmed := strings.TrimSpace(entry)
		if trimmed == "" {
			continue
		}
		if _, exists := seen[trimmed]; exists {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	sort.Strings(out)
	return out
}
