// SPDX-License-Identifier: MIT

package server

import (
	"context"
	"errors"
	"net"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/asdu"
	iec104 "github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/client"
	"github.com/otfabric/go-iec60870-5/iec104/internal/link"
	"github.com/otfabric/go-iec60870-5/iec104/internal/testutil"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
	"github.com/otfabric/go-iec60870-5/sec"
)

// Rows C1, C4, C5, C7, C10 and C11 of the callback matrix (TESTING.md)
// for the security endpoint factory of WithSecurity: it runs outside the
// group's lock on a goroutine of its own, a connection waits for it within
// a bound, and what it returns after nobody waits is discarded.

// factoryRig is a group's associations whose factory blocks, per AIM, on
// a gate the test opens.
type factoryRig struct {
	f       *secFixture
	entered chan uint16
	gates   map[uint16]chan struct{}
	made    atomic.Int32
}

func newFactoryRig(t *testing.T, bound time.Duration, blocking ...uint16) *factoryRig {
	t.Helper()
	r := &factoryRig{f: newSecFixture(t), entered: make(chan uint16, 64), gates: map[uint16]chan struct{}{}}
	for _, aim := range blocking {
		r.gates[aim] = make(chan struct{})
	}
	r.f.set.bound = bound
	r.f.set.newEndpoint = func(_ string, aim uint16) (*sec.Endpoint, error) {
		r.made.Add(1)
		if g, ok := r.gates[aim]; ok {
			r.entered <- aim
			<-g
		}
		return sec.New(sec.Config{Role: sec.Controlled, AssociationID: 9, Identity: r.f.srvID, Trust: r.f.cliID.Pin(), CommonAddr: 1})
	}
	return r
}

// request is a first security message that names aim.
func request(t *testing.T, aim uint16) []byte {
	t.Helper()
	return wire(t, sec.SessionRequest{AIM: aim, AIS: 9, Protocol: sec.Version1, Random: make([]byte, 32)})[0]
}

// associated reports whether err, from the first message of a session,
// says that the session got its association: the key management of the
// association may still refuse the message itself.
func associated(err error) bool {
	for _, e := range []error{errFactory, errFactoryTimeout, errFactoryBusy, errFactoryShare, errLinkClosing, iec104.ErrInvalidOption} {
		if errors.Is(err, e) {
			return false
		}
	}
	return true
}

// waiting is a session of the rig whose route names an AIM on a goroutine
// of its own, as its link would, and can be told that its link closes.
type waiting struct {
	s       *session
	closing chan struct{}
	err     chan error
}

func (r *factoryRig) name(t *testing.T, aim uint16) *waiting {
	t.Helper()
	w := &waiting{s: r.f.session(), closing: make(chan struct{}), err: make(chan error, 1)}
	w.s.r.closing = func() <-chan struct{} { return w.closing }
	w.s.r.Attach(w.s.owner, r.f.now)
	raw := request(t, aim)
	go func() {
		_, _, err := w.s.r.Receive(r.f.now, raw)
		w.err <- err
	}()
	return w
}

func recvErr(t *testing.T, ch <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		return nil
	}
}

func (r *factoryRig) expect(t *testing.T, what string, running, abandoned, discarded int) {
	t.Helper()
	if g, a, d := r.f.set.factories(); g != running || a != abandoned || d != discarded {
		t.Fatalf("%s: factory calls running %d, abandoned %d, discarded %d; want %d, %d, %d", what, g, a, d, running, abandoned, discarded)
	}
}

// placeholder returns the placeholder of aim while the factory runs for
// it: its done channel closes once the call has been settled.
func placeholder(t *testing.T, set *associations, aim uint16) *making {
	t.Helper()
	set.mu.Lock()
	defer set.mu.Unlock()
	m := set.making[aim]
	if m == nil {
		t.Fatalf("no factory call runs for AIM %d", aim)
	}
	return m
}

// inFactory counts the goroutines that are inside the security endpoint
// factory: the only goroutines a closed group may leave, until the
// factory returns.
func inFactory() int {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	n := 0
	for _, g := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(g, "(*associations).make") {
			n++
		}
	}
	return n
}

// TestC1EndpointFactoryOutsideTheGroupLock: while the factory blocks for
// one AIM, another AIM of the same group is associated and released, the
// pending association of a third is shared, and the connection that waits
// stops waiting at once when its link closes. The late result is
// discarded (C7) and nothing is left running.
func TestC1EndpointFactoryOutsideTheGroupLock(t *testing.T) {
	check := leakcheck.Check(t)
	r := newFactoryRig(t, time.Hour, 100)
	blocked := r.name(t, 100)
	if aim := <-r.entered; aim != 100 {
		t.Fatalf("factory entered for AIM %d", aim)
	}

	other := r.f.session()
	other.r.Attach(other.owner, r.f.now)
	if _, _, err := other.r.Receive(r.f.now, request(t, 101)); !associated(err) {
		t.Fatalf("another AIM: %v", err)
	}
	if kept, pending := r.f.set.count(); kept != 0 || pending != 1 {
		t.Fatalf("another AIM: %d kept, %d pending; want 0 and 1", kept, pending)
	}
	other.r.Detach(other.owner) // release takes the group's lock
	if kept, pending := r.f.set.count(); kept != 0 || pending != 0 {
		t.Fatalf("after release: %d kept, %d pending", kept, pending)
	}

	close(blocked.closing)
	if err := recvErr(t, blocked.err, "the waiting connection"); !errors.Is(err, iec104.ErrClosed) {
		t.Fatalf("waiting connection: %v, want ErrClosed", err)
	}
	r.expect(t, "the link closed", 1, 0, 0)
	blocked.s.r.Detach(blocked.s.owner)

	m := placeholder(t, r.f.set, 100)
	close(r.gates[100])
	<-m.done
	r.expect(t, "the factory returned", 0, 0, 1)
	if kept, pending := r.f.set.count(); kept != 0 || pending != 0 {
		t.Fatalf("a late factory result was installed: %d kept, %d pending", kept, pending)
	}
	check()
}

// TestC1EndpointFactoryWaitIsBounded: a connection waits for the factory
// only until the bound; the call is then abandoned and counted, a further
// connection that names the AIM is refused at once instead of waiting
// again, and once the factory returns its result is discarded and the AIM
// can be made again (C7, C11).
func TestC1EndpointFactoryWaitIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const bound = 10 * time.Second
		r := newFactoryRig(t, bound, 100)
		r.f.now = time.Now()
		w := r.name(t, 100)
		<-r.entered
		start := time.Now()
		err := <-w.err
		if !errors.Is(err, errFactoryTimeout) {
			t.Fatalf("after the bound: %v, want errFactoryTimeout", err)
		}
		if waited := time.Since(start); waited != bound {
			t.Fatalf("waited %v, want the bound %v", waited, bound)
		}
		r.expect(t, "abandoned", 1, 1, 0)
		if n := inFactory(); n != 1 {
			t.Fatalf("%d goroutines in the factory, want the abandoned one", n)
		}

		again := r.name(t, 100)
		before := time.Now()
		if err := <-again.err; !errors.Is(err, errFactoryTimeout) || time.Since(before) != 0 {
			t.Fatalf("a connection naming the abandoned AIM: %v after %v; want errFactoryTimeout at once", err, time.Since(before))
		}

		close(r.gates[100])
		synctest.Wait()
		r.expect(t, "the abandoned call returned", 0, 0, 1)
		if kept, pending := r.f.set.count(); kept != 0 || pending != 0 {
			t.Fatalf("a late factory result was installed: %d kept, %d pending", kept, pending)
		}
		w.s.r.Detach(w.s.owner)
		again.s.r.Detach(again.s.owner)

		delete(r.gates, 100) // the factory no longer blocks for AIM 100
		next := r.name(t, 100)
		if err := <-next.err; !associated(err) {
			t.Fatalf("the AIM made again: %v", err)
		}
		if _, pending := r.f.set.count(); pending != 1 || r.made.Load() != 2 {
			t.Fatalf("the AIM made again: %d pending, %d calls; want 1 and 2", pending, r.made.Load())
		}
		next.s.r.Detach(next.s.owner)
	})
}

// TestC5EndpointFactoryBudget: with every unit of the group's factory
// budget held by a blocked call, a connection that names another AIM is
// refused at once, and a kept association is still served.
func TestC5EndpointFactoryBudget(t *testing.T) {
	check := leakcheck.Check(t)
	aims := make([]uint16, factoryBudget)
	for i := range aims {
		aims[i] = 200 + uint16(i)
	}
	r := newFactoryRig(t, time.Hour, aims...)

	ctl := r.f.controlling()
	kept := r.f.session()
	r.f.connect(ctl, kept)
	r.f.carries(ctl, kept, "before")

	var ws []*waiting
	for range aims {
		ws = append(ws, r.name(t, aims[len(ws)]))
		<-r.entered
	}
	extra := r.f.session()
	extra.r.Attach(extra.owner, r.f.now)
	if _, _, err := extra.r.Receive(r.f.now, request(t, 300)); !errors.Is(err, errFactoryBusy) {
		t.Fatalf("an AIM beyond the budget: %v, want errFactoryBusy", err)
	}
	if got := r.made.Load() - 1; got != factoryBudget { // the kept association's call, and the budget
		t.Fatalf("%d factory calls, want %d", got, factoryBudget)
	}
	r.f.carries(ctl, kept, "with the budget used up")
	// Another connection of the kept association needs no factory call.
	again := r.f.session()
	again.r.Attach(again.owner, r.f.now)
	if _, _, err := again.r.Receive(r.f.now, request(t, testAIM)); !associated(err) {
		t.Fatalf("the kept AIM with the budget used up: %v", err)
	}

	for _, w := range ws {
		close(w.closing)
		if err := recvErr(t, w.err, "a waiting connection"); !errors.Is(err, iec104.ErrClosed) {
			t.Fatal(err)
		}
		w.s.r.Detach(w.s.owner)
	}
	for _, aim := range aims {
		m := placeholder(t, r.f.set, aim)
		close(r.gates[aim])
		<-m.done
	}
	r.expect(t, "the factories returned", 0, 0, factoryBudget)
	extra.r.Detach(extra.owner)
	again.r.Detach(again.owner)
	check()
}

// TestC10EndpointFactoryGoexitEndsTheSession: a factory that ends its
// goroutine ends the session that waits for it, and leaves nothing behind.
func TestC10EndpointFactoryGoexitEndsTheSession(t *testing.T) {
	check := leakcheck.Check(t)
	f := newSecFixture(t)
	f.set.newEndpoint = func(string, uint16) (*sec.Endpoint, error) { runtime.Goexit(); return nil, nil }
	var ended atomic.Int32
	s := f.session()
	s.r.abort = func() { ended.Add(1) }
	s.r.Attach(s.owner, f.now)
	_, out, err := s.r.Receive(f.now, request(t, testAIM))
	if !errors.Is(err, errFactory) || !errors.Is(err, iec104.ErrCallbackExited) || len(out) != 0 {
		t.Fatalf("Receive: %d ASDUs, %v; want none and errFactory", len(out), err)
	}
	if ended.Load() != 1 {
		t.Fatal("the session was not ended")
	}
	if kept, pending := f.set.count(); kept != 0 || pending != 0 {
		t.Fatalf("%d kept and %d pending after the factory ended its goroutine", kept, pending)
	}
	s.r.Detach(s.owner)
	check()
}

// secureServer serves WithSecurity with factory on a local listener and
// returns the server and its address; the caller closes it.
func secureServer(t *testing.T, factory func(group string, aim uint16) (*sec.Endpoint, error)) (*Server, string, chan error) {
	t.Helper()
	srv, err := New(HandlerFunc(func(*Session, *asdu.ASDU) {}), WithParams(testutil.Params()),
		WithLogger(iec60870.NopLogger()), WithSecurity(factory))
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	return srv, ln.Addr().String(), served
}

// dialSecure connects a controlling station with security to addr on a
// goroutine of its own, since the connection is not established while the
// factory does not return; the first security message it sends names
// testAIM. The returned function waits for the attempt and closes what it
// connected.
func dialSecure(f *secFixture, addr string) func() {
	ep := f.controlling()
	done := make(chan struct{})
	var c *client.Client
	go func() {
		defer close(done)
		c, _ = client.Dial(context.Background(), addr, client.WithParams(testutil.Params()),
			client.WithLogger(iec60870.NopLogger()), client.WithSecurity(ep))
	}()
	return func() {
		<-done
		if c != nil {
			_ = c.Close()
		}
	}
}

// TestC11ServerCloseWithAbandonedFactory: Server.Close returns while the
// factory blocks, leaving only the factory's goroutine, counted; when the
// factory returns, its result is discarded and nothing is left.
func TestC11ServerCloseWithAbandonedFactory(t *testing.T) {
	check := leakcheck.Check(t)
	f := newSecFixture(t)
	entered, gate := make(chan struct{}, 1), make(chan struct{})
	srv, addr, served := secureServer(t, func(string, uint16) (*sec.Endpoint, error) {
		entered <- struct{}{}
		<-gate
		return sec.New(sec.Config{Role: sec.Controlled, AssociationID: 9, Identity: f.srvID, Trust: f.cliID.Pin(), CommonAddr: 1})
	})
	hangUp := dialSecure(f, addr)
	<-entered
	if err := srv.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-served; !errors.Is(err, ErrServerClosed) {
		t.Fatalf("Serve: %v", err)
	}
	set := srv.groups[0].assoc
	if g, _, _ := set.factories(); g != 1 || inFactory() != 1 {
		t.Fatalf("after Close: %d factory calls counted, %d goroutines in the factory; want 1 and 1", g, inFactory())
	}
	m := placeholder(t, set, testAIM)
	close(gate)
	<-m.done
	if kept, pending := set.count(); kept != 0 || pending != 0 {
		t.Fatalf("a factory result after Close was installed: %d kept, %d pending", kept, pending)
	}
	hangUp()
	check()
}

// TestC4EndpointFactoryClosesTheServer: a factory that calls Server.Close
// does not deadlock: Close returns, and the factory's result is discarded.
func TestC4EndpointFactoryClosesTheServer(t *testing.T) {
	check := leakcheck.Check(t)
	f := newSecFixture(t)
	closed := make(chan error, 1)
	var srv *Server
	ready, settled := make(chan struct{}), make(chan (<-chan struct{}), 1)
	srv, addr, served := secureServer(t, func(string, uint16) (*sec.Endpoint, error) {
		<-ready
		settled <- placeholder(t, srv.groups[0].assoc, testAIM).done
		closed <- srv.Close()
		return sec.New(sec.Config{Role: sec.Controlled, AssociationID: 9, Identity: f.srvID, Trust: f.cliID.Pin(), CommonAddr: 1})
	})
	close(ready) // srv is set
	hangUp := dialSecure(f, addr)
	if err := recvErr(t, closed, "Close from the factory"); err != nil {
		t.Fatal(err)
	}
	if err := <-served; !errors.Is(err, ErrServerClosed) {
		t.Fatalf("Serve: %v", err)
	}
	set := srv.groups[0].assoc
	<-<-settled
	if kept, pending := set.count(); kept != 0 || pending != 0 {
		t.Fatalf("installed after Close: %d kept, %d pending", kept, pending)
	}
	hangUp()
	check()
}

// TestSessionClosingBeforeItsLinkExists: a session's link goroutines start
// before the session records the link, so a message may ask for the
// closing signal first: it gets none (a nil channel, which a wait for the
// endpoint factory never selects), and the link's once it is recorded.
func TestSessionClosingBeforeItsLinkExists(t *testing.T) {
	s := &Session{}
	if ch := s.closing(); ch != nil {
		t.Fatalf("closing before the link exists: %v, want nil", ch)
	}
	station, peer := net.Pipe()
	defer func() { _ = peer.Close() }()
	l := link.New(station, link.Config{Role: link.Controlled, Params: testutil.Params()})
	s.lk.Store(l)
	if s.closing() != l.Closing() {
		t.Fatal("closing is not the link's")
	}
	_ = l.Close()
	select {
	case <-s.closing():
	case <-time.After(10 * time.Second): // bounds a hang only
		t.Fatal("closing not closed by the link's Close")
	}
	<-l.Dispatched()
}
