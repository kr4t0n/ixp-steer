// Package daemon wires the inputs, the decision engine, the agent listener,
// the usage ledger and the gauges together.
package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/kr4t0n/ixp-steer/internal/agent"
	"github.com/kr4t0n/ixp-steer/internal/config"
	"github.com/kr4t0n/ixp-steer/internal/haproxy"
	"github.com/kr4t0n/ixp-steer/internal/probe"
	"github.com/kr4t0n/ixp-steer/internal/steer"
	"github.com/kr4t0n/ixp-steer/internal/tailscale"
	"github.com/kr4t0n/ixp-steer/internal/usage"
)

// Options holds what tests replace.
type Options struct {
	Version string
	// ListenICMP opens the probe socket; nil means probe.ListenICMP.
	ListenICMP func() (net.PacketConn, error)
	// Ready, when set, receives the agent listener's address once it serves.
	Ready func(net.Addr)
}

type reading[T any] struct {
	mu  sync.Mutex
	v   T
	at  time.Time
	err error
}

func (r *reading[T]) set(v T, at time.Time, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err == nil {
		r.v, r.at = v, at
	}
	r.err = err
}

// fresh returns the last good value and when its request started, if that
// is less than maxAge ago.
func (r *reading[T]) fresh(now time.Time, maxAge time.Duration) (T, time.Time, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var zero T
	if r.at.IsZero() || now.Sub(r.at) > maxAge {
		return zero, time.Time{}, false
	}
	return r.v, r.at, true
}

type daemon struct {
	cfg   *config.Config
	log   *slog.Logger
	opts  Options
	names map[string]bool

	agent  *agent.Server
	engine *steer.Engine
	pinger *probe.Pinger

	status  reading[*tailscale.Status]
	scrape  reading[*haproxy.Snapshot]
	ledMu   sync.Mutex
	ledger  *usage.Ledger
	stateOK bool

	// Written by the decide loop, read by the gauges.
	viewMu sync.Mutex
	view   view
}

type nodeView struct {
	in    steer.NodeInput
	dec   steer.Decision
	stats probe.Stats
	start time.Time
}

type view struct {
	at          time.Time
	starting    bool
	stopping    bool
	statusOK    bool
	scrapeOK    bool
	overrideErr bool
	nodes       []nodeView
}

// Run serves until ctx ends, then answers FailOpen for the stop hold, saves
// the usage state and returns.
func Run(ctx context.Context, cfg *config.Config, log *slog.Logger, opts Options) error {
	start := time.Now()
	a, err := agent.Listen(cfg.Listen)
	if err != nil {
		return fmt.Errorf("agent listener: %w", err)
	}
	d := &daemon{cfg: cfg, log: log, opts: opts, agent: a, names: map[string]bool{}}
	for _, n := range cfg.Nodes {
		d.names[n.Name] = true
	}
	d.engine = steer.New(steer.Params{
		OffFastDebounce:  cfg.Steer.OffFastDebounce.D(),
		DegradedDebounce: cfg.Steer.DegradedDebounce.D(),
		RecoveryHold:     cfg.Steer.RecoveryHold.D(),
		SoftCapRatio:     cfg.Billing.SoftCapRatio,
		MinWeightPercent: cfg.Steer.MinWeightPercent,
		AgentInter:       cfg.HAProxy.AgentInter.D(),
	}, len(cfg.Nodes), start)
	for _, dir := range []string{filepath.Dir(cfg.Paths.State), filepath.Dir(cfg.Paths.Textfile)} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			log.Error("cannot create a data directory; saves will fail", "dir", dir, "err", err)
		}
	}
	d.ledger = usage.NewLedger(d.nodeSpecs(), d.loadState())
	d.stateOK = true

	served := make(chan error, 1)
	go func() { served <- a.Serve() }()
	if opts.Ready != nil {
		opts.Ready(a.Addr())
	}
	log.Info("serving agent-check", "listen", a.Addr().String(), "nodes", len(cfg.Nodes), "version", opts.Version)

	work, stopWork := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	d.startProbe(work, &wg)
	d.every(work, &wg, cfg.Intervals.Status.D(), d.pollStatus)
	d.every(work, &wg, cfg.Intervals.Metrics.D(), d.pollMetrics)
	d.every(work, &wg, cfg.Intervals.Decide.D(), func(context.Context) { d.decide(time.Now()) })
	d.every(work, &wg, cfg.Intervals.Textfile.D(), func(context.Context) { d.writeTextfile(time.Now()) })
	d.every(work, &wg, cfg.Intervals.StateFlush.D(), func(context.Context) { d.saveState() })

	select {
	case <-ctx.Done():
	case err = <-served:
		log.Error("agent listener failed", "err", err)
	}

	// HAProxy keeps an agent-set drain after the agent is gone, so answer
	// FailOpen for longer than one agent-inter before closing.
	a.ReleaseAll()
	d.viewMu.Lock()
	d.view.stopping = true
	d.viewMu.Unlock()
	log.Info("stopping: answering ready to every server", "hold", cfg.Steer.StopHold.D().String())
	if err == nil {
		time.Sleep(cfg.Steer.StopHold.D())
	}
	stopWork()
	wg.Wait()
	a.Close()
	d.saveState()
	d.writeTextfile(time.Now())
	return err
}

func (d *daemon) nodeSpecs() []usage.NodeSpec {
	specs := make([]usage.NodeSpec, len(d.cfg.Nodes))
	for i := range d.cfg.Nodes {
		n := &d.cfg.Nodes[i]
		specs[i] = usage.NodeSpec{Name: n.Name, Location: n.Location(), ResetDay: n.ResetDay}
	}
	return specs
}

// loadState reads the state file. An unreadable one is moved aside and the
// ledger starts empty, so the daemon still answers HAProxy.
func (d *daemon) loadState() *usage.State {
	st, err := usage.Load(d.cfg.Paths.State)
	if err == nil {
		return st
	}
	aside := d.cfg.Paths.State + ".bad-" + strconv.FormatInt(time.Now().Unix(), 10)
	if rerr := os.Rename(d.cfg.Paths.State, aside); rerr != nil {
		d.log.Error("usage state unreadable and not moved aside", "err", err, "rename_err", rerr)
	} else {
		d.log.Error("usage state unreadable, moved aside, starting from zero", "err", err, "moved_to", aside)
	}
	return nil
}

func (d *daemon) saveState() {
	d.ledMu.Lock()
	st := d.ledger.Snapshot()
	d.ledMu.Unlock()
	err := usage.Save(d.cfg.Paths.State, st)
	d.ledMu.Lock()
	ok := err == nil
	if ok != d.stateOK {
		if ok {
			d.log.Info("usage state saved again")
		} else {
			d.log.Error("usage state not saved", "err", err)
		}
	}
	d.stateOK = ok
	d.ledMu.Unlock()
}

func (d *daemon) every(ctx context.Context, wg *sync.WaitGroup, iv time.Duration, f func(context.Context)) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		t := time.NewTicker(iv)
		defer t.Stop()
		f(ctx)
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				f(ctx)
			}
		}
	}()
}

func (d *daemon) startProbe(ctx context.Context, wg *sync.WaitGroup) {
	listen := d.opts.ListenICMP
	if listen == nil {
		listen = probe.ListenICMP
	}
	conn, err := listen()
	if err != nil {
		d.log.Error("probe disabled: its signal stays unknown", "err", err)
		return
	}
	targets := make([]netip.Addr, len(d.cfg.Nodes))
	for i := range d.cfg.Nodes {
		targets[i] = d.cfg.Nodes[i].Addr()
	}
	p := d.cfg.Probe
	d.pinger = probe.NewPinger(conn, targets, p.Interval.D(), p.Timeout.D(), p.Window.D())
	wg.Add(1)
	go func() {
		defer wg.Done()
		d.pinger.Run(ctx)
	}()
}

func (d *daemon) pollStatus(ctx context.Context) {
	c := tailscale.NewClient(d.cfg.Tailscale.Socket, d.cfg.Intervals.RequestTimeout.D())
	start := time.Now()
	st, err := c.Status(ctx)
	if ctx.Err() != nil {
		return
	}
	d.status.set(st, start, err)
}

func (d *daemon) pollMetrics(ctx context.Context) {
	c := haproxy.NewClient(d.cfg.HAProxy.MetricsURL, d.cfg.Intervals.RequestTimeout.D())
	// The engine compares the scrape's time with releases, so it is the
	// request's start: HAProxy's state can only be newer than that.
	start := time.Now()
	snap, err := c.Scrape(ctx)
	if ctx.Err() != nil {
		return
	}
	if err == nil {
		d.ledMu.Lock()
		d.ledger.Observe(start, snap)
		d.ledMu.Unlock()
	}
	d.scrape.set(snap, start, err)
}

// maxAge is how old a reading may be before it counts as missing: two
// polls and a timeout.
func (d *daemon) maxAge(iv config.Duration) time.Duration {
	return 2*iv.D() + d.cfg.Intervals.RequestTimeout.D()
}

func (d *daemon) decide(now time.Time) {
	cfg := d.cfg
	st, _, statusOK := d.status.fresh(now, d.maxAge(cfg.Intervals.Status))
	snap, scrapedAt, scrapeOK := d.scrape.fresh(now, d.maxAge(cfg.Intervals.Metrics))
	ov, err := steer.ReadOverride(cfg.Paths.Override, d.names)
	overrideErr := err != nil
	if overrideErr {
		ov = map[string]steer.Action{}
	}

	nodes := make([]nodeView, len(cfg.Nodes))
	in := make([]steer.NodeInput, len(cfg.Nodes))
	d.ledMu.Lock()
	for i := range cfg.Nodes {
		n := &cfg.Nodes[i]
		used, ps := d.ledger.Used(n.Name, now)
		in[i] = steer.NodeInput{Used: used, Cap: n.MonthlyCapBytes, Override: ov[n.Name]}
		nodes[i].start = ps
	}
	d.ledMu.Unlock()
	for i := range cfg.Nodes {
		n := &cfg.Nodes[i]
		if statusOK {
			in[i].Fast = FastSignal(st, n)
		}
		if scrapeOK {
			in[i].HAProxyUp = snap.UpOnAll(n.Name, cfg.HAProxy.Backends)
		}
		if d.pinger != nil {
			nodes[i].stats = d.pinger.Stats(i, now)
			in[i].Probe = ProbeSignal(nodes[i].stats, cfg.Probe)
		}
	}

	dec := d.engine.Step(now, scrapedAt, in)
	replies := make(map[string]string, len(dec))
	for i := range dec {
		replies[cfg.Nodes[i].Name] = dec[i].Reply()
		nodes[i].in, nodes[i].dec = in[i], dec[i]
	}
	d.agent.Set(replies)

	d.viewMu.Lock()
	prev := d.view
	d.view = view{
		at: now, starting: d.engine.Starting(now), stopping: prev.stopping,
		statusOK: statusOK, scrapeOK: scrapeOK, overrideErr: overrideErr, nodes: nodes,
	}
	d.viewMu.Unlock()
	d.logChanges(prev, nodes, overrideErr, err)
}

func (d *daemon) logChanges(prev view, nodes []nodeView, overrideErr bool, err error) {
	if overrideErr && !prev.overrideErr {
		d.log.Error("override file ignored", "err", err)
	}
	for i, n := range nodes {
		name := d.cfg.Nodes[i].Name
		var p steer.Decision
		if i < len(prev.nodes) {
			p = prev.nodes[i].dec
		} else {
			p = steer.Decision{Healthy: true}
		}
		if n.dec.Healthy != p.Healthy {
			d.log.Info("node health changed", "node", name, "healthy", n.dec.Healthy)
		}
		if n.dec.Drain != p.Drain || n.dec.Want != p.Want || n.dec.Blocked != p.Blocked {
			d.log.Info("node decision changed", "node", name, "drain", n.dec.Drain,
				"want", string(n.dec.Want), "blocked", n.dec.Blocked, "weight", n.dec.Weight)
		}
	}
}

// FastSignal says whether n's peer uses one of its fast endpoints. A peer
// missing from the status, or with no direct path, is off them.
func FastSignal(st *tailscale.Status, n *config.Node) steer.Signal {
	p, ok := st.ByAddr(n.Addr())
	if !ok {
		return steer.Bad
	}
	ap, ok := p.CurAddrPort()
	if !ok {
		return steer.Bad
	}
	for _, e := range n.Endpoints() {
		if e.Match(ap) {
			return steer.Good
		}
	}
	return steer.Bad
}

// ProbeSignal judges a window against the thresholds; too few finished
// samples is Unknown.
func ProbeSignal(s probe.Stats, p config.Probe) steer.Signal {
	if s.Sent < p.MinSamples {
		return steer.Unknown
	}
	if s.LossRatio > p.MaxLossRatio || s.P95 > p.MaxP95RTT.D() {
		return steer.Bad
	}
	return steer.Good
}
