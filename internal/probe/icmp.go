package probe

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"sync"
	"syscall"
	"time"
)

const (
	icmpEchoRequest = 8
	icmpEchoReply   = 0
)

// ListenICMP opens an unprivileged ICMP datagram socket. It needs no
// capability when the process's group is inside net.ipv4.ping_group_range.
func ListenICMP() (net.PacketConn, error) {
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM|syscall.SOCK_CLOEXEC, syscall.IPPROTO_ICMP)
	if err != nil {
		return nil, fmt.Errorf("icmp datagram socket (check net.ipv4.ping_group_range): %w", err)
	}
	f := os.NewFile(uintptr(fd), "icmp")
	defer f.Close()
	// The kernel delivers ICMP messages without the IP header and owns the
	// echo identifier; the net package wraps the socket as a UDPConn.
	return net.FilePacketConn(f)
}

// EchoRequest builds an echo request. The kernel replaces the identifier
// and the checksum on a datagram socket; both are set anyway.
func EchoRequest(seq uint16, payload []byte) []byte {
	b := make([]byte, 8+len(payload))
	b[0] = icmpEchoRequest
	binary.BigEndian.PutUint16(b[6:], seq)
	copy(b[8:], payload)
	binary.BigEndian.PutUint16(b[2:], checksum(b))
	return b
}

// ParseEchoReply returns the sequence number of an echo reply.
func ParseEchoReply(b []byte) (seq uint16, ok bool) {
	if len(b) < 8 || b[0] != icmpEchoReply || b[1] != 0 {
		return 0, false
	}
	return binary.BigEndian.Uint16(b[6:]), true
}

func checksum(b []byte) uint16 {
	var sum uint32
	for i := 0; i+1 < len(b); i += 2 {
		sum += uint32(b[i])<<8 | uint32(b[i+1])
	}
	if len(b)%2 == 1 {
		sum += uint32(b[len(b)-1]) << 8
	}
	for sum>>16 != 0 {
		sum = sum&0xffff + sum>>16
	}
	return ^uint16(sum)
}

type inflight struct {
	target int
	sent   time.Time
}

// Pinger probes every target once per interval over one socket.
type Pinger struct {
	conn     net.PacketConn
	targets  []netip.Addr
	windows  []*Window
	interval time.Duration
	timeout  time.Duration
	now      func() time.Time

	mu       sync.Mutex
	seq      uint16
	inflight map[uint16]inflight
}

func NewPinger(conn net.PacketConn, targets []netip.Addr, interval, timeout, span time.Duration) *Pinger {
	p := &Pinger{
		conn: conn, targets: targets, interval: interval, timeout: timeout,
		now: time.Now, inflight: map[uint16]inflight{},
	}
	for range targets {
		p.windows = append(p.windows, NewWindow(span, timeout))
	}
	return p
}

// Stats returns target i's window summary at now.
func (p *Pinger) Stats(i int, now time.Time) Stats { return p.windows[i].Stats(now) }

// Run sends and receives until ctx ends, then closes the socket.
func (p *Pinger) Run(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.receive()
	}()
	t := time.NewTicker(p.interval)
	defer t.Stop()
	p.sendAll()
	for {
		select {
		case <-ctx.Done():
			p.conn.Close()
			<-done
			return
		case <-t.C:
			p.sendAll()
		}
	}
}

func (p *Pinger) sendAll() {
	for i, a := range p.targets {
		p.send(i, a)
	}
}

func (p *Pinger) send(i int, a netip.Addr) {
	now := p.now()
	p.mu.Lock()
	for s, f := range p.inflight {
		if now.Sub(f.sent) > p.timeout {
			delete(p.inflight, s)
		}
	}
	p.seq++
	seq := p.seq
	p.inflight[seq] = inflight{target: i, sent: now}
	p.mu.Unlock()

	p.windows[i].Sent(now)
	var payload [8]byte
	binary.BigEndian.PutUint64(payload[:], uint64(now.UnixNano()))
	// A failed send stays unanswered and counts as lost after the timeout.
	_, _ = p.conn.WriteTo(EchoRequest(seq, payload[:]), &net.UDPAddr{IP: a.AsSlice()})
}

func (p *Pinger) receive() {
	buf := make([]byte, 1500)
	for {
		n, from, err := p.conn.ReadFrom(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		at := p.now()
		seq, ok := ParseEchoReply(buf[:n])
		if !ok {
			continue
		}
		src, ok := addrOf(from)
		if !ok {
			continue
		}
		p.mu.Lock()
		f, found := p.inflight[seq]
		if found && p.targets[f.target] == src {
			delete(p.inflight, seq)
		} else {
			found = false
		}
		p.mu.Unlock()
		if found {
			p.windows[f.target].Reply(f.sent, at)
		}
	}
}

func addrOf(a net.Addr) (netip.Addr, bool) {
	switch v := a.(type) {
	case *net.UDPAddr:
		ip, ok := netip.AddrFromSlice(v.IP)
		return ip.Unmap(), ok
	case *net.IPAddr:
		ip, ok := netip.AddrFromSlice(v.IP)
		return ip.Unmap(), ok
	}
	return netip.Addr{}, false
}
