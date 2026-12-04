// SPDX-License-Identifier: MIT

package e2e_test

import (
	"context"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/client"
	"github.com/otfabric/go-iec60870-5/iec104/internal/testutil"
	"github.com/otfabric/go-iec60870-5/iec104/server"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
)

// C8 (concurrency.md): an observer that blocks during a state change
// holds only its own goroutine. The change is committed and readable
// meanwhile, the connection serves other callers, and once the observer
// returns the outcome is what it would have been without it.

// The client's state handler held when "started" is told: State reports
// the change, and once it returns the connection serves. (The
// handler may run on the connection's dispatcher, whose deliveries wait
// for it meanwhile: WithStateHandler asks it to return soon.)
func TestC8ClientStateHandlerHeldDuringStart(t *testing.T) {
	leakcheck.Bubble(t, 30*time.Second, func(t *testing.T) {
		got := make(chan struct{}, 1)
		entered, release := make(chan struct{}), make(chan struct{})
		srv, ln := c11Server(t)
		c, err := client.New("station:2404", client.WithDialer(ln), client.WithParams(testutil.Params()),
			client.WithHandler(client.HandlerFunc(func(*asdu.ASDU) { got <- struct{}{} })),
			client.WithStateHandler(func(st iec104.State, _ error) {
				if st == iec104.StateStarted {
					close(entered)
					<-release
				}
			}))
		if err != nil {
			t.Fatal(err)
		}
		connected := make(chan error, 1)
		go func() { connected <- c.Connect(context.Background()) }()
		<-entered
		if st := c.State(); st != iec104.StateStarted {
			t.Errorf("State = %v while the state handler is held, want started", st)
		}
		close(release)
		if err := <-connected; err != nil {
			t.Errorf("Connect: %v", err)
		}
		if err := c.Send(context.Background(), asdu.New(asdu.CauseActivation, 1, asdu.SingleCommand{IOA: 1})); err != nil {
			t.Errorf("Send after the state handler returned: %v", err)
		}
		<-got
		if err := c.Close(); err != nil {
			t.Error(err)
		}
		_ = srv.Close()
	})
}

// The group's switch handler held when a connection becomes the active
// one: Active reports it, and the group sends through it.
func TestC8GroupSwitchHandlerHeld(t *testing.T) {
	leakcheck.Bubble(t, 30*time.Second, func(t *testing.T) {
		entered, release := make(chan *client.Client, 1), make(chan struct{})
		got := make(chan struct{}, 1)
		srv, ln := c11Server(t)
		g, err := client.NewGroup([]string{"a:2404", "b:2404"}, client.WithDialer(ln), client.WithParams(testutil.Params()),
			client.WithHandler(client.HandlerFunc(func(*asdu.ASDU) {
				select {
				case got <- struct{}{}:
				default:
				}
			})),
			client.WithSwitchHandler(func(active *client.Client) {
				if active != nil {
					select {
					case entered <- active:
						<-release
					default:
					}
				}
			}))
		if err != nil {
			t.Fatal(err)
		}
		c11Connect(g.Connect)
		active := <-entered
		if g.Active() != active {
			t.Errorf("Active = %v while the switch handler is held, want the client it was told", g.Active())
		}
		if err := g.Send(context.Background(), asdu.New(asdu.CauseActivation, 1, asdu.SingleCommand{IOA: 1})); err != nil {
			t.Errorf("Send while the switch handler is held: %v", err)
		}
		<-got
		close(release)
		if err := g.Close(); err != nil {
			t.Error(err)
		}
		_ = srv.Close()
	})
}

// The server's Observer held when a connection is opened: Sessions lists
// the session meanwhile, and once the observer returns the session serves
// as without it.
func TestC8ServerObserverHeldWhenAConnectionOpens(t *testing.T) {
	leakcheck.Bubble(t, 30*time.Second, func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		got := make(chan struct{}, 1)
		srv, err := server.New(server.HandlerFunc(func(s *server.Session, a *asdu.ASDU) {
			_ = s.Send(s.Context(), asdu.New(asdu.CauseSpontaneous, a.CommonAddr, asdu.SinglePoint{IOA: 1, Value: true}))
		}), server.WithParams(testutil.Params()), server.WithObserver(server.Observer{
			Connection: func(e server.ConnectionEvent) {
				if e.Kind == server.ConnectionOpened {
					close(entered)
					<-release
				}
			},
		}))
		if err != nil {
			t.Fatal(err)
		}
		ln := newPipeListener()
		go func() { _ = srv.Serve(ln) }()
		c, err := client.New("station:2404", client.WithDialer(ln), client.WithParams(testutil.Params()),
			client.WithHandler(client.HandlerFunc(func(*asdu.ASDU) { got <- struct{}{} })))
		if err != nil {
			t.Fatal(err)
		}
		connected := make(chan error, 1)
		go func() { connected <- c.Connect(context.Background()) }()
		<-entered
		if n := len(srv.Sessions()); n != 1 {
			t.Errorf("%d sessions while the observer is held, want 1", n)
		}
		close(release)
		if err := <-connected; err != nil {
			t.Fatal(err)
		}
		if err := c.Send(context.Background(), asdu.New(asdu.CauseActivation, 1, asdu.SingleCommand{IOA: 1})); err != nil {
			t.Fatal(err)
		}
		<-got
		_ = c.Close()
		if err := srv.Close(); err != nil {
			t.Error(err)
		}
		_ = ln.Close()
	})
}

// C3 (concurrency.md): the server's Handler calls the client, and the
// client's Handler and state handler call the server (Sessions and
// Broadcast), at the same time: no lock-order inversion (a deadlock ends
// the bubble), and every ASDU is delivered.
func TestC3CallbacksCallTheOtherStation(t *testing.T) {
	leakcheck.Bubble(t, 30*time.Second, func(t *testing.T) {
		var c *client.Client
		var srv *server.Server
		ready := make(chan struct{})
		got := make(chan struct{}, 16)
		var err error
		srv, err = server.New(server.HandlerFunc(func(s *server.Session, a *asdu.ASDU) {
			<-ready
			_ = c.State()
			_ = s.Send(s.Context(), asdu.New(asdu.CauseSpontaneous, a.CommonAddr, asdu.SinglePoint{IOA: 1, Value: true}))
		}), server.WithParams(testutil.Params()))
		if err != nil {
			t.Fatal(err)
		}
		ln := newPipeListener()
		go func() { _ = srv.Serve(ln) }()
		c, err = client.New("station:2404", client.WithDialer(ln), client.WithParams(testutil.Params()),
			client.WithStateHandler(func(iec104.State, error) {
				<-ready
				_ = srv.Sessions()
			}),
			client.WithHandler(client.HandlerFunc(func(a *asdu.ASDU) {
				if a.Cause == asdu.CauseSpontaneous {
					_ = srv.Sessions()
					// background: the broadcast must not trigger another one
					_, _ = srv.Broadcast(context.Background(), asdu.New(asdu.CauseBackground, 1, asdu.SinglePoint{IOA: 2}))
				}
				got <- struct{}{}
			})))
		if err != nil {
			t.Fatal(err)
		}
		close(ready)
		if err := c.Connect(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := c.Send(context.Background(), asdu.New(asdu.CauseActivation, 1, asdu.SingleCommand{IOA: 1})); err != nil {
			t.Fatal(err)
		}
		<-got // the answer, whose Handler broadcasts
		<-got // the broadcast
		if err := c.Close(); err != nil {
			t.Error(err)
		}
		if err := srv.Close(); err != nil {
			t.Error(err)
		}
		_ = ln.Close()
	})
}
