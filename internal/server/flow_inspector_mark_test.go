package server

import "testing"

func TestFlowMarkMatchesVPN(t *testing.T) {
	cases := []struct {
		name    string
		flow    uint32
		vpn     uint32
		matches bool
	}{
		{
			name:    "exact match",
			flow:    0x169,
			vpn:     0x169,
			matches: true,
		},
		{
			name:    "lower 16 bits match",
			flow:    0x1a0169,
			vpn:     0x169,
			matches: true,
		},
		{
			name:    "lower 8 bits match",
			flow:    0x1a00c8,
			vpn:     0xc8,
			matches: true,
		},
		{
			name:    "no match",
			flow:    0x1a00d0,
			vpn:     0xc8,
			matches: false,
		},
		{
			name:    "zero flow mark",
			flow:    0,
			vpn:     0x169,
			matches: false,
		},
		{
			name:    "invalid vpn mark below minimum",
			flow:    0x169,
			vpn:     100,
			matches: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			actual := flowMarkMatchesVPN(tc.flow, tc.vpn)
			if actual != tc.matches {
				t.Fatalf("expected %v, got %v (flow=%#x vpn=%#x)", tc.matches, actual, tc.flow, tc.vpn)
			}
		})
	}
}

func TestResolveFlowMarkAcrossVPNs(t *testing.T) {
	allocations := map[string]uint32{"media": 0xc8, "games": 0x01c8, "remote": 0xca}
	for mark, want := range map[uint32]string{0x01c8: "games", 0x1101c8: "", 0x1200ca: "remote", 0xc0: "", 0: ""} {
		if got := resolveFlowMark(mark, allocations); got != want {
			t.Errorf("mark %#x: got VPN %q, want %q", mark, got, want)
		}
	}
	allocations["duplicate"] = 0xc8
	if got := resolveFlowMark(0xc8, allocations); got != "" {
		t.Errorf("duplicate exact allocation yielded %q", got)
	}
}
