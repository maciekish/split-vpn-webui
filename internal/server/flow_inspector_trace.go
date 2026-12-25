package server

import (
	"context"
	"log"
	"sync"
	"time"

	"split-vpn-webui/internal/flowtrace"
)

// Not all kernels include CTA_ID in NFLOG records. Only associate a hit
// bracketed by two conntrack snapshots with the same ID and original tuple.
// A missed event costs coverage, not a guess presented as an observation.
const (
	traceIdle     = 10 * time.Second
	traceCapacity = 4096
)

type traceWindow struct {
	since time.Time
	ids   map[string]uint32
	hits  map[string]flowtrace.Event
}

func (w *traceWindow) record(hit flowtrace.Event) {
	if !hit.At.After(w.since) || w.hits == nil {
		return
	}
	key := flowSampleKey(hit.Protocol, hit.Source.Addr().String(), int(hit.Source.Port()), hit.Destination.Addr().String(), int(hit.Destination.Port()))
	if w.ids[key] == 0 {
		return
	}
	prior, ok := w.hits[key]
	if !ok && len(w.hits) >= traceCapacity {
		return
	}
	if hit.At.After(prior.At) {
		w.hits[key] = hit
	}
}

func (w *traceWindow) advance(flows []conntrackFlowSample, start, end time.Time) {
	next := traceWindow{since: end, ids: make(map[string]uint32, min(len(flows), traceCapacity)), hits: make(map[string]flowtrace.Event)}
	for i := range flows {
		f := &flows[i]
		f.Hit = nil
		if f.ID == 0 || len(next.ids) >= traceCapacity {
			continue
		}
		next.ids[f.Key] = f.ID
		hit, ok := w.hits[f.Key]
		if !ok || w.ids[f.Key] != f.ID || !hit.At.Before(start) || start.Sub(hit.At) > traceIdle {
			continue
		}
		f.Hit = &hit
		next.hits[f.Key] = hit
	}
	*w = next
}

type packetReader interface {
	Receive() ([]flowtrace.Event, error)
	Close() error
}
type traceRouting interface{ SetFlowRuleTracking(bool) error }

type tracedRunner struct {
	// poll serializes snapshots, setting changes, idle expiry and teardown.
	// mu protects only the event window, never a kernel command.
	poll              sync.Mutex
	mu                sync.Mutex
	base, withID      conntrackRunner
	routes            traceRouting
	enabled           func() bool
	open              func() (packetReader, error)
	reader            packetReader
	window            traceWindow
	idle              *time.Timer
	unavailableUntil  time.Time
	closing, shutdown bool
}

func (s *Server) flowTrackingEnabled() bool {
	if s.settings == nil || s.routingManager == nil {
		return false
	}
	cfg, err := s.settings.Get()
	return err == nil && cfg.FlowRuleTracking
}

func (r *tracedRunner) Snapshot(ctx context.Context) ([]conntrackFlowSample, error) {
	r.poll.Lock()
	defer r.poll.Unlock()
	if r.shutdown || r.closing || time.Now().Before(r.unavailableUntil) {
		return r.base.Snapshot(ctx)
	}
	if !r.enabled() {
		if r.reader != nil {
			_ = r.stopLocked()
		}
		return r.base.Snapshot(ctx)
	}
	// Freeze evidence before the dump: do not attribute packets that arrive
	// while the row they belong to is disappearing from conntrack.
	r.mu.Lock()
	window := r.window
	r.window = traceWindow{}
	r.mu.Unlock()
	start := time.Now()
	flows, err := r.withID.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	window.advance(flows, start, time.Now())
	if len(window.ids) == 0 {
		if len(flows) > 0 {
			r.unavailableUntil = time.Now().Add(30 * time.Second)
		}
		_ = r.stopLocked()
		return flows, nil
	}
	if r.reader == nil {
		reader, err := r.open()
		if err != nil {
			r.unavailableUntil = time.Now().Add(30 * time.Second)
			return flows, nil
		}
		r.reader = reader
		go r.receive(reader)
	}
	// Only the first poll, or the first one after a policy rebuild, changes
	// the firewall. If the dedicated group cannot be bound we never get here.
	if err := r.routes.SetFlowRuleTracking(true); err != nil {
		log.Printf("flow inspector: packet tracking unavailable: %v", err)
		r.unavailableUntil = time.Now().Add(30 * time.Second)
		_ = r.stopLocked()
		return flows, nil
	}
	r.mu.Lock()
	r.window = window
	r.mu.Unlock()
	r.armLocked(traceIdle)
	return flows, nil
}

func (r *tracedRunner) armLocked(timeout time.Duration) {
	if r.idle != nil {
		r.idle.Stop()
	}
	var timer *time.Timer
	timer = time.AfterFunc(timeout, func() {
		r.poll.Lock()
		defer r.poll.Unlock()
		if r.idle == timer {
			_ = r.stopLocked()
		}
	})
	r.idle = timer
}

func (r *tracedRunner) receive(reader packetReader) {
	for {
		batch, err := reader.Receive()
		if err != nil {
			r.poll.Lock()
			if r.reader == reader && !r.closing {
				r.unavailableUntil = time.Now().Add(30 * time.Second)
				_ = r.stopLocked()
			}
			r.poll.Unlock()
			return
		}
		r.mu.Lock()
		for _, e := range batch {
			r.window.record(e)
		}
		r.mu.Unlock()
	}
}

func (r *tracedRunner) stopLocked() error {
	if r.idle != nil {
		r.idle.Stop()
		r.idle = nil
	}
	r.mu.Lock()
	r.window = traceWindow{}
	r.mu.Unlock()
	if r.reader == nil {
		return nil
	}
	// Keep the group reserved if removal is temporarily blocked. Do not
	// collect or publish any more observations while retrying the detach.
	r.closing = true
	if err := r.routes.SetFlowRuleTracking(false); err != nil {
		log.Printf("flow inspector: packet tracking cleanup pending: %v", err)
		if !r.shutdown {
			r.armLocked(3 * time.Second)
		}
		return err
	}
	_ = r.reader.Close()
	r.reader = nil
	r.closing = false
	return nil
}

func (r *tracedRunner) stop() error {
	r.poll.Lock()
	defer r.poll.Unlock()
	return r.stopLocked()
}

func (s *Server) syncFlowRuleTracking() error {
	r, ok := s.flowRunner.(*tracedRunner)
	if !ok {
		return nil
	}
	r.poll.Lock()
	defer r.poll.Unlock()
	r.unavailableUntil = time.Time{}
	if !r.enabled() {
		return r.stopLocked()
	}
	// Enabling is permission to sample, never a request to start a session.
	return nil
}

func (s *Server) ShutdownFlowTracking() error {
	r, ok := s.flowRunner.(*tracedRunner)
	if !ok {
		return nil
	}
	r.poll.Lock()
	defer r.poll.Unlock()
	r.shutdown = true
	// A timer cannot be relied on once main is exiting. Retry once
	// synchronously; each restore has its own lock and command deadline.
	if err := r.stopLocked(); err != nil {
		time.Sleep(100 * time.Millisecond)
		return r.stopLocked()
	}
	return nil
}

func (s *Server) flowTrackingStatus() string {
	r, ok := s.flowRunner.(*tracedRunner)
	if !ok {
		return "off"
	}
	r.poll.Lock()
	defer r.poll.Unlock()
	switch {
	case r.closing:
		return "unavailable"
	case r.shutdown || !r.enabled():
		return "off"
	case r.reader != nil:
		return "active"
	case time.Now().Before(r.unavailableUntil):
		return "unavailable"
	default:
		return "pending"
	}
}

// Rule identity and actual packet mark are independent evidence. Never
// promote a replayed match, stale rule slot, or ambiguous mark to Observed.
func observedPolicy(hit *flowtrace.Event, index map[string]*compiledFlowRule, marks map[string]uint32) flowPolicyMatch {
	if hit == nil {
		return flowPolicyMatch{}
	}
	rule := index[hit.Prefix]
	if rule == nil || marks[rule.EgressVPN] != hit.Mark || resolveFlowMark(hit.Mark, marks) != rule.EgressVPN {
		return flowPolicyMatch{}
	}
	return flowPolicyMatch{VPN: rule.EgressVPN, Rule: rule}
}

func (s *Server) stopObservationIfIdle() error {
	runner, ok := s.flowRunner.(*tracedRunner)
	if !ok {
		return nil
	}
	s.flowInspector.mu.Lock()
	defer s.flowInspector.mu.Unlock()
	s.flowInspector.cleanupExpiredSessionsLocked(s.flowInspector.now())
	if len(s.flowInspector.sessions) == 0 {
		return runner.stop()
	}
	return nil
}

func (i *vpnFlowInspector) validatePoll(vpn, id string) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.cleanupExpiredSessionsLocked(i.now())
	session, ok := i.sessions[id]
	if !ok {
		return errFlowInspectorSessionNotFound
	}
	if session.VPNName != vpn {
		return errFlowInspectorVPNMismatch
	}
	return nil
}
