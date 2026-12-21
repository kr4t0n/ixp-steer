// Package haproxy reads the server states and byte counters the daemon needs
// from HAProxy's Prometheus exporter (promex).
package haproxy

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Key names one server line in one backend ("proxy" in promex labels).
type Key struct {
	Proxy  string
	Server string
}

type Bytes struct {
	In  uint64
	Out uint64
}

// Snapshot is what one scrape says about the process and its servers.
type Snapshot struct {
	// StartTime is haproxy_process_start_time_seconds; a reload changes it
	// and zeroes every counter.
	StartTime float64
	// State is the promex state ("UP", "DOWN", "DRAIN", "MAINT", "NOLB")
	// whose series has the value 1.
	State map[Key]string
	Bytes map[Key]Bytes
}

// UpOnAll reports whether server is UP in every listed backend. A backend
// that lists no such server counts as not UP.
func (s *Snapshot) UpOnAll(server string, backends []string) bool {
	for _, b := range backends {
		if s.State[Key{Proxy: b, Server: server}] != "UP" {
			return false
		}
	}
	return true
}

// ServerBytes returns the counters of server in every backend that lists it.
func (s *Snapshot) ServerBytes(server string) map[string]Bytes {
	out := map[string]Bytes{}
	for k, v := range s.Bytes {
		if k.Server == server {
			out[k.Proxy] = v
		}
	}
	return out
}

// Parse reads the Prometheus text exposition format and keeps the series it needs.
func Parse(r io.Reader) (*Snapshot, error) {
	s := &Snapshot{State: map[Key]string{}, Bytes: map[Key]Bytes{}}
	sawStart := false
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for ln := 1; sc.Scan(); ln++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' {
			continue
		}
		name, labels, value, err := parseSample(line)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", ln, err)
		}
		switch name {
		case "haproxy_process_start_time_seconds":
			s.StartTime, sawStart = value, true
		case "haproxy_server_status":
			if value == 1 {
				s.State[Key{labels["proxy"], labels["server"]}] = labels["state"]
			}
		case "haproxy_server_bytes_in_total", "haproxy_server_bytes_out_total":
			if value < 0 || value != value {
				return nil, fmt.Errorf("line %d: bad counter value %v", ln, value)
			}
			k := Key{labels["proxy"], labels["server"]}
			b := s.Bytes[k]
			if name == "haproxy_server_bytes_in_total" {
				b.In = uint64(value)
			} else {
				b.Out = uint64(value)
			}
			s.Bytes[k] = b
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if !sawStart {
		return nil, errors.New("no haproxy_process_start_time_seconds: the scrape needs the global scope")
	}
	return s, nil
}

// parseSample splits `name{l="v",...} value [timestamp]`.
func parseSample(line string) (name string, labels map[string]string, value float64, err error) {
	i := strings.IndexAny(line, "{ \t")
	if i <= 0 {
		return "", nil, 0, errors.New("no value")
	}
	name, rest := line[:i], line[i:]
	labels = map[string]string{}
	if rest[0] == '{' {
		rest, err = parseLabels(rest[1:], labels)
		if err != nil {
			return "", nil, 0, err
		}
	}
	f := strings.Fields(rest)
	if len(f) < 1 || len(f) > 2 {
		return "", nil, 0, errors.New("want a value and an optional timestamp")
	}
	value, err = strconv.ParseFloat(f[0], 64)
	if err != nil {
		return "", nil, 0, err
	}
	return name, labels, value, nil
}

// parseLabels reads `l="v",...}` into dst and returns what follows the brace.
func parseLabels(s string, dst map[string]string) (string, error) {
	for {
		s = strings.TrimLeft(s, " \t")
		if s == "" {
			return "", errors.New("unterminated label set")
		}
		if s[0] == '}' {
			return s[1:], nil
		}
		eq := strings.IndexByte(s, '=')
		if eq <= 0 {
			return "", errors.New("bad label")
		}
		key := strings.TrimSpace(s[:eq])
		s = strings.TrimLeft(s[eq+1:], " \t")
		if !strings.HasPrefix(s, `"`) {
			return "", errors.New("bad label")
		}
		s = s[1:]
		var b strings.Builder
		closed := false
		for len(s) > 0 && !closed {
			c := s[0]
			s = s[1:]
			switch c {
			case '"':
				closed = true
			case '\\':
				if s == "" {
					return "", errors.New("bad escape")
				}
				switch s[0] {
				case 'n':
					b.WriteByte('\n')
				case '\\', '"':
					b.WriteByte(s[0])
				default:
					return "", errors.New("bad escape")
				}
				s = s[1:]
			default:
				b.WriteByte(c)
			}
		}
		if !closed {
			return "", errors.New("unterminated label value")
		}
		dst[key] = b.String()
		s = strings.TrimPrefix(strings.TrimLeft(s, " \t"), ",")
	}
}

// maxMetricsBytes bounds the scrape body; scope=global&scope=server keeps it small.
const maxMetricsBytes = 32 << 20

type Client struct {
	url      string
	hc       *http.Client
	maxBytes int64
}

func NewClient(url string, timeout time.Duration) *Client {
	return &Client{url: url, hc: &http.Client{Timeout: timeout}, maxBytes: maxMetricsBytes}
}

func (c *Client) Scrape(ctx context.Context) (*Snapshot, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("metrics: HTTP %d", resp.StatusCode)
	}
	// One byte past the limit tells a cut body from a whole one: a cut
	// would drop series silently, which reads as a server that is not UP.
	body := &io.LimitedReader{R: resp.Body, N: c.maxBytes + 1}
	snap, err := Parse(body)
	if body.N == 0 {
		return nil, fmt.Errorf("metrics: body larger than %d bytes", c.maxBytes)
	}
	return snap, err
}
