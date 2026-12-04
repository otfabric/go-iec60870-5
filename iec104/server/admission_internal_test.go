// SPDX-License-Identifier: MIT

package server

import (
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/iec104/internal/testutil"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
)

// Rows C1, C5, C7 and C11 of the callback matrix (TESTING.md) for the
// admission of connections: every accepted connection is counted before
// the accept filter runs, a connection beyond the bound is closed at once,
// and Close closes the connections still in admission and keeps them
// counted until their goroutines end.

// admissionRig is a server whose accept filter blocks on a gate, with the
// events of its observer.
type admissionRig struct {
	srv     *Server
	addr    string
	served  chan error
	entered chan net.Addr
	gate    chan struct{}
	events  chan ConnectionEvent
}

func newAdmissionRig(t *testing.T, opts ...Option) *admissionRig {
	t.Helper()
	r := &admissionRig{served: make(chan error, 1), entered: make(chan net.Addr, 64), gate: make(chan struct{}),
		events: make(chan ConnectionEvent, 64)}
	opts = append([]Option{WithParams(testutil.Params()), WithLogger(iec60870.NopLogger()),
		WithAccept(func(remote net.Addr) bool {
			r.entered <- remote
			<-r.gate
			return true
		}),
		WithObserver(Observer{Connection: func(ev ConnectionEvent) { r.events <- ev }}),
	}, opts...)
	srv, err := New(nil, opts...)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r.srv, r.addr = srv, ln.Addr().String()
	go func() { r.served <- srv.Serve(ln) }()
	return r
}

func (r *admissionRig) dial(t *testing.T) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", r.addr)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// closedByServer waits until the server has closed c.
func closedByServer(t *testing.T, c net.Conn, what string) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second)) // bounds a hang only
	if _, err := c.Read(make([]byte, 1)); err == nil || errors.Is(err, errDeadline) {
		t.Fatalf("%s: not closed by the server: %v", what, err)
	}
}

var errDeadline = errors.New("i/o timeout")

func (r *admissionRig) admitting() int {
	r.srv.mu.Lock()
	defer r.srv.mu.Unlock()
	return len(r.srv.admitting)
}

func recvEvent(t *testing.T, ch <-chan ConnectionEvent) ConnectionEvent {
	t.Helper()
	select {
	case ev := <-ch:
		return ev
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for a connection event")
		return ConnectionEvent{}
	}
}

// TestC5AdmissionBoundBeforeTheAcceptFilter: with every admission unit
// held by a blocked accept filter, further connections are closed at once,
// without a goroutine of their own and without the filter, and reported as
// RejectAdmissionLimit; with WithMaxSessions the connections in admission
// count against it as well, and those refused are reported as
// RejectSessionLimit. Close then closes the connections in the
// filter and returns; they stay counted until the filter returns, and a
// late allow opens no session (C7, C11).
func TestC5AdmissionBoundBeforeTheAcceptFilter(t *testing.T) {
	for name, tc := range map[string]struct {
		opt    Option
		reason RejectReason
		err    error
	}{
		"WithMaxPendingConnections": {WithMaxPendingConnections(2), RejectAdmissionLimit, errAdmissionLimit},
		"WithMaxSessions":           {WithMaxSessions(2), RejectSessionLimit, errSessionLimit},
	} {
		t.Run(name, func(t *testing.T) {
			check := leakcheck.Check(t)
			// Every connection comes from 127.0.0.1: its share is the
			// whole bound here (admission_share_internal_test.go tests
			// the share).
			r := newAdmissionRig(t, tc.opt, WithMaxPendingPerAddress(2))
			held := []net.Conn{r.dial(t), r.dial(t)}
			<-r.entered
			<-r.entered
			for range 5 {
				c := r.dial(t)
				closedByServer(t, c, "a connection beyond the bound")
				_ = c.Close()
			}
			ev := recvEvent(t, r.events)
			if ev.Kind != ConnectionRejected || ev.Reason != tc.reason || !errors.Is(ev.Err, tc.err) ||
				ev.SessionID != 0 || ev.Remote != nil {
				t.Fatalf("event %+v, want %v without a session or a remote address", ev, tc.reason)
			}
			select {
			case remote := <-r.entered:
				t.Fatalf("the filter ran for %v beyond the bound", remote)
			default:
			}
			if n := r.admitting(); n != 2 {
				t.Fatalf("%d connections counted in admission, want 2", n)
			}

			if err := r.srv.Close(); err != nil {
				t.Fatal(err)
			}
			if err := <-r.served; !errors.Is(err, ErrServerClosed) {
				t.Fatalf("Serve: %v", err)
			}
			for _, c := range held {
				closedByServer(t, c, "a connection in the filter after Close")
				_ = c.Close()
			}
			if n := r.admitting(); n != 2 {
				t.Fatalf("after Close: %d connections counted in admission, want the 2 in the filter", n)
			}
			close(r.gate) // the filter allows, late
			// More batches of the refusals may come first.
			for closed := 0; closed < 2; {
				switch ev := recvEvent(t, r.events); ev.Reason {
				case tc.reason:
				case RejectServerClosed:
					closed++
				default:
					t.Fatalf("late allow: event %+v, want RejectServerClosed", ev)
				}
			}
			r.srv.mu.Lock()
			sessions := len(r.srv.sessions)
			r.srv.mu.Unlock()
			if sessions != 0 {
				t.Fatalf("%d sessions opened by a late allow", sessions)
			}
			check() // the filter goroutines ended; nothing else is left
			if n := r.admitting(); n != 0 {
				t.Fatalf("%d connections still counted after their goroutines ended", n)
			}
		})
	}
}

// TestC1AdmissionSessionsBeyondABlockedFilter: a filter that blocks for
// one connection holds one unit only: other connections are admitted and
// served, and the blocked one is released by Close.
func TestC1AdmissionSessionsBeyondABlockedFilter(t *testing.T) {
	check := leakcheck.Check(t)
	blocked := make(chan struct{})
	var once atomic.Bool
	entered := make(chan struct{}, 1)
	srv, err := New(nil, WithParams(testutil.Params()), WithLogger(iec60870.NopLogger()),
		WithMaxPendingConnections(2), WithMaxPendingPerAddress(2),
		WithAccept(func(net.Addr) bool {
			if once.CompareAndSwap(false, true) {
				entered <- struct{}{}
				<-blocked
			}
			return true
		}))
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	c1, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	<-entered
	// Further connections each take the one free unit and leave it again
	// when their session exists: they are served one after another.
	for range 3 {
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		// TESTFR act: a served connection answers with TESTFR con.
		if _, err := c.Write([]byte{0x68, 0x04, 0x43, 0x00, 0x00, 0x00}); err != nil {
			t.Fatal(err)
		}
		_ = c.SetReadDeadline(time.Now().Add(10 * time.Second)) // bounds a hang only
		buf := make([]byte, 6)
		if _, err := io.ReadFull(c, buf); err != nil || buf[2] != 0x83 {
			t.Fatalf("a connection beside the blocked filter was not served: % X, %v", buf, err)
		}
		_ = c.Close()
	}
	if err := srv.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-served; !errors.Is(err, ErrServerClosed) {
		t.Fatalf("Serve: %v", err)
	}
	closedByServer(t, c1, "the connection in the blocked filter")
	_ = c1.Close()
	close(blocked)
	check()
}

// TestMaxPendingConnectionsOption: a negative bound is refused; zero takes
// the default.
func TestMaxPendingConnectionsOption(t *testing.T) {
	if _, err := New(nil, WithMaxPendingConnections(-1)); err == nil {
		t.Fatal("a negative bound was accepted")
	}
	srv, err := New(nil)
	if err != nil {
		t.Fatal(err)
	}
	if srv.opts.maxPending != DefaultMaxPendingConnections {
		t.Fatalf("default %d", srv.opts.maxPending)
	}
	if RejectAdmissionLimit.String() != "admission limit" {
		t.Fatalf("String %q", RejectAdmissionLimit.String())
	}
}
