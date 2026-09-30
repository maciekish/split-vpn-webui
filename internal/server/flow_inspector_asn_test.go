package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
)

func TestRIPEDestinationASNLookupCachesResults(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if got := r.URL.Query().Get("resource"); got != "149.154.166.110" {
			t.Fatalf("unexpected resource query: %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{\"status\":\"ok\",\"data\":{\"asns\":[{\"asn\":62041,\"holder\":\"Telegram Messenger Inc\"}]}}"))
	}))
	defer server.Close()

	lookup := newRIPEDestinationASNLookup(server.Client())
	lookup.baseURL = server.URL

	for range 2 {
		info, err := lookup.Lookup(context.Background(), "149.154.166.110")
		if err != nil {
			t.Fatalf("Lookup failed: %v", err)
		}
		if info.Number != "AS62041" || info.Name != "Telegram Messenger Inc" {
			t.Fatalf("unexpected ASN info: %#v", info)
		}
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("expected one upstream request after cache hit, got %d", got)
	}
}

func TestRIPEDestinationASNLookupSkipsPrivateAddresses(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	lookup := newRIPEDestinationASNLookup(server.Client())
	lookup.baseURL = server.URL
	info, err := lookup.Lookup(context.Background(), "10.0.0.1")
	if err != nil {
		t.Fatalf("private Lookup failed: %v", err)
	}
	if info != (destinationASN{}) {
		t.Fatalf("expected no ASN for private address, got %#v", info)
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("expected no upstream request for private address, got %d", got)
	}
}

type fakeDestinationASNLookup struct {
	mu    sync.Mutex
	calls map[string]int
	info  map[string]destinationASN
}

func (f *fakeDestinationASNLookup) Lookup(_ context.Context, ip string) (destinationASN, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[ip]++
	return f.info[ip], nil
}

func TestEnrichFlowSnapshotDeduplicatesDestinationIPs(t *testing.T) {
	lookup := &fakeDestinationASNLookup{
		calls: make(map[string]int),
		info: map[string]destinationASN{
			"149.154.166.110": {Number: "AS62041", Name: "Telegram Messenger Inc"},
			"1.1.1.1":         {Number: "AS13335", Name: "Cloudflare, Inc."},
		},
	}
	s := &Server{flowASNLookup: lookup}
	snapshot := flowInspectorSnapshot{Flows: []flowInspectorRow{
		{DestinationIP: "149.154.166.110"},
		{DestinationIP: "149.154.166.110"},
		{DestinationIP: "1.1.1.1"},
	}}

	s.enrichFlowSnapshot(context.Background(), &snapshot)

	for index := range 2 {
		if snapshot.Flows[index].DestinationASN != "AS62041" {
			t.Fatalf("row %d missing Telegram ASN: %#v", index, snapshot.Flows[index])
		}
	}
	if snapshot.Flows[2].DestinationASN != "AS13335" {
		t.Fatalf("Cloudflare row missing ASN: %#v", snapshot.Flows[2])
	}
	if lookup.calls["149.154.166.110"] != 1 || lookup.calls["1.1.1.1"] != 1 {
		t.Fatalf("expected one lookup per unique IP, got %#v", lookup.calls)
	}
}
