// SPDX-License-Identifier: MIT

package e2e_test

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/apci"
	"github.com/otfabric/go-iec60870-5/iec104/client"
	"github.com/otfabric/go-iec60870-5/iec104/internal/testutil"
	"github.com/otfabric/go-iec60870-5/iec104/server"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
)

// flushMetrics holds OnFrameReceived of an I-frame once armed (as
// drainMetrics), counts the U-frames received and records OnDisconnect,
// the last call a closed connection queues.
type flushMetrics struct {
	drainMetrics
	uFrames      atomic.Int64
	disconnected atomic.Bool
}

func (m *flushMetrics) OnFrameReceived(a net.Addr, f apci.Frame, n int) {
	if f.Format == apci.FormatU {
		m.uFrames.Add(1)
	}
	m.drainMetrics.OnFrameReceived(a, f, n)
}

func (m *flushMetrics) OnDisconnect(net.Addr, error) { m.disconnected.Store(true) }

// flusher is a client or a server: what a Flush is checked on.
type flusher interface {
	abandoning
	FlushObservations(ctx context.Context) error
	DroppedObservations() uint64
}

type flushCounts struct {
	dropped, total uint64
	abandoned      int
}

func countsOf(f flusher) flushCounts {
	return flushCounts{f.DroppedObservations(), f.AbandonedTotal(), f.Abandoned()}
}

// flushPair is a server and a client connected over a pipe, each with
// flushMetrics; the server answers every command with a spontaneous
// SinglePoint. got counts the commands the server handled, echoed the
// ASDUs the client received.
type flushPair struct {
	srv          *server.Server
	ln           *pipeListener
	c            *client.Client
	sm, cm       *flushMetrics
	got, echoed  atomic.Int64
	params       apci.Params
	gate         *drainGate
	closeAllOnce sync.Once
}

func newFlushPair(t *testing.T, p apci.Params) *flushPair {
	t.Helper()
	gate := newDrainGate()
	fp := &flushPair{params: p, gate: gate,
		sm: &flushMetrics{drainMetrics: drainMetrics{gate: gate}},
		cm: &flushMetrics{drainMetrics: drainMetrics{gate: gate}}}
	srv, err := server.New(server.HandlerFunc(func(s *server.Session, a *asdu.ASDU) {
		fp.got.Add(1)
		_ = s.Send(s.Context(), asdu.New(asdu.CauseSpontaneous, a.CommonAddr, asdu.SinglePoint{IOA: 1, Value: true}))
	}), server.WithParams(p), server.WithMetrics(fp.sm))
	if err != nil {
		t.Fatal(err)
	}
	fp.srv, fp.ln = srv, newPipeListener()
	go func() { _ = srv.Serve(fp.ln) }()
	fp.c = c11Client(t, fp.ln, nil, client.WithParams(p), client.WithMetrics(fp.cm),
		client.WithHandler(client.HandlerFunc(func(*asdu.ASDU) { fp.echoed.Add(1) })))
	return fp
}

// hold arms side's Metrics and sends a command: side's Metrics are then
// held on the I-frame it received, and the other side's are not.
func (fp *flushPair) hold(t *testing.T, side string) (flusher, *flushMetrics) {
	t.Helper()
	var f flusher = fp.srv
	m := fp.sm
	if side == "client" {
		f, m = fp.c, fp.cm
	}
	m.armed.Store(true)
	if err := fp.c.Send(context.Background(), drainCmd); err != nil {
		t.Fatal(err)
	}
	<-fp.gate.entered
	return f, m
}

func (fp *flushPair) close() {
	fp.closeAllOnce.Do(func() {
		fp.gate.open()
		_ = fp.c.Close()
		_ = fp.srv.Close()
		_ = fp.ln.Close()
	})
}

// sendAndWait sends n commands and waits until the server handled them
// and the client received the answers: the links acknowledge on both
// sides, as more than k I-frames go each way.
func (fp *flushPair) sendAndWait(t *testing.T, n int) {
	t.Helper()
	got, echoed := fp.got.Load(), fp.echoed.Load()
	for range n {
		if err := fp.c.Send(context.Background(), drainCmd); err != nil {
			t.Fatalf("Send during the Flush: %v", err)
		}
	}
	synctest.Wait() // every goroutine of the bubble blocked: all handled
	if fp.got.Load() != got+int64(n) || fp.echoed.Load() != echoed+int64(n) {
		t.Fatalf("handled %d and answered %d of %d commands", fp.got.Load()-got, fp.echoed.Load()-echoed, n)
	}
}

// FlushObservations waits while a Metrics call is held, holding no lock
// of the station and no goroutine of the protocol: meanwhile the link
// engines of both sides go on exchanging I-frames past the window of k,
// acknowledging them, and exchanging test frames past t3 within t1. Ended
// by its context it returns ctx.Err() and changes no count; after the
// release it returns nil.
func TestFlushObservationsLeavesTheLinkRunning(t *testing.T) {
	for _, side := range []string{"server", "client"} {
		t.Run(side, func(t *testing.T) {
			leakcheck.Bubble(t, 60*time.Second, func(t *testing.T) {
				p := testutil.Params()
				p.T3 = time.Second
				fp := newFlushPair(t, p)
				defer fp.close()
				held, _ := fp.hold(t, side)
				fctx, fcancel := context.WithCancel(context.Background())
				flushed := make(chan error, 1)
				go func() { flushed <- held.FlushObservations(fctx) }()
				synctest.Wait()

				fp.sendAndWait(t, 2*int(p.K))
				u := fp.sm.uFrames.Load() + fp.cm.uFrames.Load()
				time.Sleep(4 * p.T1) // idle past t3: test frames, answered within t1
				if fp.c.State() != iec104.StateStarted {
					t.Fatalf("the connection is %v after idling past t3 and t1 during a Flush", fp.c.State())
				}
				fp.sendAndWait(t, 1)
				// The held side's own U-frames are counted behind the held
				// call; the other side's show the test frames.
				if fp.sm.uFrames.Load()+fp.cm.uFrames.Load() == u {
					t.Error("no test frame exchanged while idle past t3")
				}

				select {
				case err := <-flushed:
					t.Fatalf("FlushObservations returned %v while a Metrics call is held", err)
				default:
				}
				before := countsOf(held)
				fcancel()
				if err := <-flushed; !errors.Is(err, context.Canceled) {
					t.Errorf("FlushObservations ended by its context = %v, want context.Canceled", err)
				}
				if after := countsOf(held); after != before {
					t.Errorf("a Flush ended by its context changed the counts: %+v, before %+v", after, before)
				}
				fp.gate.open()
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				if err := held.FlushObservations(ctx); err != nil {
					t.Errorf("FlushObservations after the release = %v, want nil", err)
				}
			})
		})
	}
}

// A Flush that its context ends leaves no goroutine and changes no count:
// it returns at the context's deadline, with context.DeadlineExceeded.
func TestFlushObservationsAbandonedAtItsContext(t *testing.T) {
	for _, side := range []string{"server", "client"} {
		t.Run(side, func(t *testing.T) {
			leakcheck.Bubble(t, 30*time.Second, func(t *testing.T) {
				fp := newFlushPair(t, testutil.Params())
				defer fp.close()
				held, _ := fp.hold(t, side)
				synctest.Wait()
				before := countsOf(held)
				check := leakcheck.Check(t)
				start := time.Now()
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				err := held.FlushObservations(ctx)
				cancel()
				if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != time.Second {
					t.Errorf("FlushObservations with a held call = %v after %v, want context.DeadlineExceeded after 1s", err, time.Since(start))
				}
				check()
				if after := countsOf(held); after != before {
					t.Errorf("a Flush ended by its context changed the counts: %+v, before %+v", after, before)
				}
			})
		})
	}
}

// FlushObservations works after Close: with a Metrics call held, Close
// returns at once, a Flush with a short context returns
// context.DeadlineExceeded, and after the release a Flush returns nil
// with the last call (OnDisconnect) made.
func TestFlushObservationsAfterClose(t *testing.T) {
	for _, side := range []string{"server", "client"} {
		t.Run(side, func(t *testing.T) {
			leakcheck.Bubble(t, 30*time.Second, func(t *testing.T) {
				fp := newFlushPair(t, testutil.Params())
				defer fp.close()
				held, m := fp.hold(t, side)
				closeHeld := fp.srv.Close
				if side == "client" {
					closeHeld = fp.c.Close
				}
				if err := closeHeld(); err != nil {
					t.Fatalf("Close with a Metrics call held: %v", err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
				err := held.FlushObservations(ctx)
				cancel()
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("FlushObservations after Close, with a call held = %v, want context.DeadlineExceeded", err)
				}
				if m.disconnected.Load() {
					t.Fatal("OnDisconnect made while the call before it is held")
				}
				fp.gate.open()
				ctx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				if err := held.FlushObservations(ctx); err != nil {
					t.Errorf("FlushObservations after Close and the release = %v, want nil", err)
				}
				if !m.disconnected.Load() {
					t.Error("FlushObservations returned nil before OnDisconnect was made")
				}
			})
		})
	}
}

// selfFlushMetrics calls flush from OnFrameReceived of the first I-frame
// and records what it returned.
type selfFlushMetrics struct {
	iec104.NopMetrics
	once  sync.Once
	flush func(context.Context) error
	err   chan error
}

func (m *selfFlushMetrics) OnFrameReceived(_ net.Addr, f apci.Frame, _ int) {
	if f.Format == apci.FormatI {
		m.once.Do(func() { m.err <- m.flush(context.Background()) })
	}
}

// FlushObservations called from a Metrics hook, of its own station or of
// another, returns iec60870.ErrFlushFromObserver at once, with a context
// that never ends.
func TestFlushObservationsFromAnObserver(t *testing.T) {
	for _, whose := range []string{"own", "other"} {
		t.Run(whose, func(t *testing.T) {
			leakcheck.Bubble(t, 30*time.Second, func(t *testing.T) {
				sm := &selfFlushMetrics{err: make(chan error, 1)}
				cm := &selfFlushMetrics{err: make(chan error, 1)}
				srv, err := server.New(server.HandlerFunc(func(s *server.Session, a *asdu.ASDU) {
					_ = s.Send(s.Context(), asdu.New(asdu.CauseSpontaneous, a.CommonAddr, asdu.SinglePoint{IOA: 1, Value: true}))
				}), server.WithParams(testutil.Params()), server.WithMetrics(sm))
				if err != nil {
					t.Fatal(err)
				}
				ln := newPipeListener()
				go func() { _ = srv.Serve(ln) }()
				c := c11Client(t, ln, nil, client.WithMetrics(cm))
				sm.flush, cm.flush = srv.FlushObservations, c.FlushObservations
				if whose == "other" {
					sm.flush, cm.flush = c.FlushObservations, srv.FlushObservations
				}
				if err := c.Send(context.Background(), drainCmd); err != nil {
					t.Fatal(err)
				}
				for name, m := range map[string]*selfFlushMetrics{"server": sm, "client": cm} {
					if err := <-m.err; !errors.Is(err, iec60870.ErrFlushFromObserver) {
						t.Errorf("FlushObservations from the %s's Metrics = %v, want ErrFlushFromObserver", name, err)
					}
				}
				_ = c.Close()
				_ = srv.Close()
				_ = ln.Close()
			})
		})
	}
}

// Group.FlushObservations waits for the Metrics calls of its connections:
// context.DeadlineExceeded while one is held, nil after the release, with
// nothing dropped.
func TestGroupFlushObservations(t *testing.T) {
	leakcheck.Bubble(t, 30*time.Second, func(t *testing.T) {
		srv, ln := c11Server(t)
		gate := newDrainGate()
		m := &drainMetrics{gate: gate}
		g, err := client.NewGroup([]string{"a:2404"}, client.WithDialer(ln), client.WithParams(testutil.Params()),
			client.WithMetrics(m))
		if err != nil {
			t.Fatal(err)
		}
		c11Connect(g.Connect)
		m.armed.Store(true)
		if err := g.Send(context.Background(), drainCmd); err != nil {
			t.Fatal(err)
		}
		<-gate.entered // the server's answer
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		err = g.FlushObservations(ctx)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Group.FlushObservations with a call held = %v, want context.DeadlineExceeded", err)
		}
		gate.open()
		ctx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := g.FlushObservations(ctx); err != nil {
			t.Errorf("Group.FlushObservations after the release = %v, want nil", err)
		}
		if d, ds := g.DroppedObservations(), g.DroppedSecurityLogEntries(); d != 0 || ds != 0 {
			t.Errorf("Group DroppedObservations %d, DroppedSecurityLogEntries %d; want 0 and 0", d, ds)
		}
		_ = g.Close()
		_ = srv.Close()
		_ = ln.Close()
	})
}
