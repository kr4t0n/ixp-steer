package tailscale

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func fixture(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/status.json")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestParseStatus(t *testing.T) {
	f, err := os.Open("testdata/status.json")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	s, err := ParseStatus(f)
	if err != nil {
		t.Fatal(err)
	}
	a, ok := s.ByAddr(netip.MustParseAddr("192.0.2.1"))
	if !ok {
		t.Fatal("peer 192.0.2.1 not found")
	}
	if ap, ok := a.CurAddrPort(); !ok || ap != netip.MustParseAddrPort("198.51.100.10:41641") {
		t.Errorf("CurAddr %v %v", ap, ok)
	}
	if _, ok := s.ByAddr(netip.MustParseAddr("2001:db8::1")); !ok {
		t.Error("peer not found by its IPv6 address")
	}
	c, _ := s.ByAddr(netip.MustParseAddr("192.0.2.3"))
	if _, ok := c.CurAddrPort(); ok {
		t.Error("a relayed peer has a direct address")
	}
	if _, ok := s.ByAddr(netip.MustParseAddr("192.0.2.99")); ok {
		t.Error("found a peer that is not there")
	}
	if _, ok := s.ByAddr(netip.MustParseAddr("192.0.2.10")); ok {
		t.Error("Self was read as a peer")
	}
}

// serveUnix runs h on a Unix socket in a temporary directory.
func serveUnix(t *testing.T, h http.Handler) string {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "tailscaled.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return sock
}

func TestClientStatus(t *testing.T) {
	body := fixture(t)
	var method, host, path string
	sock := serveUnix(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, host, path = r.Method, r.Host, r.URL.Path
		w.Write(body)
	}))
	s, err := NewClient(sock, time.Second).Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if method != http.MethodGet || host != "local-tailscaled.sock" || path != "/localapi/v0/status" {
		t.Errorf("request %s %s %s", method, host, path)
	}
	if len(s.Peer) != 3 {
		t.Errorf("%d peers", len(s.Peer))
	}
}

func TestClientStatusErrors(t *testing.T) {
	sock := serveUnix(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "denied", http.StatusForbidden)
	}))
	if _, err := NewClient(sock, time.Second).Status(context.Background()); err == nil {
		t.Error("HTTP 403 accepted")
	}
	if _, err := NewClient(filepath.Join(t.TempDir(), "none.sock"), time.Second).Status(context.Background()); err == nil {
		t.Error("missing socket accepted")
	}
	junk := serveUnix(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("{")) }))
	if _, err := NewClient(junk, time.Second).Status(context.Background()); err == nil {
		t.Error("truncated JSON accepted")
	}
}
