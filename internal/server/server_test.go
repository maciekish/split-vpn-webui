package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"split-vpn-webui/internal/config"
	"split-vpn-webui/internal/remotelist"
	"split-vpn-webui/internal/routing"
	"split-vpn-webui/internal/systemd"
)

func TestRequireVPNNameParamRejectsTraversal(t *testing.T) {
	s := &Server{}
	recorder := httptest.NewRecorder()
	request := requestWithVPNNameParam("../etc/passwd")

	_, ok := s.requireVPNNameParam(recorder, request)
	if ok {
		t.Fatalf("expected traversal name to be rejected")
	}
	if recorder.Code != 400 {
		t.Fatalf("expected status 400, got %d", recorder.Code)
	}
	if !strings.Contains(recorder.Body.String(), "invalid vpn name") {
		t.Fatalf("expected invalid vpn name error, got %q", recorder.Body.String())
	}
}

func TestRequireVPNNameParamRejectsOverlongName(t *testing.T) {
	s := &Server{}
	recorder := httptest.NewRecorder()
	request := requestWithVPNNameParam(strings.Repeat("a", 65))

	_, ok := s.requireVPNNameParam(recorder, request)
	if ok {
		t.Fatalf("expected overlong name to be rejected")
	}
	if recorder.Code != 400 {
		t.Fatalf("expected status 400, got %d", recorder.Code)
	}
}

func TestRequireVPNNameParamAcceptsValidName(t *testing.T) {
	s := &Server{}
	recorder := httptest.NewRecorder()
	request := requestWithVPNNameParam("sgp.contoso.com")

	name, ok := s.requireVPNNameParam(recorder, request)
	if !ok {
		t.Fatalf("expected valid name to pass validation")
	}
	if name != "sgp.contoso.com" {
		t.Fatalf("expected name to round-trip, got %q", name)
	}
}

func TestDecodeGroupPayloadRejectsInvalidDomain(t *testing.T) {
	request := httptest.NewRequest("POST", "/api/groups", strings.NewReader(`{"name":"Gaming","egressVpn":"sgp.contoso.com","domains":["bad domain"]}`))

	_, err := decodeGroupPayload(request)
	if err == nil {
		t.Fatalf("expected invalid domain to fail")
	}
	if !errors.Is(err, routing.ErrGroupValidation) {
		t.Fatalf("expected ErrGroupValidation, got %v", err)
	}
}

func TestDecodeGroupPayloadNormalizesDomains(t *testing.T) {
	request := httptest.NewRequest("POST", "/api/groups", strings.NewReader(`{"name":"Gaming","egressVpn":"sgp.contoso.com","domains":["*.Example.com","example.com"]}`))

	group, err := decodeGroupPayload(request)
	if err != nil {
		t.Fatalf("expected valid payload, got %v", err)
	}
	if len(group.Domains) != 1 || group.Domains[0] != "example.com" {
		t.Fatalf("expected normalized domains [example.com], got %#v", group.Domains)
	}
}

func TestDecodeGroupPayloadExcludedSourceMAC(t *testing.T) {
	request := httptest.NewRequest("POST", "/api/groups", strings.NewReader(`{
		"name":"Roblox","egressVpn":"fra.example.net",
		"rules":[{"name":"Roblox","destinationCidrs":["2600:9000:293c::/48"],
		"excludedSourceMacs":["02:00:00:00:00:42"],
		"rawSelectors":{"excludedSourceMacs":["02:00:00:00:00:42#Example device"]}}]
	}`))
	group, err := decodeGroupPayload(request)
	if err != nil {
		t.Fatal(err)
	}
	if got := group.Rules[0].ExcludedSourceMACs; len(got) != 1 || got[0] != "02:00:00:00:00:42" {
		t.Fatalf("unexpected excluded MACs: %#v", got)
	}
	if got := group.Rules[0].RawSelectors.ExcludedSourceMACs; len(got) != 1 || got[0] != "02:00:00:00:00:42#Example device" {
		t.Fatalf("unexpected raw excluded MACs: %#v", got)
	}
}

func TestDecodeGroupPayloadParsesSourceInterfaceAndMACSelectors(t *testing.T) {
	request := httptest.NewRequest("POST", "/api/groups", strings.NewReader(`{
		"name":"LAN",
		"egressVpn":"sgp.contoso.com",
		"rules":[
			{
				"name":"Device",
				"sourceInterfaces":["BR6"],
				"sourceMacs":["00:30:93:10:0A:12"],
				"destinationPorts":[{"protocol":"both","start":53}]
			}
		]
	}`))

	group, err := decodeGroupPayload(request)
	if err != nil {
		t.Fatalf("expected valid payload, got %v", err)
	}
	if len(group.Rules) != 1 {
		t.Fatalf("expected one rule, got %d", len(group.Rules))
	}
	rule := group.Rules[0]
	if len(rule.SourceInterfaces) != 1 || rule.SourceInterfaces[0] != "br6" {
		t.Fatalf("unexpected source interfaces: %#v", rule.SourceInterfaces)
	}
	if len(rule.SourceMACs) != 1 || rule.SourceMACs[0] != "00:30:93:10:0a:12" {
		t.Fatalf("unexpected source MACs: %#v", rule.SourceMACs)
	}
	if len(rule.DestinationPorts) != 1 || rule.DestinationPorts[0].Protocol != "both" {
		t.Fatalf("unexpected destination ports: %#v", rule.DestinationPorts)
	}
}

func TestDecodeGroupPayloadParsesRawSelectors(t *testing.T) {
	request := httptest.NewRequest("POST", "/api/groups", strings.NewReader(`{
		"name":"LAN",
		"egressVpn":"sgp.contoso.com",
		"rules":[
			{
				"name":"Device",
				"rawSelectors":{
					"sourceMacs":["#00:11:22:33:44:55","00:11:22:33:44:66#Apple TV"],
					"domains":["www.apple.com#All Apple"]
				}
			}
		]
	}`))

	group, err := decodeGroupPayload(request)
	if err != nil {
		t.Fatalf("expected valid payload, got %v", err)
	}
	if len(group.Rules) != 1 {
		t.Fatalf("expected one rule, got %d", len(group.Rules))
	}
	raw := group.Rules[0].RawSelectors
	if raw == nil {
		t.Fatalf("expected raw selectors")
	}
	if len(raw.SourceMACs) != 2 || raw.SourceMACs[1] != "00:11:22:33:44:66#Apple TV" {
		t.Fatalf("unexpected raw source mac selectors: %#v", raw.SourceMACs)
	}
	if len(group.Rules[0].SourceMACs) != 1 || group.Rules[0].SourceMACs[0] != "00:11:22:33:44:66" {
		t.Fatalf("unexpected normalized source MAC selectors: %#v", group.Rules[0].SourceMACs)
	}
}

func TestDecodeGroupPayloadParsesExclusionSelectors(t *testing.T) {
	request := httptest.NewRequest("POST", "/api/groups", strings.NewReader(`{
		"name":"LAN",
		"egressVpn":"sgp.contoso.com",
		"rules":[
			{
				"name":"Device",
				"sourceCidrs":["10.0.0.0/24"],
				"excludedSourceCidrs":["10.0.0.10/32"],
				"destinationCidrs":["1.1.1.1"],
				"excludedDestinationCidrs":["17.0.0.0/8"],
				"excludedDestinationPorts":[{"protocol":"udp","start":5353}],
				"excludedDestinationAsns":["13335"],
				"excludeMulticast":false,
				"rawSelectors":{
					"excludedDestinationAsns":["AS13335#Cloudflare"]
				}
			}
		]
	}`))

	group, err := decodeGroupPayload(request)
	if err != nil {
		t.Fatalf("expected valid payload, got %v", err)
	}
	if len(group.Rules) != 1 {
		t.Fatalf("expected one rule, got %d", len(group.Rules))
	}
	rule := group.Rules[0]
	if len(rule.ExcludedSourceCIDRs) != 1 || rule.ExcludedSourceCIDRs[0] != "10.0.0.10/32" {
		t.Fatalf("unexpected excluded source CIDRs: %#v", rule.ExcludedSourceCIDRs)
	}
	if len(rule.ExcludedDestinationCIDRs) != 1 || rule.ExcludedDestinationCIDRs[0] != "17.0.0.0/8" {
		t.Fatalf("unexpected excluded destination CIDRs: %#v", rule.ExcludedDestinationCIDRs)
	}
	if len(rule.ExcludedDestinationPorts) != 1 || rule.ExcludedDestinationPorts[0].Protocol != "udp" || rule.ExcludedDestinationPorts[0].Start != 5353 {
		t.Fatalf("unexpected excluded destination ports: %#v", rule.ExcludedDestinationPorts)
	}
	if len(rule.ExcludedDestinationASNs) != 1 || rule.ExcludedDestinationASNs[0] != "AS13335" {
		t.Fatalf("unexpected excluded destination ASNs: %#v", rule.ExcludedDestinationASNs)
	}
	if routing.RuleExcludeMulticastEnabled(rule) {
		t.Fatalf("expected excludeMulticast to be disabled")
	}
	if rule.RawSelectors == nil || len(rule.RawSelectors.ExcludedDestinationASNs) != 1 {
		t.Fatalf("unexpected excluded raw selectors: %#v", rule.RawSelectors)
	}
}

func requestWithVPNNameParam(name string) *http.Request {
	request := httptest.NewRequest("GET", "/api/vpns/"+name, nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("name", name)
	return request.WithContext(context.WithValue(request.Context(), chi.RouteCtxKey, rctx))
}

func TestHandleAutostartDoesNotCallSystemdEnableDisable(t *testing.T) {
	base := t.TempDir()
	vpnDir := filepath.Join(base, "Test")
	if err := os.MkdirAll(vpnDir, 0o700); err != nil {
		t.Fatalf("mkdir vpn dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(vpnDir, "vpn.conf"), []byte("DEV=wg-sv-test\n"), 0o644); err != nil {
		t.Fatalf("write vpn.conf: %v", err)
	}

	cm := config.NewManager(base)
	if _, err := cm.Discover(); err != nil {
		t.Fatalf("discover configs: %v", err)
	}
	mockSystemd := &systemd.MockManager{
		EnableFunc: func(string) error {
			t.Fatalf("Enable should not be called by autostart toggle")
			return nil
		},
		DisableFunc: func(string) error {
			t.Fatalf("Disable should not be called by autostart toggle")
			return nil
		},
	}
	s := &Server{configManager: cm, systemd: mockSystemd}

	body := strings.NewReader(`{"enabled":true}`)
	req := httptest.NewRequest(http.MethodPost, "/api/configs/Test/autostart", body)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("name", "Test")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	rec := httptest.NewRecorder()
	s.handleAutostart(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	var payload map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if payload["status"] != "ok" {
		t.Fatalf("expected status ok, got %#v", payload)
	}
	enabled, err := cm.AutostartEnabled("Test")
	if err != nil {
		t.Fatalf("autostart enabled check failed: %v", err)
	}
	if !enabled {
		t.Fatalf("expected autostart marker to be enabled")
	}
}

func TestDecodeUpdateTag(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/api/update/check", strings.NewReader(`{"version":"v1.2.3"}`))
	tag, err := decodeUpdateTag(req)
	if err != nil {
		t.Fatalf("decodeUpdateTag failed: %v", err)
	}
	if tag != "v1.2.3" {
		t.Fatalf("unexpected tag: %q", tag)
	}
}

func TestDecodeUpdateTagEmptyBody(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/api/update/check", http.NoBody)
	req.Body = io.NopCloser(strings.NewReader(""))
	tag, err := decodeUpdateTag(req)
	if err != nil {
		t.Fatalf("expected empty body to pass, got %v", err)
	}
	if tag != "" {
		t.Fatalf("expected empty tag, got %q", tag)
	}
}

func TestHandleUpdateStatusWithoutUpdater(t *testing.T) {
	s := &Server{}
	req := httptest.NewRequest(http.MethodGet, "/api/update/status", nil)
	rec := httptest.NewRecorder()
	s.handleUpdateStatus(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d", rec.Code)
	}
}

func TestDecodeGroupPayloadKeepsRemoteListReferences(t *testing.T) {
	body := `{"name":"Messaging","egressVpn":"sgp.contoso.com","rules":[{"name":"Rule 1",` +
		`"rawSelectors":{"remoteLists":["telegram#messaging","#disabled"]}}]}`
	request := httptest.NewRequest("POST", "/api/groups", strings.NewReader(body))

	group, err := decodeGroupPayload(request)
	if err != nil {
		t.Fatalf("decodeGroupPayload failed: %v", err)
	}
	if len(group.Rules) != 1 {
		t.Fatalf("expected one rule, got %d", len(group.Rules))
	}
	rule := group.Rules[0]
	if len(rule.RemoteLists) != 1 || rule.RemoteLists[0] != "telegram" {
		t.Fatalf("unexpected remote lists: %v", rule.RemoteLists)
	}
	if rule.RawSelectors == nil || len(rule.RawSelectors.RemoteLists) != 2 {
		t.Fatalf("raw remote list lines were dropped: %+v", rule.RawSelectors)
	}
}

func TestDecodeGroupPayloadRejectsInvalidRemoteListName(t *testing.T) {
	body := `{"name":"Messaging","egressVpn":"sgp.contoso.com","rules":[{"name":"Rule 1",` +
		`"rawSelectors":{"remoteLists":["not a name"]}}]}`
	request := httptest.NewRequest("POST", "/api/groups", strings.NewReader(body))

	if _, err := decodeGroupPayload(request); !errors.Is(err, routing.ErrGroupValidation) {
		t.Fatalf("expected ErrGroupValidation, got %v", err)
	}
}

func TestWriteRemoteListErrorMapsStatusCodes(t *testing.T) {
	tests := []struct {
		err  error
		want int
	}{
		{err: fmt.Errorf("%w: bad url", remotelist.ErrValidation), want: http.StatusBadRequest},
		{err: remotelist.ErrNotFound, want: http.StatusNotFound},
		{err: fmt.Errorf("%w: in use", remotelist.ErrReferenced), want: http.StatusConflict},
		{err: errors.New("boom"), want: http.StatusInternalServerError},
	}
	for _, test := range tests {
		recorder := httptest.NewRecorder()
		writeRemoteListError(recorder, test.err)
		if recorder.Code != test.want {
			t.Fatalf("status for %v = %d, want %d", test.err, recorder.Code, test.want)
		}
		var payload map[string]string
		if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
			t.Fatalf("response is not JSON: %v", err)
		}
		if payload["error"] == "" {
			t.Fatalf("expected an error field for %v", test.err)
		}
	}
}

func TestParseRemoteListIDRejectsInvalidValues(t *testing.T) {
	for _, raw := range []string{"", "0", "-1", "abc"} {
		if _, err := parseRemoteListID(raw); err == nil {
			t.Fatalf("expected error for %q", raw)
		}
	}
	id, err := parseRemoteListID(" 42 ")
	if err != nil || id != 42 {
		t.Fatalf("parseRemoteListID(42) = %d, %v", id, err)
	}
}
