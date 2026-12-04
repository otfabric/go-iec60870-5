// SPDX-License-Identifier: MIT

package callback

import (
	"context"
	"sync"
	"sync/atomic"

	iec60870 "github.com/otfabric/go-iec60870-5"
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
}

// Shutdown is Shutdown of the station that owns r. From one of its
// callbacks, also one that the end of the close calls (the state handler
// told the station is closed), it is s.Close, which returns at once there.
// Otherwise it calls s.Begin and waits for s.Done: it returns s.Err; when
// ctx ends first it returns an [iec60870.ShutdownError] with the number of
// callbacks running then, logged at Warn, and the close completes on the
// station's goroutine that ends last. No goroutine waits for it.
func (r *Running) Shutdown(ctx context.Context, log *logx.Logger, s Stop) error {
	if s.Inside {
		return s.Close()
	}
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
	log.Warn("shutdown stopped waiting for callbacks", "running", n, "error", ctx.Err())
	return &iec60870.ShutdownError{Running: n, Err: ctx.Err()}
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
