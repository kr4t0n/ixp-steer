// Package usage keeps each node's billed bytes (in + out) for its current
// billing period, across HAProxy reloads and daemon restarts.
package usage

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/kr4t0n/ixp-steer/internal/haproxy"
)

const stateVersion = 1

// PeriodStart returns the start of the billing period that holds t: midnight
// of resetDay (1-28) in loc, in this month or the one before.
func PeriodStart(t time.Time, loc *time.Location, resetDay int) time.Time {
	lt := t.In(loc)
	start := time.Date(lt.Year(), lt.Month(), resetDay, 0, 0, 0, 0, loc)
	if lt.Before(start) {
		start = start.AddDate(0, -1, 0)
	}
	return start
}

type Counter struct {
	In  uint64 `json:"in"`
	Out uint64 `json:"out"`
}

type NodeUsage struct {
	PeriodStart time.Time `json:"period_start"`
	Bytes       uint64    `json:"bytes"`
}

// State is what the state file holds. Counters and node totals are always
// saved together, so a restart can add exactly the traffic it missed.
type State struct {
	Version int `json:"version"`
	// HAProxyStartTime is the process start time the counters belong to.
	HAProxyStartTime float64              `json:"haproxy_start_time"`
	Counters         map[string]Counter   `json:"counters"`
	Nodes            map[string]NodeUsage `json:"nodes"`
}

// NodeSpec is what the ledger needs to know about one node.
type NodeSpec struct {
	Name     string
	Location *time.Location
	ResetDay int
}

type Ledger struct {
	specs []NodeSpec
	st    State
}

// NewLedger starts from st, or from nothing when st is nil. Nodes no longer
// configured are dropped.
func NewLedger(specs []NodeSpec, st *State) *Ledger {
	l := &Ledger{specs: specs}
	if st != nil {
		l.st = *st
	}
	l.st.Version = stateVersion
	if l.st.Counters == nil {
		l.st.Counters = map[string]Counter{}
	}
	nodes := map[string]NodeUsage{}
	for _, s := range specs {
		if u, ok := l.st.Nodes[s.Name]; ok {
			nodes[s.Name] = u
		}
	}
	l.st.Nodes = nodes
	return l
}

func counterKey(proxy, server string) string { return proxy + "/" + server }

// Observe adds the traffic since the previous scrape to each node's period.
//
// Counters are compared with the previous scrape of the same HAProxy process.
// A new process start time (a reload or restart) or a counter that went down
// means the counter restarted from zero, so its whole value is new traffic.
// The very first scrape, with no state file, only sets the baseline.
func (l *Ledger) Observe(now time.Time, snap *haproxy.Snapshot) {
	l.roll(now)
	first := l.st.HAProxyStartTime == 0 && len(l.st.Counters) == 0
	restarted := !first && snap.StartTime != l.st.HAProxyStartTime
	if restarted {
		l.st.Counters = map[string]Counter{}
	}
	for _, s := range l.specs {
		var add uint64
		for proxy, b := range snap.ServerBytes(s.Name) {
			k := counterKey(proxy, s.Name)
			cur := Counter{In: b.In, Out: b.Out}
			prev, seen := l.st.Counters[k]
			switch {
			case first:
			case !seen || cur.In < prev.In || cur.Out < prev.Out:
				add += cur.In + cur.Out
			default:
				add += (cur.In - prev.In) + (cur.Out - prev.Out)
			}
			l.st.Counters[k] = cur
		}
		u := l.st.Nodes[s.Name]
		u.Bytes += add
		l.st.Nodes[s.Name] = u
	}
	l.st.HAProxyStartTime = snap.StartTime
}

// roll starts a new period, at zero bytes, for every node whose period ended.
func (l *Ledger) roll(now time.Time) {
	for _, s := range l.specs {
		ps := PeriodStart(now, s.Location, s.ResetDay)
		u := l.st.Nodes[s.Name]
		if !u.PeriodStart.Equal(ps) {
			l.st.Nodes[s.Name] = NodeUsage{PeriodStart: ps}
		}
	}
}

// Used returns name's bytes in the period that holds now.
func (l *Ledger) Used(name string, now time.Time) (uint64, time.Time) {
	l.roll(now)
	u := l.st.Nodes[name]
	return u.Bytes, u.PeriodStart
}

// Snapshot returns a deep copy of the state for saving.
func (l *Ledger) Snapshot() State {
	st := l.st
	st.Counters = make(map[string]Counter, len(l.st.Counters))
	for k, v := range l.st.Counters {
		st.Counters[k] = v
	}
	st.Nodes = make(map[string]NodeUsage, len(l.st.Nodes))
	for k, v := range l.st.Nodes {
		st.Nodes[k] = v
	}
	return st
}

// Load reads the state file. A missing file is no error and returns nil.
func Load(path string) (*State, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var st State
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, fmt.Errorf("state %s: %w", path, err)
	}
	if st.Version != stateVersion {
		return nil, fmt.Errorf("state %s: version %d, want %d", path, st.Version, stateVersion)
	}
	return &st, nil
}

// Save writes st to path atomically: a temporary file in the same directory,
// fsync, rename, then fsync of the directory.
func Save(path string, st State) error {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(path, append(b, '\n'), 0o644)
}

// WriteFileAtomic replaces path with data so readers see the old or the new
// file, never a partial one.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(perm); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
