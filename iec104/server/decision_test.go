// SPDX-License-Identifier: MIT

package server_test

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/asdu"
	iec104 "github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/apci"
	"github.com/otfabric/go-iec60870-5/iec104/client"
	"github.com/otfabric/go-iec60870-5/iec104/internal/testutil"
	"github.com/otfabric/go-iec60870-5/iec104/server"
)

// facts records what an Observer is told.
type facts struct {
	mu    sync.Mutex
	conns []server.ConnectionEvent
	reqs  []server.RequestEvent
}

func (f *facts) observer() server.Observer {
	return server.Observer{
		Connection: func(ev server.ConnectionEvent) { f.mu.Lock(); f.conns = append(f.conns, ev); f.mu.Unlock() },
		Request:    func(ev server.RequestEvent) { f.mu.Lock(); f.reqs = append(f.reqs, ev); f.mu.Unlock() },
	}
}

func (f *facts) requests(out server.Outcome) []server.RequestEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	var r []server.RequestEvent
	for _, ev := range f.reqs {
		if ev.Outcome == out {
			r = append(r, ev)
		}
	}
	return r
}

func (f *facts) connections(k server.ConnectionKind) []server.ConnectionEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	var r []server.ConnectionEvent
	for _, ev := range f.conns {
		if ev.Kind == k {
			r = append(r, ev)
		}
	}
	return r
}

// everyType is a Mux with a handler for all 256 type identifications that
// counts its calls.
func everyType(calls *atomic.Int32) *server.Mux {
	mux := server.NewMux()
	types := make([]asdu.TypeID, 0, 256)
	for t := range 256 {
		types = append(types, asdu.TypeID(t))
	}
	mux.Handle(server.HandlerFunc(func(s *server.Session, a *asdu.ASDU) {
		calls.Add(1)
		_ = s.Confirm(a)
	}), types...)
	return mux
}

// decodable returns an ASDU of type t that the codec decodes, from raw
// information objects of the shortest length it accepts, and false when
// there is none.
func decodable(t asdu.TypeID) (*asdu.ASDU, bool) {
	for n := 3; n <= 64; n++ {
		a := &asdu.ASDU{Type: t, Cause: asdu.CauseActivation, CommonAddr: 1, Raw: make([]byte, n), RawCount: 1}
		raw, err := a.Encode(asdu.IEC104)
		if err != nil {
			continue
		}
		if d, err := asdu.Decode(raw, asdu.IEC104); err == nil && d.Type == t && d.Len() == 1 {
			return d, true
		}
	}
	return nil, false
}

// A refusing authorizer is asked for every type identification and every
// cause of transmission the server receives, and nothing reaches the
// Handler: every request is answered negatively (SEC-R02, "before the
// effect, on every path").
func TestAuthorizerRefuseAllSweep(t *testing.T) {
	var calls, asked atomic.Int32
	var f facts
	_, addr := serve(t, everyType(&calls), server.WithLogger(iec60870.NopLogger()), server.WithObserver(f.observer()),
		server.WithAuthorizer(func(context.Context, server.Request) error { asked.Add(1); return errors.New("no") }))
	var negatives atomic.Int32
	c := connect(t, addr, client.WithHandler(client.HandlerFunc(func(a *asdu.ASDU) {
		if a.Negative {
			negatives.Add(1)
		}
	})))
	ctx := context.Background()
	sent, types := 0, 0
	for t8 := range 256 {
		a, ok := decodable(asdu.TypeID(t8))
		if !ok {
			continue
		}
		types++
		for cause := range asdu.Cause(64) {
			r := *a
			r.Cause = cause
			if err := c.Send(ctx, &r); err != nil {
				continue // not encodable with that cause
			}
			sent++
		}
	}
	if types < 50 || sent < types*60 {
		t.Fatalf("swept %d types, %d ASDUs", types, sent)
	}
	testutil.Eventually(t, "every ASDU decided", func() bool { return int(asked.Load()) == sent })
	testutil.Eventually(t, "every refusal answered", func() bool { return int(negatives.Load()) >= sent })
	if n := calls.Load(); n != 0 {
		t.Fatalf("handler called %d times", n)
	}
	if got := len(f.requests(server.OutcomeRefused)); got != sent {
		t.Fatalf("%d refusals observed, want %d", got, sent)
	}
}

// commandAnswer is the answer to a single command: the client's error.
func commandAnswer(t *testing.T, refusal error, cause asdu.Cause) error {
	t.Helper()
	var calls atomic.Int32
	_, addr := serve(t, everyType(&calls), server.WithLogger(iec60870.NopLogger()),
		server.WithAuthorizer(func(context.Context, server.Request) error { return refusal }))
	c := connect(t, addr)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	var err error
	if cause == asdu.CauseDeactivation {
		err = c.Deactivate(ctx, 1, asdu.SingleCommand{IOA: 1})
	} else {
		err = c.Command(ctx, 1, asdu.SingleCommand{IOA: 1})
	}
	if calls.Load() != 0 {
		t.Fatal("refused command reached the handler")
	}
	return err
}

// A refusal is answered as Refusal selects, by default with a negative
// confirmation.
func TestAuthorizerRefusalAnswers(t *testing.T) {
	if got := cause(t, commandAnswer(t, errors.New("no"), asdu.CauseActivation)); got != asdu.CauseActivationCon {
		t.Errorf("default: cause %s, want activation confirmation", got)
	}
	if got := cause(t, commandAnswer(t, errors.New("no"), asdu.CauseDeactivation)); got != asdu.CauseDeactivationCon {
		t.Errorf("deactivation: cause %s, want deactivation confirmation", got)
	}
	if got := cause(t, commandAnswer(t, &server.Refusal{Cause: asdu.CauseUnknownIOA}, asdu.CauseActivation)); got != asdu.CauseUnknownIOA {
		t.Errorf("Refusal.Cause: cause %s", got)
	}
	if err := commandAnswer(t, &server.Refusal{Silent: true}, asdu.CauseActivation); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Refusal.Silent: %v, want no answer", err)
	}
	for _, r := range []*server.Refusal{{}, {Silent: true}, {Cause: asdu.CauseUnknownIOA}} {
		if r.Error() == "" {
			t.Error("empty Refusal text")
		}
	}
}

// An authorizer that panics refuses that request with the default answer;
// the session goes on and the next request is decided anew.
func TestAuthorizerPanicRefusesOnlyThatRequest(t *testing.T) {
	var calls, n atomic.Int32
	var f facts
	_, addr := serve(t, everyType(&calls), server.WithLogger(iec60870.NopLogger()), server.WithObserver(f.observer()),
		server.WithAuthorizer(func(context.Context, server.Request) error {
			if n.Add(1) == 1 {
				panic("boom")
			}
			return nil
		}))
	c := connect(t, addr)
	ctx := context.Background()
	if got := cause(t, c.Command(ctx, 1, asdu.SingleCommand{IOA: 1})); got != asdu.CauseActivationCon {
		t.Fatalf("cause %s", got)
	}
	if calls.Load() != 0 {
		t.Fatal("handler called after a panicking decision")
	}
	if err := c.Command(ctx, 1, asdu.SingleCommand{IOA: 1}); err != nil {
		t.Fatalf("second command: %v", err)
	}
	if got := f.requests(server.OutcomeFailed); len(got) != 1 || got[0].Seq != 1 || got[0].Err == nil {
		t.Fatalf("failed decisions %+v", got)
	}
	if got := f.requests(server.OutcomeAllowed); len(got) != 1 || got[0].Seq != 2 || got[0].Type != asdu.C_SC_NA_1 {
		t.Fatalf("allowed decisions %+v", got)
	}
}

// A decision that returns nil after the session ended has refused: the
// Handler does not run, and the decision is observed as ended.
func TestAuthorizerLateAllowRefuses(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(srv *server.Server, s *server.Session, c *client.Client)
	}{
		{"Session.Close", func(_ *server.Server, s *server.Session, _ *client.Client) { go func() { _ = s.Close() }() }},
		{"Server.Close", func(srv *server.Server, _ *server.Session, _ *client.Client) { go func() { _ = srv.Close() }() }},
		{"peer leaves", func(_ *server.Server, _ *server.Session, c *client.Client) { _ = c.Close() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			var f facts
			entered := make(chan *server.Session, 1)
			ctxDone := make(chan struct{})
			srv, addr := serve(t, everyType(&calls), server.WithLogger(iec60870.NopLogger()), server.WithObserver(f.observer()),
				server.WithAuthorizer(func(ctx context.Context, req server.Request) error {
					entered <- req.Session
					<-ctx.Done()
					close(ctxDone)
					return nil
				}))
			c := connect(t, addr)
			go func() { _ = c.Command(context.Background(), 1, asdu.SingleCommand{IOA: 1}) }()
			s := <-entered
			tc.end(srv, s, c)
			select {
			case <-ctxDone:
			case <-time.After(5 * time.Second):
				t.Fatal("the decision's context was not cancelled")
			}
			testutil.Eventually(t, "ended decision", func() bool { return len(f.requests(server.OutcomeEnded)) == 1 })
			if got := f.requests(server.OutcomeEnded)[0]; !errors.Is(got.Err, iec104.ErrDecisionEnded) {
				t.Fatalf("ended with %v", got.Err)
			}
			if calls.Load() != 0 {
				t.Fatal("handler ran after a late allow")
			}
		})
	}
}

// A decision that closes its own session has refused, whatever it returns.
func TestAuthorizerClosingItsSessionRefuses(t *testing.T) {
	var calls atomic.Int32
	_, addr := serve(t, everyType(&calls), server.WithLogger(iec60870.NopLogger()),
		server.WithAuthorizer(func(_ context.Context, req server.Request) error {
			_ = req.Session.Close()
			return nil
		}))
	c := connect(t, addr)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := c.Command(ctx, 1, asdu.SingleCommand{IOA: 1}); err == nil {
		t.Fatal("command confirmed")
	}
	if calls.Load() != 0 {
		t.Fatal("handler ran")
	}
}

// While a decision blocks, its connection keeps its place in
// WithMaxSessions, nothing is handled, and the context is not done.
func TestAuthorizerBlockingHoldsSession(t *testing.T) {
	var calls atomic.Int32
	var f facts
	entered, release := make(chan context.Context, 1), make(chan struct{})
	srv, addr := serve(t, everyType(&calls), server.WithLogger(iec60870.NopLogger()), server.WithMaxSessions(1),
		server.WithObserver(f.observer()),
		server.WithAuthorizer(func(ctx context.Context, _ server.Request) error {
			entered <- ctx
			<-release
			return nil
		}))
	c := connect(t, addr)
	done := make(chan error, 1)
	go func() { done <- c.Command(context.Background(), 1, asdu.SingleCommand{IOA: 1}) }()
	ctx := <-entered
	ctx2, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if c2, err := client.Dial(ctx2, addr, client.WithParams(testutil.Params())); err == nil {
		_ = c2.Close()
		t.Fatal("second connection accepted beyond the session limit")
	}
	testutil.Eventually(t, "rejection", func() bool { return len(f.connections(server.ConnectionRejected)) == 1 })
	if r := f.connections(server.ConnectionRejected)[0]; r.Reason != server.RejectSessionLimit || r.SessionID != 0 {
		t.Fatalf("rejection %+v", r)
	}
	if ctx.Err() != nil || calls.Load() != 0 || len(srv.Sessions()) != 1 {
		t.Fatalf("while blocked: ctx %v, handler calls %d, sessions %d", ctx.Err(), calls.Load(), len(srv.Sessions()))
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("command after release: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatal("allowed command not handled")
	}
}

// The request is a copy: changing it changes nothing the Handler sees.
func TestAuthorizerRequestIsACopy(t *testing.T) {
	got := make(chan *asdu.ASDU, 1)
	_, addr := serve(t, server.HandlerFunc(func(s *server.Session, a *asdu.ASDU) { got <- a; _ = s.Confirm(a) }),
		server.WithAuthorizer(func(_ context.Context, req server.Request) error {
			if req.Seq != 1 || req.Session == nil {
				return errors.New("bad request")
			}
			req.ASDU.Objects[0] = asdu.SingleCommand{IOA: 99}
			req.ASDU.CommonAddr = 7
			return nil
		}))
	c := connect(t, addr)
	if err := c.Command(context.Background(), 1, asdu.SingleCommand{IOA: 1, Value: true}); err != nil {
		t.Fatal(err)
	}
	a := <-got
	if a.CommonAddr != 1 || a.First().Address() != 1 || !a.First().(asdu.SingleCommand).Value {
		t.Fatalf("handler saw %s %+v", a, a.First())
	}
}

// goexitMetrics ends the goroutine of the hook named stop, once.
type goexitMetrics struct {
	iec104.NopMetrics
	stop string
	n    *atomic.Int32
}

func (m goexitMetrics) exit(name string) {
	if m.stop == name && m.n.Add(1) == 1 {
		runtime.Goexit()
	}
}
func (m goexitMetrics) OnFrameReceived(_ net.Addr, f apci.Frame, _ int) {
	if f.Format == apci.FormatI {
		m.exit("OnFrameReceived")
	}
}
func (m goexitMetrics) OnHandled(net.Addr, asdu.TypeID, asdu.Cause, time.Duration) {
	m.exit("OnHandled")
}

// A callback of a session that ends its goroutine (runtime.Goexit) ends
// that session: the connection is closed, its place in WithMaxSessions is
// free, the end is reported with ErrCallbackExited, and the server goes on.
func TestCallbackGoexitReleasesSession(t *testing.T) {
	once := func() func() bool {
		var n atomic.Int32
		return func() bool { return n.Add(1) == 1 }
	}
	for _, tc := range []struct {
		name string
		opts func() []server.Option
		h    server.HandlerFunc
	}{
		{"Handler", nil, func(*server.Session, *asdu.ASDU) { runtime.Goexit() }},
		{"authorizer", func() []server.Option {
			first := once()
			return []server.Option{server.WithAuthorizer(func(context.Context, server.Request) error {
				if first() {
					runtime.Goexit()
				}
				return nil
			})}
		}, nil},
		{"state handler", func() []server.Option {
			first := once()
			return []server.Option{server.WithStateHandler(func(_ *server.Session, st iec104.State, _ error) {
				if st == iec104.StateStarted && first() {
					runtime.Goexit()
				}
			})}
		}, nil},
		{"Observer.Request", func() []server.Option {
			first := once()
			return []server.Option{server.WithObserver(server.Observer{Request: func(server.RequestEvent) {
				if first() {
					runtime.Goexit()
				}
			}})}
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var f facts
			h := tc.h
			if h == nil {
				h = confirmAll
			} else {
				var n atomic.Int32
				goexit := h
				h = func(s *server.Session, a *asdu.ASDU) {
					if n.Add(1) == 1 {
						goexit(s, a)
					}
					confirmAll(s, a)
				}
			}
			opts := []server.Option{server.WithLogger(iec60870.NopLogger()), server.WithMaxSessions(1)}
			if tc.opts != nil {
				opts = append(opts, tc.opts()...)
			}
			if tc.name != "Observer.Request" {
				opts = append(opts, server.WithObserver(f.observer()))
			}
			srv, addr := serve(t, h, opts...)
			// The state handler ends its goroutine when STARTDT arrives,
			// which may be before the confirmation is written: then the
			// first connection fails, as it should.
			c, err := client.Dial(context.Background(), addr, client.WithParams(testutil.Params()), client.WithRequestTimeout(3*time.Second))
			if err == nil {
				t.Cleanup(func() { _ = c.Close() })
				ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
				defer cancel()
				_ = c.Command(ctx, 1, asdu.SingleCommand{IOA: 1})
			} else if tc.name != "state handler" {
				t.Fatalf("Dial: %v", err)
			}
			testutil.Eventually(t, "session released", func() bool { return len(srv.Sessions()) == 0 })
			if tc.name != "Observer.Request" {
				testutil.Eventually(t, "close reported", func() bool { return len(f.connections(server.ConnectionClosed)) == 1 })
				if ev := f.connections(server.ConnectionClosed)[0]; !errors.Is(ev.Err, iec104.ErrCallbackExited) || ev.SessionID == 0 {
					t.Fatalf("closed %+v", ev)
				}
			}
			c2 := connect(t, addr)
			if err := c2.Command(context.Background(), 1, asdu.SingleCommand{IOA: 2}); err != nil {
				t.Fatalf("next session: %v", err)
			}
		})
	}
}

// A Metrics hook that ends its goroutine (runtime.Goexit) runs on the
// server's lane, not on the session's: the call is counted as dropped, and
// the session and later calls go on.
func TestMetricsGoexitLeavesTheSession(t *testing.T) {
	for _, stop := range []string{"OnHandled", "OnFrameReceived"} {
		t.Run(stop, func(t *testing.T) {
			srv, addr := serve(t, server.HandlerFunc(confirmAll), server.WithLogger(iec60870.NopLogger()),
				server.WithMetrics(goexitMetrics{stop: stop, n: new(atomic.Int32)}))
			c := connect(t, addr)
			for ioa := range asdu.IOA(2) {
				if err := c.Command(context.Background(), 1, asdu.SingleCommand{IOA: ioa + 1}); err != nil {
					t.Fatalf("command %d: %v", ioa+1, err)
				}
			}
			server.FlushObservations(srv)
			if n := srv.DroppedObservations(); n != 1 {
				t.Errorf("DroppedObservations %d, want 1", n)
			}
			if n := len(srv.Sessions()); n != 1 {
				t.Errorf("%d sessions, want 1", n)
			}
		})
	}
}

// socketClosed reports whether the server closes a raw connection to addr
// without a word.
func socketClosed(t *testing.T, addr string) bool {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, err = conn.Read(make([]byte, 1))
	var ne net.Error
	return err != nil && (!errors.As(err, &ne) || !ne.Timeout())
}

// An accept filter that ends its goroutine rejects the connection: it is
// closed and reported, and the next one is served.
func TestAcceptFilterGoexitClosesConnection(t *testing.T) {
	var f facts
	var n atomic.Int32
	_, addr := serve(t, server.HandlerFunc(confirmAll), server.WithLogger(iec60870.NopLogger()), server.WithObserver(f.observer()),
		server.WithAccept(func(net.Addr) bool {
			if n.Add(1) == 1 {
				runtime.Goexit()
			}
			return true
		}))
	if !socketClosed(t, addr) {
		t.Fatal("connection left open")
	}
	testutil.Eventually(t, "rejection", func() bool { return len(f.connections(server.ConnectionRejected)) == 1 })
	if ev := f.connections(server.ConnectionRejected)[0]; ev.Reason != server.RejectCallback || !errors.Is(ev.Err, iec104.ErrCallbackExited) {
		t.Fatalf("rejection %+v", ev)
	}
	c := connect(t, addr)
	if err := c.TestCommand(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
}

// The connection facts: rejections with their reason, opened and closed
// with the session's ID, and the outcome of each request keyed by session
// and sequence number.
func TestObserverFacts(t *testing.T) {
	var f facts
	var deny atomic.Bool
	srv, addr := serve(t, server.HandlerFunc(confirmAll), server.WithLogger(iec60870.NopLogger()), server.WithObserver(f.observer()),
		server.WithCommonAddrs(1), server.WithAccept(func(net.Addr) bool { return !deny.Load() }))
	c := connect(t, addr)
	ctx := context.Background()
	if err := c.Command(ctx, 1, asdu.SingleCommand{IOA: 5}); err != nil {
		t.Fatal(err)
	}
	if got := cause(t, c.Command(ctx, 9, asdu.SingleCommand{IOA: 5})); got != asdu.CauseUnknownCommonAddr {
		t.Fatalf("cause %s", got)
	}
	id := srv.Sessions()[0].ID()
	passed := f.requests(server.OutcomePassed)
	if len(passed) != 1 || passed[0].SessionID != id || passed[0].Seq != 1 || passed[0].IOA != 5 || passed[0].Type != asdu.C_SC_NA_1 ||
		passed[0].Cause != asdu.CauseActivation || passed[0].Group != "default" || passed[0].Remote == nil {
		t.Fatalf("passed %+v", passed)
	}
	if u := f.requests(server.OutcomeUnknownCommonAddr); len(u) != 1 || u[0].Seq != 2 || u[0].CommonAddr != 9 {
		t.Fatalf("unknown common address %+v", u)
	}
	deny.Store(true)
	if !socketClosed(t, addr) {
		t.Fatal("denied connection left open")
	}
	testutil.Eventually(t, "rejection", func() bool { return len(f.connections(server.ConnectionRejected)) == 1 })
	if ev := f.connections(server.ConnectionRejected)[0]; ev.Reason != server.RejectNotAccepted || ev.Remote == nil {
		t.Fatalf("rejection %+v", ev)
	}
	_ = c.Close()
	testutil.Eventually(t, "closed", func() bool { return len(f.connections(server.ConnectionClosed)) == 1 })
	if o := f.connections(server.ConnectionOpened); len(o) != 1 || o[0].SessionID != id {
		t.Fatalf("opened %+v", o)
	}
	if cl := f.connections(server.ConnectionClosed)[0]; cl.SessionID != id || cl.Err == nil {
		t.Fatalf("closed %+v", cl)
	}
}

// An observer that panics changes nothing: the request is handled and the
// session goes on.
func TestObserverPanicChangesNothing(t *testing.T) {
	_, addr := serve(t, server.HandlerFunc(confirmAll), server.WithLogger(iec60870.NopLogger()),
		server.WithObserver(server.Observer{
			Connection: func(server.ConnectionEvent) { panic("boom") },
			Request:    func(server.RequestEvent) { panic("boom") },
		}))
	c := connect(t, addr)
	for range 2 {
		if err := c.Command(context.Background(), 1, asdu.SingleCommand{IOA: 1}); err != nil {
			t.Fatal(err)
		}
	}
}

// The names of the kinds, reasons and outcomes.
func TestObserverNames(t *testing.T) {
	for _, s := range []interface{ String() string }{
		server.ConnectionRejected, server.ConnectionOpened, server.ConnectionClosed, server.ConnectionKind(0),
		server.RejectNotAccepted, server.RejectNoGroup, server.RejectSessionLimit, server.RejectTLSHandshake,
		server.RejectCallback, server.RejectServerClosed, server.RejectReason(0), server.RejectReason(99),
		server.OutcomeUndecodable, server.OutcomeNotPermitted, server.OutcomeUnknownCommonAddr, server.OutcomePassed,
		server.OutcomeAllowed, server.OutcomeRefused, server.OutcomeFailed, server.OutcomeEnded, server.Outcome(0),
	} {
		if s.String() == "" {
			t.Errorf("%#v has no name", s)
		}
	}
}

// WithTLS is in force on Serve: a plain listener gets the handshake, so a
// plaintext client is not served and a TLS client is.
func TestWithTLSInForceOnServe(t *testing.T) {
	serverTLS, clientTLS := testutil.TLSConfigs(t)
	var f facts
	var calls atomic.Int32
	_, addr := serve(t, everyType(&calls), server.WithLogger(iec60870.NopLogger()), server.WithTLS(serverTLS),
		server.WithObserver(f.observer()))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if c, err := client.Dial(ctx, addr, client.WithParams(testutil.Params())); err == nil {
		_ = c.Close()
		t.Fatal("plaintext client served")
	}
	testutil.Eventually(t, "rejection", func() bool { return len(f.connections(server.ConnectionRejected)) == 1 })
	if ev := f.connections(server.ConnectionRejected)[0]; ev.Reason != server.RejectTLSHandshake || ev.Err == nil {
		t.Fatalf("rejection %+v", ev)
	}
	c := connect(t, addr, client.WithTLS(clientTLS))
	if err := c.Command(context.Background(), 1, asdu.SingleCommand{IOA: 1}); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatal("TLS client not served")
	}
}

// A tls.Config callback that ends its goroutine rejects that connection
// and reports it; the next TLS client is served.
func TestTLSCallbackGoexitRejectsConnection(t *testing.T) {
	serverTLS, clientTLS := testutil.TLSConfigs(t)
	var n atomic.Int32
	serverTLS.VerifyConnection = func(tls.ConnectionState) error {
		if n.Add(1) == 1 {
			runtime.Goexit()
		}
		return nil
	}
	var f facts
	_, addr := serve(t, server.HandlerFunc(confirmAll), server.WithLogger(iec60870.NopLogger()), server.WithTLS(serverTLS),
		server.WithObserver(f.observer()))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if c, err := client.Dial(ctx, addr, client.WithParams(testutil.Params()), client.WithTLS(clientTLS)); err == nil {
		_ = c.Close()
		t.Fatal("connection served whose callback ended its goroutine")
	}
	testutil.Eventually(t, "rejection", func() bool { return len(f.connections(server.ConnectionRejected)) == 1 })
	if ev := f.connections(server.ConnectionRejected)[0]; ev.Reason != server.RejectCallback || ev.Group != "default" {
		t.Fatalf("rejection %+v", ev)
	}
	c := connect(t, addr, client.WithTLS(clientTLS))
	if err := c.TestCommand(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
}

// panicUnwrap is an Authorizer's error whose Unwrap panics.
type panicUnwrap struct{}

func (panicUnwrap) Error() string { return "refused" }
func (panicUnwrap) Unwrap() error { panic("unwrap broke") }

// cycleErr is an Authorizer's error that unwraps to itself.
type cycleErr struct{}

func (e *cycleErr) Error() string { return "refused" }
func (e *cycleErr) Unwrap() error { return e }

// An Authorizer's error is application code too: one whose Unwrap panics
// or unwraps to itself refuses its request with the default answer, and
// the session goes on.
func TestAuthorizerErrorThatDoesNotUnwrap(t *testing.T) {
	var calls, n atomic.Int32
	_, addr := serve(t, everyType(&calls), server.WithLogger(iec60870.NopLogger()),
		server.WithAuthorizer(func(context.Context, server.Request) error {
			switch n.Add(1) {
			case 1:
				return panicUnwrap{}
			case 2:
				return &cycleErr{}
			}
			return nil
		}))
	c := connect(t, addr)
	ctx := context.Background()
	for _, what := range []string{"Unwrap panics", "Unwrap cycle"} {
		if got := cause(t, c.Command(ctx, 1, asdu.SingleCommand{IOA: 1})); got != asdu.CauseActivationCon {
			t.Errorf("%s: cause %s", what, got)
		}
	}
	if err := c.Command(ctx, 1, asdu.SingleCommand{IOA: 1}); err != nil {
		t.Fatalf("allowed: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("handled %d, want 1", calls.Load())
	}
}
