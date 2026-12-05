// SPDX-License-Identifier: MIT

// Package client is the controlling station of IEC 60870-5-101: it brings
// up the link, polls the controlled station (unbalanced transmission) or
// exchanges messages with it (balanced transmission), runs requests
// (interrogation, counter interrogation, read, commands, clock
// synchronization, test, reset process, delay acquisition) and delivers
// monitor-direction ASDUs to a handler.
//
// The link is initialized in the background and re-initialized when the
// controlled station stops answering, or answers only with frames that
// cannot answer the message until the last time-out (link.ErrUnexpected
// wrapping link.ErrTimeout); [Client.WaitUp] waits for it and returns only
// after Config.OnState for the change to StateUp has returned. Requests
// fail with [iec101.ErrLinkDown] while the link is down, and return at
// their context deadline even while the link layer is still repeating
// their user data. After a failed poll the client waits PollInterval
// before it polls again.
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
	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec101"
	"github.com/otfabric/go-iec60870-5/internal/callback"
	"github.com/otfabric/go-iec60870-5/internal/lifecycle"
	"github.com/otfabric/go-iec60870-5/internal/linklane"
	"github.com/otfabric/go-iec60870-5/internal/logx"
	"github.com/otfabric/go-iec60870-5/link"
	"github.com/otfabric/go-iec60870-5/telecontrol"
)

// Defaults of [Config].
const (
	DefaultPollInterval   = 100 * time.Millisecond
	DefaultRequestTimeout = 10 * time.Second
	DefaultRetryInterval  = 2 * time.Second
	DefaultTestInterval   = 10 * time.Second
	// DefaultMaxResult is the default of Config.MaxResult: an
	// interrogation of 65536 ASDUs, each of one or more objects, is far
	// beyond what a controlled station holds.
	DefaultMaxResult = 65536
)

// Config configures a client.
type Config struct {
	iec101.Params

	// LinkAddr is the link address of the controlled station. In balanced
	// mode it is the address carried by this station's primary messages.
	LinkAddr uint16
	// OwnAddr is this station's link address in balanced mode.
	OwnAddr uint16

	// PollInterval is the pause between class 2 polls when the controlled
	// station has nothing to send (unbalanced). Zero means
	// [DefaultPollInterval].
	PollInterval time.Duration
	// RequestTimeout bounds every request whose context has no earlier
	// deadline. Zero means [DefaultRequestTimeout].
	RequestTimeout time.Duration
	// RetryInterval is the pause before the link is initialized again
	// after a failure. Zero means [DefaultRetryInterval].
	RetryInterval time.Duration
	// TestInterval is how often an idle balanced link is tested with the
	// test function for link. Zero means [DefaultTestInterval]; negative
	// disables the test.
	TestInterval time.Duration
	// MaxResult bounds the ASDUs one interrogation or counter
	// interrogation collects: the request that would collect more ends
	// with an error wrapping [telecontrol.ErrResultLimit], with the ASDUs
	// so far, instead of growing until its deadline. Zero means
	// [DefaultMaxResult]; negative means no bound, as before v0.6.0.
	MaxResult int
	// AbandonTimeout bounds how long a request that ended without its
	// answer (at its deadline, say) stays registered for that answer, so
	// that a later request does not take it; meanwhile a new request the
	// answer could be taken for returns an error wrapping
	// [telecontrol.ErrBusy] and [telecontrol.ErrPending]. The answer
	// itself and Close release it earlier; the loss of the link does not:
	// the station may still answer once the link is initialized again, and
	// so may it answer a request that was sent and failed because the link
	// went down, which is held the same way. Zero or negative means
	// RequestTimeout.
	//
	// When it passes the request is released and the link stays up: an
	// answer that arrives later than RequestTimeout and AbandonTimeout
	// together can still be taken by a later request it is a mirror of
	// (telecontrol.Mirrored limits which: a confirmation of ON is not
	// taken for OFF, nor one of a select for an execute, but one of a set
	// point is taken for a set point of another value). Set
	// AbandonTimeout above the longest time the station takes to answer;
	// OnEnded tells of every request released without its answer.
	AbandonTimeout time.Duration
	// OnEnded, when set, is told of every request that returned without
	// its answer (at its deadline, say), once it is released: its answer
	// arrived late (the answer is also given to the Handler), or it did
	// not and the outcome is unknown, released by AbandonTimeout or Close
	// ([telecontrol.Ended]). It matters for commands:
	// after an unknown outcome, read the state of the process before
	// acting on it.
	//
	// It runs on the Handler's goroutine, one call at a time, between the
	// Handler's calls and not in order with them, and is subject to what
	// the Handler is: it must not wait for the station, a request method
	// called from it returns [iec101.ErrInHandler], it may call Close, and
	// one that does not return normally closes the client. What is
	// released by Close is told before OnState reports StateClosed.
	OnEnded func(e telecontrol.Ended)

	// Handler receives every monitor-direction ASDU that is not a mirror of
	// a waiting request: spontaneous and cyclic data, the data that answers
	// an interrogation or read (also returned by those calls), and the
	// answers to requests that ended before them (StaleDropped). It runs on a
	// goroutine of its own, in order, and the ASDUs wait for it in a queue
	// of 256 (in balanced transmission the link refuses user data, DFC
	// set, while more than half of them wait; user data without reply
	// that finds the queue full is lost and counted, NoReplyDropped).
	//
	// The Handler must not wait for the station: while it runs nothing
	// empties the queue, and the answers a request waits for go through
	// it. A request method that waits for an answer (Interrogate,
	// CounterInterrogate, Read, Command, Deactivate, ClockSync,
	// TestCommand, ResetProcess, MeasureDelay) called from the Handler
	// returns [iec101.ErrInHandler] at once. Send and SetDelay wait only
	// for the link layer. In unbalanced transmission that is the poller,
	// which waits for room in the queue, so called from the Handler they
	// too return [iec101.ErrInHandler] at once; in balanced transmission
	// the supervisor sends them, and they are still best made from
	// another goroutine. The Handler may call Close, which then does not
	// wait for the Handler's goroutine: it returns at once, the Handler is
	// not called again, and the client completes the close when the
	// Handler has returned. A Handler that does not return normally is
	// logged with its stack and closes the client; Err reports it.
	Handler func(a *asdu.ASDU)
	// OnState is called with each change of the link state, from the
	// goroutine that changed it: one of the client's own goroutines, or
	// Close. The calls come one at a time and in the order of the changes,
	// StateClosed last: Close waits for the client's goroutines, a call in
	// progress included, before it reports StateClosed. WaitUp returns
	// only after OnState for the change to StateUp has returned, so what
	// the callback sets up is in place when WaitUp returns. State reports
	// a change before OnState for it is called.
	// Called on one of the client's goroutines, OnState cannot have a
	// request answered: the request methods, Send and SetDelay return
	// [iec101.ErrInHandler]; start them in a new goroutine. It may call
	// Close, as the Handler may. An OnState that does not return normally
	// is logged and closes the client, as for the Handler.
	OnState func(s iec101.State, err error)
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

// Client is a controlling station.
//
// The errors of a request (Send and the request methods): one that wraps
// [telecontrol.ErrNotSent] reports a request that was not transmitted,
// which can be made again. Every other error may come after the station
// took the request's frame: a refusal by the station's link layer
// ([link.ErrNack], [link.ErrNotFunctioning], [link.ErrNotImplemented])
// may answer an earlier message, and a confirmation that did not come may
// still come. Do not repeat such a request: it is held until its answer,
// Config.AbandonTimeout or Close (a request of the same kind meanwhile
// returns [telecontrol.ErrBusy] and [telecontrol.ErrPending]), and its
// outcome comes through the Handler and Config.OnEnded.
type Client struct {
	// running counts the callbacks in progress, for Shutdown.
	running callback.Running
	cfg     Config
	req     telecontrol.Requester
	log     *logx.Logger

	pri *link.Primary  // unbalanced
	bal *link.Balanced // balanced

	sends   chan sendReq // user data for the poller or the supervisor
	handled chan *asdu.ASDU
	// ended holds the events for OnEnded, which deliver takes when
	// endedSig is signalled and finish takes at the close.
	endedMu  sync.Mutex
	ended    []telecontrol.Ended
	endedSig chan struct{}

	mu     sync.Mutex
	state  iec101.State
	upCh   chan struct{} // closed while the link is up and OnState was told
	upTold bool          // OnState(StateUp) returned for the current up period
	down   chan struct{} // closed when the current up period ends; nil while not up
	kick   chan struct{} // the link went down: re-initialize now

	ctx    context.Context
	cancel context.CancelFunc
	// tail completes the close on the last of the client's goroutines:
	// deliver, the poller or supervisor, and the link (until its
	// OnStopped).
	tail   *lifecycle.Tail
	closer lifecycle.Closer

	// handlerID and superID are the goroutines of deliver and of the
	// supervisor (poller), on which the callbacks run.
	handlerID, superID atomic.Uint64
	failMu             sync.Mutex
	failed             error // why a callback stopped the client
}

type sendReq struct {
	data []byte
	done chan error
}

// New starts a controlling station on rw. Close stops it and closes rw
// when it is an io.Closer; rw's Close must unblock its Read for Close to
// return.
func New(rw io.ReadWriter, cfg Config) (*Client, error) {
	p, err := cfg.Normalize()
	if err != nil {
		return nil, err
	}
	cfg.Params = p
	if cfg.LinkAddr > p.Link.FT12.MaxAddr() || cfg.OwnAddr > p.Link.FT12.MaxAddr() {
		return nil, fmt.Errorf("%w: link address does not fit %d octet(s)", iec101.ErrInvalidConfig, p.Link.FT12.AddrSize)
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = DefaultPollInterval
	}
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = DefaultRequestTimeout
	}
	if cfg.RetryInterval <= 0 {
		cfg.RetryInterval = DefaultRetryInterval
	}
	if cfg.TestInterval == 0 {
		cfg.TestInterval = DefaultTestInterval
	}
	switch {
	case cfg.MaxResult == 0:
		cfg.MaxResult = DefaultMaxResult
	case cfg.MaxResult < 0:
		cfg.MaxResult = 0 // no bound
	}
	c := &Client{
		cfg:      cfg,
		log:      logx.New(cfg.Logger, "iec101.client", "link", cfg.LinkAddr),
		sends:    make(chan sendReq),
		handled:  make(chan *asdu.ASDU, 256),
		upCh:     make(chan struct{}),
		kick:     make(chan struct{}, 1),
		endedSig: make(chan struct{}, 1),
	}
	c.req = telecontrol.Requester{Params: p.ASDU, Send: c.send, Timeout: cfg.RequestTimeout, MaxResult: cfg.MaxResult,
		AbandonTimeout: cfg.AbandonTimeout}
	if cfg.OnEnded != nil {
		c.req.OnEnded = c.queueEnded
	}
	c.ctx, c.cancel = context.WithCancel(context.Background())
	lc := p.Link
	if lc.Logger == nil {
		lc.Logger = cfg.Logger
	}
	c.tail = lifecycle.NewTail(c.finish)
	c.closer = lifecycle.Closer{Tail: c.tail, Stop: c.stopParts, Inside: c.own, Drain: c.cfg.DrainTimeout}
	c.closer.StopAside = c.running.Aside
	c.closer.Prepare = func() { c.cancel(); c.req.ReleaseAll(iec101.ErrClosed) }
	lc.OnFrame = callback.Counted(&c.running, lc.OnFrame)
	lc.OnDiscard = callback.Counted(&c.running, lc.OnDiscard)
	lc.OnStopped = c.linkStopped(callback.CountedFunc(&c.running, lc.OnStopped))
	c.tail.Hold() // the link's, released when it has stopped
	if p.Mode == iec101.ModeBalanced {
		c.bal, err = link.NewBalanced(rw, lc,
			link.BalancedConfig{Addr: cfg.OwnAddr, Remote: cfg.LinkAddr, DIR: true}, balancedUser{c})
		if err != nil {
			return nil, fmt.Errorf("%w: %w", iec101.ErrInvalidConfig, err)
		}
	} else {
		c.pri, err = link.NewPrimary(rw, lc)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", iec101.ErrInvalidConfig, err)
		}
	}
	c.running.Lanes(c.tail, slices.Concat(c.log.Lanes(), linklane.Of(c.pri), linklane.Of(c.bal))...)
	c.tail.Go(c.deliver)
	if c.bal != nil {
		c.tail.Go(c.runBalanced)
	} else {
		c.tail.Go(c.runUnbalanced)
	}
	return c, nil
}

// linkStopped returns the link's OnStopped: user, the application's, then
// the release of the link's hold on the tail.
func (c *Client) linkStopped(user func()) func() {
	return func() {
		defer c.tail.Release()
		if user != nil {
			user()
		}
	}
}

// Done is closed when the link station stops: after Close, or when the
// transport fails. Err tells which.
func (c *Client) Done() <-chan struct{} {
	if c.bal != nil {
		return c.bal.Done()
	}
	return c.pri.Done()
}

// Err returns the error that stopped the station: the transport's, or that
// of a callback that did not return normally (wrapping
// [iec101.ErrClosed]); nil while it runs or after Close.
func (c *Client) Err() error {
	c.failMu.Lock()
	failed := c.failed
	c.failMu.Unlock()
	if failed != nil {
		return failed
	}
	if c.bal != nil {
		return c.bal.Err()
	}
	return c.pri.Err()
}

// State returns the link state.
func (c *Client) State() iec101.State {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state
}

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
		case st == iec101.StateUp && told:
			return nil
		case st == iec101.StateClosed:
			return iec101.ErrClosed
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return fmt.Errorf("iec101: waiting for link: %w", ctx.Err())
		case <-c.ctx.Done():
			return iec101.ErrClosed
		case <-c.Done():
			// The transport failed: the link cannot come up again on it.
			if err := c.Err(); err != nil && c.ctx.Err() == nil {
				return fmt.Errorf("iec101: waiting for link: %w", err)
			}
			return iec101.ErrClosed
		}
	}
}

// Close stops the station and waits for its goroutines. Outstanding
// requests, and requests made afterwards, fail with [iec101.ErrClosed].
// Close is safe to call more than once and from several goroutines: the
// first call closes the transport and returns its error; later calls
// return nil.
//
// Called from a callback (Config.Handler, Config.OnState, the link's
// OnFrame, OnDiscard and OnStopped), Close cannot wait for that callback:
// it stops the client and returns nil at once, and the close completes,
// StateClosed reported included, on the client's goroutine that ends
// last, when the callback has returned. No goroutine is started to wait
// for it.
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
func (c *Client) DroppedObservations() uint64 { return c.log.Dropped() + linkDropped(c.pri, c.bal) }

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

// linkDropped is DroppedLogEntries of the link in use.
func linkDropped(pri *link.Primary, bal *link.Balanced) uint64 {
	if bal != nil {
		return bal.DroppedLogEntries()
	}
	return pri.DroppedLogEntries()
}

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

// stopParts stops the client's parts without waiting for them, for the
// first close. A request waiting for an answer learns at once that none
// will come.
func (c *Client) stopParts() error {
	c.cancel()
	c.req.ReleaseAll(iec101.ErrClosed)
	if c.bal != nil {
		return c.bal.Shutdown()
	}
	return c.pri.Shutdown()
}

// finish completes the close on the client's goroutine that ends last:
// OnEnded is told of what the close released, then OnState of the close.
func (c *Client) finish() {
	c.req.ReleaseAll(iec101.ErrClosed)
	c.tellEnded()
	c.setState(iec101.StateClosed, nil)
}

// queueEnded queues e for OnEnded; the Requester calls it without locks
// held.
func (c *Client) queueEnded(e telecontrol.Ended) {
	c.endedMu.Lock()
	c.ended = append(c.ended, e)
	c.endedMu.Unlock()
	select {
	case c.endedSig <- struct{}{}:
	default:
	}
}

// tellEnded tells OnEnded of the queued events, on the Handler's goroutine
// or at the end of the close. It reports false when a call did not return
// normally: the client is closing then.
func (c *Client) tellEnded() bool {
	c.endedMu.Lock()
	events := c.ended
	c.ended = nil
	c.endedMu.Unlock()
	for _, e := range events {
		if err := c.running.Call(c.log, "OnEnded", func() { c.cfg.OnEnded(e) }); err != nil {
			c.stop(err)
			return false
		}
	}
	return true
}

// own reports whether the caller runs on one of the client's goroutines
// (the Handler's or the supervisor's), in a callback of the link, or the
// end of the close.
func (c *Client) own() bool {
	id := callback.Goroutine()
	return id == c.handlerID.Load() || id == c.superID.Load() || c.running.Inside() || c.tail.Finishing()
}

// stop ends the client after a callback did not return normally: Err
// reports err from now on, unless the client was closing already.
func (c *Client) stop(err error) {
	c.failMu.Lock()
	if c.failed == nil && c.ctx.Err() == nil {
		c.failed = fmt.Errorf("%w: %w", iec101.ErrClosed, err)
	}
	c.failMu.Unlock()
	c.closer.Begin()
}

// inHandler returns [iec101.ErrInHandler] for a request made on one of the
// client's own goroutines.
func (c *Client) inHandler(what string) error {
	if c.own() {
		return fmt.Errorf("%w: %s", iec101.ErrInHandler, what)
	}
	return nil
}

// usable returns the error of a request that cannot be made now: one
// made on one of the client's own goroutines ([iec101.ErrInHandler]), or
// one made while the link is down ([iec101.ErrLinkDown]), also when an
// ended request it conflicts with is still held.
func (c *Client) usable(what string) error {
	if err := c.inHandler(what); err != nil {
		return err
	}
	if c.State() == iec101.StateDown {
		return telecontrol.NotSent(iec101.ErrLinkDown)
	}
	return nil
}

func (c *Client) setState(s iec101.State, err error) {
	c.mu.Lock()
	if c.state == s || c.state == iec101.StateClosed {
		c.mu.Unlock()
		return
	}
	switch {
	case s == iec101.StateUp:
		c.down = make(chan struct{})
	case c.down != nil:
		close(c.down) // requests waiting to be sent return ErrLinkDown
		c.down = nil
	}
	c.state = s
	up := c.upCh
	if s != iec101.StateUp {
		c.upTold = false
		select {
		case <-c.upCh:
			c.upCh = make(chan struct{})
		default:
		}
		select {
		case c.kick <- struct{}{}:
		default:
		}
	}
	c.mu.Unlock()
	if s == iec101.StateDown && c.ctx.Err() == nil {
		c.req.FailAll(fmt.Errorf("%w: %w", iec101.ErrLinkDown, err))
	}
	c.log.Info("link state", "state", s.String(), "error", err)
	if f := c.cfg.OnState; f != nil {
		if cerr := c.running.Call(c.log, "OnState", func() { f(s, err) }); cerr != nil {
			c.stop(cerr)
			return
		}
	}
	if s == iec101.StateUp {
		// WaitUp returns only now, after OnState(StateUp) returned, and
		// only if the link is still in this up period.
		c.mu.Lock()
		if c.state == iec101.StateUp && c.upCh == up && !c.upTold {
			c.upTold = true
			close(up)
		}
		c.mu.Unlock()
	}
}

// receive decodes user data from the controlled station and routes it:
// answers to the requests, then the rest to the Handler's queue. The
// poller (unbalanced) waits for room in that queue, and polls nothing
// meanwhile.
func (c *Client) receive(data []byte) {
	a := c.decode(data)
	if a == nil || c.req.Dispatch(a) {
		return
	}
	select {
	case c.handled <- a:
	case <-c.ctx.Done():
	}
}

// receiveBalanced is receive on the reader of a balanced link, which
// serves the answers of the requests too: it never waits for room in the
// Handler's queue. User data that finds it full is refused, NACK with
// DFC set for a message with confirmation, which the station sends again,
// and counted as lost for one without (NoReplyDropped).
func (c *Client) receiveBalanced(data []byte) bool {
	a := c.decode(data)
	if a == nil || c.req.Dispatch(a) {
		return true
	}
	select {
	case c.handled <- a:
		return true
	default:
		return false
	}
}

// decode decodes user data, or logs why it is dropped and returns nil.
func (c *Client) decode(data []byte) *asdu.ASDU {
	a, err := asdu.Decode(data, c.cfg.ASDU)
	if err != nil {
		c.log.Warn("undecodable ASDU dropped", "error", err)
		return nil
	}
	if c.cfg.Strict {
		if err := iec101.Validate(a, c.cfg.ASDU); err != nil {
			// IEC 60870-5-101:2003 7.2.3: the controlling station may log
			// such ASDUs; they do not affect the following messages.
			c.log.Warn("ASDU dropped by the IEC 60870-5-101 profile", "asdu", a.String(), "error", err)
			return nil
		}
	}
	return a
}

// StaleDropped returns how many ASDUs the station sent in answer to a
// request that had already ended without its answer (at its deadline,
// say) since the client started. No other request took them; they
// reached the Handler.
func (c *Client) StaleDropped() uint64 { return c.req.StaleDropped() }

// StaleTimeouts returns how many requests that ended without their answer
// were released since the client started because the answer did not
// arrive within Config.AbandonTimeout.
func (c *Client) StaleTimeouts() uint64 { return c.req.StaleTimeouts() }

// NoReplyDropped returns how many messages of user data without reply the
// station sent in balanced transmission (function 4) were lost since the
// client started, because the Handler's queue was full; 0 in unbalanced
// transmission.
func (c *Client) NoReplyDropped() uint64 {
	if c.bal == nil {
		return 0
	}
	return c.bal.NoReplyDropped()
}

func (c *Client) deliver() {
	c.guarded("handler", c.deliverLoop)
}

// guarded runs loop, the body of one of the client's goroutines. A callback
// that ends that goroutine (runtime.Goexit) would leave the client without
// it: the client is stopped instead, and Err reports
// [iec101.ErrCallbackExited].
func (c *Client) guarded(goroutine string, loop func()) {
	normal := false
	defer func() {
		if !normal {
			c.log.Error("callback ended its goroutine", "goroutine", goroutine)
			c.stop(iec101.ErrCallbackExited)
		}
	}()
	loop()
	normal = true
}

func (c *Client) deliverLoop() {
	c.handlerID.Store(callback.Goroutine())
	for {
		select {
		case a := <-c.handled:
			// Not after Close from a callback, which may have come first.
			if h := c.cfg.Handler; h != nil && c.ctx.Err() == nil {
				if err := c.running.Call(c.log, "Handler", func() { h(a) }); err != nil {
					c.stop(err)
					return
				}
			}
		case <-c.endedSig:
			if !c.tellEnded() {
				return
			}
		case <-c.ctx.Done():
			return
		}
	}
}

// send transmits a control-direction ASDU and returns when the link layer
// confirmed it. An error that wraps [telecontrol.ErrNotSent] reports a
// request that was not transmitted; any other may come after the frame
// reached the station, whose answer can still come (see sent).
func (c *Client) send(ctx context.Context, a *asdu.ASDU) error {
	if c.ctx.Err() != nil {
		return telecontrol.NotSent(iec101.ErrClosed)
	}
	switch id := callback.Goroutine(); {
	case id == c.superID.Load():
		// The supervisor is the goroutine that would send it.
		return telecontrol.NotSent(fmt.Errorf("%w: %s", iec101.ErrInHandler, a.Type))
	case c.pri != nil && id == c.handlerID.Load():
		// Unbalanced: the poller that would send it may be waiting for
		// room in the Handler's queue, which this Handler empties.
		return telecontrol.NotSent(fmt.Errorf("%w: %s", iec101.ErrInHandler, a.Type))
	}
	c.mu.Lock()
	down := c.down
	c.mu.Unlock()
	if down == nil {
		return telecontrol.NotSent(iec101.ErrLinkDown)
	}
	if c.cfg.Strict {
		if err := iec101.Validate(a, c.cfg.ASDU); err != nil {
			return telecontrol.NotSent(err)
		}
	}
	raw, err := a.Encode(c.cfg.ASDU)
	if err != nil {
		return telecontrol.NotSent(err)
	}
	if err := ctx.Err(); err != nil {
		return telecontrol.NotSent(err) // not handed over: never transmitted
	}
	r := sendReq{data: raw, done: make(chan error, 1)}
	// The poller or the supervisor takes user data only while the link is
	// up: a request still waiting for it when the link goes down was not
	// sent, and waits no longer.
	select {
	case c.sends <- r:
	case <-down:
		return telecontrol.NotSent(iec101.ErrLinkDown)
	case <-ctx.Done():
		return telecontrol.NotSent(ctx.Err())
	case <-c.ctx.Done():
		return telecontrol.NotSent(iec101.ErrClosed)
	}
	// The poller (unbalanced) or the supervisor (balanced) finishes the
	// exchange it started (a primary repeats a message until it is
	// answered or Config.Retries ran out; giving up half way would leave
	// the FCB in doubt), but the request ends at its deadline.
	select {
	case err := <-r.done:
		return c.sent(err)
	case <-ctx.Done():
		return ctx.Err()
	case <-c.ctx.Done():
		return iec101.ErrClosed
	}
}

// sent classifies the outcome of the link exchange of user data that the
// poller or the supervisor took: user data held back by data flow control
// was not sent ([telecontrol.ErrNotSent]); a frame that went out may have
// been taken, and its request is held. That includes a frame the station's
// link layer answered with a refusal (NACK, function 14 or 15): FT1.2
// responses carry no frame count bit or sequence number, so a refusal that
// comes after the write cannot be told apart from a late answer to an
// earlier message, and the station may have taken the frame and confirm it
// next.
func (c *Client) sent(err error) error {
	switch {
	case err == nil:
		return nil
	case c.ctx.Err() != nil:
		return iec101.ErrClosed // the link failed because of Close
	case errors.Is(err, link.ErrDataFlow), errors.Is(err, link.ErrNoData):
		return telecontrol.NotSent(err) // not sent
	case errors.Is(err, link.ErrTimeout), errors.Is(err, link.ErrClosed):
		// The frame went out, its confirmation did not come: the station
		// may have taken it and still answer.
		return fmt.Errorf("%w: %w", iec101.ErrLinkDown, err)
	}
	return err
}

// Send transmits a in the control direction without waiting for an
// application answer. It returns when the link layer confirmed it, or at
// the deadline of ctx: the client's own goroutine (the poller in
// unbalanced transmission, the supervisor in balanced) then still
// finishes the exchange, repeating the frame until it is answered or
// Link.Retries ran out. Answers reach the Handler.
//
// An error that does not wrap [telecontrol.ErrNotSent] may come after the
// station took the request: do not repeat it (see [Client]).
func (c *Client) Send(ctx context.Context, a *asdu.ASDU) error { return c.send(ctx, a) }

func (c *Client) linkFailed(err error) {
	if errors.Is(err, link.ErrTimeout) || errors.Is(err, link.ErrClosed) {
		c.setState(iec101.StateDown, err)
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

func (c *Client) runUnbalanced() {
	c.guarded("poller", c.pollUnbalanced)
}

func (c *Client) pollUnbalanced() {
	c.superID.Store(callback.Goroutine())
	addr := c.cfg.LinkAddr
	var acd, dfc bool
	for c.ctx.Err() == nil {
		if c.State() != iec101.StateUp {
			st, err := c.pri.Init(c.ctx, addr)
			if err != nil {
				c.log.Debug("link init failed", "error", err)
				select {
				case <-c.Done():
					return // the transport failed: nothing to initialize
				default:
				}
				if !c.sleep(c.cfg.RetryInterval) {
					return
				}
				continue
			}
			acd, dfc = st.ACD, st.DFC
			c.setState(iec101.StateUp, nil)
		}
		// User data first, unless the station asked to hold it back.
		if !dfc {
			select {
			case r := <-c.sends:
				st, err := c.pri.SendConfirm(c.ctx, addr, r.data)
				r.done <- err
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
		// Nothing to fetch: wait for the next poll or user data.
		t := time.NewTimer(c.cfg.PollInterval)
		select {
		case r := <-c.sends:
			t.Stop()
			if dfc {
				r.done <- link.ErrDataFlow
				continue
			}
			st, err := c.pri.SendConfirm(c.ctx, addr, r.data)
			r.done <- err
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

// runBalanced is the supervisor of a balanced link: it initializes the
// link, sends the user data of the requests and tests the link every
// TestInterval. Every primary exchange runs here, under the client's own
// context, so a request whose context ends does not abandon an exchange
// half way.
func (c *Client) runBalanced() {
	c.guarded("supervisor", c.superviseBalanced)
}

func (c *Client) superviseBalanced() {
	c.superID.Store(callback.Goroutine())
	var test *time.Timer
	var testC <-chan time.Time
	if c.cfg.TestInterval > 0 {
		test = time.NewTimer(c.cfg.TestInterval)
		defer test.Stop()
		testC = test.C
	}
	for c.ctx.Err() == nil {
		if c.State() != iec101.StateUp {
			if err := c.bal.Init(c.ctx); err != nil {
				c.log.Debug("link init failed", "error", err)
				select {
				case <-c.Done():
					return // the transport failed: nothing to initialize
				default:
				}
				if !c.sleep(c.cfg.RetryInterval) {
					return
				}
				continue
			}
			c.setState(iec101.StateUp, nil)
			if test != nil {
				test.Reset(c.cfg.TestInterval) // the first test one interval after the link came up
			}
		}
		select {
		case r := <-c.sends:
			err := c.bal.Send(c.ctx, r.data)
			r.done <- err
			if err != nil {
				c.linkFailed(err)
			}
		case <-testC:
			if err := c.bal.Test(c.ctx); err != nil {
				c.linkFailed(err)
			}
			test.Reset(c.cfg.TestInterval)
		case <-c.kick:
		case <-c.ctx.Done():
			return
		}
	}
}

type balancedUser struct{ c *Client }

func (u balancedUser) UserData(data []byte) bool { return u.c.receiveBalanced(data) }

func (u balancedUser) Reset(bool) {}

// Busy sets DFC, and refuses user data, while the handler queue is more
// than half full (IEC 60870-5-101:2003 figure 9, "secondary link busy").
func (u balancedUser) Busy() bool { return len(u.c.handled) > cap(u.c.handled)/2 }

// Interrogate runs an interrogation (C_IC_NA_1) with qualifier qoi
// ([asdu.QOIStation] or [asdu.QOIGroup]) and returns the data the station
// sent with the matching cause until the activation termination.
//
// More ASDUs than Config.MaxResult end it with an error wrapping
// [telecontrol.ErrResultLimit]. Called from the Handler or OnState it
// returns [iec101.ErrInHandler].
//
// An error that does not wrap [telecontrol.ErrNotSent] may come after the
// station took the request: do not repeat it (see [Client]).
func (c *Client) Interrogate(ctx context.Context, ca asdu.CommonAddr, qoi asdu.QOI) ([]*asdu.ASDU, error) {
	if err := c.usable("interrogation"); err != nil {
		return nil, err
	}
	return c.req.Interrogate(ctx, ca, qoi)
}

// CounterInterrogate runs a counter interrogation (C_CI_NA_1), bounded by
// Config.MaxResult as Interrogate is.
//
// An error that does not wrap [telecontrol.ErrNotSent] may come after the
// station took the request: do not repeat it (see [Client]).
func (c *Client) CounterInterrogate(ctx context.Context, ca asdu.CommonAddr, request, freeze uint8) ([]*asdu.ASDU, error) {
	if err := c.usable("counter interrogation"); err != nil {
		return nil, err
	}
	return c.req.CounterInterrogate(ctx, ca, request, freeze)
}

// Read reads one information object (C_RD_NA_1).
//
// An error that does not wrap [telecontrol.ErrNotSent] may come after the
// station took the request: do not repeat it (see [Client]).
func (c *Client) Read(ctx context.Context, ca asdu.CommonAddr, ioa asdu.IOA) (*asdu.ASDU, error) {
	if err := c.usable("read"); err != nil {
		return nil, err
	}
	return c.req.Read(ctx, ca, ioa)
}

// Parameter loads a parameter of measured value (P_ME_NA_1, P_ME_NB_1,
// P_ME_NC_1: a threshold, smoothing factor or limit of a measured value)
// or activates parameters (P_AC_NA_1), and waits for the activation
// confirmation. A refusal is a [*telecontrol.NegativeError].
//
// An error that does not wrap [telecontrol.ErrNotSent] may come after the
// station took the request: do not repeat it (see [Client]).
func (c *Client) Parameter(ctx context.Context, ca asdu.CommonAddr, obj asdu.InformationObject) error {
	if err := c.usable("parameter"); err != nil {
		return err
	}
	return c.req.Parameter(ctx, ca, obj)
}

// Command sends a process command and waits for its activation
// confirmation. For select-before-operate call it twice, first with the
// object's Select set. A refusal is a [*telecontrol.NegativeError].
//
// An error that does not wrap [telecontrol.ErrNotSent] may come after the
// station took the request: do not repeat it (see [Client]).
func (c *Client) Command(ctx context.Context, ca asdu.CommonAddr, obj asdu.InformationObject) error {
	if err := c.usable("command"); err != nil {
		return err
	}
	return c.req.Command(ctx, ca, obj, false)
}

// Deactivate cancels a selected command (cause deactivation).
//
// An error that does not wrap [telecontrol.ErrNotSent] may come after the
// station took the request: do not repeat it (see [Client]).
func (c *Client) Deactivate(ctx context.Context, ca asdu.CommonAddr, obj asdu.InformationObject) error {
	if err := c.usable("deactivation"); err != nil {
		return err
	}
	return c.req.Command(ctx, ca, obj, true)
}

// ClockSync synchronizes the station's clock (C_CS_NA_1).
//
// An error that does not wrap [telecontrol.ErrNotSent] may come after the
// station took the request: do not repeat it (see [Client]).
func (c *Client) ClockSync(ctx context.Context, ca asdu.CommonAddr, t time.Time) error {
	if err := c.usable("clock synchronization"); err != nil {
		return err
	}
	return c.req.ClockSync(ctx, ca, t)
}

// TestCommand sends C_TS_NA_1 with the fixed test bit pattern.
//
// An error that does not wrap [telecontrol.ErrNotSent] may come after the
// station took the request: do not repeat it (see [Client]).
func (c *Client) TestCommand(ctx context.Context, ca asdu.CommonAddr) error {
	if err := c.usable("test command"); err != nil {
		return err
	}
	return c.req.TestCommand(ctx, ca, false)
}

// ResetProcess sends a reset process command (C_RP_NA_1).
//
// An error that does not wrap [telecontrol.ErrNotSent] may come after the
// station took the request: do not repeat it (see [Client]).
func (c *Client) ResetProcess(ctx context.Context, ca asdu.CommonAddr, qualifier uint8) error {
	if err := c.usable("reset process"); err != nil {
		return err
	}
	return c.req.ResetProcess(ctx, ca, qualifier)
}

// SetDelay sends the transmission delay to the station (C_CD_NA_1,
// cause spontaneous), which corrects following clock synchronizations by
// it. See [telecontrol.Requester.SetDelay].
//
// An error that does not wrap [telecontrol.ErrNotSent] may come after the
// station took the request: do not repeat it (see [Client]).
func (c *Client) SetDelay(ctx context.Context, ca asdu.CommonAddr, d time.Duration) error {
	return c.req.SetDelay(ctx, ca, d)
}

// MeasureDelay measures the transmission delay with the delay acquisition
// procedure (C_CD_NA_1, cause activation). See
// [telecontrol.Requester.MeasureDelay].
//
// An error that does not wrap [telecontrol.ErrNotSent] may come after the
// station took the request: do not repeat it (see [Client]).
func (c *Client) MeasureDelay(ctx context.Context, ca asdu.CommonAddr) (time.Duration, error) {
	if err := c.usable("delay acquisition"); err != nil {
		return 0, err
	}
	return c.req.MeasureDelay(ctx, ca)
}
