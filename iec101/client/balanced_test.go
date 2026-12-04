// SPDX-License-Identifier: MIT

package client

import (
	"net"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec101"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
)

// TestC5BalancedReaderDoesNotWaitForTheHandler (row C5 of the callback
// matrix, every place in the Handler's queue taken): in balanced
// transmission the link's reader, which also takes the answers of the
// requests, hands user data to the Handler's queue without waiting. While
// the Handler blocks and the queue is full, user data is refused at once
// (NACK with DFC for a message with confirmation; lost and counted for one
// without). Before, the reader waited for room, and the link stopped.
func TestC5BalancedReaderDoesNotWaitForTheHandler(t *testing.T) {
	check := leakcheck.Check(t)
	a, b := net.Pipe()
	defer func() { _ = b.Close() }()
	p := iec101.DefaultParams()
	p.Mode = iec101.ModeBalanced
	hold, release := make(chan struct{}), make(chan struct{})
	first := true
	c, err := New(a, Config{Params: p, LinkAddr: 3, OwnAddr: 1, RetryInterval: time.Hour, Handler: func(*asdu.ASDU) {
		if first {
			first = false
			close(hold)
			<-release
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := asdu.New(asdu.CauseSpontaneous, 5, asdu.SinglePoint{IOA: 1, Value: true}).Encode(p.ASDU)
	if err != nil {
		t.Fatal(err)
	}
	if !c.receiveBalanced(raw) {
		t.Fatal("the first ASDU was refused")
	}
	within(t, hold, "the Handler to block")
	for i := range cap(c.handled) {
		if !c.receiveBalanced(raw) {
			t.Fatalf("ASDU %d refused with room in the queue", i+2)
		}
	}
	refused := make(chan bool, 1)
	go func() { refused <- !c.receiveBalanced(raw) }()
	if !within(t, refused, "user data with the queue full") {
		t.Error("user data taken with the queue full")
	}
	close(release)
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	// Refused here, not by the link layer: nothing was lost unanswered.
	if n := c.NoReplyDropped(); n != 0 {
		t.Errorf("NoReplyDropped %d, want 0", n)
	}
	check()
}

func within[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
	var zero T
	return zero
}

// TestC11UnbalancedReceiveEndsWithClose (row C11 of the callback matrix):
// in unbalanced transmission the poller waits for room in the Handler's
// queue; while the Handler is held and the queue is full, Close ends that
// wait, and returns once the Handler is released.
func TestC11UnbalancedReceiveEndsWithClose(t *testing.T) {
	check := leakcheck.Check(t)
	a, b := net.Pipe()
	defer func() { _ = b.Close() }()
	p := iec101.DefaultParams()
	hold, release := make(chan struct{}), make(chan struct{})
	first := true
	c, err := New(a, Config{Params: p, LinkAddr: 3, RetryInterval: time.Hour, Handler: func(*asdu.ASDU) {
		if first {
			first = false
			close(hold)
			<-release
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := asdu.New(asdu.CauseSpontaneous, 5, asdu.SinglePoint{IOA: 1, Value: true}).Encode(p.ASDU)
	if err != nil {
		t.Fatal(err)
	}
	c.receive(raw)
	within(t, hold, "the Handler to block")
	for range cap(c.handled) {
		c.receive(raw)
	}
	waiting := make(chan struct{})
	go func() { c.receive(raw); close(waiting) }() // the queue is full
	closed := make(chan error, 1)
	go func() { closed <- c.Close() }()
	within(t, waiting, "the wait for room to end with Close")
	close(release)
	if err := within(t, closed, "Close"); err != nil {
		t.Fatal(err)
	}
	check()
}
