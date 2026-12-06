// SPDX-License-Identifier: MIT

package server

import (
	"context"
	"errors"
	"net"

	"github.com/otfabric/go-iec60870-5/asdu"
	iec104 "github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/internal/callback"
)

// Request is what an authorizer ([WithAuthorizer]) decides: one ASDU a
// controlling station sent, before the [Handler] sees it.
//
// It is a description. Changing it changes nothing the server executes:
// ASDU is a copy of what the Handler receives, with its own information
// objects and octets.
type Request struct {
	// Session is the connection the ASDU arrived on. Its identities are of
	// different kinds: RemoteAddr is a network address; the redundancy
	// group ([Session.Group]) is chosen by that address; the certificates
	// of a *tls.Conn ([Session.Conn]) are verified cryptographically when
	// the tls.Config of [WithTLS] verifies client certificates
	// (tls.RequireAndVerifyClientCert, or tls.VerifyClientCertIfGiven
	// when one was sent) and are claimed by the peer otherwise; and the
	// association of [Session.Security] (IEC 62351-5) is verified
	// cryptographically for every ASDU that reaches the authorizer.
	// Nothing in an ASDU, such as its originator address, identifies the
	// controlling station: it is claimed.
	Session *Session
	// Seq is the number of the ASDU on its session, from 1, counting every
	// ASDU received, also those the server discarded or refused before
	// asking. It keys the [RequestEvent] of the decision.
	Seq uint64
	// ASDU is the request, with every information object it carries: the
	// values to be written or executed are there.
	ASDU *asdu.ASDU
}

// Refusal is an error an authorizer returns to choose how a refused
// request is answered. Any other non-nil error refuses with the default
// answer: the request mirrored with the P/N bit set and, for an
// activation or deactivation, the cause of its confirmation (a negative
// confirmation, IEC 60870-5-101 7.2.3, as [Session.Negative] sends it);
// for any other cause the cause received, which the standard does not
// define for a refusal (an interpretation).
type Refusal struct {
	// Cause, when not zero, is the cause of transmission of the mirror,
	// sent with the P/N bit set, for example [asdu.CauseUnknownIOA] to
	// hide that the object exists, or [asdu.CauseNotAuthorized] (IEC TS
	// 60870-5-7).
	Cause asdu.Cause
	// Silent sends no answer: the request is discarded.
	Silent bool
}

// Error describes the refusal.
func (r *Refusal) Error() string {
	switch {
	case r.Silent:
		return "iec104: request refused, not answered"
	case r.Cause != 0:
		return "iec104: request refused with cause " + r.Cause.String()
	}
	return "iec104: request refused"
}

// WithAuthorizer installs a decision point for every ASDU a controlling
// station sends: f is asked before the [Handler] (and so before [Mux] and
// [FileServer]) sees the ASDU, and the ASDU reaches it only when f returns
// nil. It is supplemental: it runs after the checks the server makes
// itself, the roles of an IEC 62351-5 association ([WithSecurity]) and
// the common addresses of [WithCommonAddrs], and can only refuse what they
// let through. Without it every ASDU that passes them is handled.
//
// What is not asked: APCI (STARTDT, STOPDT, TESTFR and the S frames,
// which the server answers as IEC 60870-5-104 5 requires and which the
// admission of the connection grants), the key management of IEC
// 62351-5, an ASDU that does not decode, and those the checks above
// refuse. Each of them is reported to [Observer.Request] with its outcome.
//
// f runs on the session's goroutine, the one that calls the Handler; the
// other sessions are not delayed, while later ASDUs of this session wait.
// Meanwhile the connection keeps its place in [WithMaxSessions] and its
// redundancy group, and the session may still be started. ctx is the
// session's context ([Session.Context]): it has no deadline and is
// cancelled when the session ends, for any reason: the controlling
// station closed the connection, [Session.Close], [Server.Close], a t1
// timeout, a takeover in the redundancy group. The end of the session
// ends a pending decision: one that returns nil afterwards has refused,
// reported with [iec104.ErrDecisionEnded], and nothing is handled. A
// decision that blocks grants nothing and holds the session until it
// returns or the session ends; the server cannot end the call itself.
// The server sets no deadline of its own: how long a decision may take (a
// directory lookup, an operator's confirmation) is the application's to
// say: bound it inside f with context.WithTimeout on ctx, and refuse when
// that ends. How many sessions such decisions can hold at once is bounded
// by [WithMaxSessions].
//
// A decision grants one ASDU: one command, one select or one execute of
// select and execute (each is asked), one interrogation, one clock
// synchronisation, one reset process, one ASDU of a file transfer. A
// time-tagged command is asked when it arrives, not when it takes
// effect. To end what the admission of the connection granted, call
// [Session.Close].
//
// A non-nil error refuses: the ASDU is answered as [Refusal] says, and
// the error text is not sent. A decision that panics refuses the ASDU
// with the default answer, and the session goes on. One that ends its
// goroutine (runtime.Goexit) ends the session with
// [iec104.ErrCallbackExited]. A decision that calls [Session.Close] or
// [Server.Close] has refused, whatever it returns.
func WithAuthorizer(f func(ctx context.Context, req Request) error) Option {
	return func(o *options) { o.authorize = f }
}

// Observer receives the security-relevant facts of a server as typed
// values. Each field is optional; [WithObserver] installs them.
//
// The functions are called synchronously, from the goroutine named for
// each, and must return at once: forwarding the facts elsewhere is the
// application's, with its own bounded queue. A function that panics is
// logged and changes nothing the server does; one that ends its
// goroutine (runtime.Goexit) ends what that goroutine serves, as any
// callback does. The values are copies.
type Observer struct {
	// Connection is told about every connection: rejected before a session
	// exists, opened, and closed. Rejections are reported from the
	// goroutine that accepted the connection, which serves no other; opened
	// and closed from the session's goroutine, before the state handler,
	// so in order with its ASDUs.
	Connection func(ConnectionEvent)
	// Request is told the outcome of every ASDU a controlling station sent:
	// discarded, refused, or decided by the authorizer, on the session's
	// goroutine and before the Handler runs.
	Request func(RequestEvent)
}

// WithObserver installs the observations of o. Without it nothing is
// observed and nothing is allocated for it.
func WithObserver(o Observer) Option {
	return func(opts *options) { opts.observer = o }
}

// ConnectionKind tells what a [ConnectionEvent] reports.
type ConnectionKind uint8

// The kinds of connection event.
const (
	// ConnectionRejected: the connection was closed before a session
	// existed; Reason says why.
	ConnectionRejected ConnectionKind = iota + 1
	// ConnectionOpened: a session serves the connection. It is reported
	// before the first state notification.
	ConnectionOpened
	// ConnectionClosed: the session ended and its connection is closed;
	// Err says why, nil when the server or the application closed it.
	ConnectionClosed
)

// String returns the name of the kind.
func (k ConnectionKind) String() string {
	switch k {
	case ConnectionRejected:
		return "rejected"
	case ConnectionOpened:
		return "opened"
	case ConnectionClosed:
		return "closed"
	}
	return "unknown"
}

// RejectReason tells why a connection was rejected.
type RejectReason uint8

// The reasons for rejecting a connection.
const (
	// RejectNotAccepted: the filter of [WithAccept] returned false.
	RejectNotAccepted RejectReason = iota + 1
	// RejectNoGroup: no redundancy group allows the address.
	RejectNoGroup
	// RejectSessionLimit: [WithMaxSessions] was reached; the connections
	// were closed as they were accepted. One event reports every
	// connection closed for it since the last one; Err says how many, and
	// Remote is nil.
	RejectSessionLimit
	// RejectTLSHandshake: the TLS handshake failed or timed out (t0),
	// including a refusal by a callback of the tls.Config such as
	// VerifyConnection; Err holds the handshake's error.
	RejectTLSHandshake
	// RejectCallback: the filter of WithAccept or a callback of the
	// tls.Config did not return normally.
	RejectCallback
	// RejectServerClosed: the server was closed meanwhile.
	RejectServerClosed
	// RejectTLSCertificate: the certificate policy of [WithTLSCertPolicy]
	// refused the connection after its handshake; Err wraps
	// [iec104.ErrTLSCertificateRefused].
	RejectTLSCertificate
	// RejectAdmissionLimit: connections were closed as they were accepted
	// because [WithMaxPendingConnections] was reached. One event reports
	// every connection closed for it since the last one; Err says how
	// many, and Remote is nil.
	RejectAdmissionLimit
	// RejectAddressLimit: connections were closed as they were accepted
	// because their source (one IPv4 address, or one IPv6 /64 prefix)
	// held its share of [WithMaxPendingPerAddress]. One event reports
	// every connection closed for it since the last one; Err says how
	// many, and Remote is nil.
	RejectAddressLimit
)

// String returns the name of the reason.
func (r RejectReason) String() string {
	switch r {
	case RejectNotAccepted:
		return "not accepted"
	case RejectNoGroup:
		return "no redundancy group"
	case RejectSessionLimit:
		return "session limit"
	case RejectTLSHandshake:
		return "TLS handshake"
	case RejectCallback:
		return "callback did not return normally"
	case RejectServerClosed:
		return "server closed"
	case RejectTLSCertificate:
		return "TLS certificate"
	case RejectAdmissionLimit:
		return "admission limit"
	case RejectAddressLimit:
		return "address admission limit"
	case 0:
		return "none"
	}
	return "unknown"
}

// ConnectionEvent is a fact about a connection.
type ConnectionEvent struct {
	Kind ConnectionKind
	// SessionID is [Session.ID]: unique within the server for its
	// lifetime, and zero for a rejected connection. It identifies one
	// connection and is not a metric label.
	SessionID uint64
	// Remote is the network address of the controlling station; nil for
	// [RejectAdmissionLimit], [RejectAddressLimit] and
	// [RejectSessionLimit], which report many connections at once.
	Remote net.Addr
	// Group is the redundancy group, empty when none was chosen.
	Group string
	// Reason is set for ConnectionRejected.
	Reason RejectReason
	// Err is the cause: of a rejection, when there is one, and why a
	// session ended.
	Err error
}

// Outcome is what became of an ASDU a controlling station sent.
type Outcome uint8

// The outcomes of a received ASDU. Each names the stage it reports and no
// later one: an ASDU allowed or passed is handed to the Handler, which may
// still refuse it, and nothing here says that an answer was written or
// that anything was executed.
const (
	// OutcomeUndecodable: the ASDU did not decode and was dropped; Err
	// says why. Type and the other fields are zero.
	OutcomeUndecodable Outcome = iota + 1
	// OutcomeNotPermitted: the roles of the IEC 62351-5 association do not
	// permit it; it was answered with cause "not authorized".
	OutcomeNotPermitted
	// OutcomeUnknownCommonAddr: its common address is not one of
	// [WithCommonAddrs]; it was rejected with that cause.
	OutcomeUnknownCommonAddr
	// OutcomePassed: no authorizer is set; it is handed to the Handler.
	OutcomePassed
	// OutcomeAllowed: the authorizer returned nil; it is handed to the
	// Handler.
	OutcomeAllowed
	// OutcomeRefused: the authorizer returned Err; it was answered as
	// [Refusal] says, or discarded.
	OutcomeRefused
	// OutcomeFailed: the authorizer panicked (refused with the default
	// answer) or ended its goroutine (the session ends); Err says which.
	OutcomeFailed
	// OutcomeEnded: the authorizer returned nil after the session ended;
	// Err is [iec104.ErrDecisionEnded], and nothing was handled.
	OutcomeEnded
)

// String returns the name of the outcome.
func (o Outcome) String() string {
	switch o {
	case OutcomeUndecodable:
		return "undecodable"
	case OutcomeNotPermitted:
		return "not permitted"
	case OutcomeUnknownCommonAddr:
		return "unknown common address"
	case OutcomePassed:
		return "passed"
	case OutcomeAllowed:
		return "allowed"
	case OutcomeRefused:
		return "refused"
	case OutcomeFailed:
		return "failed"
	case OutcomeEnded:
		return "ended"
	}
	return "unknown"
}

// RequestEvent is the outcome of one ASDU a controlling station sent.
type RequestEvent struct {
	// SessionID is [Session.ID]; Seq the number of the ASDU on the session
	// ([Request.Seq]). Together they key one request; neither is a metric
	// label.
	SessionID uint64
	Seq       uint64
	Remote    net.Addr
	Group     string
	// Type, Cause, CommonAddr and IOA (of the first information object)
	// describe the ASDU; Negative and Test are its flags.
	Type       asdu.TypeID
	Cause      asdu.Cause
	CommonAddr asdu.CommonAddr
	IOA        asdu.IOA
	Negative   bool
	Test       bool
	Outcome    Outcome
	// Err is the decoding error, the authorizer's error, or why the
	// decision failed or ended.
	Err error
}

// errAuthorizerPanicked is the Err of a decision that panicked.
var errAuthorizerPanicked = errors.New("iec104: authorizer did not return normally")

// observeConn reports a connection fact. A panic is logged and ignored.
func (s *Server) observeConn(ev ConnectionEvent) {
	if f := s.opts.observer.Connection; f != nil {
		_ = s.running.Call(s.log, "Observer.Connection", func() { f(ev) })
	}
}

// reject closes a connection before a session exists and reports it.
func (s *Server) reject(conn net.Conn, grp *group, reason RejectReason, err error) {
	_ = conn.Close()
	if s.opts.observer.Connection == nil {
		return
	}
	ev := ConnectionEvent{Kind: ConnectionRejected, Remote: conn.RemoteAddr(), Reason: reason, Err: err}
	if grp != nil {
		ev.Group = grp.name
	}
	s.observeConn(ev)
}

// observe reports the outcome of an ASDU of the session. a is nil when it
// did not decode. A panic is logged and ignored.
func (s *Session) observe(seq uint64, a *asdu.ASDU, out Outcome, err error) {
	f := s.srv.opts.observer.Request
	if f == nil {
		return
	}
	ev := RequestEvent{SessionID: s.id, Seq: seq, Remote: s.conn.RemoteAddr(), Group: s.group.name, Outcome: out, Err: err}
	if a != nil {
		ev.Type, ev.Cause, ev.CommonAddr = a.Type, a.Cause, a.CommonAddr
		ev.Negative, ev.Test = a.Negative, a.Test
		if obj := a.First(); obj != nil {
			ev.IOA = obj.Address()
		}
	}
	_ = s.srv.running.Call(s.log, "Observer.Request", func() { f(ev) })
}

// authorize asks the authorizer about a and answers a refusal. It reports
// whether a may be handled.
func (s *Session) authorize(f func(context.Context, Request) error, seq uint64, a *asdu.ASDU) bool {
	req := Request{Session: s, Seq: seq, ASDU: a.Clone()}
	var derr error
	normal := false
	defer func() {
		if !normal {
			// runtime.Goexit: the session ends with the dispatcher.
			s.observe(seq, a, OutcomeFailed, iec104.ErrCallbackExited)
		}
	}()
	cerr := s.srv.running.Call(s.log, "authorizer", func() { derr = f(s.ctx, req) })
	normal = true
	switch {
	case cerr != nil:
		s.log.Security().Warn("request refused: the authorizer did not return normally", "asdu", a.String())
		s.observe(seq, a, OutcomeFailed, errAuthorizerPanicked)
		s.refuse(a, nil)
		return false
	case s.ended():
		// The session ended while the decision was pending: whatever it
		// says, it has refused, and there is nobody to answer.
		s.observe(seq, a, OutcomeEnded, iec104.ErrDecisionEnded)
		return false
	case derr != nil:
		s.log.Security().Info("request refused by the authorizer", "asdu", a.String(), "error", derr)
		s.observe(seq, a, OutcomeRefused, derr)
		s.refuse(a, derr)
		return false
	}
	s.observe(seq, a, OutcomeAllowed, nil)
	return true
}

// refuse answers a refused request as err selects (see [Refusal]).
func (s *Session) refuse(a *asdu.ASDU, err error) {
	// The error is the Authorizer's: its methods are application code.
	if r, ok := callback.As[*Refusal](s.log, "Authorizer error", err); ok {
		if r.Silent {
			return
		}
		if r.Cause != 0 {
			_ = s.Reply(a, r.Cause, true)
			return
		}
	}
	var cause asdu.Cause
	switch a.Cause {
	case asdu.CauseActivation:
		cause = asdu.CauseActivationCon
	case asdu.CauseDeactivation:
		cause = asdu.CauseDeactivationCon
	default:
		cause = a.Cause
	}
	_ = s.Reply(a, cause, true)
}
