package daemon

import (
	"time"

	"github.com/kr4t0n/ixp-steer/internal/steer"
	"github.com/kr4t0n/ixp-steer/internal/textfile"
	"github.com/kr4t0n/ixp-steer/internal/usage"
)

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// signalValue maps a signal to 1 (good), 0 (bad) or -1 (unknown).
func signalValue(s steer.Signal) float64 {
	switch s {
	case steer.Good:
		return 1
	case steer.Bad:
		return 0
	}
	return -1
}

// Gauges renders the gauges for v at now.
func (d *daemon) gauges(v view, now time.Time) []byte {
	b := textfile.New()
	last, unknown := d.agent.LastRequest()
	b.Gauge("ixp_steer_build_info", "Build of the running daemon.", 1, "version", d.opts.Version)
	b.Gauge("ixp_steer_last_update_timestamp_seconds", "When the daemon last wrote this file.", float64(now.UnixNano())/1e9)
	b.Gauge("ixp_steer_last_decision_timestamp_seconds", "When the daemon last decided every node.", unix(v.at))
	b.Gauge("ixp_steer_starting", "1 during the start-up grace, when only overrides drain.", b2f(v.starting))
	b.Gauge("ixp_steer_stopping", "1 while the daemon answers ready to every server before exiting.", b2f(v.stopping))
	b.Gauge("ixp_steer_tailscale_status_ok", "1 when a recent LocalAPI status read succeeded.", b2f(v.statusOK))
	b.Gauge("ixp_steer_haproxy_scrape_ok", "1 when a recent HAProxy metrics scrape succeeded.", b2f(v.scrapeOK))
	b.Gauge("ixp_steer_probe_running", "1 when the ICMP probe socket is open.", b2f(d.pinger != nil))
	b.Gauge("ixp_steer_override_error", "1 when the override file is unreadable and ignored.", b2f(v.overrideErr))
	d.ledMu.Lock()
	stateOK := d.stateOK
	d.ledMu.Unlock()
	b.Gauge("ixp_steer_state_save_ok", "1 when the last usage state save succeeded.", b2f(stateOK))
	b.Gauge("ixp_steer_soft_cap_ratio", "Share of each monthly cap at which a node drains while a peer has headroom.", d.cfg.Billing.SoftCapRatio)
	b.Gauge("ixp_steer_agent_unknown_requests", "Agent-check requests naming no configured node since start.", float64(unknown))

	for i, n := range v.nodes {
		name := d.cfg.Nodes[i].Name
		l := []string{"node", name}
		b.Gauge("ixp_steer_node_drain", "1 when the agent answers drain for the node.", b2f(n.dec.Drain), l...)
		b.Gauge("ixp_steer_node_weight_percent", "Weight the agent sends for the node while ready, in percent of its configured weight.", float64(n.dec.Weight), l...)
		b.Gauge("ixp_steer_node_healthy", "1 when the node's debounced fast-endpoint and probe health is good.", b2f(n.dec.Healthy), l...)
		for _, r := range []steer.Reason{steer.Override, steer.Health, steer.Quota} {
			b.Gauge("ixp_steer_node_drain_wanted", "1 when the node wants a drain for this reason.", b2f(n.dec.Want == r), "node", name, "reason", string(r))
		}
		b.Gauge("ixp_steer_node_drain_blocked", "1 when the node wants a drain and no peer can take its traffic.", b2f(n.dec.Blocked), l...)
		b.Gauge("ixp_steer_node_fast_endpoint", "1 on a fast endpoint, 0 off it, -1 unknown.", signalValue(n.in.Fast), l...)
		b.Gauge("ixp_steer_node_probe_ok", "1 when the probe window is within its limits, 0 outside, -1 unknown.", signalValue(n.in.Probe), l...)
		b.Gauge("ixp_steer_node_probe_samples", "Finished probe samples in the window.", float64(n.stats.Sent), l...)
		b.Gauge("ixp_steer_node_probe_loss_ratio", "Share of finished probe samples with no reply in the window.", n.stats.LossRatio, l...)
		b.Gauge("ixp_steer_node_probe_rtt_p95_seconds", "Nearest-rank p95 round-trip time of the replies in the window.", n.stats.P95.Seconds(), l...)
		b.Gauge("ixp_steer_node_haproxy_up", "1 when HAProxy shows the node UP on every configured backend.", b2f(n.in.HAProxyUp), l...)
		b.Gauge("ixp_steer_node_override", "Override in force: 1 ready, 2 drain, 0 none.", float64(n.in.Override), l...)
		b.Gauge("ixp_steer_node_usage_bytes", "Bytes in plus out through the node in its billing period.", float64(n.in.Used), l...)
		b.Gauge("ixp_steer_node_cap_bytes", "The node's monthly cap.", float64(n.in.Cap), l...)
		b.Gauge("ixp_steer_node_period_start_timestamp_seconds", "Start of the node's billing period.", unix(n.start), l...)
		b.Gauge("ixp_steer_node_agent_last_request_timestamp_seconds", "When HAProxy last asked about the node, 0 if never.", unix(last[name]), l...)
	}
	return b.Bytes()
}

func unix(t time.Time) float64 {
	if t.IsZero() {
		return 0
	}
	return float64(t.UnixNano()) / 1e9
}

func (d *daemon) writeTextfile(now time.Time) {
	d.viewMu.Lock()
	v := d.view
	d.viewMu.Unlock()
	if err := usage.WriteFileAtomic(d.cfg.Paths.Textfile, d.gauges(v, now), 0o644); err != nil {
		d.log.Error("gauges not written", "err", err)
	}
}
