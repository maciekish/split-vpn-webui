package flowtrace

import (
	"encoding/binary"
	"net/netip"
	"testing"
	"time"

	"github.com/mdlayher/netlink"
)

const testPrefix = "svpn:0123456789abcdef0123456789abcdef"

func hitAttributes(v6 bool) []netlink.Attribute {
	// Capture ends immediately after the ports; not even a byte of
	// application payload is needed to identify the endpoints.
	packet := make([]byte, 24)
	packet[0], packet[3], packet[9] = 0x45, 52, 6
	copy(packet[12:], []byte{192, 0, 2, 1, 198, 51, 100, 2})
	if v6 {
		packet = make([]byte, 44)
		packet[0], packet[5], packet[6] = 0x60, 40, 17
		copy(packet[8:], netip.MustParseAddr("2001:db8::1").AsSlice())
		copy(packet[24:], netip.MustParseAddr("2001:db8::2").AsSlice())
	}
	binary.BigEndian.PutUint16(packet[len(packet)-4:], 49152)
	binary.BigEndian.PutUint16(packet[len(packet)-2:], 443)
	stamp := binary.BigEndian.AppendUint64(nil, 1735689600)
	stamp = binary.BigEndian.AppendUint64(stamp, 123456)
	return []netlink.Attribute{
		{Type: 1, Data: []byte{8, 0, 0, 0}},
		{Type: 2, Data: []byte{0, 0, 0, 201}},
		{Type: 3, Data: stamp},
		{Type: 9, Data: packet},
		{Type: 10, Data: []byte(testPrefix + "\x00")},
		{Type: 4, Data: []byte{0, 0, 0, 1}}, // ingress interface
	}
}

func packetMessageFor(t *testing.T, family byte, attrs []netlink.Attribute) netlink.Message {
	t.Helper()
	data, err := netlink.MarshalAttributes(attrs)
	if err != nil {
		t.Fatal(err)
	}
	msg := netlink.Message{Header: netlink.Header{Type: packetMessage}}
	msg.Data = append(binary.BigEndian.AppendUint16([]byte{family, 0}, Group), data...)
	return msg
}

func TestDecodeHits(t *testing.T) {
	for _, tc := range []struct {
		family                        byte
		source, destination, protocol string
	}{
		{afIPv4, "192.0.2.1:49152", "198.51.100.2:443", "tcp"},
		{afIPv6, "[2001:db8::1]:49152", "[2001:db8::2]:443", "udp"},
	} {
		want := Event{
			Source:      netip.MustParseAddrPort(tc.source),
			Destination: netip.MustParseAddrPort(tc.destination),
			Protocol:    tc.protocol,
			At:          time.Unix(1735689600, 123456000).UTC(),
			Prefix:      testPrefix, Mark: 201,
		}
		got, ok := decode(packetMessageFor(t, tc.family, hitAttributes(tc.family == afIPv6)))
		if !ok || got != want {
			t.Fatalf("decode: got %+v (ok=%v), want %+v", got, ok, want)
		}
	}
}

func TestRejectUntrustedOrMissingMetadata(t *testing.T) {
	for name, modify := range map[string]func(*netlink.Message){
		"wrong sender":        func(m *netlink.Message) { m.Header.PID = 99 },
		"wrong type":          func(m *netlink.Message) { m.Header.Type = configMessage },
		"bad version":         func(m *netlink.Message) { m.Data[1] = 2 },
		"wrong family":        func(m *netlink.Message) { m.Data[0] = afIPv6 },
		"wrong group":         func(m *netlink.Message) { m.Data[3]++ },
		"short header":        func(m *netlink.Message) { m.Data = m.Data[:3] },
		"truncated attribute": func(m *netlink.Message) { m.Data = m.Data[:len(m.Data)-1] },
	} {
		t.Run(name, func(t *testing.T) {
			m := packetMessageFor(t, afIPv4, hitAttributes(false))
			modify(&m)
			if _, ok := decode(m); ok {
				t.Fatal("accepted invalid NFLOG message")
			}
		})
	}
	for i := range 5 {
		attrs := hitAttributes(false)
		if _, ok := decode(packetMessageFor(t, afIPv4, append(attrs, attrs[i]))); ok {
			t.Errorf("accepted duplicate attribute %d", attrs[i].Type)
		}
		kind := attrs[i].Type
		if _, ok := decode(packetMessageFor(t, afIPv4, append(attrs[:i], attrs[i+1:]...))); ok {
			t.Errorf("accepted missing attribute %d", kind)
		}
	}
	for name, modify := range map[string]func([]netlink.Attribute){
		"not prerouting":     func(a []netlink.Attribute) { a[0].Data[2] = 3 },
		"foreign mark":       func(a []netlink.Attribute) { a[1].Data[3] = 0 },
		"invalid usec":       func(a []netlink.Attribute) { binary.BigEndian.PutUint64(a[2].Data[8:], 1000000) },
		"overflow timestamp": func(a []netlink.Attribute) { a[2].Data[0] = 255 },
		"malformed prefix":   func(a []netlink.Attribute) { a[4].Data[8] = 'X' },
		"missing terminator": func(a []netlink.Attribute) { a[4].Data[37] = '0' },
	} {
		t.Run(name, func(t *testing.T) {
			attrs := hitAttributes(false)
			modify(attrs)
			if _, ok := decode(packetMessageFor(t, afIPv4, attrs)); ok {
				t.Fatal("accepted invalid field")
			}
		})
	}
}

func TestRejectUnsafeTransportHeaders(t *testing.T) {
	for _, tc := range []struct {
		name   string
		v6     bool
		offset int
		value  byte
	}{
		{"v4 zero port", false, 20, 0},
		{"v4 invalid ihl", false, 0, 0x44},
		{"v4 options without ports", false, 0, 0x46},
		{"v4 more fragments", false, 6, 0x20},
		{"v4 later fragment", false, 7, 1},
		{"v4 short TCP", false, 3, 39},
		{"v4 ICMP", false, 9, 1},
		{"v6 short UDP", true, 5, 7},
		{"v6 hop by hop", true, 6, 0},
		{"v6 fragment", true, 6, 44},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attrs := hitAttributes(tc.v6)
			attrs[3].Data[tc.offset] = tc.value
			family := byte(afIPv4)
			if tc.v6 {
				family = afIPv6
			}
			if _, ok := decode(packetMessageFor(t, family, attrs)); ok {
				t.Fatal("accepted bad packet")
			}
		})
	}
	for _, family := range []byte{afIPv4, afIPv6} {
		packet := hitAttributes(family == afIPv6)[3].Data
		for n := 0; n < len(packet); n++ {
			if new(Event).parseEndpoints(family, packet[:n]) {
				t.Fatalf("accepted truncated packet of %d bytes", n)
			}
		}
	}
}
