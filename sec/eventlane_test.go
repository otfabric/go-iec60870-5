// SPDX-License-Identifier: MIT

package sec

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/internal/secbind"
)

// The security events of an Endpoint are told to OnEvent in order, on a
// goroutine of the Endpoint, and at most EventQueueLength wait: with
// OnEvent held on the first event, the calls that make more go on, the
// events past the bound are dropped and counted in DroppedSecurityEvents,
// and the ones queued are told in order after the release. FlushSecurityEvents
// waits for them, bounded by its context.
func TestSecurityEventQueueBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, cb := configs()
		entered, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		var mu sync.Mutex
		var told []Event
		cb.OnEvent = func(e Event) {
			once.Do(func() {
				close(entered)
				<-release
			})
			mu.Lock()
			told = append(told, e)
			mu.Unlock()
		}
		e, err := New(cb)
		if err != nil {
			t.Fatal(err)
		}
		perCall := 1
		if _, _, ok := StatDiscardedMessages.Event(); ok {
			perCall = 2
		}
		const calls = 300
		e.Refused(asdu.C_SC_NA_1)
		<-entered
		for range calls - 1 {
			e.Refused(asdu.C_SC_NA_1) // returns with OnEvent held
		}
		want := uint64(calls*perCall - 1 - EventQueueLength)
		if n := e.DroppedSecurityEvents(); n != want {
			t.Errorf("DroppedSecurityEvents = %d with OnEvent held, want %d", n, want)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		err = e.FlushSecurityEvents(ctx)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("FlushSecurityEvents with OnEvent held = %v, want context.DeadlineExceeded", err)
		}
		close(release)
		if err := e.FlushSecurityEvents(context.Background()); err != nil {
			t.Fatalf("FlushSecurityEvents after the release = %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(told) != 1+EventQueueLength {
			t.Fatalf("%d events told, want %d", len(told), 1+EventQueueLength)
		}
		var last uint32
		for _, ev := range told {
			if ev.Stat != StatOperationAuthorizationFailures {
				continue
			}
			if ev.Count <= last {
				t.Fatalf("OPER_NOT_AUTR count %d after %d: not in order", ev.Count, last)
			}
			last = ev.Count
		}
		if n := e.DroppedSecurityEvents(); n != want {
			t.Errorf("DroppedSecurityEvents = %d after the release, want %d", n, want)
		}
	})
}

// FlushSecurityEvents called from OnEvent returns ErrFlushFromObserver at
// once: the flush would wait for itself.
func TestFlushSecurityEventsFromOnEvent(t *testing.T) {
	_, cb := configs()
	got := make(chan error, 1)
	var e *Endpoint
	var ready sync.WaitGroup
	ready.Add(1)
	cb.OnEvent = func(Event) {
		ready.Wait()
		select {
		case got <- e.FlushSecurityEvents(context.Background()):
		default:
		}
	}
	e, err := New(cb)
	if err != nil {
		t.Fatal(err)
	}
	ready.Done()
	e.Refused(asdu.C_SC_NA_1)
	if err := <-got; !errors.Is(err, iec60870.ErrFlushFromObserver) {
		t.Errorf("FlushSecurityEvents from OnEvent = %v, want ErrFlushFromObserver", err)
	}
}

// An OnEvent that ends its goroutine (runtime.Goexit) on every event while
// a Save does not return leaves the keys fenced: the key change that
// started the save returns its answer at SaveTimeout, the association is
// uncertain and a further key change is discarded with
// ErrKeyStoreUncertain until the save returns. The events are counted in
// DroppedSecurityEvents.
func TestOnEventGoexitLeavesTheSaveFenceUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const timeout = 5 * time.Second
		g := &gatedStore{}
		p, _ := storePair(t, g, timeout)
		var told atomic.Int64
		p.b.e.cfg.OnEvent = func(Event) {
			told.Add(1)
			runtime.Goexit()
		}
		changes := p.b.count(StatSuccessfulSessionKeyChanges)
		gate, entered := g.holdNext(writeThenHold)
		start := time.Now()
		out, err := renew(t, p)
		if err != nil {
			t.Fatalf("the key change that is saved: %v", err)
		}
		<-entered
		if waited := time.Since(start); waited != timeout {
			t.Fatalf("the key change waited %v for Save, want SaveTimeout %v", waited, timeout)
		}
		if st := p.b.e.Status(); !st.StoreUncertain || st.SavesAbandoned != 1 {
			t.Fatalf("after the bound: %+v", st)
		}
		p.send(p.b, out)
		p.run()
		if _, err := renew(t, p); !errors.Is(err, ErrKeyStoreUncertain) {
			t.Fatalf("a key change while the save hangs: %v, want ErrKeyStoreUncertain", err)
		}
		if got := p.b.count(StatSuccessfulSessionKeyChanges); got != changes+1 {
			t.Fatalf("a fenced key change was taken: %d changes, want %d", got, changes+1)
		}
		synctest.Wait()
		if n, d := told.Load(), p.b.e.DroppedSecurityEvents(); n == 0 || uint64(n) != d {
			t.Fatalf("%d events told to an OnEvent that ends its goroutine, %d counted dropped", n, d)
		}
		close(gate)
		synctest.Wait()
		if st := p.b.e.Status(); st.StoreUncertain || st.SavesAbandoned != 0 {
			t.Fatalf("after the save returned: %+v", st)
		}
		if !p.until(func() bool { return p.b.count(StatSuccessfulSessionKeyChanges) == changes+2 && p.ready() }, time.Minute) {
			t.Fatalf("no key change after reconciliation: %+v %v", p.b.e.Status(), p.b.errs)
		}
	})
}

// The lane of the security events is found for an Endpoint only.
func TestEventsLaneOfAnEndpointOnly(t *testing.T) {
	_, cb := configs()
	e, err := New(cb)
	if err != nil {
		t.Fatal(err)
	}
	if secbind.Events(e) != &e.events {
		t.Error("the Endpoint's lane not found")
	}
	if secbind.Events((*Endpoint)(nil)) != nil || secbind.Events("x") != nil {
		t.Error("a lane found for something that is not an Endpoint")
	}
}
