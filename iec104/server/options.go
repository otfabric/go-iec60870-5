// SPDX-License-Identifier: MIT

package server

import (
	"context"
	"crypto/tls"
	"net"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"

	"github.com/otfabric/go-iec60870-5/asdu"
	iec104 "github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/apci"
	"github.com/otfabric/go-iec60870-5/sec"
)

// Option configures a [Server].
type Option func(*options)

type options struct {
	params      apci.Params
	asduParams  asdu.Params
	tls         *tls.Config
	tlsPolicy   *iec104.TLSCertPolicy
	logger      iec60870.Logger
	metrics     iec104.Metrics
	maxSessions int
	maxPending  int
	maxPerAddr  int
	groups      []RedundancyGroup
	queueSize   int
	commonAddrs map[asdu.CommonAddr]struct{}
	accept      func(remote net.Addr) bool
	onState     func(s *Session, state iec104.State, err error)
	security    func(group string, aim uint16) (*sec.Endpoint, error)
	authorize   func(ctx context.Context, req Request) error
	observer    Observer
	drain       time.Duration
	// failpoint, when not nil, is called at named points inside the
	// server where a test wants to hold it. Tests only.
	failpoint func(name string)
}

func defaultOptions() options {
	return options{params: apci.DefaultParams(), asduParams: asdu.IEC104}
}

// WithParams sets the protocol parameters k, w and t1..t3; t0 bounds the TLS
// handshake of an accepted connection. Zero K, W, T1 and T2 take their defaults; a zero T3
// disables the idle test. The values must match the configuration of the
// controlling stations.
func WithParams(p apci.Params) Option {
	return func(o *options) { o.params = p.WithDefaults() }
}

// WithASDUParams overrides the ASDU layout. IEC 60870-5-104 fixes it to
// [asdu.IEC104], so this is only needed for non-conformant peers or to set
// the time zone of time tags with [asdu.Params.In].
func WithASDUParams(p asdu.Params) Option {
	return func(o *options) { o.asduParams = p }
}

// WithTLS makes the server accept TLS connections only, as profiled by
// IEC 62351-3: [Server.ListenAndServe] listens with cfg, and
// [Server.Serve] runs the handshake with cfg on every accepted connection
// that is not already a *tls.Conn (from a TLS listener given to Serve,
// whose own configuration then applies). Set cfg.ClientAuth to
// tls.RequireAndVerifyClientCert to authenticate controlling stations;
// the server adds no check of its own to the configuration.
//
// The tls.Config is how an application admits controlling stations by
// their certificate: VerifyConnection (or VerifyPeerCertificate) sees the
// verified chains and refuses with an error, which closes the connection
// before a session exists, reported as [RejectTLSHandshake]. It is a
// decision point of the transport, asked once per connection; the
// session it admits lasts until it ends or [Session.Close] ends it, and
// a certificate that expires meanwhile is not asked about again, unless
// [WithTLSCertPolicy] is set.
//
// The server completes the handshake of each connection, within t0, on the
// goroutine that accepted it, and the callbacks of the tls.Config
// (GetCertificate, GetConfigForClient, VerifyPeerCertificate,
// VerifyConnection and the others) run there: of cfg, or of the TLS
// listener given to Serve. One that does not return normally is logged
// with its stack and rejects only that connection, logged as "connection
// rejected" with the reason "tls.Config callback did not return
// normally", as for [WithAccept]; the server goes on serving the others.
//
// A TLS connection becomes the active connection of its redundancy group,
// declared ([WithRedundancyGroups]) or "default", only when the tls.Config
// verified a client certificate on it (ConnectionState().VerifiedChains
// not empty): with tls.RequireAndVerifyClientCert, or with
// tls.VerifyClientCertIfGiven when the client sent one. A connection
// without one gets its STARTDT con and takes nothing over: the active
// connection is not closed, and the events of [Server.Enqueue] stay with
// it. TLS that authenticates the server only stays allowed; its
// connections never become active. When cfg.ClientAuth is not
// tls.RequireAndVerifyClientCert and cfg has no GetConfigForClient, a
// warning is logged once: by [New] when WithRedundancyGroups is set, and
// otherwise by the first [Server.Enqueue]. The
// same holds for the connections of a TLS listener given to Serve. It is
// this package's rule: IEC TS 60870-5-7:2025 7.3.2 makes the TLS
// connections of a redundancy group independent of each other and does
// not set it. [Server.Broadcast], [Session.Send] and the answers to
// requests do not depend on it.
func WithTLS(cfg *tls.Config) Option {
	return func(o *options) { o.tls = cfg }
}

// WithTLSCertPolicy applies an opt-in lifecycle policy to the certificate
// of the controlling station (IEC 62351-3, the transport; not the
// certificates of [WithSecurity]). After the handshake, before a session
// exists, the policy's Revalidate is asked, within t0 and as part of the
// handshake for [WithMaxSessions]; a refusal closes the connection,
// reported as [RejectTLSCertificate]. On the session the policy reports
// the approaching and the passed expiry of the certificate
// ([iec104.TLSCertEvent], keyed by [Session.ID]) and asks Revalidate again
// then and every Interval; a refusal ends the session with an error
// wrapping [iec104.ErrTLSCertificateRefused], reported as
// [ConnectionClosed] and to the state handler. A controlling station that
// connects again goes through the handshake, whose tls.Config verifies the
// certificate (an expired one fails it), and through the policy again.
//
// Expiry alone ends nothing: whether an expired certificate ends a
// session is the decision of Revalidate. Without this option a session is
// not asked about again. The policy needs TLS connections ([WithTLS], or
// a TLS listener given to Serve): any other is refused. Revalidate runs on
// a goroutine of its own for each session; [Server.Close] cancels its
// context and waits for it to return, unless it calls Close itself.
func WithTLSCertPolicy(p iec104.TLSCertPolicy) Option {
	return func(o *options) { o.tlsPolicy = &p }
}

// WithLogger sets the logger. Nil, the default, disables logging. A call of
// the logger that does not return normally loses its entry, which is
// written once more, with the value and the stack, through the logger's
// Errorf; the server and the session that logged go on. The logger runs on
// a goroutine of its own (see [iec60870.Logger]).
func WithLogger(l iec60870.Logger) Option {
	return func(o *options) { o.logger = l }
}

// WithDrainTimeout bounds how long [Server.Close], and [Server.Shutdown]
// whatever its context, wait for the application's callbacks: past it they
// return an [iec60870.ShutdownError] that counts those still running,
// which the close abandons ([Server.Abandoned], [Server.AbandonedTotal]);
// the close completes when they have returned. Zero or negative, the
// default, is [iec60870.DefaultDrainTimeout]; there is no unbounded value.
func WithDrainTimeout(d time.Duration) Option {
	return func(o *options) { o.drain = d }
}

// WithMetrics sets the metrics callbacks. Nil, the default, disables them.
// The server also uses [iec104.HandlerMetrics] when m implements it,
// found by a type assertion on m: a wrapper around another Metrics value
// must implement and forward it, or it is not called. The hooks run on a
// goroutine of their own, in order, and are dropped, counted, when 1024
// wait ([Server.DroppedObservations]; see [iec104.Metrics]). A hook that
// does not return normally, also one that ends its goroutine
// (runtime.Goexit), is logged and changes nothing: the session goes on.
func WithMetrics(m iec104.Metrics) Option {
	return func(o *options) { o.metrics = m }
}

// WithMaxSessions limits the number of simultaneous connections. A
// connection that has no session yet ([WithMaxPendingConnections]) counts
// from the moment it is accepted, before the filter of [WithAccept] and the
// TLS handshake. Further connections are closed immediately after accept,
// reported in batches as [RejectSessionLimit]. Zero, the default, means no
// limit.
func WithMaxSessions(n int) Option {
	return func(o *options) { o.maxSessions = n }
}

// DefaultMaxPendingConnections is the default of
// [WithMaxPendingConnections].
const DefaultMaxPendingConnections = 64

// WithMaxPendingConnections limits the number of accepted connections that
// have no session yet: in the filter of [WithAccept], the choice of the
// redundancy group, the TLS handshake ([WithTLS]) or the certificate
// policy ([WithTLSCertPolicy]). A connection is counted as it is
// accepted, before any of these runs, and its count is released when the
// goroutine that serves it until its session exists has ended, also when
// [Server.Close] closed the connection meanwhile. A connection accepted
// while n are counted is closed at once, before any application code runs
// for it, and so is one that [WithMaxSessions] would exceed with the
// counted ones; those are reported together, as one ConnectionRejected
// per batch with [RejectAdmissionLimit] or [RejectSessionLimit], from a
// goroutine of their own.
// Zero means [DefaultMaxPendingConnections]. No single source takes all of
// them: see [WithMaxPendingPerAddress].
func WithMaxPendingConnections(n int) Option {
	return func(o *options) { o.maxPending = n }
}

// WithMaxPendingPerAddress limits the share of one source among the
// connections that have no session yet ([WithMaxPendingConnections]), so
// that the connections of one controlling station, in a slow accept filter
// or TLS handshake, leave places for the others. A source is one IPv4
// address (also when mapped into IPv6), or the /64 prefix of an IPv6
// address, which one host commonly holds whole: the addresses of one /64
// share one budget. A connection accepted while its source has n counted
// is closed at once, before any application code runs for it, and
// reported in batches as [RejectAddressLimit]; connections from other
// sources are still admitted. A connection whose remote address is not an
// IP address (a listener of another network) has no source and counts
// against the other bounds only.
//
// Zero, the default, means one eighth of the smaller of
// [WithMaxPendingConnections] and [WithMaxSessions] (when set), at least
// one: 8 of the default 64, so that it takes 8 sources to fill the bound. A
// station that has several controlling stations behind one address (a NAT
// gateway, for one) that connect at the same moment raises it. A value at
// or above the bound shares nothing: one source may then take every place.
func WithMaxPendingPerAddress(n int) Option {
	return func(o *options) { o.maxPerAddr = n }
}

// WithCommonAddrs declares the common addresses this station answers to.
// An ASDU for any other address, except the broadcast address, is rejected
// with cause "unknown common address" before it reaches the [Handler].
// Without this option every common address is passed to the handler.
func WithCommonAddrs(addrs ...asdu.CommonAddr) Option {
	return func(o *options) {
		o.commonAddrs = make(map[asdu.CommonAddr]struct{}, len(addrs))
		for _, ca := range addrs {
			o.commonAddrs[ca] = struct{}{}
		}
	}
}

// WithAccept installs a filter for incoming connections, for example an
// allow-list of controlling station addresses. A connection for which f
// returns false is closed before any protocol exchange.
//
// f is a decision point on the network address, the only identity known
// at that moment, and is asked once per connection before the TLS
// handshake, on the goroutine that serves that one connection; it delays
// no other. A filter that does not return normally, or ends its
// goroutine, rejects the connection. One that returns true after
// [Server.Close] does not open a session. What it admits lasts as long
// as the connection: STARTDT, STOPDT and, in a redundancy group, taking
// over from another connection; [Session.Close] ends it.
func WithAccept(f func(remote net.Addr) bool) Option {
	return func(o *options) { o.accept = f }
}

// WithStateHandler registers a callback for session state changes:
// [iec104.StateStopped] when a connection is accepted and after STOPDT,
// [iec104.StateStarted] after STARTDT and [iec104.StateDisconnected] when
// the session ends, with err holding the reason (nil when the server
// closed it).
//
// For one session the callback and the [Handler] run on the same
// goroutine, in protocol order.
func WithStateHandler(f func(s *Session, state iec104.State, err error)) Option {
	return func(o *options) { o.onState = f }
}

// WithSecurity applies the application-layer security of IEC 62351-5
// (IEC TS 60870-5-7) to every connection.
//
// The station keeps one association per controlling station, which names
// itself by the AIM in every security message. newEndpoint makes the
// association when a controlling station is first heard in a redundancy
// group ("default" without [WithRedundancyGroups]); it must return an
// endpoint with the role sec.Controlled, or an error to refuse that AIM.
// Give each AIM a sec.Trust that accepts only that station's certificate
// (sec.Trust.Subjects or a pinned certificate), and the sec.Config.Roles
// it may exercise. The connections of one controlling station in a group
// (a client redundancy group) share its association, carried by the one
// with data transfer started; other controlling stations have their own.
//
// A connection is bound to the association its first security message
// names once a message on it is authenticated for that association: a
// Station Association or Session Key Change that completes, or Secure Data
// under the current session keys. Until then the station answers the key
// management on that connection, runs it apart from the association, and
// sends nothing else: the connection that carries the association keeps
// it, and what the other connection sends changes nothing of it. In the
// "default" group a connection that is not bound does not take the event
// queue of [Server.Enqueue] with its STARTDT either: it is given the
// queue once it is bound while data transfer is started. (A declared
// redundancy group switches on STARTDT, see [WithRedundancyGroups].)
// Bound, the connection takes the association over. An association that no
// message has authenticated is kept only while a connection waits for it;
// newEndpoint makes it again when that station is heard next.
//
// With security, an ASDU that is not protected is discarded, the
// [Handler] sees only the verified application data, and what the station
// sends waits until the controlling station has established a session. A
// request that the roles of the association do not permit is answered with
// a negative confirmation with cause [asdu.CauseNotAuthorized] before it
// reaches the Handler. Security can be combined with [WithTLS].
//
// No goroutine of a session calls sec.Config.OnEvent. A kept association
// (one a message has authenticated) tells the security events of the
// connection that carries it in order on a goroutine of its own, and at
// most sec.EventQueueLength of them wait for it (see
// [sec.Endpoint.DroppedSecurityEvents]). The events of the connections
// of a group that do not carry an association yet (what their key
// management reports until a message authenticates them, for an
// association that is kept or one that is not) are told on one queue of
// the group, with one goroutine: it holds sec.EventQueueLength events, at
// most an eighth of them from the connections of one source (an IPv4
// address or an IPv6 /64 prefix; the connections without one are one
// source), and what it drops is counted in [Server.DroppedSecurityEvents].
// So an OnEvent that blocks holds no session; one held on a kept
// association's event holds no other association's events, and one held on
// the group's queue holds the events of connections that do not carry an
// association yet, never those of a kept association. Each queue keeps its
// order, not both together: events reported before a message
// authenticated a connection may be told after later ones of its
// association, and OnEvent of one Endpoint may run on both goroutines at
// once. The lane of an association's events is the server's once the
// association is kept; an association that is not kept leaves nothing with
// the server. OnEvent is an observation: one that panics is logged to
// sec.Config.Logger and changes nothing, and one that ends its goroutine
// (runtime.Goexit) loses that event, counted. The server accounts the
// calls of OnEvent with those of the Logger and the Metrics:
// [Server.FlushObservations] waits for them, and one still running when
// the close completes is counted in Abandoned and AbandonedTotal. The
// factory is given the group and the AIM, so an OnEvent made in it can key
// the events of its association.
//
// newEndpoint is called on a goroutine of its own, never under a lock of
// the server and never on a connection's goroutines, one call at a time
// per AIM and at most 8 calls at once per redundancy group, of which the
// connections of one source (one IPv4 address, or one IPv6 /64 prefix)
// start at most one, abandoned calls included, until it returns; a message
// that names another AIM while 8 calls run, or while a call its source
// started runs, is discarded. A connection waits for
// the call of its AIM at most for the link parameter t2 and only until it
// closes; then that message is discarded and the connection goes on. A
// call still running after t2 is abandoned: until it returns, a message
// that names its AIM is discarded at once, and the call keeps its place
// among the 8. What a call returns after every connection waiting for it
// has stopped waiting is discarded, and the AIM is made again when that
// station is heard next. Server.Close does not wait for newEndpoint. A
// newEndpoint that panics or ends its goroutine ends the sessions waiting
// for it. newEndpoint may call the server, Server.Close included.
func WithSecurity(newEndpoint func(group string, aim uint16) (*sec.Endpoint, error)) Option {
	return func(o *options) { o.security = newEndpoint }
}
