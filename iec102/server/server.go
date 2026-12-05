// SPDX-License-Identifier: MIT

// Package server is the controlled station of IEC 60870-5-102, the
// integrated total station (a meter or data concentrator): the secondary
// station of unbalanced transmission. It answers the link procedures of
// the controlling station and serves the standard read commands from a
// [Store] of records:
//
//   - C_RD_NA_2 with P_MP_NA_2 (cause 5), from [Config.ProductSpec];
//   - C_TI_NA_2 with M_TI_TA_2 (cause 5), from [Config.Clock];
//   - C_CI_NA_2 .. C_CI_NU_2 with the activation confirmation (cause 7),
//     the selected integration periods as M_IT_TA_2 .. M_IT_TM_2 (cause 5)
//     and the activation termination (cause 10);
//   - C_SP_NA_2 and C_SP_NB_2 the same way with M_SP_TA_2.
//
// A request it cannot serve is mirrored with a cause of refusal: 16 for a
// record address the store does not hold, 14 for a record without
// integrated totals of the requested family (or an unknown type without a
// [Handler]), 18 when no integration period matches, 17 when the address
// range selects no total. These procedures and the choice of causes are
// interpretations of the Beckhoff TS650x manual (section 9.1.11 names the
// causes) and of the recorded traffic; see docs/iec102/INTEROPERABILITY.md.
//
// Every other ASDU (the REE profile's session, clock setting and tariff
// requests, private types) goes to the [Handler], which answers through
// [Server.Send] and [Server.Mirror]. Answers are class 2 data: the
// controlling stations we compare with (gisce/iec870ree,
// daiiniel/IEC60870-5-102) poll class 2 only.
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
	"github.com/otfabric/go-iec60870-5/iec102"
	"github.com/otfabric/go-iec60870-5/internal/callback"
	"github.com/otfabric/go-iec60870-5/internal/lifecycle"
	"github.com/otfabric/go-iec60870-5/internal/linklane"
	"github.com/otfabric/go-iec60870-5/internal/logx"
	"github.com/otfabric/go-iec60870-5/link"
)

// Handler handles the control-direction ASDUs the server does not answer
// itself. Calls are made one at a time from a goroutine of the server; the
// handler answers through the Server, whose methods it may call. Close
// from the handler does not wait for the handler's goroutine: it returns
// at once, and the close completes when the handler has returned. A
// handler that does not return normally is logged with its stack and
// closes the server; [Server.Err] reports it, wrapping
// [iec102.ErrCallbackExited] for one that ended its goroutine
// (runtime.Goexit).
//
// The ASDU is the handler's own: a new one is decoded for each call and the
// server keeps no reference to it, so the handler may keep or modify it.
type Handler interface {
	HandleASDU(s *Server, a *iec102.ASDU)
}

// HandlerFunc adapts a function to [Handler].
type HandlerFunc func(s *Server, a *iec102.ASDU)

// HandleASDU calls f.
func (f HandlerFunc) HandleASDU(s *Server, a *iec102.ASDU) { f(s, a) }

// DefaultQueueSize bounds the class 2 queue when [Config.QueueSize] is
// zero.
const DefaultQueueSize = 4096

// ErrQueueFull reports that an ASDU could not be queued for transmission.
var ErrQueueFull = errors.New("iec102: send queue full")

// Config configures a server.
type Config struct {
	// Link holds the link options; Link.FT12 is set from LinkAddrSize.
	Link link.Config
	// LinkAddrSize is the size of the link address field: 1 or 2 octets,
	// [iec102.NoLinkAddr] for none. Zero means
	// [iec102.DefaultLinkAddrSize].
	LinkAddrSize int
	// LinkAddr is this station's link address.
	LinkAddr uint16
	// CommonAddr is the common address of ASDU (measuring point address)
	// this station serves; requests to another are refused with cause 16.
	CommonAddr uint16
	// Params are the codec parameters.
	Params iec102.Params

	// ProductSpec answers C_RD_NA_2.
	ProductSpec iec102.ProductSpec
	// Store holds the records the server serves. Nil serves none.
	Store *Store
	// Clock returns the station's time for C_TI_NA_2. Nil means time.Now.
	// A Clock that does not return normally closes the server, as for the
	// Handler.
	Clock func() time.Time

	// Handler handles the other control-direction ASDUs. Nil refuses them
	// with cause 14.
	Handler Handler
	// QueueSize bounds the class 2 queue. Zero means [DefaultQueueSize].
	QueueSize int
	// PaceAnswers makes the server queue the answers it builds itself (to
	// C_RD_NA_2, C_TI_NA_2 and the reads of integrated totals and single
	// points, refusals included) as the controlling station polls class 2:
	// while the queue is full, the server waits for a poll to take an ASDU
	// before it queues the next, so an answer longer than QueueSize goes
	// out whole, its termination included. Meanwhile it serves no other
	// request: up to 16 wait, and more are refused with NACK and DFC set.
	// A reset of remote link, which empties the queue, ends the wait and
	// drops the rest of the answer; Close ends it too. Other ASDUs sent
	// meanwhile ([Server.Send], [Server.Mirror], the Handler's) are not
	// paced and can find the queue full ([ErrQueueFull]).
	//
	// Off by default: an answer is queued until the queue is full, and the
	// rest of it, the termination included, is dropped and logged as
	// "answer not queued".
	PaceAnswers bool
	// OnState is called with each change of the link state: on the
	// goroutine that serves the requests for the change to StateUp that a
	// reset of remote link makes (after the link layer has acknowledged
	// the reset, and before the requests received after it are served),
	// and on the goroutine that completes Close for StateClosed. The calls
	// come one at a time and in the order of the changes, StateClosed
	// last: Close waits for a call in progress before it reports
	// StateClosed. No lock of the server or of its link is held while it
	// runs, and a slow OnState does not delay the link layer's answers; it
	// delays the requests, as a slow Handler does. It may call Close, which
	// then does not wait for the goroutine it runs on. An OnState that does
	// not return normally is logged and closes the server, as for the
	// Handler.
	OnState func(s iec102.State, err error)
	// Logger receives the log entries; nil is silent.
	Logger iec60870.Logger

	// Authorizer, when set, decides every control-direction ASDU before
	// the server serves it; see [Request] for what it is asked and how a
	// refusal is answered.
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

// Server is an integrated total station.
type Server struct {
	// running counts the callbacks in progress, for Shutdown.
	running callback.Running
	cfg     Config
	log     *logx.Logger
	sec     *link.Secondary
	built   chan struct{} // closed when New has stored sec (see station)
	budget  int           // largest ASDU one frame carries

	mu    sync.Mutex
	queue [][]byte
	state iec102.State

	in     chan []byte
	ctx    context.Context
	cancel context.CancelFunc
	// tail completes the close on the last of the server's goroutines:
	// work and the link (until its OnStopped).
	tail   *lifecycle.Tail
	closer lifecycle.Closer

	// With Config.PaceAnswers: room is signalled when a poll takes an ASDU
	// of the queue or a reset of remote link empties it; resets counts the
	// resets, under mu.
	room   chan struct{}
	resets uint64

	workID    atomic.Uint64 // the goroutine of work
	notQueued atomic.Uint64 // answers cut short, "answer not queued"
	failMu    sync.Mutex
	failed    error // why a callback stopped the server

	// up is signalled when a reset of remote link changed the state to
	// StateUp: the goroutine of work tells OnState.
	up chan struct{}
	// upPending is set with the signal and cleared by the call that tells.
	upPending atomic.Bool

	// notifying is held while a change of the link state is made and told,
	// so that OnState is called one change at a time and in their order.
	notifying chan struct{}
}

// New starts a server on rw. Close stops it and closes rw when it is an
// io.Closer.
func New(rw io.ReadWriter, cfg Config) (*Server, error) {
	fp, err := iec102.LinkParams(cfg.LinkAddrSize)
	if err != nil {
		return nil, err
	}
	if err := cfg.Params.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %w", iec102.ErrInvalidConfig, err)
	}
	cfg.Link.FT12 = fp
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = DefaultQueueSize
	}
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	if cfg.Store == nil {
		cfg.Store = NewStore()
	}
	s := &Server{
		cfg:       cfg,
		log:       logx.New(cfg.Logger, "iec102.server", "link", cfg.LinkAddr),
		budget:    min(fp.MaxData(), iec102.MaxSize),
		in:        make(chan []byte, 16),
		notifying: make(chan struct{}, 1),
		room:      make(chan struct{}, 1),
		up:        make(chan struct{}, 1),
		built:     make(chan struct{}),
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	lc := cfg.Link
	if lc.Logger == nil {
		lc.Logger = cfg.Logger
	}
	s.tail = lifecycle.NewTail(s.finish)
	s.closer = lifecycle.Closer{Tail: s.tail, Stop: s.stopParts, Inside: s.own, Drain: s.cfg.DrainTimeout}
	s.closer.StopAside = s.running.Aside
	s.closer.Prepare = func() { s.cancel() }
	lc.OnFrame = callback.Counted(&s.running, lc.OnFrame)
	lc.OnDiscard = callback.Counted(&s.running, lc.OnDiscard)
	lc.OnStopped = s.linkStopped(callback.CountedFunc(&s.running, lc.OnStopped))
	s.tail.Hold() // the link's, released when it has stopped
	sec, err := link.NewSecondary(rw, lc, cfg.LinkAddr, (*linkUser)(s))
	if err != nil {
		s.cancel()
		return nil, fmt.Errorf("%w: %w", iec102.ErrInvalidConfig, err)
	}
	s.sec = sec
	close(s.built)
	s.running.Lanes(s.tail, slices.Concat(s.log.Lanes(), linklane.Of(sec))...)
	s.tail.Go(s.work)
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

// Close stops the station. Close is safe to call more than once and from
// several goroutines: the first call closes the transport and returns its
// error; later calls return nil.
//
// Called from a callback (the Handler, the Clock, OnState, the link's
// OnFrame, OnDiscard and OnStopped), Close cannot wait for that callback:
// it stops the server and returns nil at once, and the close completes,
// StateClosed reported included, on the server's goroutine that ends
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
func (s *Server) DroppedObservations() uint64 { return s.log.Dropped() + s.sec.DroppedLogEntries() }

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

// own reports whether the caller runs on the goroutine of work, in a
// callback of the link, or the end of the close.
func (s *Server) own() bool {
	return callback.Goroutine() == s.workID.Load() || s.running.Inside() || s.tail.Finishing()
}

// station waits until New has stored the link station. New starts the
// link before it can store it, and a frame the link reads at once can
// reach the server's methods on the link's reader before New has stored it.
func (s *Server) station() { <-s.built }

// stopParts stops the server's parts without waiting for them, for the
// first close.
func (s *Server) stopParts() error {
	s.cancel()
	s.station()
	return s.sec.Shutdown()
}

// finish completes the close on the server's goroutine that ends last.
func (s *Server) finish() {
	s.tellUp() // a change the goroutine of work did not get to
	s.setState(iec102.StateClosed, nil)
}

// stop ends the server after a callback did not return normally: Err
// reports err from now on, unless the server was closing already.
func (s *Server) stop(err error) {
	s.failMu.Lock()
	if s.failed == nil && s.ctx.Err() == nil {
		s.failed = fmt.Errorf("%w: %w", iec102.ErrClosed, err)
	}
	s.failMu.Unlock()
	s.closer.Begin()
}

// Done is closed when the station stops: after Close, a transport
// failure, or a callback that did not return normally. Err tells which.
func (s *Server) Done() <-chan struct{} {
	s.station()
	return s.sec.Done()
}

// NotQueued returns how many answers were not queued whole since the
// server started (each also logged as "answer not queued"): the queue was
// full, without Config.PaceAnswers, or the server stopped.
func (s *Server) NotQueued() uint64 { return s.notQueued.Load() }

// NoReplyDropped returns how many messages of user data without reply
// (function 4) the station lost since it started because its queue of
// requests was full: no answer tells the controlling station.
func (s *Server) NoReplyDropped() uint64 {
	s.station()
	return s.sec.NoReplyDropped()
}

// Err returns the error that stopped the station: the transport's, or that
// of a callback that did not return normally (wrapping
// [iec102.ErrClosed]); nil while it runs or after Close.
func (s *Server) Err() error {
	s.failMu.Lock()
	failed := s.failed
	s.failMu.Unlock()
	if failed != nil {
		return failed
	}
	s.station()
	return s.sec.Err()
}

// State returns the link state: up after the first reset of remote link.
func (s *Server) State() iec102.State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

// CommonAddr returns the common address of ASDU the server serves.
func (s *Server) CommonAddr() uint16 { return s.cfg.CommonAddr }

// Params returns the codec parameters.
func (s *Server) Params() iec102.Params { return s.cfg.Params }

// Now returns the station's time.
func (s *Server) Now() time.Time { return s.cfg.Clock() }

// Store returns the store of records.
func (s *Server) Store() *Store { return s.cfg.Store }

// setState records a change of the link state and tells OnState, one change
// at a time.
func (s *Server) setState(st iec102.State, err error) {
	s.notifying <- struct{}{}
	defer func() { <-s.notifying }()
	s.mu.Lock()
	if s.state == st || s.state == iec102.StateClosed {
		s.mu.Unlock()
		return
	}
	s.state = st
	s.mu.Unlock()
	s.report(st, err)
}

// linkUp records the change to StateUp that a reset of remote link makes.
// It runs on the link's reader, under the lock of the secondary station,
// so OnState is not called here: the goroutine of work tells it (tellUp),
// ahead of the requests received after the reset.
func (s *Server) linkUp() {
	s.mu.Lock()
	changed := s.state != iec102.StateUp && s.state != iec102.StateClosed
	if changed {
		s.state = iec102.StateUp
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
	s.report(iec102.StateUp, nil)
}

// report logs a change of the link state and tells OnState.
func (s *Server) report(st iec102.State, err error) {
	s.log.Info("link state", "state", st.String(), "error", err)
	if f := s.cfg.OnState; f != nil {
		if cerr := s.running.Call(s.log, "OnState", func() { f(st, err) }); cerr != nil {
			s.stop(cerr)
		}
	}
}

// Send queues a monitor-direction ASDU as class 2 data. After Close, or
// once the transport failed, it returns an error wrapping
// [iec102.ErrClosed].
func (s *Server) Send(a *iec102.ASDU) error {
	raw, err := s.encode(a)
	if err != nil {
		return err
	}
	if err := s.ended(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == iec102.StateClosed {
		return iec102.ErrClosed
	}
	if len(s.queue) >= s.cfg.QueueSize {
		return ErrQueueFull
	}
	s.queue = append(s.queue, raw)
	return nil
}

// encode encodes a monitor-direction ASDU that one frame carries.
func (s *Server) encode(a *iec102.ASDU) ([]byte, error) {
	raw, err := a.Encode(s.cfg.Params)
	if err != nil {
		return nil, err
	}
	if len(raw) > s.budget {
		return nil, fmt.Errorf("%w: %d octets, the link carries %d", iec102.ErrTooLong, len(raw), s.budget)
	}
	return raw, nil
}

// Mirror queues the request req with cause c: a confirmation (7), a
// termination (10) or a refusal (13..18, or with the P/N bit).
func (s *Server) Mirror(req *iec102.ASDU, c iec102.Cause) error {
	m := *req
	m.Cause = c
	return s.Send(&m)
}

// errAbandoned is why the rest of a paced answer is not queued: a reset of
// remote link emptied the queue while the answer waited for room.
var errAbandoned = errors.New("iec102: the link was reset, the rest of the answer is dropped")

// answer is the server's own answer to one request.
type answer struct {
	s      *Server
	resets uint64 // the resets of remote link when the request was taken
}

// ended returns nil while the station runs. Once its transport failed it
// returns iec102.ErrClosed wrapping the transport's error: nothing queued
// then would be sent.
func (s *Server) ended() error {
	select {
	case <-s.Done():
		return lifecycle.Ended(iec102.ErrClosed, s.Err())
	default:
		return nil
	}
}

func (s *Server) newAnswer() answer {
	s.mu.Lock()
	defer s.mu.Unlock()
	return answer{s: s, resets: s.resets}
}

// send queues a as Send does, or, with Config.PaceAnswers, waits for room
// in the queue while it is full.
func (w answer) send(a *iec102.ASDU) error {
	s := w.s
	if !s.cfg.PaceAnswers {
		return s.Send(a)
	}
	raw, err := s.encode(a)
	if err != nil {
		return err
	}
	if err := s.ended(); err != nil {
		return err
	}
	for {
		s.mu.Lock()
		switch {
		case s.state == iec102.StateClosed:
			s.mu.Unlock()
			return iec102.ErrClosed
		case s.resets != w.resets:
			s.mu.Unlock()
			return errAbandoned
		case len(s.queue) < s.cfg.QueueSize:
			s.queue = append(s.queue, raw)
			s.mu.Unlock()
			return nil
		}
		s.mu.Unlock()
		select {
		case <-s.room:
		case <-s.ctx.Done():
			return iec102.ErrClosed
		}
	}
}

// mirror is Mirror for the server's own answer.
func (w answer) mirror(req *iec102.ASDU, c iec102.Cause) error {
	m := *req
	m.Cause = c
	return w.send(&m)
}

// roomMade tells a paced answer that waits that the queue has room.
func (s *Server) roomMade() {
	if s.cfg.PaceAnswers {
		select {
		case s.room <- struct{}{}:
		default:
		}
	}
}

// linkUser is the server as the link's SecondaryHandler.
type linkUser Server

func (u *linkUser) UserData(data []byte, _ bool) bool {
	select {
	case u.in <- data:
		return true
	default:
		return false
	}
}

func (u *linkUser) Class1() []byte  { return nil }
func (u *linkUser) HasClass1() bool { return false }

func (u *linkUser) Class2() []byte {
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.queue) == 0 {
		return nil
	}
	b := u.queue[0]
	u.queue = u.queue[1:]
	(*Server)(u).roomMade()
	return b
}

func (u *linkUser) Reset(user bool) {
	s := (*Server)(u)
	if !user {
		s.mu.Lock()
		s.queue = nil
		s.resets++
		s.mu.Unlock()
		s.roomMade()
		s.linkUp()
	}
}

func (s *Server) work() {
	// A Handler, Clock or Authorizer that ends this goroutine
	// (runtime.Goexit) would leave the station without anyone to serve its
	// requests: it is stopped instead.
	normal := false
	defer func() {
		if !normal {
			s.log.Error("callback ended its goroutine", "goroutine", "work")
			s.stop(iec102.ErrCallbackExited)
		}
	}()
	s.workLoop()
	normal = true
}

func (s *Server) workLoop() {
	s.workID.Store(callback.Goroutine())
	var seq uint64
	for {
		select {
		case <-s.up:
			s.tellUp()
		case data := <-s.in:
			s.tellUp() // the change comes before what was received after it
			if s.ctx.Err() != nil {
				return // Close from a callback came first
			}
			a, err := iec102.Decode(data, s.cfg.Params)
			if err != nil {
				s.log.Warn("undecodable ASDU dropped", "error", err)
				s.observe(0, nil, OutcomeUndecodable, err)
				continue
			}
			seq++
			if !s.decide(seq, data, a) {
				continue
			}
			// serve calls the application's Handler or Clock.
			name := "Handler"
			if r, ok := a.Body.(iec102.Read); ok && r.T == iec102.C_TI_NA_2 {
				name = "Clock"
			}
			var serr error
			if cerr := s.running.Call(s.log, name, func() { serr = s.serve(a) }); cerr != nil {
				s.stop(cerr)
				return
			}
			if serr != nil {
				s.notQueued.Add(1)
				s.log.Warn("answer not queued", "asdu", a.String(), "error", serr)
			}
		case <-s.ctx.Done():
			return
		}
	}
}

func (s *Server) serve(a *iec102.ASDU) error {
	w := s.newAnswer()
	if a.CommonAddr != s.cfg.CommonAddr {
		return w.mirror(a, iec102.CauseUnknownRecordAddr)
	}
	switch b := a.Body.(type) {
	case iec102.Read:
		switch b.T {
		case iec102.C_RD_NA_2:
			return w.send(iec102.New(iec102.CauseRequest, a.CommonAddr, a.Record, s.cfg.ProductSpec))
		case iec102.C_TI_NA_2:
			t := iec102.TimeBOf(s.cfg.Clock(), s.cfg.Params.Location)
			return w.send(iec102.New(iec102.CauseRequest, a.CommonAddr, a.Record, iec102.SystemTime{Time: t}))
		case iec102.C_SP_NA_2, iec102.C_SP_NB_2:
			return s.serveSinglePoints(w, a, b)
		default:
			return s.serveTotals(w, a, b)
		}
	}
	if s.cfg.Handler == nil {
		return w.mirror(a, iec102.CauseUnknownType)
	}
	s.cfg.Handler.HandleASDU(s, a)
	return nil
}

func (s *Server) serveTotals(w answer, a *iec102.ASDU, q iec102.Read) error {
	periods, cause := s.cfg.Store.selectTotals(a.Record, q)
	if cause != 0 {
		return w.mirror(a, cause)
	}
	if err := w.mirror(a, iec102.CauseActivationCon); err != nil {
		return err
	}
	for _, p := range periods {
		for _, part := range s.split(p) {
			if err := w.send(iec102.New(iec102.CauseRequest, a.CommonAddr, a.Record, part)); err != nil {
				return err
			}
		}
	}
	return w.mirror(a, iec102.CauseActivationTerm)
}

// split cuts a period into bodies that fit one frame.
func (s *Server) split(p iec102.IntegratedTotals) []iec102.IntegratedTotals {
	w, _ := p.T.IntegratedTotalsType()
	per := w + 2
	if p.Signed {
		per++
	}
	n := min(max((s.budget-s.cfg.Params.HeaderSize()-iec102.SizeTimeA)/per, 1), 127)
	if len(p.Totals) <= n {
		return []iec102.IntegratedTotals{p}
	}
	var out []iec102.IntegratedTotals
	for i := 0; i < len(p.Totals); i += n {
		q := p
		q.Totals = p.Totals[i:min(i+n, len(p.Totals))]
		out = append(out, q)
	}
	return out
}

func (s *Server) serveSinglePoints(w answer, a *iec102.ASDU, q iec102.Read) error {
	pts, ok := s.cfg.Store.selectPoints(a.Record, q)
	if !ok {
		return w.mirror(a, iec102.CauseUnknownRecordAddr)
	}
	if err := w.mirror(a, iec102.CauseActivationCon); err != nil {
		return err
	}
	n := min((s.budget-s.cfg.Params.HeaderSize())/(2+iec102.SizeTimeB), 127)
	for i := 0; i < len(pts); i += n {
		body := iec102.SinglePoints{Points: pts[i:min(i+n, len(pts))]}
		if err := w.send(iec102.New(iec102.CauseRequest, a.CommonAddr, a.Record, body)); err != nil {
			return err
		}
	}
	return w.mirror(a, iec102.CauseActivationTerm)
}
