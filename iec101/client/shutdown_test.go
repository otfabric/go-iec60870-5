// SPDX-License-Identifier: MIT

package client

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/iec101"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
	"github.com/otfabric/go-iec60870-5/telecontrol"
)

// C11: Shutdown stops waiting for a callback that does not return when its
// context ends, and counts it; with nothing held it returns what Close
// returns. The held callback is OnState for StateClosed, which the close
// itself calls. Goroutines are checked after it is released.
func TestC11ShutdownAbandonsAHeldCallback(t *testing.T) {
	t.Cleanup(leakcheck.Check(t))
	for _, hold := range []bool{false, true} {
		a, b := net.Pipe()
		entered, release := make(chan struct{}), make(chan struct{})
		x, err := New(b, Config{Params: iec101.DefaultParams(), LinkAddr: 3, OnState: func(st iec101.State, _ error) {
			if hold && st == iec101.StateClosed {
				close(entered)
				<-release
			}
		}})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- x.Shutdown(ctx) }()
		if !hold {
			if err := <-done; err != nil {
				t.Errorf("Shutdown with nothing held: %v", err)
			}
			cancel()
			_ = a.Close()
			continue
		}
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("OnState(StateClosed) not called")
		}
		cancel()
		err = <-done
		var se *iec60870.ShutdownError
		if !errors.As(err, &se) || se.Running != 1 || !errors.Is(err, context.Canceled) {
			t.Errorf("Shutdown with OnState held = %v, want a ShutdownError counting 1", err)
		}
		close(release)
		_ = a.Close()
	}
}

// TestEndedEventsQueuedTogether: requests released before the Handler's
// goroutine runs give one wake-up; it delivers all their events.
func TestEndedEventsQueuedTogether(t *testing.T) {
	c := &Client{endedSig: make(chan struct{}, 1)}
	c.queueEnded(telecontrol.Ended{Err: telecontrol.ErrAnswerOverdue})
	c.queueEnded(telecontrol.Ended{Err: iec101.ErrClosed})
	if len(c.ended) != 2 || len(c.endedSig) != 1 {
		t.Errorf("%d events queued with %d wake-ups, want 2 with 1", len(c.ended), len(c.endedSig))
	}
}
