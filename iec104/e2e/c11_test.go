// SPDX-License-Identifier: MIT

package e2e_test

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/client"
	"github.com/otfabric/go-iec60870-5/iec104/internal/testutil"
	"github.com/otfabric/go-iec60870-5/iec104/server"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
)

// C11 (concurrency.md): Shutdown with an ended context, or Close from the
// held callback itself, returns while one callback is held, and leaves
// exactly that callback's goroutine: no goroutine of the server, of a
// session, of a client, of a group or of the close remains. After the
// callback returns none is left. The test closes the other side.

// TestC11ServerLeavesOnlyTheHeldCallback holds the server's Handler.
// The other callback that calls Close is the accept filter of a second
// connection.
func TestC11ServerLeavesOnlyTheHeldCallback(t *testing.T) {
	c11Ways(t, leakcheck.AllWays, func(t *testing.T, how string) {
		before := leakcheck.Take()
		h := leakcheck.NewHeld(t, how)
		var srv *server.Server
		var closeInFilter atomic.Bool
		closed := make(chan struct{})
		srv, err := server.New(server.HandlerFunc(func(*server.Session, *asdu.ASDU) { h.Enter() }),
			server.WithParams(testutil.Params()),
			server.WithAccept(func(net.Addr) bool {
				if closeInFilter.Load() {
					if err := srv.Close(); err != nil {
						t.Errorf("Close from the accept filter: %v", err)
					}
					close(closed)
				}
				return true
			}))
		if err != nil {
			t.Fatal(err)
		}
		h.SetStation(srv)
		ln := newPipeListener()
		go func() { _ = srv.Serve(ln) }()
		c := c11Client(t, ln, nil)
		if err := c.Send(context.Background(), asdu.New(asdu.CauseActivation, 1, asdu.SingleCommand{IOA: 1})); err != nil {
			t.Fatal(err)
		}
		var second net.Conn
		h.Other = func() {
			closeInFilter.Store(true)
			var err error
			if second, err = ln.DialContext(context.Background(), "pipe", "station"); err != nil {
				t.Fatal(err)
			}
			<-closed
		}
		h.Run(before, srv, func() {
			_ = c.Close()
			_ = ln.Close()
			if second != nil {
				_ = second.Close()
			}
		})
	})
}

// TestC11ClientLeavesOnlyTheHeldCallback holds the client's Handler.
func TestC11ClientLeavesOnlyTheHeldCallback(t *testing.T) {
	c11Ways(t, leakcheck.Ways, func(t *testing.T, how string) {
		before := leakcheck.Take()
		h := leakcheck.NewHeld(t, how)
		srv, ln := c11Server(t)
		c := c11Client(t, ln, h, client.WithHandler(client.HandlerFunc(func(*asdu.ASDU) { h.Enter() })))
		if err := c.Send(context.Background(), asdu.New(asdu.CauseActivation, 1, asdu.SingleCommand{IOA: 1})); err != nil {
			t.Fatal(err)
		}
		h.Run(before, c, func() { _ = srv.Close() })
	})
}

// TestC11ClientLeavesOnlyTheHeldStateHandler holds the client's state
// handler; the close reports "disconnected" after the held call returns.
func TestC11ClientLeavesOnlyTheHeldStateHandler(t *testing.T) {
	c11Ways(t, leakcheck.Ways, func(t *testing.T, how string) {
		before := leakcheck.Take()
		h := leakcheck.NewHeld(t, how)
		srv, ln := c11Server(t)
		c, err := client.New("station:2404", client.WithDialer(ln), client.WithParams(testutil.Params()),
			client.WithStateHandler(func(st iec104.State, _ error) {
				if st == iec104.StateStarted {
					h.Enter()
				}
			}))
		if err != nil {
			t.Fatal(err)
		}
		h.SetStation(c)
		// Connect tells the state on its own goroutine, which becomes
		// the held callback's.
		go c11Connect(c.Connect)
		h.Run(before, c, func() { _ = srv.Close() })
	})
}

// TestC11GroupLeavesOnlyTheHeldSwitchHandler holds the group's switch
// handler. The other callback that calls Close is the active connection's
// Handler.
func TestC11GroupLeavesOnlyTheHeldSwitchHandler(t *testing.T) {
	c11Ways(t, leakcheck.AllWays, func(t *testing.T, how string) {
		before := leakcheck.Take()
		h := leakcheck.NewHeld(t, how)
		srv, ln := c11Server(t)
		var g *client.Group
		closed := make(chan struct{})
		var once sync.Once
		g, err := client.NewGroup([]string{"a:2404", "b:2404"}, client.WithDialer(ln), client.WithParams(testutil.Params()),
			client.WithHandler(client.HandlerFunc(func(*asdu.ASDU) {
				if how == leakcheck.FromOther {
					once.Do(func() {
						if err := g.Close(); err != nil {
							t.Errorf("Close from the Handler: %v", err)
						}
						close(closed)
					})
				}
			})),
			client.WithSwitchHandler(func(active *client.Client) {
				if active != nil {
					h.Enter()
				}
			}))
		if err != nil {
			t.Fatal(err)
		}
		h.SetStation(g)
		c11Connect(g.Connect)
		h.Other = func() {
			if err := g.Send(context.Background(), asdu.New(asdu.CauseActivation, 1, asdu.SingleCommand{IOA: 1})); err != nil {
				t.Fatal(err)
			}
			<-closed
		}
		h.Run(before, g, func() { _ = srv.Close() })
	})
}

func c11Ways(t *testing.T, ways []string, f func(t *testing.T, how string)) {
	for _, how := range ways {
		t.Run(how, func(t *testing.T) {
			leakcheck.Bubble(t, 30*time.Second, func(t *testing.T) { f(t, how) })
		})
	}
}

// c11Server serves a station that answers every ASDU with a spontaneous
// one.
func c11Server(t *testing.T) (*server.Server, *pipeListener) {
	t.Helper()
	srv, err := server.New(server.HandlerFunc(func(s *server.Session, a *asdu.ASDU) {
		_ = s.Send(s.Context(), asdu.New(asdu.CauseSpontaneous, a.CommonAddr, asdu.SinglePoint{IOA: 1, Value: true}))
	}), server.WithParams(testutil.Params()))
	if err != nil {
		t.Fatal(err)
	}
	ln := newPipeListener()
	go func() { _ = srv.Serve(ln) }()
	return srv, ln
}

// c11Client connects a client through ln; h, if not nil, closes it.
func c11Client(t *testing.T, ln *pipeListener, h *leakcheck.Held, opts ...client.Option) *client.Client {
	t.Helper()
	c, err := client.New("station:2404", append([]client.Option{client.WithDialer(ln), client.WithParams(testutil.Params())}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	if h != nil {
		h.SetStation(c)
	}
	c11Connect(c.Connect)
	return c
}

// c11Connect connects. Connect waits for the state handler (the switch
// handler) to be told, which the test may hold: then it returns when its
// context ends, a second of the bubble's fake time.
func c11Connect(connect func(context.Context) error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = connect(ctx)
}
