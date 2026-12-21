package usage

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/kr4t0n/ixp-steer/internal/haproxy"
)

func mustLoc(t *testing.T, name string) *time.Location {
	t.Helper()
	l, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestPeriodStart(t *testing.T) {
	ny := mustLoc(t, "America/New_York")
	cases := []struct {
		t    time.Time
		loc  *time.Location
		day  int
		want time.Time
	}{
		{time.Date(2030, 3, 1, 0, 0, 0, 0, time.UTC), time.UTC, 1, time.Date(2030, 3, 1, 0, 0, 0, 0, time.UTC)},
		{time.Date(2030, 2, 28, 23, 59, 59, 0, time.UTC), time.UTC, 1, time.Date(2030, 2, 1, 0, 0, 0, 0, time.UTC)},
		{time.Date(2030, 1, 14, 12, 0, 0, 0, time.UTC), time.UTC, 15, time.Date(2029, 12, 15, 0, 0, 0, 0, time.UTC)},
		{time.Date(2030, 1, 15, 0, 0, 0, 0, time.UTC), time.UTC, 15, time.Date(2030, 1, 15, 0, 0, 0, 0, time.UTC)},
		// 03:00 UTC on the 1st is still the 28th of February in New York.
		{time.Date(2030, 3, 1, 3, 0, 0, 0, time.UTC), ny, 1, time.Date(2030, 2, 1, 0, 0, 0, 0, ny)},
		{time.Date(2030, 3, 1, 6, 0, 0, 0, time.UTC), ny, 1, time.Date(2030, 3, 1, 0, 0, 0, 0, ny)},
	}
	for _, c := range cases {
		if got := PeriodStart(c.t, c.loc, c.day); !got.Equal(c.want) {
			t.Errorf("PeriodStart(%s, %s, %d) = %s, want %s", c.t, c.loc, c.day, got, c.want)
		}
	}
}

var specs = []NodeSpec{
	{Name: "node-a", Location: time.UTC, ResetDay: 1},
	{Name: "node-b", Location: time.UTC, ResetDay: 1},
}

var t0 = time.Date(2030, 1, 10, 12, 0, 0, 0, time.UTC)

// snap builds a scrape with per-backend counters for node-a and node-b.
func snap(start float64, a, b haproxy.Bytes) *haproxy.Snapshot {
	return &haproxy.Snapshot{
		StartTime: start,
		Bytes: map[haproxy.Key]haproxy.Bytes{
			{Proxy: "web", Server: "node-a"}: a,
			{Proxy: "web", Server: "node-b"}: b,
			{Proxy: "tls", Server: "node-a"}: a,
			{Proxy: "tls", Server: "other"}:  {In: 1 << 40, Out: 1 << 40},
		},
	}
}

func used(l *Ledger, name string, now time.Time) uint64 {
	u, _ := l.Used(name, now)
	return u
}

func TestFirstScrapeIsBaseline(t *testing.T) {
	l := NewLedger(specs, nil)
	l.Observe(t0, snap(100, haproxy.Bytes{In: 500, Out: 5000}, haproxy.Bytes{In: 7, Out: 7}))
	if u := used(l, "node-a", t0); u != 0 {
		t.Fatalf("first scrape counted %d bytes", u)
	}
}

func TestDeltasInPlusOut(t *testing.T) {
	l := NewLedger(specs, nil)
	l.Observe(t0, snap(100, haproxy.Bytes{In: 500, Out: 5000}, haproxy.Bytes{}))
	l.Observe(t0.Add(5*time.Second), snap(100, haproxy.Bytes{In: 600, Out: 5300}, haproxy.Bytes{In: 10, Out: 20}))
	// node-a is in two backends: (100+300) each.
	if u := used(l, "node-a", t0); u != 800 {
		t.Fatalf("node-a used %d, want 800", u)
	}
	if u := used(l, "node-b", t0); u != 30 {
		t.Fatalf("node-b used %d, want 30", u)
	}
}

func TestCounterResetAtReload(t *testing.T) {
	l := NewLedger(specs, nil)
	l.Observe(t0, snap(100, haproxy.Bytes{In: 500, Out: 5000}, haproxy.Bytes{}))
	l.Observe(t0.Add(5*time.Second), snap(100, haproxy.Bytes{In: 600, Out: 5100}, haproxy.Bytes{}))
	// A reload: new start time, counters from zero.
	l.Observe(t0.Add(10*time.Second), snap(200, haproxy.Bytes{In: 40, Out: 60}, haproxy.Bytes{}))
	l.Observe(t0.Add(15*time.Second), snap(200, haproxy.Bytes{In: 50, Out: 80}, haproxy.Bytes{}))
	// 2*(100+100) before, 2*(40+60) at the reload, 2*(10+20) after.
	if u := used(l, "node-a", t0); u != 400+200+60 {
		t.Fatalf("node-a used %d, want 660", u)
	}
}

func TestCounterWentDownWithoutReload(t *testing.T) {
	l := NewLedger(specs, nil)
	l.Observe(t0, snap(100, haproxy.Bytes{}, haproxy.Bytes{In: 1000, Out: 1000}))
	l.Observe(t0.Add(5*time.Second), snap(100, haproxy.Bytes{}, haproxy.Bytes{In: 10, Out: 5}))
	if u := used(l, "node-b", t0); u != 15 {
		t.Fatalf("node-b used %d, want 15", u)
	}
}

func TestRestartKeepsUsageAndCountsTheGap(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "usage.json")
	l := NewLedger(specs, nil)
	l.Observe(t0, snap(100, haproxy.Bytes{In: 0, Out: 0}, haproxy.Bytes{}))
	l.Observe(t0.Add(5*time.Second), snap(100, haproxy.Bytes{In: 100, Out: 100}, haproxy.Bytes{}))
	if err := Save(path, l.Snapshot()); err != nil {
		t.Fatal(err)
	}
	// Traffic after the save is seen again from the saved counters.
	st, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	l2 := NewLedger(specs, st)
	l2.Observe(t0.Add(time.Minute), snap(100, haproxy.Bytes{In: 150, Out: 150}, haproxy.Bytes{}))
	if u := used(l2, "node-a", t0); u != 2*200+2*100 {
		t.Fatalf("node-a used %d after restart, want 600", u)
	}
}

func TestRestartAfterReloadWhileDown(t *testing.T) {
	l := NewLedger(specs, nil)
	l.Observe(t0, snap(100, haproxy.Bytes{}, haproxy.Bytes{}))
	l.Observe(t0.Add(5*time.Second), snap(100, haproxy.Bytes{In: 1, Out: 1}, haproxy.Bytes{}))
	st := l.Snapshot()
	l2 := NewLedger(specs, &st)
	l2.Observe(t0.Add(time.Minute), snap(300, haproxy.Bytes{In: 5, Out: 5}, haproxy.Bytes{}))
	if u := used(l2, "node-a", t0); u != 4+20 {
		t.Fatalf("node-a used %d, want 24", u)
	}
}

func TestBillingMonthRollover(t *testing.T) {
	l := NewLedger(specs, nil)
	end := time.Date(2030, 1, 31, 23, 59, 50, 0, time.UTC)
	l.Observe(end, snap(100, haproxy.Bytes{}, haproxy.Bytes{}))
	l.Observe(end.Add(5*time.Second), snap(100, haproxy.Bytes{In: 10, Out: 10}, haproxy.Bytes{}))
	if u := used(l, "node-a", end.Add(5*time.Second)); u != 40 {
		t.Fatalf("January used %d, want 40", u)
	}
	feb := end.Add(15 * time.Second)
	l.Observe(feb, snap(100, haproxy.Bytes{In: 15, Out: 15}, haproxy.Bytes{}))
	u, ps := l.Used("node-a", feb)
	if u != 20 || !ps.Equal(time.Date(2030, 2, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("February: used %d from %s, want 20 from 2030-02-01", u, ps)
	}
	// A saved January state loaded in February starts February at zero.
	st := l.Snapshot()
	st.Nodes["node-b"] = NodeUsage{PeriodStart: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC), Bytes: 999}
	l2 := NewLedger(specs, &st)
	if u := used(l2, "node-b", feb); u != 0 {
		t.Fatalf("node-b carried %d bytes into a new period", u)
	}
}

func TestPerNodeResetDay(t *testing.T) {
	s := []NodeSpec{
		{Name: "node-a", Location: time.UTC, ResetDay: 1},
		{Name: "node-b", Location: time.UTC, ResetDay: 15},
	}
	l := NewLedger(s, nil)
	day14 := time.Date(2030, 1, 14, 23, 59, 55, 0, time.UTC)
	l.Observe(day14, snap(100, haproxy.Bytes{}, haproxy.Bytes{}))
	l.Observe(day14.Add(time.Second), snap(100, haproxy.Bytes{In: 1, Out: 1}, haproxy.Bytes{In: 1, Out: 1}))
	l.Observe(day14.Add(10*time.Second), snap(100, haproxy.Bytes{In: 2, Out: 2}, haproxy.Bytes{In: 2, Out: 2}))
	if a, b := used(l, "node-a", day14.Add(10*time.Second)), used(l, "node-b", day14.Add(10*time.Second)); a != 8 || b != 2 {
		t.Fatalf("used a=%d b=%d, want 8 and 2", a, b)
	}
}

func TestDropsUnconfiguredNodes(t *testing.T) {
	st := &State{Version: 1, Nodes: map[string]NodeUsage{"gone": {Bytes: 5}, "node-a": {Bytes: 7, PeriodStart: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)}}}
	l := NewLedger(specs, st)
	got := l.Snapshot().Nodes
	if _, ok := got["gone"]; ok || got["node-a"].Bytes != 7 {
		t.Fatalf("nodes %v", got)
	}
}

func TestSaveLoadRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	if st, err := Load(path); st != nil || err != nil {
		t.Fatalf("missing file: %v, %v", st, err)
	}
	l := NewLedger(specs, nil)
	l.Observe(t0, snap(100, haproxy.Bytes{In: 1, Out: 2}, haproxy.Bytes{In: 3, Out: 4}))
	want := l.Snapshot()
	if err := Save(path, want); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(*got, want) {
		t.Fatalf("round trip: got %+v, want %+v", *got, want)
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Fatalf("temporary files left behind: %v", entries)
	}
}

func TestLoadRejectsCorruptAndWrongVersion(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{"corrupt": "{", "version": `{"version":2}`} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(p); err == nil {
			t.Errorf("%s: loaded", name)
		}
	}
}
