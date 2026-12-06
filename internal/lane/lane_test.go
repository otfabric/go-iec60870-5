// SPDX-License-Identifier: MIT

package lane

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// A lane runs what it queued in order, on a goroutine of its own, drops
// and counts what finds it full, and goes on after a function that panics
// or ends its goroutine.
func TestLane(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var l Lane
		var mu sync.Mutex
		var got []int
		hold := make(chan struct{})
		l.Put(func() { <-hold })
		synctest.Wait() // the lane's goroutine holds the first function
		for i := range Length {
			if !l.Put(func() { mu.Lock(); got = append(got, i); mu.Unlock() }) {
				t.Fatalf("Put %d refused below the length", i)
			}
		}
		if l.Put(func() {}) || l.Dropped() != 1 {
			t.Errorf("a full lane took a function, or did not count it: dropped %d", l.Dropped())
		}
		close(hold)
		synctest.Wait()
		if len(got) != Length || got[0] != 0 || got[len(got)-1] != Length-1 {
			t.Errorf("ran %d functions, first %v", len(got), got[:1])
		}
		l.Put(func() { panic("boom") })
		l.Put(func() { runtime.Goexit() })
		ran := false
		l.Put(func() { ran = true })
		<-l.Flush()
		if !ran || l.Dropped() != 3 {
			t.Errorf("after a panic and a Goexit: ran %v, dropped %d, want true, 3", ran, l.Dropped())
		}
		synctest.Wait()
	})
}

// A nil lane takes nothing and counts nothing; its Flush is closed.
func TestNilLane(t *testing.T) {
	var l *Lane
	if l.Put(func() {}) || l.Dropped() != 0 {
		t.Error("a nil lane took a function")
	}
	<-l.Flush()
}

// Settle returns once no lane runs, and waits while one has work.
func TestSettle(t *testing.T) {
	Settle()
	var l, other Lane
	hold := make(chan struct{})
	l.Put(func() { <-hold })
	other.Put(func() {}) // ends while l still runs
	<-other.Flush()
	settled := make(chan struct{})
	go func() { Settle(); close(settled) }()
	select {
	case <-settled:
		t.Fatal("settled while a lane holds a function")
	case <-time.After(10 * time.Millisecond): // a bound on a wrong answer, not a synchronisation
	}
	close(hold)
	<-settled
	if n := active.n.Load(); n != 0 {
		t.Errorf("%d lanes counted as running after Settle", n)
	}
}

// Current identifies the function running, the same until it returns, and
// is zero when none runs, also after one that panicked or ended its
// goroutine.
func TestCurrent(t *testing.T) {
	var l Lane
	if (*Lane)(nil).Current() != 0 || l.Current() != 0 {
		t.Fatal("Current of an idle lane is not zero")
	}
	ids := make(chan uint64, 2)
	release := make(chan struct{})
	l.Put(func() { ids <- l.Current(); <-release; ids <- l.Current() })
	first := <-ids
	if first == 0 || l.Current() != first {
		t.Errorf("Current while running = %d, the function saw %d", l.Current(), first)
	}
	close(release)
	if again := <-ids; again != first {
		t.Errorf("Current changed while the function ran: %d, then %d", first, again)
	}
	l.Put(func() { panic("x") })
	l.Put(func() { runtime.Goexit() })
	l.Put(func() { ids <- l.Current() })
	if next := <-ids; next == first || next == 0 {
		t.Errorf("a later function has Current %d (first %d)", next, first)
	}
	Settle()
	if l.Current() != 0 {
		t.Errorf("Current after the lane drained = %d", l.Current())
	}
}

// Wait returns once what was queued before it has run or been dropped,
// counted: a panic and a Goexit are counted before it returns. A Wait
// ended by its context returns ctx.Err(), queues nothing, counts nothing
// and leaves no waiter; a nil lane has nothing to wait for.
func TestWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		if err := (*Lane)(nil).Wait(ctx); err != nil {
			t.Errorf("Wait of a nil lane = %v", err)
		}
		var l, idle Lane
		if err := l.Wait(ctx); err != nil {
			t.Errorf("Wait of an empty lane = %v", err)
		}
		hold := make(chan struct{})
		l.Put(func() { <-hold })
		l.Put(func() { panic("x") })
		l.Put(func() { runtime.Goexit() })
		synctest.Wait()
		short, cancel := context.WithTimeout(ctx, time.Second)
		start := time.Now()
		err := WaitAll(short, &l, &idle, nil)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != time.Second {
			t.Errorf("Wait with a function held = %v after %v, want context.DeadlineExceeded after 1s", err, time.Since(start))
		}
		l.mu.Lock()
		queued, waiters := len(l.items), len(l.waiters)
		l.mu.Unlock()
		if queued != 2 || waiters != 0 || l.Dropped() != 0 {
			t.Errorf("after a Wait ended by its context: %d queued, %d waiters, %d dropped; want 2, 0, 0", queued, waiters, l.Dropped())
		}
		waited := make(chan error, 1)
		go func() { waited <- l.Wait(ctx) }()
		synctest.Wait()
		later := make(chan struct{})
		l.Put(func() { <-later }) // queued after the Wait: not waited for
		close(hold)
		if err := <-waited; err != nil || l.Dropped() != 2 {
			t.Errorf("Wait after the release = %v with %d dropped, want nil with 2", err, l.Dropped())
		}
		close(later)
		synctest.Wait()
	})
}

// Called from a function a lane runs, of that lane or another, deep in
// its stack or not, Wait returns ErrWaitFromLane at once; from a goroutine
// that function started it waits as from any other.
func TestWaitFromLane(t *testing.T) {
	var l, other Lane
	got := make(chan error, 4)
	l.Put(func() { got <- l.Wait(context.Background()) })
	l.Put(func() { got <- other.Wait(context.Background()) })
	l.Put(func() { got <- deep(100, func() error { return l.Wait(context.Background()) }) })
	for range 3 {
		if err := <-got; !errors.Is(err, ErrWaitFromLane) {
			t.Errorf("Wait from a lane = %v, want ErrWaitFromLane", err)
		}
	}
	l.Put(func() {
		go func() { got <- other.Wait(context.Background()) }()
	})
	if err := <-got; err != nil {
		t.Errorf("Wait from a goroutine a lane function started = %v, want nil", err)
	}
	if err := l.Wait(context.Background()); err != nil {
		t.Errorf("Wait from the test = %v", err)
	}
}

// deep calls f from depth nested calls.
//
//go:noinline
func deep(depth int, f func() error) error {
	if depth == 0 {
		return f()
	}
	return deep(depth-1, f)
}
