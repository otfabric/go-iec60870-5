// SPDX-License-Identifier: MIT

package e2e

import (
	"context"
	"errors"
	"runtime"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec101"
	"github.com/otfabric/go-iec60870-5/iec101/client"
	"github.com/otfabric/go-iec60870-5/iec101/server"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
	"github.com/otfabric/go-iec60870-5/telecontrol"
)

// TestC10ClientCallbackGoexit (row C10 of the callback matrix): a client
// Handler, OnState or OnEnded that ends its goroutine with runtime.Goexit stops the
// client, as a panic does: Done is closed, Err wraps ErrClosed and
// ErrCallbackExited, requests fail with ErrClosed and nothing is left
// running. Before, the goroutine ended and the client went on without
// it: Done stayed open and Err was nil.
func TestC10ClientCallbackGoexit(t *testing.T) {
	for _, mode := range modes {
		t.Run(mode.String()+"/Handler", func(t *testing.T) {
			check := leakcheck.Check(t)
			c, s, _, _ := stations(t, mode, func(cc *client.Config, sc *server.Config) {
				cc.Handler = func(*asdu.ASDU) { runtime.Goexit() }
				sc.NoEndOfInit = true
			})
			if err := s.Send(asdu.New(asdu.CauseSpontaneous, ca, asdu.SinglePoint{IOA: 1, Value: true})); err != nil {
				t.Fatal(err)
			}
			clientExited(t, c)
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			check()
		})
		t.Run(mode.String()+"/OnState", func(t *testing.T) {
			check := leakcheck.Check(t)
			c, s, _, _ := stations(t, mode, func(cc *client.Config, _ *server.Config) {
				cc.OnState = func(st iec101.State, _ error) {
					if st == iec101.StateUp {
						runtime.Goexit()
					}
				}
			})
			clientExited(t, c)
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			check()
		})
		t.Run(mode.String()+"/OnEnded", func(t *testing.T) {
			check := leakcheck.Check(t)
			c, s, _, _ := stations(t, mode, func(cc *client.Config, _ *server.Config) {
				cc.AbandonTimeout = 10 * time.Millisecond
				cc.OnEnded = func(telecontrol.Ended) { runtime.Goexit() }
			})
			endRequest(c)
			clientExited(t, c)
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			check()
		})
	}
}

func clientExited(t *testing.T, c *client.Client) {
	t.Helper()
	recv(t, c.Done(), "the client to stop")
	if err := c.Err(); !errors.Is(err, iec101.ErrClosed) || !errors.Is(err, iec101.ErrCallbackExited) {
		t.Errorf("Err = %v, want ErrClosed and ErrCallbackExited", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	if err := c.Send(ctx, asdu.New(asdu.CauseActivation, ca, asdu.SingleCommand{IOA: 500, Select: true})); !errors.Is(err, iec101.ErrClosed) {
		t.Errorf("Send after the stop = %v, want ErrClosed", err)
	}
	if err := c.Close(); err != nil {
		t.Errorf("Close = %v", err)
	}
}

// TestC2SendFromTheClientHandler (row C2): in unbalanced transmission Send
// and SetDelay called from the client's Handler return ErrInHandler at
// once and send nothing: the poller that would send them waits for room in
// the Handler's queue. In balanced transmission the supervisor sends them
// and they are confirmed by the link layer, as before.
func TestC2SendFromTheClientHandler(t *testing.T) {
	for _, mode := range modes {
		t.Run(mode.String(), func(t *testing.T) {
			check := leakcheck.Check(t)
			type result struct{ send, delay error }
			got := make(chan result, 1)
			var c *client.Client
			ready := make(chan struct{})
			c, s, _, _ := stations(t, mode, func(cc *client.Config, sc *server.Config) {
				sc.NoEndOfInit = true
				cc.Handler = func(a *asdu.ASDU) {
					if a.Type != asdu.M_SP_NA_1 {
						return
					}
					<-ready
					ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
					defer cancel()
					var r result
					r.send = c.Send(ctx, asdu.New(asdu.CauseActivation, ca, asdu.TestCommand{}))
					r.delay = c.SetDelay(ctx, ca, 0)
					got <- r
				}
			})
			close(ready) // c is set
			if err := s.Send(asdu.New(asdu.CauseSpontaneous, ca, asdu.SinglePoint{IOA: 1, Value: true})); err != nil {
				t.Fatal(err)
			}
			r := recv(t, got, "the Handler's requests")
			if mode == iec101.ModeUnbalanced {
				if !errors.Is(r.send, iec101.ErrInHandler) || !errors.Is(r.delay, iec101.ErrInHandler) {
					t.Errorf("Send = %v, SetDelay = %v, want ErrInHandler", r.send, r.delay)
				}
			} else if r.send != nil || r.delay != nil {
				t.Errorf("Send = %v, SetDelay = %v, want nil", r.send, r.delay)
			}
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			check()
		})
	}
}
