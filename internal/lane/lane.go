// SPDX-License-Identifier: MIT

// Package lane runs observational application code (the Logger, Metrics,
// sec.Config.OnEvent) on a goroutine of its own, so that no goroutine that runs the protocol,
// or that other work waits for, calls it (ADR-0021 of otfabric/engineering,
// Decision 4: logging and metrics drop and count on overflow).
//
// A Lane is a bounded FIFO of functions with one goroutine that runs while
// functions are queued and ends when the lane is empty. A full lane drops
// the function, counted; a function that panics is dropped, counted; one
// that ends its goroutine (runtime.Goexit) is dropped, counted, and the
// goroutine is started again for what is still queued. Nothing waits for
// the lane: Close of a station does not, and a function still queued when
// it closes runs afterwards. A function still running when the close
// completes is accounted as an abandoned callback of the station (see
// callback.Running.Lanes). An application that needs what was queued may
// wait for it with Wait, bounded by its context; no goroutine of the
// library calls Wait.
package lane

import (
	"context"
	"errors"
	"reflect"
	"runtime"
	"sync"
	"sync/atomic"
)

// ErrWaitFromLane is returned by Wait called from a function that a lane
// runs: the wait would hold that lane, and a wait for its own lane would
// never end. The root package sets it to iec60870.ErrFlushFromObserver.
var ErrWaitFromLane = errors.New("iec60870: flush called from a Logger or Metrics method")

// Length is the number of functions a Lane holds unless its Max says
// otherwise.
const Length = 1024

// Lane is a bounded queue of observational calls with its own goroutine.
// The zero value is ready to use; a nil *Lane runs nothing and counts
// nothing.
type Lane struct {
	// Max is the number of functions the lane holds; zero or less is
	// Length. Set before the first Put.
	Max int

	mu      sync.Mutex
	items   []func()
	running bool
	dropped atomic.Uint64
	// queued counts the functions Put accepted, finished those that
	// returned, panicked or ended their goroutine; waiters wait for
	// finished to reach their mark. All three under mu.
	queued   uint64
	finished uint64
	waiters  map[*waiter]struct{}
	// started numbers the functions as they start; current is the number
	// of the one running, zero for none.
	started atomic.Uint64
	current atomic.Uint64
}

// Put queues f and reports whether it did. It never calls f and never
// blocks: when the lane holds Max functions, f is dropped and counted.
func (l *Lane) Put(f func()) bool {
	if l == nil {
		return false
	}
	limit := l.Max
	if limit <= 0 {
		limit = Length
	}
	l.mu.Lock()
	if len(l.items) >= limit {
		l.mu.Unlock()
		l.dropped.Add(1)
		return false
	}
	l.items = append(l.items, f)
	l.queued++
	start := !l.running
	l.running = true
	l.mu.Unlock()
	if start {
		busy()
		go l.drain()
	}
	return true
}

// active counts the lanes of the process whose goroutine runs, for Settle.
// The count is atomic; mu is taken only when it reaches zero. A sync.Cond,
// not a channel: a channel made inside a testing/synctest bubble could not
// be used outside it.
var active struct {
	n    atomic.Int64
	mu   sync.Mutex
	cond *sync.Cond
}

func init() { active.cond = sync.NewCond(&active.mu) }

func busy() { active.n.Add(1) }

func idle() {
	if active.n.Add(-1) != 0 {
		return
	}
	active.mu.Lock()
	active.cond.Broadcast()
	active.mu.Unlock()
}

// Settle returns once no lane of the process has a function queued or
// running: what was put before the call has run or been dropped. For
// tests, which read what the Logger or Metrics recorded; a lane held by a
// function that does not return holds Settle too.
func Settle() {
	active.mu.Lock()
	for active.n.Load() != 0 {
		active.cond.Wait()
	}
	active.mu.Unlock()
}

// waiter is one Wait (or Flush) for the functions queued before it.
type waiter struct {
	mark uint64
	done chan struct{}
}

// wait registers a waiter for the functions queued so far; nil when they
// have all finished.
func (l *Lane) wait() *waiter {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.finished >= l.queued {
		return nil
	}
	w := &waiter{mark: l.queued, done: make(chan struct{})}
	if l.waiters == nil {
		l.waiters = make(map[*waiter]struct{})
	}
	l.waiters[w] = struct{}{}
	return w
}

// Wait returns nil once every function queued before the call has run or
// been dropped and counted, or ctx.Err() when ctx ends first. It queues
// nothing, starts no goroutine and takes no lock while it waits: a Wait
// that ctx ends leaves the lane and its counts as they were. Called from a
// function that a lane runs (any lane's, since that lane would be held
// while it waits), it returns ErrWaitFromLane at once. A nil lane has
// nothing to wait for.
func (l *Lane) Wait(ctx context.Context) error { return WaitAll(ctx, l) }

// WaitAll is Wait for several lanes at once: the functions queued on each
// before the call. Nil lanes are skipped.
func WaitAll(ctx context.Context, lanes ...*Lane) error {
	if onLane() {
		return ErrWaitFromLane
	}
	ws := make([]*waiter, len(lanes))
	for i, l := range lanes {
		ws[i] = l.wait()
	}
	for i, w := range ws {
		if w == nil {
			continue
		}
		select {
		case <-w.done:
			continue
		case <-ctx.Done():
		}
		for j := i; j < len(ws); j++ {
			lanes[j].unwait(ws[j])
		}
		return ctx.Err()
	}
	return nil
}

// unwait removes w, if it still waits.
func (l *Lane) unwait(w *waiter) {
	if w == nil {
		return
	}
	l.mu.Lock()
	delete(l.waiters, w)
	l.mu.Unlock()
}

// Flush returns a channel closed once every function queued before it has
// run or been dropped. For tests: unlike Wait it does not end.
func (l *Lane) Flush() <-chan struct{} {
	if w := l.wait(); w != nil {
		return w.done
	}
	done := make(chan struct{})
	close(done)
	return done
}

// finish counts a function as finished and releases the waiters it
// completes.
func (l *Lane) finish() {
	l.mu.Lock()
	l.finished++
	for w := range l.waiters {
		if l.finished >= w.mark {
			delete(l.waiters, w)
			close(w.done)
		}
	}
	l.mu.Unlock()
}

// runEntry is the entry address of (*Lane).run, which onLane looks for
// among its callers. run is never inlined, so a frame of it has this
// entry.
var runEntry = runtime.FuncForPC(reflect.ValueOf((*Lane).run).Pointer()).Entry()

// onLane reports whether the calling goroutine runs a function of a lane:
// whether (*Lane).run is among its callers. It reads the goroutine's own
// stack, not its identity.
func onLane() bool {
	pcs := make([]uintptr, 64)
	for {
		n := runtime.Callers(2, pcs)
		if n < len(pcs) {
			pcs = pcs[:n]
			break
		}
		pcs = make([]uintptr, 2*len(pcs))
	}
	frames := runtime.CallersFrames(pcs)
	for {
		f, more := frames.Next()
		if f.Entry == runEntry {
			return true
		}
		if !more {
			return false
		}
	}
}

// Dropped returns how many functions were dropped: queued on a full lane,
// panicked, or ended their goroutine.
func (l *Lane) Dropped() uint64 {
	if l == nil {
		return 0
	}
	return l.dropped.Load()
}

func (l *Lane) drain() {
	returned := false
	defer func() {
		if !returned {
			// The function ended the goroutine (run counted it): what is
			// queued behind it runs on a new one.
			go l.drain()
		}
	}()
	for {
		l.mu.Lock()
		if len(l.items) == 0 {
			l.running = false
			l.mu.Unlock()
			returned = true
			idle()
			return
		}
		f := l.items[0]
		l.items[0] = nil
		l.items = l.items[1:]
		l.mu.Unlock()
		l.run(f)
	}
}

// run calls f. Not inlined: onLane finds it by its entry address.
//
//go:noinline
func (l *Lane) run(f func()) {
	l.current.Store(l.started.Add(1))
	returned := false
	defer func() { // also when f panics or ends the goroutine
		if recover() != nil || !returned {
			l.dropped.Add(1)
		}
		l.current.Store(0)
		l.finish()
	}()
	f()
	returned = true
}

// Current returns a number that identifies the function running on the
// lane, the same until it returns; zero when none runs. A nil lane runs
// none.
func (l *Lane) Current() uint64 {
	if l == nil {
		return 0
	}
	return l.current.Load()
}
