// Package config loads and validates the daemon's JSON configuration.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // billing time zones resolve without the host's zoneinfo
)

// Duration is a time.Duration written in JSON as a Go duration string ("10s").
type Duration time.Duration

func (d Duration) D() time.Duration { return time.Duration(d) }

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("duration must be a string such as \"10s\": %s", b)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

type Config struct {
	Listen    string    `json:"listen"`
	HAProxy   HAProxy   `json:"haproxy"`
	Tailscale Tailscale `json:"tailscale"`
	Paths     Paths     `json:"paths"`
	Intervals Intervals `json:"intervals"`
	Probe     Probe     `json:"probe"`
	Steer     Steer     `json:"steer"`
	Billing   Billing   `json:"billing"`
	Nodes     []Node    `json:"nodes"`
}

type HAProxy struct {
	MetricsURL string   `json:"metrics_url"`
	Backends   []string `json:"backends"`
	AgentInter Duration `json:"agent_inter"`
}

type Tailscale struct {
	Socket string `json:"socket"`
}

type Paths struct {
	State    string `json:"state"`
	Override string `json:"override"`
	Textfile string `json:"textfile"`
}

type Intervals struct {
	Status         Duration `json:"status"`
	Metrics        Duration `json:"metrics"`
	Decide         Duration `json:"decide"`
	Textfile       Duration `json:"textfile"`
	StateFlush     Duration `json:"state_flush"`
	RequestTimeout Duration `json:"request_timeout"`
}

type Probe struct {
	Interval     Duration `json:"interval"`
	Timeout      Duration `json:"timeout"`
	Window       Duration `json:"window"`
	MinSamples   int      `json:"min_samples"`
	MaxLossRatio float64  `json:"max_loss_ratio"`
	MaxP95RTT    Duration `json:"max_p95_rtt"`
}

type Steer struct {
	OffFastDebounce  Duration `json:"off_fast_debounce"`
	DegradedDebounce Duration `json:"degraded_debounce"`
	RecoveryHold     Duration `json:"recovery_hold"`
	StopHold         Duration `json:"stop_hold"`
	MinWeightPercent int      `json:"min_weight_percent"`
}

type Billing struct {
	SoftCapRatio float64 `json:"soft_cap_ratio"`
	ResetDay     int     `json:"reset_day"`
	Timezone     string  `json:"timezone"`
}

type Node struct {
	// Name is the HAProxy server name, and the first word of its agent-send line.
	Name            string   `json:"name"`
	Address         string   `json:"address"`
	FastEndpoints   []string `json:"fast_endpoints"`
	MonthlyCapBytes uint64   `json:"monthly_cap_bytes"`
	// ResetDay and Timezone override Billing's for this node when set.
	ResetDay int    `json:"reset_day,omitempty"`
	Timezone string `json:"timezone,omitempty"`

	addr     netip.Addr
	patterns []Endpoint
	loc      *time.Location
}

// Endpoint matches a tailscale CurAddr: an IP and either one port or any (Port 0).
type Endpoint struct {
	Addr netip.Addr
	Port uint16
}

func (e Endpoint) Match(ap netip.AddrPort) bool {
	return ap.Addr().Unmap() == e.Addr && (e.Port == 0 || ap.Port() == e.Port)
}

func (n *Node) Addr() netip.Addr         { return n.addr }
func (n *Node) Endpoints() []Endpoint    { return n.patterns }
func (n *Node) Location() *time.Location { return n.loc }

// Defaults returns the configuration every optional key falls back to.
func Defaults() Config {
	return Config{
		Listen:    "127.0.0.1:9109",
		HAProxy:   HAProxy{MetricsURL: "http://127.0.0.1:8405/metrics", AgentInter: Duration(3 * time.Second)},
		Tailscale: Tailscale{Socket: "/var/run/tailscale/tailscaled.sock"},
		Paths: Paths{
			State:    "/var/lib/ixp-steer/usage.json",
			Override: "/run/ixp-steer/override",
			Textfile: "/var/lib/ixp-steer/metrics/ixp_steer.prom",
		},
		Intervals: Intervals{
			Status:         Duration(2 * time.Second),
			Metrics:        Duration(5 * time.Second),
			Decide:         Duration(1 * time.Second),
			Textfile:       Duration(5 * time.Second),
			StateFlush:     Duration(60 * time.Second),
			RequestTimeout: Duration(2 * time.Second),
		},
		Probe: Probe{
			Interval:     Duration(1 * time.Second),
			Timeout:      Duration(2 * time.Second),
			Window:       Duration(30 * time.Second),
			MinSamples:   10,
			MaxLossRatio: 0.03,
			MaxP95RTT:    Duration(100 * time.Millisecond),
		},
		Steer: Steer{
			OffFastDebounce:  Duration(10 * time.Second),
			DegradedDebounce: Duration(30 * time.Second),
			RecoveryHold:     Duration(180 * time.Second),
			StopHold:         Duration(5 * time.Second),
			MinWeightPercent: 10,
		},
		Billing: Billing{SoftCapRatio: 0.9, ResetDay: 1, Timezone: "UTC"},
	}
}

// Load reads path, applies defaults to absent keys and validates the result.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(b)
}

// Parse decodes b over Defaults and validates it. Unknown keys are errors.
func Parse(b []byte) (*Config, error) {
	c := Defaults()
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	if dec.More() {
		return nil, errors.New("decode: trailing data after the JSON object")
	}
	if err := c.validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// nameRE keeps node names to one agent-send word and one Prometheus label value.
var nameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)

func (c *Config) validate() error {
	var errs []error
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	ap, err := netip.ParseAddrPort(c.Listen)
	switch {
	case err != nil:
		bad("listen: %v", err)
	case !ap.Addr().IsLoopback():
		bad("listen: %s is not a loopback address", c.Listen)
	}

	if u, err := url.Parse(c.HAProxy.MetricsURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		bad("haproxy.metrics_url: want an http(s) URL, got %q", c.HAProxy.MetricsURL)
	}
	if len(c.HAProxy.Backends) == 0 {
		bad("haproxy.backends: at least one backend is required")
	}
	seenBackend := map[string]bool{}
	for _, b := range c.HAProxy.Backends {
		if b == "" || seenBackend[b] {
			bad("haproxy.backends: empty or duplicate backend %q", b)
		}
		seenBackend[b] = true
	}

	for k, p := range map[string]string{
		"tailscale.socket": c.Tailscale.Socket,
		"paths.state":      c.Paths.State,
		"paths.override":   c.Paths.Override,
		"paths.textfile":   c.Paths.Textfile,
	} {
		if !filepath.IsAbs(p) {
			bad("%s: want an absolute path, got %q", k, p)
		}
	}
	if !strings.HasSuffix(c.Paths.Textfile, ".prom") {
		bad("paths.textfile: the textfile collector reads only *.prom files, got %q", c.Paths.Textfile)
	}

	for k, d := range map[string]Duration{
		"haproxy.agent_inter":       c.HAProxy.AgentInter,
		"intervals.status":          c.Intervals.Status,
		"intervals.metrics":         c.Intervals.Metrics,
		"intervals.decide":          c.Intervals.Decide,
		"intervals.textfile":        c.Intervals.Textfile,
		"intervals.state_flush":     c.Intervals.StateFlush,
		"intervals.request_timeout": c.Intervals.RequestTimeout,
		"probe.interval":            c.Probe.Interval,
		"probe.timeout":             c.Probe.Timeout,
		"probe.window":              c.Probe.Window,
		"probe.max_p95_rtt":         c.Probe.MaxP95RTT,
		"steer.off_fast_debounce":   c.Steer.OffFastDebounce,
		"steer.degraded_debounce":   c.Steer.DegradedDebounce,
		"steer.recovery_hold":       c.Steer.RecoveryHold,
		"steer.stop_hold":           c.Steer.StopHold,
	} {
		if d <= 0 {
			bad("%s: must be positive", k)
		}
	}
	if c.Steer.StopHold <= c.HAProxy.AgentInter {
		bad("steer.stop_hold (%s) must be longer than haproxy.agent_inter (%s), or a stop can leave a server drained",
			c.Steer.StopHold.D(), c.HAProxy.AgentInter.D())
	}
	if c.Probe.Timeout >= c.Probe.Window {
		bad("probe.timeout must be shorter than probe.window")
	}
	if c.Probe.MinSamples < 1 {
		bad("probe.min_samples must be at least 1")
	}
	if c.Probe.MaxLossRatio <= 0 || c.Probe.MaxLossRatio >= 1 {
		bad("probe.max_loss_ratio must be in (0, 1)")
	}
	if c.Steer.MinWeightPercent < 1 || c.Steer.MinWeightPercent > 100 {
		bad("steer.min_weight_percent must be in [1, 100]: 0%% would act as a drain")
	}
	if c.Billing.SoftCapRatio <= 0 || c.Billing.SoftCapRatio > 1 {
		bad("billing.soft_cap_ratio must be in (0, 1]")
	}
	if !validResetDay(c.Billing.ResetDay) {
		bad("billing.reset_day must be in [1, 28]")
	}
	defLoc, err := time.LoadLocation(c.Billing.Timezone)
	if err != nil || c.Billing.Timezone == "" {
		bad("billing.timezone: unknown time zone %q", c.Billing.Timezone)
	}

	if len(c.Nodes) < 2 {
		bad("nodes: at least two nodes are required, since a drain needs a peer to take the traffic")
	}
	seenName, seenAddr := map[string]bool{}, map[netip.Addr]bool{}
	for i := range c.Nodes {
		n := &c.Nodes[i]
		where := fmt.Sprintf("nodes[%d]", i)
		if !nameRE.MatchString(n.Name) {
			bad("%s.name: %q must match %s", where, n.Name, nameRE)
		}
		if seenName[n.Name] {
			bad("%s.name: duplicate %q", where, n.Name)
		}
		seenName[n.Name] = true

		a, err := netip.ParseAddr(n.Address)
		if err != nil || !a.Unmap().Is4() {
			bad("%s.address: want an IPv4 address (the probe is ICMPv4), got %q", where, n.Address)
		} else {
			n.addr = a.Unmap()
			if seenAddr[n.addr] {
				bad("%s.address: duplicate %s", where, n.addr)
			}
			seenAddr[n.addr] = true
		}

		if len(n.FastEndpoints) == 0 {
			bad("%s.fast_endpoints: at least one endpoint is required", where)
		}
		n.patterns = n.patterns[:0]
		for _, s := range n.FastEndpoints {
			e, err := ParseEndpoint(s)
			if err != nil {
				bad("%s.fast_endpoints: %v", where, err)
				continue
			}
			n.patterns = append(n.patterns, e)
		}

		if n.MonthlyCapBytes == 0 {
			bad("%s.monthly_cap_bytes: must be positive", where)
		}
		if n.ResetDay == 0 {
			n.ResetDay = c.Billing.ResetDay
		} else if !validResetDay(n.ResetDay) {
			bad("%s.reset_day must be in [1, 28]", where)
		}
		n.loc = defLoc
		if n.Timezone != "" {
			l, err := time.LoadLocation(n.Timezone)
			if err != nil {
				bad("%s.timezone: unknown time zone %q", where, n.Timezone)
			} else {
				n.loc = l
			}
		}
	}
	return errors.Join(errs...)
}

func validResetDay(d int) bool { return d >= 1 && d <= 28 }

// ParseEndpoint parses "IP:port" or "IP:*" ("[IPv6]:port" for IPv6).
func ParseEndpoint(s string) (Endpoint, error) {
	host, port, err := splitHostPort(s)
	if err != nil {
		return Endpoint{}, fmt.Errorf("endpoint %q: %v", s, err)
	}
	a, err := netip.ParseAddr(host)
	if err != nil || a.Zone() != "" {
		return Endpoint{}, fmt.Errorf("endpoint %q: host must be an IP address", s)
	}
	e := Endpoint{Addr: a.Unmap()}
	if port != "*" {
		p, err := strconv.ParseUint(port, 10, 16)
		if err != nil || p == 0 {
			return Endpoint{}, fmt.Errorf("endpoint %q: port must be 1-65535 or *", s)
		}
		e.Port = uint16(p)
	}
	return e, nil
}

func splitHostPort(s string) (host, port string, err error) {
	i := strings.LastIndexByte(s, ':')
	if i < 0 {
		return "", "", errors.New("missing port")
	}
	host, port = s[:i], s[i+1:]
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	} else if strings.Contains(host, ":") {
		return "", "", errors.New("IPv6 addresses go in brackets")
	}
	if port == "" {
		return "", "", errors.New("missing port")
	}
	return host, port, nil
}
