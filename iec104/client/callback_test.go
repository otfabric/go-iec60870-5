// SPDX-License-Identifier: MIT

package client_test

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/asdu"
	iec104 "github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/client"
	"github.com/otfabric/go-iec60870-5/iec104/internal/testutil"
	"github.com/otfabric/go-iec60870-5/iec104/server"
	"github.com/otfabric/go-iec60870-5/internal/lane"
	"github.com/otfabric/go-iec60870-5/telecontrol"
)

// stopValue is what a test callback ends with when it does not return
// normally.
const stopValue = "test callback stopped"

type notice struct {
	state iec104.State
	err   error
}

// stopWith ends a test callback: with a panic, or by ending its goroutine
// (runtime.Goexit).
var stopWith = map[string]func(){
	"panic":  func() { panic(stopValue) },
	"Goexit": runtime.Goexit,
}

// A Handler, state handler, start handler or ended handler that does not
// return normally (a panic, or runtime.Goexit) is logged and closes the
// client: the state handler is told "disconnected" with an error that
// wraps ErrClosed and names the callback (and ErrCallbackExited for
// runtime.Goexit), Close returns, and the test process goes on.
func TestCallbackThatDoesNotReturnNormally(t *testing.T) {
	for how, stop := range stopWith {
		t.Run(how, func(t *testing.T) { testCallbackThatDoesNotReturnNormally(t, how, stop) })
	}
}

func testCallbackThatDoesNotReturnNormally(t *testing.T, how string, stop func()) {
	spontaneous := server.WithStateHandler(func(s *server.Session, state iec104.State, _ error) {
		if state == iec104.StateStarted {
			_ = s.Send(context.Background(), asdu.New(asdu.CauseSpontaneous, 1, asdu.SinglePoint{IOA: 1, Value: true}))
		}
	})
	for _, tc := range []struct {
		name string
		opts func(notices chan<- notice) []client.Option
		// trigger, when set, makes the callback run once the client is
		// connected.
		trigger func(c *client.Client)
	}{
		{"Handler", func(notices chan<- notice) []client.Option {
			return []client.Option{
				client.WithHandler(client.HandlerFunc(func(*asdu.ASDU) { stop() })),
				client.WithStateHandler(func(s iec104.State, err error) { notices <- notice{s, err} }),
			}
		}, nil},
		{"state handler", func(notices chan<- notice) []client.Option {
			return []client.Option{client.WithStateHandler(func(s iec104.State, err error) {
				notices <- notice{s, err}
				if s == iec104.StateStarted {
					stop()
				}
			})}
		}, nil},
		{"Dialer", func(notices chan<- notice) []client.Option {
			return []client.Option{
				client.WithDialer(dialFn(func(context.Context, string, string) (net.Conn, error) { stop(); return nil, nil })),
				client.WithStateHandler(func(s iec104.State, err error) { notices <- notice{s, err} }),
			}
		}, nil},
		{"start handler", func(notices chan<- notice) []client.Option {
			return []client.Option{
				client.WithStartHandler(func(context.Context, *client.Client) { stop() }),
				client.WithStateHandler(func(s iec104.State, err error) { notices <- notice{s, err} }),
			}
		}, nil},
		{"ended handler", func(notices chan<- notice) []client.Option {
			return []client.Option{
				client.WithEndedHandler(func(telecontrol.Ended) { stop() }),
				client.WithStateHandler(func(s iec104.State, err error) { notices <- notice{s, err} }),
			}
		}, func(c *client.Client) {
			// A command the station answers after its deadline.
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			_ = c.Command(ctx, stationCA, asdu.SingleCommand{IOA: ioaSlow})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newStation(t, spontaneous)
			var mu sync.Mutex
			var logs bytes.Buffer
			notices := make(chan notice, 64)
			opts := append(tc.opts(notices), client.WithLogger(iec60870.NewStdLogger(log.New(writerFunc(func(p []byte) (int, error) {
				mu.Lock()
				defer mu.Unlock()
				return logs.Write(p)
			}), "", 0))))
			// The state handler may stop the client before Connect returns,
			// so Connect may end with ErrClosed, or not return at all when
			// the callback ends Connect's goroutine; the notices below still
			// apply. The callbacks run on goroutines of their own here: one
			// may end the goroutine it runs on.
			opts = append([]client.Option{client.WithParams(testutil.Params()), client.WithRequestTimeout(3 * time.Second)}, opts...)
			c, err := client.New(st.addr, opts...)
			if err != nil {
				t.Fatal(err)
			}
			connected := make(chan error, 1)
			go func() { connected <- c.Connect(context.Background()) }()
			if tc.trigger != nil {
				if err := <-connected; err != nil {
					t.Fatalf("Connect: %v", err)
				}
				go tc.trigger(c)
			}
			for {
				var n notice
				select {
				case n = <-notices:
				case <-time.After(10 * time.Second):
					t.Fatal("the client was not closed")
				}
				if n.state != iec104.StateDisconnected {
					continue
				}
				if !errors.Is(n.err, iec104.ErrClosed) || !strings.Contains(n.err.Error(), tc.name) {
					t.Errorf("disconnected with %v, want ErrClosed naming the %s", n.err, tc.name)
				}
				if exited := errors.Is(n.err, iec104.ErrCallbackExited); exited != (how == "Goexit") {
					t.Errorf("disconnected with %v: wraps ErrCallbackExited %v", n.err, exited)
				}
				break
			}
			within(t, "Close", func() { _ = c.Close() })
			if s := c.State(); s != iec104.StateDisconnected {
				t.Errorf("state %s", s)
			}
			lane.Settle()
			mu.Lock()
			text := logs.String()
			mu.Unlock()
			if how == "Goexit" {
				if !strings.Contains(text, "callback ended its goroutine") {
					t.Errorf("no log entry:\n%s", text)
				}
			} else if !strings.Contains(text, "did not return normally") || !strings.Contains(text, "goroutine ") {
				t.Errorf("no log entry with the stack:\n%s", text)
			}
		})
	}
}

type writerFunc func(p []byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// A switch handler that does not return normally (a panic, or
// runtime.Goexit) closes its group: every connection ends, and the group
// refuses what follows with ErrClosed.
func TestSwitchHandlerThatDoesNotReturnNormally(t *testing.T) {
	for how, stop := range stopWith {
		t.Run(how, func(t *testing.T) { testSwitchHandlerThatDoesNotReturnNormally(t, stop) })
	}
}

func testSwitchHandlerThatDoesNotReturnNormally(t *testing.T, stop func()) {
	a := orderingServe(t, server.HandlerFunc(confirming))
	b := orderingServe(t, server.HandlerFunc(confirming))
	disconnected := make(chan struct{}, 2)
	g, err := client.NewGroup([]string{a, b}, client.WithParams(testutil.Params()),
		client.WithReconnect(client.Reconnect{MinDelay: 20 * time.Millisecond, MaxDelay: 50 * time.Millisecond}),
		client.WithSwitchHandler(func(active *client.Client) {
			if active != nil {
				stop()
			}
		}),
		client.WithStateHandler(func(s iec104.State, _ error) {
			if s == iec104.StateDisconnected {
				disconnected <- struct{}{}
			}
		}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// The switch handler runs before Connect returns, and closes the group.
	if err := g.Connect(ctx); err != nil && !errors.Is(err, iec104.ErrClosed) {
		t.Fatal(err)
	}
	for range 2 {
		select {
		case <-disconnected:
		case <-time.After(10 * time.Second):
			t.Fatal("the group did not close its connections")
		}
	}
	for _, c := range g.Clients() {
		if c.State() != iec104.StateDisconnected {
			t.Errorf("%s is %s after the switch handler stopped the group", c.Addr(), c.State())
		}
	}
	if err := g.Switchover(context.Background()); !errors.Is(err, iec104.ErrClosed) {
		t.Errorf("Switchover: %v, want ErrClosed", err)
	}
	within(t, "Group.Close", func() { _ = g.Close() })
}

// A Dialer that ends the goroutine of a group's dial (runtime.Goexit)
// stops that connection, as one that panics does, and Group.Close
// returns.
func TestGroupDialerThatEndsItsGoroutine(t *testing.T) {
	a := orderingServe(t, server.HandlerFunc(confirming))
	exited := make(chan struct{}, 4)
	g, err := client.NewGroup([]string{a, a}, client.WithParams(testutil.Params()),
		client.WithDialer(dialFn(func(context.Context, string, string) (net.Conn, error) {
			runtime.Goexit()
			return nil, nil
		})),
		client.WithStateHandler(func(s iec104.State, err error) {
			if s == iec104.StateDisconnected && errors.Is(err, iec104.ErrCallbackExited) {
				exited <- struct{}{}
			}
		}))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	go func() { _ = g.Connect(ctx) }()
	for range 2 {
		select {
		case <-exited:
		case <-time.After(10 * time.Second):
			t.Fatal("a connection whose Dialer ended its goroutine was not stopped")
		}
	}
	within(t, "Group.Close", func() { _ = g.Close() })
}

// A Handler that ends its goroutine (runtime.Goexit) while more process
// data is queued for it than the queue holds stops the client: the rest is
// discarded, the link does not wait for room, and Close returns.
func TestHandlerThatEndsItsGoroutineWithMoreQueued(t *testing.T) {
	var sent atomic.Int32
	st := newStation(t, server.WithStateHandler(func(s *server.Session, state iec104.State, _ error) {
		if state == iec104.StateStarted {
			go func() {
				for i := range 600 {
					if s.Send(context.Background(), asdu.New(asdu.CauseSpontaneous, 1, asdu.SinglePoint{IOA: asdu.IOA(i + 1), Value: true})) != nil {
						return
					}
					sent.Add(1)
				}
			}()
		}
	}))
	stopped := make(chan error, 4)
	c, err := client.New(st.addr, client.WithParams(testutil.Params()),
		client.WithHandler(client.HandlerFunc(func(*asdu.ASDU) {
			// More is queued behind this one: the station has sent it, and
			// the client acknowledges what it queued.
			for deadline := time.Now().Add(5 * time.Second); sent.Load() < 100 && time.Now().Before(deadline); {
				time.Sleep(time.Millisecond)
			}
			runtime.Goexit()
		})),
		client.WithStateHandler(func(s iec104.State, err error) {
			if s == iec104.StateDisconnected {
				stopped <- err
			}
		}))
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = c.Connect(context.Background()) }()
	select {
	case err := <-stopped:
		if !errors.Is(err, iec104.ErrCallbackExited) || !strings.Contains(err.Error(), "Handler") {
			t.Errorf("disconnected with %v, want ErrCallbackExited naming the Handler", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the client was not stopped")
	}
	within(t, "Close", func() { _ = c.Close() })
}

// A Dialer that ends the goroutine of the reconnect loop (runtime.Goexit)
// stops the client, which no longer reconnects, and Close returns.
func TestDialerThatEndsTheReconnectLoop(t *testing.T) {
	st := newStation(t)
	var dials atomic.Int32
	stopped := make(chan error, 4)
	c, err := client.New(st.addr, client.WithParams(testutil.Params()),
		client.WithReconnect(client.Reconnect{MinDelay: time.Millisecond, MaxDelay: 10 * time.Millisecond}),
		client.WithDialer(dialFn(func(ctx context.Context, n, a string) (net.Conn, error) {
			if dials.Add(1) > 1 {
				runtime.Goexit()
			}
			return (&net.Dialer{}).DialContext(ctx, n, a)
		})),
		client.WithStateHandler(func(s iec104.State, err error) {
			if s == iec104.StateDisconnected {
				stopped <- err
			}
		}))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, s := range st.Sessions() {
		_ = s.Close()
	}
	select {
	case err := <-stopped:
		if !errors.Is(err, iec104.ErrCallbackExited) || !strings.Contains(err.Error(), "Dialer") {
			t.Errorf("disconnected with %v, want ErrCallbackExited naming the Dialer", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the client was not stopped")
	}
	if n := dials.Load(); n != 2 {
		t.Errorf("%d dials, want 2: the client reconnected after its Dialer ended the loop", n)
	}
	within(t, "Close", func() { _ = c.Close() })
}
