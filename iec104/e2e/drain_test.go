// SPDX-License-Identifier: MIT

package e2e_test

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/apci"
	"github.com/otfabric/go-iec60870-5/iec104/client"
	"github.com/otfabric/go-iec60870-5/iec104/internal/testutil"
	"github.com/otfabric/go-iec60870-5/iec104/server"
	"github.com/otfabric/go-iec60870-5/internal/lane"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
)

// drainGate holds every caller of wait until open.
type drainGate struct {
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func newDrainGate() *drainGate {
	return &drainGate{entered: make(chan struct{}), release: make(chan struct{})}
}

func (g *drainGate) wait() {
	g.once.Do(func() { close(g.entered) })
	<-g.release
}

// drainMetrics holds OnFrameReceived of an I-frame once armed: application
// code on the link engine.
type drainMetrics struct {
	iec104.NopMetrics
	armed atomic.Bool
	gate  *drainGate
}

func (m *drainMetrics) OnFrameReceived(_ net.Addr, f apci.Frame, _ int) {
	if m.armed.Load() && f.Format == apci.FormatI {
		m.gate.wait()
	}
}

// closeIsBounded calls stop, Close or Shutdown with no deadline of its
// own, while gate holds application code, and checks that it returns an
// [iec60870.ShutdownError] once the drain timeout has passed, in the
// bubble's fake time. Then it opens the gate.
func closeIsBounded(t *testing.T, gate *drainGate, stop func() error) {
	t.Helper()
	start := time.Now()
	done := make(chan error, 1)
	go func() { done <- stop() }()
	time.Sleep(iec60870.DefaultDrainTimeout + time.Second)
	select {
	case err := <-done:
		var se *iec60870.ShutdownError
		if !errors.As(err, &se) || !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("close with application code held = %v, want a ShutdownError wrapping context.DeadlineExceeded", err)
		}
	default:
		t.Errorf("close has not returned after %v while application code is held; the drain timeout is %v",
			time.Since(start), iec60870.DefaultDrainTimeout)
		gate.open()
		if err := <-done; err != nil {
			t.Logf("close after the release: %v", err)
		}
		return
	}
	gate.open()
}

// abandoning is a station that counts the callbacks its close left
// running.
type abandoning interface {
	Abandoned() int
	AbandonedTotal() uint64
}

// closesWithoutWaiting calls stop while gate holds Metrics and checks
// that it returns nil at once: the close does not wait for the lane. The
// held call is accounted: counted in AbandonedTotal, and in Abandoned
// until it returns.
func closesWithoutWaiting(t *testing.T, gate *drainGate, st abandoning, stop func() error) {
	t.Helper()
	start := time.Now()
	if err := stop(); err != nil || time.Since(start) != 0 {
		t.Errorf("close with Metrics held = %v after %v, want nil at once", err, time.Since(start))
	}
	if n, total := st.Abandoned(), st.AbandonedTotal(); n != 1 || total != 1 {
		t.Errorf("after the close, with Metrics held: Abandoned %d, AbandonedTotal %d; want 1 and 1", n, total)
	}
	gate.open()
	lane.Settle()
	if n, total := st.Abandoned(), st.AbandonedTotal(); n != 0 || total != 1 {
		t.Errorf("after the release: Abandoned %d, AbandonedTotal %d; want 0 and 1", n, total)
	}
}

func (g *drainGate) open() {
	select {
	case <-g.release:
	default:
		close(g.release)
	}
}

var drainCmd = asdu.New(asdu.CauseActivation, 1, asdu.SingleCommand{IOA: 1})

// Server.Close and Server.Shutdown(context.Background()) wait for a
// Handler that does not return at most the drain timeout, and not at all
// for Metrics, which run on a lane of their own.
func TestServerCloseIsBoundedWhileACallbackBlocks(t *testing.T) {
	for _, where := range []string{"Handler", "Metrics"} {
		for _, how := range []string{"Close", "Shutdown(Background)"} {
			t.Run(where+"/"+how, func(t *testing.T) {
				leakcheck.Bubble(t, 30*time.Second, func(t *testing.T) {
					gate := newDrainGate()
					m := &drainMetrics{gate: gate}
					opts := []server.Option{server.WithParams(testutil.Params())}
					h := func(*server.Session, *asdu.ASDU) {}
					if where == "Handler" {
						h = func(*server.Session, *asdu.ASDU) { gate.wait() }
					} else {
						opts = append(opts, server.WithMetrics(m))
					}
					srv, err := server.New(server.HandlerFunc(h), opts...)
					if err != nil {
						t.Fatal(err)
					}
					ln := newPipeListener()
					go func() { _ = srv.Serve(ln) }()
					c := c11Client(t, ln, nil)
					m.armed.Store(true)
					if err := c.Send(context.Background(), drainCmd); err != nil {
						t.Fatal(err)
					}
					<-gate.entered
					stop := srv.Close
					if how != "Close" {
						stop = func() error { return srv.Shutdown(context.Background()) }
					}
					if where == "Metrics" {
						closesWithoutWaiting(t, gate, srv, stop)
					} else {
						closeIsBounded(t, gate, stop)
					}
					_ = c.Close()
					_ = srv.Close()
					_ = ln.Close()
				})
			})
		}
	}
}

// Client.Close and Client.Shutdown(context.Background()) wait for the
// Handler or the state handler at most the drain timeout, and not at all
// for Metrics, which run on a lane of their own.
func TestClientCloseIsBoundedWhileACallbackBlocks(t *testing.T) {
	for _, where := range []string{"Handler", "state handler", "Metrics"} {
		for _, how := range []string{"Close", "Shutdown(Background)"} {
			t.Run(where+"/"+how, func(t *testing.T) {
				leakcheck.Bubble(t, 30*time.Second, func(t *testing.T) {
					gate := newDrainGate()
					srv, ln := c11Server(t)
					m := &drainMetrics{gate: gate}
					var opts []client.Option
					switch where {
					case "Handler":
						opts = append(opts, client.WithHandler(client.HandlerFunc(func(*asdu.ASDU) { gate.wait() })))
					case "state handler":
						opts = append(opts, client.WithStateHandler(func(st iec104.State, _ error) {
							if st == iec104.StateStarted {
								gate.wait()
							}
						}))
					default:
						opts = append(opts, client.WithMetrics(m))
					}
					c, err := client.New("station:2404", append([]client.Option{client.WithDialer(ln), client.WithParams(testutil.Params())}, opts...)...)
					if err != nil {
						t.Fatal(err)
					}
					if where == "state handler" {
						go c11Connect(c.Connect) // the state is told on Connect's goroutine
					} else {
						c11Connect(c.Connect)
						m.armed.Store(true)
						if err := c.Send(context.Background(), drainCmd); err != nil {
							t.Fatal(err)
						}
					}
					<-gate.entered
					stop := c.Close
					if how != "Close" {
						stop = func() error { return c.Shutdown(context.Background()) }
					}
					if where == "Metrics" {
						closesWithoutWaiting(t, gate, c, stop)
					} else {
						closeIsBounded(t, gate, stop)
					}
					_ = c.Close()
					_ = srv.Close()
					_ = ln.Close()
				})
			})
		}
	}
}

// WithDrainTimeout sets the bound of Close: for the server and for a
// group, whose switch handler is held.
func TestWithDrainTimeoutSetsTheBound(t *testing.T) {
	const bound = 1500 * time.Millisecond
	t.Run("server", func(t *testing.T) {
		leakcheck.Bubble(t, 30*time.Second, func(t *testing.T) {
			gate := newDrainGate()
			srv, err := server.New(server.HandlerFunc(func(*server.Session, *asdu.ASDU) { gate.wait() }),
				server.WithParams(testutil.Params()), server.WithDrainTimeout(bound))
			if err != nil {
				t.Fatal(err)
			}
			ln := newPipeListener()
			go func() { _ = srv.Serve(ln) }()
			c := c11Client(t, ln, nil)
			if err := c.Send(context.Background(), drainCmd); err != nil {
				t.Fatal(err)
			}
			<-gate.entered
			drainBound(t, bound, srv.Close)
			if n, total := srv.Abandoned(), srv.AbandonedTotal(); n != 1 || total != 1 {
				t.Errorf("Abandoned, AbandonedTotal = %d, %d with the Handler held, want 1, 1", n, total)
			}
			gate.open()
			if err := srv.Close(); err != nil {
				t.Errorf("Close after the release: %v", err)
			}
			if n := srv.Abandoned(); n != 0 {
				t.Errorf("Abandoned = %d once the close is complete, want 0", n)
			}
			_ = c.Close()
			_ = ln.Close()
		})
	})
	t.Run("group", func(t *testing.T) {
		leakcheck.Bubble(t, 30*time.Second, func(t *testing.T) {
			gate := newDrainGate()
			srv, ln := c11Server(t)
			g, err := client.NewGroup([]string{"a:2404", "b:2404"}, client.WithDialer(ln), client.WithParams(testutil.Params()),
				client.WithDrainTimeout(bound),
				client.WithSwitchHandler(func(active *client.Client) {
					if active != nil {
						gate.wait()
					}
				}))
			if err != nil {
				t.Fatal(err)
			}
			go c11Connect(g.Connect)
			<-gate.entered
			drainBound(t, bound, g.Close)
			if n, total := g.Abandoned(), g.AbandonedTotal(); n != 1 || total != 1 {
				t.Errorf("Abandoned, AbandonedTotal = %d, %d with the switch handler held, want 1, 1", n, total)
			}
			gate.open()
			if err := g.Close(); err != nil {
				t.Errorf("Close after the release: %v", err)
			}
			_ = srv.Close()
			_ = ln.Close()
		})
	})
}

// drainBound calls stop and checks that it returns an
// [iec60870.ShutdownError] counting one callback after exactly bound of
// the bubble's fake time.
func drainBound(t *testing.T, bound time.Duration, stop func() error) {
	t.Helper()
	start := time.Now()
	err := stop()
	if d := time.Since(start); d != bound {
		t.Errorf("Close returned after %v, want %v", d, bound)
	}
	var se *iec60870.ShutdownError
	if !errors.As(err, &se) || se.Running != 1 || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Close = %v, want a ShutdownError counting 1 callback", err)
	}
}
