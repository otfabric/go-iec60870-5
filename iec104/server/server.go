// SPDX-License-Identifier: MIT

package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	iec104 "github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/apci"
	"github.com/otfabric/go-iec60870-5/iec104/internal/tlscert"
	"github.com/otfabric/go-iec60870-5/internal/callback"
	"github.com/otfabric/go-iec60870-5/internal/logx"
	"github.com/otfabric/go-iec60870-5/sec"
)

// ErrServerClosed is returned by [Server.Serve] and
// [Server.ListenAndServe] after [Server.Close].
var ErrServerClosed = errors.New("iec104: server closed")

// Handler processes the ASDUs a controlling station sends.
//
// HandleASDU is called from a single goroutine per session, in the order
// the ASDUs arrived; different sessions are served concurrently. It may
// call any Session or Server method. While it runs, later ASDUs of the same
// session wait, so long-running work belongs in its own goroutine.
//
// [Session.Close] of its own session returns at once. Of another session it
// waits until that session's handler has returned (see [Session.Close]):
// two handlers that each close the other's session wait for each other
// for good, and so does [Server.Close]. When the handlers of two sessions
// may close each other's session, close it from a goroutine of its own.
//
// A handler that panics has its session closed; the server keeps running.
type Handler interface {
	HandleASDU(s *Session, a *asdu.ASDU)
}

// HandlerFunc adapts a function to a [Handler].
type HandlerFunc func(s *Session, a *asdu.ASDU)

// HandleASDU calls f.
func (f HandlerFunc) HandleASDU(s *Session, a *asdu.ASDU) { f(s, a) }

// Server is a controlled station serving any number of connections. Create
// it with [New]. It is safe for concurrent use.
type Server struct {
	// running counts the callbacks in progress, for Shutdown.
	running callback.Running
	handler Handler
	opts    options
	log     *logx.Logger
	nextID  atomic.Uint64

	mu        sync.Mutex
	closed    bool
	listeners map[net.Listener]struct{}
	sessions  map[*Session]struct{}
	// live holds every session whose callbacks may still run: a session
	// leaves sessions when it ends or is closed, and live only when its
	// last callback has returned.
	live map[*Session]struct{}
	// admitting holds every accepted connection that has no session yet:
	// counted in Serve before its goroutine starts (accept filter, group,
	// TLS handshake, certificate policy) and released when that goroutine
	// ends, also after Close, which closes these connections but does not
	// wait for their goroutines. Each has its source (sourceOf), not
	// valid when it has none; pendingBy counts them by source, for
	// WithMaxPendingPerAddress.
	admitting map[net.Conn]netip.Prefix
	pendingBy map[netip.Prefix]int
	// refusedPending, refusedAddress and refusedSessions count the
	// connections closed at the admission bound (WithMaxPendingConnections,
	// WithMaxPendingPerAddress, WithMaxSessions) since the last report;
	// reporting is set while the goroutine that reports them runs (one at
	// most).
	refusedPending, refusedAddress, refusedSessions int
	reporting                                       bool
	// watching holds the goroutines of the certificate policy
	// (WithTLSCertPolicy), which Close waits for, unless it is called on
	// one of them; one is added only under mu while the server is not
	// closed.
	watching map[uint64]struct{}
	watches  sync.WaitGroup

	groups []*group
	// weakTLS is set when the tls.Config of WithTLS verifies no client
	// certificate for every connection (ClientAuth weaker than
	// RequireAndVerifyClientCert, no GetConfigForClient); enqueueWarn says
	// so once, at the first Enqueue, for a station without
	// WithRedundancyGroups.
	weakTLS     bool
	enqueueWarn sync.Once
	done        chan struct{} // closed by Close
	// pumps counts the goroutines of the event queues, which Close waits
	// for; one is added only under mu while the server is not closed.
	pumps sync.WaitGroup

	// closing is what Close took over: written under mu by the first
	// Close, and err by the goroutine that finishes it, before it closes
	// done.
	closing struct {
		listeners []net.Listener
		sessions  []*Session
		err       error
		done      chan struct{} // closed when Close has finished everything
	}
}

// New returns a server that passes received ASDUs to h. A nil h rejects
// every ASDU with cause "unknown type identification".
func New(h Handler, opts ...Option) (*Server, error) {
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
	if o.maxSessions < 0 {
		return nil, fmt.Errorf("%w: max sessions %d, want >= 0", iec104.ErrInvalidOption, o.maxSessions)
	}
	if o.maxPending < 0 {
		return nil, fmt.Errorf("%w: max pending connections %d, want >= 0", iec104.ErrInvalidOption, o.maxPending)
	}
	if o.maxPending == 0 {
		o.maxPending = DefaultMaxPendingConnections
	}
	if o.maxPerAddr < 0 {
		return nil, fmt.Errorf("%w: max pending connections per address %d, want >= 0", iec104.ErrInvalidOption, o.maxPerAddr)
	}
	if o.maxPerAddr == 0 {
		o.maxPerAddr = defaultPerAddress(o.maxPending, o.maxSessions)
	}
	if h == nil {
		h = NewMux()
	}
	srv := &Server{
		handler:   h,
		opts:      o,
		log:       logx.New(o.logger, "iec104.server"),
		listeners: make(map[net.Listener]struct{}),
		sessions:  make(map[*Session]struct{}),
		live:      make(map[*Session]struct{}),
		admitting: make(map[net.Conn]netip.Prefix),
		pendingBy: make(map[netip.Prefix]int),
		watching:  make(map[uint64]struct{}),
		done:      make(chan struct{}),
	}
	srv.closing.done = make(chan struct{})
	groups, err := newGroups(srv, o.groups, o.queueSize)
	if err != nil {
		return nil, err
	}
	if o.security != nil {
		for _, g := range groups {
			g.assoc = &associations{group: g.name, params: o.asduParams, newEndpoint: o.security, bound: o.params.T2}
		}
	}
	srv.groups = groups
	if c := o.tls; c != nil && c.GetConfigForClient == nil && c.ClientAuth != tls.RequireAndVerifyClientCert {
		srv.weakTLS = true
		if len(o.groups) > 0 {
			// Allowed, and said once: a connection without a verified
			// client certificate never becomes the active connection of a
			// group.
			srv.warnWeakTLS()
		}
	}
	if o.metrics != nil {
		// The optional interfaces are found by type assertion: say which.
		_, hm := o.metrics.(iec104.HandlerMetrics)
		srv.log.Info("metrics configured", "handler_metrics", hm)
	}
	return srv, nil
}

// warnWeakTLS logs that redundancy groups, the default one included,
// switch only to connections with a verified TLS client certificate.
func (s *Server) warnWeakTLS() {
	s.log.Warn("redundancy groups switch only to connections with a verified TLS client certificate",
		"client_auth", s.opts.tls.ClientAuth.String())
}

// ListenAndServe listens on the TCP address addr and serves connections
// until the server is closed. An empty addr means ":2404", or ":19998"
// with [WithTLS]. It always returns a non-nil error: [ErrServerClosed]
// after [Server.Close].
func (s *Server) ListenAndServe(addr string) error {
	if addr == "" {
		port := apci.DefaultPort
		if s.opts.tls != nil {
			port = apci.DefaultTLSPort
		}
		addr = ":" + strconv.Itoa(port)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	if s.opts.tls != nil {
		ln = tls.NewListener(ln, s.opts.tls)
	}
	return s.Serve(ln)
}

// Serve accepts connections on ln and serves them until the server is
// closed. It takes ownership of ln and always returns a non-nil error:
// [ErrServerClosed] after [Server.Close], or the error of a listener that
// was closed elsewhere ([net.ErrClosed]). Any other accept error, such as
// running out of file descriptors, is logged and retried after a pause
// that doubles from 5 ms up to 1 s. Serve may be called on several
// listeners.
func (s *Server) Serve(ln net.Listener) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = ln.Close()
		return ErrServerClosed
	}
	s.listeners[ln] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.listeners, ln)
		s.mu.Unlock()
		_ = ln.Close()
	}()

	s.log.Info("listening", "address", ln.Addr().String())
	var delay time.Duration
	for {
		conn, err := ln.Accept()
		if err != nil {
			if s.isClosed() {
				return ErrServerClosed
			}
			if errors.Is(err, net.ErrClosed) {
				return err
			}
			// Out of file descriptors, a connection aborted before it was
			// accepted, a timeout: the listener still works, so back off
			// and retry.
			delay = min(max(2*delay, 5*time.Millisecond), time.Second)
			s.log.Warn("accept failed", "retry_in", delay.String(), "error", err)
			pause := time.NewTimer(delay)
			select {
			case <-pause.C:
			case <-s.done:
				pause.Stop()
			}
			continue
		}
		delay = 0
		if s.admit(conn) {
			go s.accept(conn)
		}
	}
}

// admit counts an accepted connection before any application code runs
// for it, or closes it at once: after Close, or at the admission bound
// (WithMaxPendingConnections; WithMaxSessions with the sessions; and the
// share of its source, WithMaxPendingPerAddress, checked in that order). A
// connection closed at the bound is reported later, in a batch, by one
// goroutine, so that the accept loop runs no application code.
func (s *Server) admit(conn net.Conn) bool {
	src, hasSource := sourceOf(conn.RemoteAddr())
	s.mu.Lock()
	closed := s.closed
	full := true
	switch {
	case closed:
		full = false
	case len(s.admitting) >= s.opts.maxPending:
		s.refusedPending++
	case s.opts.maxSessions > 0 && len(s.sessions)+len(s.admitting) >= s.opts.maxSessions:
		s.refusedSessions++
	case hasSource && s.pendingBy[src] >= s.opts.maxPerAddr:
		s.refusedAddress++
	default:
		full = false
		s.admitting[conn] = src
		if hasSource {
			s.pendingBy[src]++
		}
	}
	if full && !s.reporting {
		s.reporting = true
		go s.reportRefused()
	}
	s.mu.Unlock()
	if closed || full {
		_ = conn.Close()
		return false
	}
	return true
}

// unadmitLocked releases the admission count of conn, and that of its
// source, once; s.mu is held.
func (s *Server) unadmitLocked(conn net.Conn) {
	src, ok := s.admitting[conn]
	if !ok {
		return
	}
	delete(s.admitting, conn)
	if src.IsValid() {
		if s.pendingBy[src]--; s.pendingBy[src] == 0 {
			delete(s.pendingBy, src)
		}
	}
}

// errAdmissionLimit is why connections are closed at the bound of
// [WithMaxPendingConnections].
var errAdmissionLimit = errors.New("admission limit reached")

// errAddressLimit is why connections are closed at the share of their
// source, [WithMaxPendingPerAddress].
var errAddressLimit = errors.New("address admission limit reached")

// reportRefused logs and observes the connections closed at the admission
// bound, one event per reason for as many as there were since the last
// report, until there are no more.
func (s *Server) reportRefused() {
	for {
		s.mu.Lock()
		pending, address, sessions := s.refusedPending, s.refusedAddress, s.refusedSessions
		s.refusedPending, s.refusedAddress, s.refusedSessions = 0, 0, 0
		if pending == 0 && address == 0 && sessions == 0 {
			s.reporting = false
			s.mu.Unlock()
			return
		}
		admitting, open := len(s.admitting), len(s.sessions)
		s.mu.Unlock()
		if pending > 0 {
			err := fmt.Errorf("%w: %d connections closed (%d pending; limit %d)",
				errAdmissionLimit, pending, admitting, s.opts.maxPending)
			s.log.Warn("connections rejected", "reason", "admission limit reached", "count", pending,
				"limit", s.opts.maxPending)
			s.observeConn(ConnectionEvent{Kind: ConnectionRejected, Reason: RejectAdmissionLimit, Err: err})
		}
		if address > 0 {
			err := fmt.Errorf("%w: %d connections closed (limit %d per address)",
				errAddressLimit, address, s.opts.maxPerAddr)
			s.log.Warn("connections rejected", "reason", "address admission limit reached", "count", address,
				"limit", s.opts.maxPerAddr)
			s.observeConn(ConnectionEvent{Kind: ConnectionRejected, Reason: RejectAddressLimit, Err: err})
		}
		if sessions > 0 {
			err := fmt.Errorf("%w: %d connections closed (%d sessions, %d pending; limit %d)",
				errSessionLimit, sessions, open, admitting, s.opts.maxSessions)
			s.log.Warn("connections rejected", "reason", "session limit reached", "count", sessions,
				"limit", s.opts.maxSessions)
			s.observeConn(ConnectionEvent{Kind: ConnectionRejected, Reason: RejectSessionLimit, Err: err})
		}
	}
}

// admitted releases the admission count of conn: its session exists, or
// it was rejected, or the goroutine that admitted it ended.
func (s *Server) admitted(conn net.Conn) {
	s.mu.Lock()
	s.unadmitLocked(conn)
	s.mu.Unlock()
}

func (s *Server) accept(conn net.Conn) {
	// The count of Serve is released when this goroutine ends, whatever
	// the application code on it does (including runtime.Goexit), and not
	// before: Close closes the connection but does not release it.
	raw := conn
	defer s.admitted(raw)
	remote := conn.RemoteAddr()
	// A callback that ends this goroutine (runtime.Goexit) instead of
	// returning, the accept filter or one of the tls.Config, must not
	// leave the connection open: it is closed here, and reported.
	handed := false
	var grp *group
	defer func() {
		if !handed {
			s.log.Warn("connection rejected", "remote", remote.String(), "reason", "callback ended its goroutine")
			s.reject(conn, grp, RejectCallback, iec104.ErrCallbackExited)
		}
	}()
	if f := s.opts.accept; f != nil {
		ok := false
		if err := s.running.Call(s.log, "accept filter", func() { ok = f(remote) }); err != nil {
			handed = true
			s.log.Warn("connection rejected", "remote", remote.String(), "reason", "accept filter did not return normally")
			s.reject(conn, nil, RejectCallback, err)
			return
		}
		if !ok {
			handed = true
			s.log.Warn("connection rejected", "remote", remote.String(), "reason", "not accepted")
			s.reject(conn, nil, RejectNotAccepted, nil)
			return
		}
	}
	for _, g := range s.groups {
		if g.allows(remote) {
			grp = g
			break
		}
	}
	if grp == nil {
		handed = true
		s.log.Warn("connection rejected", "remote", remote.String(), "reason", "no redundancy group allows the client")
		s.reject(conn, nil, RejectNoGroup, nil)
		return
	}
	if s.opts.tls != nil {
		if _, ok := conn.(*tls.Conn); !ok {
			// WithTLS is in force on every listener: a plain one given to
			// Serve gets the handshake too.
			conn = tls.Server(conn, s.opts.tls)
		}
	}
	if err := s.handshake(conn); err != nil {
		handed = true
		switch {
		case errors.Is(err, errTLSCallback):
			s.log.Warn("connection rejected", "remote", remote.String(), "reason", "tls.Config callback did not return normally")
			s.reject(conn, grp, RejectCallback, err)
		case errors.Is(err, ErrServerClosed):
			s.log.Warn("connection rejected", "remote", remote.String(), "error", err)
			s.reject(conn, grp, RejectServerClosed, err)
		case errors.Is(err, iec104.ErrTLSCertificateRefused):
			s.log.Warn("connection rejected", "remote", remote.String(), "error", err)
			s.reject(conn, grp, RejectTLSCertificate, err)
		default:
			s.log.Warn("connection rejected", "remote", remote.String(), "error", err)
			s.reject(conn, grp, RejectTLSHandshake, err)
		}
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		handed = true
		s.reject(conn, grp, RejectServerClosed, ErrServerClosed)
		return
	}
	// The session limit needs no check here: admit counted this
	// connection within it, and it moves from admitting to sessions.
	sess := newSession(s, conn, grp)
	s.unadmitLocked(raw)
	s.sessions[sess] = struct{}{}
	s.live[sess] = struct{}{}
	watch := s.opts.tlsPolicy != nil
	if watch {
		s.watches.Add(1)
	}
	s.mu.Unlock()
	handed = true
	sess.start()
	if watch {
		go s.watchTLS(sess)
	}
	go func() {
		<-sess.link.Dispatched()
		s.mu.Lock()
		delete(s.live, sess)
		s.mu.Unlock()
	}()
}

// errSessionLimit is why a connection beyond [WithMaxSessions] is closed.
var errSessionLimit = errors.New("session limit reached")

// errTLSCallback is why a connection is closed whose TLS handshake ended in
// a callback of the tls.Config that did not return normally.
var errTLSCallback = errors.New("tls.Config callback did not return normally")

// handshake completes the TLS handshake of an accepted connection, bounded
// by t0, so that a peer that never speaks cannot hold a session. With
// [WithMaxSessions], a handshake in progress counts as a session (admit
// counted it). It is a no-op for other connections.
func (s *Server) handshake(conn net.Conn) error {
	tc, ok := conn.(*tls.Conn)
	if !ok {
		if s.opts.tlsPolicy != nil {
			return s.tlsWatch(0, conn.RemoteAddr()).Establish(context.Background(), conn)
		}
		return nil
	}
	if s.isClosed() {
		return ErrServerClosed
	}

	ctx, cancel := context.WithTimeout(context.Background(), s.opts.params.T0)
	defer cancel()
	// The handshake calls the callbacks of the tls.Config (GetCertificate,
	// GetConfigForClient, VerifyPeerCertificate, VerifyConnection, ...) on
	// this goroutine: one that does not return normally is logged with its
	// stack and rejects only this connection, as the accept filter does.
	var err error
	if s.running.Call(s.log, "tls.Config callback", func() { err = tc.HandshakeContext(ctx) }) != nil {
		return errTLSCallback
	}
	if err != nil {
		return fmt.Errorf("TLS handshake: %w", err)
	}
	if s.opts.tlsPolicy != nil {
		return s.tlsWatch(0, conn.RemoteAddr()).Establish(ctx, conn)
	}
	return nil
}

// tlsWatch returns the certificate policy for the connection from remote of
// session id (zero before the session exists), on the clock of the
// tls.Config of WithTLS.
func (s *Server) tlsWatch(id uint64, remote net.Addr) *tlscert.Watch {
	w := &tlscert.Watch{Policy: s.opts.tlsPolicy, Log: s.log, SessionID: id, Remote: remote, Running: &s.running}
	if cfg := s.opts.tls; cfg != nil && cfg.Time != nil {
		w.Now = cfg.Time
	}
	return w
}

// watchTLS watches the certificate of the session until the session ends:
// a refusal of the policy ends it. Accept has counted it in watches.
func (s *Server) watchTLS(sess *Session) {
	defer s.watches.Done()
	id := callback.Goroutine()
	s.mu.Lock()
	s.watching[id] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.watching, id)
		s.mu.Unlock()
	}()
	s.tlsWatch(sess.id, sess.conn.RemoteAddr()).Run(sess.ctx, tlscert.State(sess.conn), sess.link.Abort)
}

func (s *Server) remove(sess *Session) {
	s.mu.Lock()
	delete(s.sessions, sess)
	s.mu.Unlock()
}

// startPump counts the goroutine of an event queue for Close, and reports
// false once the server is closed: the queue then has nothing to send to.
func (s *Server) startPump() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.pumps.Add(1)
	return true
}

// at marks a named point for tests; see options.failpoint.
func (s *Server) at(name string) {
	if f := s.opts.failpoint; f != nil {
		f(name)
	}
}

func (s *Server) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// Addr returns the address of a listener the server is serving on, or nil
// when there is none. It is mainly useful after listening on port 0.
func (s *Server) Addr() net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	for ln := range s.listeners {
		return ln.Addr()
	}
	return nil
}

// Sessions returns the sessions that are currently connected.
func (s *Server) Sessions() []*Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*Session, 0, len(s.sessions))
	for sess := range s.sessions {
		out = append(out, sess)
	}
	return out
}

// Broadcast sends a to every session whose data transfer is started and
// returns how many sessions it was sent to. Sessions in STOPDT are skipped:
// buffering events for them is the application's decision.
//
// The sessions are served one after the other. A session whose send window
// is full blocks until its controlling station acknowledges, ctx ends or
// the session times out (t1). Errors of individual sessions are joined.
func (s *Server) Broadcast(ctx context.Context, a *asdu.ASDU) (int, error) {
	raw, err := a.Encode(s.opts.asduParams)
	if err != nil {
		return 0, err
	}
	var (
		sent int
		errs []error
	)
	for _, sess := range s.Sessions() {
		if !sess.Started() {
			continue
		}
		switch err := sess.link.Send(ctx, raw); {
		case err == nil:
			sent++
		case errors.Is(err, iec104.ErrNotStarted), errors.Is(err, sec.ErrNotPermitted):
			// Stopped in the meantime, or a controlling station whose
			// roles lack MONITOR DATA (IEC TS 60870-5-7:2025 8.2).
		default:
			errs = append(errs, fmt.Errorf("session %s: %w", sess.RemoteAddr(), err))
		}
	}
	return sent, errors.Join(errs...)
}

// Close stops listening and closes every session, as [Session.Close] does:
// when it returns no handler is running or will run. The event queues of
// the redundancy groups ([Server.Enqueue]) stop sending at Close, and
// Close waits for the goroutine of each to end. Serve returns
// [ErrServerClosed]. Close is safe to call more than once and from several
// goroutines; called from a callback of a session it returns at once and
// the close completes when the callback has returned.
func (s *Server) Close() error {
	sessions := s.beginClose()
	if s.inCallback(sessions) {
		return nil
	}
	<-s.closing.done
	return s.closing.err
}

// beginClose stops the server without waiting: it closes the listeners
// and the sessions on a goroutine that closes s.closing.done when they
// have ended. It returns the sessions that close waits for.
func (s *Server) beginClose() []*Session {
	s.mu.Lock()
	first := !s.closed
	if first {
		s.closed = true
		close(s.done)
		for ln := range s.listeners {
			s.closing.listeners = append(s.closing.listeners, ln)
		}
		// Also the sessions that have ended or were closed while one of
		// their callbacks is still running.
		for sess := range s.live {
			s.closing.sessions = append(s.closing.sessions, sess)
		}
		// The connections still in admission: their goroutines may be in
		// the accept filter or a tls.Config callback, which Close does
		// not wait for; they stay counted until they end.
		for conn := range s.admitting {
			_ = conn.Close()
		}
	}
	sessions := s.closing.sessions
	s.mu.Unlock()

	if first {
		go func() {
			for _, ln := range s.closing.listeners {
				if cerr := ln.Close(); cerr != nil && s.closing.err == nil {
					s.closing.err = cerr
				}
			}
			// Every session at once, then wait for each: a Handler that is
			// slow to return does not keep the others open.
			for _, sess := range sessions {
				sess.link.Shutdown()
			}
			for _, sess := range sessions {
				<-sess.link.Dispatched()
				s.remove(sess)
			}
			// The event queues: their sessions are gone, so a send in
			// progress has ended.
			s.pumps.Wait()
			// The certificate policy's goroutines: their sessions have
			// ended, and with them their contexts.
			s.watches.Wait()
			close(s.closing.done)
		}()
	}
	return sessions
}

// inCallback reports whether the caller is a callback of one of sessions
// or of the certificate policy's, which Close cannot wait for: the close
// completes behind it. Every other caller, also a second one while the
// first still waits, returns when no handler is running any more.
func (s *Server) inCallback(sessions []*Session) bool {
	for _, sess := range sessions {
		if sess.link.InCallback() {
			return true
		}
	}
	s.mu.Lock()
	_, watching := s.watching[callback.Goroutine()]
	s.mu.Unlock()
	return watching
}

// Shutdown closes the server as [Server.Close] does, but waits for the
// application's callbacks (handlers, state handlers, authorizers,
// observers, the accept filter, the tls.Config callbacks, the certificate
// policy) only until ctx ends. It returns what Close returns, or, when ctx
// ends first, an [iec60870.ShutdownError] that counts the callbacks still
// running and wraps ctx's error (also logged at Warn): the close goes on
// as Close would and completes when those callbacks have returned. Called
// from a callback it returns at once, as Close does.
func (s *Server) Shutdown(ctx context.Context) error {
	sessions := s.beginClose()
	return s.running.Shutdown(ctx, s.log, callback.Stop{Inside: s.inCallback(sessions), Close: s.Close})
}
