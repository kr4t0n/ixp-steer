// Package steer decides, once per tick, whether HAProxy should drain each
// node and what weight each ready node gets.
//
// HAProxy keeps a state the agent set after the agent dies, and a server in
// DRAIN takes no new connections even when every other server is DOWN. So a
// node drains only while another node that stays ready is UP in HAProxy on
// every backend, and the engine never drains every node.
package steer

import (
	"math"
	"sort"
	"strconv"
	"time"
)

// Signal is one health input; Unknown never drains a node and never blocks
// its recovery.
type Signal int

const (
	Unknown Signal = iota
	Good
	Bad
)

// Action is an operator override for one node.
type Action int

const (
	Auto Action = iota
	ForceReady
	ForceDrain
)

// Reason says why a drain was wanted.
type Reason string

const (
	NoReason Reason = ""
	Override Reason = "override"
	Health   Reason = "health"
	Quota    Reason = "quota"
)

// reasonOrder is the order drains are granted in when the guards cannot
// grant them all.
var reasonOrder = map[Reason]int{Override: 0, Health: 1, Quota: 2}

type Params struct {
	OffFastDebounce  time.Duration
	DegradedDebounce time.Duration
	RecoveryHold     time.Duration
	SoftCapRatio     float64
	MinWeightPercent int
}

type NodeInput struct {
	Fast  Signal
	Probe Signal
	// HAProxyUp is true when a fresh scrape shows the node UP on every backend.
	HAProxyUp bool
	Used      uint64
	Cap       uint64
	Override  Action
}

type Decision struct {
	Drain bool
	// Weight is the percentage of the server's configured weight, for a ready node.
	Weight  int
	Healthy bool
	Want    Reason
	Blocked bool
}

// Reply is the agent-check line for d, terminated as HAProxy requires.
func (d Decision) Reply() string {
	if d.Drain {
		return "drain\n"
	}
	return ReadyReply(d.Weight)
}

// ReadyReply returns "ready <w>%\n".
func ReadyReply(w int) string {
	return "ready " + strconv.Itoa(w) + "%\n"
}

type tracker struct {
	healthy       bool
	offFastSince  time.Time
	degradedSince time.Time
	cleanSince    time.Time
}

func (t *tracker) update(now time.Time, fast, probe Signal, p Params) {
	t.offFastSince = since(t.offFastSince, now, fast == Bad)
	t.degradedSince = since(t.degradedSince, now, probe == Bad)
	clean := fast != Bad && probe != Bad
	if t.healthy {
		if held(t.offFastSince, now, p.OffFastDebounce) || held(t.degradedSince, now, p.DegradedDebounce) {
			t.healthy = false
			t.cleanSince = time.Time{}
		}
		return
	}
	t.cleanSince = since(t.cleanSince, now, clean)
	if held(t.cleanSince, now, p.RecoveryHold) {
		t.healthy = true
	}
}

// since keeps the start of a condition that holds, and clears it otherwise.
func since(start, now time.Time, holds bool) time.Time {
	switch {
	case !holds:
		return time.Time{}
	case start.IsZero():
		return now
	}
	return start
}

func held(start, now time.Time, d time.Duration) bool {
	return !start.IsZero() && now.Sub(start) >= d
}

type Engine struct {
	p       Params
	started time.Time
	grace   time.Duration
	trk     []tracker
}

// New returns an engine for n nodes that starts at start. Every node starts
// healthy, and until the longer debounce has passed only overrides drain.
func New(p Params, n int, start time.Time) *Engine {
	e := &Engine{p: p, started: start, grace: max(p.OffFastDebounce, p.DegradedDebounce), trk: make([]tracker, n)}
	for i := range e.trk {
		e.trk[i].healthy = true
	}
	return e
}

// Starting reports whether now is inside the start-up grace.
func (e *Engine) Starting(now time.Time) bool { return now.Sub(e.started) < e.grace }

// Step folds in one tick of inputs, in node order, and decides every node.
func (e *Engine) Step(now time.Time, in []NodeInput) []Decision {
	starting := e.Starting(now)
	out := make([]Decision, len(in))
	for i := range in {
		e.trk[i].update(now, in[i].Fast, in[i].Probe, e.p)
		out[i].Healthy = e.trk[i].healthy
	}

	weights := Weights(in, e.p.SoftCapRatio, e.p.MinWeightPercent)
	var cands []int
	for i, n := range in {
		out[i].Weight = weights[i]
		if starting {
			out[i].Weight = 100
		}
		switch {
		case n.Override == ForceDrain:
			out[i].Want = Override
		case n.Override == ForceReady || starting:
		case !out[i].Healthy:
			out[i].Want = Health
		case overSoftCap(n, e.p.SoftCapRatio):
			out[i].Want = Quota
		}
		if out[i].Want != NoReason {
			cands = append(cands, i)
		}
	}
	sort.SliceStable(cands, func(a, b int) bool {
		return reasonOrder[out[cands[a]].Want] < reasonOrder[out[cands[b]].Want]
	})
	for _, i := range cands {
		if e.peerTakes(i, out[i].Want, in, out) {
			out[i].Drain = true
		} else {
			out[i].Blocked = true
		}
	}
	return out
}

// peerTakes reports whether another node can take i's traffic: it stays
// ready and is UP in HAProxy; for an automatic drain it is also healthy, and
// for a quota drain it is still under its own soft cap.
func (e *Engine) peerTakes(i int, why Reason, in []NodeInput, out []Decision) bool {
	for j := range in {
		if j == i || out[j].Drain || !in[j].HAProxyUp {
			continue
		}
		if why != Override && !out[j].Healthy {
			continue
		}
		if why == Quota && overSoftCap(in[j], e.p.SoftCapRatio) {
			continue
		}
		return true
	}
	return false
}

func overSoftCap(n NodeInput, ratio float64) bool {
	return float64(n.Used) >= ratio*float64(n.Cap)
}

// Weights splits traffic in proportion to each node's bytes left before its
// soft cap. With nothing used yet that is the ratio of the caps, and a node
// that ran ahead of its share gets less until the others catch up. When every
// node is past its soft cap the split uses the bytes left before the caps, and
// past every cap the caps themselves. The largest share gets 100%, and none
// gets less than minPct, since 0% would drain the server.
func Weights(in []NodeInput, softRatio float64, minPct int) []int {
	left := func(limit func(NodeInput) float64) []float64 {
		s := make([]float64, len(in))
		for i, n := range in {
			s[i] = math.Max(limit(n)-float64(n.Used), 0)
		}
		return s
	}
	shares := left(func(n NodeInput) float64 { return softRatio * float64(n.Cap) })
	if maxOf(shares) == 0 {
		shares = left(func(n NodeInput) float64 { return float64(n.Cap) })
	}
	if maxOf(shares) == 0 {
		for i, n := range in {
			shares[i] = float64(n.Cap)
		}
	}
	top := maxOf(shares)
	w := make([]int, len(in))
	for i, s := range shares {
		pct := 100
		if top > 0 {
			pct = int(math.Round(100 * s / top))
		}
		w[i] = min(max(pct, minPct), 100)
	}
	return w
}

func maxOf(s []float64) float64 {
	m := 0.0
	for _, v := range s {
		m = math.Max(m, v)
	}
	return m
}
