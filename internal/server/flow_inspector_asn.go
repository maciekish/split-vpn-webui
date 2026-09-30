package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

const (
	ripePrefixOverviewEndpoint = "https://stat.ripe.net/data/prefix-overview/data.json"
	destinationASNCacheTTL     = 24 * time.Hour
	destinationASNErrorTTL     = 10 * time.Minute
	destinationASNLookupLimit  = 8
	destinationASNEnrichLimit  = 3 * time.Second
)

type destinationASN struct {
	Number string
	Name   string
}

type destinationASNLookup interface {
	Lookup(context.Context, string) (destinationASN, error)
}

type destinationASNCacheEntry struct {
	value     destinationASN
	expiresAt time.Time
	err       error
}

type ripeDestinationASNLookup struct {
	baseURL string
	client  *http.Client
	now     func() time.Time

	mu    sync.Mutex
	cache map[string]destinationASNCacheEntry
	group singleflight.Group
}

type ripePrefixOverviewResponse struct {
	Status string `json:"status"`
	Data   struct {
		ASNs []struct {
			ASN    int    `json:"asn"`
			Holder string `json:"holder"`
		} `json:"asns"`
	} `json:"data"`
}

func newRIPEDestinationASNLookup(client *http.Client) *ripeDestinationASNLookup {
	if client == nil {
		client = &http.Client{Timeout: 3 * time.Second}
	}
	return &ripeDestinationASNLookup{
		baseURL: ripePrefixOverviewEndpoint,
		client:  client,
		now:     time.Now,
		cache:   make(map[string]destinationASNCacheEntry),
	}
}

func (l *ripeDestinationASNLookup) Lookup(ctx context.Context, rawIP string) (destinationASN, error) {
	addr, err := netip.ParseAddr(strings.TrimSpace(rawIP))
	if err != nil {
		return destinationASN{}, fmt.Errorf("invalid destination IP %q", rawIP)
	}
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() {
		return destinationASN{}, nil
	}
	key := addr.String()
	if cached, ok := l.cached(key); ok {
		return cached.value, cached.err
	}

	value, err, _ := l.group.Do(key, func() (any, error) {
		if cached, ok := l.cached(key); ok {
			return cached.value, cached.err
		}
		resolved, lookupErr := l.fetch(ctx, key)
		ttl := destinationASNCacheTTL
		if lookupErr != nil {
			if errors.Is(lookupErr, context.Canceled) || errors.Is(lookupErr, context.DeadlineExceeded) {
				return destinationASN{}, lookupErr
			}
			ttl = destinationASNErrorTTL
		}
		l.mu.Lock()
		l.cache[key] = destinationASNCacheEntry{
			value:     resolved,
			expiresAt: l.now().Add(ttl),
			err:       lookupErr,
		}
		l.mu.Unlock()
		return resolved, lookupErr
	})
	if err != nil {
		return destinationASN{}, err
	}
	return value.(destinationASN), nil
}

func (l *ripeDestinationASNLookup) cached(key string) (destinationASNCacheEntry, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	entry, ok := l.cache[key]
	if !ok || !l.now().Before(entry.expiresAt) {
		delete(l.cache, key)
		return destinationASNCacheEntry{}, false
	}
	return entry, true
}

func (l *ripeDestinationASNLookup) fetch(ctx context.Context, ip string) (destinationASN, error) {
	endpoint, err := url.Parse(l.baseURL)
	if err != nil {
		return destinationASN{}, err
	}
	query := endpoint.Query()
	query.Set("resource", ip)
	endpoint.RawQuery = query.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return destinationASN{}, err
	}
	resp, err := l.client.Do(req)
	if err != nil {
		return destinationASN{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return destinationASN{}, fmt.Errorf("RIPE ASN lookup returned status %d", resp.StatusCode)
	}

	var payload ripePrefixOverviewResponse
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return destinationASN{}, err
	}
	if payload.Status != "ok" || len(payload.Data.ASNs) == 0 {
		return destinationASN{}, nil
	}
	entry := payload.Data.ASNs[0]
	if entry.ASN <= 0 {
		return destinationASN{}, nil
	}
	return destinationASN{
		Number: "AS" + strconv.Itoa(entry.ASN),
		Name:   strings.TrimSpace(entry.Holder),
	}, nil
}

func (s *Server) enrichFlowSnapshot(ctx context.Context, snapshot *flowInspectorSnapshot) {
	if snapshot == nil || s.flowASNLookup == nil || len(snapshot.Flows) == 0 {
		return
	}

	rowsByIP := make(map[string][]int)
	for index := range snapshot.Flows {
		ip := strings.TrimSpace(snapshot.Flows[index].DestinationIP)
		if ip != "" {
			rowsByIP[ip] = append(rowsByIP[ip], index)
		}
	}
	if len(rowsByIP) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, destinationASNEnrichLimit)
	defer cancel()

	type result struct {
		ip   string
		info destinationASN
	}
	jobs := make(chan string, len(rowsByIP))
	results := make(chan result, len(rowsByIP))
	workerCount := min(destinationASNLookupLimit, len(rowsByIP))
	var wg sync.WaitGroup
	for range workerCount {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ip := range jobs {
				if ctx.Err() != nil {
					return
				}
				info, err := s.flowASNLookup.Lookup(ctx, ip)
				if err == nil && info.Number != "" {
					results <- result{ip: ip, info: info}
				}
			}
		}()
	}
	for ip := range rowsByIP {
		jobs <- ip
	}
	close(jobs)
	wg.Wait()
	close(results)

	for resolved := range results {
		for _, index := range rowsByIP[resolved.ip] {
			snapshot.Flows[index].DestinationASN = resolved.info.Number
			snapshot.Flows[index].DestinationASName = resolved.info.Name
		}
	}
}
