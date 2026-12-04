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
// Shutdown to report the ones it stops waiting for, and runs the close of
// Shutdown. The zero value is ready to use; it must not be copied.
type Running struct {
	n      atomic.Int64
	once   sync.Once
	closed chan struct{} // closed when the close of Shutdown has returned
	err    error         // what it returned
	closer atomic.Uint64 // the goroutine of that close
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

// Stop says how a station closes, for [Running.Shutdown].
type Stop struct {
	// Inside is whether the caller is one of the station's callbacks, from
	// which Close returns at once.
	Inside bool
	// Begin stops the station without waiting for anything; nil for none.
	Begin func()
	// Close is the station's Close.
	Close func() error
	// Count is the number of callbacks to report; nil for the Running's.
	Count func() int
}

// Shutdown is Shutdown of the station that owns r. From one of its
// callbacks, also one that the close of an earlier Shutdown calls (the
// state handler told the station is closed), it is s.Close, which returns
// at once there. Otherwise it calls
// s.Begin and runs s.Close on a goroutine of its own, one for every
// Shutdown of the station, and returns what s.Close returned; when ctx
// ends first it returns an [iec60870.ShutdownError] with the number of
// callbacks running then, logged at Warn, and s.Close completes on its
// own.
func (r *Running) Shutdown(ctx context.Context, log *logx.Logger, s Stop) error {
	if s.Inside || r.closer.Load() == Goroutine() {
		return s.Close()
	}
	if s.Begin != nil {
		s.Begin()
	}
	r.once.Do(func() {
		r.closed = make(chan struct{})
		go func() {
			defer close(r.closed)
			r.closer.Store(Goroutine())
			r.err = s.Close()
		}()
	})
	select {
	case <-r.closed: // completed already: what it returned, whatever ctx
		return r.err
	default:
	}
	select {
	case <-r.closed:
		return r.err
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
// another package calls (the link's OnFrame and OnDiscard); a nil f stays
// nil.
func Counted[A, B any](r *Running, f func(A, B)) func(A, B) {
	if f == nil {
		return nil
	}
	return func(a A, b B) {
		r.n.Add(1)
		defer r.n.Add(-1)
		f(a, b)
	}
}
