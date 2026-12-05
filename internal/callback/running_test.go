// SPDX-License-Identifier: MIT

package callback

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/internal/logx"
)

// Running counts a callback while it runs; a nil Running counts nothing.
func TestRunning(t *testing.T) {
	log := logx.New(nil, "test")
	var r Running
	_ = r.Call(log, "f", func() {
		if n := r.Count(); n != 1 {
			t.Errorf("Count inside the call = %d, want 1", n)
		}
	})
	if n := r.Count(); n != 0 {
		t.Errorf("Count after = %d", n)
	}
	r.Run(func() {
		if n := r.Count(); n != 1 {
			t.Errorf("Count inside Run = %d, want 1", n)
		}
	})
	var none *Running
	if err := none.Call(log, "f", func() {}); err != nil {
		t.Error(err)
	}
}

// Shutdown begins the close and returns Err once Done is closed, whatever
// ctx; from a callback it is Close on the caller, without Begin; once ctx
// ends first it returns a ShutdownError with the count.
func TestShutdown(t *testing.T) {
	log := logx.New(nil, "test")
	closeErr := errors.New("close")

	var r Running
	var begins atomic.Int32
	done := make(chan struct{})
	close(done)
	stop := Stop{Begin: func() { begins.Add(1) }, Done: done, Err: func() error { return closeErr }}
	for range 3 {
		if err := r.Shutdown(context.Background(), log, stop); err != closeErr {
			t.Errorf("Shutdown = %v, want the close's error", err)
		}
	}
	// The close is complete: an ended context changes nothing.
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if err := r.Shutdown(ended, log, stop); err != closeErr {
		t.Errorf("Shutdown after the close, ctx ended = %v, want the close's error", err)
	}
	if b := begins.Load(); b != 4 {
		t.Errorf("Begin called %d times, want 4", b)
	}
	stop.Err = nil
	if err := r.Shutdown(ended, log, stop); err != nil {
		t.Errorf("Shutdown without Err = %v", err)
	}

	var inside Running
	if err := inside.Shutdown(ended, log, Stop{Inside: true, Begin: func() { t.Error("Begin from a callback") }, Close: func() error { return closeErr }}); err != closeErr {
		t.Errorf("Shutdown from a callback = %v, want Close's error", err)
	}

	release := make(chan struct{})
	defer close(release)
	for _, s := range []Stop{
		{Begin: func() {}, Done: release},
		{Begin: func() {}, Done: release, Count: func() int { return 2 }},
	} {
		var r Running
		entered := make(chan struct{})
		go func() { _ = r.Call(log, "held", func() { close(entered); <-release }) }()
		<-entered
		want := 1
		if s.Count != nil {
			want = 2
		}
		err := r.Shutdown(ended, log, s)
		var se *iec60870.ShutdownError
		if !errors.As(err, &se) || se.Running != want || !errors.Is(err, context.Canceled) || se.Error() == "" {
			t.Errorf("Shutdown with ctx ended = %v, want a ShutdownError counting %d", err, want)
		}
	}
}

// Counted counts f while it runs and leaves a nil f nil.
func TestCounted(t *testing.T) {
	var r Running
	if Counted[int, int](&r, nil) != nil {
		t.Error("Counted(nil) is not nil")
	}
	f := Counted(&r, func(a, b int) {
		if n := r.Count(); n != 1 || a+b != 3 {
			t.Errorf("inside: Count = %d, args %d %d", n, a, b)
		}
	})
	f(1, 2)
	if n := r.Count(); n != 0 {
		t.Errorf("Count after = %d", n)
	}
}

// Counted and CountedFunc report the goroutine of the call as inside while
// it runs, nested calls included; a nil f stays nil.
func TestInside(t *testing.T) {
	var r Running
	if r.Inside() {
		t.Error("inside before any call")
	}
	if CountedFunc(&r, nil) != nil {
		t.Error("CountedFunc(nil) is not nil")
	}
	var inner, outer bool
	f := CountedFunc(&r, func() { inner = r.Inside() && r.Count() == 2 })
	g := CountedFunc(&r, func() {
		f()
		outer = r.Inside()
		done := make(chan bool)
		go func() { done <- r.Inside() }()
		if <-done {
			t.Error("another goroutine is inside")
		}
	})
	g()
	if !inner || !outer {
		t.Errorf("inside: inner %v, outer %v", inner, outer)
	}
	if r.Inside() || r.Count() != 0 {
		t.Errorf("after: inside %v, count %d", r.Inside(), r.Count())
	}
}

// A Running that no close stopped waiting for has abandoned nothing; the
// drain timeout is the default for zero or negative.
func TestAbandonedBeforeAnyClose(t *testing.T) {
	var r Running
	if n, total := r.Abandoned(), r.AbandonedTotal(); n != 0 || total != 0 {
		t.Errorf("Abandoned, AbandonedTotal = %d, %d, want 0, 0", n, total)
	}
	for _, d := range []time.Duration{0, -time.Second} {
		if got := DrainTimeout(d); got != iec60870.DefaultDrainTimeout {
			t.Errorf("DrainTimeout(%v) = %v, want %v", d, got, iec60870.DefaultDrainTimeout)
		}
	}
	if got := DrainTimeout(time.Second); got != time.Second {
		t.Errorf("DrainTimeout(1s) = %v", got)
	}
}
