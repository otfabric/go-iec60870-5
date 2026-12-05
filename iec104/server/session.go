// SPDX-License-Identifier: MIT

package server

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	iec104 "github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/apci"
	"github.com/otfabric/go-iec60870-5/iec104/internal/link"
	"github.com/otfabric/go-iec60870-5/internal/callback"
	"github.com/otfabric/go-iec60870-5/internal/logx"
	"github.com/otfabric/go-iec60870-5/sec"
)

// Session is one connection from a controlling station. It is safe for
// concurrent use.
type Session struct {
	srv   *Server
	group *group
	log   *logx.Logger
	id    uint64
	conn  net.Conn
	link  *link.Link
	// lk is link for the redundancy group, which is told about data
	// transfer by the link's protocol goroutine, possibly before newSession
	// has returned and set link.
	lk atomic.Pointer[link.Link]
	// takenOver is set when a takeover in a declared redundancy group ends
	// the session, before its connection is closed.
	takenOver atomic.Bool
	// sec is the security of the session, nil without security.
	sec *route
	// unverified is set for a TLS connection on which the tls.Config
	// verified no client certificate: it never becomes the active
	// connection of its redundancy group.
	unverified bool
	// metrics are the metrics of the server as the session calls them,
	// nil without metrics.
	metrics iec104.Metrics
	// seq counts the ASDUs received, on the dispatcher only.
	seq    uint64
	ready  chan struct{}
	ctx    context.Context
	cancel context.CancelFunc
	// atEnd are called when every goroutine of the session has ended
	// (runEnded), under endMu; ended is set then.
	endMu  sync.Mutex
	atEnd  []func()
	isOver bool
}

// newSession starts the protocol machine on conn. The callbacks wait for
// ready, which start closes after the initial state notification.
func newSession(srv *Server, conn net.Conn, grp *group) *Session {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Session{
		srv:    srv,
		group:  grp,
		id:     srv.nextID.Add(1),
		conn:   conn,
		ready:  make(chan struct{}),
		ctx:    ctx,
		cancel: cancel,
	}
	if tc, ok := conn.(*tls.Conn); ok {
		// The handshake is complete: accept ran it before the session.
		s.unverified = len(tc.ConnectionState().VerifiedChains) == 0
	}
	o := &srv.opts
	s.log = srv.log.With("session", s.id, "remote", conn.RemoteAddr().String(), "group", grp.name)
	if o.metrics != nil {
		s.metrics = sessionMetrics{s: s, m: o.metrics}
	}
	cfg := link.Config{
		Role:    link.Controlled,
		Params:  o.params,
		Log:     s.log,
		Metrics: s.metrics,
		// The group follows the link itself, in step with the frames.
		OnTransfer: func(l *link.Link, started bool, epoch uint64) {
			s.lk.Store(l)
			if started {
				s.group.started(s)
			} else {
				s.group.stopped(s, epoch)
			}
		},
		// The application is told by the dispatcher, in order: that the
		// session exists and is stopped comes first, like everything else
		// on the dispatcher's goroutine.
		OnOpen: func() {
			<-s.ready
			if m := s.metrics; m != nil {
				m.OnConnect(s.conn.RemoteAddr())
			}
			s.log.Info("session connected")
			if srv.opts.observer.Connection != nil {
				srv.observeConn(ConnectionEvent{Kind: ConnectionOpened, SessionID: s.id, Remote: s.conn.RemoteAddr(), Group: s.group.name})
			}
			s.notify(iec104.StateStopped, nil)
		},
		OnASDU: func(raw []byte) {
			s.onASDU(raw)
		},
		OnState: func(started bool) {
			if started {
				s.notify(iec104.StateStarted, nil)
			} else {
				s.notify(iec104.StateStopped, nil)
			}
		},
		OnClose: func(err error) {
			s.onClose(err)
		},
		// The context ends with the link, not only when the dispatcher
		// reports the end: a callback that blocks on the dispatcher is
		// told at once.
		OnDone:  cancel,
		OnEnded: func() { srv.sessionEnded(s) },
	}
	if grp.assoc != nil {
		src, _ := sourceOf(conn.RemoteAddr())
		s.sec = &route{set: grp.assoc, log: s.log, abort: s.abort, call: s.call, closing: s.closing,
			bound: func() { s.group.bound(s) }, source: src}
		cfg.Security, cfg.NotReady = s.sec, sec.ErrNotReady
	}
	s.link = link.New(conn, cfg)
	s.lk.CompareAndSwap(nil, s.link)
	return s
}

// whenEnded calls f once every goroutine of the session has ended: at
// once when they have.
func (s *Session) whenEnded(f func()) {
	s.endMu.Lock()
	if !s.isOver {
		s.atEnd = append(s.atEnd, f)
		s.endMu.Unlock()
		return
	}
	s.endMu.Unlock()
	f()
}

// runEnded calls what waits for the end of the session.
func (s *Session) runEnded() {
	s.endMu.Lock()
	s.isOver = true
	fs := s.atEnd
	s.atEnd = nil
	s.endMu.Unlock()
	for _, f := range fs {
		f()
	}
}

// ended reports whether the session has ended or is ending: its link
// terminated or closing, taken over in its redundancy group, or the server
// closed.
func (s *Session) ended() bool {
	return s.ctx.Err() != nil || s.link.Ending() || s.takenOver.Load() || s.srv.isClosed()
}

// call runs the application callback name. One that does not return
// normally is logged with its stack and ends the session, and the server
// goes on serving the others. It reports whether f returned normally.
func (s *Session) call(name string, f func()) bool {
	if err := s.srv.running.Call(s.log, name, f); err != nil {
		s.abort()
		return false
	}
	return true
}

// closing is closed when the session's link begins closing; nil before
// the link is made.
func (s *Session) closing() <-chan struct{} {
	if l := s.lk.Load(); l != nil {
		return l.Closing()
	}
	return nil
}

// observeMetrics queues the Metrics hook name on the server's lane: it
// runs on a goroutine of its own, in order, and is dropped, counted, when
// the lane is full. One that panics is logged with its stack and changes
// nothing else: the session goes on.
func (s *Session) observeMetrics(name string, f func()) {
	s.srv.obs.Put(func() { _ = callback.Call(s.log, name, f) })
}

// abort ends the session from any of its goroutines without waiting:
// nothing more that is queued for the session is delivered to the
// callbacks, only the end of the session.
func (s *Session) abort() {
	if l := s.lk.Load(); l != nil {
		l.Shutdown()
		return
	}
	// The link is not made yet: losing its connection ends it.
	_ = s.conn.Close()
}

// sessionMetrics calls the metrics of the server for a session, through
// Session.call.
type sessionMetrics struct {
	s *Session
	m iec104.Metrics
}

func (sm sessionMetrics) OnConnect(remote net.Addr) {
	sm.s.observeMetrics("Metrics.OnConnect", func() { sm.m.OnConnect(remote) })
}

func (sm sessionMetrics) OnDisconnect(remote net.Addr, err error) {
	sm.s.observeMetrics("Metrics.OnDisconnect", func() { sm.m.OnDisconnect(remote, err) })
}

func (sm sessionMetrics) OnFrameSent(remote net.Addr, f apci.Frame, size int) {
	f.ASDU = bytes.Clone(f.ASDU) // the link reuses it
	sm.s.observeMetrics("Metrics.OnFrameSent", func() { sm.m.OnFrameSent(remote, f, size) })
}

func (sm sessionMetrics) OnFrameReceived(remote net.Addr, f apci.Frame, size int) {
	f.ASDU = bytes.Clone(f.ASDU) // the link reuses it
	sm.s.observeMetrics("Metrics.OnFrameReceived", func() { sm.m.OnFrameReceived(remote, f, size) })
}

func (sm sessionMetrics) OnDecodeError(remote net.Addr, err error) {
	sm.s.observeMetrics("Metrics.OnDecodeError", func() { sm.m.OnDecodeError(remote, err) })
}

// start releases the callbacks of the session, the first of which
// announces it. The server calls it once the session is registered.
func (s *Session) start() {
	close(s.ready)
}

// transferring reports whether data transfer is started, for the
// redundancy group: see lk.
func (s *Session) transferring() bool {
	l := s.lk.Load()
	return l != nil && l.Started()
}

func (s *Session) notify(state iec104.State, err error) {
	if f := s.srv.opts.onState; f != nil {
		s.call("state handler", func() { f(s, state, err) })
	}
}

func (s *Session) onClose(err error) {
	if errors.Is(err, iec104.ErrClosed) {
		err = nil
	}
	s.cancel()
	s.srv.remove(s)
	s.group.ended(s)
	if m := s.metrics; m != nil {
		m.OnDisconnect(s.conn.RemoteAddr(), err)
	}
	if err != nil {
		s.log.Info("session disconnected", "error", err)
	} else {
		s.log.Info("session closed")
	}
	if s.srv.opts.observer.Connection != nil {
		s.srv.observeConn(ConnectionEvent{Kind: ConnectionClosed, SessionID: s.id, Remote: s.conn.RemoteAddr(), Group: s.group.name, Err: err})
	}
	s.notify(iec104.StateDisconnected, err)
}

func (s *Session) onASDU(raw []byte) {
	o := &s.srv.opts
	s.seq++
	seq := s.seq
	a, err := asdu.Decode(raw, o.asduParams)
	if err != nil {
		if m := s.metrics; m != nil {
			m.OnDecodeError(s.conn.RemoteAddr(), err)
		}
		s.log.Warn("dropping undecodable ASDU", "error", err)
		s.observe(seq, nil, OutcomeUndecodable, err)
		return
	}
	if ep := s.Security(); ep != nil && !ep.PermitsASDU(a) {
		if !s.call(onEvent, func() { ep.Refused(a.Type) }) {
			return // the security event handler ended the session
		}
		s.log.Security().Warn("request not permitted by the roles of the controlling station", "asdu", a.String())
		s.observe(seq, a, OutcomeNotPermitted, sec.ErrNotPermitted)
		_ = s.Reply(a, asdu.CauseNotAuthorized, true)
		return
	}
	if o.commonAddrs != nil && !o.asduParams.IsBroadcast(a.CommonAddr) {
		if _, ok := o.commonAddrs[a.CommonAddr]; !ok {
			s.observe(seq, a, OutcomeUnknownCommonAddr, nil)
			_ = s.Reject(a, asdu.CauseUnknownCommonAddr)
			return
		}
	}
	if f := o.authorize; f != nil {
		if !s.authorize(f, seq, a) {
			return
		}
	} else if o.observer.Request != nil {
		s.observe(seq, a, OutcomePassed, nil)
	}
	if hm, ok := o.metrics.(iec104.HandlerMetrics); ok {
		begin := time.Now()
		defer func() {
			// The hook runs later, on the server's lane: it gets copies.
			remote, t, cause, d := s.conn.RemoteAddr(), a.Type, a.Cause, time.Since(begin)
			s.observeMetrics("HandlerMetrics.OnHandled", func() { hm.OnHandled(remote, t, cause, d) })
		}()
	}
	defer func() {
		if r := recover(); r != nil {
			s.log.Error("handler panic", "asdu", a.String(), "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
			// Ends the session at once: ASDUs already received are not
			// delivered to the Handler any more.
			s.abort()
		}
	}()
	s.srv.running.Run(func() { s.srv.handler.HandleASDU(s, a) })
}

// Security returns the association of the controlling station on this
// session: nil without [WithSecurity], and until a message on the session
// has been authenticated for that association, which binds the session to
// it. Every ASDU a Handler sees has been verified by it.
func (s *Session) Security() *sec.Endpoint {
	if s.sec == nil {
		return nil
	}
	return s.sec.endpoint()
}

// ID returns a number that identifies the session within its server.
func (s *Session) ID() uint64 { return s.id }

// RemoteAddr returns the address of the controlling station.
func (s *Session) RemoteAddr() net.Addr { return s.conn.RemoteAddr() }

// LocalAddr returns the local address of the connection.
func (s *Session) LocalAddr() net.Addr { return s.conn.LocalAddr() }

// Conn returns the underlying connection, for example to inspect the peer
// certificate of a *tls.Conn. It must not be read from, written to or
// closed.
func (s *Session) Conn() net.Conn { return s.conn }

// Context returns a context that is cancelled when the session ends. Use it
// to bound the work a handler does on behalf of the session.
func (s *Session) Context() context.Context { return s.ctx }

// Started reports whether the controlling station has started data
// transfer on this session. It is false from the moment another connection
// of a declared redundancy group takes over ([WithRedundancyGroups]), which
// ends this one: before the STARTDT con of the other is sent.
func (s *Session) Started() bool { return !s.takenOver.Load() && s.link.Started() }

// Err returns why the session ended: nil while it is running or when it
// was closed by the server.
func (s *Session) Err() error {
	if err := s.link.Err(); !errors.Is(err, iec104.ErrClosed) {
		return err
	}
	return nil
}

// Close closes the connection. When it returns the [Handler] and the state
// handler have been called for this session for the last time: a call in
// progress has returned and none follows. It may be called from a handler,
// which it then cannot wait for; a handler must not close another session
// whose handler closes this one. Close is idempotent.
func (s *Session) Close() error {
	err := s.link.Close()
	// The close notification follows asynchronously; the session is gone
	// from the server as soon as Close returns.
	s.srv.remove(s)
	return err
}

// Send transmits one ASDU to the controlling station. It fails with
// [iec104.ErrNotStarted] while data transfer is stopped, and blocks while
// the send window is full (k unacknowledged I frames) until the peer
// acknowledges, ctx ends or the session ends.
func (s *Session) Send(ctx context.Context, a *asdu.ASDU) error {
	raw, err := a.Encode(s.srv.opts.asduParams)
	if err != nil {
		return err
	}
	return s.link.Send(ctx, raw)
}

// Reply mirrors req back with the given cause of transmission and P/N bit.
// [Session.Confirm], [Session.Negative], [Session.Terminate] and
// [Session.Reject] cover the usual cases.
func (s *Session) Reply(req *asdu.ASDU, cause asdu.Cause, negative bool) error {
	return s.Send(s.ctx, req.Reply(cause, negative))
}

// Confirm sends the positive confirmation of req: "activation
// confirmation", or "deactivation confirmation" when req is a deactivation.
func (s *Session) Confirm(req *asdu.ASDU) error {
	return s.Reply(req, confirmation(req), false)
}

// Negative sends the negative confirmation of req: the station knows the
// request but will not execute it, for example a command that is
// interlocked or an execute without a prior select.
func (s *Session) Negative(req *asdu.ASDU) error {
	return s.Reply(req, confirmation(req), true)
}

// Terminate sends the "activation termination" of req, which concludes an
// interrogation or a command execution.
func (s *Session) Terminate(req *asdu.ASDU) error {
	return s.Reply(req, asdu.CauseActivationTerm, false)
}

// Reject mirrors req with the P/N bit set and one of the "unknown ..."
// causes: [asdu.CauseUnknownType], [asdu.CauseUnknownCause],
// [asdu.CauseUnknownCommonAddr] or [asdu.CauseUnknownIOA].
func (s *Session) Reject(req *asdu.ASDU, cause asdu.Cause) error {
	return s.Reply(req, cause, true)
}

func confirmation(req *asdu.ASDU) asdu.Cause {
	if req.Cause == asdu.CauseDeactivation {
		return asdu.CauseDeactivationCon
	}
	return asdu.CauseActivationCon
}
