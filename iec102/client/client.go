// SPDX-License-Identifier: MIT

// Package client is the controlling station of IEC 60870-5-102: the
// primary station of unbalanced transmission that reads integrated totals,
// single-point information, the product specification and the system time
// of one integrated total station (a meter or a data concentrator).
//
// IEC 60870-5-102 is request driven: the client polls only while a request
// is open. A request is sent with send/confirm (function 3); the client
// then polls for user data, class 1 while the station sets ACD and class 2
// otherwise, until the answer is complete:
//
//   - [UntilReply]: the first ASDU of the station that is not the mirror of
//     the request (C_RD_NA_2 is answered by P_MP_NA_2, C_TI_NA_2 by
//     M_TI_TA_2);
//   - [UntilConfirmation]: the activation confirmation, the request
//     mirrored with cause 7;
//   - [UntilTermination]: the activation termination, the request mirrored
//     with cause 10, after the confirmation and the data (cause 5).
//
// A mirror with the P/N bit or a cause 13..18 ends any request with an
// [*iec102.RefusedError]. A mirror is an ASDU of the station with the type
// identification, common address and record address of the request
// ([iec102.ASDU.Mirrors]) and its information object too: the requested
// addresses and time range. These procedures are those of the recorded
// traffic (innoWatt log: C_AC_NA_2 confirmed with cause 7; C_CI_NU_2
// confirmed, 744 ASDUs M_IT_TK_2 with cause 5, terminated with cause 10)
// and of gisce/iec870ree; the Beckhoff TS650x manual describes no
// application procedure. They are interpretations; see
// docs/iec102/INTEROPERABILITY.md.
//
// The link is initialized (request status of link, reset of remote link)
// by [Client.Init] or the first request, and again after the station
// stopped answering (link.ErrTimeout, which link.ErrUnexpected also wraps
// when only answers to something else came until the last time-out).
// Requests run one at a time; a second waits. A request that ends before
// its answer is complete (its context ended, or the link failed) leaves the
// rest of that answer at the station: the next request first polls the
// station until that answer has ended (its termination, its confirmation
// or its reply, by the rule of the abandoned request, or a refusal) and
// drops what of it arrives, so that it is never taken for the next answer.
// A poll the station answers without data does not end it: a station may
// still be building the answer. When the answer does not end within
// Config.RequestTimeout, the request fails with
// [iec102.ErrUnfinishedAnswer] without being sent, and the next request no
// longer waits for it. [Client.StaleDropped] and [Client.StaleTimeouts]
// count both. A request the station's link layer refuses (NACK, link
// service not functioning or not implemented) leaves nothing behind.
package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/iec102"
	"github.com/otfabric/go-iec60870-5/internal/callback"
	"github.com/otfabric/go-iec60870-5/internal/lifecycle"
	"github.com/otfabric/go-iec60870-5/internal/linklane"
	"github.com/otfabric/go-iec60870-5/internal/logx"
	"github.com/otfabric/go-iec60870-5/link"
)

// Defaults of [Config].
const (
	DefaultPollInterval   = 50 * time.Millisecond
	DefaultRequestTimeout = 30 * time.Second
	// DefaultMaxResult is the default of Config.MaxResult: 131072 ASDUs
	// hold more than three years of quarter-hour integration periods, one
	// period to an ASDU.
	DefaultMaxResult = 1 << 17
)

// Config configures a client.
type Config struct {
	// Link holds the link timing (Timeout, Retries) and hooks; Link.FT12
	// is set from LinkAddrSize.
	Link link.Config
	// LinkAddrSize is the size of the link address field: 1 or 2 octets,
	// [iec102.NoLinkAddr] for none. Zero means
	// [iec102.DefaultLinkAddrSize].
	LinkAddrSize int
	// LinkAddr is the link address of the integrated total station.
	LinkAddr uint16
	// CommonAddr is the common address of ASDU (the REE profile's
	// measuring point address) the requests carry.
	CommonAddr uint16
	// Params are the codec parameters: common address size, time zone and
	// profile (for example ree.Profile).
	Params iec102.Params

	// PollInterval is the pause between polls the station answers without
	// data while a request is open. Zero means [DefaultPollInterval].
	PollInterval time.Duration
	// RequestTimeout bounds every request whose context has no deadline.
	// Zero means [DefaultRequestTimeout]; long load profiles need more.
	RequestTimeout time.Duration
	// MaxResult bounds the ASDUs one request collects: the request that
	// would collect more ends with an error wrapping
	// [iec102.ErrResultLimit], with the ASDUs so far, instead of growing
	// until its deadline. Zero means [DefaultMaxResult]; negative means no
	// bound, as before v0.6.0.
	MaxResult int

	// Handler receives the ASDUs that answer no request: those of another
	// common address. It runs on a goroutine of its own, in order, through
	// a queue of 64 ASDUs; one that does not fit is dropped and logged. It
	// may call the client's methods: a request from it waits for the
	// request in progress like any other. It may call Close, which then
	// does not wait for the Handler's goroutine: it returns at once, the
	// Handler is not called again, and the close completes when the
	// Handler has returned. A Handler that does not return normally is
	// logged with its stack and closes the client; Err reports it. The
	// ASDU is the Handler's own: the client keeps no reference to it.
	Handler func(a *iec102.ASDU)
	// OnState is called with each change of the link state, one call at a
	// time and in the order of the changes, StateClosed last. It runs on a
	// goroutine of the client's own, outside the request slot: the request
	// that changed the state goes on meanwhile, and returns once OnState
	// has returned for that change (a request made from OnState itself
	// does not wait). State reports a change before OnState for it is
	// called. OnState should return soon: the next notification waits for
	// it, and so does Close. It may call the client's methods: a request
	// from it waits for the request in progress like any other. It may
	// call Close, which then does not wait for OnState's goroutine: it
	// returns at once, and the close completes, StateClosed reported
	// included, when OnState has returned. An OnState that does not return
	// normally is logged and closes the client, as for the Handler.
	OnState func(s iec102.State, err error)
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

// Until says when a request is complete.
type Until uint8

// Completion rules of a request; see the package documentation.
const (
	UntilReply Until = iota + 1
	UntilConfirmation
	UntilTermination
)

// Client is a controlling station.
type Client struct {
	// running counts the callbacks in progress, for Shutdown.
	running *callback.Running
	cfg     Config
	log     *logx.Logger
	pri     *link.Primary

	sem     chan struct{} // one request at a time
	handled chan *iec102.ASDU

	mu    sync.Mutex
	state iec102.State
	acd   bool
	// abandoned is the request that ended before its answer was complete,
	// nil when there is none: the next request first takes the rest of
	// that answer from the station, up to its end (see drain).
	abandoned *unfinished
	// staleDropped counts the ASDUs of abandoned answers dropped;
	// staleTimeouts the requests that failed because one did not end
	// within the bound.
	staleDropped  atomic.Uint64
	staleTimeouts atomic.Uint64

	ctx    context.Context
	cancel context.CancelFunc
	// tail completes the close once deliver, the notifier and the link
	// have ended. Their close comes in two steps: once deliver and the
	// link (until its OnStopped) have ended, stopped queues StateClosed
	// for the notifier and releases its hold on tail; the notifier ends
	// when it has told it.
	tail    *lifecycle.Tail
	stopped *lifecycle.Tail
	closer  lifecycle.Closer

	// notes are the state changes OnState has not been told yet, in the
	// order of the changes (under mu); slotTold is closed when the last
	// change made by the request holding the slot has been told (under
	// mu). The notifier goroutine tells them; notified is closed when it
	// has told StateClosed and ended.
	notes    []note
	slotTold chan struct{}
	wake     chan struct{}
	notified chan struct{}

	// handlerDropped counts the ASDUs of other common addresses dropped
	// because the Handler's queue was full.
	handlerDropped atomic.Uint64
	handlerID      atomic.Uint64 // the goroutine of deliver
	notifierID     atomic.Uint64 // the goroutine of notify
	failMu         sync.Mutex
	failed         error // why a callback stopped the client
}

// note is a change of the link state for OnState; told is closed once
// OnState has returned for it.
type note struct {
	s    iec102.State
	err  error
	told chan struct{}
}

// New starts a controlling station on rw. Close stops it and closes rw
// when it is an io.Closer.
func New(rw io.ReadWriter, cfg Config) (*Client, error) {
	fp, err := iec102.LinkParams(cfg.LinkAddrSize)
	if err != nil {
		return nil, err
	}
	if err := cfg.Params.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %w", iec102.ErrInvalidConfig, err)
	}
	if cfg.LinkAddr > fp.MaxAddr() {
		return nil, fmt.Errorf("%w: link address %d does not fit %d octet(s)", iec102.ErrInvalidConfig, cfg.LinkAddr, fp.AddrSize)
	}
	cfg.Link.FT12 = fp
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = DefaultPollInterval
	}
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = DefaultRequestTimeout
	}
	switch {
	case cfg.MaxResult == 0:
		cfg.MaxResult = DefaultMaxResult
	case cfg.MaxResult < 0:
		cfg.MaxResult = 0 // no bound
	}
	running := new(callback.Running)
	c := &Client{
		running:  running,
		cfg:      cfg,
		log:      logx.New(cfg.Logger, "iec102.client", "link", cfg.LinkAddr),
		sem:      make(chan struct{}, 1),
		handled:  make(chan *iec102.ASDU, 64),
		wake:     make(chan struct{}, 1),
		notified: make(chan struct{}),
	}
	c.tail = lifecycle.NewTail(func() {})
	c.stopped = lifecycle.NewTail(func() {
		c.setState(iec102.StateClosed, nil) // the notifier tells it last
		c.tail.Release()
	})
	c.closer = lifecycle.Closer{Tail: c.tail, Stop: c.stopParts, Inside: c.own, Drain: c.cfg.DrainTimeout}
	c.closer.StopAside = c.running.Aside
	c.closer.Prepare = func() { c.cancel() }
	lc := cfg.Link
	if lc.Logger == nil {
		lc.Logger = cfg.Logger
	}
	lc.OnFrame = callback.Counted(running, lc.OnFrame)
	lc.OnDiscard = callback.Counted(running, lc.OnDiscard)
	user := callback.CountedFunc(running, lc.OnStopped)
	lc.OnStopped = func() {
		defer c.stopped.Release()
		if user != nil {
			user()
		}
	}
	pri, err := link.NewPrimary(rw, lc)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", iec102.ErrInvalidConfig, err)
	}
	c.pri = pri
	c.ctx, c.cancel = context.WithCancel(context.Background())
	c.tail.Hold()    // stopped's, released when it completes
	c.stopped.Hold() // the link's, released when it has stopped
	c.stopped.Go(c.deliver)
	c.running.Lanes(c.tail, slices.Concat(c.log.Lanes(), linklane.Of(pri))...)
	c.tail.Go(c.notify)
	return c, nil
}

// HandlerDropped returns how many ASDUs for the Handler were dropped since
// the client started because its queue was full: ASDUs of other common
// addresses that came with the answers to requests (each is also logged,
// as "handler queue full, ASDU dropped", once the request ended).
func (c *Client) HandlerDropped() uint64 { return c.handlerDropped.Load() }

// StaleDropped returns how many ASDUs of answers that their request did
// not wait for (its context ended, or the link failed, before the answer
// was complete) the client dropped since it started, so that they were not
// taken for the answer of a later request.
func (c *Client) StaleDropped() uint64 { return c.staleDropped.Load() }

// StaleTimeouts returns how many requests failed with
// [iec102.ErrUnfinishedAnswer] since the client started: the rest of an
// earlier answer had not ended within Config.RequestTimeout.
func (c *Client) StaleTimeouts() uint64 { return c.staleTimeouts.Load() }

// State returns the link state.
func (c *Client) State() iec102.State {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state
}

// CommonAddr returns the common address of ASDU the requests carry.
func (c *Client) CommonAddr() uint16 { return c.cfg.CommonAddr }

// Done is closed when the station stops: after Close, when the transport
// fails, or when a callback did not return normally. Err tells which.
func (c *Client) Done() <-chan struct{} { return c.pri.Done() }

// Err returns the error that stopped the station: the transport's, or that
// of a callback that did not return normally (wrapping
// [iec102.ErrClosed]); nil while it runs or after Close.
func (c *Client) Err() error {
	c.failMu.Lock()
	failed := c.failed
	c.failMu.Unlock()
	if failed != nil {
		return failed
	}
	return c.pri.Err()
}

// Close stops the station. Outstanding requests, and requests made
// afterwards, fail with [iec102.ErrClosed]. The first call returns when
// OnState has been told StateClosed. Close is safe to call more than once
// and from several goroutines: the first call closes the transport and
// returns its error; later calls return nil.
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

// own reports whether the caller runs on deliver or the notifier, in a
// callback of the link, or the end of the close.
func (c *Client) own() bool {
	id := callback.Goroutine()
	return id == c.handlerID.Load() || id == c.notifierID.Load() || c.running.Inside() || c.tail.Finishing() || c.stopped.Finishing()
}

// stopParts stops the client's parts without waiting for them, for the
// first close: deliver ends with ctx, the link with its Shutdown, and the
// notifier once deliver and the link have ended and it has told
// StateClosed.
func (c *Client) stopParts() error {
	c.stopped.Hold()
	c.stopped.Close()
	c.cancel()
	err := c.pri.Shutdown()
	c.stopped.Release()
	return err
}

// stop ends the client after a callback did not return normally: Err
// reports err from now on, unless the client was closing already.
func (c *Client) stop(err error) {
	c.failMu.Lock()
	if c.failed == nil && c.ctx.Err() == nil {
		c.failed = fmt.Errorf("%w: %w", iec102.ErrClosed, err)
	}
	c.failMu.Unlock()
	c.closer.Begin()
}

// setState records a change of the link state and queues it for OnState.
// The request holding the slot is the only one that changes the state
// before StateClosed, so slotTold is the notice of its last change.
func (c *Client) setState(s iec102.State, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state == s || c.state == iec102.StateClosed {
		return
	}
	c.state = s
	n := note{s: s, err: err, told: make(chan struct{})}
	c.notes = append(c.notes, n)
	if s != iec102.StateClosed {
		c.slotTold = n.told
	}
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// notify tells OnState the changes of the link state, one at a time and in
// order, outside the request slot, and ends after StateClosed.
func (c *Client) notify() {
	defer close(c.notified)
	c.guarded("notifier", c.notifyLoop)
}

// guarded runs loop, the body of one of the client's goroutines. A callback
// that ends that goroutine (runtime.Goexit) would leave the client without
// it: the client is stopped instead, and Err reports
// [iec102.ErrCallbackExited].
func (c *Client) guarded(goroutine string, loop func()) {
	normal := false
	defer func() {
		if !normal {
			c.log.Error("callback ended its goroutine", "goroutine", goroutine)
			c.stop(iec102.ErrCallbackExited)
		}
	}()
	loop()
	normal = true
}

func (c *Client) notifyLoop() {
	c.notifierID.Store(callback.Goroutine())
	for {
		<-c.wake
		for {
			c.mu.Lock()
			if len(c.notes) == 0 {
				c.mu.Unlock()
				break
			}
			n := c.notes[0]
			c.notes[0] = note{}
			c.notes = c.notes[1:]
			c.mu.Unlock()
			c.log.Info("link state", "state", n.s.String(), "error", n.err)
			if f := c.cfg.OnState; f != nil {
				if cerr := c.running.Call(c.log, "OnState", func() { f(n.s, n.err) }); cerr != nil {
					c.stop(cerr)
				}
			}
			close(n.told)
			if n.s == iec102.StateClosed {
				return
			}
		}
	}
}

func (c *Client) deliver() {
	c.guarded("handler", c.deliverLoop)
}

func (c *Client) deliverLoop() {
	c.handlerID.Store(callback.Goroutine())
	for {
		select {
		case a := <-c.handled:
			// Not after Close from the Handler, which may have come first.
			if h := c.cfg.Handler; h != nil && c.ctx.Err() == nil {
				if err := c.running.Call(c.log, "Handler", func() { h(a) }); err != nil {
					c.stop(err)
					return
				}
			}
		case <-c.ctx.Done():
			return
		}
	}
}

// acquire takes the request slot and bounds ctx by RequestTimeout. The
// function it returns gives the slot up and then waits until OnState has
// been told the changes the request made, unless the request runs on the
// notifier itself (it was made from OnState), ctx ends or the client is
// closed: a call does not wait for an OnState that does not return.
func (c *Client) acquire(ctx context.Context) (context.Context, func(), error) {
	caller := ctx
	if c.State() == iec102.StateClosed {
		return nil, nil, iec102.ErrClosed
	}
	select {
	case c.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	case <-c.ctx.Done():
		return nil, nil, iec102.ErrClosed
	}
	cancel := func() {}
	if _, ok := ctx.Deadline(); !ok {
		ctx, cancel = context.WithTimeout(ctx, c.cfg.RequestTimeout)
	}
	ctx, stop := context.WithCancel(ctx)
	unhook := context.AfterFunc(c.ctx, stop)
	return ctx, func() {
		unhook()
		stop()
		cancel()
		c.mu.Lock()
		told := c.slotTold
		c.slotTold = nil
		c.mu.Unlock()
		<-c.sem
		if told != nil && c.notifierID.Load() != callback.Goroutine() {
			select {
			case <-told:
			case <-c.notified:
			case <-c.ctx.Done():
			case <-caller.Done():
			}
		}
	}, nil
}

// linkErr marks the link down after a transport failure or a station that
// stopped answering, and wraps err.
func (c *Client) linkErr(err error) error {
	if c.ctx.Err() != nil {
		return iec102.ErrClosed
	}
	if errors.Is(err, link.ErrTimeout) || errors.Is(err, link.ErrClosed) {
		c.setState(iec102.StateDown, err)
		return fmt.Errorf("%w: %w", iec102.ErrLinkDown, err)
	}
	return err
}

// Init initializes the link: request status of link, then reset of remote
// link (IEC 60870-5-2 as profiled by IEC 60870-5-101:2003, clause 6.2;
// gisce/iec870ree and daiiniel/IEC60870-5-102 do the same).
func (c *Client) Init(ctx context.Context) error {
	ctx, release, err := c.acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	return c.init(ctx)
}

func (c *Client) init(ctx context.Context) error {
	addr := c.cfg.LinkAddr
	if _, err := c.pri.RequestStatus(ctx, addr); err != nil {
		return c.linkErr(err)
	}
	st, err := c.pri.ResetLink(ctx, addr)
	if err != nil {
		return c.linkErr(err)
	}
	c.mu.Lock()
	c.acd = st.ACD
	c.mu.Unlock()
	c.setState(iec102.StateUp, nil)
	return nil
}

// Request sends a and collects the station's answers until the request is
// complete by rule until. It returns every ASDU of the station's common
// address received meanwhile, the mirrors included. A refusal returns the
// answers so far and an [*iec102.RefusedError]. An answer of more ASDUs
// than Config.MaxResult ends the request with the ASDUs so far and an
// error wrapping [iec102.ErrResultLimit].
//
// When an earlier request ended before its answer was complete, Request
// first polls the station until that answer has ended, dropping what of it
// arrives (ASDUs of other common addresses still reach the Handler); the
// rest of an abandoned answer is never returned as the answer of this
// request. When it does not end within Config.RequestTimeout, Request
// fails with [iec102.ErrUnfinishedAnswer] and sends nothing.
func (c *Client) Request(ctx context.Context, a *iec102.ASDU, until Until) (_ []*iec102.ASDU, err error) {
	raw, err := a.Encode(c.cfg.Params)
	if err != nil {
		return nil, err
	}
	obj, err := a.Body.AppendTo(nil, c.cfg.Params)
	if err != nil {
		return nil, err
	}
	caller := ctx
	ctx, release, err := c.acquire(ctx)
	if err != nil {
		return nil, err
	}
	// What the request has to log is logged after it gave the slot up, so
	// that the logger does not hold the next request.
	var notes requestNotes
	defer func() {
		release()
		notes.log(c.log)
	}()
	if c.State() != iec102.StateUp {
		if err := c.init(ctx); err != nil {
			return nil, err
		}
	}
	if u := c.getAbandoned(); u != nil {
		if err := c.drain(ctx, caller, u, &notes); err != nil {
			return nil, err
		}
	}
	// From the first transmission on, an answer may be under way: a
	// request that ends without it complete leaves the rest of it at the
	// station, for the next request to drain.
	// A request the station's link layer refused (NACK, link service not
	// functioning or not implemented) never reached its application: no
	// answer is under way.
	notAccepted := false
	defer func() {
		var refused *iec102.RefusedError
		if err != nil && !notAccepted && !errors.As(err, &refused) {
			c.setAbandoned(&unfinished{a: a, obj: obj, until: until})
		}
	}()
	addr := c.cfg.LinkAddr
	for {
		st, err := c.pri.SendConfirm(ctx, addr, raw)
		if err == nil {
			c.setACD(st.ACD)
			break
		}
		if errors.Is(err, link.ErrNotFunctioning) || errors.Is(err, link.ErrNotImplemented) {
			notAccepted = true
		}
		if !errors.Is(err, link.ErrNack) {
			return nil, c.linkErr(err)
		}
		notAccepted = true
		// NACK: the station is busy (DFC); try again later.
		if err := c.pause(ctx); err != nil {
			return nil, err
		}
		notAccepted = false
	}
	var out []*iec102.ASDU
	for {
		class := link.Class2
		if c.getACD() {
			class = link.Class1
		}
		data, st, err := c.pri.RequestData(ctx, addr, class)
		if err != nil {
			return out, c.linkErr(err)
		}
		c.setACD(st.ACD)
		if data == nil {
			if st.ACD {
				continue
			}
			if err := c.pause(ctx); err != nil {
				return out, err
			}
			continue
		}
		r, err := iec102.Decode(data, c.cfg.Params)
		if err != nil {
			notes.undecodable(err)
			continue
		}
		if r.CommonAddr != a.CommonAddr {
			c.handoff(r, &notes)
			continue
		}
		if c.cfg.MaxResult > 0 && len(out) >= c.cfg.MaxResult {
			return out, fmt.Errorf("%w: more than %d ASDUs answer %s", iec102.ErrResultLimit, c.cfg.MaxResult, a.Type)
		}
		out = append(out, r)
		if !c.mirrors(r, a, obj) {
			if until == UntilReply {
				return out, nil
			}
			continue
		}
		switch {
		case r.Cause.Refusal():
			return out, &iec102.RefusedError{ASDU: r}
		case r.Cause.Code() == iec102.CauseActivationTerm:
			return out, nil
		case r.Cause.Code() == iec102.CauseActivationCon && until == UntilConfirmation:
			return out, nil
		}
	}
}

// mirrors reports whether r is the mirror of request a, whose encoded
// information object is obj: [iec102.ASDU.Mirrors], and the same
// information object, so that the addresses and the time range are the
// requested ones. The recorded traffic (innoWatt log) has the confirmation
// and the termination repeat the request's object; that a refusal does so
// too is an interpretation (docs/iec102/INTEROPERABILITY.md).
func (c *Client) mirrors(r, a *iec102.ASDU, obj []byte) bool {
	if !r.Mirrors(a) {
		return false
	}
	got, err := r.Body.AppendTo(nil, c.cfg.Params)
	return err == nil && bytes.Equal(got, obj)
}

// unfinished is a request that ended before its answer was complete.
type unfinished struct {
	a     *iec102.ASDU
	obj   []byte // a's encoded information object
	until Until
}

// ends reports whether r, an ASDU of u's common address, is the last of
// u's answer: its refusal, or by u's rule its termination, its
// confirmation or its reply.
func (c *Client) ends(u *unfinished, r *iec102.ASDU) bool {
	if !c.mirrors(r, u.a, u.obj) {
		return u.until == UntilReply
	}
	switch {
	case r.Cause.Refusal(), r.Cause.Code() == iec102.CauseActivationTerm:
		return true
	case r.Cause.Code() == iec102.CauseActivationCon:
		return u.until == UntilConfirmation
	}
	return false
}

// drain polls the station until the answer of u, a request that ended
// before its answer was complete, has ended. ASDUs of other common
// addresses go to the Handler; those of u's are the rest of that answer
// and are dropped and counted. A poll answered without data does not end
// it: the station may still be building the answer. drain gives up with
// iec102.ErrUnfinishedAnswer after Config.RequestTimeout, whatever ctx
// allows, and then forgets u: the station may have lost the request, and
// the client must stay usable. When caller, the context the application
// gave the request, ends first, u stays recorded for the next request.
func (c *Client) drain(ctx, caller context.Context, u *unfinished, notes *requestNotes) error {
	ctx, cancel := context.WithTimeout(ctx, c.cfg.RequestTimeout)
	defer cancel()
	addr := c.cfg.LinkAddr
	bound := func(err error) error {
		if c.ctx.Err() == nil && caller.Err() == nil && errors.Is(err, context.DeadlineExceeded) && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			// The station may have lost the request (a restart, say):
			// this request fails, and the next one is no longer held.
			c.setAbandoned(nil)
			c.staleTimeouts.Add(1)
			return fmt.Errorf("%w: %s to common address %d, after %v: %w",
				iec102.ErrUnfinishedAnswer, u.a.Type, u.a.CommonAddr, c.cfg.RequestTimeout, err)
		}
		return err
	}
	for {
		class := link.Class2
		if c.getACD() {
			class = link.Class1
		}
		data, st, err := c.pri.RequestData(ctx, addr, class)
		if err != nil {
			return bound(c.linkErr(err))
		}
		c.setACD(st.ACD)
		if data == nil {
			if st.ACD {
				continue
			}
			if err := c.pause(ctx); err != nil {
				return bound(err)
			}
			continue
		}
		r, err := iec102.Decode(data, c.cfg.Params)
		if err != nil {
			notes.undecodable(err)
			continue
		}
		if r.CommonAddr != u.a.CommonAddr {
			c.handoff(r, notes)
			continue
		}
		notes.restDropped++
		c.staleDropped.Add(1)
		if c.ends(u, r) {
			c.setAbandoned(nil)
			return nil
		}
	}
}

// requestNotes collects what a request logs, to be logged once it has
// given the request slot up: counts, so that what it holds stays bounded
// whatever the station sends.
type requestNotes struct {
	undecodableN   int
	undecodableErr error // the last
	restDropped    int   // ASDUs of an unfinished earlier answer
	handlerDropped int   // ASDUs the Handler's full queue did not take
	handlerLast    string
}

func (n *requestNotes) undecodable(err error) {
	n.undecodableN++
	n.undecodableErr = err
}

// log writes the entries the request collected.
func (n *requestNotes) log(l *logx.Logger) {
	if n.undecodableN > 0 {
		l.Warn("undecodable ASDU dropped", "error", n.undecodableErr, "count", n.undecodableN)
	}
	if n.restDropped > 0 {
		l.Debug("rest of an unfinished answer dropped", "asdus", n.restDropped)
	}
	if n.handlerDropped > 0 {
		l.Warn("handler queue full, ASDU dropped", "asdu", n.handlerLast, "count", n.handlerDropped)
	}
}

func (c *Client) getAbandoned() *unfinished {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.abandoned
}

func (c *Client) setAbandoned(u *unfinished) {
	c.mu.Lock()
	c.abandoned = u
	c.mu.Unlock()
}

// handoff queues a for the Handler; when the queue is full a is dropped
// and counted, in notes and in Stats.
func (c *Client) handoff(a *iec102.ASDU, notes *requestNotes) {
	select {
	case c.handled <- a:
	default:
		c.handlerDropped.Add(1)
		notes.handlerDropped++
		notes.handlerLast = a.String()
	}
}

func (c *Client) setACD(v bool) {
	c.mu.Lock()
	c.acd = v
	c.mu.Unlock()
}

func (c *Client) getACD() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.acd
}

func (c *Client) pause(ctx context.Context) error {
	t := time.NewTimer(c.cfg.PollInterval)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		if c.ctx.Err() != nil {
			return iec102.ErrClosed
		}
		return fmt.Errorf("iec102: waiting for the answer: %w", ctx.Err())
	}
}

// request builds an ASDU for this client's common address.
func (c *Client) request(cause iec102.Cause, record uint8, body iec102.Body) *iec102.ASDU {
	return iec102.New(cause, c.cfg.CommonAddr, record, body)
}

// ReadProductSpec reads the manufacturer and product specification:
// C_RD_NA_2 with cause 5, answered by P_MP_NA_2 (gisce/iec870ree).
func (c *Client) ReadProductSpec(ctx context.Context) (iec102.ProductSpec, error) {
	out, err := c.Request(ctx, c.request(iec102.CauseRequest, 0, iec102.Read{T: iec102.C_RD_NA_2}), UntilReply)
	if err != nil {
		return iec102.ProductSpec{}, err
	}
	if b, ok := out[len(out)-1].Body.(iec102.ProductSpec); ok {
		return b, nil
	}
	return iec102.ProductSpec{}, fmt.Errorf("%w: C_RD_NA_2 answered by %s", iec102.ErrInvalid, out[len(out)-1])
}

// ReadTime reads the current system time of the station: C_TI_NA_2 with
// cause 5, answered by M_TI_TA_2 (gisce/iec870ree).
func (c *Client) ReadTime(ctx context.Context) (iec102.TimeB, error) {
	out, err := c.Request(ctx, c.request(iec102.CauseRequest, 0, iec102.Read{T: iec102.C_TI_NA_2}), UntilReply)
	if err != nil {
		return iec102.TimeB{}, err
	}
	if b, ok := out[len(out)-1].Body.(iec102.SystemTime); ok {
		return b.Time, nil
	}
	return iec102.TimeB{}, fmt.Errorf("%w: C_TI_NA_2 answered by %s", iec102.ErrInvalid, out[len(out)-1])
}

// ReadTotals reads integrated totals with one of the read commands
// C_CI_NA_2 .. C_CI_NU_2 (q.T; the fields q carries depend on it, see
// iec102.Read) from record address record, with cause 6, and returns the
// integration periods the station sent for that record address, in order.
// Integrated totals of another record address are not part of the answer
// and are left out. The type family of the answer is not checked: meters
// of the REE profile answer some reads with another family.
func (c *Client) ReadTotals(ctx context.Context, record uint8, q iec102.Read) ([]iec102.IntegratedTotals, error) {
	if q.T.Selection() == iec102.SelectNone {
		return nil, fmt.Errorf("%w: %s is not a read of integrated totals", iec102.ErrInvalid, q.T)
	}
	out, err := c.Request(ctx, c.request(iec102.CauseActivation, record, q), UntilTermination)
	var res []iec102.IntegratedTotals
	for _, a := range out {
		if b, ok := a.Body.(iec102.IntegratedTotals); ok && a.Record == record {
			res = append(res, b)
		}
	}
	return res, err
}

// ReadSinglePoints reads the single-point information of record address
// record (a list address 50..55, Beckhoff TS650x manual, section 9.1.8):
// all of it with C_SP_NA_2, or the time range from..to with C_SP_NB_2 when
// both are given; cause 6. Single points of another record address are
// left out.
func (c *Client) ReadSinglePoints(ctx context.Context, record uint8, from, to *iec102.TimeA) ([]iec102.SinglePoint, error) {
	q := iec102.Read{T: iec102.C_SP_NA_2}
	if from != nil && to != nil {
		q = iec102.Read{T: iec102.C_SP_NB_2, From: *from, To: *to}
	}
	out, err := c.Request(ctx, c.request(iec102.CauseActivation, record, q), UntilTermination)
	var res []iec102.SinglePoint
	for _, a := range out {
		if b, ok := a.Body.(iec102.SinglePoints); ok && a.Record == record {
			res = append(res, b.Points...)
		}
	}
	return res, err
}
