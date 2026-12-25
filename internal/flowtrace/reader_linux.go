package flowtrace

import (
	"context"
	"encoding/binary"
	"fmt"
	"time"

	"github.com/mdlayher/netlink"
	"github.com/mdlayher/socket"
	"golang.org/x/sys/unix"
)

type Reader struct {
	conn *socket.Conn
}

// Open binds only our NFLOG group. Never bind/unbind an entire protocol
// family: other gateway log consumers must remain untouched.
func Open() (*Reader, error) {
	conn, err := socket.Socket(unix.AF_NETLINK, unix.SOCK_RAW, unix.NETLINK_NETFILTER, "svpn-nflog", nil)
	if err != nil {
		return nil, err
	}
	r := &Reader{conn: conn}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := r.bind(ctx); err != nil {
		r.Close()
		return nil, fmt.Errorf("bind NFLOG group %d: %w", Group, err)
	}
	return r, nil
}

func (r *Reader) bind(ctx context.Context) error {
	addr := &unix.SockaddrNetlink{Family: unix.AF_NETLINK}
	if err := r.conn.Bind(addr); err != nil {
		return err
	}
	attrs, err := netlink.MarshalAttributes([]netlink.Attribute{
		{Type: 1, Data: []byte{1}},                         // NFULA_CFG_CMD: exclusive BIND
		{Type: 2, Data: []byte{0, 0, 0, maxCapture, 2, 0}}, // NFULA_CFG_MODE: COPY_PACKET
		{Type: 5, Data: []byte{0, 0, 0, 1}},                // NFULA_CFG_QTHRESH: flush each packet
	})
	if err != nil {
		return err
	}
	hdr := binary.BigEndian.AppendUint16([]byte{0, 0}, Group)
	msg := netlink.Message{
		Header: netlink.Header{
			Type: configMessage, Flags: netlink.Request | netlink.Acknowledge,
			Sequence: 1, Length: uint32(unix.NLMSG_HDRLEN + len(hdr) + len(attrs)),
		},
		Data: append(hdr, attrs...),
	}
	req, err := msg.MarshalBinary()
	if err != nil {
		return err
	}
	if err := r.conn.Sendto(ctx, req, 0, addr); err != nil {
		return err
	}
	for {
		reply, err := r.read(ctx)
		if err != nil {
			return err
		}
		// A packet may race the acknowledgement on a busy gateway.
		if reply.Header.Type != netlink.Error || reply.Header.Sequence != msg.Header.Sequence {
			continue
		}
		if len(reply.Data) < 4 {
			return fmt.Errorf("short netlink acknowledgement")
		}
		if code := int32(binary.NativeEndian.Uint32(reply.Data)); code != 0 {
			return unix.Errno(-code)
		}
		return nil
	}
}

func (r *Reader) read(ctx context.Context) (netlink.Message, error) {
	// With QTHRESH=1 there is one small message per datagram. Reject
	// truncation and validate the sender address, not just nlmsg_pid.
	var buf [2048]byte
	for {
		n, _, flags, from, err := r.conn.Recvmsg(ctx, buf[:], nil, 0)
		if err != nil {
			return netlink.Message{}, err
		}
		sender, ok := from.(*unix.SockaddrNetlink)
		if !ok || sender.Pid != 0 || sender.Groups != 0 || flags&unix.MSG_TRUNC != 0 {
			continue
		}
		var m netlink.Message
		if m.UnmarshalBinary(buf[:n]) == nil {
			return m, nil
		}
	}
}

// Receive blocks until a valid hit arrives or the socket fails or closes.
func (r *Reader) Receive() ([]Event, error) {
	for {
		m, err := r.read(context.Background())
		if err != nil {
			return nil, err
		}
		if event, ok := decode(m); ok {
			return []Event{event}, nil
		}
	}
}

// Close unblocks Receive and releases only the socket's own group binding.
func (r *Reader) Close() error { return r.conn.Close() }
