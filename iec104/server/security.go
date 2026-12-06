// SPDX-License-Identifier: MIT

package server

import (
	"errors"
	"fmt"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	iec104 "github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/internal/callback"
	"github.com/otfabric/go-iec60870-5/internal/lane"
	"github.com/otfabric/go-iec60870-5/internal/logx"
	"github.com/otfabric/go-iec60870-5/internal/secbind"
	"github.com/otfabric/go-iec60870-5/sec"
)

// associations are the associations of a redundancy group: one per
// controlling station, by its AIM. An association is made when that
// station is first heard; it is kept once a message has authenticated a
// connection for it, and dropped with the last connection that waits for
// that otherwise.
//
// The endpoint factory (newEndpoint) is application code: it runs on a
// goroutine of its own, never under mu and never on a link's goroutine. A
// placeholder (making) marks the AIM while it runs, so that one call at a
// time makes the association of an AIM; at most factoryBudget calls run at
// once in a group, and at most factoryPerSource of them for AIMs that
// connections of one source (sourceOf) named first. A connection waits for the call within bound and until
// its link begins closing; a call still running past bound is abandoned:
// it keeps its placeholder and its unit of the budget, counted in
// abandoned, until it returns, and what it returns then is discarded.
type associations struct {
	group       string
	params      asdu.Params
	newEndpoint func(group string, aim uint16) (*sec.Endpoint, error)
	// bound is how long a connection waits for the factory: the link
	// parameter t2, so that the link can still acknowledge in time.
	bound time.Duration
	// account, when set, is given every association that is kept, so that
	// the server accounts the lane of its security events.
	account func(*sec.Endpoint)
	// unbound queues the security events of the group's connections that
	// are not bound to an association.
	unbound *unboundEvents

	mu      sync.Mutex
	byAIM   map[uint16]*sec.Endpoint // authenticated
	pending map[uint16]*pendingAssoc // made, nothing authenticated yet
	making  map[uint16]*making       // the factory runs for these
	// makingBy counts the placeholders in making by the source of the
	// connection that named the AIM first, until the call returns.
	makingBy map[netip.Prefix]int
	// abandoned counts the factory calls still running that no
	// connection waits for any more; discarded counts the results of
	// factory calls that nobody waited for when they returned.
	abandoned, discarded int
}

// factoryBudget bounds how many calls of the endpoint factory run at once
// in a redundancy group, abandoned ones included. A controlling station
// that names another AIM while the budget is used up is refused at once.
const factoryBudget = 8

// factoryPerSource bounds the calls of factoryBudget that the connections
// of one source (one IPv4 address, or one IPv6 /64 prefix) start, abandoned
// ones included, so that it takes 8 sources to use up the budget. A
// connection whose source has its share running is refused at once when
// it names an AIM that needs a call; one whose address is not an IP
// address has no share.
const factoryPerSource = factoryBudget / 8

// pendingAssoc is an association no message has authenticated yet, and
// how many connections wait for one.
type pendingAssoc struct {
	ep   *sec.Endpoint
	refs int
}

// making is the placeholder of an AIM while the factory runs for it.
type making struct {
	source   netip.Prefix  // of the connection that named the AIM first; may be invalid
	done     chan struct{} // closed when the factory has returned
	deadline time.Time     // the connections wait until then at most
	refs     int           // connections that wait for it
	// Set under associations.mu when the factory has returned.
	finished, installed, abandoned bool
	ep                             *sec.Endpoint
	err                            error
}

var (
	// errFactory is why a session ends whose security endpoint factory
	// (see [WithSecurity]) did not return normally.
	errFactory = errors.New("security endpoint factory did not return normally")
	// errFactoryTimeout is why a message is discarded whose association
	// the factory did not make within the bound.
	errFactoryTimeout = errors.New("security endpoint factory did not return in time")
	// errFactoryBusy is why a message is discarded that names an AIM while
	// the group's factory budget is used up.
	errFactoryBusy = errors.New("security endpoint factory: too many calls running")
	// errFactoryShare is why a message is discarded that names an AIM
	// while the calls started for its connection's source use up its share
	// of the budget.
	errFactoryShare = errors.New("security endpoint factory: too many calls running for this address")
	// errLinkClosing is why a connection stopped waiting for the factory:
	// its link began closing.
	errLinkClosing = fmt.Errorf("%w: waiting for the security endpoint factory", iec104.ErrClosed)
)

// acquire returns the association of the controlling station aim for a
// connection that names it: the kept one, or the pending one, made on
// first use. pending reports the latter; the caller then calls release or
// commit. The factory runs outside mu on a goroutine of its own (make);
// acquire waits for it until its placeholder's deadline or until closing
// is closed, whichever comes first, and installs nothing itself. A factory
// that does not return normally is logged to log and reported as
// errFactory. src is the source of the connection (sourceOf), invalid when
// it has none: a call it starts counts against its share until it returns.
func (a *associations) acquire(aim uint16, src netip.Prefix, log *logx.Logger, closing <-chan struct{}) (ep *sec.Endpoint, pending bool, err error) {
	a.mu.Lock()
	if ep, ok := a.byAIM[aim]; ok {
		a.mu.Unlock()
		return ep, false, nil
	}
	if p, ok := a.pending[aim]; ok {
		p.refs++
		a.mu.Unlock()
		return p.ep, true, nil
	}
	m := a.making[aim]
	switch {
	case m == nil && len(a.making) >= factoryBudget:
		a.mu.Unlock()
		return nil, false, errFactoryBusy
	case m == nil && src.IsValid() && a.makingBy[src] >= factoryPerSource:
		a.mu.Unlock()
		return nil, false, errFactoryShare
	case m == nil:
		m = &making{source: src, done: make(chan struct{}), deadline: time.Now().Add(a.bound)}
		if a.making == nil {
			a.making = map[uint16]*making{}
		}
		a.making[aim] = m
		if src.IsValid() {
			if a.makingBy == nil {
				a.makingBy = map[netip.Prefix]int{}
			}
			a.makingBy[src]++
		}
		go a.make(aim, m, log)
	case m.abandoned:
		a.mu.Unlock()
		return nil, false, errFactoryTimeout
	}
	m.refs++
	a.mu.Unlock()

	timer := time.NewTimer(time.Until(m.deadline))
	defer timer.Stop()
	var gaveUp error
	select {
	case <-m.done:
	case <-closing:
		gaveUp = errLinkClosing
	case <-timer.C:
		gaveUp = errFactoryTimeout
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if m.finished {
		// Returned in time, perhaps just as this connection gave up: the
		// connection's reference went to the pending association.
		if m.installed {
			return m.ep, true, nil
		}
		return nil, false, m.err
	}
	m.refs--
	if gaveUp == errFactoryTimeout && !m.abandoned {
		m.abandoned = true
		a.abandoned++
	}
	return nil, false, gaveUp
}

// make runs the factory for aim and settles its placeholder m, also when
// the factory panics or ends its goroutine.
func (a *associations) make(aim uint16, m *making, log *logx.Logger) {
	var ep *sec.Endpoint
	var err error
	normal := false
	defer func() {
		if !normal {
			// runtime.Goexit: callback.Call cannot report it.
			ep, err = nil, fmt.Errorf("%w: %w", errFactory, iec104.ErrCallbackExited)
		}
		a.settle(aim, m, ep, err, log)
	}()
	if cerr := callback.Call(log.Security(), "security endpoint factory", func() { ep, err = a.newEndpoint(a.group, aim) }); cerr != nil {
		ep, err = nil, fmt.Errorf("%w: %w", errFactory, cerr)
	} else if err == nil && (ep == nil || ep.Role() != sec.Controlled) {
		ep, err = nil, fmt.Errorf("%w: security of redundancy group %q, AIM %d: the endpoint needs the controlled role",
			iec104.ErrInvalidOption, a.group, aim)
	}
	normal = true
}

// settle records what the factory returned for aim and installs the
// association as pending only if a connection still waits for it; the
// placeholder goes, so that the AIM can be made again.
func (a *associations) settle(aim uint16, m *making, ep *sec.Endpoint, err error, log *logx.Logger) {
	a.mu.Lock()
	m.finished, m.err = true, err
	if a.making[aim] == m {
		delete(a.making, aim)
	}
	if m.source.IsValid() {
		if a.makingBy[m.source]--; a.makingBy[m.source] == 0 {
			delete(a.makingBy, m.source)
		}
	}
	wasAbandoned := m.abandoned
	if wasAbandoned {
		a.abandoned--
	}
	discarded := false
	if err == nil {
		if m.refs > 0 {
			if a.pending == nil {
				a.pending = map[uint16]*pendingAssoc{}
			}
			a.pending[aim] = &pendingAssoc{ep: ep, refs: m.refs}
			m.ep, m.installed = ep, true
		} else {
			a.discarded++
			discarded = true
		}
	}
	a.mu.Unlock()
	close(m.done)
	if discarded {
		log.Security().Warn("security endpoint factory returned after every connection stopped waiting: discarded",
			"aim", aim, "abandoned", wasAbandoned)
	}
}

// release is called by a connection that acquired the pending association
// aim and stops waiting for it; the last one drops it.
func (a *associations) release(aim uint16, ep *sec.Endpoint) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if p, ok := a.pending[aim]; ok && p.ep == ep {
		if p.refs--; p.refs == 0 {
			delete(a.pending, aim)
		}
	}
}

// commit keeps the pending association aim: a message has authenticated a
// connection for it. The connection stops waiting. The server accounts the
// lane of the association's security events from now on.
func (a *associations) commit(aim uint16, ep *sec.Endpoint) {
	a.mu.Lock()
	p, ok := a.pending[aim]
	if !ok || p.ep != ep {
		a.mu.Unlock()
		return
	}
	if p.refs--; p.refs == 0 {
		delete(a.pending, aim)
	}
	if a.byAIM == nil {
		a.byAIM = map[uint16]*sec.Endpoint{}
	}
	a.byAIM[aim] = ep
	a.mu.Unlock()
	if a.account != nil {
		a.account(ep)
	}
}

// unboundEvents is the queue of the security events of a group's
// connections that are not bound to an association yet (route): what an
// association that no message has authenticated reports, and what the
// key management of a connection reports before it carries a kept
// association. One goroutine tells them to sec.Config.OnEvent of their
// Endpoint, in order. The queue holds sec.EventQueueLength events, and
// the connections of one source (sourceOf; those without one are one
// source) hold at most unboundShare of them; an event past either is
// dropped and counted. The events of a kept association, of the
// connection that carries it, are on the lane of its Endpoint: these never
// take their room or their goroutine.
type unboundEvents struct {
	lane lane.Lane

	mu    sync.Mutex
	by    map[netip.Prefix]int // queued or running, by source
	share atomic.Uint64        // dropped for the share of the source
}

// unboundShare is the part of the unbound events queue that the
// connections of one source may hold: an eighth, below the whole.
const unboundShare = max(1, sec.EventQueueLength/8)

func newUnboundEvents() *unboundEvents {
	u := &unboundEvents{by: map[netip.Prefix]int{}}
	u.lane.Max = sec.EventQueueLength
	return u
}

// put returns what queues the events of a connection of source src (the
// zero Prefix when it has none) for secbind.ReceiveAs.
func (u *unboundEvents) put(src netip.Prefix) func(func()) bool {
	return func(f func()) bool {
		u.mu.Lock()
		if u.by[src] >= unboundShare {
			u.mu.Unlock()
			u.share.Add(1)
			return false
		}
		u.by[src]++
		u.mu.Unlock()
		if u.lane.Put(func() { defer u.done(src); f() }) {
			return true
		}
		u.done(src)
		return false
	}
}

// done gives back the room of an event of src.
func (u *unboundEvents) done(src netip.Prefix) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.by[src]--; u.by[src] <= 0 {
		delete(u.by, src)
	}
}

// dropped returns how many events the queue dropped: past the share of
// their source, past its length, or whose OnEvent ended its goroutine.
func (u *unboundEvents) dropped() uint64 { return u.share.Load() + u.lane.Dropped() }

// count returns how many associations are kept and pending.
func (a *associations) count() (kept, pending int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.byAIM), len(a.pending)
}

// factories returns how many factory calls run, how many of them no
// connection waits for any more, and how many results were discarded.
func (a *associations) factories() (running, abandoned, discarded int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.making), a.abandoned, a.discarded
}

// errUnbound is why a session discards what it receives before the
// controlling station has said which association it uses.
var errUnbound = errors.New("no association yet: waiting for a security message")

// route is the security of one session, the link.Security of its link. It
// binds the session to the association of the controlling station that the
// first security message names, once a message on the session has been
// authenticated for that association, and from then on hands everything to
// that association, which other sessions of the same station (a client
// redundancy group) share. Until then the session's key management runs on
// its own (secbind.ReceiveAs): it neither carries nor changes the
// association.
//
// The link calls it from its protocol goroutine only; ep is published for
// the session's other goroutines.
type route struct {
	set *associations
	log *logx.Logger
	// abort ends the session; nil in tests that have none.
	abort func()
	// closing returns a channel closed when the session's link begins
	// closing; nil in tests that have none.
	closing func() <-chan struct{}
	// bound, when not nil, is called on the link's goroutine once the
	// session is bound to its association.
	bound func()
	// source is the source of the session's connection (sourceOf), for
	// the share of factory calls; invalid when it has none.
	source netip.Prefix
	// events queues the security events of the session until it is bound
	// (set.unbound, for source); made on first use.
	events func(func()) bool

	ep      atomic.Pointer[sec.Endpoint]
	owner   any // the link, while data transfer is started and ep is nil
	started bool

	// The association the session waits to be bound to, while ep is nil.
	cand        *sec.Endpoint
	candAIM     uint16
	candPending bool // acquired as pending: released or committed
}

// endpoint returns the association of the session, nil until it is bound.
func (r *route) endpoint() *sec.Endpoint { return r.ep.Load() }

func (r *route) Attach(owner any, now time.Time) (out [][]byte) {
	if ep := r.endpoint(); ep != nil {
		return ep.Attach(owner, now)
	}
	r.owner, r.started = owner, true
	return nil
}

func (r *route) Detach(owner any) {
	if ep := r.endpoint(); ep != nil {
		ep.Detach(owner)
		return
	}
	r.drop(owner)
	r.owner, r.started = nil, false
}

// drop gives up the association the session waits for.
func (r *route) drop(owner any) {
	cand := r.cand
	if cand == nil {
		return
	}
	cand.Detach(owner) // drops what the session's key management began
	if r.candPending {
		r.set.release(r.candAIM, cand)
	}
	r.cand, r.candPending = nil, false
}

// Owns reports true for a started session that is not bound yet, so that
// the link hands it what it receives.
func (r *route) Owns(owner any) bool {
	if ep := r.endpoint(); ep != nil {
		return ep.Owns(owner)
	}
	return r.started && r.owner == owner
}

func (r *route) Receive(now time.Time, raw []byte) (data []byte, out [][]byte, err error) {
	if ep := r.endpoint(); ep != nil {
		return ep.Receive(now, raw)
	}
	if aim, ok := sec.AssociationOf(raw, r.set.params); ok && (r.cand == nil || aim != r.candAIM) {
		// The first message, or one that names another controlling station.
		r.drop(r.owner)
		var closing <-chan struct{}
		if r.closing != nil {
			closing = r.closing()
		}
		ep, pending, err := r.set.acquire(aim, r.source, r.log, closing)
		if err != nil {
			if errors.Is(err, errFactory) && r.abort != nil {
				r.abort()
			}
			r.log.Security().Warn("no association for the controlling station", "aim", aim, "error", err)
			return nil, nil, err
		}
		r.cand, r.candAIM, r.candPending = ep, aim, pending
	}
	if r.cand == nil {
		if len(raw) > 0 && !asdu.TypeID(raw[0]).IsSecurity() {
			return nil, nil, fmt.Errorf("%w: %s", sec.ErrUnsecured, asdu.TypeID(raw[0]))
		}
		return nil, nil, errUnbound
	}
	if r.events == nil && r.set.unbound != nil {
		r.events = r.set.unbound.put(r.source)
	}
	data, out, bound, err := secbind.ReceiveAs(r.cand, r.owner, now, raw, r.events)
	if bound {
		ep := r.cand
		if r.candPending {
			r.set.commit(r.candAIM, ep)
		}
		r.cand, r.candPending = nil, false
		r.ep.Store(ep)
		r.owner = nil
		r.log.Security().Debug("session bound to the association of the controlling station", "aim", r.candAIM)
		if r.bound != nil {
			r.bound()
		}
	}
	return data, out, err
}

func (r *route) Protect(now time.Time, data []byte) (out [][]byte, err error) {
	if ep := r.endpoint(); ep != nil {
		return ep.Protect(now, data)
	}
	return nil, sec.ErrNotReady
}

func (r *route) Tick(now time.Time) [][]byte {
	if ep := r.endpoint(); ep != nil {
		return ep.Tick(now)
	}
	return nil
}

func (r *route) Deadline() time.Time {
	if ep := r.endpoint(); ep != nil {
		return ep.Deadline()
	}
	return time.Time{}
}

// Changed is nil until the session is bound: binding happens on the link's
// own goroutine, which looks again afterwards.
func (r *route) Changed() <-chan struct{} {
	if ep := r.endpoint(); ep != nil {
		return ep.Changed()
	}
	return nil
}
