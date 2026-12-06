// SPDX-License-Identifier: MIT

// Package client is the controlling system of IEC 60870-5-103: the primary
// station of unbalanced transmission (clause 6.2.3) that polls one item of
// protection equipment, runs the application functions of clause 7.4
// (station initialization, time synchronization, general interrogation,
// general commands, generic services, disturbance data transfer) and
// delivers every monitor-direction ASDU to a handler.
//
// The link is initialized in the background (request status of link,
// then reset CU or reset FCB, clause 7.4.1) and again when the protection
// equipment stops answering, or answers only with frames that cannot
// answer the message until the last time-out (link.ErrUnexpected wrapping
// link.ErrTimeout); [Client.WaitUp] waits for it and returns only after
// Config.OnState for the change to StateUp has returned. Requests fail
// with [iec103.ErrLinkDown] while the link is down, and return at their
// context deadline even while the link layer is still repeating their
// frame; [Client.Broadcast] and [Client.BroadcastClockSync] return
// [iec103.ErrLinkDown] when the link goes down before they were sent.
// After a failed poll the client waits PollInterval before it polls again.
//
// One client serves one item of protection equipment on a transport of
// its own; one primary polling several items on a shared line is not
// supported.
package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/cp"
	"github.com/otfabric/go-iec60870-5/ft12"
	"github.com/otfabric/go-iec60870-5/iec103"
	"github.com/otfabric/go-iec60870-5/internal/callback"
	"github.com/otfabric/go-iec60870-5/internal/lifecycle"
	"github.com/otfabric/go-iec60870-5/internal/linklane"
	"github.com/otfabric/go-iec60870-5/internal/logx"
	"github.com/otfabric/go-iec60870-5/link"
)

// Defaults of [Config].
const (
	DefaultPollInterval   = 100 * time.Millisecond
	DefaultRequestTimeout = 10 * time.Second
	DefaultRetryInterval  = 2 * time.Second
	// DefaultMaxResult is the default of Config.MaxResult.
	DefaultMaxResult = 65536
)

// BroadcastAddr is the link address of send/no reply to all stations
// (clause 6.2.3).
const BroadcastAddr = 255

// Config configures a client.
type Config struct {
	// Link holds the link timing. The address field is always one octet
	// (clause 6.2.3); Link.FT12 is set accordingly.
	Link link.Config

	// LinkAddr is the link address of the protection equipment, 0..254.
	LinkAddr uint8
	// CommonAddr is the common address of ASDU of the protection
	// equipment. Zero means LinkAddr, which clause 7.2.4 makes the normal
	// case and the system functions require.
	CommonAddr uint8

	// ResetFCB initializes the link with reset FCB (function 7) instead of
	// reset CU (function 0); clause 7.4.1 leaves the choice to the control
	// system. Reset CU also clears the transmit buffer of the equipment.
	ResetFCB bool
	// NoInitTimeSync and NoInitGI leave out the time synchronization and
	// the general interrogation that follow the initialization (clause
	// 7.4.1, figure 3; clause 7.4.3).
	NoInitTimeSync bool
	NoInitGI       bool

	// PollInterval is the pause between class 2 polls when the equipment
	// has nothing to send. Zero means [DefaultPollInterval].
	PollInterval time.Duration
	// RequestTimeout bounds every request whose context has no deadline.
	// Zero means [DefaultRequestTimeout]. A disturbance data transfer
	// usually needs a longer context.
	RequestTimeout time.Duration
	// AbandonTimeout bounds how long a request that ended before its
	// answer (its context ended, or it collected more than MaxResult)
	// keeps that answer to itself. Until the answer has come or
	// AbandonTimeout has passed, what answers the ended
	// request is dropped from every request ([Client.StaleDropped]) and
	// still reaches the Handler; a request whose answers could not be told
	// apart from it (a general interrogation, a time synchronization, a
	// list of recorded disturbances of the same function type, a
	// disturbance data transfer) returns an error wrapping
	// [iec103.ErrBusy] and [iec103.ErrPending] meanwhile. The link going
	// down does not end the wait: the equipment may still answer once the
	// link is initialized again, and so may it answer a request that was
	// sent and failed because the link went down, which is held the same
	// way. Requests the equipment answers with their RII or scan number
	// are not held back. Zero means RequestTimeout.
	//
	// An answer that arrives later than RequestTimeout plus AbandonTimeout
	// after its request was sent can be taken by a later request of the
	// same kind. Set AbandonTimeout above the equipment's longest answer
	// time.
	AbandonTimeout time.Duration
	// RetryInterval is the pause before the link is initialized again
	// after a failure. Zero means [DefaultRetryInterval].
	RetryInterval time.Duration
	// MaxResult bounds the ASDUs one request collects (Interrogate, the
	// generic services, the tags of a disturbance data transfer): the
	// request that would collect more ends with an error wrapping
	// [iec103.ErrResultLimit], with the answers so far, instead of growing
	// until its deadline. Zero means [DefaultMaxResult]; negative means no
	// bound, as before v0.6.0.
	MaxResult int

	// Location is the time zone of the time tags; nil means UTC.
	Location *time.Location

	// Handler receives every monitor-direction ASDU, the answers to
	// requests included (they are also returned by the request). It runs
	// on a goroutine of its own, in order, through a queue of 256 ASDUs;
	// while the queue is full the link loop waits, and with it every
	// request. So the Handler must not wait for the client: a request
	// called from it (Interrogate, Command, ClockSync, the generic
	// services, DisturbanceList, Disturbance, also Send, Broadcast and
	// BroadcastClockSync) returns [iec103.ErrInHandler] at once, without
	// sending. Issue requests from another goroutine. The Handler may call
	// the methods that do not wait (State, CommonAddr, Identification,
	// IdentificationFor), and Close, which then does not wait for the
	// Handler's goroutine: it returns at once, the Handler is not called
	// again, and the close completes when the Handler has returned. A
	// Handler that does not return normally is logged with its stack and
	// closes the client; Err reports it.
	//
	// The ASDU is shared: the same value is returned by the request that
	// collects it and by Identification and IdentificationFor. Treat it as
	// read-only, and copy what the Handler keeps beyond the call if it may
	// be modified elsewhere.
	Handler func(a *iec103.ASDU)
	// OnState is called with each change of the link state, from the
	// goroutine that changed it: the link loop, or Close for StateClosed.
	// The calls come one at a time and in the order of the changes,
	// StateClosed last: Close waits for the link loop, a call in progress
	// included, before it reports StateClosed. WaitUp returns only after
	// OnState for the change to StateUp has returned, so what the callback
	// sets up is in place when WaitUp returns. State reports a change
	// before OnState for it is called.
	// While OnState runs the link loop waits: a request called from it
	// returns [iec103.ErrInHandler] at once; start one in a new goroutine.
	// OnState may call Close, as the Handler may. An OnState that does
	// not return normally is logged and closes the client, as for the
	// Handler.
	OnState func(s iec103.State, err error)
	// OnEnded is told what became of each request that ended before its
	// answer (see AbandonTimeout): the answer came late ([Ended].Late), or
	// it did not come within AbandonTimeout, and the outcome is unknown
	// ([Ended].Err). For a command (and a
	// generic write) an unknown outcome means the equipment may or may
	// not have executed it: read the state again (Interrogate, a generic
	// read) before acting on it. OnEnded runs on the goroutine of the
	// Handler, in order with the ASDUs (a late answer first reaches the
	// Handler, then OnEnded), under the same rules: it must not wait for
	// the client, a request called from it returns [iec103.ErrInHandler],
	// and one that does not return normally closes the client. It is not
	// called after Close.
	OnEnded func(e Ended)
	// Logger receives the log entries; nil is silent.
	Logger iec60870.Logger

	// DrainTimeout bounds how long Close, and Shutdown whatever its
	// context, wait for the application's callbacks: past it they return
	// an [iec60870.ShutdownError] counting those still running, which the
	// close abandons (Client.Abandoned, Client.AbandonedTotal); the close
	// completes when they have returned. Zero or negative is
	// [iec60870.DefaultDrainTimeout]; there is no unbounded value.
	DrainTimeout time.Duration
}

// MaxAbandoned is how many requests that ended before their answer a
// client holds at a time (see Config.AbandonTimeout): while it holds as
// many, a new request returns an error wrapping [iec103.ErrBusy] and
// [iec103.ErrPending].
const MaxAbandoned = 64

// Ended is what became of a request that ended before its answer (see
// Config.AbandonTimeout and Config.OnEnded).
type Ended struct {
	// Request is the ASDU of the request.
	Request *iec103.ASDU
	// Late is the answer that completed the request after it ended (a
	// command's acknowledgement, the termination of an interrogation):
	// the outcome is known. Nil when it is not.
	Late *iec103.ASDU
	// Err says why the outcome is unknown, when Late is nil: an error
	// wrapping [iec103.ErrAnswerOverdue]: no answer within
	// Config.AbandonTimeout.
	Err error
}

// delivery is one entry of the Handler's queue: an ASDU, or what became
// of an ended request.
type delivery struct {
	a     *iec103.ASDU
	ended *Ended
}

// Client is a controlling system.
type Client struct {
	// running counts the callbacks in progress, for Shutdown.
	running *callback.Running
	cfg     Config
	ca      uint8
	log     *logx.Logger
	pri     *link.Primary

	sends   chan sendReq
	bcasts  chan sendReq // broadcasts: sent whatever DFC says (clause 6.3)
	handled chan delivery

	mu      sync.Mutex
	state   iec103.State
	upCh    chan struct{} // closed while the link is up and OnState was told
	upTold  bool          // OnState(StateUp) returned for the current up period
	downCh  chan struct{} // closed when the link goes down after being up
	kick    chan struct{}
	ident   *iec103.ASDU
	idents  map[iec103.Cause]*iec103.ASDU // last ASDU 5 per cause
	waiters map[*waiter]struct{}
	counter uint8 // RII and SCN
	// staleDropped counts the ASDUs taken by ended requests,
	// staleTimeouts the ended requests released by AbandonTimeout.
	staleDropped, staleTimeouts atomic.Uint64

	cmdMu, giMu, readMu, writeMu, ggiMu, distMu sync.Mutex
	// syncTurn and listTurn hold the time synchronization and the request
	// for a list of recorded disturbances in progress: the answers carry
	// nothing that tells two of them apart, so they take turns.
	syncTurn, listTurn chan struct{}

	ctx    context.Context
	cancel context.CancelFunc
	// tail completes the close on the last of the client's goroutines:
	// deliver, the link loop, the initialization after a reset, and the
	// link (until its OnStopped).
	tail   *lifecycle.Tail
	closer lifecycle.Closer

	handlerID atomic.Uint64 // the goroutine of deliver
	runID     atomic.Uint64 // the goroutine of the link loop
	failMu    sync.Mutex
	failed    error // why a callback stopped the client
}

type sendReq struct {
	data []byte
	// stamp, when set, encodes the ASDU right before it is transmitted:
	// the time synchronization carries the time of transmission (clause
	// 7.4.2).
	stamp func() []byte
	done  chan error
}

// New starts a controlling system on rw. Close stops it and closes rw when
// it is an io.Closer.
func New(rw io.ReadWriter, cfg Config) (*Client, error) {
	if cfg.LinkAddr == BroadcastAddr {
		return nil, fmt.Errorf("%w: link address 255 is the broadcast address", iec103.ErrInvalidConfig)
	}
	cfg.Link.FT12 = ft12.Params{AddrSize: 1}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = DefaultPollInterval
	}
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = DefaultRequestTimeout
	}
	if cfg.AbandonTimeout <= 0 {
		cfg.AbandonTimeout = cfg.RequestTimeout
	}
	if cfg.RetryInterval <= 0 {
		cfg.RetryInterval = DefaultRetryInterval
	}
	switch {
	case cfg.MaxResult == 0:
		cfg.MaxResult = DefaultMaxResult
	case cfg.MaxResult < 0:
		cfg.MaxResult = 0 // no bound
	}
	running := new(callback.Running)
	var c *Client
	tail := lifecycle.NewTail(func() { c.finish() })
	lc := cfg.Link
	if lc.Logger == nil {
		lc.Logger = cfg.Logger
	}
	lc.OnFrame = callback.Counted(running, lc.OnFrame)
	lc.OnDiscard = callback.Counted(running, lc.OnDiscard)
	user := callback.CountedFunc(running, lc.OnStopped)
	lc.OnStopped = func() {
		defer tail.Release()
		if user != nil {
			user()
		}
	}
	tail.Hold() // the link's, released when it has stopped
	pri, err := link.NewPrimary(rw, lc)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", iec103.ErrInvalidConfig, err)
	}
	c = &Client{
		tail:     tail,
		running:  running,
		cfg:      cfg,
		ca:       cfg.CommonAddr,
		log:      logx.New(cfg.Logger, "iec103.client", "link", cfg.LinkAddr),
		pri:      pri,
		sends:    make(chan sendReq),
		bcasts:   make(chan sendReq),
		handled:  make(chan delivery, 256),
		upCh:     make(chan struct{}),
		downCh:   make(chan struct{}),
		kick:     make(chan struct{}, 1),
		syncTurn: make(chan struct{}, 1),
		listTurn: make(chan struct{}, 1),
		waiters:  map[*waiter]struct{}{},
	}
	if c.ca == 0 {
		c.ca = cfg.LinkAddr
	}
	c.ctx, c.cancel = context.WithCancel(context.Background())
	c.closer = lifecycle.Closer{Tail: tail, Stop: c.stopParts, Inside: c.own, Drain: c.cfg.DrainTimeout}
	c.closer.StopAside = c.running.Aside
	c.closer.Prepare = func() { c.cancel() }
	c.running.Lanes(tail, slices.Concat(c.log.Lanes(), linklane.Of(pri))...)
	tail.Go(c.deliver)
	tail.Go(c.run)
	return c, nil
}

// Done is closed when the transport failed, the client was closed, or a
// callback did not return normally.
func (c *Client) Done() <-chan struct{} { return c.pri.Done() }

// Err returns the error that stopped the client: the transport's, or that
// of a callback that did not return normally (wrapping
// [iec103.ErrClosed]); nil while it runs or after Close.
func (c *Client) Err() error {
	c.failMu.Lock()
	failed := c.failed
	c.failMu.Unlock()
	if failed != nil {
		return failed
	}
	return c.pri.Err()
}

// State returns the link state.
func (c *Client) State() iec103.State {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state
}

// CommonAddr returns the common address of ASDU the client uses.
func (c *Client) CommonAddr() uint8 { return c.ca }

// WaitUp waits until the link is initialized and OnState has been told
// (Config.OnState). It returns the transport error when the transport fails
// first (closed by the peer, say): the client does not reopen a transport,
// so the link cannot come up on it.
func (c *Client) WaitUp(ctx context.Context) error {
	for {
		c.mu.Lock()
		st, ch, told := c.state, c.upCh, c.upTold
		c.mu.Unlock()
		switch {
		case st == iec103.StateUp && told:
			return nil
		case st == iec103.StateClosed:
			return iec103.ErrClosed
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return fmt.Errorf("iec103: waiting for link: %w", ctx.Err())
		case <-c.ctx.Done():
			return iec103.ErrClosed
		case <-c.pri.Done():
			// The transport failed: the link cannot come up again on it.
			if err := c.pri.Err(); err != nil && c.ctx.Err() == nil {
				return fmt.Errorf("iec103: waiting for link: %w", err)
			}
			return iec103.ErrClosed
		}
	}
}

// Identification returns the last identification (ASDU 5) the protection
// equipment sent, after a reset or a start/restart (clause 7.4.1), or nil.
func (c *Client) Identification() *iec103.ASDU {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ident
}

// IdentificationFor returns the last identification (ASDU 5) the protection
// equipment sent with the given cause, or nil: [iec103.CauseResetFCB],
// [iec103.CauseResetCU], [iec103.CauseStartRestart] or [iec103.CausePowerOn]
// (clause 7.4.1, table 8). A station may send more than one after a reset,
// for example the identification with cause 4 followed by start/restart with
// cause 5, so [Client.Identification] alone can miss the one asked for.
func (c *Client) IdentificationFor(cause iec103.Cause) *iec103.ASDU {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.idents[cause]
}

// Close stops the station. Outstanding requests, and requests made
// afterwards, fail with [iec103.ErrClosed]. Close is safe to call more
// than once and from several goroutines: the first call closes the
// transport and returns its error; later calls return nil.
//
// Called from a callback (the Handler, OnState, the link's OnFrame,
// OnDiscard and OnStopped), Close cannot wait for that callback: it stops
// the client and returns nil at once, and the close completes, StateClosed
// reported included, on the client's goroutine that ends last, when the
// callback has returned. No goroutine is started to wait for it.
//
// Close waits for the application's callbacks at most Config.DrainTimeout
// ([iec60870.DefaultDrainTimeout] when unset): past it, it returns an
// [iec60870.ShutdownError] that counts those still running, which
// [Client.Abandoned] and [Client.AbandonedTotal] report, and the close
// completes when they have returned.
func (c *Client) Close() error {
	if c.closer.Inside() {
		return c.closer.Close()
	}
	return c.closer.Bounded(c.Shutdown)
}

// Abandoned returns how many of the application's callbacks a Close or
// Shutdown that stopped waiting for them (Config.DrainTimeout, or its
// context) left running and are still running; zero once the close has
// completed. A call of the Logger still running when the close completed
// counts too, until it returns: no close waits for it.
func (c *Client) Abandoned() int { return c.running.Abandoned() }

// AbandonedTotal returns how many of the application's callbacks were
// running when a Close or Shutdown first stopped waiting for them, and how
// many calls of the Logger were running when the close completed.
func (c *Client) AbandonedTotal() uint64 { return c.running.AbandonedTotal() }

// DroppedObservations returns how many entries for Config.Logger the
// client dropped, its link's included: the Logger runs on a goroutine of
// its own, never on a goroutine of the protocol, and its queue holds 1024
// entries.
func (c *Client) DroppedObservations() uint64 { return c.log.Dropped() + c.pri.DroppedLogEntries() }

// DroppedSecurityLogEntries returns how many security entries for the
// Logger the client dropped, a cumulative total apart from
// DroppedObservations. The client writes none at present: the refusals of
// its controlled station reach it as negative confirmations. Security
// entries have a queue of their own, with its own goroutine, that holds
// 256 entries.
func (c *Client) DroppedSecurityLogEntries() uint64 { return c.log.DroppedSecurity() }

// FlushObservations returns nil once every entry for Config.Logger that the
// client queued before the call, its link's included, has been written or
// dropped and counted (DroppedObservations), or ctx.Err() when ctx ends
// first. It also works after Close, which does not wait for the entries
// still queued. While it waits it holds no lock of the client and stops
// nothing: the protocol goes on. A Logger call that does not return is
// waited for only until ctx ends; one still running when the close
// completed is counted in Abandoned and AbandonedTotal. Called from the
// Logger, it returns [iec60870.ErrFlushFromObserver] at once. No goroutine
// of this module calls it.
func (c *Client) FlushObservations(ctx context.Context) error { return c.running.FlushLanes(ctx) }

// Shutdown closes the client as [Client.Close] does, but waits for the
// application's callbacks (those of Config, the link's OnFrame and
// OnDiscard included) and for the transport's Close only until ctx ends or
// Config.DrainTimeout passes; the transport's Close is not counted.
// It returns what Close returns, or, when either comes first, an
// [iec60870.ShutdownError] that counts the
// callbacks still running and wraps ctx's error (also logged at Warn): the
// close goes on as Close would and completes when those callbacks have
// returned. Called from a callback it returns at once, as Close does.
func (c *Client) Shutdown(ctx context.Context) error {
	return c.running.Shutdown(ctx, c.log, c.closer.Shutdown(c.Close))
}

// own reports whether the caller runs on the goroutine of the Handler or
// of the link loop, which calls OnState, in a callback of the link, or the
// end of the close.
func (c *Client) own() bool {
	id := callback.Goroutine()
	return id == c.handlerID.Load() || id == c.runID.Load() || c.running.Inside() || c.tail.Finishing()
}

// stopParts stops the client's parts without waiting for them, for the
// first close.
func (c *Client) stopParts() error {
	c.cancel()
	return c.pri.Shutdown()
}

// finish completes the close on the client's goroutine that ends last.
func (c *Client) finish() { c.setState(iec103.StateClosed, nil) }

// stop ends the client after a callback did not return normally: Err
// reports err from now on, unless the client was closing already.
func (c *Client) stop(err error) {
	c.failMu.Lock()
	if c.failed == nil && c.ctx.Err() == nil {
		c.failed = fmt.Errorf("%w: %w", iec103.ErrClosed, err)
	}
	c.failMu.Unlock()
	c.closer.Begin()
}

// inHandler returns [iec103.ErrClosed] after Close, and
// [iec103.ErrInHandler] for a request on the goroutine of the Handler or
// of the link loop, whose answer cannot arrive.
func (c *Client) inHandler() error {
	if c.ctx.Err() != nil {
		return iec103.ErrClosed
	}
	if c.own() {
		return iec103.ErrInHandler
	}
	return nil
}

// closed maps err to [iec103.ErrClosed] once the client is closing.
func (c *Client) closed(err error) error {
	if c.ctx.Err() != nil {
		return iec103.ErrClosed
	}
	return err
}

// limit returns an error wrapping [iec103.ErrResultLimit] when a request
// that collected n ASDUs may not collect one more.
func (c *Client) limit(n int, what string) error {
	if c.cfg.MaxResult > 0 && n >= c.cfg.MaxResult {
		return fmt.Errorf("%w: more than %d ASDUs answer the %s", iec103.ErrResultLimit, c.cfg.MaxResult, what)
	}
	return nil
}

func (c *Client) setState(s iec103.State, err error) {
	var ended []Ended
	defer func() { c.report(ended) }()
	c.mu.Lock()
	if c.state == s || c.state == iec103.StateClosed {
		c.mu.Unlock()
		return
	}
	prev := c.state
	c.state = s
	up := c.upCh
	if s == iec103.StateUp {
		c.downCh = make(chan struct{})
	} else {
		c.upTold = false
		select {
		case <-c.upCh:
			c.upCh = make(chan struct{})
		default:
		}
		if prev == iec103.StateUp {
			close(c.downCh)
		}
		if s == iec103.StateClosed {
			ended = c.releaseHeld(func(*waiter) bool { return true }, func(*waiter) error { return iec103.ErrClosed })
		}
		select {
		case c.kick <- struct{}{}:
		default:
		}
	}
	c.mu.Unlock()
	c.log.Info("link state", "state", s.String(), "error", err)
	if f := c.cfg.OnState; f != nil {
		if cerr := c.running.Call(c.log, "OnState", func() { f(s, err) }); cerr != nil {
			c.stop(cerr)
			return
		}
	}
	if s == iec103.StateUp {
		// WaitUp returns only now, after OnState(StateUp) returned, and
		// only if the link is still in this up period.
		c.mu.Lock()
		if c.state == iec103.StateUp && c.upCh == up && !c.upTold {
			c.upTold = true
			close(up)
		}
		c.mu.Unlock()
	}
}

func (c *Client) next() uint8 {
	c.mu.Lock()
	defer c.mu.Unlock()
	// An RII or scan number an ended request still waits for is skipped:
	// its late answer must not be taken for the new request's.
	for range 256 {
		c.counter++
		if !c.idHeld(c.counter) {
			break
		}
	}
	return c.counter
}

func (c *Client) idHeld(id uint8) bool {
	for w := range c.waiters {
		if w.held && w.id == int(id) {
			return true
		}
	}
	return false
}

// receive decodes user data from the protection equipment and routes it.
func (c *Client) receive(data []byte) {
	a, err := iec103.DecodeIn(data, c.cfg.Location)
	if err != nil {
		c.log.Warn("undecodable ASDU dropped", "error", err)
		return
	}
	c.mu.Lock()
	if a.Type == iec103.TypeIdentification {
		c.ident = a
		if c.idents == nil {
			c.idents = make(map[iec103.Cause]*iec103.ASDU)
		}
		c.idents[a.Cause] = a
	}
	var ended []Ended
	for w := range c.waiters {
		if !w.match(a) {
			continue
		}
		if w.held {
			if e, done := c.stale(w, a); done {
				ended = append(ended, e)
			}
			continue
		}
		select {
		case w.ch <- a:
		default:
			w.overflow = true
		}
	}
	c.mu.Unlock()
	select {
	case c.handled <- delivery{a: a}:
	case <-c.ctx.Done():
	}
	c.report(ended)
}

// stale takes a, an answer of the ended request of w, and reports whether
// it completes it: w is then released. c.mu is held.
func (c *Client) stale(w *waiter, a *iec103.ASDU) (Ended, bool) {
	c.staleDropped.Add(1)
	if !w.ends(a) {
		return Ended{}, false
	}
	c.release(w)
	return Ended{Request: w.req, Late: a}, true
}

// report hands what became of ended requests to OnEnded, through the
// Handler's queue.
func (c *Client) report(ended []Ended) {
	if c.cfg.OnEnded == nil {
		return
	}
	for i := range ended {
		select {
		case c.handled <- delivery{ended: &ended[i]}:
		case <-c.ctx.Done():
			return
		}
	}
}

// releaseHeld releases the ended requests sel selects, for the reason why
// returns. c.mu is held.
func (c *Client) releaseHeld(sel func(*waiter) bool, why func(*waiter) error) []Ended {
	var ended []Ended
	for w := range c.waiters {
		if w.held && sel(w) {
			c.release(w)
			ended = append(ended, Ended{Request: w.req, Err: why(w)})
		}
	}
	return ended
}

// release unregisters w, a held request. c.mu is held.
func (c *Client) release(w *waiter) {
	delete(c.waiters, w)
	close(w.gone)
}

// heldGone returns a channel that is closed once no ended request of key
// is held any more. c.mu is not held.
func (c *Client) heldGone(key string) <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	for w := range c.waiters {
		if w.held && w.key == key {
			return w.gone
		}
	}
	done := make(chan struct{})
	close(done)
	return done
}

// expire releases the ended requests whose answer is overdue (see
// Config.AbandonTimeout). The link loop calls it.
func (c *Client) expire() {
	now := time.Now()
	c.mu.Lock()
	ended := c.releaseHeld(func(w *waiter) bool { return !now.Before(w.deadline) }, func(w *waiter) error {
		return fmt.Errorf("%w: %s, after %v", iec103.ErrAnswerOverdue, w.req.Type, c.cfg.AbandonTimeout)
	})
	c.mu.Unlock()
	for _, e := range ended {
		c.staleTimeouts.Add(1)
		c.log.Warn("answer of an ended request overdue", "type", e.Request.Type, "error", e.Err)
	}
	c.report(ended)
}

func (c *Client) deliver() {
	c.guarded("handler", c.deliverLoop)
}

// guarded runs loop, the body of one of the client's goroutines. A callback
// that ends that goroutine (runtime.Goexit) would leave the client without
// it: the client is stopped instead, and Err reports
// [iec103.ErrCallbackExited].
func (c *Client) guarded(goroutine string, loop func()) {
	normal := false
	defer func() {
		if !normal {
			c.log.Error("callback ended its goroutine", "goroutine", goroutine)
			c.stop(iec103.ErrCallbackExited)
		}
	}()
	loop()
	normal = true
}

func (c *Client) deliverLoop() {
	c.handlerID.Store(callback.Goroutine())
	for {
		select {
		case d := <-c.handled:
			// Not after Close from the Handler, which may have come first.
			if c.ctx.Err() != nil {
				continue
			}
			var err error
			switch h, f := c.cfg.Handler, c.cfg.OnEnded; {
			case d.a != nil && h != nil:
				err = c.running.Call(c.log, "Handler", func() { h(d.a) })
			case d.ended != nil && f != nil:
				err = c.running.Call(c.log, "OnEnded", func() { f(*d.ended) })
			}
			if err != nil {
				c.stop(err)
				return
			}
		case <-c.ctx.Done():
			return
		}
	}
}

// Send transmits a control-direction ASDU with send/confirm and returns
// when the link layer confirmed it, or at the deadline of ctx: the link
// layer then still finishes the exchange, repeating the frame until it is
// answered or Link.Retries ran out. Answers reach the Handler.
func (c *Client) Send(ctx context.Context, a *iec103.ASDU) error {
	raw, err := a.AppendIn(nil, c.cfg.Location)
	if err != nil {
		return err
	}
	return c.send(ctx, raw)
}

// Broadcast transmits a control-direction ASDU with send/no reply to link
// address 255 (clause 6.2.3), between two exchanges of the link, also
// while the equipment sets DFC (clause 6.3). Nothing is confirmed. It
// returns [iec103.ErrLinkDown] when the link goes down before the link
// loop took it.
func (c *Client) Broadcast(a *iec103.ASDU) error {
	raw, err := a.AppendIn(nil, c.cfg.Location)
	if err != nil {
		return err
	}
	return c.broadcast(sendReq{data: raw})
}

// up returns the channel closed when the link goes down, or ErrLinkDown
// (ErrClosed) when it is not up. On the client's own goroutines it
// returns ErrInHandler.
func (c *Client) up() (<-chan struct{}, error) {
	if err := c.inHandler(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch c.state {
	case iec103.StateUp:
		return c.downCh, nil
	case iec103.StateClosed:
		return nil, iec103.ErrClosed
	case iec103.StateDown:
	}
	return nil, iec103.ErrLinkDown
}

func (c *Client) broadcast(r sendReq) error {
	down, err := c.up()
	if err != nil {
		return err
	}
	r.done = make(chan error, 1)
	// The link loop takes broadcasts only while the link is up: one that
	// goes down before it took this one ends the call, which has no
	// context to bound it.
	select {
	case c.bcasts <- r:
	case <-down:
		return c.closed(iec103.ErrLinkDown)
	case <-c.ctx.Done():
		return iec103.ErrClosed
	}
	select {
	case err := <-r.done:
		if err != nil {
			return c.closed(err)
		}
		return nil
	case <-c.ctx.Done():
		return iec103.ErrClosed
	}
}

// notSent wraps the error of a request the link loop did not take (its
// context ended first, or the link was down or went down): it was not
// sent. Its message is that of the error.
type notSent struct{ err error }

func (e notSent) Error() string { return e.err.Error() }
func (e notSent) Unwrap() error { return e.err }

func (c *Client) send(ctx context.Context, raw []byte) error {
	return c.submit(ctx, sendReq{data: raw})
}

// submit hands r to the link loop and waits for the confirmation.
func (c *Client) submit(ctx context.Context, r sendReq) error {
	down, err := c.up()
	if err != nil {
		return notSent{err}
	}
	r.done = make(chan error, 1)
	select {
	case c.sends <- r:
	case <-down:
		return notSent{c.closed(iec103.ErrLinkDown)}
	case <-ctx.Done():
		return notSent{ctx.Err()}
	case <-c.ctx.Done():
		return iec103.ErrClosed
	}
	// The link loop finishes the exchange it started (a primary repeats a
	// message until it is answered or Link.Retries ran out), but the
	// request ends at its deadline.
	select {
	case err := <-r.done:
		if err != nil {
			return c.closed(err)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-c.ctx.Done():
		return iec103.ErrClosed
	}
}

// transmit sends r with send/confirm, or with send/no reply to the
// broadcast address when broadcast is set, encoding a stamped ASDU just
// before.
func (c *Client) transmit(r sendReq, broadcast bool) (link.Status, error) {
	if r.stamp != nil {
		r.data = r.stamp()
	}
	if broadcast {
		err := c.pri.SendNoReply(BroadcastAddr, r.data)
		r.done <- err
		return link.Status{}, err
	}
	st, err := c.pri.SendConfirm(c.ctx, uint16(c.cfg.LinkAddr), r.data)
	r.done <- err
	return st, err
}

func (c *Client) linkFailed(err error) {
	if errors.Is(err, link.ErrTimeout) || errors.Is(err, link.ErrClosed) {
		c.setState(iec103.StateDown, err)
	}
}

// sleep waits for d, or less when the link goes down; it reports false
// when the client is closed.
func (c *Client) sleep(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-c.kick:
		return true
	case <-c.ctx.Done():
		return false
	}
}

// initLink runs the link part of clause 7.4.1: request status of link,
// then reset CU or reset FCB.
func (c *Client) initLink() (link.Status, error) {
	addr := uint16(c.cfg.LinkAddr)
	if _, err := c.pri.RequestStatus(c.ctx, addr); err != nil {
		return link.Status{}, err
	}
	if c.cfg.ResetFCB {
		return c.pri.ResetFCB(c.ctx, addr)
	}
	return c.pri.ResetLink(c.ctx, addr)
}

func (c *Client) run() {
	c.guarded("link loop", c.runLoop)
}

func (c *Client) runLoop() {
	c.runID.Store(callback.Goroutine())
	addr := uint16(c.cfg.LinkAddr)
	var acd, dfc bool
	for c.ctx.Err() == nil {
		c.expire()
		if c.State() != iec103.StateUp {
			st, err := c.initLink()
			if err != nil {
				c.log.Debug("link init failed", "error", err)
				select {
				case <-c.pri.Done():
					return // the transport failed: nothing to initialize
				default:
				}
				if !c.sleep(c.cfg.RetryInterval) {
					return
				}
				continue
			}
			acd, dfc = st.ACD, st.DFC
			c.setState(iec103.StateUp, nil)
			c.tail.Go(c.afterInit)
		}
		// Broadcasts go out whatever DFC says (clause 6.3).
		select {
		case r := <-c.bcasts:
			_, _ = c.transmit(r, true)
			continue
		default:
		}
		// User data first, unless the equipment holds it back with DFC
		// (clause 6.3): it stays queued until DFC clears.
		if !dfc {
			select {
			case r := <-c.sends:
				st, err := c.transmit(r, false)
				if err != nil {
					c.linkFailed(err)
					continue
				}
				acd, dfc = st.ACD, st.DFC
				continue
			default:
			}
		}
		class := link.Class2
		if acd {
			class = link.Class1
		}
		data, st, err := c.pri.RequestData(c.ctx, addr, class)
		if err != nil {
			c.linkFailed(err)
			// A station that answers every poll with an error (function
			// 14 or 15, say) is polled at the poll interval, not as fast
			// as it answers.
			if !c.sleep(c.cfg.PollInterval) {
				return
			}
			continue
		}
		acd, dfc = st.ACD, st.DFC
		if data != nil {
			c.receive(data)
			continue
		}
		if acd {
			continue
		}
		sends := c.sends
		if dfc {
			sends = nil
		}
		t := time.NewTimer(c.cfg.PollInterval)
		select {
		case r := <-c.bcasts:
			t.Stop()
			_, _ = c.transmit(r, true)
		case r := <-sends:
			t.Stop()
			st, err := c.transmit(r, false)
			if err != nil {
				c.linkFailed(err)
				continue
			}
			acd, dfc = st.ACD, st.DFC
		case <-t.C:
		case <-c.ctx.Done():
			t.Stop()
			return
		}
	}
}

// afterInit runs the application part of clause 7.4.1: time
// synchronization and general interrogation.
func (c *Client) afterInit() {
	c.guarded("initialization", c.initApplication)
}

func (c *Client) initApplication() {
	if !c.cfg.NoInitTimeSync {
		if err := c.afterHeld(keyTimeSync, func() error {
			_, err := c.ClockSync(c.ctx, time.Now())
			return err
		}); err != nil {
			c.log.Warn("time synchronization after initialization failed", "error", err)
		}
	}
	if !c.cfg.NoInitGI {
		if err := c.afterHeld(keyGI, func() error {
			_, err := c.Interrogate(c.ctx)
			return err
		}); err != nil {
			c.log.Warn("general interrogation after initialization failed", "error", err)
		}
	}
}

// afterHeld runs f, and once more when an ended request of key held it
// back ([iec103.ErrPending]: from before the link went down, say) after
// that request was released, unless the client closes first.
func (c *Client) afterHeld(key string, f func() error) error {
	err := f()
	if !errors.Is(err, iec103.ErrPending) {
		return err
	}
	select {
	case <-c.heldGone(key):
	case <-c.ctx.Done():
	}
	if c.ctx.Err() != nil {
		return err
	}
	return f()
}

// waiter collects the ASDUs a request is waiting for.
type waiter struct {
	match    func(*iec103.ASDU) bool
	ch       chan *iec103.ASDU
	down     <-chan struct{}
	overflow bool

	// key names the requests whose answers cannot be told apart from
	// this one's: one of them at a time. Empty when the answers carry
	// the request's RII or scan number.
	key string
	// req is the request, id its RII or scan number (-1: none), and ends
	// reports whether an ASDU that match selects completes it. Set before
	// the request is sent.
	req  *iec103.ASDU
	id   int
	ends func(*iec103.ASDU) bool
	// held is set when the request ended before its answer (see settle):
	// the waiter then takes that answer, until deadline.
	held     bool
	deadline time.Time
	gone     chan struct{} // closed when a held request is released
}

// turn waits for the turn of a request whose answer cannot be told from
// that of another of its kind (sem holds the one in progress) and returns
// the function that ends it.
func (c *Client) turn(ctx context.Context, sem chan struct{}) (func(), error) {
	if err := c.inHandler(); err != nil {
		return nil, err
	}
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.ctx.Done():
		return nil, iec103.ErrClosed
	}
}

// The keys of the requests initApplication sends (see watch).
const (
	keyGI       = "general interrogation"
	keyTimeSync = "time synchronization"
)

// anyAnswer is the ends of a request that its first answer completes.
func anyAnswer(*iec103.ASDU) bool { return true }

// watch registers a waiter for the ASDUs match selects. A request of the
// same key returns ErrBusy while one is in progress, and ErrBusy and
// ErrPending while an ended one is held; so does every request while
// MaxAbandoned ended ones are.
func (c *Client) watch(key string, match func(*iec103.ASDU) bool) (*waiter, error) {
	if err := c.inHandler(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch c.state {
	case iec103.StateClosed:
		return nil, iec103.ErrClosed
	case iec103.StateDown:
		return nil, iec103.ErrLinkDown
	case iec103.StateUp:
	}
	held := 0
	for o := range c.waiters {
		if o.held {
			held++
		}
		switch {
		case key == "" || o.key != key:
		case o.held:
			return nil, fmt.Errorf("%w: %w: %s", iec103.ErrBusy, iec103.ErrPending, key)
		default:
			return nil, fmt.Errorf("%w: %s", iec103.ErrBusy, key)
		}
	}
	if held >= MaxAbandoned {
		return nil, fmt.Errorf("%w: %w: %d ended requests await their answers", iec103.ErrBusy, iec103.ErrPending, held)
	}
	w := &waiter{match: match, ch: make(chan *iec103.ASDU, 1024), down: c.downCh, key: key, id: -1, ends: anyAnswer}
	c.waiters[w] = struct{}{}
	return w, nil
}

// settle ends the watch of w after its request returned err, answered
// telling whether it took the answer that completes it. A request that
// was sent and ended before that answer is held: the answer may still
// come, also when the link went down and is initialized again, and is not
// to be taken for another request's. What answers it is dropped and
// counted, up to the ASDU w.ends recognises or Config.AbandonTimeout, and
// OnEnded is told which. A request that was not sent, or that ended
// because the client closed, is not held.
func (c *Client) settle(w *waiter, answered bool, err error) {
	if answered || err == nil || errors.As(err, new(notSent)) || errors.Is(err, iec103.ErrClosed) {
		c.unwatch(w)
		return
	}
	c.mu.Lock()
	if _, ok := c.waiters[w]; !ok || c.state == iec103.StateClosed {
		// Close released it, or is about to: no answer is taken any more.
		delete(c.waiters, w)
		c.mu.Unlock()
		return
	}
	w.held = true
	w.gone = make(chan struct{})
	w.deadline = time.Now().Add(c.cfg.AbandonTimeout)
	// What arrived for it and was not taken is its answer as well.
	var ended []Ended
	for len(w.ch) > 0 {
		if e, done := c.stale(w, <-w.ch); done {
			ended = append(ended, e)
			break
		}
	}
	c.mu.Unlock()
	c.report(ended)
}

// StaleDropped returns how many ASDUs answered requests that had ended
// before them (see Config.AbandonTimeout): they were not taken for the
// answer of another request, and reached the Handler.
func (c *Client) StaleDropped() uint64 { return c.staleDropped.Load() }

// StaleTimeouts returns how many requests that ended before their answer
// were released because the answer did not come within
// Config.AbandonTimeout.
func (c *Client) StaleTimeouts() uint64 { return c.staleTimeouts.Load() }

func (c *Client) unwatch(w *waiter) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.waiters, w)
}

// wait returns the next ASDU of w.
func (c *Client) wait(ctx context.Context, w *waiter) (*iec103.ASDU, error) {
	select {
	case a := <-w.ch:
		return a, nil
	default:
	}
	c.mu.Lock()
	over := w.overflow
	c.mu.Unlock()
	if over {
		return nil, iec103.ErrOverflow
	}
	select {
	case a := <-w.ch:
		return a, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-w.down:
		return nil, c.closed(iec103.ErrLinkDown)
	case <-c.ctx.Done():
		return nil, iec103.ErrClosed
	}
}

// bound applies the request timeout to a context without deadline.
func (c *Client) bound(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, c.cfg.RequestTimeout)
}

// request registers a waiter for a (see watch), sends a and returns the
// waiter. id is a's RII or scan number, -1 for none; ends, when not nil,
// recognises the answer that completes a (nil: the first answer). The
// caller settles the waiter. When sending fails, request settles it
// itself: a send that ended with ctx may still go out.
func (c *Client) request(ctx context.Context, a *iec103.ASDU, key string, id int, match, ends func(*iec103.ASDU) bool) (*waiter, error) {
	raw, err := a.AppendIn(nil, c.cfg.Location)
	if err != nil {
		return nil, err
	}
	w, err := c.watch(key, match)
	if err != nil {
		return nil, err
	}
	w.req, w.id = a, id
	if ends != nil {
		w.ends = ends
	}
	if err := c.send(ctx, raw); err != nil {
		c.settle(w, false, err)
		return nil, err
	}
	return w, nil
}

func lock(m *sync.Mutex) error {
	if !m.TryLock() {
		return iec103.ErrBusy
	}
	return nil
}

// Interrogate runs a general interrogation (clause 7.4.3): ASDU 7 with a
// new scan number, then collects the answers with cause 9 until the
// termination (ASDU 8) with the same scan number. Time-tagged messages
// whose SIN is not the scan number are left out: clause 7.4.3 has the
// control system discard GI answers of an earlier cycle. Generic data
// (ASDU 10, the general interrogation of generic data) is not part of it.
// An answer of more ASDUs than Config.MaxResult ends it with the answers
// so far and an error wrapping [iec103.ErrResultLimit].
func (c *Client) Interrogate(ctx context.Context) (_ []*iec103.ASDU, err error) {
	if err := lock(&c.giMu); err != nil {
		return nil, err
	}
	defer c.giMu.Unlock()
	ctx, cancel := c.bound(ctx)
	defer cancel()
	scn := c.next()
	w, err := c.request(ctx, iec103.New(iec103.CauseGI, c.ca, iec103.FunGlobal, iec103.InfGIEnd, iec103.GIInit{SCN: scn}), keyGI, int(scn),
		func(a *iec103.ASDU) bool {
			return a.CommonAddr == c.ca && (a.Type == iec103.TypeGITermination || a.Cause == iec103.CauseGI && a.Type != iec103.TypeGenericData && a.Type != iec103.TypeGenericIdent)
		}, func(a *iec103.ASDU) bool {
			b, ok := a.Body.(iec103.GITermination)
			return ok && b.SCN == scn
		})
	if err != nil {
		return nil, err
	}
	answered := false
	defer func() { c.settle(w, answered, err) }()
	var out []*iec103.ASDU
	for {
		a, err := c.wait(ctx, w)
		if err != nil {
			return out, fmt.Errorf("iec103: general interrogation: %w", err)
		}
		switch b := a.Body.(type) {
		case iec103.GITermination:
			if b.SCN == scn {
				answered = true
				return out, nil
			}
			continue
		case iec103.TimeTagged:
			if b.SIN != scn {
				continue
			}
		case iec103.RelTimeTagged:
			if b.SIN != scn {
				continue
			}
		}
		if err := c.limit(len(out), "general interrogation"); err != nil {
			return out, err
		}
		out = append(out, a)
	}
}

// syncReq returns the request of a time synchronization to common address
// ca for clock t: the ASDU 6 is encoded when it is transmitted, with t
// advanced by the time it waited for the link, so that it carries the
// time of its transmission (clause 7.4.2).
func (c *Client) syncReq(ca uint8, t time.Time) sendReq {
	offset := time.Until(t)
	return sendReq{stamp: func() []byte {
		a := iec103.New(iec103.CauseTimeSync, ca, iec103.FunGlobal, iec103.InfTimeSync, iec103.TimeSync{Time: cp.At(time.Now().Add(offset))})
		raw, _ := a.AppendIn(nil, c.cfg.Location) // a TimeSync always encodes
		return raw
	}}
}

// ClockSync synchronizes the clock of the protection equipment with an
// addressed ASDU 6 (send/confirm, clause 7.4.2) and returns the time of
// the ASDU 6 it answers with: the time of the command, corrected by the
// equipment for transmission and processing. The command carries t
// advanced by the time it waited for the link, the time of its
// transmission.
//
// The answer carries nothing that tells which synchronization it answers:
// one runs at a time, a concurrent call waits for its turn (within its
// context), and one called while an earlier one that ended before its
// answer still waits for it returns an error wrapping [iec103.ErrBusy]
// and [iec103.ErrPending] (see Config.AbandonTimeout).
func (c *Client) ClockSync(ctx context.Context, t time.Time) (_ cp.Timestamp, err error) {
	ctx, cancel := c.bound(ctx)
	defer cancel()
	done, err := c.turn(ctx, c.syncTurn)
	if err != nil {
		return cp.Timestamp{}, err
	}
	defer done()
	// The equipment answers with its own time: the answer cannot be told
	// from that of an earlier synchronization, so there is one at a time.
	w, err := c.watch(keyTimeSync, func(a *iec103.ASDU) bool {
		return a.CommonAddr == c.ca && a.Type == iec103.TypeTimeSync && a.Cause == iec103.CauseTimeSync
	})
	if err != nil {
		return cp.Timestamp{}, err
	}
	w.req = iec103.New(iec103.CauseTimeSync, c.ca, iec103.FunGlobal, iec103.InfTimeSync, iec103.TimeSync{Time: cp.At(t)})
	answered := false
	defer func() { c.settle(w, answered, err) }()
	if err := c.submit(ctx, c.syncReq(c.ca, t)); err != nil {
		return cp.Timestamp{}, err
	}
	a, err := c.wait(ctx, w)
	if err != nil {
		return cp.Timestamp{}, fmt.Errorf("iec103: time synchronization: %w", err)
	}
	answered = true
	return a.Body.(iec103.TimeSync).Time, nil
}

// BroadcastClockSync sends ASDU 6 with the global common address to link
// address 255 (send/no reply, clause 7.4.2), with t advanced by the time
// it waited for the link like [Client.ClockSync]. Equipment that answers a
// broadcast synchronization with ASDU 6 delivers it to the Handler.
func (c *Client) BroadcastClockSync(t time.Time) error {
	return c.broadcast(c.syncReq(iec103.CommonAddrGlobal, t))
}

// Command sends a general command (ASDU 20, clause 7.4.4) and waits for its
// acknowledgement: ASDU 1 with the same FUN and INF, cause 20 or 21 and the
// command's RII as SIN. A negative acknowledgement returns an error
// wrapping [iec103.ErrNegative]. The change of state the command causes
// follows with cause 12 and reaches the Handler. Clause 7.4.4 allows one
// command procedure at a time: a second concurrent call returns
// [iec103.ErrBusy]. A command that [iec103.CommandAllowed] refuses (DCO 0
// or 3, OFF where table 17 defines only ON, or an INF outside table 17
// with a compatible function type) returns [iec103.ErrInvalid].
func (c *Client) Command(ctx context.Context, fun iec103.FunctionType, inf iec103.InfoNumber, dco iec103.DPI) (err error) {
	if !iec103.CommandAllowed(fun, inf, dco) {
		return fmt.Errorf("%w: DCO %d for FUN %d INF %d (clause 7.2.6.4, table 17)", iec103.ErrInvalid, dco, fun, inf)
	}
	if err := lock(&c.cmdMu); err != nil {
		return err
	}
	defer c.cmdMu.Unlock()
	ctx, cancel := c.bound(ctx)
	defer cancel()
	rii := c.next()
	w, err := c.request(ctx, iec103.New(iec103.CauseGeneralCommand, c.ca, fun, inf, iec103.GeneralCommand{DCO: dco, RII: rii}), "", int(rii),
		func(a *iec103.ASDU) bool {
			tt, ok := a.Body.(iec103.TimeTagged)
			return ok && a.CommonAddr == c.ca && a.Fun == fun && a.Inf == inf && tt.SIN == rii &&
				(a.Cause == iec103.CauseCommandAck || a.Cause == iec103.CauseCommandNack)
		}, nil)
	if err != nil {
		return err
	}
	answered := false
	defer func() { c.settle(w, answered, err) }()
	a, err := c.wait(ctx, w)
	if err != nil {
		return fmt.Errorf("iec103: command FUN %d INF %d: %w", fun, inf, err)
	}
	answered = true
	if a.Cause == iec103.CauseCommandNack {
		return fmt.Errorf("%w: command FUN %d INF %d", iec103.ErrNegative, fun, inf)
	}
	return nil
}
