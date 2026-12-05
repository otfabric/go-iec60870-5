// SPDX-License-Identifier: MIT

// Package lane runs observational application code (the Logger, Metrics)
// on a goroutine of its own, so that no goroutine that runs the protocol,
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
// callback.Running.Lanes).
package lane

import (
	"sync"
	"sync/atomic"
)

// Length is the number of functions a Lane holds.
const Length = 1024

// Lane is a bounded queue of observational calls with its own goroutine.
// The zero value is ready to use; a nil *Lane runs nothing and counts
// nothing.
type Lane struct {
	mu      sync.Mutex
	items   []func()
	running bool
	dropped atomic.Uint64
	// started numbers the functions as they start; current is the number
	// of the one running, zero for none.
	started atomic.Uint64
	current atomic.Uint64
}

// Put queues f and reports whether it did. It never calls f and never
// blocks: when Length functions are queued, f is dropped and counted.
func (l *Lane) Put(f func()) bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	if len(l.items) >= Length {
		l.mu.Unlock()
		l.dropped.Add(1)
		return false
	}
	l.items = append(l.items, f)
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

// Flush returns a channel closed once every function queued before it has
// run or been dropped. For tests: it queues a marker, which a full lane
// drops, closing the channel at once.
func (l *Lane) Flush() <-chan struct{} {
	done := make(chan struct{})
	if !l.Put(func() { close(done) }) {
		close(done)
	}
	return done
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
			// The function ended the goroutine: it is lost, counted, and
			// what is queued behind it runs on a new one.
			l.dropped.Add(1)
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

func (l *Lane) run(f func()) {
	l.current.Store(l.started.Add(1))
	defer l.current.Store(0) // also when f ends the goroutine
	defer func() {
		if recover() != nil {
			l.dropped.Add(1)
		}
	}()
	f()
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
