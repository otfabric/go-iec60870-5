// SPDX-License-Identifier: MIT

package callback

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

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

// Shutdown returns what Close returns, from one Close however often it is
// called; from a callback it is Close on the caller, without Begin; once
// ctx ends it returns a ShutdownError with the count.
func TestShutdown(t *testing.T) {
	log := logx.New(nil, "test")
	closeErr := errors.New("close")

	var r Running
	var closes, begins atomic.Int32
	stop := Stop{Begin: func() { begins.Add(1) }, Close: func() error { closes.Add(1); return closeErr }}
	for range 3 {
		if err := r.Shutdown(context.Background(), log, stop); err != closeErr {
			t.Errorf("Shutdown = %v, want Close's error", err)
		}
	}
	// Close has returned: an ended context changes nothing.
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if err := r.Shutdown(ended, log, stop); err != closeErr {
		t.Errorf("Shutdown after the close, ctx ended = %v, want Close's error", err)
	}
	if n, b := closes.Load(), begins.Load(); n != 1 || b != 4 {
		t.Errorf("Close called %d times, Begin %d, want 1 and 4", n, b)
	}

	var inside Running
	if err := inside.Shutdown(ended, log, Stop{Inside: true, Begin: func() { t.Error("Begin from a callback") }, Close: func() error { return closeErr }}); err != closeErr {
		t.Errorf("Shutdown from a callback = %v, want Close's error", err)
	}

	release := make(chan struct{})
	defer close(release)
	for _, s := range []Stop{
		{Close: func() error { <-release; return nil }},
		{Close: func() error { <-release; return nil }, Count: func() int { return 2 }},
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
