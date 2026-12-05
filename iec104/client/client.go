// SPDX-License-Identifier: MIT

package client

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	iec104 "github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/apci"
	"github.com/otfabric/go-iec60870-5/iec104/internal/link"
	"github.com/otfabric/go-iec60870-5/iec104/internal/tlscert"
	"github.com/otfabric/go-iec60870-5/internal/callback"
	"github.com/otfabric/go-iec60870-5/internal/lane"
	"github.com/otfabric/go-iec60870-5/internal/lifecycle"
	"github.com/otfabric/go-iec60870-5/internal/logx"
	"github.com/otfabric/go-iec60870-5/sec"
	"github.com/otfabric/go-iec60870-5/telecontrol"
)

// Client is the controlling station end of one IEC 60870-5-104 connection.
// Create it with [New] or [Dial]. It is safe for concurrent use.
type Client struct {
	// running counts the callbacks in progress, for Shutdown.
	running callback.Running
	// obs is the lane of the Metrics hooks: they never run on a goroutine
	// of the protocol.
	obs  lane.Lane
	addr string
	opts options
	log  *logx.Logger
	// metrics are the metrics of the client as it calls them, through
	// call; nil without metrics.
	metrics iec104.Metrics

	mu   sync.Mutex
	link *link.Link
	last *link.Link // the most recent link, current or ended
	// lost is the error the last connection ended with when the peer, the
	// transport or the client's own checks ended it (an answer overdue,
	// say), until the next connection: requests meanwhile wrap it.
	lost      error
	remote    net.Addr // of the current or the last connection
	state     iec104.State
	closed    bool
	dialing   bool  // a connect attempt owns the connection state
	phase     Phase // what the connection is doing, see Phase
	exchanges []*exchange
	abandoned int // exchanges in exchanges that are abandoned
	// ended are the events of released abandoned exchanges that are not
	// queued for the ended handler yet (queueEnded).
	ended []telecontrol.Ended
	// back is closed when the connection the client is re-establishing
	// after a loss is back, or the reconnection ends; nil when none is
	// being re-established (awaitReconnect).
	back    chan struct{}
	testSeq uint16
	// staleDropped and staleTimeouts count the ASDUs that answered an
	// abandoned exchange and the abandoned exchanges released by their
	// timeout (StaleDropped, StaleTimeouts).
	staleDropped  atomic.Uint64
	staleTimeouts atomic.Uint64

	// State notifications are queued and delivered one at a time, in
	// order, by whichever goroutine finds the queue idle (see notify).
	notifyMu  sync.Mutex
	notices   []notice
	queued    uint64 // notices ever queued
	delivered uint64 // notices whose callback has returned
	notifying bool
	notifier  atomic.Uint64 // goroutine delivering notices, 0 when idle
	idle      chan struct{} // on notifyMu: closed and replaced after every delivery

	// dispatching is the most recent link, readable without c.mu.
	dispatching atomic.Pointer[link.Link]

	closeCh chan struct{}
	// ctx ends when the client is closed: the contexts of the links (and
	// so of the start handlers) derive from it.
	ctx       context.Context
	cancelCtx context.CancelFunc
	// tail completes the close (Done) once workers has completed and the
	// state handler has been told "disconnected", by whichever goroutine
	// delivers that notice. workers completes the close of the client's
	// goroutines: Connect and the reconnect loop, the links (until every
	// goroutine of each has ended), the Handler's goroutines and the start
	// handlers and certificate watches. No goroutine waits for another.
	tail    *lifecycle.Tail
	workers *lifecycle.Tail
	closer  lifecycle.Closer
	// final is set while the "disconnected" of the close waits for a
	// notifier on another goroutine; finalAt is its number in queued.
	final   bool
	finalAt uint64
	// closedHook, when set, is called when the close is complete (the
	// group of the client).
	closedHook func()
	// quiet is set when the client is closed from inside one of its
	// callbacks: the Handler is not called again. A Close from elsewhere
	// waits instead, until the Handler has seen what was received.
	quiet atomic.Bool
	// handlers are the goroutines that call the Handler (handlerQueue).
	handlers handlerGoroutines
	// connecting are the goroutines in a connect (Connect, the reconnect
	// loop), which hold workers while they call the Dialer and the
	// tls.Config callbacks: a Close from one of those cannot wait for it.
	connecting handlerGoroutines
	// boundHolds maps the goroutines of goBound (the start handlers, the
	// certificate watches) to their hold on workers, which a Close called
	// on one of them lets go of while it waits.
	startMu    sync.Mutex
	boundHolds map[uint64]*lifecycle.Holding
	// One goroutine at a time runs the start handler (starting): the call
	// for a connection established while it runs waits in startNext, the
	// latest only, and runs when that call has returned, on the same
	// goroutine, unless its connection has ended by then.
	// startsSkipped counts the calls that did not run for that reason.
	starting      bool
	startNext     *startCall
	startsSkipped atomic.Uint64

	failMu sync.Mutex
	failed error // why a callback closed the client
}

// notice is a state change for the state handler or, when ended is set,
// an event for the ended handler.
type notice struct {
	state iec104.State
	err   error
	ended *telecontrol.Ended
}

// startCall is a call of the start handler for the connection of link,
// whose context is ctx.
type startCall struct {
	ctx  context.Context
	link *link.Link
}

// New returns a client for the controlled station at addr ("host:port").
// A missing port defaults to 2404, or 19998 with [WithTLS]. The client is
// not connected until [Client.Connect] is called.
func New(addr string, opts ...Option) (*Client, error) {
	o := defaultOptions()
	for _, opt := range opts {
		opt(&o)
	}
	if err := o.params.Validate(); err != nil {
		return nil, err
	}
	if err := o.asduParams.Validate(); err != nil {
		return nil, err
	}
	if o.security != nil && o.security.Role() != sec.Controlling {
		return nil, fmt.Errorf("%w: a client's security endpoint must have the controlling role", iec104.ErrInvalidOption)
	}
	if _, _, err := net.SplitHostPort(addr); err != nil {
		port := apci.DefaultPort
		if o.tls != nil {
			port = apci.DefaultTLSPort
		}
		addr = net.JoinHostPort(addr, strconv.Itoa(port))
	}
	c := &Client{
		addr:    addr,
		opts:    o,
		log:     logx.New(o.logger, "iec104.client", "remote", addr),
		closeCh: make(chan struct{}),
	}
	c.ctx, c.cancelCtx = context.WithCancel(context.Background())
	c.tail = lifecycle.NewTail(func() {
		if f := c.closedHook; f != nil {
			f()
		}
	})
	c.workers = lifecycle.NewTail(c.finish)
	c.tail.Hold() // workers', released when the close is told
	c.closer = lifecycle.Closer{Tail: c.workers, Stop: c.stopParts, Inside: c.inCallback}
	c.running.Lanes(c.workers, append([]*lane.Lane{&c.obs}, c.log.Lanes()...)...)
	if o.metrics != nil {
		c.metrics = clientMetrics{c: c, m: o.metrics}
	}
	c.idle = make(chan struct{})
	c.boundHolds = map[uint64]*lifecycle.Holding{}
	c.handlers.ids = map[uint64]bool{}
	c.connecting.ids = map[uint64]bool{}
	if o.metrics != nil {
		_, rm := o.metrics.(iec104.RequestMetrics)
		c.log.Info("metrics configured", "request_metrics", rm)
	}
	return c, nil
}

// Dial creates a client and connects it. It is shorthand for [New] followed
// by [Client.Connect].
func Dial(ctx context.Context, addr string, opts ...Option) (*Client, error) {
	c, err := New(addr, opts...)
	if err != nil {
		return nil, err
	}
	if err := c.Connect(ctx); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

// Addr returns the address of the controlled station.
func (c *Client) Addr() string { return c.addr }

// State returns the current connection state.
func (c *Client) State() iec104.State {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state
}

// Connect establishes the transport connection and, unless disabled with
// [WithAutoStart], starts data transfer. The connection attempt is bounded
// by ctx and by t0, whichever is shorter.
//
// Connect fails with [iec104.ErrBusy] when the client is already connected
// or connecting. With [WithReconnect] it only needs to succeed once: the
// client re-establishes a lost connection by itself.
//
// A client that is closed while Connect runs, by Close or by a callback
// that does not return normally, makes Connect fail with
// [iec104.ErrClosed], also when the station has confirmed STARTDT by then;
// after a callback, the error is the failure that names it, which wraps
// ErrClosed.
func (c *Client) Connect(ctx context.Context) error {
	c.mu.Lock()
	switch {
	case c.closed:
		c.mu.Unlock()
		return iec104.ErrClosed
	case c.dialing || c.state != iec104.StateDisconnected:
		state := c.state
		c.mu.Unlock()
		return fmt.Errorf("%w: client is %s", iec104.ErrBusy, state)
	}
	c.dialing = true
	// Held under the lock that guards closed: Close waits for a Connect
	// that got past the check above, and for what it reports.
	c.workers.Hold()
	c.mu.Unlock()
	defer c.workers.Release()
	c.setState(ctx, iec104.StateConnecting, nil)

	err := c.connectOrExit(ctx, false)
	if err != nil {
		c.mu.Lock()
		c.dialing = false
		c.phase = PhaseIdle
		c.mu.Unlock()
		// A callback that stopped the client during the connect names
		// itself in the notice, as it does after the connect.
		why := err
		if f := c.failure(); f != nil {
			why = f
		}
		c.setState(ctx, iec104.StateDisconnected, why)
	}
	return err
}

// establishing names the application code a connect runs in each phase,
// for a callback that ends the goroutine of the connect.
var establishing = map[Phase]string{
	PhaseIdle:        "connection callback",
	PhaseWaiting:     "connection callback",
	PhaseDialing:     "Dialer",
	PhaseHandshaking: tlsCallbacks,
	PhaseStarting:    "connection callback",
	PhaseEstablished: "connection callback",
}

// connectOrExit runs connect. When a callback ends the goroutine during it
// (runtime.Goexit: the Dialer, a TLS callback, the certificate policy),
// the client is no longer dialing and stops, as after a panic there; for
// the reconnect loop (reconnecting) the wait for its end ends too.
func (c *Client) connectOrExit(ctx context.Context, reconnecting bool) (err error) {
	id := goroutineID()
	c.connecting.set(id, true)
	defer c.connecting.set(id, false)
	callback.Exited(func() { err = c.connect(ctx) }, func() {
		c.mu.Lock()
		name := establishing[c.phase]
		c.dialing = false
		c.phase = PhaseIdle
		if reconnecting {
			c.reconnected()
		}
		c.mu.Unlock()
		c.stop(c.exited(name))
	})
	return err
}

// connect dials, starts a link and, on success, clears c.dialing. The
// caller has set c.dialing, which keeps onLinkClose from reacting to a link
// that dies before connect returns: connect reports that failure itself.
func (c *Client) connect(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.opts.params.T0)
	defer cancel()
	// The caller (Connect, the reconnect loop) holds workers.
	c.workers.Go(func() {
		select {
		case <-c.closeCh:
			cancel()
		case <-ctx.Done():
		}
	})

	c.setPhase(PhaseDialing)
	conn, err := c.dial(ctx)
	if err != nil {
		return c.connectFailed(c.addr, err)
	}
	remote := conn.RemoteAddr()
	if m := c.metrics; m != nil {
		m.OnConnect(remote)
	}

	var l *link.Link
	ready := make(chan struct{})
	q := c.newHandlerQueue()
	// The connection's context: it ends with the link or the client.
	lctx, lcancel := context.WithCancel(c.ctx)
	c.workers.Hold() // the link's, released when its goroutines have ended
	l = link.New(conn, link.Config{
		Role:    link.Controlling,
		Params:  c.opts.params,
		Log:     c.log,
		Metrics: c.metrics,
		Drain:   true,
		// A group follows the link itself: the dispatcher may be busy in
		// the Handler long after the connection has changed or is lost.
		OnTransfer: func(*link.Link, bool, uint64) {
			if f := c.opts.stateTap; f != nil {
				f()
			}
		},
		OnASDU: func(raw []byte) { c.onASDU(remote, raw, q) },
		OnState: func(bool) {
			<-ready
			c.syncState(context.Background(), l)
		},
		OnStopped: func(epoch uint64) {
			<-ready
			// This runs after everything that arrived in the started period
			// that has ended: a request of that period that is still
			// waiting fails, and its exchange is held for the answer the
			// station may send in a later period.
			c.failPending(l, epoch, iec104.ErrNotStarted)
		},
		// The Handler's goroutine may still be handling what was received:
		// whichever of it and the dispatcher ends last reports the end of
		// the link, so that neither waits for the other.
		OnClose: func(err error) {
			<-ready
			q.finish(func() { c.onLinkClose(l, remote, err) })
		},
		OnDone:   lcancel,
		OnEnded:  c.workers.Release,
		Security: c.security(),
		NotReady: sec.ErrNotReady,
	})

	// The link becomes current and "stopped" is queued in one step: from
	// here on StartDT can run on another goroutine, and a state read after
	// it would skip "stopped".
	c.notifyMu.Lock()
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		c.notifyMu.Unlock()
		close(ready)
		// The close waits for the link through its hold (see below).
		l.Shutdown()
		return c.closedErr()
	}
	c.link = l
	c.lost = nil
	c.last = l
	c.dispatching.Store(l)
	c.remote = remote
	stopped := l.Err() == nil && c.state != iec104.StateStopped
	if stopped {
		c.state = iec104.StateStopped
	}
	c.mu.Unlock()
	close(ready)
	c.notify(ctx, stopped, notice{state: iec104.StateStopped})
	c.at("link-published")

	if c.opts.autoStart {
		c.setPhase(PhaseStarting)
		if err := l.StartDT(ctx); err != nil {
			// Not waiting for the link: its dispatcher may be in the
			// state handler, which the application holds; its
			// goroutines are counted by workers.
			c.detach(l)
			l.Shutdown()
			return c.connectFailed("STARTDT "+c.addr, err)
		}
		if ep := c.opts.security; ep != nil {
			if err := waitSecure(ctx, ep, l); err != nil {
				c.detach(l)
				l.Shutdown()
				return c.connectFailed(c.addr, err)
			}
		}
	}

	// Closed meanwhile, by Close or by a callback that did not return
	// normally: the link may have confirmed STARTDT, or the secure session
	// come up, before the cancellation of ctx reached StartDT or waitSecure.
	// The connection is not handed to the application.
	c.mu.Lock()
	closed := c.closed
	alive := c.link == l && !closed
	if alive {
		c.dialing = false
		c.phase = PhaseEstablished
		c.reconnected()
	}
	c.mu.Unlock()
	if closed {
		// The close waits for the link through its hold; Connect does
		// not, so that it does not wait for a callback of the link that
		// the application holds.
		c.detach(l)
		l.Shutdown()
		return c.closedErr()
	}
	if !alive {
		return fmt.Errorf("%w: %s: %w", iec104.ErrConnectFailed, c.addr, l.Err())
	}
	c.syncState(ctx, l)
	if c.opts.tlsPolicy != nil {
		c.watchTLS(lctx, l, conn)
	}
	if f := c.opts.onStart; f != nil && l.Started() {
		c.runStart(f, startCall{ctx: lctx, link: l})
	}
	return nil
}

// runStart runs the start handler for the connection of call on a
// goroutine of its own, which Close waits for. One call runs at a time:
// while one runs, call waits for it, replacing a call that waits already
// (counted, see StartHandlerSkipped), and runs on the same goroutine when
// it has returned, unless its connection has ended by then (counted too).
// A start handler that ignores its context thus holds one goroutine, not
// one more for every reconnect.
func (c *Client) runStart(f func(ctx context.Context, c *Client), call startCall) {
	c.startMu.Lock()
	if c.starting {
		replaced := c.startNext != nil
		c.startNext = &call
		c.startMu.Unlock()
		if replaced {
			c.skipStart("superseded by a newer connection")
		}
		return
	}
	c.starting = true
	c.startMu.Unlock()
	// After Close nothing starts: starting stays set, and nothing more
	// comes.
	c.goBound(func() {
		for waited := false; ; waited = true {
			// A call that waited behind the previous one runs only while
			// its connection is still there.
			if !waited || call.ctx.Err() == nil {
				callback.Exited(func() {
					if err := c.running.Call(c.log, "start handler", func() { f(call.ctx, c) }); err != nil {
						c.stop(err)
					}
				}, func() {
					// runtime.Goexit: the client stops; no call is left
					// running or queued.
					c.startMu.Lock()
					c.starting, c.startNext = false, nil
					c.startMu.Unlock()
					c.stop(c.exited("start handler"))
				})
			} else {
				c.skipStart("its connection ended before the previous call returned")
			}
			c.startMu.Lock()
			next := c.startNext
			c.startNext = nil
			if next == nil {
				c.starting = false
				c.startMu.Unlock()
				return
			}
			c.startMu.Unlock()
			call = *next
		}
	})
}

// skipStart counts a call of the start handler that did not run.
func (c *Client) skipStart(why string) {
	c.startsSkipped.Add(1)
	c.log.Warn("start handler not called: the previous call has not returned", "reason", why)
}

// StartHandlerSkipped returns how many calls of the start handler
// ([WithStartHandler]) did not run since the client was created because
// the call for an earlier connection had not returned: see
// WithStartHandler. Each is also logged at Warn.
func (c *Client) StartHandlerSkipped() uint64 { return c.startsSkipped.Load() }

// goBound runs f on a goroutine of its own, held in workers: Close waits
// for it, except when f calls Close itself, which then lets go of the hold
// while it waits (see Close). It reports false, and starts nothing, after
// Close.
func (c *Client) goBound(f func()) bool {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return false
	}
	// Held under the lock that guards closed: Close, which sets closed
	// first, waits for every bound goroutine that got past the check.
	c.workers.Hold()
	c.mu.Unlock()
	go func() {
		h := c.workers.Holding()
		defer h.Release()
		id := goroutineID()
		c.startMu.Lock()
		c.boundHolds[id] = h
		c.startMu.Unlock()
		defer func() {
			c.startMu.Lock()
			delete(c.boundHolds, id)
			c.startMu.Unlock()
		}()
		f()
	}()
	return true
}

// boundHolding returns the hold of the caller when it is a goroutine of
// goBound of this client (a start handler, a certificate watch), nil
// otherwise.
func (c *Client) boundHolding() *lifecycle.Holding {
	id := goroutineID()
	c.startMu.Lock()
	defer c.startMu.Unlock()
	return c.boundHolds[id]
}

// onBound reports whether the caller is a goroutine of goBound of this
// client: a start handler or the certificate policy's.
func (c *Client) onBound() bool { return c.boundHolding() != nil }

// security returns the Security of the links, nil without one: a nil
// *sec.Endpoint must not become a non-nil interface.
func (c *Client) security() link.Security {
	if c.opts.security == nil {
		return nil
	}
	return clientSecurity{c: c, ep: c.opts.security}
}

// connectFailed is what Connect reports for err: ErrClosed when Close stopped
// it, whichever of the canceled context and the closed link came first.
func (c *Client) connectFailed(what string, err error) error {
	if c.isClosed() {
		return c.closedErr()
	}
	return fmt.Errorf("%w: %s: %w", iec104.ErrConnectFailed, what, err)
}

// closedErr is what a connect that the client's close ended reports: the
// failure of the callback that closed the client, which wraps
// [iec104.ErrClosed], or ErrClosed itself.
func (c *Client) closedErr() error {
	if f := c.failure(); f != nil {
		return f
	}
	return iec104.ErrClosed
}

// waitSecure waits until ep has a secure session on l, or fails with why it
// has none.
func waitSecure(ctx context.Context, ep *sec.Endpoint, l *link.Link) error {
	for {
		changed := ep.Changed()
		if ep.Ready() {
			return nil
		}
		if err := ep.Err(); err != nil {
			return err
		}
		select {
		case <-changed:
		case <-l.Done():
			return l.Err()
		case <-ctx.Done():
			return fmt.Errorf("secure session not established: %w", ctx.Err())
		}
	}
}

// at marks a named point for tests; see options.failpoint.
func (c *Client) at(name string) {
	if f := c.opts.failpoint; f != nil {
		f(name)
	}
}

// failPending ends the wait of the requests sent on l in a started period
// up to epoch that have not had the answer that ends them: they fail with
// err. Their exchanges stay registered, held as those of requests that
// ended at their deadline ([WithAbandonTimeout]): a station still sends a
// confirmation it owes once data transfer is started again, and a later
// request must not take it for its own.
func (c *Client) failPending(l *link.Link, epoch uint64, err error) {
	c.mu.Lock()
	var pending []*exchange
	if c.link == l {
		for _, x := range c.exchanges {
			if x.abandoned || x.answered || x.epoch.Load() > epoch {
				continue
			}
			c.hold(x)
			pending = append(pending, x)
		}
	}
	c.mu.Unlock()
	for _, x := range pending {
		x.fail(err)
	}
}

// detach forgets l so that its OnClose callback is ignored.
func (c *Client) detach(l *link.Link) {
	c.mu.Lock()
	if c.link == l {
		c.link = nil
	}
	c.mu.Unlock()
}

func (c *Client) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// errNoConnection is why a connect fails whose Dialer returned neither a
// connection nor an error.
var errNoConnection = errors.New("the dialer returned no connection")

// dial returns a connection, or nil and an error that is never nil.
func (c *Client) dial(ctx context.Context) (net.Conn, error) {
	d := c.opts.dialer
	if d == nil {
		d = &net.Dialer{}
	}
	var conn net.Conn
	var err error
	if !c.call("Dialer", func() { conn, err = d.DialContext(ctx, "tcp", c.addr) }) {
		// The failure of the Dialer, or ErrClosed when Close came first
		// and no failure was recorded.
		return nil, c.closedErr()
	}
	if err != nil {
		return nil, err
	}
	if conn == nil {
		return nil, errNoConnection
	}
	if c.opts.tls == nil {
		if tc, ok := conn.(*tls.Conn); ok && c.opts.tlsPolicy != nil {
			// A Dialer's TLS connection: the policy needs its handshake
			// done, which runs the callbacks of its tls.Config here.
			c.setPhase(PhaseHandshaking)
			var herr error
			if !c.handshake(conn, func() { herr = tc.HandshakeContext(ctx) }) {
				_ = conn.Close()
				return nil, c.closedErr()
			}
			if herr != nil {
				_ = conn.Close()
				return nil, herr
			}
		}
		return c.establish(ctx, conn)
	}
	cfg := c.opts.tls
	if cfg.ServerName == "" && !cfg.InsecureSkipVerify {
		cfg = cfg.Clone()
		cfg.ServerName, _, _ = net.SplitHostPort(c.addr)
	}
	// The handshake calls the callbacks of the application's tls.Config
	// (GetClientCertificate, VerifyPeerCertificate, VerifyConnection, ...)
	// on this goroutine.
	tc := tls.Client(conn, cfg)
	c.setPhase(PhaseHandshaking)
	var herr error
	if !c.handshake(conn, func() { herr = tc.HandshakeContext(ctx) }) {
		_ = conn.Close()
		return nil, c.closedErr()
	}
	if herr != nil {
		_ = conn.Close()
		return nil, herr
	}
	return c.establish(ctx, tc)
}

// handshake runs the TLS handshake f of conn, which calls the callbacks of
// the application's tls.Config (see call). One that ends the goroutine
// (runtime.Goexit) leaves no connection open.
func (c *Client) handshake(conn net.Conn, f func()) (ok bool) {
	callback.Exited(func() { ok = c.call(tlsCallbacks, f) }, func() { _ = conn.Close() })
	return ok
}

// establish asks the certificate policy ([WithTLSCertPolicy]) about conn
// before it is used, and closes it when the policy refuses. Without a
// policy it returns conn.
func (c *Client) establish(ctx context.Context, conn net.Conn) (net.Conn, error) {
	if c.opts.tlsPolicy == nil {
		return conn, nil
	}
	// A Revalidate that ends this goroutine leaves no connection open.
	normal := false
	defer func() {
		if !normal {
			_ = conn.Close()
		}
	}()
	err := c.tlsWatch(conn.RemoteAddr()).Establish(ctx, conn)
	normal = true
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

// tlsWatch returns the certificate policy for a connection to remote, on
// the clock of the tls.Config.
func (c *Client) tlsWatch(remote net.Addr) *tlscert.Watch {
	w := &tlscert.Watch{Policy: c.opts.tlsPolicy, Log: c.log, Remote: remote, Running: &c.running}
	if cfg := c.opts.tls; cfg != nil && cfg.Time != nil {
		w.Now = cfg.Time
	}
	return w
}

// watchTLS watches the certificate of the established connection conn of
// l, which establish has allowed, on a goroutine of its own: a refusal of
// the policy ends l, which the client answers as a lost connection.
func (c *Client) watchTLS(ctx context.Context, l *link.Link, conn net.Conn) {
	state := tlscert.State(conn)
	w := c.tlsWatch(conn.RemoteAddr())
	c.goBound(func() { w.Run(ctx, state, l.Abort) })
}

// tlsCallbacks names the callbacks of a tls.Config given to [WithTLS] in
// the log entry and the error of one that does not return normally.
const tlsCallbacks = "tls.Config callback"

// Close closes the connection and stops reconnecting. Pending requests fail
// with [iec104.ErrClosed]. When Close returns the [Handler] and the state
// handler have been called for the last time: a call in progress has
// returned and none follows (unless Close returned an
// [iec60870.ShutdownError]: then a call in progress may still be running).
// Before that the Handler is given what the
// connection had received, and acknowledged to the station, up to the
// moment of the call.
//
// Called from the Handler or the state handler, Close cannot wait for that
// call: it returns at once, the Handler is not called again, and
// "disconnected" is reported after the call has returned, on the client's
// goroutine that ends last. No goroutine is started to wait for it. Close
// also waits for the start handlers ([WithStartHandler]) to return, whose
// contexts it cancels; called from a start handler, it waits for
// everything else and returns. Close is safe to call more than once and
// from several goroutines; every caller outside a callback returns when
// the client is closed, or when the drain timeout ([WithDrainTimeout],
// [iec60870.DefaultDrainTimeout] when unset) passes first: then it returns
// an [iec60870.ShutdownError] that counts the callbacks still running,
// which [Client.Abandoned] and [Client.AbandonedTotal] report, and the
// close completes when they have returned.
func (c *Client) Close() error {
	// From inside a callback Close cannot wait for that callback to return:
	// the close completes behind it, and what was received and not yet
	// handled is discarded. Every other caller, also a second one while the
	// first is still waiting, returns when the Handler has been given
	// everything the station was told has arrived.
	if c.inCallback() {
		c.quiet.Store(true)
		c.closer.Begin()
		return nil
	}
	var err error
	wait := func() {
		stop := c.shutdownStop()
		stop.Inside = false
		err = c.running.Shutdown(context.Background(), c.log, stop)
	}
	if h := c.boundHolding(); h != nil {
		// A start handler or a certificate watch: the close does not wait
		// for it.
		h.Outside(wait)
		return err
	}
	wait()
	return err
}

// Abandoned returns how many of the application's callbacks a Close or
// Shutdown that stopped waiting for them ([WithDrainTimeout], or its
// context) left running and are still running; zero once the close has
// completed. A call of the Logger or Metrics still running when the close completed
// counts too, until it returns: no close waits for it.
func (c *Client) Abandoned() int { return c.running.Abandoned() }

// AbandonedTotal returns how many of the application's callbacks were
// running when a Close or Shutdown first stopped waiting for them, and how
// many calls of the Logger or Metrics were running when the close completed.
func (c *Client) AbandonedTotal() uint64 { return c.running.AbandonedTotal() }

// shutdownStop is what Close and Shutdown pass to Running.Shutdown.
func (c *Client) shutdownStop() callback.Stop {
	return callback.Stop{
		Inside: c.inCallback(),
		Close:  c.Close,
		Begin:  c.closer.Begin,
		Done:   c.tail.Done(),
		Drain:  c.opts.drainTimeout,
	}
}

// stopParts stops the client without waiting, for the first close: no
// connect or reconnect starts any more, the links are shut down, and the
// contexts of the connections end.
func (c *Client) stopParts() error {
	c.mu.Lock()
	if !c.closed {
		c.closed = true
		close(c.closeCh)
	}
	// The last link, not the current one: a link that has just ended is no
	// longer current while its dispatcher may still be telling the
	// application so.
	l := c.last
	c.mu.Unlock()
	c.cancelCtx()
	if l != nil {
		l.Shutdown()
	}
	return nil
}

// Shutdown closes the client as [Client.Close] does, but waits for the
// application's callbacks (the Handler, the state and start handlers, the
// Dialer, the tls.Config callbacks, the certificate policy) only until ctx
// ends or the drain timeout passes. It returns what Close returns, or, when
// either comes first, an
// [iec60870.ShutdownError] that counts the callbacks still running and
// wraps ctx's error (also logged at Warn): the close goes on as Close
// would and completes, on the client's goroutine that ends last, when
// those callbacks have returned. Called from a callback it returns at
// once, as Close does.
func (c *Client) Shutdown(ctx context.Context) error {
	stop := c.shutdownStop()
	var err error
	shutdown := func() { err = c.running.Shutdown(ctx, c.log, stop) }
	if h := c.boundHolding(); h != nil && !stop.Inside {
		h.Outside(shutdown) // from a start handler: not waited for
		return err
	}
	shutdown()
	return err
}

// finish completes the close of the client's goroutines, on the last of
// them: what still waits for an answer fails, and the state handler is
// told "disconnected". When another goroutine is delivering a notice to
// the state handler (a caller of StartDT, say), "disconnected" is left to
// it, behind that notice, and the close completes when it has been
// delivered: finish does not wait for application code.
func (c *Client) finish() {
	c.tail.Close() // its last hold is released when "disconnected" is told
	c.mu.Lock()
	// The link's close has normally cleared these already (onLinkClose).
	c.link = nil
	pending := c.takeExchanges(iec104.ErrClosed)
	c.phase = PhaseIdle
	c.mu.Unlock()
	for _, x := range pending {
		x.fail(iec104.ErrClosed)
	}
	c.notifyMu.Lock()
	c.mu.Lock()
	c.queueEnded() // told before "disconnected"
	same := c.state == iec104.StateDisconnected
	c.state = iec104.StateDisconnected
	c.mu.Unlock()
	if !same {
		c.notices = append(c.notices, notice{state: iec104.StateDisconnected, err: c.failure()})
		c.queued++
	}
	if c.notifying {
		// Not this goroutine: finish never runs inside notify.
		c.final, c.finalAt = true, c.queued
		c.notifyMu.Unlock()
		return
	}
	c.notify(context.Background(), false, notice{})
	c.tail.Release()
}

// stop closes the client after one of its callbacks did not return
// normally; the state handler is told with "disconnected" and err, wrapped
// in [iec104.ErrClosed]. It is called on the goroutine of that callback,
// from which Close does not wait for the callback.
func (c *Client) stop(err error) {
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	c.failMu.Lock()
	if c.failed == nil && !closed {
		c.failed = fmt.Errorf("%w: %w", iec104.ErrClosed, err)
	}
	c.failMu.Unlock()
	c.quiet.Store(true)
	c.closer.Begin()
}

// call runs the application callback name. One that does not return
// normally is logged with its stack and closes the client (see abort). It
// reports whether f returned normally.
func (c *Client) call(name string, f func()) bool {
	if err := c.running.Call(c.log, name, f); err != nil {
		c.abort(err)
		return false
	}
	return true
}

// observeMetrics queues the Metrics or RequestMetrics hook name on the
// client's lane: it runs on a goroutine of its own, in order, and is
// dropped, counted, when the lane is full (DroppedObservations). One that
// panics is logged with its stack and changes nothing else: the client
// goes on.
func (c *Client) observeMetrics(name string, f func()) {
	c.obs.Put(func() { _ = callback.Call(c.log, name, f) })
}

// DroppedObservations returns how many calls of the Logger and of the
// Metrics hooks the client dropped: queued on a full lane, or ended
// without returning normally. Neither runs on a goroutine of the
// protocol; each has a lane of its own that holds 1024 calls.
func (c *Client) DroppedObservations() uint64 { return c.obs.Dropped() + c.log.Dropped() }

// DroppedSecurityLogEntries returns how many security entries for the
// Logger the client dropped: requests refused by WithAllowedTypes, ASDUs
// that the security association discarded, and the TLS certificate
// policy's refusals and expiry warnings.
// They have a queue of their own, with its own goroutine, that holds 256
// entries: ordinary entries never take its room, and a Logger call for an
// ordinary entry that blocks does not hold them. A cumulative total, apart
// from DroppedObservations.
func (c *Client) DroppedSecurityLogEntries() uint64 { return c.log.DroppedSecurity() }

// FlushObservations returns nil once every call of the Logger and of the
// Metrics hooks that the client queued before the call has been made or
// dropped and counted (DroppedObservations), or ctx.Err() when ctx ends
// first. It also works after Close, which does not wait for the calls
// still queued. While it waits it holds no lock of the client and takes
// no worker: the link goes on sending, acknowledging and timing. A call
// that does not return is waited for only until ctx ends; one still
// running when the close completed is counted in Abandoned and
// AbandonedTotal. Called from the Logger or a Metrics hook, it returns
// [iec60870.ErrFlushFromObserver] at once. No goroutine of this module
// calls it.
func (c *Client) FlushObservations(ctx context.Context) error { return c.running.FlushLanes(ctx) }

// abort closes the client after one of its callbacks did not return
// normally, from any goroutine and without waiting: it may run on one that
// Close waits for (Connect, the reconnect loop, the link's). Nothing more
// that was received is given to the Handler; the state handler is told
// "disconnected" with err, wrapped in [iec104.ErrClosed].
func (c *Client) abort(err error) {
	c.mu.Lock()
	first := !c.closed
	if first {
		c.closed = true
		close(c.closeCh)
	}
	c.mu.Unlock()
	if !first {
		return
	}
	c.failMu.Lock()
	if c.failed == nil {
		c.failed = fmt.Errorf("%w: %w", iec104.ErrClosed, err)
	}
	c.failMu.Unlock()
	c.quiet.Store(true)
	c.closer.Begin()
}

// clientMetrics calls the metrics of the client through Client.call.
type clientMetrics struct {
	c *Client
	m iec104.Metrics
}

func (cm clientMetrics) OnConnect(remote net.Addr) {
	cm.c.observeMetrics("Metrics.OnConnect", func() { cm.m.OnConnect(remote) })
}

func (cm clientMetrics) OnDisconnect(remote net.Addr, err error) {
	cm.c.observeMetrics("Metrics.OnDisconnect", func() { cm.m.OnDisconnect(remote, err) })
}

func (cm clientMetrics) OnFrameSent(remote net.Addr, f apci.Frame, size int) {
	f.ASDU = bytes.Clone(f.ASDU) // the link reuses it
	cm.c.observeMetrics("Metrics.OnFrameSent", func() { cm.m.OnFrameSent(remote, f, size) })
}

func (cm clientMetrics) OnFrameReceived(remote net.Addr, f apci.Frame, size int) {
	f.ASDU = bytes.Clone(f.ASDU) // the link reuses it
	cm.c.observeMetrics("Metrics.OnFrameReceived", func() { cm.m.OnFrameReceived(remote, f, size) })
}

func (cm clientMetrics) OnDecodeError(remote net.Addr, err error) {
	cm.c.observeMetrics("Metrics.OnDecodeError", func() { cm.m.OnDecodeError(remote, err) })
}

// onEvent names the application's sec.Config.OnEvent in the log entry and
// the error of one that does not return normally.
const onEvent = "sec.Config.OnEvent"

// clientSecurity is the security endpoint of the client ([WithSecurity]) as
// the client's links use it. The endpoint tells the application's
// sec.Config.OnEvent of security events on the goroutine that drives it,
// the link's: the calls that may do so run through Client.call.
type clientSecurity struct {
	c  *Client
	ep *sec.Endpoint
}

func (cs clientSecurity) Attach(owner any, now time.Time) (out [][]byte) {
	cs.c.call(onEvent, func() { out = cs.ep.Attach(owner, now) })
	return out
}

func (cs clientSecurity) Detach(owner any) {
	cs.c.call(onEvent, func() { cs.ep.Detach(owner) })
}

func (cs clientSecurity) Owns(owner any) bool { return cs.ep.Owns(owner) }

func (cs clientSecurity) Receive(now time.Time, raw []byte) (data []byte, out [][]byte, err error) {
	if !cs.c.call(onEvent, func() { data, out, err = cs.ep.Receive(now, raw) }) {
		return nil, nil, cs.c.closedErr()
	}
	return data, out, err
}

func (cs clientSecurity) Protect(now time.Time, data []byte) (out [][]byte, err error) {
	if !cs.c.call(onEvent, func() { out, err = cs.ep.Protect(now, data) }) {
		return nil, cs.c.closedErr()
	}
	return out, err
}

func (cs clientSecurity) Tick(now time.Time) (out [][]byte) {
	cs.c.call(onEvent, func() { out = cs.ep.Tick(now) })
	return out
}

func (cs clientSecurity) Deadline() time.Time { return cs.ep.Deadline() }

func (cs clientSecurity) Changed() <-chan struct{} { return cs.ep.Changed() }

// failure returns why a callback closed the client, nil if none did.
func (c *Client) failure() error {
	c.failMu.Lock()
	defer c.failMu.Unlock()
	return c.failed
}

// inCallback reports whether the caller is inside a callback of this
// client: on the goroutine that is delivering a state notification, or on
// the dispatcher of its link, which calls the Handler.
func (c *Client) inCallback() bool {
	if c.notifier.Load() == goroutineID() || c.workers.Finishing() {
		return true
	}
	c.mu.Lock()
	cur, last := c.link, c.last
	c.mu.Unlock()
	id := goroutineID()
	return (cur != nil && cur.InCallback()) || (last != nil && last.InCallback()) || c.handlers.has(id) || c.connecting.has(id)
}

// StartDT starts data transfer (STARTDT act) and waits for the
// confirmation. It is a no-op when data transfer is already started.
func (c *Client) StartDT(ctx context.Context) error {
	ctx, cancel := c.bound(ctx)
	defer cancel()
	return c.startDT(ctx)
}

// startDT is StartDT bounded by ctx alone.
func (c *Client) startDT(ctx context.Context) error {
	l, err := c.current()
	if err != nil {
		return err
	}
	err = l.StartDT(ctx)
	c.syncState(ctx, l)
	return err
}

// stopDT is StopDT bounded by ctx alone.
func (c *Client) stopDT(ctx context.Context) error {
	l, err := c.current()
	if err != nil {
		return err
	}
	err = l.StopDT(ctx)
	c.syncState(ctx, l)
	return err
}

// startQuietly and stopQuietly are startDT and stopDT for a caller that
// holds a lock the state handler may want, a redundancy group: the state
// change is queued for the state handler, not delivered, and the caller
// calls deliverNotices once it has let go of its lock.
func (c *Client) startQuietly(ctx context.Context) error {
	l, err := c.current()
	if err != nil {
		return err
	}
	err = l.StartDT(ctx)
	c.sync(context.Background(), l, false)
	return err
}

func (c *Client) stopQuietly(ctx context.Context) error {
	l, err := c.current()
	if err != nil {
		return err
	}
	err = l.StopDT(ctx)
	c.sync(context.Background(), l, false)
	return err
}

// transfer reports what the client's link says of itself, which is ahead
// of [Client.State] while the dispatcher is busy: whether the connection is
// established, and whether data transfer is started on it.
func (c *Client) transfer() (established, started bool) {
	c.mu.Lock()
	l := c.link
	c.mu.Unlock()
	if l == nil || l.Err() != nil {
		return false, false
	}
	return true, l.Settled()
}

// drop closes the current connection without closing the client: with
// [WithReconnect] it is established anew. A redundancy group uses it for a
// connection whose data transfer state it can no longer be sure of.
func (c *Client) drop() {
	c.mu.Lock()
	l := c.link
	c.mu.Unlock()
	if l != nil {
		l.Drop()
	}
}

// StopDT stops data transfer (STOPDT act) and waits for the confirmation.
// The connection stays open and is supervised with test frames. A request
// still waiting for its answer then returns [iec104.ErrNotStarted]; its
// answer, which the station may send once data transfer is started again,
// is taken by no later request ([WithAbandonTimeout]).
func (c *Client) StopDT(ctx context.Context) error {
	ctx, cancel := c.bound(ctx)
	defer cancel()
	return c.stopDT(ctx)
}

// TestLink sends a test frame (TESTFR act) and waits for the confirmation,
// which proves the peer's protocol machine is alive. The client does this
// by itself after t3 of inactivity.
func (c *Client) TestLink(ctx context.Context) error {
	l, err := c.current()
	if err != nil {
		return err
	}
	ctx, cancel := c.bound(ctx)
	defer cancel()
	return l.TestFR(ctx)
}

// Send transmits one ASDU without waiting for any answer. It blocks while
// the send window is full (k unacknowledged I frames). Use the request
// methods for the standard application functions; Send is for everything
// else, such as deactivations, parameters, file transfer and private types.
func (c *Client) Send(ctx context.Context, a *asdu.ASDU) error {
	l, err := c.current()
	if err != nil {
		return err
	}
	raw, err := a.Encode(c.opts.asduParams)
	if err != nil {
		return err
	}
	if err := c.allows(a.Type); err != nil {
		return err
	}
	return l.Send(ctx, raw)
}

// allows applies WithAllowedTypes to a type the application sends.
func (c *Client) allows(t asdu.TypeID) error {
	if c.opts.allowed == nil {
		return nil
	}
	if _, ok := c.opts.allowed[t]; ok {
		return nil
	}
	c.log.Security().Warn("request refused: type not allowed", "type", t.String())
	return fmt.Errorf("%w: %s", iec104.ErrTypeNotAllowed, t)
}

func (c *Client) current() (*link.Link, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.closed:
		return nil, iec104.ErrClosed
	case c.link == nil:
		return nil, c.notConnected()
	}
	return c.link, nil
}

// notConnected is the error of a request without a connection: it wraps
// the error the last connection ended with, if any (see lost). c.mu is
// held.
func (c *Client) notConnected() error {
	if c.lost != nil {
		return fmt.Errorf("%w: the connection ended: %w", iec104.ErrNotConnected, c.lost)
	}
	return iec104.ErrNotConnected
}

// bound applies the request timeout: to a context without deadline, or to
// every attempt when retries are enabled.
func (c *Client) bound(ctx context.Context) (context.Context, context.CancelFunc) {
	if c.opts.requestTimeout <= 0 {
		return ctx, func() {}
	}
	if _, ok := ctx.Deadline(); ok && c.opts.retry == nil {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, c.opts.requestTimeout)
}

func (c *Client) remoteAddr() net.Addr {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.remote
}

// setState records a state change and notifies the state handler.
// notifyMu serializes the notifications without holding c.mu, so the
// handler may query the client. A wait for another goroutine's delivery
// ends with ctx, see notify.
func (c *Client) setState(ctx context.Context, s iec104.State, err error) {
	c.notifyMu.Lock()
	c.mu.Lock()
	// A reconnect attempt that fails is reported each time, with its
	// reason; a client that is disconnected is told so once.
	same := c.state == s && (err == nil || s == iec104.StateDisconnected)
	c.state = s
	c.mu.Unlock()
	c.notify(ctx, !same, notice{state: s, err: err})
}

// syncState sets the state from the data transfer state of l, unless l is
// no longer the current link. It reads the link rather than taking the
// state as an argument because it is called both from the goroutine that
// ran STARTDT or STOPDT and, later, from the link's own notification.
func (c *Client) syncState(ctx context.Context, l *link.Link) { c.sync(ctx, l, true) }

// sync is syncState; without deliver the notice is only queued, see
// startQuietly, and ctx is not used.
func (c *Client) sync(ctx context.Context, l *link.Link, deliver bool) {
	c.notifyMu.Lock()
	c.mu.Lock()
	// The confirmed state: "stopped" is reported when STOPDT is confirmed,
	// not when it is sent, in step with the link's own notifications.
	//
	// A link that has ended is neither started nor stopped: its close
	// notification says what became of the connection. Nor is the link of
	// a client that is closed, which reports "disconnected" next: its link
	// may still confirm a STARTDT or STOPDT it had under way.
	started := l.Settled()
	if c.link != l || l.Err() != nil || c.closed {
		c.mu.Unlock()
		c.notifyMu.Unlock()
		return
	}
	s := iec104.StateStopped
	if started {
		s = iec104.StateStarted
	}
	same := c.state == s
	c.state = s
	c.mu.Unlock()
	if !deliver {
		if !same {
			c.notices = append(c.notices, notice{state: s})
			c.queued++
		}
		c.notifyMu.Unlock()
		return
	}
	c.notify(ctx, !same, notice{state: s})
}

// deliverNotices delivers what is queued for the state handler, unless
// another goroutine is doing so. It never waits for one.
func (c *Client) deliverNotices() {
	c.notifyMu.Lock()
	if c.notifying {
		c.notifyMu.Unlock()
		return
	}
	c.notify(context.Background(), false, notice{})
}

// notify queues n, when add is set, and makes sure the queue is delivered.
// The caller holds notifyMu; notify releases it.
//
// Notices are delivered one at a time and in the order they were queued, by
// the first goroutine that finds nobody delivering. A caller that finds
// another goroutine delivering waits until its own notice has been
// delivered, so that for example StartDT returns after "started" has been
// reported, or until ctx ends: the notice then stays queued and is
// delivered behind the call in progress, and the caller does not wait for
// application code running on another goroutine past its own context, or
// once the client is closed. Two
// callers do not wait at all: the goroutine that is delivering (the state
// handler called back into the client) and the dispatcher of the link
// (which must stay free to deliver what the handler may be waiting for).
// Their notices are delivered behind them.
func (c *Client) notify(ctx context.Context, add bool, n notice) {
	if add {
		c.notices = append(c.notices, n)
		c.queued++
	}
	mine := c.queued
	if c.notifying {
		if c.notifier.Load() != goroutineID() && !c.onDispatcher() {
			for c.delivered < mine {
				idle := c.idle
				c.notifyMu.Unlock()
				select {
				case <-idle:
				case <-ctx.Done():
					return
				case <-c.ctx.Done():
					return // closed: the close tells what is queued
				}
				c.notifyMu.Lock()
			}
		}
		c.notifyMu.Unlock()
		return
	}
	c.notifying = true
	c.notifier.Store(goroutineID())
	for len(c.notices) > 0 {
		next := c.notices[0]
		c.notices = c.notices[1:]
		c.notifyMu.Unlock()
		c.emit(next)
		c.notifyMu.Lock()
		c.delivered++
		c.wakeIdle()
	}
	c.notifying = false
	c.notifier.Store(0)
	c.wakeIdle()
	final := c.final && c.delivered >= c.finalAt
	if final {
		c.final = false
	}
	c.notifyMu.Unlock()
	if final {
		c.tail.Release() // the close's "disconnected" is told: complete
	}
}

// wakeIdle wakes every goroutine waiting in notify. The caller holds
// notifyMu.
func (c *Client) wakeIdle() {
	close(c.idle)
	c.idle = make(chan struct{})
}

// onDispatcher reports whether the caller is the dispatcher or the engine
// of the client's link, or calls its Handler: a goroutine that must not wait
// for a notice. It must not take c.mu: notify holds notifyMu, and c.mu is
// taken inside it elsewhere.
func (c *Client) onDispatcher() bool {
	l := c.dispatching.Load()
	return (l != nil && l.InCallback()) || c.handlers.has(goroutineID())
}

// emit logs and reports a state change, or tells the ended handler of an
// ended request. One call at a time: see notify.
func (c *Client) emit(n notice) {
	if e := n.ended; e != nil {
		c.tell("ended handler", func() { c.opts.onEnded(*e) })
		return
	}
	s, err := n.state, n.err
	if err != nil {
		c.log.Info("connection state", "state", s.String(), "error", err)
	} else {
		c.log.Info("connection state", "state", s.String())
	}
	if f := c.opts.onState; f != nil {
		c.tell("state handler", func() { f(s, err) })
	}
	if f := c.opts.stateTap; f != nil {
		f()
	}
}

// tell calls the state handler or the ended handler for notify. One that
// does not return normally stops the client. One that ends the goroutine
// (runtime.Goexit) also lets go of the delivery, as notify would have
// done, and what is still queued (the close's "disconnected" among it) is
// delivered on this goroutine before it ends.
func (c *Client) tell(name string, f func()) {
	callback.Exited(func() {
		if err := c.running.Call(c.log, name, f); err != nil {
			c.stop(err)
		}
	}, func() {
		err := c.exited(name)
		c.notifyMu.Lock()
		c.delivered++
		c.notifying = false
		c.notifier.Store(0)
		c.wakeIdle()
		c.notifyMu.Unlock()
		c.stop(err)
		c.deliverNotices()
	})
}

// exited logs that the callback name ended its goroutine and returns the
// error that stops the client for it.
func (c *Client) exited(name string) error {
	c.log.Error("callback ended its goroutine", "callback", name)
	return fmt.Errorf("%s ended its goroutine: %w", name, iec104.ErrCallbackExited)
}

// goroutineID returns the id of the calling goroutine, from the header of
// its stack trace: the runtime has no other way to ask. It is only used to
// recognise a call made from inside one of the client's own callbacks.
func goroutineID() uint64 {
	var buf [64]byte
	b := buf[:runtime.Stack(buf[:], false)]
	b = bytes.TrimPrefix(b, []byte("goroutine "))
	if i := bytes.IndexByte(b, ' '); i > 0 {
		if id, err := strconv.ParseUint(string(b[:i]), 10, 64); err == nil {
			return id
		}
	}
	return 0
}

func (c *Client) onLinkClose(l *link.Link, remote net.Addr, err error) {
	local := errors.Is(err, iec104.ErrClosed)
	if m := c.metrics; m != nil {
		if local {
			m.OnDisconnect(remote, nil)
		} else {
			m.OnDisconnect(remote, err)
		}
	}

	c.mu.Lock()
	if c.link != l {
		// Detached by connect, which reports the failure itself.
		c.mu.Unlock()
		return
	}
	c.link = nil
	if !local {
		c.lost = err
	}
	pending := c.takeExchanges(err)
	dialing := c.dialing
	reconnect := c.opts.reconnect != nil && !c.closed && !local && !dialing
	if reconnect {
		c.dialing = true
		c.phase = PhaseWaiting
		c.back = make(chan struct{})
		// Under the lock that guards closed; the caller (the link's
		// dispatcher or the Handler's goroutine) holds workers.
		c.workers.Hold()
	} else if !dialing {
		c.phase = PhaseIdle
	}
	c.mu.Unlock()

	for _, x := range pending {
		x.fail(err)
	}
	// What the end of the connection released is told before the end.
	c.tellEnded()
	// The link is no longer the current one and its loss is not reported
	// yet: Close must not take this for "nothing left to wait for".
	c.at("link-detached")
	switch {
	case dialing:
		// connect notices the missing link and reports the failure.
	case reconnect:
		c.setState(context.Background(), iec104.StateConnecting, err)
		go c.reconnectLoop()
	case local:
		c.setState(context.Background(), iec104.StateDisconnected, c.failure())
	default:
		// A callback that closed the client meanwhile (the metrics'
		// OnDisconnect above) names itself, as after a local close.
		if f := c.failure(); f != nil {
			err = f
		}
		c.setState(context.Background(), iec104.StateDisconnected, err)
	}
}

// dispatch hands a to the exchanges it answers. An ASDU that answers an
// abandoned exchange goes to no other: it is counted and, when it is the
// answer that ends that request, releases the exchange; dispatch reports
// whether it did. The caller holds c.mu; every ASDU reaches the Handler as
// well.
func (c *Client) dispatch(a *asdu.ASDU) (released bool) {
	for _, x := range c.exchanges {
		if x.abandoned && x.match(a) {
			c.staleDropped.Add(1)
			return x.done(a) && c.remove(x, a)
		}
	}
	for _, x := range c.exchanges {
		if x.match(a) {
			x.deliver(a)
			if x.done(a) {
				x.answered = true
			}
		}
	}
	return false
}

func (c *Client) onASDU(remote net.Addr, raw []byte, q *handlerQueue) {
	a, err := asdu.Decode(raw, c.opts.asduParams)
	if err != nil {
		if m := c.metrics; m != nil {
			m.OnDecodeError(remote, err)
		}
		c.log.Warn("dropping undecodable ASDU", "error", err)
		return
	}
	c.mu.Lock()
	released := c.dispatch(a)
	c.mu.Unlock()
	if released {
		c.tellEnded()
	}
	if !c.quiet.Load() {
		q.put(a)
	}
}

// queueEnded moves the events of released exchanges to the notices, behind
// what is queued for the state handler. The caller holds notifyMu and
// c.mu.
func (c *Client) queueEnded() {
	for i := range c.ended {
		c.notices = append(c.notices, notice{ended: &c.ended[i]})
		c.queued++
	}
	c.ended = nil
}

// tellEnded queues the events of released exchanges for the ended handler
// and delivers them, unless another goroutine is delivering notices: that
// one delivers them behind its own. It never waits.
func (c *Client) tellEnded() {
	c.notifyMu.Lock()
	c.mu.Lock()
	n := len(c.ended)
	c.queueEnded()
	c.mu.Unlock()
	if n == 0 || c.notifying {
		c.notifyMu.Unlock()
		return
	}
	c.notify(context.Background(), false, notice{})
}
