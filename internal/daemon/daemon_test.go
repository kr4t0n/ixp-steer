package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kr4t0n/ixp-steer/internal/config"
	"github.com/kr4t0n/ixp-steer/internal/usage"
)

// world is a fake tailscaled and a fake HAProxy metrics endpoint.
type world struct {
	status  atomic.Value // string: CurAddr of node-a
	bUp     atomic.Bool
	bytesA  atomic.Uint64
	gate    atomic.Pointer[chan struct{}] // while set, every scrape waits for it to close
	sock    string
	metrics *httptest.Server
}

func newWorld(t *testing.T) *world {
	w := &world{}
	w.status.Store("198.51.100.10:41641")
	w.bUp.Store(true)

	w.sock = filepath.Join(t.TempDir(), "ts.sock")
	ln, err := net.Listen("unix", w.sock)
	if err != nil {
		t.Fatal(err)
	}
	ts := &http.Server{Handler: http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(rw, `{"Peer":{
		  "k1":{"TailscaleIPs":["192.0.2.1"],"CurAddr":%q},
		  "k2":{"TailscaleIPs":["192.0.2.2"],"CurAddr":"203.0.113.20:41641"}}}`, w.status.Load().(string))
	})}
	go ts.Serve(ln)
	t.Cleanup(func() { ts.Close() })

	w.metrics = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if g := w.gate.Load(); g != nil {
			<-*g
		}
		bState := "DOWN"
		if w.bUp.Load() {
			bState = "UP"
		}
		fmt.Fprintf(rw, "haproxy_process_start_time_seconds 1000\n")
		for _, be := range []string{"web", "tls"} {
			fmt.Fprintf(rw, "haproxy_server_status{proxy=%q,server=\"node-a\",state=\"UP\"} 1\n", be)
			fmt.Fprintf(rw, "haproxy_server_status{proxy=%q,server=\"node-b\",state=%q} 1\n", be, bState)
			fmt.Fprintf(rw, "haproxy_server_bytes_in_total{proxy=%q,server=\"node-a\"} %d\n", be, w.bytesA.Load())
			fmt.Fprintf(rw, "haproxy_server_bytes_out_total{proxy=%q,server=\"node-a\"} %d\n", be, w.bytesA.Load())
		}
	}))
	t.Cleanup(w.metrics.Close)
	return w
}

func testConfig(t *testing.T, w *world) *config.Config {
	dir := t.TempDir()
	raw := map[string]any{
		"listen":    "127.0.0.1:0",
		"haproxy":   map[string]any{"metrics_url": w.metrics.URL, "backends": []string{"web", "tls"}, "agent_inter": "100ms"},
		"tailscale": map[string]any{"socket": w.sock},
		"paths": map[string]any{
			"state":    filepath.Join(dir, "usage.json"),
			"override": filepath.Join(dir, "override"),
			"textfile": filepath.Join(dir, "metrics", "ixp_steer.prom"),
		},
		"intervals": map[string]any{"status": "20ms", "metrics": "20ms", "decide": "10ms", "textfile": "20ms", "state_flush": "50ms", "request_timeout": "500ms"},
		"steer":     map[string]any{"off_fast_debounce": "200ms", "degraded_debounce": "300ms", "recovery_hold": "400ms", "stop_hold": "300ms"},
		"nodes": []map[string]any{
			{"name": "node-a", "address": "192.0.2.1", "fast_endpoints": []string{"198.51.100.10:*"}, "monthly_cap_bytes": 1_000_000},
			{"name": "node-b", "address": "192.0.2.2", "fast_endpoints": []string{"203.0.113.20:41641"}, "monthly_cap_bytes": 400_000},
		},
	}
	b, _ := json.Marshal(raw)
	c, err := config.Parse(b)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func ask(t *testing.T, addr, server string) string {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return "dial error: " + err.Error()
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(3 * time.Second))
	io.WriteString(c, server+"\n")
	b, _ := io.ReadAll(c)
	return string(b)
}

func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if f() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestDaemonEndToEnd(t *testing.T) {
	w := newWorld(t)
	cfg := testConfig(t, w)
	w.status.Store("203.0.113.99:41641") // node-a off its fast endpoint from the start

	addrCh := make(chan string, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), Options{
			Version:    "test",
			ListenICMP: func() (net.PacketConn, error) { return nil, errors.New("no icmp in tests") },
			Ready:      func(a net.Addr) { addrCh <- a.String() },
		})
	}()
	addr := <-addrCh

	// Start-up: fail-open, whatever the inputs say.
	if got := ask(t, addr, "node-a"); got != "ready 100%\n" {
		t.Fatalf("at start node-a got %q", got)
	}

	// After the grace and the debounce, node-a drains and node-b takes it.
	eventually(t, "node-a drained", func() bool { return ask(t, addr, "node-a") == "drain\n" })
	if got := ask(t, addr, "node-b"); !strings.HasPrefix(got, "ready ") {
		t.Fatalf("node-b got %q while node-a drains", got)
	}

	// node-b DOWN in HAProxy: node-a is released at once.
	w.bUp.Store(false)
	eventually(t, "node-a released with node-b down", func() bool { return strings.HasPrefix(ask(t, addr, "node-a"), "ready ") })
	w.bUp.Store(true)
	eventually(t, "node-a drained again", func() bool { return ask(t, addr, "node-a") == "drain\n" })

	// Override ready wins over the health drain.
	if err := os.WriteFile(cfg.Paths.Override, []byte("ready node-a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	eventually(t, "override ready", func() bool { return strings.HasPrefix(ask(t, addr, "node-a"), "ready ") })
	os.Remove(cfg.Paths.Override)

	// Usage counts in + out across both backends.
	w.bytesA.Store(1000)
	eventually(t, "usage saved", func() bool {
		st, err := usage.Load(cfg.Paths.State)
		return err == nil && st != nil && st.Nodes["node-a"].Bytes == 4000
	})

	wants := []string{
		`ixp_steer_build_info{version="test"} 1`,
		`ixp_steer_node_haproxy_up{node="node-b"} 1`,
		`ixp_steer_node_fast_endpoint{node="node-a"} 0`,
		`ixp_steer_node_fast_endpoint{node="node-b"} 1`,
		`ixp_steer_node_probe_ok{node="node-a"} -1`,
		`ixp_steer_probe_running 0`,
		`ixp_steer_node_usage_bytes{node="node-a"} 4000`,
		`ixp_steer_node_cap_bytes{node="node-b"} 400000`,
		"ixp_steer_last_update_timestamp_seconds ",
	}
	var prom []byte
	gaugesHaveAll := func() bool {
		prom, _ = os.ReadFile(cfg.Paths.Textfile)
		for _, want := range wants {
			if !strings.Contains(string(prom), want) {
				return false
			}
		}
		return true
	}
	deadline := time.Now().Add(5 * time.Second)
	for !gaugesHaveAll() {
		if time.Now().After(deadline) {
			t.Fatalf("gauges lack one of %q:\n%s", wants, prom)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Stop: every server answers ready for the hold, then the daemon exits.
	eventually(t, "node-a drained before stop", func() bool { return ask(t, addr, "node-a") == "drain\n" })
	stopAt := time.Now()
	cancel()
	eventually(t, "stop hold answers", func() bool { return ask(t, addr, "node-a") == "ready 100%\n" })
	if got := ask(t, addr, "node-b"); got != "ready 100%\n" {
		t.Fatalf("node-b during the stop hold got %q", got)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if held := time.Since(stopAt); held < 300*time.Millisecond {
		t.Fatalf("exited %s after the stop, before the 300ms hold", held)
	}
	prom, _ = os.ReadFile(cfg.Paths.Textfile)
	if !strings.Contains(string(prom), "ixp_steer_stopping 1") {
		t.Errorf("final gauges lack ixp_steer_stopping 1")
	}
	if c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond); err == nil {
		c.Close()
		t.Fatal("listener still open after exit")
	}
}

func writeOverride(t *testing.T, path, body string) {
	t.Helper()
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

// One node's drain ending and another's starting must not leave both
// drained: a scrape taken before node-a's reply turned ready can still show
// node-a UP while HAProxy keeps it draining until its next agent check.
func TestNoSwapOnHeldScrape(t *testing.T) {
	w := newWorld(t)
	cfg := testConfig(t, w) // agent_inter 100ms; a reading stays fresh for 540ms
	writeOverride(t, cfg.Paths.Override, "drain node-a\n")

	addrCh := make(chan string, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), Options{
			Version:    "test",
			ListenICMP: func() (net.PacketConn, error) { return nil, errors.New("no icmp in tests") },
			Ready:      func(a net.Addr) { addrCh <- a.String() },
		})
	}()
	addr := <-addrCh
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	eventually(t, "node-a drained", func() bool { return ask(t, addr, "node-a") == "drain\n" })

	// Every scrape from here on started before node-a's drain ends.
	gate := make(chan struct{})
	w.gate.Store(&gate)
	var once sync.Once
	open := func() { once.Do(func() { w.gate.Store(nil); close(gate) }) }
	defer open()
	writeOverride(t, cfg.Paths.Override, "drain node-b\n")
	eventually(t, "node-a released", func() bool { return strings.HasPrefix(ask(t, addr, "node-a"), "ready ") })
	released := time.Now()
	for time.Since(released) < 250*time.Millisecond {
		if got := ask(t, addr, "node-b"); got == "drain\n" {
			t.Fatalf("node-b drained %s after node-a's release, with no scrape taken since", time.Since(released))
		}
		time.Sleep(10 * time.Millisecond)
	}

	open()
	eventually(t, "node-b drained once a newer scrape shows node-a UP", func() bool { return ask(t, addr, "node-b") == "drain\n" })
	if got := ask(t, addr, "node-a"); !strings.HasPrefix(got, "ready ") {
		t.Fatalf("node-a got %q while node-b drains", got)
	}
}

func TestCorruptStateIsMovedAside(t *testing.T) {
	w := newWorld(t)
	cfg := testConfig(t, w)
	if err := os.WriteFile(cfg.Paths.State, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	addrCh := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), Options{
			ListenICMP: func() (net.PacketConn, error) { return nil, errors.New("no icmp") },
			Ready:      func(a net.Addr) { addrCh <- a.String() },
		})
	}()
	addr := <-addrCh
	if got := ask(t, addr, "node-a"); got != "ready 100%\n" {
		t.Fatalf("got %q", got)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	m, _ := filepath.Glob(cfg.Paths.State + ".bad-*")
	if len(m) != 1 {
		t.Fatalf("moved-aside files: %v", m)
	}
	if st, err := usage.Load(cfg.Paths.State); err != nil || st == nil {
		t.Fatalf("fresh state not saved: %v %v", st, err)
	}
}

func TestListenerInUseFails(t *testing.T) {
	w := newWorld(t)
	cfg := testConfig(t, w)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	cfg.Listen = ln.Addr().String()
	if err := Run(context.Background(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), Options{}); err == nil {
		t.Fatal("ran on a port already in use")
	}
}
