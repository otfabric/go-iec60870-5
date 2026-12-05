// SPDX-License-Identifier: MIT

// Package server is the controlled station of IEC 60870-5-101: it answers
// the link procedures of the controlling station, hands control-direction
// ASDUs to a [Handler] and transmits monitor-direction ASDUs: as class 1
// or class 2 data when polled (unbalanced transmission), or on its own
// initiative (balanced transmission).
//
// After the controlling station resets the link for the first time (and
// after each reset of user process) the server sends end of initialization
// (M_EI_NA_1, the station initialization procedure of IEC 60870-5-5)
// unless Config.NoEndOfInit is set.
package server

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

// Handler handles the control-direction ASDUs of the controlling station.
// Calls are made one at a time from a goroutine of the server; a handler
// answers through the Server (Confirm, Terminate, Send, ...), which only
// queues. It may call Close, which then does not wait for the handler's
// goroutine: it returns at once and the close completes when the handler
// has returned. A handler that does not return normally is logged with its
// stack and closes the server; [Server.Err] reports it.
type Handler interface {
	HandleASDU(s *Server, a *asdu.ASDU)
}

// HandlerFunc adapts a function to [Handler].
type HandlerFunc func(s *Server, a *asdu.ASDU)

// HandleASDU calls f.
func (f HandlerFunc) HandleASDU(s *Server, a *asdu.ASDU) { f(s, a) }

// Defaults of [Config].
const (
	DefaultQueueSize     = 1024
	DefaultRetryInterval = 2 * time.Second
)

// Config configures a server.
type Config struct {
	iec101.Params

	// LinkAddr is this station's link address.
	LinkAddr uint16
	// Remote is the controlling station's link address in balanced mode.
	Remote uint16
	// CommonAddr is the station's common address, carried by the end of
	// initialization.
	CommonAddr asdu.CommonAddr

	// Handler handles control-direction ASDUs. Nil rejects every request
	// with cause "unknown type identification".
	Handler Handler

	// QueueSize bounds each of the class 1 and class 2 queues (and the
	// balanced send queue). Zero means [DefaultQueueSize]. Send returns
	// [ErrQueueFull] when a queue is full.
	QueueSize int
	// RetryInterval is the pause before a balanced station initializes its
	// direction of the link again. Zero means [DefaultRetryInterval].
	RetryInterval time.Duration

	// NoEndOfInit suppresses end of initialization after the first reset
	// of the link.
	NoEndOfInit bool
	// InitCause is the cause of initialization (COI) of that end of
	// initialization: [asdu.InitLocalPowerOn] by default.
	InitCause uint8

	// OnState is called with each change of the link state: on the
	// goroutine that calls the Handler (unbalanced: the change to StateUp
	// that the reset of remote link makes, after the link layer has
	// acknowledged it and before the Handler gets the ASDUs received after
	// it), on the server's supervisor (balanced), or on the goroutine that
	// completes Close (StateClosed). The calls come one at a time and in
	// the order of the changes, StateClosed last: Close waits for a call in
	// progress before it reports StateClosed. No lock of the server or of
	// its link is held while it runs, and a slow OnState does not delay the
	// link layer's answers. It may call Close, as the Handler may; one
	// that does not return normally closes the server, as for the Handler.
	OnState func(s iec101.State, err error)
	// Logger receives the log entries; nil is silent.
	Logger iec60870.Logger

	// Authorizer, when set, decides every control-direction ASDU before the
	// Handler sees it; see [Request] for what it is asked and how a refusal
	// is answered.
	Authorizer func(ctx context.Context, req Request) error
	// OnRequest, when set, is told the outcome of every ASDU the
	// controlling station sent; see [RequestEvent].
	OnRequest func(RequestEvent)

	// DrainTimeout bounds how long Close, and Shutdown whatever its
	// context, wait for the application's callbacks: past it they return
	// an [iec60870.ShutdownError] counting those still running, which the
	// close abandons (Server.Abandoned, Server.AbandonedTotal); the close
	// completes when they have returned. Zero or negative is
	// [iec60870.DefaultDrainTimeout]; there is no unbounded value.
	DrainTimeout time.Duration
}

// ErrQueueFull reports that an ASDU could not be queued for transmission.
var ErrQueueFull = errors.New("iec101: send queue full")

// Class selects the data class of a monitor-direction ASDU in unbalanced
// transmission.
type Class = link.Class

// Data classes.
const (
	Class1 = link.Class1
	Class2 = link.Class2
)

// Server is a controlled station.
type Server struct {
	// running counts the callbacks in progress, for Shutdown.
	running callback.Running
	cfg     Config
	log     *logx.Logger

	sec *link.Secondary // unbalanced
	bal *link.Balanced  // balanced
	// built is closed when New has stored sec or bal (see station).
	built chan struct{}

	mu       sync.Mutex
	class    [2][][]byte // unbalanced queues
	out      chan []byte // balanced queue
	state    iec101.State
	initSent bool

	in     chan received // received requests for the handler goroutine
	ctx    context.Context
	cancel context.CancelFunc
	// tail completes the close on the last of the station's goroutines:
	// the handler goroutine, the balanced supervisor and the link (until
	// its OnStopped).
	tail   *lifecycle.Tail
	closer lifecycle.Closer

	// inMu orders receive against the close: once inClosed is set,
	// nothing more is put into in, and what it holds is reported dropped.
	inMu     sync.Mutex
	inClosed bool
	// dropped holds the requests the handler goroutine took from in after
	// the station was closed; close reports them.
	dropped []*asdu.ASDU
	// up is signalled when the reset of remote link changed the state to
	// StateUp (unbalanced): the handler goroutine tells OnState.
	up chan struct{}
	// upPending is set with the signal and cleared by the call that tells.
	upPending atomic.Bool

	// handlerID and superID are the goroutines of handle and of the
	// balanced supervisor.
	handlerID, superID atomic.Uint64
	failMu             sync.Mutex
	failed             error // why a callback stopped the server

	// notifying is held while a change of the link state is made and told,
	// so that OnState is called one change at a time and in their order.
	notifying chan struct{}
}

// New starts a controlled station on rw. Close stops it and closes rw when
// it is an io.Closer; rw's Close must unblock its Read for Close to
// return.
func New(rw io.ReadWriter, cfg Config) (*Server, error) {
	p, err := cfg.Normalize()
	if err != nil {
		return nil, err
	}
	cfg.Params = p
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = DefaultQueueSize
	}
	if cfg.RetryInterval <= 0 {
		cfg.RetryInterval = DefaultRetryInterval
	}
	s := &Server{
		cfg:       cfg,
		log:       logx.New(cfg.Logger, "iec101.server", "link", cfg.LinkAddr),
		in:        make(chan received, 64),
		up:        make(chan struct{}, 1),
		notifying: make(chan struct{}, 1),
		built:     make(chan struct{}),
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.tail = lifecycle.NewTail(s.finish)
	s.closer = lifecycle.Closer{Tail: s.tail, Stop: s.stopParts, Inside: s.own, Drain: s.cfg.DrainTimeout}
	s.closer.StopAside = s.running.Aside
	s.closer.Prepare = func() { s.cancel() }
	lc := p.Link
	if lc.Logger == nil {
		lc.Logger = cfg.Logger
	}
	lc.OnFrame = callback.Counted(&s.running, lc.OnFrame)
	lc.OnDiscard = callback.Counted(&s.running, lc.OnDiscard)
	lc.OnStopped = s.linkStopped(callback.CountedFunc(&s.running, lc.OnStopped))
	s.tail.Hold() // the link's, released when it has stopped
	if p.Mode == iec101.ModeBalanced {
		s.out = make(chan []byte, cfg.QueueSize)
		s.bal, err = link.NewBalanced(rw, lc, link.BalancedConfig{Addr: cfg.LinkAddr, Remote: cfg.Remote}, balancedUser{s})
	} else {
		s.sec, err = link.NewSecondary(rw, lc, cfg.LinkAddr, secondaryUser{s})
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", iec101.ErrInvalidConfig, err)
	}
	close(s.built)
	s.running.Lanes(s.tail, slices.Concat(s.log.Lanes(), linklane.Of(s.sec), linklane.Of(s.bal))...)
	s.tail.Go(s.handle)
	if s.bal != nil {
		s.tail.Go(s.runBalanced)
	}
	return s, nil
}

// linkStopped returns the link's OnStopped: user, the application's, then
// the release of the link's hold on the tail.
func (s *Server) linkStopped(user func()) func() {
	return func() {
		defer s.tail.Release()
		if user != nil {
			user()
		}
	}
}

// Close stops the station and waits for its goroutines. Close is safe to
// call more than once and from several goroutines: the first call closes
// the transport and returns its error; later calls return nil.
//
// Called from a callback (the Handler, Config.OnState, the link's
// OnFrame, OnDiscard and OnStopped), Close cannot wait for that callback:
// it stops the server and returns nil at once, and the close completes,
// StateClosed reported included, on the station's goroutine that ends
// last, when the callback has returned. No goroutine is started to wait
// for it.
//
// Close waits for the application's callbacks at most Config.DrainTimeout
// ([iec60870.DefaultDrainTimeout] when unset): past it, it returns an
// [iec60870.ShutdownError] that counts those still running, which
// [Server.Abandoned] and [Server.AbandonedTotal] report, and the close
// completes when they have returned.
func (s *Server) Close() error {
	if s.closer.Inside() {
		return s.closer.Close()
	}
	return s.closer.Bounded(s.Shutdown)
}

// Abandoned returns how many of the application's callbacks a Close or
// Shutdown that stopped waiting for them (Config.DrainTimeout, or its
// context) left running and are still running; zero once the close has
// completed. A call of the Logger still running when the close completed
// counts too, until it returns: no close waits for it.
func (s *Server) Abandoned() int { return s.running.Abandoned() }

// AbandonedTotal returns how many of the application's callbacks were
// running when a Close or Shutdown first stopped waiting for them, and how
// many calls of the Logger were running when the close completed.
func (s *Server) AbandonedTotal() uint64 { return s.running.AbandonedTotal() }

// DroppedObservations returns how many entries for Config.Logger the
// server dropped, its link's included: the Logger runs on a goroutine of
// its own, never on a goroutine of the protocol, and its queue holds 1024
// entries.
func (s *Server) DroppedObservations() uint64 { return s.log.Dropped() + linkDropped(s.sec, s.bal) }

// DroppedSecurityLogEntries returns how many security entries for the
// Logger the server dropped: requests refused by Config.Authorizer.
// They have a queue of their own, with its own goroutine, that holds 256
// entries: ordinary entries never take its room, and a Logger call for an
// ordinary entry that blocks does not hold them. A cumulative total, apart
// from DroppedObservations.
func (s *Server) DroppedSecurityLogEntries() uint64 { return s.log.DroppedSecurity() }

// FlushObservations returns nil once every entry for Config.Logger that the
// server queued before the call, its link's included, has been written or
// dropped and counted (DroppedObservations), or ctx.Err() when ctx ends
// first. It also works after Close, which does not wait for the entries
// still queued. While it waits it holds no lock of the server and stops
// nothing: the protocol goes on. A Logger call that does not return is
// waited for only until ctx ends; one still running when the close
// completed is counted in Abandoned and AbandonedTotal. Called from the
// Logger, it returns [iec60870.ErrFlushFromObserver] at once. No goroutine
// of this module calls it.
func (s *Server) FlushObservations(ctx context.Context) error { return s.running.FlushLanes(ctx) }

// linkDropped is DroppedLogEntries of the link in use.
func linkDropped(sec *link.Secondary, bal *link.Balanced) uint64 {
	if bal != nil {
		return bal.DroppedLogEntries()
	}
	return sec.DroppedLogEntries()
}

// Shutdown closes the server as [Server.Close] does, but waits for the
// application's callbacks (those of Config, the link's OnFrame and
// OnDiscard included) and for the transport's Close only until ctx ends or
// Config.DrainTimeout passes; the transport's Close is not counted.
// It returns what Close returns, or, when either comes first, an
// [iec60870.ShutdownError] that counts the
// callbacks still running and wraps ctx's error (also logged at Warn): the
// close goes on as Close would and completes when those callbacks have
// returned. Called from a callback it returns at once, as Close does.
func (s *Server) Shutdown(ctx context.Context) error {
	return s.running.Shutdown(ctx, s.log, s.closer.Shutdown(s.Close))
}

// own reports whether the caller runs on one of the server's goroutines
// (the Handler's or the supervisor's), in a callback of the link, or the
// end of the close.
func (s *Server) own() bool {
	id := callback.Goroutine()
	return id == s.handlerID.Load() || id == s.superID.Load() || s.running.Inside() || s.tail.Finishing()
}

// station waits until New has stored the link station. New starts the
// link before it can store it, and a frame the link reads at once can
// reach the server's methods on the link's reader before New has stored it.
func (s *Server) station() { <-s.built }

// stopParts stops the station's parts without waiting for them, for the
// first close: the handler goroutine and the supervisor end with ctx, the
// link with its Shutdown.
func (s *Server) stopParts() error {
	s.cancel()
	s.station()
	if s.bal != nil {
		return s.bal.Shutdown()
	}
	return s.sec.Shutdown()
}

// finish completes the close on the station's goroutine that ends last:
// what was accepted and never handled is reported, then StateClosed.
func (s *Server) finish() {
	s.reportDropped()
	s.setState(iec101.StateClosed, nil)
}

// stop ends the server after a callback did not return normally: Err
// reports err from now on, unless the server was closing already.
func (s *Server) stop(err error) {
	s.failMu.Lock()
	if s.failed == nil && s.ctx.Err() == nil {
		s.failed = fmt.Errorf("%w: %w", iec101.ErrClosed, err)
	}
	s.failMu.Unlock()
	s.closer.Begin()
}

// Done is closed when the station stops: after Close, or when the
// transport fails (for example the TCP connection to a terminal server
// closes). Err tells which.
func (s *Server) Done() <-chan struct{} {
	s.station()
	if s.bal != nil {
		return s.bal.Done()
	}
	return s.sec.Done()
}

// Err returns the error that stopped the station: the transport's, or that
// of a callback that did not return normally (wrapping
// [iec101.ErrClosed]); nil while it runs or after Close.
func (s *Server) Err() error {
	s.failMu.Lock()
	failed := s.failed
	s.failMu.Unlock()
	if failed != nil {
		return failed
	}
	s.station()
	if s.bal != nil {
		return s.bal.Err()
	}
	return s.sec.Err()
}

// State returns the link state: up once the controlling station reset the
// link (unbalanced) or both directions are initialized (balanced).
func (s *Server) State() iec101.State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

// setState records a change of the link state and tells OnState, one change
// at a time.
func (s *Server) setState(st iec101.State, err error) {
	s.notifying <- struct{}{}
	defer func() { <-s.notifying }()
	s.mu.Lock()
	if s.state == st || s.state == iec101.StateClosed {
		s.mu.Unlock()
		return
	}
	s.state = st
	s.mu.Unlock()
	s.report(st, err)
}

// linkUp records the change to StateUp that the reset of remote link makes
// (unbalanced). It runs on the link's reader, under the lock of the
// secondary station, so OnState is not called here: the handler goroutine
// tells it (tellUp), ahead of the ASDUs received after the reset.
func (s *Server) linkUp() {
	s.mu.Lock()
	changed := s.state != iec101.StateUp && s.state != iec101.StateClosed
	if changed {
		s.state = iec101.StateUp
	}
	s.mu.Unlock()
	if changed {
		s.upPending.Store(true)
		lifecycle.Wake(s.up)
	}
}

// tellUp tells OnState of the change linkUp recorded, if one waits.
func (s *Server) tellUp() {
	if s.upPending.Swap(false) {
		s.reportUp()
	}
}

// reportUp tells OnState of the change to StateUp that linkUp recorded.
func (s *Server) reportUp() {
	s.notifying <- struct{}{}
	defer func() { <-s.notifying }()
	s.report(iec101.StateUp, nil)
}

// report logs a change of the link state and tells OnState.
func (s *Server) report(st iec101.State, err error) {
	s.log.Info("link state", "state", st.String(), "error", err)
	if f := s.cfg.OnState; f != nil {
		if cerr := s.running.Call(s.log, "OnState", func() { f(st, err) }); cerr != nil {
			s.stop(cerr)
		}
	}
}

// Params returns the normalized system parameters.
func (s *Server) Params() iec101.Params { return s.cfg.Params }

// Send queues a monitor-direction ASDU: as class 1 data in unbalanced
// transmission (events, confirmations), or for transmission in balanced
// transmission.
func (s *Server) Send(a *asdu.ASDU) error { return s.SendClass(a, Class1) }

// SendClass queues a monitor-direction ASDU as class 1 or class 2 data.
// In balanced transmission the class is ignored. After Close, or once the
// transport failed, it returns an error wrapping [iec101.ErrClosed].
func (s *Server) SendClass(a *asdu.ASDU, c Class) error {
	if s.cfg.Strict {
		if err := iec101.Validate(a, s.cfg.ASDU); err != nil {
			return err
		}
	}
	raw, err := a.Encode(s.cfg.ASDU)
	if err != nil {
		return err
	}
	return s.queue(raw, c)
}

// queue queues an encoded ASDU as class c data.
func (s *Server) queue(raw []byte, c Class) error {
	if s.ctx.Err() != nil {
		return iec101.ErrClosed
	}
	if err := s.ended(); err != nil {
		return err
	}
	if s.bal != nil {
		select {
		case s.out <- raw:
			return nil
		default:
			return ErrQueueFull
		}
	}
	i := 0
	if c == Class2 {
		i = 1
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.class[i]) >= s.cfg.QueueSize {
		return ErrQueueFull
	}
	s.class[i] = append(s.class[i], raw)
	return nil
}

// ended returns nil while the station runs. Once its transport failed it
// returns iec101.ErrClosed wrapping the transport's error: nothing queued
// then would be sent.
func (s *Server) ended() error {
	select {
	case <-s.Done():
		return lifecycle.Ended(iec101.ErrClosed, s.Err())
	default:
		return nil
	}
}

// NoReplyDropped returns how many messages of user data without reply
// (function 4, addressed or broadcast) the station lost since it started
// because its queue to the Handler was full: no answer tells the
// controlling station.
func (s *Server) NoReplyDropped() uint64 {
	s.station()
	if s.bal != nil {
		return s.bal.NoReplyDropped()
	}
	return s.sec.NoReplyDropped()
}

// Pending returns the number of queued ASDUs of class c (unbalanced) or
// in the send queue (balanced).
func (s *Server) Pending(c Class) int {
	s.station()
	if s.bal != nil {
		return len(s.out)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if c == Class2 {
		return len(s.class[1])
	}
	return len(s.class[0])
}

// Reply mirrors req with the given cause and P/N bit.
func (s *Server) Reply(req *asdu.ASDU, cause asdu.Cause, negative bool) error {
	return s.Send(req.Reply(cause, negative))
}

// Confirm sends the positive (de)activation confirmation of req.
func (s *Server) Confirm(req *asdu.ASDU) error {
	return s.Reply(req, telecontrol.Confirmation(req), false)
}

// Negative sends the negative (de)activation confirmation of req.
func (s *Server) Negative(req *asdu.ASDU) error {
	return s.Reply(req, telecontrol.Confirmation(req), true)
}

// Terminate sends the activation termination of req.
func (s *Server) Terminate(req *asdu.ASDU) error {
	return s.Reply(req, asdu.CauseActivationTerm, false)
}

// Reject mirrors req negatively with one of the "unknown ..." causes.
func (s *Server) Reject(req *asdu.ASDU, cause asdu.Cause) error {
	return s.Reply(req, cause, true)
}

// received is what the link's reader hands to the handler goroutine: a
// decoded ASDU, or why one did not decode.
type received struct {
	a   *asdu.ASDU
	err error
}

// receive takes user data from the link, on its reader. An ASDU that does
// not decode is accepted too: the handler goroutine logs it and tells
// OnRequest, off the reader.
func (s *Server) receive(data []byte) bool {
	a, err := asdu.Decode(data, s.cfg.ASDU)
	s.inMu.Lock()
	defer s.inMu.Unlock()
	if s.inClosed {
		return false // closed: not accepted
	}
	select {
	case s.in <- received{a: a, err: err}:
		return true
	default:
		return false // busy: NACK with DFC
	}
}

// undecodable reports an ASDU that did not decode, on the handler
// goroutine.
func (s *Server) undecodable(err error) {
	s.log.Warn("undecodable ASDU dropped", "error", err)
	s.observe(0, nil, OutcomeUndecodable, err)
}

// reportDropped reports what the station accepted or queued and will never
// handle or send, once its goroutines have ended: each control-direction
// ASDU the link layer acknowledged that the Handler did not get, to
// OnRequest as [OutcomeDropped], and in one Warn entry together with the
// monitor-direction ASDUs still queued.
func (s *Server) reportDropped() {
	s.inMu.Lock()
	s.inClosed = true
	dropped := s.dropped
	s.dropped = nil
	var bad []error
	for len(s.in) > 0 {
		r := <-s.in
		if r.err != nil {
			bad = append(bad, r.err)
			continue
		}
		dropped = append(dropped, r.a)
	}
	s.inMu.Unlock()
	s.tellUp() // a change the handler goroutine did not get to
	for _, err := range bad {
		s.undecodable(err)
	}
	s.mu.Lock()
	queued := len(s.class[0]) + len(s.class[1])
	s.class = [2][][]byte{}
	s.mu.Unlock()
	if s.out != nil {
		for len(s.out) > 0 {
			<-s.out
			queued++
		}
	}
	if len(dropped) == 0 && queued == 0 {
		return
	}
	s.log.Warn("ASDUs dropped at close", "received", len(dropped), "queued", queued)
	for _, a := range dropped {
		s.observe(0, a, OutcomeDropped, iec101.ErrClosed)
	}
}

func (s *Server) handle() {
	// A Handler or Authorizer that ends this goroutine (runtime.Goexit)
	// would leave the station without anyone to take its requests: it is
	// stopped instead.
	normal := false
	defer func() {
		if !normal {
			s.log.Error("callback ended its goroutine", "goroutine", "handler")
			s.stop(iec101.ErrCallbackExited)
		}
	}()
	s.handleLoop()
	normal = true
}

func (s *Server) handleLoop() {
	s.handlerID.Store(callback.Goroutine())
	var seq uint64
	for {
		select {
		case <-s.up:
			s.tellUp()
		case r := <-s.in:
			s.tellUp() // the change comes before what was received after it
			if r.err != nil {
				s.undecodable(r.err)
				continue
			}
			if s.ctx.Err() != nil {
				s.inMu.Lock()
				s.dropped = append(s.dropped, r.a) // reported by close
				s.inMu.Unlock()
				return // closed from a callback
			}
			a := r.a
			seq++
			if s.cfg.Strict && !s.admit(a) {
				s.observe(seq, a, OutcomeProfileRefused, iec101.ErrProfile)
				continue
			}
			if !s.decide(seq, a) {
				continue
			}
			h := s.cfg.Handler
			if h == nil {
				_ = s.Reject(a, asdu.CauseUnknownType)
				continue
			}
			if err := s.running.Call(s.log, "Handler", func() { h.HandleASDU(s, a) }); err != nil {
				s.stop(err)
				return
			}
		case <-s.ctx.Done():
			return
		}
	}
}

// admit applies the profile checks of Params.Strict to a received ASDU: one
// that fails is mirrored negatively with the "unknown ..." cause that fits
// (IEC 60870-5-101:2003 7.2.3), or dropped.
func (s *Server) admit(a *asdu.ASDU) bool {
	err := iec101.Validate(a, s.cfg.ASDU)
	if err == nil {
		return true
	}
	s.log.Warn("ASDU refused by the IEC 60870-5-101 profile", "asdu", a.String(), "error", err)
	var pe *iec101.ProfileError
	if errors.As(err, &pe) && pe.Cause != 0 && a.Type.InControlDirection() {
		// The mirror itself would fail the checks (reserved type, cause 0,
		// common address 0): sent without them.
		r := a.Reply(pe.Cause, true)
		if raw, err := r.Encode(s.cfg.ASDU); err == nil {
			_ = s.queue(raw, Class1)
		}
	}
	return false
}

func (s *Server) endOfInit(coi uint8) {
	if s.cfg.NoEndOfInit {
		return
	}
	if coi == asdu.InitLocalPowerOn {
		coi = s.cfg.InitCause
	}
	_ = s.Send(asdu.New(asdu.CauseInitialized, s.cfg.CommonAddr, asdu.EndOfInitialization{Cause: coi}))
}

type secondaryUser struct{ s *Server }

func (u secondaryUser) UserData(data []byte, _ bool) bool { return u.s.receive(data) }

func (u secondaryUser) pop(i int) []byte {
	u.s.mu.Lock()
	defer u.s.mu.Unlock()
	q := u.s.class[i]
	if len(q) == 0 {
		return nil
	}
	d := q[0]
	u.s.class[i] = q[1:]
	return d
}

func (u secondaryUser) Class1() []byte { return u.pop(0) }
func (u secondaryUser) Class2() []byte { return u.pop(1) }

func (u secondaryUser) HasClass1() bool {
	u.s.mu.Lock()
	defer u.s.mu.Unlock()
	return len(u.s.class[0]) > 0
}

func (u secondaryUser) Reset(user bool) {
	s := u.s
	if user {
		// Reset of user process: discard what was queued (IEC 60870-5-2
		// 5.1, function code 1).
		s.mu.Lock()
		s.class = [2][][]byte{}
		s.mu.Unlock()
		s.endOfInit(asdu.InitRemoteReset)
		return
	}
	s.linkUp()
	s.mu.Lock()
	first := !s.initSent
	s.initSent = true
	s.mu.Unlock()
	if first {
		s.endOfInit(asdu.InitLocalPowerOn)
	}
}

// sendBalanced sends one ASDU, again while the controlling station refuses
// it as busy: NACK, or DFC that stays set (IEC 60870-5-101:2003 figure 8,
// "secondary link busy").
func (s *Server) sendBalanced(raw []byte) error {
	for {
		err := s.bal.Send(s.ctx, raw)
		if !errors.Is(err, link.ErrNack) && !errors.Is(err, link.ErrDataFlow) {
			return err
		}
		s.log.Debug("controlling station busy, sending again", "error", err)
		t := time.NewTimer(s.cfg.Link.Timeout)
		select {
		case <-t.C:
		case <-s.ctx.Done():
			t.Stop()
			return err
		}
	}
}

// busy reports a handler queue more than half full: the link sets DFC and
// refuses further user data (IEC 60870-5-101:2003 figures 6 and 9).
func (s *Server) busy() bool { return len(s.in) > cap(s.in)/2 }

func (u secondaryUser) Busy() bool { return u.s.busy() }

type balancedUser struct{ s *Server }

func (u balancedUser) Busy() bool { return u.s.busy() }

func (u balancedUser) UserData(data []byte) bool { return u.s.receive(data) }

func (u balancedUser) Reset(user bool) {
	if user {
		u.s.endOfInit(asdu.InitRemoteReset)
	}
}

func (s *Server) runBalanced() {
	normal := false
	defer func() {
		if !normal {
			s.log.Error("callback ended its goroutine", "goroutine", "supervisor")
			s.stop(iec101.ErrCallbackExited)
		}
	}()
	s.superviseBalanced()
	normal = true
}

func (s *Server) superviseBalanced() {
	s.superID.Store(callback.Goroutine())
	for s.ctx.Err() == nil {
		if err := s.bal.Init(s.ctx); err != nil {
			s.log.Debug("link init failed", "error", err)
			t := time.NewTimer(s.cfg.RetryInterval)
			select {
			case <-t.C:
			case <-s.ctx.Done():
				t.Stop()
				return
			}
			continue
		}
		s.setState(iec101.StateUp, nil)
		s.mu.Lock()
		first := !s.initSent
		s.initSent = true
		s.mu.Unlock()
		if first {
			s.endOfInit(asdu.InitLocalPowerOn)
		}
		for s.ctx.Err() == nil {
			var raw []byte
			select {
			case raw = <-s.out:
			case <-s.ctx.Done():
				return
			}
			if err := s.sendBalanced(raw); err != nil {
				s.log.Warn("send failed", "error", err)
				if errors.Is(err, link.ErrTimeout) {
					s.setState(iec101.StateDown, err)
					break
				}
			}
		}
	}
}
