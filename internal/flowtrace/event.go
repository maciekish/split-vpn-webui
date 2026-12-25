// Package flowtrace reads sampled rule hits, never packet contents, into the
// flow inspector. A hit describes one packet, not a whole connection.
package flowtrace

import (
	"encoding/binary"
	"net/netip"
	"regexp"
	"time"

	"github.com/mdlayher/netlink"
)

// Values from linux/netfilter/nfnetlink_log.h. These are Linux wire values
// even when decoding test captures on a different OS.
const (
	Group         = 21334
	packetMessage = 4 << 8 // NFNL_SUBSYS_ULOG / NFULNL_MSG_PACKET
	configMessage = packetMessage + 1
	afIPv4        = 2
	afIPv6        = 10
	maxCapture    = 64
)

type Event struct {
	Source, Destination netip.AddrPort
	Protocol            string
	Prefix              string
	Mark                uint32
	At                  time.Time
}

var validPrefix = regexp.MustCompile(`^svpn:[0-9a-f]{32}$`)

func decode(m netlink.Message) (Event, bool) {
	data := m.Data
	if m.Header.Type != packetMessage || m.Header.PID != 0 || len(data) < 4 ||
		data[1] != 0 || binary.BigEndian.Uint16(data[2:]) != Group {
		return Event{}, false
	}
	attrs, err := netlink.UnmarshalAttributes(data[4:])
	if err != nil {
		return Event{}, false
	}
	var header, mark, timestamp, packet, prefix []byte
	for _, a := range attrs {
		var field *[]byte
		switch a.Type {
		case 1: // NFULA_PACKET_HDR
			field = &header
		case 2: // NFULA_MARK
			field = &mark
		case 3: // NFULA_TIMESTAMP
			field = &timestamp
		case 9: // NFULA_PAYLOAD
			field = &packet
		case 10: // NFULA_PREFIX
			field = &prefix
		default:
			continue
		}
		if *field != nil || len(a.Data) == 0 {
			return Event{}, false
		}
		*field = a.Data
	}
	// Only PREROUTING sees the original, pre-NAT endpoints.
	if len(header) != 4 || header[2] != 0 || len(mark) != 4 || len(timestamp) != 16 ||
		len(prefix) != 38 || prefix[37] != 0 || !validPrefix.Match(prefix[:37]) {
		return Event{}, false
	}
	sec := binary.BigEndian.Uint64(timestamp)
	usec := binary.BigEndian.Uint64(timestamp[8:])
	if sec == 0 || sec > 253402300799 || usec >= 1000000 {
		return Event{}, false
	}
	event := Event{
		Mark:   binary.BigEndian.Uint32(mark),
		Prefix: string(prefix[:37]),
		At:     time.Unix(int64(sec), int64(usec)*1000).UTC(),
	}
	if event.Mark < 200 || !event.parseEndpoints(data[0], packet) {
		return Event{}, false
	}
	return event, true
}

func (e *Event) parseEndpoints(family byte, packet []byte) bool {
	if len(packet) < 24 || len(packet) > maxCapture {
		return false
	}
	var src, dst netip.Addr
	var offset, total int
	var protocol byte
	switch family {
	case afIPv4:
		// Never interpret fragments as transport headers. Only DF is allowed.
		if packet[0]>>4 != 4 || binary.BigEndian.Uint16(packet[6:]) & ^uint16(0x4000) != 0 {
			return false
		}
		offset = int(packet[0]&15) * 4
		total = int(binary.BigEndian.Uint16(packet[2:]))
		protocol = packet[9]
		src = netip.AddrFrom4([4]byte(packet[12:16]))
		dst = netip.AddrFrom4([4]byte(packet[16:20]))
	case afIPv6:
		if len(packet) < 44 || packet[0]>>4 != 6 {
			return false
		}
		offset = 40
		total = offset + int(binary.BigEndian.Uint16(packet[4:]))
		protocol = packet[6] // extension headers (including fragments) are unsupported
		src = netip.AddrFrom16([16]byte(packet[8:24]))
		dst = netip.AddrFrom16([16]byte(packet[24:40]))
	default:
		return false
	}
	// The copy may stop immediately after the ports, but the original
	// datagram must have room for a valid transport header.
	if offset < 20 || offset+4 > len(packet) || total < len(packet) {
		return false
	}
	switch protocol {
	case 6:
		if total-offset < 20 {
			return false
		}
		e.Protocol = "tcp"
	case 17:
		if total-offset < 8 {
			return false
		}
		e.Protocol = "udp"
	default:
		return false
	}
	e.Source = netip.AddrPortFrom(src, binary.BigEndian.Uint16(packet[offset:]))
	e.Destination = netip.AddrPortFrom(dst, binary.BigEndian.Uint16(packet[offset+2:]))
	return e.Source.Port() != 0 && e.Destination.Port() != 0
}
