// SPDX-License-Identifier: MIT

package lifecycle

import (
	"errors"
	"sync/atomic"
	"testing"
)

// The Release that leaves no holder after Close runs finish, once, on its
// own goroutine; Hold then fails, and Close reports only the first call.
func TestTailLastReleaseFinishes(t *testing.T) {
	var finished atomic.Int32
	var tl *Tail
	var inside bool
	tl = NewTail(func() { finished.Add(1); inside = tl.Finishing() })
	if tl.Finishing() || tl.Closing() {
		t.Fatal("finishing or closing before the close")
	}
	for range 2 {
		if !tl.Hold() {
			t.Fatal("Hold failed before the close")
		}
	}
	tl.Release() // not closing: nothing
	if !tl.Close() || tl.Close() || !tl.Closing() {
		t.Fatal("Close reports the first call only")
	}
	if !tl.Hold() {
		t.Fatal("a holder can add another while closing")
	}
	tl.Release()
	select {
	case <-tl.Done():
		t.Fatal("done with a holder left")
	default:
	}
	tl.Release()
	<-tl.Done()
	if finished.Load() != 1 || !inside {
		t.Errorf("finish ran %d times, inside %v", finished.Load(), inside)
	}
	if tl.Hold() {
		t.Error("Hold after the close completed")
	}
	if tl.Go(func() { t.Error("started after the close") }) {
		t.Error("Go after the close completed")
	}
	done := make(chan bool)
	go func() { done <- tl.Finishing() }()
	if <-done {
		t.Error("another goroutine is finishing")
	}
}

// Go runs f as a holder: the close completes when it has returned, also
// when it ends its goroutine.
func TestTailGo(t *testing.T) {
	tl := NewTail(func() {})
	release := make(chan struct{})
	tl.Go(func() { <-release })
	tl.Go(func() { <-release })
	tl.Close()
	select {
	case <-tl.Done():
		t.Fatal("done while the goroutines run")
	default:
	}
	close(release)
	<-tl.Done()
}

// Closer: Close waits for the last holder and returns Stop's error once;
// Begin returns at once; from inside Close returns at once; a station with
// no holder left completes on the caller of Close, or on a goroutine of
// Begin.
func TestCloser(t *testing.T) {
	stopErr := errors.New("stop")
	var stops atomic.Int32
	var tl *Tail
	held := make(chan struct{})
	release := make(chan struct{})
	var c *Closer
	var fromFinish error
	tl = NewTail(func() { fromFinish = c.Close() })
	c = &Closer{Tail: tl, Stop: func() error { stops.Add(1); return stopErr }, Inside: tl.Finishing}
	tl.Go(func() { close(held); <-release })
	<-held
	c.Begin()
	c.Begin()
	sd := c.Shutdown(c.Close)
	if sd.Inside || sd.Err() != stopErr || sd.Done != tl.Done() {
		t.Errorf("Shutdown's Stop: %+v", sd)
	}
	got := make(chan error)
	go func() { got <- c.Close() }()
	close(release)
	if err := <-got; err != nil {
		t.Errorf("a Close after Begin = %v, want nil", err)
	}
	if fromFinish != nil || stops.Load() != 1 {
		t.Errorf("Close from finish = %v, Stop called %d times", fromFinish, stops.Load())
	}

	for _, begin := range []bool{false, true} {
		tl := NewTail(func() {})
		c := &Closer{Tail: tl, Stop: func() error { return stopErr }, Inside: func() bool { return false }}
		if begin {
			c.Begin()
			<-tl.Done()
			if err := c.Close(); err != nil {
				t.Errorf("Close after Begin completed = %v", err)
			}
			continue
		}
		if err := c.Close(); err != stopErr {
			t.Errorf("first Close = %v, want Stop's error", err)
		}
	}

	tl2 := NewTail(func() {})
	c2 := &Closer{Tail: tl2, Stop: func() error { return nil }, Inside: func() bool { return true }}
	tl2.Hold()
	if err := c2.Close(); err != nil {
		t.Errorf("Close from inside = %v", err)
	}
	tl2.Release()
	<-tl2.Done()
}

// With FinishInline, Begin with no goroutine of the station left runs
// finish on its caller, which is inside the close meanwhile.
func TestCloserBeginFinishesInline(t *testing.T) {
	var tl *Tail
	inside := false
	tl = NewTail(func() { inside = tl.Finishing() })
	c := &Closer{Tail: tl, Stop: func() error { return nil }, Inside: func() bool { return false }, FinishInline: true}
	c.Begin()
	select {
	case <-tl.Done():
	default:
		t.Fatal("Begin with nothing held did not finish")
	}
	if !inside || tl.Finishing() {
		t.Errorf("Finishing during finish = %v, after = %v", inside, tl.Finishing())
	}
}

// After runs once the close completes: after finish, before Done.
func TestTailAfter(t *testing.T) {
	var order []string
	tail := NewTail(func() { order = append(order, "finish") })
	if tail.HasAfter() {
		t.Error("HasAfter before After")
	}
	tail.After(func() {
		select {
		case <-tail.Done():
			order = append(order, "after Done")
		default:
			order = append(order, "after")
		}
	})
	if !tail.HasAfter() {
		t.Error("HasAfter after After")
	}
	tail.Close()
	tail.Finish()
	<-tail.Done()
	if len(order) != 2 || order[0] != "finish" || order[1] != "after" {
		t.Errorf("order %v, want [finish after]", order)
	}
}
