// SPDX-License-Identifier: MIT

package client

import (
	"context"
	"errors"
	"testing"

	iec104 "github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/internal/testutil"
)

// After Close no bound goroutine starts.
func TestGoBoundAfterClose(t *testing.T) {
	c, err := New("station:2404", WithParams(testutil.Params()))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if c.goBound(func() { t.Error("started after Close") }) {
		t.Error("goBound after Close reported true")
	}
}

// When another goroutine is delivering a notice as the close finishes,
// "disconnected" is left to it, and the close completes when that goroutine
// has delivered it: finish does not wait for the state handler.
func TestCloseFinishesBehindAnotherNotifier(t *testing.T) {
	var told []iec104.State
	c, err := New("station:2404", WithParams(testutil.Params()),
		WithStateHandler(func(s iec104.State, _ error) { told = append(told, s) }))
	if err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.state = iec104.StateStopped // as if connected once
	c.mu.Unlock()
	c.notifyMu.Lock()
	c.notifying = true // another goroutine is delivering
	c.notifyMu.Unlock()
	closed := make(chan error, 1)
	go func() { closed <- c.Close() }()
	testutil.Eventually(t, "the close finished its part", func() bool {
		c.notifyMu.Lock()
		defer c.notifyMu.Unlock()
		return c.final
	})
	select {
	case err := <-closed:
		t.Fatalf("Close returned (%v) before disconnected was told", err)
	default:
	}
	c.notifyMu.Lock()
	c.notifying = false // that goroutine is done, and delivers what is queued
	c.notify(context.Background(), false, notice{})
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	if len(told) != 1 || told[0] != iec104.StateDisconnected {
		t.Errorf("told %v, want disconnected once", told)
	}
}

// A request left registered without a current link (its connect failed
// and detached the link before the link's close could fail it) fails with
// ErrClosed when the client is closed.
func TestCloseFailsARequestLeftWithoutALink(t *testing.T) {
	c, err := New("station:2404", WithParams(testutil.Params()))
	if err != nil {
		t.Fatal(err)
	}
	x := &exchange{sig: make(chan struct{}, 1)}
	c.mu.Lock()
	c.exchanges = append(c.exchanges, x)
	c.mu.Unlock()
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	if !errors.Is(x.err, iec104.ErrClosed) {
		t.Errorf("the request failed with %v, want ErrClosed", x.err)
	}
}

// A caller waiting for its notice to be delivered by another goroutine
// stops waiting when the client is closed, also with a context that does
// not end; the notice stays queued.
func TestNotifyWaitEndsWithTheClose(t *testing.T) {
	c, err := New("station:2404", WithParams(testutil.Params()))
	if err != nil {
		t.Fatal(err)
	}
	c.notifyMu.Lock()
	c.notifying = true // another goroutine is delivering
	c.notifyMu.Unlock()
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		c.notifyMu.Lock()
		c.notify(context.Background(), true, notice{state: iec104.StateStarted})
	}()
	testutil.Eventually(t, "the notice is queued", func() bool {
		c.notifyMu.Lock()
		defer c.notifyMu.Unlock()
		return c.queued == 1
	})
	c.cancelCtx() // the first step of the close
	<-returned
	c.notifyMu.Lock()
	if len(c.notices) != 1 {
		t.Errorf("%d notices queued, want the waiter's", len(c.notices))
	}
	c.notifying = false
	c.notifyMu.Unlock()
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
}
