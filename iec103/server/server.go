// SPDX-License-Identifier: MIT

// Package server is the protection equipment of IEC 60870-5-103: the
// secondary station of unbalanced transmission (clause 6.2.3). It answers
// the link procedures of the controlling system, hands control-direction
// ASDUs to a [Handler], transmits monitor-direction ASDUs as class 1 data
// (events, answers) or class 2 data (measurands) when polled, and runs the
// system functions itself:
//
//   - identification after reset CU and reset FCB, and once after start
//     (clause 7.4.1, table 8);
//   - time synchronization (clause 7.4.2): the server keeps the clock offset,
//     answers with ASDU 6 and flags its time tags invalid until the first
//     synchronization and when none came for [Config.SyncTimeout]. A
//     synchronization whose time is flagged invalid, or lies outside the
//     years 1970 to 2069 that CP56Time2a carries, is not applied: the clock
//     stays as it was, and an addressed one is answered with ASDU 6
//     carrying the station's time with IV set;
//   - the disturbance data transfer of clause 7.4.7 from a
//     [DisturbanceSource], when one is configured; the selection of a
//     record whose number of channels (NOC) or of values per channel
//     (NOE) does not fit its field is answered with TOO 34.
//
// The application answers general interrogations, general commands and
// generic services through the helpers [Server.AnswerGI],
// [Server.AckCommand], [Server.GenericAnswer] and
// [Server.GenericIdentAnswer].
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
	"github.com/otfabric/go-iec60870-5/cp"
	"github.com/otfabric/go-iec60870-5/ft12"
	"github.com/otfabric/go-iec60870-5/iec103"
	"github.com/otfabric/go-iec60870-5/internal/callback"
	"github.com/otfabric/go-iec60870-5/internal/lifecycle"
	"github.com/otfabric/go-iec60870-5/internal/linklane"
	"github.com/otfabric/go-iec60870-5/internal/logx"
	"github.com/otfabric/go-iec60870-5/link"
)

// Handler handles the control-direction ASDUs of the controlling system
// that the server does not handle itself: general interrogation (ASDU 7),
// general commands (ASDU 20), generic services (ASDUs 10 and 21), the
// disturbance orders (ASDUs 24 and 25) when no [DisturbanceSource] is
// configured, and any private ASDU. Calls are made one at a time from a
// goroutine of the server; the handler answers through the Server, whose
// methods it may call. Close from the handler does not wait for the
// handler's goroutine: it returns at once, and the close completes when
// the handler has returned. A handler that does not return normally is
// logged with its stack and closes the server; [Server.Err] reports it,
// wrapping [iec103.ErrCallbackExited] for one that ended its goroutine
// (runtime.Goexit).
//
// The ASDU is the handler's own: a new one is decoded for each call and the
// server keeps no reference to it, so the handler may keep or modify it.
type Handler interface {
	HandleASDU(s *Server, a *iec103.ASDU)
}

// HandlerFunc adapts a function to [Handler].
type HandlerFunc func(s *Server, a *iec103.ASDU)

// HandleASDU calls f.
func (f HandlerFunc) HandleASDU(s *Server, a *iec103.ASDU) { f(s, a) }

// Defaults of [Config].
const (
	DefaultQueueSize   = 1024
	DefaultSyncTimeout = 23 * time.Hour // clause 7.4.2
	// DefaultBitRate is the lower of the two standard rates of clause
	// 6.2.4 (9.6 and 19.2 kbit/s).
	DefaultBitRate = 9600
)

// syncFrameBits is the length in bits of the FT 1.2 frame of an ASDU 6
// with a one-octet link address: 68H L L 68H, C, A, 13 octets of ASDU, CS,
// 16H, 21 characters of 11 bits (start, 8 data, even parity, stop).
const syncFrameBits = 21 * 11

// Config configures a server.
type Config struct {
	// Link holds the link options. The address field is always one octet
	// (clause 6.2.3); Link.FT12 is set accordingly.
	Link link.Config
	// LinkAddr is this station's link address, 0..254.
	LinkAddr uint8
	// CommonAddr is the common address of ASDU. Zero means LinkAddr
	// (clause 7.2.4).
	CommonAddr uint8
	// Fun is the main function type of the equipment, which the
	// identification messages and the list of recorded disturbances carry
	// (table 8, note 2; clause 7.3.1.11). It is required: zero is refused
	// with [iec103.ErrInvalidConfig].
	Fun iec103.FunctionType
	// Identification is the body of the identification (ASDU 5).
	Identification iec103.Identification
	// StartCause is the cause of the identification sent once after start:
	// [iec103.CausePowerOn] (the default) or [iec103.CauseStartRestart]
	// for equipment that cannot tell power on from restart (clause 7.4.1).
	StartCause iec103.Cause

	// Handler handles control-direction ASDUs. Nil answers general
	// interrogations with an empty cycle and general commands negatively.
	Handler Handler
	// Disturbances, when set, makes the server run the disturbance data
	// transfer of clause 7.4.7 itself.
	Disturbances DisturbanceSource

	// QueueSize bounds each of the class 1 and class 2 queues. Zero means
	// [DefaultQueueSize]. Sending to a full queue returns [ErrQueueFull].
	QueueSize int
	// PaceChannels makes the server queue the ASDUs of a disturbance
	// channel (its ASDUs 30 and the ASDU 31 that ends it, clause 7.4.7) as
	// the controlling system polls class 1: while the class 1 queue is
	// full, the server waits for a poll to take an ASDU before it queues
	// the next, so a channel longer than QueueSize goes out whole, and a
	// record whose longest channel does not fit the queue is announced at
	// its selection. Meanwhile it takes no other control-direction ASDU:
	// they wait in its input, and DFC is set while that is more than half
	// full (clause 6.3). A reset of the communication unit or of the FCB
	// ends the transfer (clause 7.4.1) and the wait: the rest of the channel
	// is dropped, logged at Info "disturbance channel ended by a reset".
	// Close ends the wait too. Tags (ASDU 29) and other class 1 data sent
	// meanwhile are not paced and can find the queue full ([ErrQueueFull]).
	//
	// Off by default: a channel is queued all or none, and one that does
	// not fit the class 1 queue now ends with TOO 37; the selection of a
	// record whose longest channel cannot fit the queue at all is answered
	// with TOO 34.
	PaceChannels bool
	// Location is the time zone of the time tags; nil means UTC.
	Location *time.Location
	// SyncTimeout is how long time tags stay valid after the last time
	// synchronization. Zero means [DefaultSyncTimeout].
	SyncTimeout time.Duration
	// SyncDelay is added to a received synchronization time: the
	// transmission time of the ASDU 6, its length in bits times the bit
	// time (clause 7.4.2). Zero means the length of the FT 1.2 frame (21
	// characters of 11 bits) at BitRate; negative means no correction, for
	// a transport that is not a serial line.
	SyncDelay time.Duration
	// BitRate is the line speed in bit/s from which the default SyncDelay
	// is computed. Zero means [DefaultBitRate].
	BitRate int
	// AnswerBroadcastSync makes the server answer a broadcast time
	// synchronization (send/no reply to address 255) with the
	// monitor-direction ASDU 6 too. Off by default: figure 5 of clause
	// 7.4.2 has broadcast messages need no answer; an addressed
	// synchronization is always answered.
	AnswerBroadcastSync bool
	// OnTimeSync is called with each synchronization time the server
	// applies, from the goroutine that calls the Handler, under the same
	// rules as the Handler.
	OnTimeSync func(t time.Time, broadcast bool)

	// OnState is called with each change of the link state: on the
	// goroutine that calls the Handler for the change to StateUp that a
	// reset makes (after the link layer has acknowledged the reset, and
	// before the Handler gets the ASDUs received after it), and on the
	// goroutine that completes Close for StateClosed. The calls come one
	// at a time and in the order of the changes, StateClosed last: Close
	// waits for a call in progress before it reports StateClosed. No lock
	// of the server or of its link is held while it runs, and a slow
	// OnState does not delay the link layer's answers; it delays the
	// ASDUs, as a slow Handler does. It may call Close, which then does
	// not wait for the goroutine it runs on. An OnState that does not
	// return normally is logged and closes the server, as for the Handler.
	OnState func(s iec103.State, err error)
	// Logger receives the log entries; nil is silent.
	Logger iec60870.Logger

	// Authorizer, when set, decides every control-direction ASDU before
	// the server acts on it; see [Request] for what it is asked and how a
	// refusal is answered.
	Authorizer func(ctx context.Context, req Request) error
	// OnRequest, when set, is told the outcome of every ASDU the
	// controlling system sent; see [RequestEvent].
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
var ErrQueueFull = errors.New("iec103: send queue full")

// Class selects the data class of a monitor-direction ASDU.
type Class = link.Class

// Data classes: class 1 for events and answers, class 2 for cyclic
// measurands.
const (
	Class1 = link.Class1
	Class2 = link.Class2
)

// Server is the protection equipment.
type Server struct {
	// running counts the callbacks in progress, for Shutdown.
	running callback.Running
	cfg     Config
	ca      uint8
	log     *logx.Logger
	sec     *link.Secondary
	built   chan struct{} // closed when New has stored sec (see station)

	mu         sync.Mutex
	class      [2][]queued
	state      iec103.State
	started    bool // the start identification was sent
	cmdPending bool // a general command waits for its acknowledgement
	offset     time.Duration
	synced     time.Time
	dist       *distState
	resets     uint64 // resets of the CU or the FCB since start

	in     chan inbound
	ctx    context.Context
	cancel context.CancelFunc
	// tail completes the close on the last of the server's goroutines:
	// handle and the link (until its OnStopped).
	tail   *lifecycle.Tail
	closer lifecycle.Closer

	handleID atomic.Uint64 // the goroutine of handle
	failMu   sync.Mutex
	failed   error // why a callback stopped the server

	// up is signalled when a reset changed the state to StateUp: the
	// handler goroutine tells OnState.
	up chan struct{}
	// upPending is set with the signal and cleared by the call that tells.
	upPending atomic.Bool

	// room is signalled, with Config.PaceChannels, when a poll takes an
	// ASDU of class 1 or a reset ends the disturbance data transfer.
	room chan struct{}

	// notifying is held while a change of the link state is made and told,
	// so that OnState is called one change at a time and in their order.
	notifying chan struct{}
}

// queued is a monitor-direction ASDU waiting to be polled; cycle marks the
// answers of a general interrogation (of generic data), which a new one
// replaces (clauses 7.4.3 and 7.4.8.7).
type queued struct {
	raw   []byte
	cycle cycle
}

type cycle uint8

const (
	noCycle  cycle = iota
	giCycle        // answers to ASDU 7, the termination, the list after it
	ggiCycle       // answers to the general interrogation of generic data
)

type inbound struct {
	a         *iec103.ASDU
	err       error  // why the user data did not decode; a is nil
	raw       []byte // what a was decoded from
	broadcast bool
	at        time.Time
	resets    uint64 // the station's resets when it was received
}

// New starts a protection equipment station on rw. Close stops it and
// closes rw when it is an io.Closer.
func New(rw io.ReadWriter, cfg Config) (*Server, error) {
	if cfg.LinkAddr == 255 {
		return nil, fmt.Errorf("%w: link address 255 is the broadcast address", iec103.ErrInvalidConfig)
	}
	if cfg.Fun == 0 {
		return nil, fmt.Errorf("%w: no function type (Config.Fun)", iec103.ErrInvalidConfig)
	}
	if cfg.BitRate < 0 {
		return nil, fmt.Errorf("%w: bit rate %d", iec103.ErrInvalidConfig, cfg.BitRate)
	}
	if cfg.BitRate == 0 {
		cfg.BitRate = DefaultBitRate
	}
	switch {
	case cfg.SyncDelay == 0:
		cfg.SyncDelay = time.Duration(syncFrameBits) * time.Second / time.Duration(cfg.BitRate)
	case cfg.SyncDelay < 0:
		cfg.SyncDelay = 0
	}
	cfg.Link.FT12 = ft12.Params{AddrSize: 1}
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = DefaultQueueSize
	}
	if cfg.SyncTimeout <= 0 {
		cfg.SyncTimeout = DefaultSyncTimeout
	}
	if cfg.StartCause == 0 {
		cfg.StartCause = iec103.CausePowerOn
	}
	if cfg.StartCause != iec103.CausePowerOn && cfg.StartCause != iec103.CauseStartRestart {
		return nil, fmt.Errorf("%w: start cause %s", iec103.ErrInvalidConfig, cfg.StartCause)
	}
	s := &Server{
		cfg:       cfg,
		ca:        cfg.CommonAddr,
		log:       logx.New(cfg.Logger, "iec103.server", "link", cfg.LinkAddr),
		in:        make(chan inbound, 64),
		notifying: make(chan struct{}, 1),
		up:        make(chan struct{}, 1),
		room:      make(chan struct{}, 1),
		built:     make(chan struct{}),
	}
	if s.ca == 0 {
		s.ca = cfg.LinkAddr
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
	user := callback.CountedFunc(&s.running, lc.OnStopped)
	lc.OnStopped = func() {
		defer s.tail.Release()
		if user != nil {
			user()
		}
	}
	s.tail.Hold() // the link's, released when it has stopped
	var err error
	s.sec, err = link.NewSecondary(rw, lc, uint16(cfg.LinkAddr), secondaryUser{s})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", iec103.ErrInvalidConfig, err)
	}
	close(s.built)
	s.running.Lanes(s.tail, slices.Concat(s.log.Lanes(), linklane.Of(s.sec))...)
	s.tail.Go(s.handle)
	return s, nil
}

// Close stops the station. Close is safe to call more than once and from
// several goroutines: the first call closes the transport and returns its
// error; later calls return nil.
//
// Called from a callback (the Handler, OnTimeSync, the
// [DisturbanceSource], OnState, the link's OnFrame, OnDiscard and
// OnStopped), Close cannot wait for that callback: it stops the server and
// returns nil at once, and the close completes, StateClosed reported
// included, on the server's goroutine that ends last, when the callback
// has returned. No goroutine is started to wait for it.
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

// own reports whether the caller runs on the handler goroutine, in a
// callback of the link, or the end of the close.
func (s *Server) own() bool {
	return callback.Goroutine() == s.handleID.Load() || s.running.Inside() || s.tail.Finishing()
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
	s.tellUp() // a change the handler goroutine did not get to
	s.setState(iec103.StateClosed, nil)
}

// stop ends the server after a callback did not return normally: Err
// reports err from now on, unless the server was closing already.
func (s *Server) stop(err error) {
	s.failMu.Lock()
	if s.failed == nil && s.ctx.Err() == nil {
		s.failed = fmt.Errorf("%w: %w", iec103.ErrClosed, err)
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

// Err returns the error that stopped the station: the transport's, or that
// of a callback that did not return normally (wrapping
// [iec103.ErrClosed]); nil while it runs or after Close.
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

// State returns the link state: up once the controlling system reset the
// link.
func (s *Server) State() iec103.State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

// CommonAddr returns the common address of ASDU of the station.
func (s *Server) CommonAddr() uint8 { return s.ca }

// setState records a change of the link state and tells OnState, one change
// at a time.
func (s *Server) setState(st iec103.State, err error) {
	s.notifying <- struct{}{}
	defer func() { <-s.notifying }()
	s.mu.Lock()
	if s.state == st || s.state == iec103.StateClosed {
		s.mu.Unlock()
		return
	}
	s.state = st
	s.mu.Unlock()
	s.report(st, err)
}

// tellUp tells OnState of the change to StateUp that reset recorded, if one
// waits.
func (s *Server) tellUp() {
	if s.upPending.Swap(false) {
		s.reportUp()
	}
}

// reportUp tells OnState of the change to StateUp that reset recorded.
func (s *Server) reportUp() {
	s.notifying <- struct{}{}
	defer func() { <-s.notifying }()
	s.report(iec103.StateUp, nil)
}

// report logs a change of the link state and tells OnState.
func (s *Server) report(st iec103.State, err error) {
	s.log.Info("link state", "state", st.String(), "error", err)
	if f := s.cfg.OnState; f != nil {
		if cerr := s.running.Call(s.log, "OnState", func() { f(st, err) }); cerr != nil {
			s.stop(cerr)
		}
	}
}

// Now returns the station's time as a time tag: the local clock corrected
// by the last synchronization, with IV set before the first one and when
// the last is older than [Config.SyncTimeout] (clause 7.4.2).
func (s *Server) Now() cp.Timestamp {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	return cp.Timestamp{Time: now.Add(s.offset), Invalid: s.synced.IsZero() || now.Sub(s.synced) > s.cfg.SyncTimeout}
}

// Send queues a monitor-direction ASDU as class 1 or class 2 data. After
// Close, or once the transport failed, it returns an error wrapping
// [iec103.ErrClosed].
func (s *Server) Send(a *iec103.ASDU, c Class) error { return s.send(a, c, noCycle) }

func (s *Server) send(a *iec103.ASDU, c Class, cy cycle) error {
	raw, err := a.AppendIn(nil, s.cfg.Location)
	if err != nil {
		return err
	}
	return s.queue(queued{raw: raw, cycle: cy}, c, false)
}

// purge drops the queued answers of an interrupted interrogation cycle.
func (s *Server) purge(cy cycle) {
	s.mu.Lock()
	var q []queued
	for _, x := range s.class[0] {
		if x.cycle != cy {
			q = append(q, x)
		}
	}
	n := len(s.class[0]) - len(q)
	s.class[0] = q
	s.mu.Unlock()
	if n > 0 {
		s.log.Debug("interrogation cycle aborted", "dropped", n)
	}
}

func (s *Server) queue(raw queued, c Class, front bool) error {
	if s.ctx.Err() != nil {
		return iec103.ErrClosed
	}
	if err := s.ended(); err != nil {
		return err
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
	if front {
		s.class[i] = append([]queued{raw}, s.class[i]...)
	} else {
		s.class[i] = append(s.class[i], raw)
	}
	return nil
}

// ended returns nil while the station runs. Once its transport failed it
// returns iec103.ErrClosed wrapping the transport's error: nothing queued
// then would be sent.
func (s *Server) ended() error {
	select {
	case <-s.Done():
		return lifecycle.Ended(iec103.ErrClosed, s.Err())
	default:
		return nil
	}
}

// NoReplyDropped returns how many messages of user data without reply
// (function 4, addressed or broadcast, a broadcast time synchronization
// among them) the station lost since it started because its queue to the
// Handler was full: no answer tells the controlling system.
func (s *Server) NoReplyDropped() uint64 {
	s.station()
	return s.sec.NoReplyDropped()
}

// Pending returns the number of queued ASDUs of class c.
func (s *Server) Pending(c Class) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c == Class2 {
		return len(s.class[1])
	}
	return len(s.class[0])
}

// Event queues a time-tagged message (ASDU 1) with the station's time as
// class 1 data.
func (s *Server) Event(cause iec103.Cause, fun iec103.FunctionType, inf iec103.InfoNumber, dpi iec103.DPI) error {
	return s.Send(iec103.New(cause, s.ca, fun, inf, iec103.TimeTagged{DPI: dpi, Time: s.Now()}), Class1)
}

// AnswerGI answers the general interrogation req (ASDU 7, clause 7.4.3):
// it queues data with cause 9, the scan number as SIN of time-tagged
// messages, then the termination (ASDU 8) with the scan number. With a
// [DisturbanceSource] the list of recorded disturbances follows (ASDU 23,
// cause 31, with the function type of the equipment, clauses 7.3.1.11 and
// 7.4.7). A new ASDU 7 that arrives before the cycle was polled drops what
// is left of it, termination included (clause 7.4.3). A req whose body is
// not a general interrogation ([iec103.GIInit]), such as an ASDU 7 with a
// private cause that decodes as [iec103.Raw], returns an error wrapping
// [iec103.ErrInvalid] and queues nothing.
func (s *Server) AnswerGI(req *iec103.ASDU, data ...*iec103.ASDU) error {
	var gi iec103.GIInit
	if req != nil {
		var ok bool
		if gi, ok = req.Body.(iec103.GIInit); !ok {
			req = nil
		}
	}
	if req == nil {
		return fmt.Errorf("%w: AnswerGI needs a general interrogation (ASDU 7)", iec103.ErrInvalid)
	}
	scn := gi.SCN
	for _, a := range data {
		c := *a
		c.Cause = iec103.CauseGI
		switch b := c.Body.(type) {
		case iec103.TimeTagged:
			b.SIN = scn
			c.Body = b
		case iec103.RelTimeTagged:
			b.SIN = scn
			c.Body = b
		}
		if err := s.send(&c, Class1, giCycle); err != nil {
			return err
		}
	}
	if err := s.send(iec103.New(iec103.CauseGITermination, s.ca, iec103.FunGlobal, iec103.InfGIEnd, iec103.GITermination{SCN: scn}), Class1, giCycle); err != nil {
		return err
	}
	if s.cfg.Disturbances != nil {
		return s.sendList(giCycle)
	}
	return nil
}

// AckCommand acknowledges the general command req (clause 7.4.4): ASDU 1
// with the FUN and INF of the command, cause 20 (positive) or 21
// (negative), the DCO as DPI and the RII as SIN. A positive command is
// followed by the change of state with cause 12, which the application
// sends ([Server.Event]). A req whose body is not a general command
// ([iec103.GeneralCommand]), such as an ASDU 20 with a private cause that
// decodes as [iec103.Raw], returns an error wrapping [iec103.ErrInvalid]
// and acknowledges nothing.
func (s *Server) AckCommand(req *iec103.ASDU, positive bool) error {
	cmd, err := generalCommand(req)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.cmdPending = false
	s.mu.Unlock()
	return s.ackCommand(req, cmd, positive)
}

func generalCommand(req *iec103.ASDU) (iec103.GeneralCommand, error) {
	if req != nil {
		if cmd, ok := req.Body.(iec103.GeneralCommand); ok {
			return cmd, nil
		}
	}
	return iec103.GeneralCommand{}, fmt.Errorf("%w: AckCommand needs a general command (ASDU 20)", iec103.ErrInvalid)
}

func (s *Server) ack(req *iec103.ASDU, positive bool) error {
	cmd, err := generalCommand(req)
	if err != nil {
		return err
	}
	return s.ackCommand(req, cmd, positive)
}

func (s *Server) ackCommand(req *iec103.ASDU, cmd iec103.GeneralCommand, positive bool) error {
	cause := iec103.CauseCommandAck
	if !positive {
		cause = iec103.CauseCommandNack
	}
	return s.Send(iec103.New(cause, s.ca, req.Fun, req.Inf, iec103.TimeTagged{DPI: cmd.DCO, Time: s.Now(), SIN: cmd.RII}), Class1)
}

func riiOf(req *iec103.ASDU) uint8 {
	switch b := req.Body.(type) {
	case iec103.GenericCommand:
		return b.RII
	case iec103.GenericData:
		return b.RII
	}
	return 0
}

// GenericAnswer answers the generic command req (ASDU 21 or 10) with ASDU
// 10: the RII and INF of req, the given cause (42 or 43 for reads, 40, 41
// or 44 for writes, 9 for the general interrogation of generic data) and
// the data sets, split over several ASDUs when they need it.
func (s *Server) GenericAnswer(req *iec103.ASDU, cause iec103.Cause, sets ...iec103.DataSet) error {
	return s.generic(req.Inf, riiOf(req), cause, sets, noCycle)
}

func (s *Server) generic(inf iec103.InfoNumber, rii uint8, cause iec103.Cause, sets []iec103.DataSet, cy cycle) error {
	bodies, err := iec103.PackGenericData(rii, sets)
	if err != nil {
		return err
	}
	for _, b := range bodies {
		if err := s.send(iec103.New(cause, s.ca, iec103.FunGeneric, inf, b), Class1, cy); err != nil {
			return err
		}
	}
	return nil
}

// AnswerGenericGI answers the general interrogation of generic data req
// (ASDU 21, INF 245, clause 7.4.8.7): ASDU 10 with INF 244 and cause 9
// carrying the data sets, then the end (INF 245, cause 10, NGD 0). A new
// general interrogation of generic data that arrives before the cycle was
// polled drops what is left of it, end included (clause 7.4.8.7).
func (s *Server) AnswerGenericGI(req *iec103.ASDU, sets ...iec103.DataSet) error {
	rii := riiOf(req)
	if len(sets) > 0 {
		if err := s.generic(iec103.InfReadEntry, rii, iec103.CauseGI, sets, ggiCycle); err != nil {
			return err
		}
	}
	return s.generic(iec103.InfGenericGI, rii, iec103.CauseGITermination, nil, ggiCycle)
}

// GenericIdentAnswer answers a read of the directory of a single entry
// (INF 243) with ASDU 11.
func (s *Server) GenericIdentAnswer(req *iec103.ASDU, cause iec103.Cause, gin iec103.GIN, elems ...iec103.DescElement) error {
	bodies, err := iec103.PackGenericIdent(riiOf(req), gin, elems)
	if err != nil {
		return err
	}
	for _, b := range bodies {
		if err := s.Send(iec103.New(cause, s.ca, iec103.FunGeneric, req.Inf, b), Class1); err != nil {
			return err
		}
	}
	return nil
}

// receive takes user data from the link. While DFC is set (the queue to
// the handler is more than half full) user data is refused with NACK
// (clause 6.3: a command sent anyway is not processed and is answered
// with function 1); a broadcast is the exception and is taken while there
// is room.
func (s *Server) receive(data []byte, broadcast bool) bool {
	if !broadcast && s.busy() {
		return false
	}
	// An ASDU that does not decode is accepted too: the handler goroutine
	// logs it and tells OnRequest, off the link's reader.
	a, err := iec103.DecodeIn(data, s.cfg.Location)
	s.mu.Lock()
	resets := s.resets
	s.mu.Unlock()
	select {
	case s.in <- inbound{a: a, err: err, raw: data, broadcast: broadcast, at: time.Now(), resets: resets}:
		return true
	default:
		return false // busy: NACK with DFC (clause 6.3)
	}
}

func (s *Server) handle() {
	// A Handler, OnTimeSync, DisturbanceSource or Authorizer that ends this
	// goroutine (runtime.Goexit) would leave the station without anyone to
	// take its requests: it is stopped instead.
	normal := false
	defer func() {
		if !normal {
			s.log.Error("callback ended its goroutine", "goroutine", "handler")
			s.stop(iec103.ErrCallbackExited)
		}
	}()
	s.handleLoop()
	normal = true
}

func (s *Server) handleLoop() {
	s.handleID.Store(callback.Goroutine())
	var seq uint64
	for {
		select {
		case <-s.up:
			s.tellUp()
		case m := <-s.in:
			s.tellUp() // the change comes before what was received after it
			if s.ctx.Err() != nil {
				return // Close from a callback came first
			}
			if m.err != nil {
				s.log.Warn("undecodable ASDU dropped", "error", m.err)
				s.observe(0, nil, OutcomeUndecodable, m.err)
				continue
			}
			seq++
			if !s.decide(seq, &m) {
				continue
			}
			if err := s.running.Call(s.log, s.callee(m.a), func() { s.dispatch(m) }); err != nil {
				s.stop(err)
				return
			}
		case <-s.ctx.Done():
			return
		}
	}
}

// callee names the application callback dispatch calls for a, if any.
func (s *Server) callee(a *iec103.ASDU) string {
	switch a.Body.(type) {
	case iec103.TimeSync:
		return "OnTimeSync"
	case iec103.DisturbanceOrder:
		if s.cfg.Disturbances != nil && a.Cause == iec103.CauseDisturbanceData {
			return "DisturbanceSource"
		}
	}
	return "Handler"
}

func (s *Server) dispatch(m inbound) {
	a := m.a
	if a.CommonAddr != s.ca && a.CommonAddr != iec103.CommonAddrGlobal {
		s.log.Debug("ASDU for another common address dropped", "asdu", a.String())
		return
	}
	switch b := a.Body.(type) {
	case iec103.TimeSync:
		s.timeSync(b.Time, m)
		return
	case iec103.GeneralCommand:
		if !iec103.CommandAllowed(a.Fun, a.Inf, b.DCO) {
			// Clause 7.2.6.4 and table 17: a DCO that is not used, or OFF
			// where only ON is defined, is acknowledged negatively.
			_ = s.ack(a, false)
			return
		}
		s.mu.Lock()
		pending := s.cmdPending
		s.cmdPending = true
		s.mu.Unlock()
		if pending {
			// Clause 7.4.4: a command before the previous one was
			// acknowledged is rejected.
			_ = s.ack(a, false)
			return
		}
		if s.cfg.Handler == nil {
			_ = s.AckCommand(a, false)
			return
		}
	case iec103.GIInit:
		s.purge(giCycle)
		if s.cfg.Handler == nil {
			_ = s.AnswerGI(a)
			return
		}
	case iec103.GenericCommand:
		if a.Inf == iec103.InfGenericGI && a.Cause == iec103.CauseGI {
			s.purge(ggiCycle)
		}
	case iec103.DisturbanceOrder:
		if s.cfg.Disturbances != nil && a.Cause == iec103.CauseDisturbanceData {
			s.mu.Lock()
			stale := m.resets != s.resets
			s.mu.Unlock()
			if stale {
				// Received before a reset, which ended the disturbance
				// data transfer it belongs to (clause 7.4.1).
				s.log.Debug("disturbance order received before a reset dropped", "asdu", a.String())
				return
			}
			s.disturbance(a, b)
			return
		}
	}
	if s.cfg.Handler != nil {
		s.cfg.Handler.HandleASDU(s, a)
	}
}

// The years a CP56Time2a carries: two digits, 70..99 for 1970..1999 and
// 0..69 for 2000..2069 (IEC 60870-5-4, as package cp reads it; clause 7.2.6
// of IEC 60870-5-103 uses CP56Time2a for the time synchronization).
const (
	cp56FirstYear = 1970
	cp56LastYear  = 2069
)

// maxOffset bounds the clock offset a synchronization sets: the 100 years
// (36525 days) of the CP56Time2a range, so that the corrected clock stays
// within reach of it whatever the local clock says.
const maxOffset = 36525 * 24 * time.Hour

// syncable reports whether a received synchronization time can be applied:
// not flagged invalid (which a CP56Time2a with a field out of range also
// decodes to, with the zero time), and within the CP56Time2a range.
func syncable(t cp.Timestamp) bool {
	y := t.Year()
	return !t.Invalid && !t.IsZero() && y >= cp56FirstYear && y <= cp56LastYear
}

// timeSync applies a time synchronization (clause 7.4.2) and answers an
// addressed one with ASDU 6 in the monitor direction carrying the
// corrected time; a broadcast one only with [Config.AnswerBroadcastSync]
// (figure 5: broadcast messages need no answer). A time that [syncable]
// refuses is not applied; the answer then carries the station's time with
// IV set. Clause 7.4.2 defines no negative answer to a time
// synchronization: the IV flag is how the ASDU 6 says the time is not
// valid (an interpretation, docs/iec103/INTEROPERABILITY.md).
func (s *Server) timeSync(ts cp.Timestamp, m inbound) {
	if !syncable(ts) {
		s.log.Warn("time synchronization not applied: time invalid or out of range",
			"time", ts.Time, "invalid", ts.Invalid, "broadcast", m.broadcast)
		if m.broadcast && !s.cfg.AnswerBroadcastSync {
			return
		}
		now := s.Now()
		now.Invalid = true
		_ = s.Send(iec103.New(iec103.CauseTimeSync, s.ca, iec103.FunGlobal, iec103.InfTimeSync, iec103.TimeSync{Time: now}), Class1)
		return
	}
	t := ts.Add(s.cfg.SyncDelay)
	offset := min(max(t.Sub(m.at), -maxOffset), maxOffset)
	s.mu.Lock()
	s.offset = offset
	s.synced = m.at
	s.mu.Unlock()
	if s.cfg.OnTimeSync != nil {
		s.cfg.OnTimeSync(t, m.broadcast)
	}
	if m.broadcast && !s.cfg.AnswerBroadcastSync {
		return
	}
	_ = s.Send(iec103.New(iec103.CauseTimeSync, s.ca, iec103.FunGlobal, iec103.InfTimeSync, iec103.TimeSync{Time: s.Now()}), Class1)
}

// identify queues an identification (ASDU 5) with the information number
// of table 8.
func (s *Server) identify(cause iec103.Cause, front bool) {
	inf := map[iec103.Cause]iec103.InfoNumber{
		iec103.CauseResetFCB: iec103.InfResetFCB, iec103.CauseResetCU: iec103.InfResetCU,
		iec103.CauseStartRestart: iec103.InfStartRestart, iec103.CausePowerOn: iec103.InfPowerOn,
	}[cause]
	raw, err := iec103.New(cause, s.ca, s.cfg.Fun, inf, s.cfg.Identification).AppendIn(nil, s.cfg.Location)
	if err == nil {
		err = s.queue(queued{raw: raw}, Class1, front)
	}
	if err != nil {
		s.log.Warn("identification not queued", "error", err)
	}
}

// reset runs the reset of the communication unit (clear true) or of the
// FCB (clause 7.4.1): the acknowledging identification goes first, ahead
// of what is queued; after the first reset since start the start
// identification follows. Both abort a disturbance data transfer.
func (s *Server) reset(clear bool) {
	s.mu.Lock()
	if clear {
		s.class = [2][]queued{}
	}
	first := !s.started
	s.started = true
	s.dist = nil
	s.cmdPending = false
	s.resets++
	// The change to StateUp is recorded here, on the link's reader under
	// the lock of the secondary station; the handler goroutine tells
	// OnState, ahead of the ASDUs received after the reset.
	up := s.state != iec103.StateUp && s.state != iec103.StateClosed
	if up {
		s.state = iec103.StateUp
	}
	s.mu.Unlock()
	s.roomMade()
	if up {
		s.upPending.Store(true)
		lifecycle.Wake(s.up)
	}
	if first {
		s.identify(s.cfg.StartCause, true)
	}
	if clear {
		s.identify(iec103.CauseResetCU, true)
	} else {
		s.identify(iec103.CauseResetFCB, true)
	}
}

// secondaryUser is the link user. It implements the optional hooks of
// package link for clause 6.3: reset FCB, DFC, and function code 15 for
// the functions clause 6.2.3 does not list.
type secondaryUser struct{ s *Server }

func (u secondaryUser) UserData(data []byte, broadcast bool) bool {
	return u.s.receive(data, broadcast)
}

func (u secondaryUser) pop(i int) []byte {
	u.s.mu.Lock()
	defer u.s.mu.Unlock()
	q := u.s.class[i]
	if len(q) == 0 {
		return nil
	}
	d := q[0]
	u.s.class[i] = q[1:]
	if i == 0 {
		u.s.roomMade()
	}
	return d.raw
}

func (u secondaryUser) Class1() []byte { return u.pop(0) }
func (u secondaryUser) Class2() []byte { return u.pop(1) }

func (u secondaryUser) HasClass1() bool {
	u.s.mu.Lock()
	defer u.s.mu.Unlock()
	return len(u.s.class[0]) > 0
}

// Reset is reset of remote link, function 0: reset CU in IEC 60870-5-103.
// Function 1 never reaches it (Implemented).
func (u secondaryUser) Reset(bool) { u.s.reset(true) }

// ResetFCB is function 7 (clause 6.3).
func (u secondaryUser) ResetFCB() { u.s.reset(false) }

// Busy sets DFC while the handler queue is more than half full (clause
// 6.3).
func (u secondaryUser) Busy() bool { return u.s.busy() }

func (s *Server) busy() bool { return len(s.in) > cap(s.in)/2 }

// Implemented accepts the primary function codes of clause 6.2.3 and 6.3:
// 0, 3, 4, 7, 9, 10 and 11.
func (secondaryUser) Implemented(fn byte) bool {
	switch fn {
	case link.FuncResetLink, link.FuncUserDataConf, link.FuncUserDataNoRepl, link.FuncResetFCB,
		link.FuncRequestStatus, link.FuncRequestClass1, link.FuncRequestClass2:
		return true
	}
	return false
}
