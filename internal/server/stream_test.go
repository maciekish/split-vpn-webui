package server

import (
	"sync"
	"testing"
)

func TestRemoveWatcherLeavesChannelOwnedByRequest(t *testing.T) {
	s := &Server{watchers: make(map[chan streamMessage]struct{})}
	ch := make(chan streamMessage, 1)
	s.addWatcher(ch)
	s.removeWatcher(ch)

	if len(s.watchers) != 0 {
		t.Fatalf("expected watcher to be removed")
	}

	select {
	case _, ok := <-ch:
		if !ok {
			t.Fatalf("removeWatcher must not close a request-owned channel")
		}
	default:
	}

	// A broadcaster may already have copied the channel before removal. A
	// final non-blocking send must remain safe after the map entry is gone.
	ch <- streamMessage{Data: []byte("{\"ok\":true}")}
}

func TestWatcherRemovalAndBroadcastAreRaceSafe(t *testing.T) {
	s := &Server{watchers: make(map[chan streamMessage]struct{})}

	for range 1_000 {
		ch := make(chan streamMessage, 1)
		s.addWatcher(ch)

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			s.broadcastEvent("test", map[string]bool{"ok": true})
		}()
		go func() {
			defer wg.Done()
			s.removeWatcher(ch)
		}()
		wg.Wait()
	}
}
