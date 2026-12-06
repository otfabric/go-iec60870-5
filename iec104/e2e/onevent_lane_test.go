// SPDX-License-Identifier: MIT

package e2e_test

import (
	"context"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	iec104 "github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/apci"
	"github.com/otfabric/go-iec60870-5/iec104/client"
	"github.com/otfabric/go-iec60870-5/iec104/internal/testutil"
	"github.com/otfabric/go-iec60870-5/iec104/server"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
	"github.com/otfabric/go-iec60870-5/sec"
)

// heldEvent is a sec.Config.OnEvent that, once armed, holds the first
// session key change it is told of until release.
type heldEvent struct {
	armed   atomic.Bool
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func newHeldEvent() *heldEvent {
	return &heldEvent{entered: make(chan struct{}), release: make(chan struct{})}
}

func (h *heldEvent) onEvent(e sec.Event) {
	if h.armed.Load() && e.Mnemonic == "SKEY_PROC_SUCC" {
		h.once.Do(func() {
			close(h.entered)
			<-h.release
		})
	}
}

func (h *heldEvent) open() {
	select {
	case <-h.release:
	default:
		close(h.release)
	}
}

// securedStation is a server with IEC 62351-5 on a pipe listener, whose
// endpoint for AIM aim tells held[aim] of its events, if set.
type securedStation struct {
	srv      *server.Server
	ln       *pipeListener
	stID     *sec.Identity
	scadaID  *sec.Identity
	mu       sync.Mutex
	held     map[uint16]*heldEvent
	endpoint map[uint16]*sec.Endpoint
}

const securedCA = asdu.CommonAddr(1)

var securedSettings = sec.Settings{ReplyTimeout: time.Second, RequestTimeout: 3 * time.Second}

func identity(t *testing.T, cn string) *sec.Identity {
	t.Helper()
	id, err := sec.NewIdentity(sec.IdentityOptions{Subject: pkix.Name{CommonName: cn}})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// newSecuredStation starts the station in the caller's bubble; its
// handler confirms every command and sends a spontaneous point after it.
func newSecuredStation(t *testing.T, p apci.Params, held map[uint16]*heldEvent) *securedStation {
	t.Helper()
	st := &securedStation{stID: identity(t, "station"), scadaID: identity(t, "scada"), held: held,
		endpoint: map[uint16]*sec.Endpoint{}}
	srv, err := server.New(server.HandlerFunc(func(s *server.Session, a *asdu.ASDU) {
		_ = s.Confirm(a)
		_ = s.Send(s.Context(), asdu.New(asdu.CauseSpontaneous, securedCA, asdu.SinglePoint{IOA: 1, Value: true}))
	}), server.WithParams(p), server.WithSecurity(func(_ string, aim uint16) (*sec.Endpoint, error) {
		var onEvent func(sec.Event)
		if h := st.held[aim]; h != nil {
			onEvent = h.onEvent
		}
		ep, err := sec.New(sec.Config{Role: sec.Controlled, AssociationID: 9, Identity: st.stID, Trust: st.scadaID.Pin(),
			CommonAddr: securedCA, Settings: securedSettings, OnEvent: onEvent})
		if err == nil {
			st.mu.Lock()
			st.endpoint[aim] = ep
			st.mu.Unlock()
		}
		return ep, err
	}))
	if err != nil {
		t.Fatal(err)
	}
	st.srv, st.ln = srv, newPipeListener()
	go func() { _ = srv.Serve(st.ln) }()
	return st
}

func (st *securedStation) stationEndpoint(aim uint16) *sec.Endpoint {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.endpoint[aim]
}

// controlling returns the endpoint of the controlling station with AIM aim.
func (st *securedStation) controlling(t *testing.T, aim uint16, onEvent func(sec.Event)) *sec.Endpoint {
	t.Helper()
	ep, err := sec.New(sec.Config{Role: sec.Controlling, AssociationID: aim, Identity: st.scadaID, Trust: st.stID.Pin(),
		CommonAddr: securedCA, DataProtection: sec.HMACSHA256.Code, Settings: securedSettings, OnEvent: onEvent})
	if err != nil {
		t.Fatal(err)
	}
	return ep
}

// points counts the spontaneous points a client receives.
type points struct{ n atomic.Int64 }

func (p *points) HandleASDU(a *asdu.ASDU) {
	if a.Cause == asdu.CauseSpontaneous {
		p.n.Add(1)
	}
}

// Broadcast while the sec.Config.OnEvent of one association is held on a
// session key change reaches every session, the held one included, in
// whatever order Broadcast serves them, for each association held in turn:
// the event is told on the endpoint's goroutine for events, not on the
// session's. Closing that
// session returns at once; the server's FlushObservations waits for the
// held call until its context ends, and the close accounts it.
func TestBroadcastWhileOnEventHeld(t *testing.T) {
	const sessions = 4
	aims := []uint16{11, 12, 13, 14}
	for held := range sessions {
		t.Run(fmt.Sprintf("AIM %d held", aims[held]), func(t *testing.T) {
			leakcheck.Bubble(t, 60*time.Second, func(t *testing.T) {
				h := newHeldEvent()
				st := newSecuredStation(t, testutil.Params(), map[uint16]*heldEvent{aims[held]: h})
				defer h.open()
				var eps [sessions]*sec.Endpoint
				var got [sessions]*points
				var clients [sessions]*client.Client
				for i, aim := range aims {
					eps[i], got[i] = st.controlling(t, aim, nil), &points{}
					clients[i] = c11Client(t, st.ln, nil, client.WithSecurity(eps[i]), client.WithHandler(got[i]))
				}
				synctest.Wait() // the associations are made
				for i, ep := range eps {
					if !ep.Status().Ready {
						t.Fatalf("association %d not ready: %+v", i, ep.Status())
					}
				}
				h.armed.Store(true)
				if err := eps[held].Renew(); err != nil {
					t.Fatal(err)
				}
				<-h.entered

				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				n, err := st.srv.Broadcast(ctx, asdu.New(asdu.CauseSpontaneous, securedCA, asdu.SinglePoint{IOA: 2}))
				cancel()
				if n != sessions || err != nil {
					t.Errorf("Broadcast with OnEvent held = %d, %v; want %d, nil", n, err, sessions)
				}
				synctest.Wait()
				for i := range got {
					if got[i].n.Load() != 1 {
						t.Errorf("session %d received %d points, want 1", i, got[i].n.Load())
					}
				}

				ctx, cancel = context.WithTimeout(context.Background(), time.Second)
				err = st.srv.FlushObservations(ctx)
				cancel()
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("FlushObservations with OnEvent held = %v, want context.DeadlineExceeded", err)
				}

				ep := st.stationEndpoint(aims[held])
				for _, s := range st.srv.Sessions() {
					if s.Security() != ep {
						continue
					}
					start := time.Now()
					if err := s.Close(); err != nil || time.Since(start) != 0 {
						t.Errorf("Session.Close with OnEvent held = %v after %v, want nil at once", err, time.Since(start))
					}
				}
				for _, c := range clients {
					_ = c.Close()
				}
				start := time.Now()
				if err := st.srv.Close(); err != nil || time.Since(start) != 0 {
					t.Errorf("Server.Close with OnEvent held = %v after %v, want nil at once", err, time.Since(start))
				}
				if n, total := st.srv.Abandoned(), st.srv.AbandonedTotal(); n != 1 || total != 1 {
					t.Errorf("after the close, OnEvent held: Abandoned %d, AbandonedTotal %d; want 1 and 1", n, total)
				}
				h.open()
				ctx, cancel = context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				if err := st.srv.FlushObservations(ctx); err != nil {
					t.Errorf("FlushObservations after the release = %v", err)
				}
				if n, total := st.srv.Abandoned(), st.srv.AbandonedTotal(); n != 0 || total != 1 {
					t.Errorf("after the release: Abandoned %d, AbandonedTotal %d; want 0 and 1", n, total)
				}
				if d := ep.DroppedSecurityEvents(); d != 0 {
					t.Errorf("DroppedSecurityEvents = %d, want 0", d)
				}
				_ = st.ln.Close()
			})
		})
	}
}

// The link of a client goes on while its sec.Config.OnEvent is held on a
// session key change: commands are confirmed, spontaneous data is
// delivered, and the test frames of an idle link are answered past t1.
// Close returns at once; FlushObservations waits for the held call until
// its context ends, and the close accounts it.
func TestLinkContinuesWhileOnEventHeld(t *testing.T) {
	leakcheck.Bubble(t, 60*time.Second, func(t *testing.T) {
		p := testutil.Params()
		p.T3 = time.Second
		st := newSecuredStation(t, p, nil)
		h := newHeldEvent()
		defer h.open()
		ep := st.controlling(t, 11, h.onEvent)
		got := &points{}
		c := c11Client(t, st.ln, nil, client.WithParams(p), client.WithSecurity(ep), client.WithHandler(got))
		synctest.Wait()
		if !ep.Status().Ready {
			t.Fatalf("association not ready: %+v", ep.Status())
		}
		h.armed.Store(true)
		if err := ep.Renew(); err != nil {
			t.Fatal(err)
		}
		<-h.entered

		command := func(what string) {
			t.Helper()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			before := got.n.Load()
			if err := c.Command(ctx, securedCA, asdu.SingleCommand{IOA: 1, Value: true}); err != nil {
				t.Errorf("%s: Command with OnEvent held: %v", what, err)
			}
			synctest.Wait()
			if got.n.Load() != before+1 {
				t.Errorf("%s: %d points delivered, want 1", what, got.n.Load()-before)
			}
		}
		command("first")
		time.Sleep(4 * p.T1) // idle past t3: test frames, answered within t1
		if s := c.State(); s != iec104.StateStarted {
			t.Errorf("client state after the idle period = %v, want started", s)
		}
		if n := len(st.srv.Sessions()); n != 1 {
			t.Errorf("%d sessions after the idle period, want 1", n)
		}
		command("after the idle period")

		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		err := c.FlushObservations(ctx)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("FlushObservations with OnEvent held = %v, want context.DeadlineExceeded", err)
		}
		start := time.Now()
		if err := c.Close(); err != nil || time.Since(start) != 0 {
			t.Errorf("Close with OnEvent held = %v after %v, want nil at once", err, time.Since(start))
		}
		if n, total := c.Abandoned(), c.AbandonedTotal(); n != 1 || total != 1 {
			t.Errorf("after the close, OnEvent held: Abandoned %d, AbandonedTotal %d; want 1 and 1", n, total)
		}
		h.open()
		ctx, cancel = context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := c.FlushObservations(ctx); err != nil {
			t.Errorf("FlushObservations after the release = %v", err)
		}
		if n, total := c.Abandoned(), c.AbandonedTotal(); n != 0 || total != 1 {
			t.Errorf("after the release: Abandoned %d, AbandonedTotal %d; want 0 and 1", n, total)
		}
		_ = st.srv.Close()
		_ = st.ln.Close()
	})
}

// The connections of a Group share one endpoint: a held call of its
// sec.Config.OnEvent is accounted once, by the group, and the group's
// FlushObservations waits for it.
func TestGroupAccountsOnEventOnce(t *testing.T) {
	leakcheck.Bubble(t, 60*time.Second, func(t *testing.T) {
		st := newSecuredStation(t, testutil.Params(), nil)
		h := newHeldEvent()
		defer h.open()
		ep := st.controlling(t, 11, h.onEvent)
		g, err := client.NewGroup([]string{"a:2404", "b:2404"}, client.WithDialer(st.ln),
			client.WithParams(testutil.Params()), client.WithSecurity(ep))
		if err != nil {
			t.Fatal(err)
		}
		c11Connect(g.Connect)
		synctest.Wait()
		if !ep.Status().Ready {
			t.Fatalf("association not ready: %+v", ep.Status())
		}
		h.armed.Store(true)
		if err := ep.Renew(); err != nil {
			t.Fatal(err)
		}
		<-h.entered
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		err = g.FlushObservations(ctx)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Group.FlushObservations with OnEvent held = %v, want context.DeadlineExceeded", err)
		}
		start := time.Now()
		if err := g.Close(); err != nil || time.Since(start) != 0 {
			t.Errorf("Group.Close with OnEvent held = %v after %v, want nil at once", err, time.Since(start))
		}
		if n, total := g.Abandoned(), g.AbandonedTotal(); n != 1 || total != 1 {
			t.Errorf("after the close, OnEvent held: Abandoned %d, AbandonedTotal %d; want 1 and 1", n, total)
		}
		h.open()
		ctx, cancel = context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := g.FlushObservations(ctx); err != nil {
			t.Errorf("Group.FlushObservations after the release = %v", err)
		}
		if n, total := g.Abandoned(), g.AbandonedTotal(); n != 0 || total != 1 {
			t.Errorf("after the release: Abandoned %d, AbandonedTotal %d; want 0 and 1", n, total)
		}
		_ = st.srv.Close()
		_ = st.ln.Close()
	})
}
