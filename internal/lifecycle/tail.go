// SPDX-License-Identifier: MIT

package lifecycle

import (
	"context"
	"sync/atomic"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/internal/callback"
)

// closing is the bit of Tail.state that the close sets; the bits below
// count the holders.
const closing = 1 << 63

// Tail completes the close of a station on the last of its goroutines, so
// that no goroutine of the library waits for another one: a Close or a
// Shutdown that stops waiting leaves behind only the goroutines that are
// still inside the application's callbacks, and the one of them that
// returns last completes the close.
//
// A holder is a goroutine of the station, or a part of it (the link) that
// the close waits for. Hold is taken before the goroutine is started and
// Release is its last action. Close marks the station closing; from then
// on, the Release that leaves no holder runs the station's finish on its
// own goroutine. The zero value is not usable: use NewTail.
type Tail struct {
	state    atomic.Uint64 // closing | holders
	finish   func()
	done     chan struct{}
	finisher atomic.Uint64 // the goroutine that runs finish
	// after runs once finish has returned, before Done is closed; set
	// before the station starts (see After).
	after func()
}

// NewTail returns a Tail that runs finish once, when the station is
// closing and has no holder left.
func NewTail(finish func()) *Tail {
	return &Tail{finish: finish, done: make(chan struct{})}
}

// Hold counts one more holder. It fails once the close is completing or
// complete (closing with no holder left): nothing may start then. A holder
// can always add another.
func (t *Tail) Hold() bool {
	for {
		s := t.state.Load()
		if s == closing {
			return false
		}
		if t.state.CompareAndSwap(s, s+1) {
			return true
		}
	}
}

// Release ends a hold. The Release that leaves no holder while the station
// is closing runs finish on the caller.
func (t *Tail) Release() {
	if t.ReleaseLast() {
		t.Finish()
	}
}

// ReleaseLast ends a hold and reports whether it left no holder while the
// station is closing: the caller must then call Finish, on its own
// goroutine or on another.
func (t *Tail) ReleaseLast() bool {
	return t.state.Add(^uint64(0)) == closing
}

// Go starts f on a goroutine of its own as a holder: Release is its last
// action. It reports false, and starts nothing, when Hold fails.
func (t *Tail) Go(f func()) bool {
	if !t.Hold() {
		return false
	}
	go func() {
		defer t.Release()
		f()
	}()
	return true
}

// Close marks the station closing and reports whether this call did. The
// caller holds the tail while it calls Close (Hold, Close, the stop of the
// station's parts, ReleaseLast), so that finish never runs before the
// stop is complete.
func (t *Tail) Close() bool {
	for {
		s := t.state.Load()
		if s&closing != 0 {
			return false
		}
		if t.state.CompareAndSwap(s, s|closing) {
			return true
		}
	}
}

// Closing reports whether Close was called.
func (t *Tail) Closing() bool { return t.state.Load()&closing != 0 }

// Finish runs finish on the caller, which is then inside the close (see
// Finishing), and closes Done when it has returned, also when it ends the
// goroutine.
func (t *Tail) Finish() {
	t.finisher.Store(callback.Goroutine())
	defer close(t.done)
	defer t.runAfter()
	defer t.finisher.Store(0) // the caller goes on outside the close
	t.finish()
}

// After sets f to run when the close completes: after finish, before Done
// is closed. Call it before the station starts.
func (t *Tail) After(f func()) { t.after = f }

// HasAfter reports whether After set a function: for the tests of a
// station that what it accounts at its close runs on the tail whose Done
// its Close and Shutdown wait for.
func (t *Tail) HasAfter() bool { return t.after != nil }

func (t *Tail) runAfter() {
	if t.after != nil {
		t.after()
	}
}

// Finishing reports whether the caller runs finish: a Close from the
// callbacks finish calls must not wait for Done.
func (t *Tail) Finishing() bool {
	id := t.finisher.Load()
	return id != 0 && id == callback.Goroutine()
}

// Done is closed when finish has returned.
func (t *Tail) Done() <-chan struct{} { return t.done }

// Closer is the Close and the Shutdown of a station built on a Tail.
// Set its fields before the station starts; it must not be copied.
type Closer struct {
	// Tail completes the close.
	Tail *Tail
	// Stop stops the station's parts without waiting for them (cancels
	// its context, fails what waits, stops its link) and returns the
	// error of the transport's Close. The first close calls it once,
	// holding the tail.
	Stop func() error
	// Inside reports whether the caller is one of the station's
	// callbacks, or runs finish: Close returns at once there.
	Inside func() bool
	// FinishInline makes Begin run finish on its caller when no goroutine
	// of the station is left: for a finish that calls no application
	// code.
	FinishInline bool
	// StopAside, when set, runs Stop through it on a goroutine of its own
	// that holds the tail, for a Stop that calls application code (the
	// transport's Close): Close and Shutdown then wait for it within their
	// bound, as for a callback. StopAside must call f, as the station's
	// own work, so that Close from it returns at once
	// ([callback.Running.Aside]).
	StopAside func(f func())
	// Prepare, with StopAside, is the part of Stop that calls no
	// application code (cancel the station's context, fail what waits):
	// the first close runs it on its caller before Stop goes aside, so
	// that a callback that closes the station sees its context end before
	// it returns. Stop may do it again.
	Prepare func()
	// Drain bounds the wait of Shutdown whatever its context, and of Close
	// (see [callback.Stop]); zero or negative is the default.
	Drain time.Duration

	err     error       // what Stop returned
	claimed atomic.Bool // a Close or Shutdown has begun the close
}

// begin closes the tail, holding it, and stops the station's parts once.
// It reports whether this was the first close and whether the caller must
// call Finish.
func (c *Closer) begin() (first, last bool) {
	if !c.Tail.Hold() {
		return false, false // complete, or completing
	}
	if first = c.Tail.Close(); first {
		c.claimed.Store(true)
		if c.StopAside != nil {
			if c.Prepare != nil {
				c.Prepare()
			}
			// The caller holds the tail: Go cannot fail.
			c.Tail.Go(func() { c.StopAside(func() { c.err = c.Stop() }) })
		} else {
			c.err = c.Stop()
		}
	}
	return first, c.Tail.ReleaseLast()
}

// Close stops the station and waits until the close is complete; from
// inside it returns at once, and the close completes when the callback has
// returned. The first Close returns the transport's error, later ones nil.
func (c *Closer) Close() error {
	first, last := c.begin()
	if last {
		c.Tail.Finish()
	}
	if c.Inside() {
		return nil
	}
	<-c.Tail.Done()
	if first {
		return c.err
	}
	return nil
}

// Bounded is Close for a caller that is not one of the station's
// callbacks: shutdown, the station's Shutdown, with no deadline of the
// caller, so that it waits at most Drain. The Close that begins the close
// returns the transport's error, later ones nil; one that stopped waiting
// returns the [iec60870.ShutdownError] of shutdown.
func (c *Closer) Bounded(shutdown func(context.Context) error) error {
	mine := c.claimed.CompareAndSwap(false, true)
	err := shutdown(context.Background())
	if _, abandoned := err.(*iec60870.ShutdownError); abandoned || mine {
		return err
	}
	return nil
}

// Begin stops the station without waiting, for Shutdown: when no
// goroutine of the station is left to complete the close, it completes on
// one of its own, which runs only the station's finish.
func (c *Closer) Begin() {
	if _, last := c.begin(); last {
		if c.FinishInline {
			c.Tail.Finish()
			return
		}
		go c.Tail.Finish()
	}
}

// Shutdown returns what Shutdown of the station passes to
// [callback.Running.Shutdown], with close the station's Close.
func (c *Closer) Shutdown(close func() error) callback.Stop {
	return callback.Stop{
		Inside: c.Inside(),
		Close:  close,
		Begin:  c.Begin,
		Done:   c.Tail.Done(),
		Err:    func() error { return c.err },
		Drain:  c.Drain,
	}
}

// Holding is the hold of one goroutine on a Tail, which it lets go of
// while it runs application code that the close does not wait for.
type Holding struct {
	t    *Tail
	held bool
}

// Holding returns the caller's hold on t, which it has taken.
func (t *Tail) Holding() *Holding { return &Holding{t: t, held: true} }

// Outside runs f without the hold, and takes it again after f has
// returned, unless the close completed meanwhile. When f ends the goroutine the hold stays released.
func (h *Holding) Outside(f func()) {
	h.Release()
	f()
	h.held = h.t.Hold()
}

// Release lets go of the hold, if it is held.
func (h *Holding) Release() {
	if h.held {
		h.held = false
		h.t.Release()
	}
}
