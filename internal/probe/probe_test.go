package probe

import (
	"context"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"
)

var t0 = time.Date(2030, 1, 10, 12, 0, 0, 0, time.UTC)

func TestWindowLossAndP95(t *testing.T) {
	w := NewWindow(30*time.Second, 2*time.Second)
	// 20 replies at 10..200 ms and 1 lost request, one per second.
	for i := 0; i < 21; i++ {
		sent := t0.Add(time.Duration(i) * time.Second)
		w.Sent(sent)
		if i < 20 {
			w.Reply(sent, sent.Add(time.Duration(10*(i+1))*time.Millisecond))
		}
	}
	now := t0.Add(23 * time.Second)
	st := w.Stats(now)
	if st.Sent != 21 || st.Lost != 1 {
		t.Fatalf("sent %d lost %d", st.Sent, st.Lost)
	}
	if want := 1.0 / 21; st.LossRatio != want {
		t.Errorf("loss %v, want %v", st.LossRatio, want)
	}
	// Nearest rank of 20 replies: the 19th smallest, 190 ms.
	if st.P95 != 190*time.Millisecond {
		t.Errorf("p95 %v", st.P95)
	}
}

func TestWindowPendingAndExpiry(t *testing.T) {
	w := NewWindow(30*time.Second, 2*time.Second)
	w.Sent(t0)
	if st := w.Stats(t0.Add(time.Second)); st.Sent != 0 {
		t.Fatalf("a pending request counted: %+v", st)
	}
	if st := w.Stats(t0.Add(3 * time.Second)); st.Sent != 1 || st.Lost != 1 || st.LossRatio != 1 || st.P95 != 0 {
		t.Fatalf("timed-out request: %+v", st)
	}
	// A reply after the timeout does not revive it.
	w.Reply(t0, t0.Add(3*time.Second))
	if st := w.Stats(t0.Add(4 * time.Second)); st.Lost != 1 {
		t.Fatalf("late reply counted: %+v", st)
	}
	if st := w.Stats(t0.Add(31 * time.Second)); st.Sent != 0 {
		t.Fatalf("sample older than the window kept: %+v", st)
	}
}

func TestEchoRequest(t *testing.T) {
	b := EchoRequest(0x1234, []byte{1, 2, 3})
	if b[0] != icmpEchoRequest || b[1] != 0 || b[6] != 0x12 || b[7] != 0x34 {
		t.Fatalf("header % x", b[:8])
	}
	if checksum(b) != 0 {
		t.Fatalf("checksum does not verify: % x", b)
	}
	reply := append([]byte(nil), b...)
	reply[0] = icmpEchoReply
	if seq, ok := ParseEchoReply(reply); !ok || seq != 0x1234 {
		t.Fatalf("ParseEchoReply %v %v", seq, ok)
	}
	if _, ok := ParseEchoReply(b); ok {
		t.Fatal("an echo request parsed as a reply")
	}
	if _, ok := ParseEchoReply(reply[:7]); ok {
		t.Fatal("a short packet parsed")
	}
}

// fakeConn answers echo requests for the addresses in up, after delay.
type fakeConn struct {
	up    map[netip.Addr]bool
	delay time.Duration
	in    chan reply
	once  sync.Once
	done  chan struct{}
}

type reply struct {
	b    []byte
	from net.Addr
}

func newFakeConn(up ...netip.Addr) *fakeConn {
	c := &fakeConn{up: map[netip.Addr]bool{}, in: make(chan reply, 64), done: make(chan struct{})}
	for _, a := range up {
		c.up[a] = true
	}
	return c
}

func (c *fakeConn) WriteTo(b []byte, to net.Addr) (int, error) {
	a, _ := addrOf(to)
	if c.up[a] {
		r := append([]byte(nil), b...)
		r[0] = icmpEchoReply
		go func() {
			time.Sleep(c.delay)
			select {
			case c.in <- reply{r, &net.UDPAddr{IP: a.AsSlice()}}:
			case <-c.done:
			}
		}()
	}
	return len(b), nil
}

func (c *fakeConn) ReadFrom(b []byte) (int, net.Addr, error) {
	select {
	case r := <-c.in:
		return copy(b, r.b), r.from, nil
	case <-c.done:
		return 0, nil, net.ErrClosed
	}
}

func (c *fakeConn) Close() error                     { c.once.Do(func() { close(c.done) }); return nil }
func (c *fakeConn) LocalAddr() net.Addr              { return &net.UDPAddr{} }
func (c *fakeConn) SetDeadline(time.Time) error      { return nil }
func (c *fakeConn) SetReadDeadline(time.Time) error  { return nil }
func (c *fakeConn) SetWriteDeadline(time.Time) error { return nil }

func TestPingerMatchesRepliesPerTarget(t *testing.T) {
	up := netip.MustParseAddr("192.0.2.1")
	down := netip.MustParseAddr("192.0.2.2")
	conn := newFakeConn(up)
	conn.delay = 5 * time.Millisecond
	p := NewPinger(conn, []netip.Addr{up, down}, 20*time.Millisecond, 100*time.Millisecond, 10*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()
	time.Sleep(500 * time.Millisecond)
	cancel()
	<-done

	now := time.Now()
	a, b := p.Stats(0, now), p.Stats(1, now.Add(200*time.Millisecond))
	if a.Sent < 5 || a.Lost > 1 || a.P95 < 5*time.Millisecond || a.P95 > 100*time.Millisecond {
		t.Errorf("reachable target: %+v", a)
	}
	if b.Sent < 5 || b.Lost != b.Sent {
		t.Errorf("unreachable target: %+v", b)
	}
}

func TestICMPLoopback(t *testing.T) {
	conn, err := ListenICMP()
	if err != nil {
		t.Skipf("no unprivileged ICMP here (net.ipv4.ping_group_range): %v", err)
	}
	lo := netip.MustParseAddr("127.0.0.1")
	p := NewPinger(conn, []netip.Addr{lo}, 50*time.Millisecond, time.Second, 10*time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()
	time.Sleep(400 * time.Millisecond)
	// Read while the socket is open: a request still in flight is pending,
	// not lost, and loopback answers within the timeout.
	st := p.Stats(0, time.Now())
	cancel()
	<-done
	if st.Sent < 3 || st.Lost != 0 || st.P95 <= 0 {
		t.Fatalf("loopback: %+v", st)
	}
}
