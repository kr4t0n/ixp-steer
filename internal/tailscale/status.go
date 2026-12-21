// Package tailscale reads peer endpoints from tailscaled's LocalAPI.
//
// Only GET /localapi/v0/status is used: a non-root caller gets read access
// to it, and tailscaled does not log GET requests.
package tailscale

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"time"
)

// Peer holds the fields of one LocalAPI PeerStatus the daemon reads.
type Peer struct {
	TailscaleIPs []netip.Addr `json:"TailscaleIPs"`
	// CurAddr is the direct UDP endpoint in use, empty while relayed (DERP).
	CurAddr string `json:"CurAddr"`
	Relay   string `json:"Relay"`
	Active  bool   `json:"Active"`
	Online  bool   `json:"Online"`
}

type Status struct {
	Peer map[string]Peer `json:"Peer"`
}

// ByAddr returns the peer that owns the tailnet address a.
func (s *Status) ByAddr(a netip.Addr) (Peer, bool) {
	for _, p := range s.Peer {
		for _, ip := range p.TailscaleIPs {
			if ip.Unmap() == a {
				return p, true
			}
		}
	}
	return Peer{}, false
}

// CurAddrPort parses CurAddr; ok is false while the peer has no direct path.
func (p Peer) CurAddrPort() (netip.AddrPort, bool) {
	if p.CurAddr == "" {
		return netip.AddrPort{}, false
	}
	ap, err := netip.ParseAddrPort(p.CurAddr)
	return ap, err == nil
}

// ParseStatus decodes a /localapi/v0/status body.
func ParseStatus(r io.Reader) (*Status, error) {
	var s Status
	if err := json.NewDecoder(r).Decode(&s); err != nil {
		return nil, fmt.Errorf("decode status: %w", err)
	}
	return &s, nil
}

// maxStatusBytes bounds the body read; a status with a few hundred peers is well under it.
const maxStatusBytes = 16 << 20

// Client calls the LocalAPI over tailscaled's Unix socket.
type Client struct {
	hc *http.Client
}

func NewClient(socket string, timeout time.Duration) *Client {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		},
		DisableKeepAlives: true,
	}
	return &Client{hc: &http.Client{Transport: tr, Timeout: timeout}}
}

// Status fetches the status without peers' DNS or capability detail.
func (c *Client) Status(ctx context.Context) (*Status, error) {
	// tailscaled accepts LocalAPI requests only with this Host.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://local-tailscaled.sock/localapi/v0/status", nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("localapi status: HTTP %d", resp.StatusCode)
	}
	return ParseStatus(io.LimitReader(resp.Body, maxStatusBytes))
}
