package steer

import (
	"reflect"
	"testing"
	"time"
)

var params = Params{
	OffFastDebounce:  10 * time.Second,
	DegradedDebounce: 30 * time.Second,
	RecoveryHold:     180 * time.Second,
	SoftCapRatio:     0.9,
	MinWeightPercent: 10,
	AgentInter:       3 * time.Second,
}

var t0 = time.Date(2030, 1, 10, 12, 0, 0, 0, time.UTC)

const (
	capA = 2_000_000_000_000
	capB = 500_000_000_000
)

// healthy returns a node that is UP, on its fast endpoint and clean.
func healthy() NodeInput {
	return NodeInput{Fast: Good, Probe: Good, HAProxyUp: true, Cap: capA}
}

// run steps e every second from `from` for d, with in held, and returns the
// last decision.
func run(e *Engine, from time.Time, d time.Duration, in []NodeInput) ([]Decision, time.Time) {
	var out []Decision
	t := from
	for ; !t.After(from.Add(d)); t = t.Add(time.Second) {
		out = e.Step(t, t, in)
	}
	return out, t.Add(-time.Second)
}

// pastStart returns an engine whose start-up grace is over, with both nodes healthy.
func pastStart(t *testing.T) (*Engine, time.Time) {
	t.Helper()
	e := New(params, 2, t0)
	_, now := run(e, t0, 31*time.Second, []NodeInput{healthy(), healthy()})
	if e.Starting(now) {
		t.Fatal("still starting")
	}
	return e, now
}

func TestStartIsFailOpen(t *testing.T) {
	e := New(params, 2, t0)
	a := healthy()
	a.Fast = Bad
	a.Used = capA // past its soft cap
	out, _ := run(e, t0, 29*time.Second, []NodeInput{a, healthy()})
	for i, d := range out {
		if d.Drain || d.Weight != 100 || d.Reply() != "ready 100%\n" {
			t.Errorf("node %d during start-up: %+v, reply %q", i, d, d.Reply())
		}
	}
}

func TestOverrideDrainsDuringStart(t *testing.T) {
	e := New(params, 2, t0)
	a := healthy()
	a.Override = ForceDrain
	// Start counts as a release of every node: the peer counts only on a
	// scrape more than agent-inter later.
	out := e.Step(t0.Add(3*time.Second), t0.Add(3*time.Second), []NodeInput{a, healthy()})
	if out[0].Drain || !out[0].Blocked {
		t.Fatalf("drained on a scrape agent-inter after start: %+v", out[0])
	}
	out = e.Step(t0.Add(4*time.Second), t0.Add(4*time.Second), []NodeInput{a, healthy()})
	if !out[0].Drain || out[0].Want != Override || out[1].Drain || !e.Starting(t0.Add(4*time.Second)) {
		t.Fatalf("got %+v", out)
	}
}

func TestOffFastDebounce(t *testing.T) {
	e, now := pastStart(t)
	a := healthy()
	a.Fast = Bad
	out, now := run(e, now.Add(time.Second), 9*time.Second, []NodeInput{a, healthy()})
	if out[0].Drain {
		t.Fatal("drained before the 10 s debounce")
	}
	out = e.Step(now.Add(time.Second), now.Add(time.Second), []NodeInput{a, healthy()})
	if !out[0].Drain || out[0].Want != Health || out[0].Reply() != "drain\n" {
		t.Fatalf("not drained after the debounce: %+v", out[0])
	}
}

func TestBriefOffFastResetsDebounce(t *testing.T) {
	e, now := pastStart(t)
	a := healthy()
	a.Fast = Bad
	_, now = run(e, now.Add(time.Second), 8*time.Second, []NodeInput{a, healthy()})
	e.Step(now.Add(time.Second), now.Add(time.Second), []NodeInput{healthy(), healthy()})
	out, _ := run(e, now.Add(2*time.Second), 8*time.Second, []NodeInput{a, healthy()})
	if out[0].Drain {
		t.Fatal("two short spells off the fast endpoint added up to a drain")
	}
}

func TestDegradedDebounce(t *testing.T) {
	e, now := pastStart(t)
	a := healthy()
	a.Probe = Bad
	out, now := run(e, now.Add(time.Second), 29*time.Second, []NodeInput{a, healthy()})
	if out[0].Drain {
		t.Fatal("drained before the 30 s debounce")
	}
	out = e.Step(now.Add(time.Second), now.Add(time.Second), []NodeInput{a, healthy()})
	if !out[0].Drain || out[0].Want != Health {
		t.Fatalf("not drained after the debounce: %+v", out[0])
	}
}

func TestUnknownSignalsNeverDrain(t *testing.T) {
	e, now := pastStart(t)
	a := healthy()
	a.Fast, a.Probe = Unknown, Unknown
	out, _ := run(e, now.Add(time.Second), 10*time.Minute, []NodeInput{a, healthy()})
	if out[0].Drain || !out[0].Healthy {
		t.Fatalf("unknown signals drained: %+v", out[0])
	}
}

func TestRecoveryHysteresis(t *testing.T) {
	e, now := pastStart(t)
	a := healthy()
	a.Fast = Bad
	_, now = run(e, now.Add(time.Second), 10*time.Second, []NodeInput{a, healthy()})

	out, now := run(e, now.Add(time.Second), 179*time.Second, []NodeInput{healthy(), healthy()})
	if !out[0].Drain {
		t.Fatal("released before 180 s clean")
	}
	// One bad second restarts the hold.
	e.Step(now.Add(time.Second), now.Add(time.Second), []NodeInput{a, healthy()})
	out, now = run(e, now.Add(2*time.Second), 179*time.Second, []NodeInput{healthy(), healthy()})
	if !out[0].Drain {
		t.Fatal("a bad second during recovery did not restart the hold")
	}
	out = e.Step(now.Add(time.Second), now.Add(time.Second), []NodeInput{healthy(), healthy()})
	if out[0].Drain || !out[0].Healthy {
		t.Fatalf("not released after 180 s clean: %+v", out[0])
	}
}

func TestNeverDrainBoth(t *testing.T) {
	e, now := pastStart(t)
	a, b := healthy(), healthy()
	a.Fast, b.Fast = Bad, Bad
	out, _ := run(e, now.Add(time.Second), 5*time.Minute, []NodeInput{a, b})
	for i, d := range out {
		if d.Drain || !d.Blocked || d.Want != Health {
			t.Errorf("node %d with both off their fast endpoints: %+v", i, d)
		}
	}
}

func TestPeerDownReleasesDrain(t *testing.T) {
	e, now := pastStart(t)
	a := healthy()
	a.Fast = Bad
	out, now := run(e, now.Add(time.Second), 10*time.Second, []NodeInput{a, healthy()})
	if !out[0].Drain {
		t.Fatal("setup: not drained")
	}
	b := healthy()
	b.HAProxyUp = false
	out = e.Step(now.Add(time.Second), now.Add(time.Second), []NodeInput{a, b})
	if out[0].Drain || !out[0].Blocked || out[0].Reply() != "ready 100%\n" {
		t.Fatalf("drain kept while the peer is down: %+v %q", out[0], out[0].Reply())
	}
	out = e.Step(now.Add(2*time.Second), now.Add(2*time.Second), []NodeInput{a, healthy()})
	if !out[0].Drain {
		t.Fatal("drain not restored once the peer is back")
	}
}

func TestPeerUnhealthyBlocksHealthDrain(t *testing.T) {
	e, now := pastStart(t)
	a, b := healthy(), healthy()
	a.Fast = Bad
	b.Probe = Bad
	_, now = run(e, now.Add(time.Second), 31*time.Second, []NodeInput{a, b})
	out := e.Step(now.Add(time.Second), now.Add(time.Second), []NodeInput{a, b})
	if out[0].Drain || out[1].Drain {
		t.Fatalf("drained while the peer is unhealthy: %+v", out)
	}
}

func TestOverride(t *testing.T) {
	e, now := pastStart(t)

	a := healthy()
	a.Override = ForceDrain
	out := e.Step(now.Add(time.Second), now.Add(time.Second), []NodeInput{a, healthy()})
	if !out[0].Drain || out[0].Want != Override {
		t.Fatalf("override drain: %+v", out[0])
	}

	// An override drain needs the peer UP, not healthy.
	b := healthy()
	b.Fast = Bad
	out, now = run(e, now.Add(2*time.Second), 11*time.Second, []NodeInput{a, b})
	if !out[0].Drain || out[1].Drain {
		t.Fatalf("override drain with an unhealthy but UP peer: %+v", out)
	}

	b = healthy()
	b.HAProxyUp = false
	out = e.Step(now.Add(time.Second), now.Add(time.Second), []NodeInput{a, b})
	if out[0].Drain || !out[0].Blocked {
		t.Fatalf("override drained with the peer down: %+v", out[0])
	}

	// Both forced: the first in node order drains, the other is refused.
	b = healthy()
	b.Override = ForceDrain
	out = e.Step(now.Add(2*time.Second), now.Add(2*time.Second), []NodeInput{a, b})
	if !out[0].Drain || out[1].Drain || !out[1].Blocked {
		t.Fatalf("override drain on both: %+v", out)
	}

	// ForceReady keeps an unhealthy node ready.
	c := healthy()
	c.Fast, c.Override = Bad, ForceReady
	out, _ = run(e, now.Add(3*time.Second), time.Minute, []NodeInput{c, healthy()})
	if out[0].Drain || out[0].Want != NoReason || out[0].Healthy {
		t.Fatalf("override ready: %+v", out[0])
	}
}

func TestHealthDrainBeatsQuotaDrain(t *testing.T) {
	e, now := pastStart(t)
	a, b := healthy(), healthy()
	a.Used = capA // past soft cap
	b.Fast = Bad
	out, now := run(e, now.Add(time.Second), 9*time.Second, []NodeInput{a, b})
	if !out[0].Drain || out[0].Want != Quota {
		t.Fatalf("A not on its quota drain while B is healthy: %+v", out)
	}
	// B turns unhealthy: A is released, and B waits for a scrape that shows it.
	out, now = run(e, now.Add(time.Second), 3*time.Second, []NodeInput{a, b})
	if out[0].Drain || out[1].Drain || !out[1].Blocked {
		t.Fatalf("drains swapped before HAProxy applied A's release: %+v", out)
	}
	out = e.Step(now.Add(time.Second), now.Add(time.Second), []NodeInput{a, b})
	if out[0].Drain || out[0].Want != Quota || !out[0].Blocked || !out[1].Drain {
		t.Fatalf("got %+v", out)
	}
}

// stepSwap sets up A on a quota drain granted on a fresh scrape at the
// returned time, and B wanting a drain, by health or by override.
func stepSwap(t *testing.T, byOverride bool) (*Engine, []NodeInput, time.Time) {
	t.Helper()
	e, now := pastStart(t)
	a, b := healthy(), healthy()
	b.Cap = capB
	if !byOverride {
		b.Probe = Bad
		_, now = run(e, now.Add(time.Second), 28*time.Second, []NodeInput{a, b})
	}
	a.Used = capA
	now = now.Add(time.Second)
	out := e.Step(now, now, []NodeInput{a, b})
	if !out[0].Drain || out[1].Drain {
		t.Fatalf("setup: %+v", out)
	}
	if byOverride {
		b.Override = ForceDrain
	}
	return e, []NodeInput{a, b}, now
}

// A node drained on the last tick still reads UP on a scrape older than its
// release, and both servers would sit in DRAIN until the next agent check.
func TestNoSwapOnStaleScrape(t *testing.T) {
	for _, byOverride := range []bool{false, true} {
		e, in, scrape := stepSwap(t, byOverride)
		now := scrape.Add(time.Second)
		out := e.Step(now, scrape, in)
		if out[1].Drain || out[0].Drain {
			t.Fatalf("override %v: B drained on the scrape that still shows A UP: %+v", byOverride, out)
		}
		released := now
		out = e.Step(released.Add(3*time.Second), released.Add(3*time.Second), in)
		if out[1].Drain {
			t.Fatalf("override %v: B drained on a scrape only agent-inter after A's release", byOverride)
		}
		out = e.Step(released.Add(4*time.Second), released.Add(3500*time.Millisecond), in)
		if !out[1].Drain || out[0].Drain {
			t.Fatalf("override %v: B not drained once a later scrape shows A UP: %+v", byOverride, out)
		}
	}
}

func TestSoftCapDrainAndRelease(t *testing.T) {
	e, now := pastStart(t)
	a, b := healthy(), healthy()
	b.Cap = capB
	a.Used = 1_800_000_000_000 // exactly 90%
	b.Used = 100_000_000_000
	out := e.Step(now.Add(time.Second), now.Add(time.Second), []NodeInput{a, b})
	if !out[0].Drain || out[0].Want != Quota || out[1].Drain {
		t.Fatalf("soft-cap drain: %+v", out)
	}

	// The peer reaches its own soft cap: no headroom left, release.
	b.Used = 450_000_000_000
	out = e.Step(now.Add(2*time.Second), now.Add(2*time.Second), []NodeInput{a, b})
	if out[0].Drain || out[1].Drain || !out[0].Blocked {
		t.Fatalf("drain kept with no peer headroom: %+v", out)
	}

	// The peer down: never a quota drain.
	b.Used = 0
	b.HAProxyUp = false
	out = e.Step(now.Add(3*time.Second), now.Add(3*time.Second), []NodeInput{a, b})
	if out[0].Drain {
		t.Fatalf("quota drain with the peer down: %+v", out[0])
	}

	// A new billing period zeroes usage: released.
	b.HAProxyUp = true
	a.Used = 0
	out = e.Step(now.Add(4*time.Second), now.Add(4*time.Second), []NodeInput{a, b})
	if out[0].Drain || out[0].Want != NoReason {
		t.Fatalf("still draining after the period rolled over: %+v", out[0])
	}
}

func TestWeights(t *testing.T) {
	n := func(used, cap uint64) NodeInput { return NodeInput{Used: used, Cap: cap} }
	cases := []struct {
		name string
		in   []NodeInput
		want []int
	}{
		{"nothing used: the cap ratio", []NodeInput{n(0, 1000), n(0, 400)}, []int{100, 40}},
		{"equal shares used: still the cap ratio", []NodeInput{n(450, 1000), n(180, 400)}, []int{100, 40}},
		{"first ran ahead: second gets more", []NodeInput{n(600, 1000), n(40, 400)}, []int{94, 100}},
		{"one past soft cap: floor, never 0", []NodeInput{n(950, 1000), n(40, 400)}, []int{10, 100}},
		{"both past soft cap: bytes left to the caps", []NodeInput{n(950, 1000), n(380, 400)}, []int{100, 40}},
		{"both past their caps: the cap ratio", []NodeInput{n(1200, 1000), n(500, 400)}, []int{100, 40}},
	}
	for _, c := range cases {
		got := Weights(c.in, 0.9, 10)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestReadyWeightInReply(t *testing.T) {
	e, now := pastStart(t)
	a, b := healthy(), healthy()
	b.Cap = capB
	out := e.Step(now.Add(time.Second), now.Add(time.Second), []NodeInput{a, b})
	if got := out[0].Reply() + out[1].Reply(); got != "ready 100%\nready 25%\n" {
		t.Fatalf("replies %q", got)
	}
}
