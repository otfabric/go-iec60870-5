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
	"sync"
	"sync/atomic"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/cp"
	"github.com/otfabric/go-iec60870-5/ft12"
	"github.com/otfabric/go-iec60870-5/iec103"
	"github.com/otfabric/go-iec60870-5/internal/callback"
	"github.com/otfabric/go-iec60870-5/internal/lifecycle"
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
	// Logger receives the log entries; nil is silent.
	Logger iec60870.Logger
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
	handled chan *iec103.ASDU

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

	cmdMu, giMu, readMu, writeMu, ggiMu, distMu sync.Mutex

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
		tail:    tail,
		running: running,
		cfg:     cfg,
		ca:      cfg.CommonAddr,
		log:     logx.New(cfg.Logger, "iec103.client", "link", cfg.LinkAddr),
		pri:     pri,
		sends:   make(chan sendReq),
		bcasts:  make(chan sendReq),
		handled: make(chan *iec103.ASDU, 256),
		upCh:    make(chan struct{}),
		downCh:  make(chan struct{}),
		kick:    make(chan struct{}, 1),
		waiters: map[*waiter]struct{}{},
	}
	if c.ca == 0 {
		c.ca = cfg.LinkAddr
	}
	c.ctx, c.cancel = context.WithCancel(context.Background())
	c.closer = lifecycle.Closer{Tail: tail, Stop: c.stopParts, Inside: c.own}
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
func (c *Client) Close() error { return c.closer.Close() }

// Shutdown closes the client as [Client.Close] does, but waits for the
// application's callbacks (those of Config, the link's OnFrame and
// OnDiscard included) only until ctx ends. It returns what Close returns,
// or, when ctx ends first, an [iec60870.ShutdownError] that counts the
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
	c.counter++
	return c.counter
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
	for w := range c.waiters {
		if w.match(a) {
			select {
			case w.ch <- a:
			default:
				w.overflow = true
			}
		}
	}
	c.mu.Unlock()
	select {
	case c.handled <- a:
	case <-c.ctx.Done():
	}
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

func (c *Client) send(ctx context.Context, raw []byte) error {
	return c.submit(ctx, sendReq{data: raw})
}

// submit hands r to the link loop and waits for the confirmation.
func (c *Client) submit(ctx context.Context, r sendReq) error {
	down, err := c.up()
	if err != nil {
		return err
	}
	r.done = make(chan error, 1)
	select {
	case c.sends <- r:
	case <-down:
		return c.closed(iec103.ErrLinkDown)
	case <-ctx.Done():
		return ctx.Err()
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
		if _, err := c.ClockSync(c.ctx, time.Now()); err != nil {
			c.log.Warn("time synchronization after initialization failed", "error", err)
		}
	}
	if !c.cfg.NoInitGI {
		if _, err := c.Interrogate(c.ctx); err != nil {
			c.log.Warn("general interrogation after initialization failed", "error", err)
		}
	}
}

// waiter collects the ASDUs a request is waiting for.
type waiter struct {
	match    func(*iec103.ASDU) bool
	ch       chan *iec103.ASDU
	down     <-chan struct{}
	overflow bool
}

func (c *Client) watch(match func(*iec103.ASDU) bool) (*waiter, error) {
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
	w := &waiter{match: match, ch: make(chan *iec103.ASDU, 1024), down: c.downCh}
	c.waiters[w] = struct{}{}
	return w, nil
}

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

// request registers a waiter, sends a and returns the waiter.
func (c *Client) request(ctx context.Context, a *iec103.ASDU, match func(*iec103.ASDU) bool) (*waiter, error) {
	raw, err := a.AppendIn(nil, c.cfg.Location)
	if err != nil {
		return nil, err
	}
	w, err := c.watch(match)
	if err != nil {
		return nil, err
	}
	if err := c.send(ctx, raw); err != nil {
		c.unwatch(w)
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
func (c *Client) Interrogate(ctx context.Context) ([]*iec103.ASDU, error) {
	if err := lock(&c.giMu); err != nil {
		return nil, err
	}
	defer c.giMu.Unlock()
	ctx, cancel := c.bound(ctx)
	defer cancel()
	scn := c.next()
	w, err := c.request(ctx, iec103.New(iec103.CauseGI, c.ca, iec103.FunGlobal, iec103.InfGIEnd, iec103.GIInit{SCN: scn}),
		func(a *iec103.ASDU) bool {
			return a.CommonAddr == c.ca && (a.Type == iec103.TypeGITermination || a.Cause == iec103.CauseGI && a.Type != iec103.TypeGenericData && a.Type != iec103.TypeGenericIdent)
		})
	if err != nil {
		return nil, err
	}
	defer c.unwatch(w)
	var out []*iec103.ASDU
	for {
		a, err := c.wait(ctx, w)
		if err != nil {
			return out, fmt.Errorf("iec103: general interrogation: %w", err)
		}
		switch b := a.Body.(type) {
		case iec103.GITermination:
			if b.SCN == scn {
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
func (c *Client) ClockSync(ctx context.Context, t time.Time) (cp.Timestamp, error) {
	ctx, cancel := c.bound(ctx)
	defer cancel()
	w, err := c.watch(func(a *iec103.ASDU) bool {
		return a.CommonAddr == c.ca && a.Type == iec103.TypeTimeSync && a.Cause == iec103.CauseTimeSync
	})
	if err != nil {
		return cp.Timestamp{}, err
	}
	defer c.unwatch(w)
	if err := c.submit(ctx, c.syncReq(c.ca, t)); err != nil {
		return cp.Timestamp{}, err
	}
	a, err := c.wait(ctx, w)
	if err != nil {
		return cp.Timestamp{}, fmt.Errorf("iec103: time synchronization: %w", err)
	}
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
func (c *Client) Command(ctx context.Context, fun iec103.FunctionType, inf iec103.InfoNumber, dco iec103.DPI) error {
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
	w, err := c.request(ctx, iec103.New(iec103.CauseGeneralCommand, c.ca, fun, inf, iec103.GeneralCommand{DCO: dco, RII: rii}),
		func(a *iec103.ASDU) bool {
			tt, ok := a.Body.(iec103.TimeTagged)
			return ok && a.CommonAddr == c.ca && a.Fun == fun && a.Inf == inf && tt.SIN == rii &&
				(a.Cause == iec103.CauseCommandAck || a.Cause == iec103.CauseCommandNack)
		})
	if err != nil {
		return err
	}
	defer c.unwatch(w)
	a, err := c.wait(ctx, w)
	if err != nil {
		return fmt.Errorf("iec103: command FUN %d INF %d: %w", fun, inf, err)
	}
	if a.Cause == iec103.CauseCommandNack {
		return fmt.Errorf("%w: command FUN %d INF %d", iec103.ErrNegative, fun, inf)
	}
	return nil
}
