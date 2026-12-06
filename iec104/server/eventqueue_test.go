// SPDX-License-Identifier: MIT

package server

import (
	"context"
	"net/netip"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec104/internal/testutil"
	"github.com/otfabric/go-iec60870-5/sec"
)

// eventServer is a server with security whose factory makes the endpoints
// of f, with onEvent as their OnEvent (none when nil); made records each
// endpoint the factory made. f.set is the server's default group.
func eventServer(t *testing.T, f *secFixture, onEvent func(aim uint16) func(sec.Event), made func(*sec.Endpoint)) *Server {
	t.Helper()
	factory := func(_ string, aim uint16) (*sec.Endpoint, error) {
		cfg := sec.Config{Role: sec.Controlled, AssociationID: 9, Identity: f.srvID, Trust: f.cliID.Pin(), CommonAddr: 1}
		if onEvent != nil {
			cfg.OnEvent = onEvent(aim)
		}
		ep, err := sec.New(cfg)
		if err == nil && made != nil {
			made(ep)
		}
		return ep, err
	}
	srv, err := New(HandlerFunc(func(*Session, *asdu.ASDU) {}), WithParams(testutil.Params()),
		WithLogger(iec60870.NopLogger()), WithSecurity(factory))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	f.set = srv.groups[0].assoc
	return srv
}

// unbound runs a session of source src that names aim with a Session
// Request and Secure Data nothing authenticates, and ends.
func (f *secFixture) unbound(t *testing.T, aim uint16, src netip.Prefix) {
	t.Helper()
	s := f.session()
	s.r.source = src
	s.r.Attach(s.owner, f.now)
	_, _, _ = s.r.Receive(f.now, request(t, aim))
	_, _, _ = s.r.Receive(f.now, wire(t, sec.SecureData{AIM: aim, AIS: 9, Sequence: 1 << 20, Payload: make([]byte, 40)})[0])
	s.r.Detach(s.owner)
}

// Sessions that name an AIM and end before a message authenticates them
// leave nothing of their associations with the server: its lanes are those
// it had, and every endpoint the factory made for them is collected.
func TestLanesOfAssociationsThatAreNotKept(t *testing.T) {
	f := newSecFixture(t)
	var (
		mu   sync.Mutex
		eps  []weak.Pointer[sec.Endpoint]
		made atomic.Int64
	)
	srv := eventServer(t, f, nil, func(ep *sec.Endpoint) {
		made.Add(1)
		mu.Lock()
		eps = append(eps, weak.Make(ep))
		mu.Unlock()
	})
	base := len(srv.running.LaneList())
	var ms runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&ms)
	heap0 := ms.HeapAlloc

	const n = 2000
	for range n {
		f.unbound(t, testAIM, netip.Prefix{})
	}
	if kept, pending := f.set.count(); kept != 0 || pending != 0 {
		t.Fatalf("kept %d, pending %d associations after the sessions ended", kept, pending)
	}
	if made.Load() != n {
		t.Fatalf("the factory made %d endpoints, want %d", made.Load(), n)
	}
	if got := len(srv.running.LaneList()); got != base {
		t.Errorf("the server has %d lanes after %d sessions, want %d", got, n, base)
	}
	runtime.GC()
	runtime.GC()
	live := 0
	mu.Lock()
	for _, p := range eps {
		if p.Value() != nil {
			live++
		}
	}
	eps = nil
	mu.Unlock()
	if live != 0 {
		t.Errorf("%d of %d endpoints of associations that were not kept are still reachable", live, n)
	}
	runtime.ReadMemStats(&ms)
	if grown := int64(ms.HeapAlloc) - int64(heap0); grown > 1<<20 {
		t.Errorf("the heap grew %d KiB over %d sessions that ended", grown/1024, n)
	}

	// A kept association's lane is the server's from then on, once.
	ctl := f.controlling()
	f.connect(ctl, f.session())
	f.connect(f.controlling(), f.session())
	if got := len(srv.running.LaneList()); got != base+1 {
		t.Errorf("the server has %d lanes with one kept association, want %d", got, base+1)
	}
}

// heldEvents is an OnEvent per AIM that holds the calls for every AIM but
// keep until release, and records the calls running at once.
type heldEvents struct {
	keep    uint16
	release chan struct{}

	running, most, told atomic.Int64
	kept                chan sec.Event
}

func newHeldEvents(keep uint16) *heldEvents {
	return &heldEvents{keep: keep, release: make(chan struct{}), kept: make(chan sec.Event, 64)}
}

func (h *heldEvents) onEvent(aim uint16) func(sec.Event) {
	if aim == h.keep {
		return func(e sec.Event) { h.kept <- e }
	}
	return func(sec.Event) {
		n := h.running.Add(1)
		for {
			m := h.most.Load()
			if n <= m || h.most.CompareAndSwap(m, n) {
				break
			}
		}
		<-h.release
		h.running.Add(-1)
		h.told.Add(1)
	}
}

// eventsPerSession returns how many security events f.unbound raises.
func eventsPerSession(t *testing.T) int64 {
	f := newSecFixture(t)
	var told atomic.Int64
	srv := eventServer(t, f, func(uint16) func(sec.Event) { return func(sec.Event) { told.Add(1) } }, nil)
	f.unbound(t, 8, netip.Prefix{})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.FlushObservations(ctx); err != nil {
		t.Fatal(err)
	}
	if told.Load() == 0 || srv.DroppedSecurityEvents() != 0 {
		t.Fatalf("one session: %d events told, %d dropped", told.Load(), srv.DroppedSecurityEvents())
	}
	return told.Load()
}

// The security events of sessions that are not bound to an association
// are told on one queue of the group: however many such sessions there
// are, one OnEvent call of theirs runs at a time and sec.EventQueueLength
// wait at most, those of one source an eighth of that; the rest are
// dropped and counted. The events of a kept association are told
// meanwhile, and everything is told or counted once the calls return.
func TestEventsOfUnboundSessionsAreBounded(t *testing.T) {
	per := eventsPerSession(t)
	f := newSecFixture(t)
	h := newHeldEvents(testAIM)
	srv := eventServer(t, f, h.onEvent, nil)
	base := runtime.NumGoroutine()

	const n = 1000
	a := netip.MustParsePrefix("192.0.2.1/32")
	b := netip.MustParsePrefix("2001:db8::/64")
	for i := range n {
		f.unbound(t, uint16(8+i%2), a) // pending associations of other AIMs
	}
	f.unbound(t, 8, b)
	if kept, pending := f.set.count(); kept != 0 || pending != 0 {
		t.Fatalf("kept %d, pending %d associations after the sessions ended", kept, pending)
	}
	if got := h.most.Load(); got > 1 {
		t.Errorf("%d OnEvent calls ran at once", got)
	}
	if got := runtime.NumGoroutine() - base; got > 2 {
		t.Errorf("%d goroutines more while the calls are held", got)
	}
	queued := int64(sec.EventQueueLength)
	if d := srv.DroppedSecurityEvents(); int64(d) < (n+1)*per-queued {
		t.Errorf("%d events dropped of %d, with %d at most queued", d, (n+1)*per, queued)
	}

	// The kept association: its events are told while the others are held.
	ctl := f.controlling()
	f.connect(ctl, f.session())
	select {
	case <-h.kept:
	case <-time.After(10 * time.Second):
		t.Fatal("no event of the kept association was told while the others were held")
	}
	// Sessions that name the kept AIM and are not bound queue theirs with
	// the others, not on the kept association's lane: source a has its
	// share queued, so they are dropped.
	before := int64(srv.DroppedSecurityEvents())
	for range n {
		f.unbound(t, testAIM, a)
	}
	ep := f.set.byAIM[testAIM]
	if d := ep.DroppedSecurityEvents(); d != 0 {
		t.Errorf("the kept association dropped %d events", d)
	}

	close(h.release)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.FlushObservations(ctx); err != nil {
		t.Fatal(err)
	}
	if told := h.told.Load(); told > unboundShare+per {
		t.Errorf("%d events of source a and b told, want at most %d", told, unboundShare+per)
	}
	if told := h.told.Load(); told+before != (n+1)*per {
		t.Errorf("%d events told and %d dropped, want %d in all", told, before, (n+1)*per)
	}
	if d := int64(srv.DroppedSecurityEvents()) - before; d < n {
		t.Errorf("%d events of %d sessions that named the kept AIM dropped", d, n)
	}
	if h.running.Load() != 0 {
		t.Errorf("%d calls still run", h.running.Load())
	}
	deadline := time.Now().Add(10 * time.Second)
	for runtime.NumGoroutine() > base && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := runtime.NumGoroutine() - base; got > 0 {
		t.Errorf("%d goroutines more after the calls returned", got)
	}
}

// The connections of one source hold at most an eighth of the queue of
// unbound sessions' events: another source's events are told after them.
func TestEventsOfUnboundSessionsBySource(t *testing.T) {
	per := eventsPerSession(t)
	f := newSecFixture(t)
	var (
		mu    sync.Mutex
		order []string
	)
	release := make(chan struct{})
	var first sync.Once
	srv := eventServer(t, f, func(aim uint16) func(sec.Event) {
		return func(sec.Event) {
			first.Do(func() { <-release })
			mu.Lock()
			order = append(order, map[uint16]string{8: "a", 9: "b", 10: "none"}[aim])
			mu.Unlock()
		}
	}, nil)
	a := netip.MustParsePrefix("192.0.2.1/32")
	b := netip.MustParsePrefix("192.0.2.2/32")
	for range 200 {
		f.unbound(t, 8, a)
	}
	f.unbound(t, 9, b)
	for range 200 {
		f.unbound(t, 10, netip.Prefix{})
	}
	close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.FlushObservations(ctx); err != nil {
		t.Fatal(err)
	}
	count := map[string]int64{}
	for _, s := range order {
		count[s]++
	}
	if count["a"] != unboundShare || count["none"] != unboundShare || count["b"] != per {
		t.Errorf("told by source: %v, want a and none %d each, b %d", count, unboundShare, per)
	}
	if d := int64(srv.DroppedSecurityEvents()); d != 400*per-2*unboundShare {
		t.Errorf("%d events dropped, want %d", d, 400*per-2*unboundShare)
	}
}

// The queue of unbound sessions' events holds sec.EventQueueLength events
// besides the one running, whatever the sources: past that they are
// dropped and counted. A server without security has none.
func TestEventsOfUnboundSessionsQueueBound(t *testing.T) {
	per := eventsPerSession(t)
	f := newSecFixture(t)
	var told atomic.Int64
	release := make(chan struct{})
	var first sync.Once
	srv := eventServer(t, f, func(uint16) func(sec.Event) {
		return func(sec.Event) {
			first.Do(func() { <-release })
			told.Add(1)
		}
	}, nil)
	const sources, each = 10, 20
	for i := range sources {
		src := netip.PrefixFrom(netip.AddrFrom4([4]byte{192, 0, 2, byte(i + 1)}), 32)
		for range each {
			f.unbound(t, 8, src)
		}
	}
	close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.FlushObservations(ctx); err != nil {
		t.Fatal(err)
	}
	all := int64(sources * each * per)
	if got := told.Load(); got != 1+sec.EventQueueLength {
		t.Errorf("%d events told, want %d", got, 1+sec.EventQueueLength)
	}
	if d := int64(srv.DroppedSecurityEvents()); d != all-1-sec.EventQueueLength {
		t.Errorf("%d events dropped, want %d", d, all-1-sec.EventQueueLength)
	}

	plain, err := New(HandlerFunc(func(*Session, *asdu.ASDU) {}), WithLogger(iec60870.NopLogger()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = plain.Close() }()
	if d := plain.DroppedSecurityEvents(); d != 0 {
		t.Errorf("a server without security dropped %d security events", d)
	}
}

// commit of an AIM that has no pending association, or another endpoint
// than the pending one, keeps nothing and accounts no lane.
func TestCommitOfAnotherEndpointKeepsNothing(t *testing.T) {
	f := newSecFixture(t)
	srv := eventServer(t, f, nil, nil)
	base := len(srv.running.LaneList())
	s := f.session()
	s.r.Attach(s.owner, f.now)
	if _, _, err := s.r.Receive(f.now, request(t, testAIM)); !associated(err) {
		t.Fatal(err)
	}
	other := f.controlling()
	f.set.commit(testAIM, other)
	f.set.commit(testAIM+1, other)
	if kept, pending := f.set.count(); kept != 0 || pending != 1 {
		t.Errorf("kept %d, pending %d after commits of another endpoint", kept, pending)
	}
	if got := len(srv.running.LaneList()); got != base {
		t.Errorf("the server has %d lanes, want %d", got, base)
	}
	s.r.Detach(s.owner)
}
