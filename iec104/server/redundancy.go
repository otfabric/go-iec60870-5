// SPDX-License-Identifier: MIT

package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"

	"github.com/otfabric/go-iec60870-5/asdu"
	iec104 "github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/sec"
)

// DefaultEventQueue is the number of events a redundancy group buffers when
// [WithEventQueue] is not used.
const DefaultEventQueue = 1024

// RedundancyGroup declares a redundancy group of a controlled station: the
// connections of one controlling station (or of several that back each
// other up), of which one has data transfer started at a time
// (IEC 60870-5-104 edition 2, clause 10, "Redundant connections"). A STARTDT
// on another connection takes over: the connection that was started is
// closed, so that nothing more is sent on it. Closing it is how this package
// keeps one connection started, not a requirement taken from clause 10. One
// in STOPDT stays up, as a standby.
//
// A client that is taken over and reconnects with STARTDT takes over in
// turn. The standbys of a group reconnect without it, as
// [github.com/otfabric/go-iec60870-5/iec104/client.Group] does, or a client with
// WithAutoStart(false).
//
// Each group has its own event queue, see [Server.Enqueue].
//
// Over TLS only a connection with a client certificate the tls.Config
// verified takes a group over; with security ([WithSecurity]) a connection
// takes a declared group over with its STARTDT before it is bound to its
// association, and no event goes out on it until it is (see
// [WithRedundancyGroups]).
type RedundancyGroup struct {
	// Name identifies the group in [Session.Group], logs and
	// [Server.Pending].
	Name string

	// Allow lists the clients that belong to the group, as IP addresses
	// ("10.0.0.5") or prefixes ("10.0.0.0/24"). An empty list accepts any
	// client that no earlier group claimed, so a catch-all group goes last.
	Allow []string
}

// WithRedundancyGroups declares the redundancy groups of the station. A
// connection belongs to the first group that allows its address; one that no
// group allows is closed before any protocol exchange.
//
// Without this option there is one group, "default", for every client. It is
// only a queue: its connections are independent sessions, each with its own
// STARTDT and STOPDT, and none is closed because another one started. Its
// queue ([Server.Enqueue]) goes to the connection that started data
// transfer last. With [WithSecurity] that is the last one to start among
// those whose association is bound (a message of the controlling station
// authenticated on it): a connection that has not authenticated takes the
// queue from no other, and is given it once it is bound while started.
// Without WithSecurity any admitted connection's STARTDT takes the queue;
// one declared group per controlling station, with Allow lists, gives each
// its own (see SECURITY.md).
//
// With [WithTLS], in a declared group and in the default one, only a
// connection on which the tls.Config verified a client certificate becomes
// the active one: another gets its STARTDT con, closes no connection and
// takes no event. With WithSecurity a declared group switches on STARTDT
// without a new authentication on that connection: the group's
// association is kept, and the events wait until the connection is bound
// to it. With both, a connection needs the verified certificate to take
// the group over and the binding before it is sent any event.
func WithRedundancyGroups(groups ...RedundancyGroup) Option {
	return func(o *options) { o.groups = groups }
}

// WithEventQueue sets how many events each redundancy group buffers for
// [Server.Enqueue]. When the queue is full the oldest event is dropped.
// Default [DefaultEventQueue].
func WithEventQueue(size int) Option {
	return func(o *options) { o.queueSize = size }
}

// queued is one event of a group's queue.
type queued struct {
	raw []byte
	// owner is the session the event is in flight on: handed to its link,
	// and not yet acknowledged by the controlling station.
	owner *Session
	// epoch is the started period of that session the event was sent in,
	// written by the link at the moment it is sent; 0 while the event is
	// still on its way to the link.
	epoch atomic.Uint64
}

// group is a redundancy group at run time.
type group struct {
	srv   *Server
	name  string
	allow []netip.Prefix // empty: any client
	limit int
	// declared says the application named the group, which makes it one in
	// the sense of clause 10 of IEC 60870-5-104 edition 2; the "default"
	// group is not.
	declared bool

	mu       sync.Mutex
	queue    []*queued // oldest first
	active   *Session
	dropped  uint64
	overflow bool
	pumping  bool
	wake     chan struct{}
	// sending is the session the pump is handing an event to, and
	// cancelSend gives that up: a connection whose window is full must not
	// hold the queue when another has become the active one.
	sending    *Session
	cancelSend context.CancelFunc
	// assoc are the associations of the group, nil without security.
	assoc *associations
}

func newGroups(srv *Server, decl []RedundancyGroup, limit int) ([]*group, error) {
	if limit == 0 {
		limit = DefaultEventQueue
	}
	if limit < 0 {
		return nil, fmt.Errorf("%w: event queue size %d, want > 0", iec104.ErrInvalidOption, limit)
	}
	declared := len(decl) > 0
	if !declared {
		decl = []RedundancyGroup{{Name: "default"}}
	}
	seen := map[string]bool{}
	var out []*group
	for _, d := range decl {
		if d.Name == "" || seen[d.Name] {
			return nil, fmt.Errorf("%w: redundancy group names must be unique and not empty, got %q",
				iec104.ErrInvalidOption, d.Name)
		}
		seen[d.Name] = true
		g := &group{srv: srv, name: d.Name, limit: limit, declared: declared, wake: make(chan struct{}, 1)}
		for _, a := range d.Allow {
			p, err := netip.ParsePrefix(a)
			if err != nil {
				addr, aerr := netip.ParseAddr(a)
				if aerr != nil {
					return nil, fmt.Errorf("%w: redundancy group %q: %q is neither an address nor a prefix",
						iec104.ErrInvalidOption, d.Name, a)
				}
				p = netip.PrefixFrom(addr, addr.BitLen())
			}
			g.allow = append(g.allow, p.Masked())
		}
		out = append(out, g)
	}
	return out, nil
}

func (g *group) allows(remote net.Addr) bool {
	if len(g.allow) == 0 {
		return true
	}
	tcp, ok := remote.(*net.TCPAddr)
	if !ok {
		return false
	}
	addr, ok := netip.AddrFromSlice(tcp.IP)
	if !ok {
		return false
	}
	addr = addr.Unmap()
	for _, p := range g.allow {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

func (g *group) signal() {
	select {
	case g.wake <- struct{}{}:
	default:
	}
}

// enqueue appends an event, dropping the oldest one when the queue is full.
func (g *group) enqueue(raw []byte) {
	warn := false
	g.mu.Lock()
	if len(g.queue) >= g.limit {
		// Prefer an event that is not in flight; either way the oldest.
		drop := 0
		for i, q := range g.queue {
			if q.owner == nil {
				drop = i
				break
			}
		}
		g.queue = append(g.queue[:drop], g.queue[drop+1:]...)
		g.dropped++
		if !g.overflow {
			g.overflow = true
			warn = true
		}
	}
	g.queue = append(g.queue, &queued{raw: raw})
	start := !g.pumping
	g.pumping = true
	g.mu.Unlock()
	if warn {
		// Not under mu: the logger is the application's.
		g.srv.log.Warn("event queue full, dropping the oldest events", "group", g.name, "size", g.limit)
	}
	if start && g.srv.startPump() {
		go g.pump()
	}
	g.signal()
}

// acked removes an event the controlling station has acknowledged.
func (g *group) acked(item *queued) {
	g.mu.Lock()
	for i, q := range g.queue {
		if q == item {
			g.queue = append(g.queue[:i], g.queue[i+1:]...)
			break
		}
	}
	if g.overflow && len(g.queue) <= g.limit/2 {
		g.overflow = false
	}
	g.mu.Unlock()
}

// release makes the events that were in flight on s pending again: they
// were not acknowledged, so they are sent on the next active connection.
// Only events sent in a started period up to epoch are released: one that
// is still on its way to the link either fails there, which the pump puts
// right, or goes out in a later period, of which this is not the end.
// The caller holds g.mu.
func (g *group) release(s *Session, epoch uint64) {
	for _, q := range g.queue {
		if q.owner != s {
			continue
		}
		if e := q.epoch.Load(); e != 0 && e <= epoch {
			q.owner = nil
			q.epoch.Store(0)
		}
	}
}

// releaseAll is release for a session that has ended.
func (g *group) releaseAll(s *Session) {
	for _, q := range g.queue {
		if q.owner == s {
			q.owner = nil
			q.epoch.Store(0)
		}
	}
}

// The three functions below keep the group in step with its connections.
// They are called from the protocol goroutine of the session's link, at the
// moment its data transfer state changes, and not from the dispatcher: the
// dispatcher may be busy in a Handler while the state has long moved on,
// and events sent in the meantime must be attributed to the right period.

// started makes s the active connection of the group. A connection that
// was active before no longer receives queued events; what it had not
// acknowledged is sent again on s. In a declared group it is also closed, here
// and so before the STARTDT con of s is written: nothing goes out on it after
// that. A connection that is stopping sends nothing new and may finish that.
//
// A connection that is not eligible takes nothing over: the active
// connection stays, keeps the queue and is not closed. Its STARTDT is
// confirmed all the same (IEC 60870-5-104 5.3): the link does that.
func (g *group) started(s *Session) {
	if !g.eligible(s) {
		if s.unverified {
			g.srv.log.Debug("session not made the active connection: no verified TLS client certificate",
				"group", g.name, "session", s.id)
		} else {
			// Not before its association is bound: see bound.
			g.srv.log.Debug("event queue not handed to a session that is not bound to its association",
				"group", g.name, "session", s.id)
		}
		return
	}
	g.mu.Lock()
	prev := g.active
	if prev != nil && prev != s {
		g.releaseAll(prev)
	}
	g.active = s
	if g.sending != nil && g.sending != s {
		g.cancelSend()
	}
	g.mu.Unlock()
	if g.declared && prev != nil && prev != s && prev.transferring() {
		prev.takenOver.Store(true)
		prev.lk.Load().Drop()
	}
	g.signal()
	// Not under mu: the logger is the application's.
	if prev != nil && prev != s {
		g.srv.log.Info("redundancy group switched over", "group", g.name, "session", s.id, "previous", prev.id)
	}
}

// eligible reports whether s may be the active connection of the group.
//
// Over TLS (the T-Profile, IEC 62351-3), in every group, only a connection
// on which the tls.Config verified a client certificate
// (ConnectionState().VerifiedChains not empty): one without a client
// identity never takes the group over. This is the library's rule; IEC TS
// 60870-5-7:2025 7.3.2 makes the TLS connections of a redundancy group
// independent of each other and does not set it.
//
// With security (the A-Profile, IEC 62351-5), in the default group, only
// once its session is bound to its association. A declared group switches
// on STARTDT (clause 10 of IEC 60870-5-104) whatever the state of the
// session's association: the group's association is kept, and no data
// goes out on the connection before it is bound, since the link holds
// what the security cannot protect yet. With both, both apply.
func (g *group) eligible(s *Session) bool {
	if s.unverified {
		return false
	}
	return g.declared || s.sec == nil || s.sec.endpoint() != nil
}

// bound is called, on the link's goroutine, when the session s of the
// default group is bound to its association: started now, it becomes the
// active connection, as it would have at its STARTDT.
func (g *group) bound(s *Session) {
	if !g.declared && s.transferring() {
		g.started(s)
	}
}

// stopped is called when the started period epoch of s ends.
func (g *group) stopped(s *Session, epoch uint64) {
	g.mu.Lock()
	g.release(s, epoch)
	g.handOver(s)
	g.mu.Unlock()
	g.signal()
}

// ended is called when s is gone.
func (g *group) ended(s *Session) {
	g.mu.Lock()
	g.releaseAll(s)
	g.handOver(s)
	g.mu.Unlock()
	g.signal()
}

// handOver finds another active connection when s was it. The caller holds
// g.mu.
func (g *group) handOver(s *Session) {
	if g.active != s {
		return
	}
	g.active = nil
	// Another connection of the group may have data transfer started.
	for _, other := range g.srv.Sessions() {
		if other != s && other.group == g && other.transferring() && g.eligible(other) {
			g.active = other
			break
		}
	}
}

// next returns the oldest pending event and the session to send it on,
// waiting until there is one. It returns nil when the server is closed.
func (g *group) next() (*queued, *Session) {
	for {
		g.mu.Lock()
		if s := g.active; s != nil && s.transferring() && g.eligible(s) {
			for _, q := range g.queue {
				if q.owner == nil {
					q.owner = s
					q.epoch.Store(0)
					g.mu.Unlock()
					return q, s
				}
			}
		}
		g.mu.Unlock()
		select {
		case <-g.wake:
		case <-g.srv.done:
			return nil, nil
		}
	}
}

// pump delivers the queue to the active connection, in order. Send blocks
// while the connection's window is full, which is the flow control.
func (g *group) pump() {
	defer g.srv.pumps.Done()
	for {
		item, s := g.next()
		if item == nil {
			g.srv.at("pump-end")
			return
		}
		ctx, cancel := context.WithCancel(s.ctx)
		g.mu.Lock()
		g.sending, g.cancelSend = s, cancel
		if g.active != s {
			cancel() // switched over since next chose s
		}
		g.mu.Unlock()
		err := s.lk.Load().SendQueued(ctx, item.raw, func() { g.acked(item) }, &item.epoch)
		g.mu.Lock()
		g.sending, g.cancelSend = nil, nil
		g.mu.Unlock()
		cancel()
		if errors.Is(err, sec.ErrNotPermitted) {
			// The roles of the controlling station exclude the event
			// (IEC TS 60870-5-7:2025 8.2, MONITOR DATA): it is not for
			// this association, and would be refused again.
			g.srv.log.Debug("event not sent: the controlling station's roles lack MONITOR DATA", "group", g.name)
			g.acked(item)
			continue
		}
		if err != nil {
			g.mu.Lock()
			if item.owner == s {
				item.owner = nil
				item.epoch.Store(0)
			}
			g.mu.Unlock()
			// The session is stopping or gone: its state change wakes next().
		}
	}
}

func (g *group) pending() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.queue)
}

// Enqueue queues an event (spontaneous or periodic data) for every
// redundancy group. Each group delivers its queue, in order, to the one
// connection that has data transfer started, and keeps an event until the
// controlling station has acknowledged it:
//
//   - while no connection of a group is started, events wait in the queue;
//   - when the active connection is lost or stopped before it acknowledged
//     an event, the event is sent again on the next active connection, so a
//     controlling station may see an event twice across a switchover but
//     does not miss one;
//   - when the queue is full ([WithEventQueue]) the oldest event is dropped.
//
// In the "default" group with [WithSecurity], only a connection bound to
// its association is given the queue, and with [WithTLS], in every group,
// only a connection with a verified client certificate (see
// [WithRedundancyGroups]). Without WithRedundancyGroups, the first Enqueue
// logs a warning once when the tls.Config of WithTLS does not require and
// verify client certificates (and has no GetConfigForClient).
//
// Enqueue never blocks. Compare [Server.Broadcast], which sends immediately
// to every started session and buffers nothing.
func (s *Server) Enqueue(a *asdu.ASDU) error {
	raw, err := a.Encode(s.opts.asduParams)
	if err != nil {
		return err
	}
	if s.isClosed() {
		return ErrServerClosed
	}
	if s.weakTLS && len(s.opts.groups) == 0 {
		// The default group's queue goes only to a connection with a
		// verified client certificate; New said so for declared groups.
		s.enqueueWarn.Do(s.warnWeakTLS)
	}
	for _, g := range s.groups {
		g.enqueue(raw)
	}
	return nil
}

// Pending returns the number of events a redundancy group holds: queued, or
// sent and not yet acknowledged. An unknown name returns 0.
func (s *Server) Pending(group string) int {
	for _, g := range s.groups {
		if g.name == group {
			return g.pending()
		}
	}
	return 0
}

// ClearEvents removes the events a redundancy group holds that are not on
// their way to a controlling station, and returns how many. With
// timeTagged only those whose type identification carries a time tag go:
// the "reset of pending information with time tag of the event buffer"
// a reset process command with QRP 2 asks of the station (IEC 60870-5-101
// ed. 2, 7.2.6.27; IEC 60870-5-104 ed. 1, 7.1). An event already sent and
// awaiting its acknowledgement stays: the controlling station holds it, and
// it leaves the queue when acknowledged. An empty group name clears every
// group; an unknown one clears nothing.
func (s *Server) ClearEvents(group string, timeTagged bool) int {
	n := 0
	for _, g := range s.groups {
		if group == "" || g.name == group {
			n += g.clear(timeTagged)
		}
	}
	return n
}

// clear is ClearEvents for one group.
func (g *group) clear(timeTagged bool) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	kept := g.queue[:0]
	n := 0
	for _, q := range g.queue {
		if q.owner == nil && (!timeTagged || asdu.TypeID(q.raw[0]).HasTimeTag()) {
			n++
			continue
		}
		kept = append(kept, q)
	}
	clear(g.queue[len(kept):])
	g.queue = kept
	if g.overflow && len(g.queue) <= g.limit/2 {
		g.overflow = false
	}
	return n
}

// Dropped returns how many events a redundancy group has dropped because
// its queue was full.
func (s *Server) Dropped(group string) uint64 {
	for _, g := range s.groups {
		if g.name == group {
			g.mu.Lock()
			defer g.mu.Unlock()
			return g.dropped
		}
	}
	return 0
}

// Group returns the name of the redundancy group the session belongs to.
func (s *Session) Group() string { return s.group.name }
