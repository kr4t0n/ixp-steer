package config

import (
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"
)

const minimal = `{
  "haproxy": {"backends": ["web"]},
  "nodes": [
    {"name": "node-a", "address": "192.0.2.1", "fast_endpoints": ["198.51.100.10:*"], "monthly_cap_bytes": 1000},
    {"name": "node-b", "address": "192.0.2.2", "fast_endpoints": ["203.0.113.20:41641"], "monthly_cap_bytes": 400}
  ]
}`

func TestExampleConfigIsValid(t *testing.T) {
	c, err := Load("../../examples/config.json")
	if err != nil {
		t.Fatal(err)
	}
	b := c.Nodes[1]
	if b.ResetDay != 15 || b.Location().String() != "Europe/Berlin" || len(b.Endpoints()) != 2 {
		t.Fatalf("node-b: %+v", b)
	}
	if a := c.Nodes[0]; a.ResetDay != 1 || a.Location() != time.UTC {
		t.Fatalf("node-a did not inherit billing defaults: reset %d tz %v", a.ResetDay, a.Location())
	}
}

func TestMinimalConfigTakesDefaults(t *testing.T) {
	c, err := Parse([]byte(minimal))
	if err != nil {
		t.Fatal(err)
	}
	d := Defaults()
	if c.Listen != d.Listen || c.Paths != d.Paths || c.Intervals != d.Intervals || c.Probe != d.Probe ||
		c.Steer != d.Steer || c.Billing != d.Billing || c.Tailscale != d.Tailscale ||
		c.HAProxy.MetricsURL != d.HAProxy.MetricsURL || c.HAProxy.AgentInter != d.HAProxy.AgentInter {
		t.Fatalf("defaults not applied: %+v", c)
	}
	if c.Nodes[0].Addr() != netip.MustParseAddr("192.0.2.1") {
		t.Fatalf("address %v", c.Nodes[0].Addr())
	}
}

// Each case changes the minimal config once and expects an error that
// mentions want.
func TestValidation(t *testing.T) {
	cases := []struct{ old, new, want string }{
		{`"haproxy": {"backends": ["web"]}`, `"haproxy": {"backends": []}`, "haproxy.backends"},
		{`"haproxy": {"backends": ["web"]}`, `"haproxy": {"backends": ["web", "web"]}`, "duplicate backend"},
		{`"haproxy": {"backends": ["web"]}`, `"haproxy": {"backends": ["web"], "metrics_url": "ftp://x"}`, "metrics_url"},
		{`"haproxy": {"backends": ["web"]}`, `"haproxy": {"backends": ["web"]}, "listen": "0.0.0.0:9109"`, "loopback"},
		{`"haproxy": {"backends": ["web"]}`, `"haproxy": {"backends": ["web"]}, "paths": {"state": "usage.json"}`, "paths.state"},
		{`"haproxy": {"backends": ["web"]}`, `"haproxy": {"backends": ["web"]}, "paths": {"textfile": "/x/gauges.txt"}`, "*.prom"},
		{`"haproxy": {"backends": ["web"]}`, `"haproxy": {"backends": ["web"]}, "steer": {"stop_hold": "3s"}`, "stop_hold"},
		{`"haproxy": {"backends": ["web"]}`, `"haproxy": {"backends": ["web"]}, "steer": {"min_weight_percent": 0}`, "min_weight_percent"},
		{`"haproxy": {"backends": ["web"]}`, `"haproxy": {"backends": ["web"]}, "probe": {"timeout": "40s"}`, "probe.timeout"},
		{`"haproxy": {"backends": ["web"]}`, `"haproxy": {"backends": ["web"]}, "probe": {"max_loss_ratio": 1}`, "max_loss_ratio"},
		{`"haproxy": {"backends": ["web"]}`, `"haproxy": {"backends": ["web"]}, "intervals": {"decide": "0s"}`, "intervals.decide"},
		{`"haproxy": {"backends": ["web"]}`, `"haproxy": {"backends": ["web"]}, "intervals": {"decide": 1}`, "duration must be a string"},
		{`"haproxy": {"backends": ["web"]}`, `"haproxy": {"backends": ["web"]}, "billing": {"soft_cap_ratio": 1.5}`, "soft_cap_ratio"},
		{`"haproxy": {"backends": ["web"]}`, `"haproxy": {"backends": ["web"]}, "billing": {"reset_day": 31}`, "billing.reset_day"},
		{`"haproxy": {"backends": ["web"]}`, `"haproxy": {"backends": ["web"]}, "billing": {"timezone": "Mars/Olympus"}`, "billing.timezone"},
		{`"haproxy": {"backends": ["web"]}`, `"haproxy": {"backends": ["web"]}, "typo": 1`, "unknown field"},
		{`"name": "node-b"`, `"name": "node-a"`, "duplicate \"node-a\""},
		{`"name": "node-b"`, `"name": "node b"`, "nodes[1].name"},
		{`"address": "192.0.2.2"`, `"address": "192.0.2.1"`, "duplicate 192.0.2.1"},
		{`"address": "192.0.2.2"`, `"address": "2001:db8::2"`, "IPv4"},
		{`"address": "192.0.2.2"`, `"address": "node-b"`, "nodes[1].address"},
		{`["203.0.113.20:41641"]`, `[]`, "fast_endpoints"},
		{`["203.0.113.20:41641"]`, `["203.0.113.20"]`, "missing port"},
		{`["203.0.113.20:41641"]`, `["host.example:41641"]`, "IP address"},
		{`["203.0.113.20:41641"]`, `["203.0.113.20:0"]`, "port must be"},
		{`["203.0.113.20:41641"]`, `["2001:db8::1:41641"]`, "brackets"},
		{`"monthly_cap_bytes": 400`, `"monthly_cap_bytes": 0`, "monthly_cap_bytes"},
		{`"monthly_cap_bytes": 400`, `"monthly_cap_bytes": 400, "reset_day": 29`, "nodes[1].reset_day"},
		{`"monthly_cap_bytes": 400`, `"monthly_cap_bytes": 400, "timezone": "Nowhere/City"`, "nodes[1].timezone"},
	}
	for _, c := range cases {
		in := strings.Replace(minimal, c.old, c.new, 1)
		if in == minimal {
			t.Fatalf("case %q did not change the config", c.new)
		}
		_, err := Parse([]byte(in))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want an error mentioning %q", c.new, err, c.want)
		}
	}
}

func TestOneNodeIsNotEnough(t *testing.T) {
	in := `{"haproxy": {"backends": ["web"]}, "nodes": [
	  {"name": "node-a", "address": "192.0.2.1", "fast_endpoints": ["198.51.100.10:*"], "monthly_cap_bytes": 1}]}`
	if _, err := Parse([]byte(in)); err == nil || !strings.Contains(err.Error(), "two nodes") {
		t.Fatalf("got %v", err)
	}
}

func TestTrailingData(t *testing.T) {
	if _, err := Parse([]byte(minimal + "{}")); err == nil {
		t.Fatal("trailing object accepted")
	}
}

func TestEndpointMatch(t *testing.T) {
	any, _ := ParseEndpoint("198.51.100.10:*")
	one, _ := ParseEndpoint("203.0.113.20:41641")
	v6, err := ParseEndpoint("[2001:db8::1]:*")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		e    Endpoint
		ap   string
		want bool
	}{
		{any, "198.51.100.10:1", true},
		{any, "198.51.100.11:1", false},
		{one, "203.0.113.20:41641", true},
		{one, "203.0.113.20:41642", false},
		{v6, "[2001:db8::1]:5", true},
		{any, "[::ffff:198.51.100.10]:7", true},
	}
	for _, c := range cases {
		if got := c.e.Match(netip.MustParseAddrPort(c.ap)); got != c.want {
			t.Errorf("%+v match %s = %v", c.e, c.ap, got)
		}
	}
}

func TestLoadMissingFile(t *testing.T) {
	if _, err := Load(t.TempDir() + "/none.json"); !os.IsNotExist(err) {
		t.Fatalf("got %v", err)
	}
}
