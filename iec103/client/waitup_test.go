// SPDX-License-Identifier: MIT

package client

import (
	"context"
	"errors"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-iec60870-5/iec103"
	"github.com/otfabric/go-iec60870-5/link"
)

// A transport that is closed before the link ever came up: WaitUp returns the transport
// error at once instead of waiting for its context, Done is closed and Err reports the
// error; the client stops trying to initialize the link. WaitUp used to block until its
// context ended.
func TestWaitUpTransportClosedBeforeLinkUp(t *testing.T) {
	a, b := net.Pipe()
	_ = b.Close()
	c, err := New(a, Config{Link: link.Config{Timeout: 50 * time.Millisecond}, NoInitGI: true, NoInitTimeSync: true, LinkAddr: 3, RetryInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	begin := time.Now()
	err = c.WaitUp(ctx)
	if err == nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, iec103.ErrClosed) {
		t.Fatalf("WaitUp: %v, want the transport error", err)
	}
	if d := time.Since(begin); d > 2*time.Second {
		t.Errorf("WaitUp took %s", d)
	}
	select {
	case <-c.Done():
	default:
		t.Error("Done not closed")
	}
	if c.Err() == nil {
		t.Error("Err is nil")
	}
	if err := c.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		t.Logf("Close: %v", err)
	}
	if err := c.WaitUp(ctx); !errors.Is(err, iec103.ErrClosed) {
		t.Errorf("WaitUp after Close: %v, want ErrClosed", err)
	}
}

// Close while WaitUp waits: WaitUp returns ErrClosed, not the transport error Close
// itself causes. In a testing/synctest bubble, synctest.Wait returns once WaitUp is
// blocked.
func TestWaitUpCloseWhileWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := net.Pipe()
		defer func() { _ = b.Close() }()
		go func() { _, _ = discard(b) }()
		c, err := New(a, Config{Link: link.Config{Timeout: 50 * time.Millisecond}, NoInitGI: true, NoInitTimeSync: true, LinkAddr: 3, RetryInterval: 10 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- c.WaitUp(context.Background()) }()
		synctest.Wait()
		_ = c.Close()
		select {
		case err := <-done:
			if !errors.Is(err, iec103.ErrClosed) {
				t.Errorf("WaitUp: %v, want ErrClosed", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("WaitUp did not return after Close")
		}
	})
}

// upThenDown makes the changes setState makes when the link comes up, OnState(StateUp)
// returns, and the link goes down again, all before a waiting WaitUp runs again: the
// window WaitUp can wake into. Doing it under one hold of the lock makes the race
// deterministic.
func upThenDown(c *Client) {
	c.mu.Lock()
	defer c.mu.Unlock()
	up := c.upCh
	c.state, c.upTold = iec103.StateUp, true
	close(up)
	c.state, c.upTold = iec103.StateDown, false
	c.upCh = make(chan struct{})
}

// The link came up, OnState was told, and the link went down and the transport failed
// before WaitUp looked again: WaitUp returns nil, as OnState(StateUp) was told while it
// waited. It used to wait for the next up period and return the transport error.
func TestWaitUpReportsUpPeriodBeforeTransportFailed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := net.Pipe()
		go func() { _, _ = discard(b) }()
		c, err := New(a, Config{Link: link.Config{Timeout: 50 * time.Millisecond}, NoInitGI: true, NoInitTimeSync: true, LinkAddr: 3, RetryInterval: 10 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- c.WaitUp(ctx) }()
		synctest.Wait() // WaitUp waits for this up period
		upThenDown(c)
		_ = b.Close()
		<-c.pri.Done()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("WaitUp: %v, want nil: the link came up while it waited", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("WaitUp did not return")
		}
	})
}

// WaitUp called after an up period ended, then the transport fails: WaitUp returns the
// transport error, as no up period began while it waited.
func TestWaitUpAfterUpPeriodEndedReturnsTransportError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := net.Pipe()
		go func() { _, _ = discard(b) }()
		c, err := New(a, Config{Link: link.Config{Timeout: 50 * time.Millisecond}, NoInitGI: true, NoInitTimeSync: true, LinkAddr: 3, RetryInterval: 10 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		upThenDown(c)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- c.WaitUp(ctx) }()
		synctest.Wait()
		_ = b.Close()
		select {
		case err := <-done:
			if err == nil || errors.Is(err, iec103.ErrClosed) {
				t.Errorf("WaitUp: %v, want the transport error", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("WaitUp did not return")
		}
	})
}

// discard reads and drops what the client sends: a silent station.
func discard(c net.Conn) (int64, error) {
	buf := make([]byte, 256)
	var n int64
	for {
		k, err := c.Read(buf)
		n += int64(k)
		if err != nil {
			return n, err
		}
	}
}
