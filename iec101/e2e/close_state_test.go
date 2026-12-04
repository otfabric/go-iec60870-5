// SPDX-License-Identifier: MIT

package e2e

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec101"
	"github.com/otfabric/go-iec60870-5/iec101/client"
	"github.com/otfabric/go-iec60870-5/iec101/server"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
)

// Row C4 of the callback matrix (TESTING.md) for the IEC 101 server: a
// Close called from OnState(StateClosed), the last call Close itself
// makes, returns instead of waiting for the call it runs in.

// TestC4CloseFromOnStateClosed: OnState calls Close when it is told
// StateClosed, on the goroutine of the outer Close. Both calls return, the
// outer one with the transport's result, StateClosed is reported once and
// nothing is left running.
func TestC4CloseFromOnStateClosed(t *testing.T) {
	for _, how := range closeHows {
		for _, mode := range modes {
			t.Run(how+"/"+mode.String(), func(t *testing.T) {
				check := leakcheck.Check(t)
				ready := make(chan struct{})
				nested := make(chan error, 1)
				var closedCalls atomic.Int32
				var s *server.Server
				c, s, _, sEnd := stations(t, mode, func(_ *client.Config, sc *server.Config) {
					sc.OnState = func(st iec101.State, _ error) {
						if st != iec101.StateClosed {
							return
						}
						closedCalls.Add(1)
						<-ready
						nested <- closeBy(how, s)
					}
				})
				close(ready) // s is set
				outer := make(chan error, 1)
				go func() { outer <- closeBy(how, s) }()
				if err := recv(t, nested, "Close from OnState(StateClosed)"); err != nil {
					t.Fatalf("nested Close = %v, want nil", err)
				}
				if err := recv(t, outer, "the outer Close"); err != nil {
					t.Fatalf("outer Close = %v", err)
				}
				if err := s.Close(); err != nil {
					t.Fatalf("Close after close = %v, want nil", err)
				}
				if n := closedCalls.Load(); n != 1 {
					t.Fatalf("StateClosed reported %d times, want 1", n)
				}
				if n := sEnd.closes.Load(); n != 1 {
					t.Fatalf("transport closed %d times, want 1", n)
				}
				if st := s.State(); st != iec101.StateClosed {
					t.Fatalf("State = %v", st)
				}
				if err := c.Close(); err != nil {
					t.Fatal(err)
				}
				check()
			})
		}
	}
}

// TestC4CloseAfterHandlerPanic: a Handler panics, so the server closes
// itself on a goroutine of its own; OnState(StateClosed) on that goroutine
// calls Close, which returns, and a later Close from the application
// returns as well. Err keeps the Handler's failure.
func TestC4CloseAfterHandlerPanic(t *testing.T) {
	for _, mode := range modes {
		t.Run(mode.String(), func(t *testing.T) {
			check := leakcheck.Check(t)
			ready := make(chan struct{})
			nested := make(chan error, 1)
			var s *server.Server
			c, s, _, _ := stations(t, mode, func(_ *client.Config, sc *server.Config) {
				sc.Handler = server.HandlerFunc(func(*server.Server, *asdu.ASDU) { panic(stopValue) })
				sc.OnState = func(st iec101.State, _ error) {
					if st == iec101.StateClosed {
						<-ready
						nested <- s.Close()
					}
				}
			})
			close(ready) // s is set
			ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
			defer cancel()
			// The server may close before its link acknowledges the frame.
			_ = c.Send(ctx, asdu.New(asdu.CauseActivation, ca, asdu.SingleCommand{IOA: 500, Select: true}))
			if err := recv(t, nested, "Close from OnState(StateClosed)"); err != nil {
				t.Fatalf("nested Close = %v, want nil", err)
			}
			recv(t, s.Done(), "the server to stop")
			if err := s.Close(); err != nil {
				t.Fatalf("Close after the stop = %v, want nil", err)
			}
			if err := s.Err(); !errors.Is(err, iec101.ErrClosed) {
				t.Fatalf("Err = %v, want ErrClosed", err)
			}
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
			check()
		})
	}
}

// closeHows are the two ways to close a station in the tests of a callback
// that closes it: Close, and Shutdown without a deadline, which returns at
// once from a callback as Close does.
var closeHows = []string{"Close", "Shutdown"}

// closeBy closes x the way how names.
func closeBy(how string, x interface {
	Close() error
	Shutdown(context.Context) error
}) error {
	if how == "Shutdown" {
		return x.Shutdown(context.Background())
	}
	return x.Close()
}
