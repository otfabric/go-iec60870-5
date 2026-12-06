// SPDX-License-Identifier: MIT

package callback

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/internal/lane"
	"github.com/otfabric/go-iec60870-5/internal/logx"
)

// Running counts the callbacks of one station that are in progress, for
// Shutdown to report the ones it stops waiting for. The zero value is ready
// to use; it must not be copied.
type Running struct {
	n atomic.Int64
	// mu guards in: the goroutines inside a callback that Counted wraps,
	// which runs on a goroutine of another package (the link's).
	mu sync.Mutex
	in map[uint64]int

	// abandoned is set by the first Shutdown or Close that stopped waiting
	// for callbacks: the close it gave up on and how it counts them.
	abandoned atomic.Pointer[abandonment]
	total     atomic.Uint64

	// lanes are the station's observation lanes, which no close waits
	// for; left are the calls running on them when the close completed.
	// lanes and has are guarded by lmu: AddLanes adds to them while the
	// station runs; has holds the lanes of lanes, so that adding one is
	// O(1).
	lmu       sync.Mutex
	lanes     []*lane.Lane
	has       map[*lane.Lane]struct{}
	left      atomic.Pointer[[]laneCall]
	laneTotal atomic.Uint64
}

// laneCall is a call running on a lane: the lane and its Current.
type laneCall struct {
	l  *lane.Lane
	id uint64
}

// abandonment is a close that stopped waiting for callbacks.
type abandonment struct {
	done  <-chan struct{}
	count func() int
}

// Call is [Call], counted while f runs; a nil r counts nothing.
func (r *Running) Call(log *logx.Logger, name string, f func()) error {
	if r == nil {
		return Call(log, name, f)
	}
	r.n.Add(1)
	defer r.n.Add(-1)
	return Call(log, name, f)
}

// Run runs f, counted while it runs, without the containment of [Call]:
// for a caller that recovers on its own.
func (r *Running) Run(f func()) {
	r.n.Add(1)
	defer r.n.Add(-1)
	f()
}

// Aside runs f, the station's own work that calls application code at the
// close (the transport's Close), on the caller's goroutine, which Inside
// reports as the station's while f runs: Close from it returns at once.
// It is not counted as a callback.
func (r *Running) Aside(f func()) {
	defer r.leave(r.enter())
	f()
}

// Count returns how many callbacks are in progress.
func (r *Running) Count() int { return int(r.n.Load()) }

// Inside reports whether the caller runs a callback that Counted wraps.
func (r *Running) Inside() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.in) == 0 {
		return false
	}
	return r.in[Goroutine()] > 0
}

// enter and leave record the goroutine of a callback that Counted wraps.
func (r *Running) enter() uint64 {
	id := Goroutine()
	r.mu.Lock()
	if r.in == nil {
		r.in = map[uint64]int{}
	}
	r.in[id]++
	r.mu.Unlock()
	return id
}

func (r *Running) leave(id uint64) {
	r.mu.Lock()
	if r.in[id]--; r.in[id] == 0 {
		delete(r.in, id)
	}
	r.mu.Unlock()
}

// Stop says how a station closes, for [Running.Shutdown].
type Stop struct {
	// Inside is whether the caller is one of the station's callbacks, or
	// runs the end of its close, from which Close returns at once.
	Inside bool
	// Close is the station's Close, called from inside.
	Close func() error
	// Begin starts the close of the station without waiting for anything;
	// the close completes on the station's last goroutine, or on one Begin
	// starts for it.
	Begin func()
	// Done is closed when the close is complete.
	Done <-chan struct{}
	// Err is what Shutdown returns once Done is closed: the error of the
	// close (the transport's); nil for none.
	Err func() error
	// Count is the number of callbacks to report; nil for the Running's.
	Count func() int
	// Drain is the longest Shutdown waits whatever its context, and Close
	// with it; zero or negative is [iec60870.DefaultDrainTimeout].
	Drain time.Duration
}

// DrainTimeout returns d, or [iec60870.DefaultDrainTimeout] for zero or
// negative.
func DrainTimeout(d time.Duration) time.Duration {
	if d <= 0 {
		return iec60870.DefaultDrainTimeout
	}
	return d
}

// Shutdown is Shutdown of the station that owns r. From one of its
// callbacks, also one that the end of the close calls (the state handler
// told the station is closed), it is s.Close, which returns at once there.
// Otherwise it calls s.Begin and waits for s.Done, at most s.Drain: it
// returns s.Err; when ctx ends or the drain bound passes first it returns
// an [iec60870.ShutdownError] with the number of callbacks running then,
// logged at Warn and counted as abandoned (see [Running.Abandoned]), and
// the close completes on the station's goroutine that ends last. No
// goroutine waits for it.
func (r *Running) Shutdown(ctx context.Context, log *logx.Logger, s Stop) error {
	if s.Inside {
		return s.Close()
	}
	ctx, cancel := context.WithTimeout(ctx, DrainTimeout(s.Drain))
	defer cancel()
	s.Begin()
	result := func() error {
		if s.Err == nil {
			return nil
		}
		return s.Err()
	}
	select {
	case <-s.Done: // completed already: what it returned, whatever ctx
		return result()
	default:
	}
	select {
	case <-s.Done:
		return result()
	case <-ctx.Done():
	}
	count := s.Count
	if count == nil {
		count = r.Count
	}
	n := count()
	if r.abandoned.CompareAndSwap(nil, &abandonment{done: s.Done, count: count}) {
		r.total.Add(uint64(n))
	}
	log.Warn("shutdown stopped waiting for callbacks", "running", n, "error", ctx.Err())
	return &iec60870.ShutdownError{Running: n, Err: ctx.Err()}
}

// Abandoned returns how many callbacks a Shutdown or Close that stopped
// waiting for them left running and are still running: zero once the
// close has completed.
func (r *Running) Abandoned() int {
	return r.abandonedCallbacks() + r.leftOnLanes()
}

func (r *Running) abandonedCallbacks() int {
	a := r.abandoned.Load()
	if a == nil {
		return 0
	}
	select {
	case <-a.done:
		return 0
	default:
		return a.count()
	}
}

// AbandonedTotal returns how many callbacks were running when a Shutdown
// or Close first stopped waiting for them, and how many calls were running
// on the station's lanes when its close completed (see [Running.Lanes]).
func (r *Running) AbandonedTotal() uint64 { return r.total.Load() + r.laneTotal.Load() }

// LanesLeft returns the part of Abandoned and of AbandonedTotal that is
// calls on the station's lanes, for a group that adds up its members'.
func (r *Running) LanesLeft() (now int, total uint64) {
	return r.leftOnLanes(), r.laneTotal.Load()
}

// Lanes makes the calls on ls (the Logger's, Metrics') accounted at the
// close of the station: tail runs [Running.LeaveLanes] when the close
// completes. No close waits for a lane. Nil lanes are skipped; call it
// before the station starts.
func (r *Running) Lanes(tail interface{ After(func()) }, ls ...*lane.Lane) {
	r.AddLanes(ls...)
	tail.After(r.LeaveLanes)
}

// AddLanes adds lanes to those of [Running.Lanes] while the station runs:
// the lanes of the security events of an association the station keeps.
// A lane it has already is not added again, in O(1); nil lanes are
// skipped.
// One added after the close completed is not accounted.
func (r *Running) AddLanes(ls ...*lane.Lane) {
	r.lmu.Lock()
	defer r.lmu.Unlock()
	for _, l := range ls {
		if _, ok := r.has[l]; l == nil || ok {
			continue
		}
		if r.has == nil {
			r.has = map[*lane.Lane]struct{}{}
		}
		r.has[l] = struct{}{}
		r.lanes = append(r.lanes, l)
	}
}

// LaneList returns the station's lanes, for a group that flushes its
// members'.
func (r *Running) LaneList() []*lane.Lane {
	r.lmu.Lock()
	defer r.lmu.Unlock()
	return slices.Clone(r.lanes)
}

// FlushLanes returns nil once what was queued on the station's lanes
// before the call has run or been dropped, or ctx.Err() (see
// lane.WaitAll). No goroutine of the library calls it.
func (r *Running) FlushLanes(ctx context.Context) error { return lane.WaitAll(ctx, r.LaneList()...) }

// LeaveLanes records the calls running on the station's lanes, once: each
// is counted in AbandonedTotal, and in Abandoned until it returns.
func (r *Running) LeaveLanes() {
	var left []laneCall
	for _, l := range r.LaneList() {
		if id := l.Current(); id != 0 {
			left = append(left, laneCall{l, id})
		}
	}
	if r.left.CompareAndSwap(nil, &left) {
		r.laneTotal.Add(uint64(len(left)))
	}
}

// leftOnLanes returns how many of the calls LeaveLanes recorded still run.
func (r *Running) leftOnLanes() int {
	p := r.left.Load()
	if p == nil {
		return 0
	}
	n := 0
	for _, c := range *p {
		if c.l.Current() == c.id {
			n++
		}
	}
	return n
}

// Counted returns f counted by r while it runs, for a callback that
// another package calls on its own goroutine (the link's OnFrame and
// OnDiscard): r reports that goroutine as inside (see [Running.Inside])
// while f runs. A nil f stays nil.
func Counted[A, B any](r *Running, f func(A, B)) func(A, B) {
	if f == nil {
		return nil
	}
	return func(a A, b B) {
		r.n.Add(1)
		defer r.n.Add(-1)
		defer r.leave(r.enter())
		f(a, b)
	}
}

// CountedFunc is [Counted] for a callback without arguments (the link's
// OnStopped).
func CountedFunc(r *Running, f func()) func() {
	if f == nil {
		return nil
	}
	return func() {
		r.n.Add(1)
		defer r.n.Add(-1)
		defer r.leave(r.enter())
		f()
	}
}
