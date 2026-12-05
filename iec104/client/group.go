// SPDX-License-Identifier: MIT

package client

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	iec104 "github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/internal/callback"
	"github.com/otfabric/go-iec60870-5/internal/lane"
	"github.com/otfabric/go-iec60870-5/internal/lifecycle"
	"github.com/otfabric/go-iec60870-5/internal/logx"
	"github.com/otfabric/go-iec60870-5/internal/secbind"
)

// Group is a redundancy group in the sense of IEC 60870-5-104: several
// connections to one controlled station, of which exactly one has data
// transfer started. The others are established, stay in STOPDT and are
// supervised with test frames, ready to take over.
//
// This is what the protocol offers in place of a connection pool. An
// IEC 60870-5-104 connection is not an interchangeable request channel: the
// station sends its spontaneous data on the one started connection, and
// sequence numbers, acknowledgements and command procedures belong to it.
// Opening more connections does not add throughput; it adds availability.
//
// The group starts data transfer on the first connection that becomes
// established; when several are, on the one whose address comes first. When
// the active connection is lost it starts another one and re-establishes the
// lost one in the background as a standby. A path that returns does not take
// data transfer back by itself: see [Group.Switchover]. Every connection
// delivers to the same [Handler].
//
// The request methods act on the active connection and fail with
// [iec104.ErrNotConnected] when there is none. A Group is safe for
// concurrent use.
//
// A request belongs to the connection it was sent on, and so does a
// request that ended without its answer ([WithAbandonTimeout]): only an
// answer on that connection releases it. When its abandon timeout passes
// the connection ends, as a lost one; when it was the active one, the
// group switches to a standby. A switchover does not release it: it stays
// held on the connection the switchover leaves, and its abandon timeout
// ends that connection, a standby by then, unless the answer arrives
// first. Either way the ended handler ([WithEndedHandler]) is told, and
// no request on another connection takes its answer.
type Group struct {
	// running counts the switch handler in progress, for Shutdown.
	running        callback.Running
	clients        []*Client
	onSwitch       func(active *Client)
	interval       time.Duration
	maxDelay       time.Duration
	connectTimeout time.Duration

	active atomic.Pointer[Client]

	// turn serializes reconcile and Switchover (see lock). It is held across
	// STARTDT and STOPDT, which wait for the station, and never across a
	// callback of the application: those may call the group. A Switchover
	// waits for it only until its context ends, the supervisor until the
	// close; the close itself does not wait for it.
	turn chan struct{}

	// stateMu guards started and closed and is never held across a call
	// that blocks, so that Close can be called from anywhere.
	stateMu sync.Mutex
	started bool
	closed  bool
	ctx     context.Context // ends when the group is closed
	cancel  context.CancelFunc

	// A connection that was never established, or whose first attempt
	// failed, is dialed by the group, with the delays of [WithReconnect].
	dialMu  sync.Mutex
	dialing []bool
	delay   []time.Duration
	notYet  []time.Time

	// The switch handler is called outside mu, one call at a time and in
	// order, so that it may call back into the group.
	switchMu   sync.Mutex
	switchIdle chan struct{} // on switchMu: closed and replaced when switching ends
	switches   []*Client
	switching  bool
	switcher   atomic.Uint64 // goroutine calling the switch handler, 0 when idle

	kick    chan struct{}
	pending chan struct{} // callbacks are due: see tell
	closeCh chan struct{}
	// tail completes the close when the last of the group's parts has
	// ended: the supervisor, the goroutine that tells, each dial, each
	// connection (until its own close is complete), and the switch
	// handler while it runs. No goroutine waits for another.
	tail   *lifecycle.Tail
	closer lifecycle.Closer
}

// switched reports a change of the active connection to the switch handler.
// The caller holds the turn; the call itself happens later, see tellSwitches.
func (g *Group) switched(next *Client) {
	if g.onSwitch == nil {
		return
	}
	g.switchMu.Lock()
	g.switches = append(g.switches, next)
	g.switchMu.Unlock()
}

// settle delivers what Switchover left for the application: the state
// changes of the connections and the change of the active one. The caller
// does not hold the turn.
//
// The switch handler has been told when settle returns, also when another
// goroutine was telling it, unless ctx ended first: the call then stays
// queued for that goroutine. The state handlers are not waited for: one
// that does not return holds up the notifications of its connection, and
// must not hold up the group.
func (g *Group) settle(ctx context.Context) {
	// Not from inside a callback: the application would be called from
	// within its own call. The group's own goroutine delivers instead.
	if g.inCallback() {
		g.later()
		return
	}
	for _, c := range g.clients {
		c.deliverNotices()
	}
	g.tellSwitches(ctx, true)
}

// later leaves what is queued for the application to the group's own
// goroutine for that, see tell.
func (g *Group) later() {
	select {
	case g.pending <- struct{}{}:
	default:
	}
}

// tell delivers what the supervisor left for the application. It has a
// goroutine of its own: a callback that is slow, or that calls the group,
// must not keep the supervisor from its work.
func (g *Group) tell() {
	for {
		select {
		case <-g.closeCh:
			return
		case <-g.pending:
		}
		for _, c := range g.clients {
			c.deliverNotices()
		}
		g.tellSwitches(context.Background(), false)
	}
}

// tellSwitches calls the switch handler for what switched queued, one call
// at a time and in order. When another goroutine is doing so it leaves the
// calls to it, and with wait returns only when they have been made or ctx
// has ended.
func (g *Group) tellSwitches(ctx context.Context, wait bool) {
	g.switchMu.Lock()
	defer g.switchMu.Unlock()
	for g.switching {
		if !wait {
			return
		}
		idle := g.switchIdle
		g.switchMu.Unlock()
		select {
		case <-idle:
		case <-ctx.Done():
			g.switchMu.Lock()
			return
		}
		g.switchMu.Lock()
	}
	if len(g.switches) == 0 {
		return
	}
	// The call is held in tail: Close waits for it. After the close it is
	// not made.
	if g.isClosed() || !g.tail.Hold() {
		g.switches = nil
		return
	}
	defer func() {
		// After switchMu is let go of (deferred first, run last).
		g.switchMu.Unlock()
		g.tail.Release()
		g.switchMu.Lock()
	}()
	g.switching = true
	g.switcher.Store(goroutineID())
	// Before the tail is let go of, also when the switch handler ends the
	// goroutine (runtime.Goexit): switchMu is held again then.
	defer func() {
		g.switching = false
		g.switcher.Store(0)
		close(g.switchIdle)
		g.switchIdle = make(chan struct{})
	}()
	for len(g.switches) > 0 {
		next := g.switches[0]
		g.switches = g.switches[1:]
		g.switchMu.Unlock()
		var err error
		callback.Exited(func() {
			err = g.running.Call(g.log(), "switch handler", func() { g.onSwitch(next) })
		}, func() {
			// runtime.Goexit: the group closes as after a panic.
			g.log().Error("callback ended its goroutine", "callback", "switch handler")
			g.stopSwitching()
		})
		if err != nil {
			g.stopSwitching()
			break
		}
		g.switchMu.Lock()
	}
}

// stopSwitching closes the group after the switch handler did not return
// normally, and drops the calls still queued. It runs on the goroutine of
// that call, still marked as the switcher (Close does not wait for it),
// without switchMu, which it returns holding.
func (g *Group) stopSwitching() {
	_ = g.Close()
	g.switchMu.Lock()
	g.switches = nil
}

// log returns the logger of the group's connections.
func (g *Group) log() *logx.Logger { return g.clients[0].log }

// wake makes the supervisor look at the group again.
func (g *Group) wake() {
	select {
	case g.kick <- struct{}{}:
	default:
	}
}

// inCallback reports whether the caller is inside the switch handler or a
// callback of one of the group's connections.
func (g *Group) inCallback() bool {
	if g.switcher.Load() == goroutineID() || g.tail.Finishing() {
		return true
	}
	for _, c := range g.clients {
		if c.inCallback() || c.onBound() {
			return true
		}
	}
	return false
}

// NewGroup returns a redundancy group over the given station addresses,
// which are typically two network paths to the same station or two redundant
// front ends. opts apply to every connection; [WithAutoStart] is controlled
// by the group and reconnection is always on ([WithReconnect] sets its
// delays). The group is not connected until [Group.Connect] is called.
func NewGroup(addrs []string, opts ...Option) (*Group, error) {
	if len(addrs) == 0 {
		return nil, fmt.Errorf("%w: a group needs at least one address", iec104.ErrInvalidOption)
	}
	g := &Group{
		dialing: make([]bool, len(addrs)),
		delay:   make([]time.Duration, len(addrs)),
		notYet:  make([]time.Time, len(addrs)),
		kick:    make(chan struct{}, 1),
		pending: make(chan struct{}, 1),
		closeCh: make(chan struct{}),
		turn:    make(chan struct{}, 1),
	}
	g.tail = lifecycle.NewTail(g.finish)
	g.closer = lifecycle.Closer{Tail: g.tail, Stop: g.stop, Inside: g.inCallback, FinishInline: true}
	g.switchIdle = make(chan struct{})
	g.ctx, g.cancel = context.WithCancel(context.Background())
	for _, addr := range addrs {
		all := append([]Option{WithReconnect(Reconnect{})}, opts...)
		all = append(all, WithAutoStart(false), func(o *options) { o.stateTap, o.member = g.wake, true })
		c, err := New(addr, all...)
		if err != nil {
			// Every address has the same options, so only the first New
			// fails; and New starts nothing that would need a Close.
			g.cancel()
			return nil, err
		}
		g.tail.Hold() // the connection's, released when its close is complete
		c.closedHook = g.tail.Release
		g.clients = append(g.clients, c)
	}
	first := g.clients[0].opts
	// The connections share the endpoint: the lane of its security events
	// is the group's, accounted once when the group's close completes.
	if first.security != nil {
		g.running.Lanes(g.tail, secbind.Events(first.security))
	}
	g.closer.Drain = first.drainTimeout
	g.onSwitch = first.onSwitch
	g.interval = first.reconnect.MinDelay
	g.maxDelay = max(first.reconnect.MaxDelay, g.interval)
	g.connectTimeout = first.params.T0
	return g, nil
}

// Clients returns the connections of the group, in the order of the
// addresses. Use them to observe the state of each path; requests belong on
// the group.
func (g *Group) Clients() []*Client {
	return append([]*Client(nil), g.clients...)
}

// Active returns the connection that currently has data transfer started,
// or nil when there is none.
func (g *Group) Active() *Client { return g.active.Load() }

func (g *Group) isClosed() bool {
	g.stateMu.Lock()
	defer g.stateMu.Unlock()
	return g.closed
}

// Connect establishes the connections and returns as soon as one of them
// has data transfer started. The others keep being established in the
// background, as does every connection that is lost later.
//
// If no connection can be started before ctx ends, Connect returns an error
// that matches [iec104.ErrConnectFailed]; the group keeps trying in the
// background until it is closed.
func (g *Group) Connect(ctx context.Context) error {
	g.stateMu.Lock()
	switch {
	case g.closed:
		g.stateMu.Unlock()
		return iec104.ErrClosed
	case !g.started:
		g.started = true
		// Under the lock that guards closed: Close waits for them.
		g.tail.Go(g.supervise)
		g.tail.Go(g.tell)
	}
	g.stateMu.Unlock()

	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for g.Active() == nil {
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: no connection of the group could be started: %w",
				iec104.ErrConnectFailed, ctx.Err())
		case <-g.closeCh:
			return iec104.ErrClosed
		case <-tick.C:
		}
	}
	return nil
}

// Close closes every connection of the group. When it returns the handlers,
// the switch handler included, have been called for the last time, as for
// [Client.Close] (a call in progress may still be running when Close
// returned an [iec60870.ShutdownError]). Called from one of them it cannot wait for that call: it
// returns at once and the close completes, on the group's goroutine or
// callback that ends last, when the call has returned. Close is
// idempotent; every caller outside a callback returns when the group is
// closed, or when the drain timeout ([WithDrainTimeout],
// [iec60870.DefaultDrainTimeout] when unset) passes first: then it returns
// an [iec60870.ShutdownError] that counts the callbacks still running,
// which [Group.Abandoned] and [Group.AbandonedTotal] report.
func (g *Group) Close() error {
	if g.inCallback() {
		// What the clients received and did not handle yet is discarded.
		for _, c := range g.clients {
			c.quiet.Store(true)
		}
		return g.closer.Close()
	}
	return g.closer.Bounded(g.Shutdown)
}

// Abandoned returns how many of the application's callbacks (the switch
// handler and those of every connection) a Close or Shutdown that stopped
// waiting for them ([WithDrainTimeout], or its context) left running and
// are still running; zero once the close has completed. Calls of the
// Logger and of the Metrics hooks of the connections still running when
// their close completed count too, until they return, and so does a call
// of sec.Config.OnEvent of their shared endpoint still running when the
// group's close completed.
func (g *Group) Abandoned() int {
	n := g.running.Abandoned()
	for _, c := range g.clients {
		now, _ := c.running.LanesLeft()
		n += now
	}
	return n
}

// DroppedObservations returns how many calls of the Logger and of the
// Metrics hooks the connections of the group dropped (see
// [Client.DroppedObservations]).
func (g *Group) DroppedObservations() uint64 {
	var n uint64
	for _, c := range g.clients {
		n += c.DroppedObservations()
	}
	return n
}

// DroppedSecurityLogEntries returns how many security entries for the
// Logger the connections of the group dropped (see
// [Client.DroppedSecurityLogEntries]).
func (g *Group) DroppedSecurityLogEntries() uint64 {
	var n uint64
	for _, c := range g.clients {
		n += c.DroppedSecurityLogEntries()
	}
	return n
}

// FlushObservations is [Client.FlushObservations] for every connection of
// the group: it returns nil once every call of the Logger and of the
// Metrics hooks that they queued before the call, and every call of
// sec.Config.OnEvent of their shared endpoint, has been made or dropped
// and counted, or ctx.Err() when ctx ends first.
func (g *Group) FlushObservations(ctx context.Context) error {
	ls := g.running.LaneList()
	for _, c := range g.clients {
		ls = append(ls, c.running.LaneList()...)
	}
	return lane.WaitAll(ctx, ls...)
}

// AbandonedTotal returns how many of the group's callbacks were running
// when a Close or Shutdown first stopped waiting for them, and how many
// calls of the connections' Logger and Metrics hooks were running when
// their close completed.
func (g *Group) AbandonedTotal() uint64 {
	n := g.running.AbandonedTotal()
	for _, c := range g.clients {
		_, total := c.running.LanesLeft()
		n += total
	}
	return n
}

// stop stops the group without waiting, for the first close: the
// supervisor and the dials end, a STARTDT or STOPDT the group waits for is
// given up, and every connection begins its close.
func (g *Group) stop() error {
	g.stateMu.Lock()
	g.closed = true
	close(g.closeCh)
	g.stateMu.Unlock()
	g.cancel()
	for _, c := range g.clients {
		c.closer.Begin()
	}
	return nil
}

// finish completes the close: every connection is closed, and the switch
// handler is not called again.
func (g *Group) finish() {
	// Not under the turn: a Switchover or reconcile that holds it clears
	// active again when it finds the group closed (see lock).
	g.active.Store(nil)
	g.switchMu.Lock()
	g.switches = nil
	g.switchMu.Unlock()
}

// Shutdown closes the group as [Group.Close] does, but waits for the
// application's callbacks (the switch handler and the callbacks of every
// connection) only until ctx ends or the drain timeout passes. It returns
// nil, or, when either comes first, an [iec60870.ShutdownError] that counts the callbacks still
// running and wraps ctx's error (also logged at Warn): the close goes on
// as Close would and completes when those callbacks have returned. Called
// from a callback it returns at once, as Close does.
func (g *Group) Shutdown(ctx context.Context) error {
	stop := g.closer.Shutdown(g.Close)
	stop.Count = g.runningCount
	return g.running.Shutdown(ctx, g.log(), stop)
}

// runningCount counts the callbacks of the group and its connections in
// progress.
func (g *Group) runningCount() int {
	n := g.running.Count()
	for _, c := range g.clients {
		n += c.running.Count()
	}
	return n
}

func (g *Group) supervise() {
	tick := time.NewTicker(g.interval)
	defer tick.Stop()
	for {
		g.reconcile()
		g.later()
		select {
		case <-g.closeCh:
			return
		case <-g.kick:
		case <-tick.C:
		}
	}
}

// dial establishes connection i when it is disconnected and not being
// dialed, and its delay after a failed attempt has passed.
func (g *Group) dial(i int) {
	c := g.clients[i]
	if c.State() != iec104.StateDisconnected {
		return
	}
	g.dialMu.Lock()
	if g.dialing[i] || time.Now().Before(g.notYet[i]) {
		g.dialMu.Unlock()
		return
	}
	g.stateMu.Lock()
	if g.closed {
		g.stateMu.Unlock()
		g.dialMu.Unlock()
		return
	}
	g.tail.Hold() // under the lock that guards closed
	g.stateMu.Unlock()
	g.dialing[i] = true
	g.dialMu.Unlock()

	go func() {
		defer g.tail.Release()
		ctx, cancel := context.WithTimeout(g.ctx, g.connectTimeout)
		defer cancel()
		var err error
		callback.Exited(func() {
			err = c.Connect(ctx) // the state change wakes the supervisor
		}, func() {
			// A callback ended this goroutine: the connection stopped
			// (Connect); the group may dial the address again.
			g.dialMu.Lock()
			g.dialing[i] = false
			g.dialMu.Unlock()
			g.wake()
		})
		cancel()
		g.dialMu.Lock()
		g.dialing[i] = false
		if err != nil {
			// As a client does for a connection it lost: wait, longer
			// after every failure.
			g.delay[i] = min(max(2*g.delay[i], g.interval), g.maxDelay)
			g.notYet[i] = time.Now().Add(c.opts.jitter(g.delay[i]))
		} else {
			g.delay[i] = 0
			g.notYet[i] = time.Time{}
		}
		g.dialMu.Unlock()
	}()
}

// lock takes the turn of reconcile and Switchover, or returns ctx's error
// when ctx ends first.
func (g *Group) lock(ctx context.Context) error {
	select {
	case g.turn <- struct{}{}:
		return nil
	default:
	}
	select {
	case g.turn <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// unlock gives the turn back. A group closed meanwhile has no active
// connection: finish cleared it without the turn, and what the holder set
// since is cleared here.
func (g *Group) unlock() {
	if g.isClosed() {
		g.active.Store(nil)
	}
	<-g.turn
}

// reconcile brings the group towards its invariant: every connection
// established, exactly one of them started.
//
// It goes by what the links say of themselves and not by [Client.State],
// which follows only when the application has been told: a Handler that is
// slow on the active connection must not delay the switch to another when
// that connection is lost.
func (g *Group) reconcile() {
	if g.lock(g.ctx) != nil {
		return // closed
	}
	defer g.unlock()
	if g.isClosed() {
		return
	}
	for i := range g.clients {
		g.dial(i)
	}

	old := g.active.Load()
	if old != nil {
		if _, started := old.transfer(); started {
			g.stopStrays(old)
			return
		}
	}
	g.active.Store(nil)
	next := g.start(nil)
	g.stopStrays(next)
	if next != old {
		g.switched(next)
	}
}

// stopStrays stops data transfer on every connection other than active that
// has it started: exactly one connection of a group is started. A STARTDT
// the group gave up on may still be confirmed later; this is where that is
// put right. The caller holds the turn.
func (g *Group) stopStrays(active *Client) {
	for _, c := range g.clients {
		if _, started := c.transfer(); c == active || !started {
			continue
		}
		ctx, cancel := context.WithTimeout(g.ctx, c.opts.params.T1)
		err := c.stopQuietly(ctx)
		cancel()
		if err != nil {
			c.drop()
		}
	}
}

// start makes a connection other than skip the active one: one that has
// data transfer started already, or else the first established one, on
// which it starts data transfer. The caller holds the turn.
func (g *Group) start(skip *Client) *Client {
	for _, c := range g.clients {
		if _, started := c.transfer(); c != skip && started {
			g.active.Store(c)
			return c
		}
	}
	for _, c := range g.clients {
		if established, started := c.transfer(); c == skip || !established || started {
			continue
		}
		// Bounded by t1, the time the station has to confirm, and not by
		// the request timeout.
		ctx, cancel := context.WithTimeout(g.ctx, c.opts.params.T1)
		err := c.startQuietly(ctx)
		cancel()
		if err == nil {
			g.active.Store(c)
			return c
		}
		if g.isClosed() {
			return nil
		}
		// A STARTDT that was not confirmed may still be: a connection in
		// that state is not a standby. Drop it; it is established anew.
		c.drop()
	}
	return nil
}

// Switchover moves data transfer from the active connection to the next
// established standby: STOPDT on the one, STARTDT on the other. It fails
// with [iec104.ErrNotConnected] when no standby is established, in which
// case the active connection is left as it is.
//
// The switch handler has been told of the change when Switchover returns,
// and so have the state handlers, unless one of them is still busy with an
// earlier call. A switch handler busy with an earlier call on another
// goroutine is waited for only until ctx ends; the change is then told
// after that call. Switchover may be called from a handler; the handlers
// are then told after that handler has returned.
func (g *Group) Switchover(ctx context.Context) error {
	defer g.settle(ctx)
	if g.isClosed() {
		return iec104.ErrClosed
	}
	if err := g.lock(ctx); err != nil {
		return fmt.Errorf("another switchover or a failover is under way: %w", err)
	}
	defer g.unlock()
	if g.isClosed() {
		return iec104.ErrClosed
	}
	old := g.active.Load()
	standby := false
	for _, c := range g.clients {
		established, started := c.transfer()
		standby = standby || (c != old && established && !started)
	}
	if !standby {
		return fmt.Errorf("%w: no standby connection is established", iec104.ErrNotConnected)
	}
	if old != nil {
		if err := old.stopQuietly(ctx); err != nil {
			// A connection that is lost needs no STOPDT.
			if established, _ := old.transfer(); established {
				return err
			}
		}
	}
	g.active.Store(nil)
	next := g.start(old)
	if next == nil {
		// The standby went away in the meantime: fall back to any connection.
		next = g.start(nil)
	}
	g.stopStrays(next)
	if next != old {
		g.switched(next)
	}
	switch next {
	case nil:
		return fmt.Errorf("%w: no connection of the group could be started", iec104.ErrNotConnected)
	case old:
		// Data transfer is back where it was: nothing was switched over.
		return fmt.Errorf("%w: the standby connection could not be started", iec104.ErrNotConnected)
	}
	return nil
}

func (g *Group) use() (*Client, error) {
	if c := g.active.Load(); c != nil {
		return c, nil
	}
	select {
	case <-g.closeCh:
		return nil, iec104.ErrClosed
	default:
		return nil, iec104.ErrNotConnected
	}
}

// Send transmits one ASDU on the active connection. See [Client.Send].
func (g *Group) Send(ctx context.Context, a *asdu.ASDU) error {
	c, err := g.use()
	if err != nil {
		return err
	}
	return c.Send(ctx, a)
}

// Interrogate runs an interrogation on the active connection. See
// [Client.Interrogate].
func (g *Group) Interrogate(ctx context.Context, ca asdu.CommonAddr, qoi asdu.QOI) ([]*asdu.ASDU, error) {
	c, err := g.use()
	if err != nil {
		return nil, err
	}
	return c.Interrogate(ctx, ca, qoi)
}

// CounterInterrogate runs a counter interrogation on the active connection.
// See [Client.CounterInterrogate].
func (g *Group) CounterInterrogate(ctx context.Context, ca asdu.CommonAddr, request, freeze uint8) ([]*asdu.ASDU, error) {
	c, err := g.use()
	if err != nil {
		return nil, err
	}
	return c.CounterInterrogate(ctx, ca, request, freeze)
}

// GetFile downloads a file over the active connection. See [Client.GetFile].
func (g *Group) GetFile(ctx context.Context, ca asdu.CommonAddr, ioa asdu.IOA, name uint16) ([]byte, error) {
	c, err := g.use()
	if err != nil {
		return nil, err
	}
	return c.GetFile(ctx, ca, ioa, name)
}

// PutFile sends a file over the active connection. See [Client.PutFile].
func (g *Group) PutFile(ctx context.Context, ca asdu.CommonAddr, ioa asdu.IOA, name uint16, sections ...[]byte) error {
	c, err := g.use()
	if err != nil {
		return err
	}
	return c.PutFile(ctx, ca, ioa, name, sections...)
}

// ListFiles calls the directory over the active connection. See
// [Client.ListFiles].
func (g *Group) ListFiles(ctx context.Context, ca asdu.CommonAddr, ioa asdu.IOA) ([]asdu.FileDirectoryEntry, error) {
	c, err := g.use()
	if err != nil {
		return nil, err
	}
	return c.ListFiles(ctx, ca, ioa)
}

// Read reads one information object over the active connection. See
// [Client.Read].
func (g *Group) Read(ctx context.Context, ca asdu.CommonAddr, ioa asdu.IOA) (*asdu.ASDU, error) {
	c, err := g.use()
	if err != nil {
		return nil, err
	}
	return c.Read(ctx, ca, ioa)
}

// ClockSync synchronizes the station clock over the active connection. See
// [Client.ClockSync].
func (g *Group) ClockSync(ctx context.Context, ca asdu.CommonAddr, t time.Time) error {
	c, err := g.use()
	if err != nil {
		return err
	}
	return c.ClockSync(ctx, ca, t)
}

// Command sends a process command over the active connection. See
// [Client.Command]. A select and its execute must go over the same
// connection: after a switchover, select again.
func (g *Group) Command(ctx context.Context, ca asdu.CommonAddr, obj asdu.InformationObject) error {
	c, err := g.use()
	if err != nil {
		return err
	}
	return c.Command(ctx, ca, obj)
}

// Parameter loads a parameter or activates parameters over the active
// connection. See [Client.Parameter].
func (g *Group) Parameter(ctx context.Context, ca asdu.CommonAddr, obj asdu.InformationObject) error {
	c, err := g.use()
	if err != nil {
		return err
	}
	return c.Parameter(ctx, ca, obj)
}

// Deactivate cancels a selected command over the active connection. See
// [Client.Deactivate].
func (g *Group) Deactivate(ctx context.Context, ca asdu.CommonAddr, obj asdu.InformationObject) error {
	c, err := g.use()
	if err != nil {
		return err
	}
	return c.Deactivate(ctx, ca, obj)
}

// TestCommand sends a test command over the active connection. See
// [Client.TestCommand].
func (g *Group) TestCommand(ctx context.Context, ca asdu.CommonAddr) error {
	c, err := g.use()
	if err != nil {
		return err
	}
	return c.TestCommand(ctx, ca)
}

// ResetProcess sends a reset process command over the active connection.
// See [Client.ResetProcess].
func (g *Group) ResetProcess(ctx context.Context, ca asdu.CommonAddr, qualifier uint8) error {
	c, err := g.use()
	if err != nil {
		return err
	}
	return c.ResetProcess(ctx, ca, qualifier)
}
