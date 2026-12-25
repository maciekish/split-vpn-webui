package server

import (
	"context"
	"errors"
	"testing"
	"time"

	"split-vpn-webui/internal/flowtrace"
)

type lifecycleDump uint32

func (id lifecycleDump) Snapshot(context.Context) ([]conntrackFlowSample, error) {
	return []conntrackFlowSample{{Key: "test", ID: uint32(id)}}, nil
}

type lifecycleReader struct{ done chan struct{} }

func (r *lifecycleReader) Receive() ([]flowtrace.Event, error) {
	<-r.done
	return nil, errors.New("closed")
}
func (r *lifecycleReader) Close() error { close(r.done); return nil }

type lifecycleFixture struct {
	server                              *Server
	r                                   *tracedRunner
	on, bindBusy, failAttach, installed bool
	opens, stops, failStops             int
}

func (f *lifecycleFixture) SetFlowRuleTracking(on bool) error {
	if on && f.failAttach {
		return errors.New("unsupported extension")
	}
	if !on {
		f.stops++
		if f.stops <= f.failStops {
			return errors.New("firewall busy")
		}
	}
	f.installed = on
	return nil
}

func newLifecycle(t *testing.T) *lifecycleFixture {
	t.Helper()
	f := &lifecycleFixture{}
	r := &tracedRunner{base: lifecycleDump(0), withID: lifecycleDump(5), routes: f, enabled: func() bool { return f.on }}
	r.open = func() (packetReader, error) {
		f.opens++
		if f.bindBusy {
			return nil, errors.New("group occupied")
		}
		return &lifecycleReader{done: make(chan struct{})}, nil
	}
	f.r = r
	f.server = &Server{flowRunner: r, flowInspector: newVPNFlowInspector()}
	t.Cleanup(func() {
		if err := f.server.ShutdownFlowTracking(); err != nil {
			t.Error(err)
		}
	})
	return f
}

func (f *lifecycleFixture) snapshot(t *testing.T, wantStatus string, wantID uint32) {
	t.Helper()
	rows, err := f.r.Snapshot(context.Background())
	if err != nil || len(rows) != 1 || rows[0].ID != wantID || f.server.flowTrackingStatus() != wantStatus {
		t.Fatalf("expected %s / %d; got %s %+v %v", wantStatus, wantID, f.server.flowTrackingStatus(), rows, err)
	}
}

func TestTraceOptInAndLastViewer(t *testing.T) {
	f := newLifecycle(t)
	f.snapshot(t, "off", 0)
	f.on = true
	if err := f.server.syncFlowRuleTracking(); err != nil || f.server.flowTrackingStatus() != "pending" || f.opens != 0 || f.installed {
		t.Fatalf("setting alone must never start observation: %v", err)
	}
	i := f.server.flowInspector
	a, err := i.startSession("a", "wg0")
	if err != nil {
		t.Fatal(err)
	}
	b, err := i.startSession("b", "wg1")
	if err != nil {
		t.Fatal(err)
	}
	f.snapshot(t, "active", 5)
	f.snapshot(t, "active", 5)
	if i.stopSession("a", a) != nil || f.server.stopObservationIfIdle() != nil || !f.installed || f.opens != 1 || f.stops != 0 {
		t.Fatal("lost shared observation")
	}
	if i.stopSession("b", b) != nil || f.server.stopObservationIfIdle() != nil || f.installed || f.stops != 1 || f.r.reader != nil {
		t.Fatal("not stopped with last viewer")
	}
	if i.validatePoll("b", b) == nil {
		t.Fatal("late poll could restart observation")
	}
	f.snapshot(t, "active", 5)
	f.on = false
	if err := f.server.syncFlowRuleTracking(); err != nil || f.installed {
		t.Fatal("disable didn't stop", err)
	}
	f.snapshot(t, "off", 0)
	f.on = true
	f.snapshot(t, "active", 5)
	f.on = false // e.g. settings restored out of band
	f.snapshot(t, "off", 0)
	if f.installed {
		t.Fatal("poll left observation active after preference changed")
	}
}

func TestTraceUnavailableFallsBack(t *testing.T) {
	for _, tc := range []string{"busy", "unsupported", "no id"} {
		t.Run(tc, func(t *testing.T) {
			f := newLifecycle(t)
			f.on = true
			f.bindBusy = tc == "busy"
			f.failAttach = tc == "unsupported"
			id := uint32(5)
			if tc == "no id" {
				f.r.withID = lifecycleDump(0)
				id = 0
			}
			f.snapshot(t, "unavailable", id)
			n := f.opens
			f.snapshot(t, "unavailable", 0)
			if f.installed || f.opens != n || f.r.reader != nil || tc == "no id" && n > 0 || tc == "busy" && f.stops != 0 {
				t.Fatal("unavailable capture changed routing or kept work alive")
			}
		})
	}
}

func TestTraceExpiryAndShutdownRetry(t *testing.T) {
	f := newLifecycle(t)
	f.on = true
	f.snapshot(t, "active", 5)
	f.r.poll.Lock()
	f.r.armLocked(10 * time.Millisecond)
	f.r.poll.Unlock()
	until := time.Now().Add(2 * time.Second)
	for f.server.flowTrackingStatus() == "active" && time.Now().Before(until) {
		time.Sleep(time.Millisecond)
	}
	if f.server.flowTrackingStatus() != "pending" || f.installed || f.r.reader != nil {
		t.Fatal("idle capture did not expire")
	}
	f.snapshot(t, "active", 5)
	f.failStops = f.stops + 1
	if err := f.server.ShutdownFlowTracking(); err != nil || f.installed || f.r.reader != nil || f.r.idle != nil {
		t.Fatalf("shutdown did not retry cleanup: %v", err)
	}
	f.snapshot(t, "off", 0)
}
