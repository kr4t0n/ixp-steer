// Package probe sends ICMP echo requests to each node's tailnet address and
// keeps a rolling window of loss and round-trip times.
package probe

import (
	"slices"
	"sync"
	"time"
)

type sample struct {
	sent    time.Time
	rtt     time.Duration
	replied bool
	done    bool
}

// Stats summarise the finished samples in a window.
type Stats struct {
	Sent      int // finished samples: replied or timed out
	Lost      int
	LossRatio float64
	// P95 is the nearest-rank 95th percentile of the replies' RTTs, zero
	// when no reply came back.
	P95 time.Duration
}

// Window holds one target's samples for the last Span.
type Window struct {
	mu      sync.Mutex
	span    time.Duration
	timeout time.Duration
	samples []sample
}

func NewWindow(span, timeout time.Duration) *Window {
	return &Window{span: span, timeout: timeout}
}

// Sent records a request sent at t.
func (w *Window) Sent(t time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.samples = append(w.samples, sample{sent: t})
}

// Reply records the reply to the request sent at sent. A reply after the
// timeout, or to a request no longer in the window, is ignored.
func (w *Window) Reply(sent, at time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	rtt := at.Sub(sent)
	if rtt > w.timeout {
		return
	}
	for i := len(w.samples) - 1; i >= 0; i-- {
		s := &w.samples[i]
		if s.sent.Equal(sent) {
			if !s.done {
				s.rtt, s.replied, s.done = rtt, true, true
			}
			return
		}
	}
}

// Stats expires samples older than the span, marks unanswered requests older
// than the timeout as lost, and summarises what has finished.
func (w *Window) Stats(now time.Time) Stats {
	w.mu.Lock()
	defer w.mu.Unlock()
	cut := now.Add(-w.span)
	i := 0
	for i < len(w.samples) && w.samples[i].sent.Before(cut) {
		i++
	}
	w.samples = w.samples[i:]

	var st Stats
	var rtts []time.Duration
	for j := range w.samples {
		s := &w.samples[j]
		if !s.done && now.Sub(s.sent) > w.timeout {
			s.done = true
		}
		if !s.done {
			continue
		}
		st.Sent++
		if s.replied {
			rtts = append(rtts, s.rtt)
		} else {
			st.Lost++
		}
	}
	if st.Sent > 0 {
		st.LossRatio = float64(st.Lost) / float64(st.Sent)
	}
	if len(rtts) > 0 {
		slices.Sort(rtts)
		// Nearest rank: the ceil(0.95*n)-th smallest value.
		rank := (95*len(rtts) + 99) / 100
		st.P95 = rtts[rank-1]
	}
	return st
}
