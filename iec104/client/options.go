// SPDX-License-Identifier: MIT

package client

import (
	"context"
	"crypto/tls"
	"math/rand/v2"
	"net"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"

	"github.com/otfabric/go-iec60870-5/asdu"
	iec104 "github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/apci"
	"github.com/otfabric/go-iec60870-5/sec"
	"github.com/otfabric/go-iec60870-5/telecontrol"
)

// Handler receives the ASDUs the controlled station sends.
//
// HandleASDU is called from a single goroutine per connection, in the order
// the ASDUs arrived. The answers of requests are matched before, on another
// goroutine: a handler that blocks delays the ASDUs that follow, not the
// answers other goroutines are waiting for, until 256 ASDUs wait for it.
// Then the client stops taking ASDUs from the connection, answers included,
// and withholds its acknowledgements, so the station stops sending (k). The
// handler runs behind the state handler: "started" and "stopped" may be
// reported, and StartDT and StopDT return, before the handler has been
// given the ASDUs received before the change. "disconnected" is reported
// after the handler's last call for the connection.
//
// It may call [Client.Send], [Client.State] and [Client.Close]. The request
// methods ([Client.Command], [Client.Interrogate], [Client.Read] and the
// like) fail with [iec104.ErrInHandler]: their answers could wait behind
// the ASDUs queued for the handler. Start a goroutine for work that needs
// them.
//
// A handler that does not return normally is logged with its stack and
// closes the client: the state handler is told "disconnected" with an
// error wrapping [iec104.ErrClosed] that names the handler. The same holds
// for the state handler, the start handler ([WithStartHandler]), the
// [Dialer] ([WithDialer]) and the metrics ([WithMetrics]); the switch
// handler of a [Group] ([WithSwitchHandler]) closes the group.
//
// The *asdu.ASDU is shared: an ASDU that a request collects is the same
// value the request returns to its caller, on another goroutine, and the
// client reads it while it matches answers. Treat it as read-only; copy
// what you need to change.
type Handler interface {
	HandleASDU(a *asdu.ASDU)
}

// HandlerFunc adapts a function to a [Handler].
type HandlerFunc func(a *asdu.ASDU)

// HandleASDU calls f.
func (f HandlerFunc) HandleASDU(a *asdu.ASDU) { f(a) }

// Dialer establishes the transport connection. *net.Dialer and *tls.Dialer
// satisfy it.
type Dialer interface {
	DialContext(ctx context.Context, network, address string) (net.Conn, error)
}

// Reconnect configures automatic reconnection. The delay starts at MinDelay
// and doubles after every failed attempt up to MaxDelay; each wait is
// chosen at random between half the delay and the delay (equal jitter).
type Reconnect struct {
	// MinDelay is the delay before the first attempt after a connection
	// was lost. Default 1s.
	MinDelay time.Duration
	// MaxDelay caps the exponential backoff between attempts. Default 30s.
	MaxDelay time.Duration
}

// Option configures a [Client].
type Option func(*options)

type options struct {
	params     apci.Params
	asduParams asdu.Params
	originator uint8
	handler    Handler
	onState    func(iec104.State, error)
	onEnded    func(telecontrol.Ended)
	logger     iec60870.Logger
	metrics    iec104.Metrics
	dialer     Dialer
	tls        *tls.Config
	tlsPolicy  *iec104.TLSCertPolicy
	autoStart  bool
	reconnect  *Reconnect
	retry      *Retry
	onStart    func(ctx context.Context, c *Client)
	onSwitch   func(active *Client)
	stateTap   func() // Group: called after every state change
	// member is set for a connection of a Group, which accounts the lane
	// of the shared endpoint's security events itself, once.
	member bool
	// failpoint, when not nil, is called at named points inside the client
	// where a test wants to hold it: the windows between two steps that
	// belong together. Tests only.
	failpoint      func(name string)
	requestTimeout time.Duration
	// abandonTimeout bounds the wait of an abandoned exchange; zero is the
	// default (WithAbandonTimeout).
	abandonTimeout time.Duration
	// drainTimeout bounds the wait of Close and Shutdown for callbacks;
	// zero is the default (WithDrainTimeout).
	drainTimeout time.Duration
	// maxResult bounds the ASDUs (directory entries for ListFiles) one
	// collecting request returns; zero is no bound.
	maxResult int
	security  *sec.Endpoint
	// allowed, when not nil, is the set of type identifications the client
	// may send (WithAllowedTypes).
	allowed map[asdu.TypeID]struct{}
	// randN, when not nil, replaces rand.Int64N as the source of the
	// jitter of the backoff delays. Tests only.
	randN func(n int64) int64
}

// jitter returns the pause for a backoff delay d: a time chosen at random
// between d/2 and d ("equal jitter"), so that clients that lost a station
// at the same moment do not try again in step.
func (o *options) jitter(d time.Duration) time.Duration {
	if d <= 1 {
		return d
	}
	randN := o.randN
	if randN == nil {
		randN = rand.Int64N
	}
	half := d / 2
	return half + time.Duration(randN(int64(d-half)+1))
}

func defaultOptions() options {
	return options{
		params:         apci.DefaultParams(),
		asduParams:     asdu.IEC104,
		autoStart:      true,
		requestTimeout: 10 * time.Second,
		maxResult:      DefaultMaxResult,
	}
}

// DefaultMaxResult is the default bound of [WithMaxResult], as for the
// IEC 60870-5-101 client.
const DefaultMaxResult = 65536

// WithMaxResult bounds what one collecting request returns: the ASDUs of
// [Client.Interrogate] and [Client.CounterInterrogate], the directory
// entries of [Client.ListFiles]. The answer that would exceed n ends the
// request with what was collected so far and an error wrapping
// [telecontrol.ErrResultLimit], instead of growing it until its deadline;
// such a request is not retried. Zero means [DefaultMaxResult], negative
// means no bound. Choose n above the number of ASDUs the largest station
// sends in answer to a general interrogation.
func WithMaxResult(n int) Option {
	return func(o *options) {
		switch {
		case n == 0:
			o.maxResult = DefaultMaxResult
		case n < 0:
			o.maxResult = 0
		default:
			o.maxResult = n
		}
	}
}

// WithParams sets the protocol parameters k, w and t0..t3. Zero K, W, T0,
// T1 and T2 take their defaults; a zero T3 disables the idle test. The
// values must match the configuration of the controlled station.
func WithParams(p apci.Params) Option {
	return func(o *options) { o.params = p.WithDefaults() }
}

// WithASDUParams overrides the ASDU layout. IEC 60870-5-104 fixes it to
// [asdu.IEC104], so this is only needed for non-conformant devices or to
// set the time zone of time tags with [asdu.Params.In].
func WithASDUParams(p asdu.Params) Option {
	return func(o *options) { o.asduParams = p }
}

// WithOriginator sets the originator address placed in ASDUs built by the
// client's request methods. Default 0.
func WithOriginator(oa uint8) Option {
	return func(o *options) { o.originator = oa }
}

// WithHandler sets the receiver of ASDUs. Without one, received ASDUs are
// only visible through the request methods that collect them.
func WithHandler(h Handler) Option {
	return func(o *options) { o.handler = h }
}

// WithStateHandler registers a callback for connection state changes. err
// is the reason when the state is [iec104.StateDisconnected] or a
// reconnect attempt failed, nil otherwise. Notifications are delivered one
// at a time, in order, and each state once: "disconnected" is the last
// thing a closed client reports.
//
// The callback may call the client, [Client.Close] included. It should
// return soon: the next notification waits for it, and so does a
// [Client.Close] called from another goroutine. [Client.Connect],
// [Client.StartDT] and [Client.StopDT] return after the state they caused
// has been reported, but wait for a call in progress on another goroutine
// only until their context ends: the notification is then delivered after
// that call, and the method returns its own result.
func WithStateHandler(f func(state iec104.State, err error)) Option {
	return func(o *options) { o.onState = f }
}

// WithEndedHandler registers a callback that is told of every request that
// returned without its answer (at its deadline, say, or when its context
// was cancelled) once it is released ([telecontrol.Ended]): its answer
// arrived late (Late, which the [Handler] receives as well), or it did not
// and the outcome is unknown (Err says why: the abandon timeout ended the
// connection, [iec104.ErrAnswerOverdue]; the connection ended otherwise;
// the client was closed). A request whose started period ended before its
// answer returned [iec104.ErrNotStarted] and is told the same way, when
// its answer arrives or its connection ends. The requests released by the
// end of a connection are told before the state handler is told of that
// end.
//
// It matters for commands: a command whose outcome is unknown may or may
// not have operated the process. After such an event, and after a
// reconnect, read the state of the process ([Client.Interrogate],
// [Client.Read]) before acting on it.
//
// The calls are delivered as the state handler's are ([WithStateHandler]),
// in one order with them, one at a time; they may run on the goroutine
// that receives from the connection, so the callback should return soon.
// It may call [Client.Send], [Client.State] and [Client.Close]; the
// request methods return [iec104.ErrInHandler]. One that does not return
// normally closes the client, as for the [Handler].
func WithEndedHandler(f func(e telecontrol.Ended)) Option {
	return func(o *options) { o.onEnded = f }
}

// WithLogger sets the logger. Nil, the default, disables logging. A call of
// the logger that does not return normally loses its entry, which is
// written once more, with the value and the stack, through the logger's
// Errorf; the client goes on. The logger runs on a goroutine of its own
// (see [iec60870.Logger]).
func WithLogger(l iec60870.Logger) Option {
	return func(o *options) { o.logger = l }
}

// WithMetrics sets the metrics callbacks. Nil, the default, disables them.
// They run on a goroutine of their own, in order, and are dropped, counted,
// when 1024 wait ([Client.DroppedObservations]; see [iec104.Metrics]). A
// callback that does not return normally, of [iec104.RequestMetrics]
// included, is logged with its stack and changes nothing else: the client
// goes on.
func WithMetrics(m iec104.Metrics) Option {
	return func(o *options) { o.metrics = m }
}

// WithDialer replaces the transport dialer, for example to bind a local
// address, go through a proxy or connect over an in-memory pipe in tests.
// When combined with [WithTLS] the TLS handshake runs on top of the
// connection the dialer returns. A dialer that returns neither a connection
// nor an error fails the connect with [iec104.ErrConnectFailed]. One that
// does not return normally is logged with its stack and closes the client,
// as for the [Handler]: the connect fails with [iec104.ErrClosed].
func WithDialer(d Dialer) Option {
	return func(o *options) { o.dialer = d }
}

// WithSecurity applies the application-layer security of IEC 62351-5
// (IEC TS 60870-5-7) to the connection: ep, which must have the role
// sec.Controlling, runs the Station Association and the Session Key Change
// when data transfer starts, and from then on every ASDU travels as Secure
// Data. [Client.Connect] returns once the secure session is established, or
// fails with the reason it could not be. Requests sent before that wait for
// it, within their timeout.
//
// The clients of a [Group] serve one controlled station and share one
// Endpoint: the station keeps one association per controlling station, and
// the connection with data transfer started carries it. Security can be
// combined with [WithTLS].
//
// The endpoint tells its sec.Config.OnEvent of security events in order on
// a goroutine of its own, never on the connection's: an OnEvent that
// blocks holds no connection, and at most sec.EventQueueLength events wait
// for it (see [sec.Endpoint.DroppedSecurityEvents]). OnEvent is an
// observation: one that panics is logged to sec.Config.Logger and changes
// nothing, and one that ends its goroutine (runtime.Goexit) loses that
// event, counted. The client accounts the calls of OnEvent with those of
// the Logger and the Metrics: [Client.FlushObservations] waits for them,
// and one still running when the close completes is counted in Abandoned
// and AbandonedTotal.
func WithSecurity(ep *sec.Endpoint) Option {
	return func(o *options) { o.security = ep }
}

// WithTLS secures the connection with TLS as profiled by IEC 62351-3. The
// conventional port is [apci.DefaultTLSPort]. If cfg.ServerName is empty it
// is taken from the address.
//
// The callbacks of cfg (GetClientCertificate, VerifyPeerCertificate,
// VerifyConnection and the others) run during the handshake, on the
// goroutine that connects: Connect's or the reconnect loop's. One that does
// not return normally is logged with its stack and closes the client, as
// for the [Handler]: the connect fails with [iec104.ErrClosed], and the
// state handler is told "disconnected" with an error that names it. A
// renegotiation that cfg.Renegotiation allows (TLS 1.2; off by default)
// runs them again later, on the connection's reader, outside this.
func WithTLS(cfg *tls.Config) Option {
	return func(o *options) { o.tls = cfg }
}

// WithTLSCertPolicy applies an opt-in lifecycle policy to the station's
// TLS certificate (IEC 62351-3, the transport; not the certificates of
// [WithSecurity]): after every handshake, before anything is sent, the
// policy's Revalidate is asked, and a refusal fails that connect with an
// error wrapping [iec104.ErrConnectFailed] and
// [iec104.ErrTLSCertificateRefused]. On the established connection the
// policy reports the approaching and the passed expiry of the certificate
// ([iec104.TLSCertEvent]) and asks Revalidate again then and every
// Interval; a refusal ends the connection with an error wrapping
// ErrTLSCertificateRefused, which the state handler is told.
//
// With [WithReconnect] the client then establishes the connection anew:
// a full handshake, in which the tls.Config verifies the certificate as
// on the first connect (an expired one fails it), and a new revalidation,
// so that a certificate that is not valid is refused and a renewed one is
// taken. Without it the client is disconnected.
//
// Expiry alone ends nothing: whether an expired certificate ends a
// connection is the decision of Revalidate. Without this option nothing
// is checked after the handshake. The policy needs a TLS connection
// ([WithTLS], or a [Dialer] that returns a *tls.Conn): any other is
// refused. Revalidate runs on a goroutine of its own for the connection;
// [Client.Close] cancels its context and waits for it to return, unless
// it calls Close itself.
func WithTLSCertPolicy(p iec104.TLSCertPolicy) Option {
	return func(o *options) { o.tlsPolicy = &p }
}

// WithAutoStart controls whether STARTDT is sent as part of connecting and
// reconnecting. Default true. Disable it for a redundant standby
// connection, which stays in STOPDT until [Client.StartDT] is called.
func WithAutoStart(enabled bool) Option {
	return func(o *options) { o.autoStart = enabled }
}

// WithReconnect enables automatic reconnection: when an established
// connection is lost, the client re-dials with exponential backoff until it
// succeeds or is closed. Requests issued while disconnected fail with
// [iec104.ErrNotConnected]. Zero fields of r take their defaults.
func WithReconnect(r Reconnect) Option {
	return func(o *options) {
		if r.MinDelay <= 0 {
			r.MinDelay = time.Second
		}
		if r.MaxDelay < r.MinDelay {
			r.MaxDelay = max(30*time.Second, r.MinDelay)
		}
		o.reconnect = &r
	}
}

// Retry configures automatic retries of idempotent requests. Each wait
// before another attempt is chosen at random between half the delay and
// the delay (equal jitter).
type Retry struct {
	// Attempts is the total number of attempts, the first one included.
	// Default 3.
	Attempts int
	// Backoff is the delay before the second attempt; it doubles with
	// every further attempt. Default 500ms.
	Backoff time.Duration
	// MaxBackoff caps the delay. Default 10s.
	MaxBackoff time.Duration
}

// WithRetry makes the client repeat requests that are safe to repeat when
// they fail for a transient reason. Zero fields of r take their defaults.
//
// Retried: [Client.Interrogate], [Client.CounterInterrogate] with
// [asdu.FreezeRead], [Client.Read], [Client.TestCommand] and
// [Client.ListFiles]. They only read from the station.
//
// Never retried: [Client.Command], [Client.Deactivate], [Client.ClockSync],
// [Client.ResetProcess], [Client.GetFile], [Client.PutFile] and
// [Client.Send]. A command whose confirmation was
// lost may already have operated the process, and IEC 60870-5-104 has no way
// to ask; repeating it is the application's decision.
//
// A request is repeated when the connection was lost or is not established,
// or when the station did not answer within the request timeout. It is not
// repeated when the station refused it ([*iec104.NegativeError]), when an
// identical request is pending (also one that ended without its answer,
// [iec104.ErrPending]) or when the caller's context ended. Combine
// with [WithReconnect]: the backoff gives the client time to come back.
// An attempt that ended without its answer stays registered for it
// ([WithAbandonTimeout]): the next attempt waits until that answer has
// arrived or the wait has ended, bounded by the caller's context and
// Close, so that it does not take the answer of the earlier attempt. When
// that wait ended the connection ([iec104.ErrAnswerOverdue]), the next
// attempt also waits for the reconnect, bounded by the request timeout,
// the caller's context and Close.
//
// With retries enabled the request timeout bounds each attempt, also when
// the caller's context has a deadline; that deadline bounds the whole call.
func WithRetry(r Retry) Option {
	return func(o *options) {
		if r.Attempts <= 0 {
			r.Attempts = 3
		}
		if r.Backoff <= 0 {
			r.Backoff = 500 * time.Millisecond
		}
		if r.MaxBackoff < r.Backoff {
			r.MaxBackoff = max(10*time.Second, r.Backoff)
		}
		o.retry = &r
	}
}

// WithStartHandler registers a function that runs each time the client has
// established a connection and started data transfer on it: after
// [Client.Connect] and after every automatic reconnect. It is the place for
// what a controlling station does on a fresh connection, typically a general
// interrogation and a clock synchronization.
//
// f runs on its own goroutine and may call any method of the client,
// [Client.Close] included. ctx is cancelled when that connection ends or the
// client is closed. [Client.Close] waits for f to return, except when f
// itself calls it.
//
// One call runs at a time. The call for a connection established while
// the call for an earlier one is still running waits for it to return,
// and then runs on the same goroutine; a newer connection's call replaces
// a waiting one, and a waiting call whose connection has ended by then
// does not run. f should return when ctx ends: one that does not holds
// back the calls for later connections, but never more than one call is
// left running. Each call that did not run is logged at Warn and counted by
// [Client.StartHandlerSkipped]. [Client.Shutdown] counts the call still
// running when its context ends.
func WithStartHandler(f func(ctx context.Context, c *Client)) Option {
	return func(o *options) { o.onStart = f }
}

// WithSwitchHandler registers a callback of a [Group]: it is called when
// another connection of the group becomes the active one, with that
// connection's client, or with nil when no connection is available any more.
// Calls are made one at a time and in order. The callback may call the
// group, [Group.Switchover] and [Group.Close] included, and should return
// soon: the next call waits for it. A plain [Client] ignores the option.
func WithSwitchHandler(f func(active *Client)) Option {
	return func(o *options) { o.onSwitch = f }
}

// WithRequestTimeout bounds how long a request method waits for the
// confirmation or the data it asked for when its context has no deadline.
// Default 10s. Zero or negative disables the bound. With [WithRetry] it
// bounds every attempt, whatever the context.
func WithRequestTimeout(d time.Duration) Option {
	return func(o *options) { o.requestTimeout = d }
}

// WithAbandonTimeout bounds how long a request that ended without its
// answer (at its deadline, say, or when its context was cancelled) waits
// for that answer, so that a later request does not take it: meanwhile
// the answer goes to the [Handler] only ([Client.StaleDropped]), and a
// new request it could be taken for (the same type identification and
// first object address, for the same station or with the broadcast
// address) returns an error wrapping [iec104.ErrBusy] and
// [iec104.ErrPending]; [WithRetry] waits for it instead. The answer that
// ends the request, the end of the connection and Close release it. The
// end of the started period (STOPDT) does not: a request still waiting
// for its answer then returns [iec104.ErrNotStarted] and is held in the
// same way, because the station sends a confirmation it still owes once
// data transfer is started again on that connection. At most [telecontrol.MaxAbandoned] requests wait
// so; while they do every new request returns that error. Zero or
// negative means the request timeout ([WithRequestTimeout]), or
// [telecontrol.DefaultAbandonTimeout] without one: the wait is always
// bounded.
//
// When the abandon timeout passes without the answer, the client ends the
// connection the request was sent on, with an error wrapping
// [iec104.ErrAnswerOverdue] and [iec104.ErrConnectionLost], logged at Warn
// and counted by [Client.StaleTimeouts]: an answer the station sends later
// would arrive on that connection, where a later request could take it
// for its own (a set point's confirmation does not tell its value). No
// option turns this off, with or without [WithSecurity]. The end takes
// the path of any lost connection: the requests still waiting on it fail
// with that error, the state handler is told, the ended handler
// ([WithEndedHandler]) is told of the released requests first, and with
// [WithReconnect] the client connects anew; without it the client stays
// disconnected, and its requests return an error wrapping
// [iec104.ErrNotConnected] and the error the connection ended with, so
// errors.Is(err, iec104.ErrAnswerOverdue) tells this end from one the
// station or the network caused. In a [Group] it is the loss
// of that connection: when it was the active one, the group starts data
// transfer on a standby and establishes the lost one again in the
// background. A switchover ([Group.Switchover]) ends the started period
// of the connection it leaves: the requests held on it stay with that
// connection. The answer the station sends there when data transfer is
// started on it again releases them; when their abandon timeout passes
// first, that connection, now a standby, ends as a lost one, the group
// establishes it again, and they are released with their outcome unknown
// ([WithEndedHandler]). A request on the new active connection cannot
// take an answer sent on the old one.
//
// Choose it above the longest time the station takes to answer.
func WithAbandonTimeout(d time.Duration) Option {
	return func(o *options) { o.abandonTimeout = d }
}

// WithDrainTimeout bounds how long Close, and Shutdown whatever its
// context, wait for the application's callbacks, of a [Client] or a
// [Group]: past it they return an [iec60870.ShutdownError] that counts
// those still running, which the close abandons ([Client.Abandoned],
// [Group.Abandoned]); the close completes when they have returned. Zero or
// negative, the default, is [iec60870.DefaultDrainTimeout]; there is no
// unbounded value.
func WithDrainTimeout(d time.Duration) Option {
	return func(o *options) { o.drainTimeout = d }
}

// WithAllowedTypes restricts what the client may send to the given type
// identifications: a request or [Client.Send] of any other type fails with
// [iec104.ErrTypeNotAllowed] before anything is sent, and each refusal is
// logged. It is a decision point for the operations the application
// sends, set in one place for every component that uses the client, and a
// table: called with no types it allows nothing. Without it every type is
// allowed. The list is copied; the APCI (STARTDT, STOPDT, TESTFR) and the
// key management of [WithSecurity] are not restricted.
func WithAllowedTypes(types ...asdu.TypeID) Option {
	return func(o *options) {
		o.allowed = make(map[asdu.TypeID]struct{}, len(types))
		for _, t := range types {
			o.allowed[t] = struct{}{}
		}
	}
}
