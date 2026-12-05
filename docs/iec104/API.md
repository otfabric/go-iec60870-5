# API Reference: IEC 60870-5-104 (iec104 packages)

The public API by package. The godoc on [pkg.go.dev](https://pkg.go.dev/github.com/otfabric/go-iec60870-5)
(generated copy in [docs/api](../api/README.md)) is the authoritative text
for each symbol; this document is the map. `asdu` and `sec` are at the
module root, the rest under `iec104/`.

## Table of contents

- [Package `iec104`](#package-iec104)
- [Package `client`](#package-client)
- [Package `server`](#package-server)
- [Package `asdu`](#package-asdu)
- [Package `sec`](#package-sec)
- [Package `apci`](#package-apci)
- [Concurrency](#concurrency)

## Package `iec104`

`import iec104 "github.com/otfabric/go-iec60870-5/iec104"`

What client and server share.

### Errors

```go
var (
	ErrClosed         // closed by the application
	ErrNotConnected   // client has no connection
	ErrConnectFailed  // Connect/Dial failed; wraps the cause
	ErrNotStarted     // data transfer stopped
	ErrConnectionLost // peer closed or transport failed
	ErrTimeout        // t1 expired; connection closed
	ErrProtocol       // peer violated the protocol; connection closed
	ErrBusy           // identical request or conflicting procedure pending
	ErrInHandler      // client request method called from inside a handler
	ErrInvalidOption  // option value a client or server cannot be built with
	ErrCallbackExited // a callback ended its goroutine (runtime.Goexit); connection closed
	ErrTypeNotAllowed // client.WithAllowedTypes refused the type; nothing sent
	ErrDecisionEnded  // a server authorizer allowed after the session ended; refused
	ErrTLSCertificateRefused // the TLS certificate policy refused; wraps Revalidate's error
)

type NegativeError struct{ ASDU *asdu.ASDU }
func (e *NegativeError) Error() string
func (e *NegativeError) Cause() asdu.Cause
```

See [ERRORS.md](../../ERRORS.md).

### State

```go
type State uint8
const (
	StateDisconnected State = iota // no transport connection
	StateConnecting                // client is (re)establishing the connection
	StateStopped                   // connected, data transfer stopped (STOPDT)
	StateStarted                   // connected, data transfer started (STARTDT)
)
func (s State) String() string
```

### TLS certificate policy

The opt-in lifecycle policy of the peer's TLS certificate (IEC 62351-3, the
transport; not the certificates of `sec`), for `client.WithTLSCertPolicy`
and `server.WithTLSCertPolicy`. See
[SECURITY.md](../../SECURITY.md#certificate-lifecycle-opt-in).

```go
type TLSCertPolicy struct {
	Warning    time.Duration // report TLSCertExpiring this long before the expiry; 0: no warning
	Interval   time.Duration // also revalidate every Interval; 0: not periodically
	Revalidate func(ctx context.Context, check TLSCheck) error // nil allows; an error or panic refuses
	OnEvent    func(TLSCertEvent)                              // facts; a panic changes nothing
}

type TLSCheckReason uint8 // TLSCheckEstablished, TLSCheckInterval, TLSCheckExpiring, TLSCheckExpired
type TLSCheck struct {
	Reason      TLSCheckReason
	SessionID   uint64 // server session; 0 on a client and before the session exists
	Remote      net.Addr
	State       tls.ConnectionState
	Certificate *x509.Certificate // peer leaf, nil when none
	NotAfter    time.Time         // the expiry watched
	Now         time.Time         // tls.Config.Time when set
}

type TLSCertEventKind uint8 // TLSCertExpiring, TLSCertExpired, TLSCertRevalidated, TLSCertRefused
type TLSCertEvent struct {
	Kind        TLSCertEventKind
	Reason      TLSCheckReason
	SessionID   uint64
	Remote      net.Addr
	Certificate *x509.Certificate
	NotAfter    time.Time
	Err         error // TLSCertRefused: wraps ErrTLSCertificateRefused
}

func TLSExpiry(state tls.ConnectionState) time.Time // earliest NotAfter of the verified chain
```

- Expiry alone ends nothing; `Revalidate` decides. A refusal at establishment
  closes the connection unused; later it ends the connection, and a client
  with `WithReconnect` establishes it anew with a full handshake and another
  revalidation.
- A connection that is not TLS is refused while a policy is set.

### Metrics

The `Logger` interfaces (`Logger`, `FieldLogger`, `ContextLogger` and their
constructors) are in the module root package `iec60870`, shared with the
other companion standards: see [API.md](../../API.md#package-iec60870).
`WithLogger` of `client` and `server` takes an `iec60870.Logger`.

```go
type Metrics interface {
	OnConnect(remote net.Addr)
	OnDisconnect(remote net.Addr, err error)
	OnFrameSent(remote net.Addr, f apci.Frame, size int)
	OnFrameReceived(remote net.Addr, f apci.Frame, size int)
	OnDecodeError(remote net.Addr, err error)
}
type NopMetrics struct{} // embed to implement a subset

// Optional extensions, detected on the value given to WithMetrics.
type RequestMetrics interface { // client
	OnRequest(remote net.Addr, t asdu.TypeID, ca asdu.CommonAddr)
	OnRequestDone(remote net.Addr, t asdu.TypeID, ca asdu.CommonAddr, duration time.Duration, err error)
	OnRetry(remote net.Addr, t asdu.TypeID, ca asdu.CommonAddr, attempt int, err error)
}
type HandlerMetrics interface { // server
	OnHandled(remote net.Addr, t asdu.TypeID, cause asdu.Cause, duration time.Duration)
}
```

See [OBSERVABILITY.md](../../OBSERVABILITY.md).

## Package `client`

`import "github.com/otfabric/go-iec60870-5/iec104/client"`

The controlling station.

### Construction and lifecycle

```go
func New(addr string, opts ...Option) (*Client, error)
func Dial(ctx context.Context, addr string, opts ...Option) (*Client, error)

func (c *Client) Connect(ctx context.Context) error
func (c *Client) Close() error
func (c *Client) Shutdown(ctx context.Context) error
func (c *Client) State() iec104.State
func (c *Client) Phase() Phase // PhaseIdle, PhaseWaiting, PhaseDialing, PhaseHandshaking, PhaseStarting, PhaseEstablished
func (c *Client) Addr() string
```

- `addr` is `host:port`; a missing port becomes 2404, or 19998 with `WithTLS`.
- `Connect` dials (bounded by `ctx` and `t0`) and, unless `WithAutoStart(false)`,
  sends STARTDT. It returns `ErrBusy` when already connected or connecting and
  `ErrConnectFailed`, wrapping the cause, when the connection cannot be made.
- `Dial` is `New` + `Connect`.
- `Close` is safe to call more than once and from several goroutines, stops
  reconnecting, fails pending requests with `ErrClosed` and waits for the
  start handlers (`WithStartHandler`) to return, unless it is called from
  one. A closed client cannot be reused.
- `Shutdown(ctx)` closes as `Close` does but waits for the application's
  callbacks only until `ctx` ends; it then returns an
  `*iec60870.ShutdownError` with the number still running (wrapping
  `ctx.Err()`), and the close completes, on the goroutine of the callback
  that returns last, when they return: no goroutine of the library is left
  waiting. `Group.Shutdown` and `Server.Shutdown` do the same.
- `StartHandlerSkipped()` counts the calls of the start handler that did
  not run because the call for an earlier connection had not returned.

### Options

| Option | Default | Effect |
|--------|---------|--------|
| `WithParams(apci.Params)` | `apci.DefaultParams()` | `k`, `w`, `t0`..`t3`; zero fields take defaults, `T3: 0` disables the idle test |
| `WithASDUParams(asdu.Params)` | `asdu.IEC104` | ASDU layout and time zone of time tags |
| `WithOriginator(uint8)` | 0 | Originator address in requests built by the client |
| `WithHandler(Handler)` | none | Receiver of every ASDU from the station |
| `WithStateHandler(func(iec104.State, error))` | none | Connection state changes, with the reason |
| `WithAutoStart(bool)` | true | Send STARTDT on connect and reconnect |
| `WithReconnect(Reconnect)` | off | Re-dial after a loss; `MinDelay` 1s, `MaxDelay` 30s, exponential; each wait between half the delay and the delay (equal jitter) |
| `WithRetry(Retry)` | off | Repeat idempotent requests on transient failure; `Attempts` 3, `Backoff` 500ms doubling up to `MaxBackoff` 10s; each wait between half the delay and the delay (equal jitter) |
| `WithStartHandler(func(context.Context, *Client))` | none | Runs on a goroutine of its own after every connect and reconnect that started data transfer; one call at a time: the newest connection's call waits for the running one, and does not run if its connection ended meanwhile (counted by `StartHandlerSkipped`) |
| `WithSwitchHandler(func(*Client))` | none | `Group` only: the active connection changed |
| `WithDrainTimeout(time.Duration)` | `iec60870.DefaultDrainTimeout` (5s) | Longest `Close`, and `Shutdown` whatever its context, wait for the application's callbacks of the client or group; past it they return an `*iec60870.ShutdownError` counting those still running (`Abandoned`, `AbandonedTotal`); ≤ 0 is the default, there is no unbounded value |
| `WithRequestTimeout(time.Duration)` | 10s | Bound for request methods when the context has no deadline, and for every attempt with `WithRetry`; ≤ 0 disables |
| `WithAllowedTypes(...asdu.TypeID)` | all | Decision point for what the client sends: any other type fails with `iec104.ErrTypeNotAllowed` before anything is sent; no types allows nothing |
| `WithMaxResult(int)` | `DefaultMaxResult` (65536) | Bound of what one collecting request returns: the ASDUs of `Interrogate` and `CounterInterrogate`, the entries of `ListFiles`. The answer beyond it ends the request with the results so far and an error wrapping `telecontrol.ErrResultLimit`, not retried; 0 is the default, negative is no bound |
| `WithTLS(*tls.Config)` | none | TLS on top of the dialled connection |
| `WithTLSCertPolicy(iec104.TLSCertPolicy)` | none | Opt-in lifecycle policy of the station's TLS certificate: Revalidate after every handshake (a refusal fails the connect with `ErrConnectFailed` and `ErrTLSCertificateRefused`), expiry facts, revalidation at the warning, the expiry and every `Interval`; a refusal ends the connection, and `WithReconnect` establishes it anew. A plain connection is refused |
| `WithSecurity(*sec.Endpoint)` | none | IEC 62351-5 application-layer security; the endpoint must have role `sec.Controlling`. `Connect` returns once the secure session is established; share one endpoint among the clients of a `Group`, which serve one controlled station |
| `WithDialer(Dialer)` | `net.Dialer` | Custom transport |
| `WithLogger(iec60870.Logger)` | silent | Logging |
| `WithMetrics(iec104.Metrics)` | none | Metrics callbacks; `HandlerMetrics` found by type assertion (a wrapper must forward it); a panic changes nothing |

```go
type Handler interface{ HandleASDU(a *asdu.ASDU) }
type HandlerFunc func(a *asdu.ASDU)

type Dialer interface {
	DialContext(ctx context.Context, network, address string) (net.Conn, error)
}

type Reconnect struct{ MinDelay, MaxDelay time.Duration }

type Retry struct {
	Attempts   int           // total attempts, default 3
	Backoff    time.Duration // before the second attempt, doubling; default 500ms
	MaxBackoff time.Duration // default 10s
}
```

### Link control

```go
func (c *Client) StartDT(ctx context.Context) error  // STARTDT act → con
func (c *Client) StopDT(ctx context.Context) error   // STOPDT act → con
func (c *Client) TestLink(ctx context.Context) error // TESTFR act → con
```

### Application functions

Each sends a request and blocks until the station answers. A refusal is a
`*iec104.NegativeError`.

```go
func (c *Client) Interrogate(ctx context.Context, ca asdu.CommonAddr, qoi asdu.QOI) ([]*asdu.ASDU, error)
func (c *Client) CounterInterrogate(ctx context.Context, ca asdu.CommonAddr, request, freeze uint8) ([]*asdu.ASDU, error)
func (c *Client) Read(ctx context.Context, ca asdu.CommonAddr, ioa asdu.IOA) (*asdu.ASDU, error)
func (c *Client) ClockSync(ctx context.Context, ca asdu.CommonAddr, t time.Time) error
func (c *Client) Command(ctx context.Context, ca asdu.CommonAddr, obj asdu.InformationObject) error
func (c *Client) Deactivate(ctx context.Context, ca asdu.CommonAddr, obj asdu.InformationObject) error
func (c *Client) Parameter(ctx context.Context, ca asdu.CommonAddr, obj asdu.InformationObject) error
func (c *Client) TestCommand(ctx context.Context, ca asdu.CommonAddr) error
func (c *Client) ResetProcess(ctx context.Context, ca asdu.CommonAddr, qualifier uint8) error
func (c *Client) GetFile(ctx context.Context, ca asdu.CommonAddr, ioa asdu.IOA, name uint16) ([]byte, error)
func (c *Client) PutFile(ctx context.Context, ca asdu.CommonAddr, ioa asdu.IOA, name uint16, sections ...[]byte) error
func (c *Client) ListFiles(ctx context.Context, ca asdu.CommonAddr, ioa asdu.IOA) ([]asdu.FileDirectoryEntry, error)
```

| Method | Sends | Returns when |
|--------|-------|--------------|
| `Interrogate` | `C_IC_NA_1` activation | activation termination; result is the data with the matching "interrogated by …" cause |
| `CounterInterrogate` | `C_CI_NA_1` activation | with `asdu.FreezeRead`: activation termination; result is the counters with the matching "requested by … counter request" cause. With a freeze or reset qualifier: activation confirmation, no result |
| `Read` | `C_RD_NA_1` request | the ASDU with cause "request" containing the address |
| `ClockSync` | `C_CS_NA_1` activation | activation confirmation |
| `Command` | process command, activation | activation confirmation |
| `Deactivate` | process command, deactivation | deactivation confirmation |
| `Parameter` | `P_ME_NA_1`, `P_ME_NB_1`, `P_ME_NC_1` or `P_AC_NA_1` activation | activation confirmation |
| `TestCommand` | `C_TS_TA_1` activation, test sequence counter 0, 1, 2, … per client | activation confirmation |
| `ResetProcess` | `C_RP_NA_1` activation | activation confirmation |
| `GetFile` | `F_SC_NA_1` select, then the calls and acknowledgements of the procedure | the file is acknowledged; result is its content |
| `PutFile` | `F_FR_NA_1` file ready, then the sections, segments and checksums the station calls for | the station acknowledged the file |
| `ListFiles` | `F_SC_NA_1` with cause "request" | the entry marked as the last of the directory; result is the entries |

- `Command` accepts `SingleCommand`, `DoubleCommand`, `StepCommand`,
  `SetpointNormalized`, `SetpointScaled`, `SetpointFloat` and
  `BitstringCommand`. A non-zero `Time` selects the CP56Time2a type.
- `Parameter` accepts `ParameterNormalized`, `ParameterScaled`,
  `ParameterFloat` (parameter loading, IEC 60870-5-101:2003 7.4.9) and
  `ParameterActivation` (7.4.10); any other object is `asdu.ErrTypeMismatch`.
- Collected ASDUs are also delivered to the `Handler`.
- Two requests with the same type, common address and object address cannot
  be pending at once (`ErrBusy`): their answers would be indistinguishable.
- A request that is waiting when data transfer stops (`StopDT`, or a
  switchover of a group) fails with `ErrNotStarted`: the station cannot
  answer it any more. What the station sent before it confirmed the stop is
  delivered first.
- `GetFile` downloads a file (file transfer in monitor direction): select,
  call, then section by section, checking the length and checksum of every
  section and of the file and acknowledging them. A file the station refuses
  is a `*iec104.NegativeError`; a length or checksum that does not match is
  acknowledged negatively and returned as `ErrProtocol`. A station that
  announces more than 255 sections, the most a file can have, ends the
  transfer with `ErrProtocol` too. The request timeout
  bounds each wait for the station, the context the whole transfer. It is
  never retried.
- `PutFile` delivers a file (file transfer in control direction): each
  argument after the name is one section, sent in segments of up to 236
  octets. A station that refuses the file, or answers a section or the file
  with a negative acknowledgement, is a `*iec104.NegativeError`. Timeouts as
  for `GetFile`; never retried.
- `ListFiles` calls the directory at `ioa` (0: the station's default one)
  and collects `F_DR_TA_1` entries until the one with
  `asdu.FileLastOfDirectory`. It only reads and is retried under `WithRetry`.
- `Interrogate`, `CounterInterrogate` with `asdu.FreezeRead` and
  `ListFiles` collect at most `WithMaxResult` results (`DefaultMaxResult`,
  65536) and then end with the results so far and an error wrapping
  `telecontrol.ErrResultLimit`. A request that waits for one answer
  queues at most 16 mirrors ahead of it.

### Retries

With `WithRetry` the requests that only read (`Interrogate`,
`CounterInterrogate` with `asdu.FreezeRead`, `Read`, `TestCommand`,
`ListFiles`) are repeated after a transient failure; commands, file
transfers and `Send` never are. The rules are in
[ERRORS.md](../../ERRORS.md#retries).

### Raw send

```go
func (c *Client) Send(ctx context.Context, a *asdu.ASDU) error
```

Transmits one ASDU and does not wait for an answer. Blocks while the send
window is full. For private types, file deletion and anything
else the request methods leave out.

### Redundancy group

```go
func NewGroup(addrs []string, opts ...Option) (*Group, error)

func (g *Group) Connect(ctx context.Context) error
func (g *Group) Close() error
func (g *Group) Shutdown(ctx context.Context) error
func (g *Group) Active() *Client   // nil when no connection is started
func (g *Group) Clients() []*Client
func (g *Group) Status() GroupStatus // recovery state; callable from any callback
func (g *Group) Switchover(ctx context.Context) error

type GroupStatus struct {
	Active   *Client
	Recovery Recovery // RecoveryNotNeeded, RecoveryTakeover, RecoveryAuthenticating, RecoveryConnecting, RecoveryWaiting, RecoveryStopped
	Paths    []PathStatus
}
type PathStatus struct {
	Client  *Client
	Phase   Phase
	Started bool
}

// On the active connection; ErrNotConnected when there is none:
func (g *Group) Interrogate(ctx context.Context, ca asdu.CommonAddr, qoi asdu.QOI) ([]*asdu.ASDU, error)
func (g *Group) CounterInterrogate(ctx context.Context, ca asdu.CommonAddr, request, freeze uint8) ([]*asdu.ASDU, error)
func (g *Group) Read(ctx context.Context, ca asdu.CommonAddr, ioa asdu.IOA) (*asdu.ASDU, error)
func (g *Group) ClockSync(ctx context.Context, ca asdu.CommonAddr, t time.Time) error
func (g *Group) Command(ctx context.Context, ca asdu.CommonAddr, obj asdu.InformationObject) error
func (g *Group) Deactivate(ctx context.Context, ca asdu.CommonAddr, obj asdu.InformationObject) error
func (g *Group) Parameter(ctx context.Context, ca asdu.CommonAddr, obj asdu.InformationObject) error
func (g *Group) TestCommand(ctx context.Context, ca asdu.CommonAddr) error
func (g *Group) ResetProcess(ctx context.Context, ca asdu.CommonAddr, qualifier uint8) error
func (g *Group) GetFile(ctx context.Context, ca asdu.CommonAddr, ioa asdu.IOA, name uint16) ([]byte, error)
func (g *Group) PutFile(ctx context.Context, ca asdu.CommonAddr, ioa asdu.IOA, name uint16, sections ...[]byte) error
func (g *Group) ListFiles(ctx context.Context, ca asdu.CommonAddr, ioa asdu.IOA) ([]asdu.FileDirectoryEntry, error)
func (g *Group) Send(ctx context.Context, a *asdu.ASDU) error
```

A `Group` is IEC 60870-5-104's alternative to a connection pool: several
connections to one station, exactly one with data transfer started, the
others established in STOPDT and supervised by test frames.

- `Connect` returns when one connection is started; the others, and any
  connection lost later, are (re-)established in the background.
- Data transfer starts on the first connection that becomes established.
  When the active one is lost, another established one is started and
  `WithSwitchHandler` is called.
- A path that returns becomes a standby. `Switchover` moves data transfer to
  the next standby (STOPDT on one, STARTDT on the other) and fails with
  `ErrNotConnected`, leaving the active connection alone, when there is none.
- Options apply to every connection. The group controls `WithAutoStart` and
  always reconnects. `WithStartHandler` is not used by a group; use
  `WithSwitchHandler`.
- A select and its execute must use the same connection: select again after
  a switchover.
- The switch handler is told `nil` at once when no connection can take
  over. `Status` tells recovery in progress (a standby being started, a
  connection in its TLS handshake or being dialed, a backoff delay) from
  none (closed): see [OBSERVABILITY.md](../../OBSERVABILITY.md#connection-state).

## Package `server`

`import "github.com/otfabric/go-iec60870-5/iec104/server"`

The controlled station.

### Server

```go
func New(h Handler, opts ...Option) (*Server, error)

func (s *Server) ListenAndServe(addr string) error
func (s *Server) Serve(ln net.Listener) error
func (s *Server) Close() error
func (s *Server) Shutdown(ctx context.Context) error
func (s *Server) Addr() net.Addr
func (s *Server) Sessions() []*Session
func (s *Server) Broadcast(ctx context.Context, a *asdu.ASDU) (int, error)
func (s *Server) Enqueue(a *asdu.ASDU) error
func (s *Server) Pending(group string) int
func (s *Server) Dropped(group string) uint64
func (s *Server) ClearEvents(group string, timeTagged bool) int

var ErrServerClosed error
```

- `ListenAndServe("")` listens on `:2404`, or `:19998` with `WithTLS`.
- `Serve` and `ListenAndServe` block and return `ErrServerClosed` after `Close`.
  Accept errors other than a closed listener (out of file descriptors, a
  connection aborted before accept, a timeout) are logged and retried after a
  pause that doubles from 5 ms up to 1 s.
- `Broadcast` sends to every session whose data transfer is started and
  returns how many it reached; per-session errors are joined.
- A nil handler rejects everything with "unknown type identification".
- `Enqueue` queues an event for every redundancy group and never blocks; see
  [Redundancy groups and the event queue](#redundancy-groups-and-the-event-queue).

### Options

| Option | Default | Effect |
|--------|---------|--------|
| `WithParams(apci.Params)` | `apci.DefaultParams()` | `k`, `w`, `t1`..`t3` |
| `WithASDUParams(asdu.Params)` | `asdu.IEC104` | ASDU layout and time zone of time tags |
| `WithCommonAddrs(...asdu.CommonAddr)` | all | Stations served; others get "unknown common address" (broadcast always passes) |
| `WithRedundancyGroups(...RedundancyGroup)` | one group `default` for every client | Which clients form a redundancy group, of which one is started at a time; a client no group allows is turned away |
| `WithEventQueue(int)` | 1024 | Events buffered per redundancy group; the oldest is dropped when full |
| `WithDrainTimeout(time.Duration)` | `iec60870.DefaultDrainTimeout` (5s) | Longest `Close`, and `Shutdown` whatever its context, wait for the application's callbacks; past it they return an `*iec60870.ShutdownError` counting those still running (`Abandoned`, `AbandonedTotal`); ≤ 0 is the default, there is no unbounded value |
| `WithMaxSessions(int)` | unlimited | Close connections beyond the limit on accept; connections without a session yet (accept filter, TLS handshake) count from accept; reported in batches as `RejectSessionLimit` |
| `WithMaxPendingConnections(int)` | `DefaultMaxPendingConnections` (64) | Connections accepted but without a session yet (accept filter, group, TLS handshake, certificate policy); counted on accept, before the accept filter; beyond it a connection is closed at once and reported in batches as `RejectAdmissionLimit`; `Close` closes them and does not wait for the filter |
| `WithMaxPendingPerAddress(int)` | one eighth of the smaller of the pending and session bounds, at least 1 (8 of the default 64) | The share of one source among the connections without a session: one IPv4 address, or one IPv6 /64 prefix (its addresses share one budget); beyond it a connection is closed at once and reported in batches as `RejectAddressLimit`, while other sources are admitted; a remote address that is not an IP address has no share |
| `WithAccept(func(net.Addr) bool)` | all | Filter connections by address before any exchange; asked once per connection; panic or `runtime.Goexit` rejects |
| `WithAuthorizer(func(ctx, server.Request) error)` | none | Decision point for every ASDU before the `Handler` (after the IEC 62351-5 roles and `WithCommonAddrs`). nil allows; an error refuses with a negative confirmation, or as `*server.Refusal{Cause, Silent}` selects; a panic refuses that ASDU; a nil returned after the session ended refuses (`iec104.ErrDecisionEnded`). `Request{Session, Seq, ASDU}`, `ASDU` a copy. See [SECURITY.md](../../SECURITY.md#decision-points-sec-r02) |
| `WithObserver(server.Observer{Connection, Request})` | none | Typed facts: `ConnectionEvent` (rejected with a `RejectReason`, opened, closed; keyed by `SessionID`) and `RequestEvent` (the `Outcome` of every ASDU, keyed by `SessionID` and `Seq`), on the goroutine named in [OBSERVABILITY.md](../../OBSERVABILITY.md#security-relevant-facts); a panic changes nothing |
| `WithStateHandler(func(*Session, iec104.State, error))` | none | Session accepted / started / stopped / ended |
| `WithTLS(*tls.Config)` | none | TLS only: `ListenAndServe` listens with it and `Serve` runs the handshake with it on every connection that is not already a `*tls.Conn`; `VerifyConnection` admits by certificate. Only a connection with a client certificate it verified becomes the active connection of a redundancy group; with a `ClientAuth` other than `RequireAndVerifyClientCert` (and no `GetConfigForClient`) a warning is logged once: by `New` with `WithRedundancyGroups`, otherwise by the first `Enqueue` |
| `WithTLSCertPolicy(iec104.TLSCertPolicy)` | none | Opt-in lifecycle policy of the client certificate: Revalidate after the handshake (a refusal rejects with `RejectTLSCertificate`), expiry facts keyed by `Session.ID`, revalidation at the warning, the expiry and every `Interval`; a refusal ends the session with `iec104.ErrTLSCertificateRefused`. A plain connection is refused |
| `WithSecurity(func(group string, aim uint16) (*sec.Endpoint, error))` | none | IEC 62351-5 application-layer security: one endpoint, role `sec.Controlled`, per controlling station (AIM) and redundancy group, made when that station is first heard; an error refuses the AIM. A connection is bound to the association its first security message names once a message on it is authenticated (a Station Association or Session Key Change that completes, or Secure Data under the current keys); until then its key management runs apart and changes nothing of the association, and an association no message authenticated is not kept. Unprotected ASDUs are discarded; requests the endpoint's `Roles` do not permit are refused with `asdu.CauseNotAuthorized` before the handler; without MONITOR DATA no monitor-direction data goes to the association (`Session.Send` fails with `sec.ErrNotPermitted`, `Broadcast` skips it, `Enqueue` drops the event); statistic reports of `sec.Config.Reports` go out with the endpoint's output |
| `WithLogger(iec60870.Logger)` | silent | Logging |
| `WithMetrics(iec104.Metrics)` | none | Metrics callbacks |

### Handler and Mux

```go
type Handler interface{ HandleASDU(s *Session, a *asdu.ASDU) }
type HandlerFunc func(s *Session, a *asdu.ASDU)

type Mux struct{ /* zero value is ready */ }
func NewMux() *Mux
func (m *Mux) Handle(h Handler, types ...asdu.TypeID)
func (m *Mux) HandleFunc(t asdu.TypeID, f func(s *Session, req *asdu.ASDU))
func (m *Mux) HandleASDU(s *Session, a *asdu.ASDU)

var ProcessCommands []asdu.TypeID // types 45..51 and 58..64
```

`Mux` rejects a type without a handler ("unknown type identification") and,
for system commands, process commands and parameters, a cause other than
activation or deactivation ("unknown cause of transmission"; `C_RD_NA_1`
requires "request"). Clock synchronization, reset process, the test
commands and the parameters of measured values (`C_CS_NA_1`, `C_RP_NA_1`,
`C_TS_NA_1`, `C_TS_TA_1`, `P_ME_NA_1`, `P_ME_NB_1`, `P_ME_NC_1`) accept
activation only: a deactivation of them is refused with cause 45 (since
v0.3.0). File transfer and private types reach their handler
with any cause. An ASDU without information objects (VSQ of zero) never
reaches a handler: it is rejected as an unknown type identification.
`Handle(nil, t)` removes a registration.

### File server

```go
type File struct{ Sections [][]byte }
func NewFile(data []byte, sectionSize int) File
func (f File) Len() int

type FileSource interface {
    OpenFile(s *Session, ca asdu.CommonAddr, ioa asdu.IOA, name uint16) (File, bool)
}
type FileSourceFunc func(s *Session, ca asdu.CommonAddr, ioa asdu.IOA, name uint16) (File, bool)

type FileSink interface {
    AcceptFile(s *Session, ca asdu.CommonAddr, ioa asdu.IOA, name uint16, length int) bool
    StoreFile(s *Session, ca asdu.CommonAddr, ioa asdu.IOA, name uint16, file File) error
}

type FileServer struct {
    Sink      FileSink
    Directory func(s *Session, ca asdu.CommonAddr, ioa asdu.IOA) []asdu.FileDirectoryEntry
    OnDone    func(s *Session, ca asdu.CommonAddr, ioa asdu.IOA, name uint16, err error)
    MaxTransfers int // open transfers per session; 0: DefaultMaxTransfers, negative: no bound
}
const DefaultMaxTransfers = 16
func NewFileServer(source FileSource) *FileServer
func (f *FileServer) HandleASDU(s *Session, a *asdu.ASDU)

var FileTypes []asdu.TypeID // F_SC, F_AF, F_FR, F_SR, F_SG, F_LS
var ErrFileNotAcknowledged error
```

`FileServer` is a `Handler` for the file transfer services, the counterpart
of `Client.GetFile`, `PutFile` and `ListFiles`: it serves the files of its
`FileSource`, takes files into its `Sink` and answers directory calls with
`Directory`. Each of the three is optional (`NewFileServer(nil)` for a
station that only takes files); what is not set is refused.

```go
mux.Handle(server.NewFileServer(source), server.FileTypes...)
```

| Controlling station | `FileServer` answers |
|---------------------|----------------------|
| `F_SC_NA_1` select file | `F_FR_NA_1` with the length, or the mirrored call with "unknown information object address" when the source has no such file |
| `F_SC_NA_1` request file | `F_SR_NA_1` for section 1 |
| `F_SC_NA_1` request section | the section in `F_SG_NA_1` segments of up to 236 octets, then `F_LS_NA_1` (last segment) with its checksum |
| `F_AF_NA_1` section acknowledged | `F_SR_NA_1` for the next section, or `F_LS_NA_1` (last section) with the checksum of the file |
| `F_AF_NA_1` file acknowledged | nothing: the transfer is complete |

- `NewFile` splits content into sections; a `FileSource` may also return
  sections of its own. A file has at most 254 sections and 16 MiB − 1.
- A session can transfer several files at once, one per address and
  direction, up to `MaxTransfers` (default `DefaultMaxTransfers`, 16),
  files fetched and delivered together. A selection or a file ready beyond
  it is refused with "unknown information object address" until a
  transfer of that session ends; negative `MaxTransfers` leaves the number
  open, as before v0.6.0. The bound keeps the memory a session holds in
  check: an open delivery keeps what arrived of up to 16 MiB − 1. Selecting
  an address again starts over. Transfers end with their session.
- `OnDone` reports the end of a transfer: `nil` once the file was
  acknowledged, `ErrFileNotAcknowledged` after a negative acknowledgement, a
  deactivation or a new selection. An acknowledgement that arrived before the
  connection closed still ends its transfer and is reported, possibly after
  the session's context has ended.
- **Taking a file**: the station is sent `F_FR_NA_1` and asks `Sink.AcceptFile`.
  It then calls the file and each section (`F_SC_NA_1`), checks the length
  and checksum of every section and of the file, and calls `Sink.StoreFile`
  before it acknowledges the file. A mismatch, or an error from `StoreFile`,
  makes the acknowledgement negative.
- **Directory**: `F_SC_NA_1` with cause "request" is answered with the
  entries `Directory` returns, as `F_DR_TA_1` sequences with cause
  "request"; the last entry is marked `asdu.FileLastOfDirectory`. No entries
  refuse the call.
- A call or delivery out of order is refused with "unknown information
  object address". Deletion is not served: such a call is mirrored with the
  P/N bit set.

### Redundancy groups and the event queue

```go
type RedundancyGroup struct {
	Name  string
	Allow []string // IP addresses or prefixes; empty: any client not claimed by an earlier group
}
```

A redundancy group is the set of connections of one controlling station (or
of several that back each other up). At most one of them receives events at
a time: the one that started data transfer last.

`Server.Enqueue(a)` appends the event to the queue of every group. Per group:

- events are sent in order on the active connection, subject to its `k`
  window;
- an event stays in the queue until the controlling station acknowledges its
  I frame;
- with no started connection, events wait;
- when the active connection stops or is lost, what it had not acknowledged
  becomes pending again and is sent on the next active connection. A
  controlling station can therefore see an event twice across a switchover,
  and does not miss one;
- when a connection starts data transfer while another one of the group is
  active, it takes over. In a group named with `WithRedundancyGroups` the one
  that was active is closed before the STARTDT con goes out, so a group has one
  started connection, and nothing more is sent on the old one; a connection in
  STOPDT stays up. In the `default` group its connections are independent
  sessions: the other one keeps its link and its answers, and only the queue
  moves. When the active one stops, the queue moves to another started one;
- over TLS (`WithTLS`), in every group, only a connection on which the
  `tls.Config` verified a client certificate becomes the active one. Any
  other gets its STARTDT con and takes nothing over: no connection is
  closed and the queue stays where it is. With `WithSecurity` a declared
  group switches on STARTDT before the connection is bound to its
  association, and the events wait until it is; in the `default` group
  only a bound connection takes the queue. With both, both apply;
- a full queue drops its oldest event; `Dropped` counts them.

`Pending(group)` is the number of events queued or awaiting acknowledgement.
`ClearEvents(group, timeTagged)` removes the events not yet sent (with
`timeTagged`, only those whose type carries a time tag: a reset process
command with QRP 2) and returns how many; the events awaiting their
acknowledgement stay. An empty name clears every group.
`Broadcast` and `Session.Send` bypass the queue. `Close` stops the queues and
waits for the goroutine of each to end.

### Session

```go
func (s *Session) Group() string            // redundancy group
func (s *Session) ID() uint64
func (s *Session) RemoteAddr() net.Addr
func (s *Session) LocalAddr() net.Addr
func (s *Session) Conn() net.Conn           // e.g. to read the TLS peer certificate
func (s *Session) Security() *sec.Endpoint  // the controlling station's association; nil without WithSecurity or before a message on the session is authenticated
func (s *Session) Context() context.Context // cancelled when the session ends
func (s *Session) Started() bool
func (s *Session) Err() error
func (s *Session) Close() error

func (s *Session) Send(ctx context.Context, a *asdu.ASDU) error
func (s *Session) Reply(req *asdu.ASDU, cause asdu.Cause, negative bool) error
func (s *Session) Confirm(req *asdu.ASDU) error   // activation/deactivation confirmation
func (s *Session) Negative(req *asdu.ASDU) error  // the same with P/N = 1
func (s *Session) Terminate(req *asdu.ASDU) error // activation termination
func (s *Session) Reject(req *asdu.ASDU, cause asdu.Cause) error // causes 44..47 with P/N = 1
```

`Send` fails with `ErrNotStarted` in STOPDT and blocks while the send window
is full. The reply helpers mirror `req` and send it under the session context.

## Package `asdu`

`import "github.com/otfabric/go-iec60870-5/asdu"`

### ASDU

```go
type ASDU struct {
	Type       TypeID
	Sequence   bool   // SQ: one address, consecutive elements
	Cause      Cause
	Negative   bool   // P/N
	Test       bool   // T
	Originator uint8
	CommonAddr CommonAddr
	Objects    []InformationObject
	Raw        []byte // payload of a type without object model
	RawCount   int    // object count announced for Raw
}

func New(cause Cause, ca CommonAddr, objs ...InformationObject) *ASDU
func Decode(b []byte, p Params) (*ASDU, error)
func (a *ASDU) Encode(p Params) ([]byte, error)
func (a *ASDU) AppendEncode(b []byte, p Params) ([]byte, error)
func (a *ASDU) Reply(cause Cause, negative bool) *ASDU
func (a *ASDU) First() InformationObject
func (a *ASDU) Len() int
func (a *ASDU) String() string

func TypeOf(obj InformationObject) TypeID
```

- `New` takes the type from the first object via `TypeOf`: the variant
  without time tag when `Time` is zero, the CP56Time2a variant otherwise.
- `Decode` copies; the result does not alias the input.
- A failed `AppendEncode` returns the buffer unchanged. Encoding a nil
  `*ASDU` is an error (`ErrInvalidValue`), not a panic.

### Params

```go
type Params struct {
	CauseSize      int            // 1 or 2
	CommonAddrSize int            // 1 or 2
	IOASize        int            // 1, 2 or 3
	MaxSize        int            // 0 means 249
	Location       *time.Location // zone of time tags; nil means UTC
}
var IEC104 = Params{CauseSize: 2, CommonAddrSize: 2, IOASize: 3, MaxSize: 249}

func (p Params) Validate() error
func (p Params) In(loc *time.Location) Params
func (p Params) IsBroadcast(ca CommonAddr) bool
```

### Identifiers

```go
type TypeID uint8      // M_SP_NA_1 … F_SC_NB_1
func (t TypeID) String() string        // "M_ME_NC_1"
func (t TypeID) Description() string   // "Measured value, short floating point"
func (t TypeID) Supported() bool       // has an object model
func (t TypeID) HasTimeTag() bool
func (t TypeID) InControlDirection() bool
func (t TypeID) IsProcessCommand() bool
func (t TypeID) IsFileTransfer() bool
func (t TypeID) IsSecurity() bool      // S_AQ_NA_1 … S_KP_NA_1, S_SD_NA_1 (IEC TS 60870-5-7)
func (t TypeID) IsPrivate() bool

type Cause uint8       // CausePeriodic … CauseUnknownIOA; 14..17 of IEC TS 60870-5-7
func (c Cause) String() string
func (c Cause) IsUnknown() bool        // 44..47

type IOA uint32
type CommonAddr uint16
const Broadcast CommonAddr = 0xFFFF
```

### Information objects

Every object is a struct with an `IOA` field, used by value, implementing
`InformationObject` (`Address() IOA`). Objects that can carry a time tag have
a `Time Timestamp` field.

| Struct | Fields besides `IOA` | Types |
|--------|----------------------|-------|
| `SinglePoint` | `Value bool`, `Quality`, `Time` | 1, 2, 30 |
| `DoublePoint` | `Value DoubleState`, `Quality`, `Time` | 3, 4, 31 |
| `StepPosition` | `Value int8` (-64..63), `Transient bool`, `Quality`, `Time` | 5, 6, 32 |
| `Bitstring32` | `Value uint32`, `Quality`, `Time` | 7, 8, 33 |
| `MeasuredNormalized` | `Value Normalized`, `Quality`, `Time` | 9, 10, 21, 34 |
| `MeasuredScaled` | `Value int16`, `Quality`, `Time` | 11, 12, 35 |
| `MeasuredFloat` | `Value float32`, `Quality`, `Time` | 13, 14, 36 |
| `IntegratedTotal` | `Value int32`, `Sequence uint8`, `Carry`, `Adjusted`, `Invalid bool`, `Time` | 15, 16, 37 |
| `ProtectionEvent` | `State DoubleState`, `Quality`, `Elapsed uint16`, `Time` | 17, 38 |
| `ProtectionStart` | `Events uint8`, `Quality`, `Duration uint16`, `Time` | 18, 39 |
| `ProtectionOutput` | `Circuits uint8`, `Quality`, `Operating uint16`, `Time` | 19, 40 |
| `PackedSinglePoints` | `Status`, `Changed uint16`, `Quality` | 20 |
| `SingleCommand` | `Value bool`, `Qualifier CommandQualifier`, `Select bool`, `Time` | 45, 58 |
| `DoubleCommand` | `Value DoubleState`, `Qualifier`, `Select`, `Time` | 46, 59 |
| `StepCommand` | `Value StepDirection`, `Qualifier`, `Select`, `Time` | 47, 60 |
| `SetpointNormalized` | `Value Normalized`, `Qualifier uint8`, `Select`, `Time` | 48, 61 |
| `SetpointScaled` | `Value int16`, `Qualifier uint8`, `Select`, `Time` | 49, 62 |
| `SetpointFloat` | `Value float32`, `Qualifier uint8`, `Select`, `Time` | 50, 63 |
| `BitstringCommand` | `Value uint32`, `Time` | 51, 64 |
| `EndOfInitialization` | `Cause uint8`, `LocalChange bool` | 70 |
| `Interrogation` | `Qualifier QOI` | 100 |
| `CounterInterrogation` | `Request`, `Freeze uint8` | 101 |
| `Read` | | 102 |
| `ClockSync` | `Time` | 103 |
| `TestCommand` | `Counter uint16`, `Time` | 104, 107 |
| `ResetProcess` | `Qualifier uint8` | 105 |
| `DelayAcquisition` | `Delay uint16` | 106 |
| `ParameterNormalized` | `Value Normalized`, `Qualifier uint8` | 110 |
| `ParameterScaled` | `Value int16`, `Qualifier uint8` | 111 |
| `ParameterFloat` | `Value float32`, `Qualifier uint8` | 112 |
| `ParameterActivation` | `Qualifier uint8` | 113 |
| `FileReady` | `Name uint16`, `Length uint32`, `Qualifier uint8` | 120 |
| `SectionReady` | `Name uint16`, `Section uint8`, `Length uint32`, `Qualifier uint8` | 121 |
| `FileCall` | `Name uint16`, `Section uint8`, `Qualifier uint8` | 122 |
| `FileLastSegment` | `Name uint16`, `Section uint8`, `Qualifier uint8`, `Checksum uint8` | 123 |
| `FileAck` | `Name uint16`, `Section uint8`, `Qualifier uint8` | 124 |
| `FileSegment` | `Name uint16`, `Section uint8`, `Data []byte` | 125 |
| `FileDirectoryEntry` | `Name uint16`, `Length uint32`, `Status uint8`, `Time` | 126 |
| `FileQueryLog` | `Name uint16`, `Start`, `Stop Timestamp` | 127 |

The set is closed: the interface has unexported methods. Consume objects
with a type switch.

File transfer notes: an `F_SG_NA_1` ASDU carries exactly one `FileSegment`
of up to `MaxSegmentLength` (236) octets; a directory (`F_DR_TA_1`) is sent
with `ASDU.Sequence` set; lengths are 24 bit (`MaxFileLength`). The
qualifier constants are `FileSelect`…`SectionDeactivate` (SCQ),
`LastFile…`/`LastSection…` (LSQ), `AckFile…`/`AckSection…` (AFQ),
`FileNegative` (FRQ/SRQ) and `FileLastOfDirectory`, `FileIsDirectory`,
`FileActive` (SOF).

### Information elements

```go
type Quality uint8
const (
	QualityGood           Quality = 0
	QualityOverflow       Quality = 0x01 // OV
	QualityElapsedInvalid Quality = 0x08 // EI (protection events)
	QualityBlocked        Quality = 0x10 // BL
	QualitySubstituted    Quality = 0x20 // SB
	QualityNotTopical     Quality = 0x40 // NT
	QualityInvalid        Quality = 0x80 // IV
)
func (q Quality) Good() bool
func (q Quality) Has(f Quality) bool
func (q Quality) String() string // "NT|IV", "good"

type DoubleState uint8   // DoubleIntermediate, DoubleOff, DoubleOn, DoubleIndeterminate
type StepDirection uint8 // StepLower, StepHigher
type CommandQualifier uint8 // QualifierNone, QualifierShortPulse, QualifierLongPulse, QualifierPersistent

type Normalized int16
func (n Normalized) Float64() float64        // [-1, 1)
func NormalizedFromFloat(f float64) Normalized // clamps

type QOI uint8           // QOIStation, QOIGroup1 … QOIGroup16
func QOIGroup(n int) QOI        // n in 1..16; 0 ("not used") otherwise
func (q QOI) Cause() Cause

type Timestamp struct {
	time.Time
	Invalid     bool // IV
	Substituted bool // GEN
	SummerTime  bool // SU (CP56Time2a)
	NoWeekday   bool // CP56Time2a day of week 0 (unused); kept on encode
}
func At(t time.Time) Timestamp
func Now() Timestamp
```

Constant groups: `CounterGroup1`…`CounterGeneral` and `FreezeRead`…
`FreezeResetOnly` (QCC), `InitLocalPowerOn`… (COI), `ResetProcessGeneral`,
`ResetPendingEvents` (QRP), `ParameterThreshold`… (QPM),
`ActivateLoadedParameters`… (QPA), `StartGeneral`… (SPE), `OutputGeneral`…
(OCI), `TestPattern` (FBP).

Time tag rules:

- Times are converted to and from `Params.Location` (UTC by default).
- CP56Time2a years are two digits: 70..99 → 1970..1999, 0..69 → 2000..2069.
  A time outside 1970..2069 (in `Params.Location`) is sent flagged invalid.
- CP24Time2a carries minute, second and millisecond only; it decodes onto
  0001-01-01 00:mm:ss and the receiver supplies hour and date.
- A zero `Time` under a CP56Time2a type is sent flagged invalid; a received
  time that is not a real date decodes to the zero time flagged invalid.

## Package `sec`

`import "github.com/otfabric/go-iec60870-5/sec"`

The A-Profile of IEC 62351-5:2023 as IEC TS 60870-5-7:2025 applies it to
IEC 60870-5-104 and -101. Applications make an `Endpoint` and hand it to
`client.WithSecurity` or `server.WithSecurity`; the codec is exported for
tools and tests. See [SECURITY.md](../../SECURITY.md#application-layer-security-iec-62351-5).

### Endpoint

```go
type Config struct {
	Role                 Role          // Controlling (client) or Controlled (server)
	AssociationID        uint16        // our half: the AIM of a controlling station, the AIS of a controlled one
	Identity             *Identity     // certificate and private key; nil: a kept association only
	Trust                Trust         // which remote stations may associate
	IgnoreValidity       bool          // accept certificates outside their validity period
	Serial               bool          // serial link (IEC 101): 8-octet MACs; default TCP/IP, 16-octet (TS 9.3, 9.5)
	MAC                  uint8         // MAL a controlling station selects; default HMACSHA256.Code (Serial: HMACSHA256Serial.Code)
	DataProtection       uint8         // DPA a controlling station selects: a MAC code or AES256GCM; default MAC
	AcceptMAC            []uint8       // what a controlled station accepts; empty: the MACs of the link (4, 8 or 3, 7)
	AcceptDataProtection []uint8       // empty: the MACs of the link and AES256GCM
	Settings             Settings      // timers and key limits
	Store                KeyStore      // nil: a MemoryStore
	Params               asdu.Params   // zero: asdu.IEC104
	CommonAddr           asdu.CommonAddr // DUI of the key management messages
	Originator           uint8
	Roles                []AccessRole  // controlled: roles of the controlling station; nil: no access control
	Reports              map[Stat]StatisticReport // controlled: statistics reported in M_IT_TB_1 (TS 5.4.2.3, 9.7)
	OnEvent              func(Event)   // security events; must not block
	Rand                 io.Reader     // nil: crypto/rand; a configured one is read off the lock into a pool, fails closed (ErrRandomSource); only for the connection that carries the association: an unauthenticated one uses crypto/rand
}

type Settings struct {
	ReplyTimeout     time.Duration // controlling: wait per answer, default 2s
	MaxReplyTimeouts int           // controlling: attempts before a procedure fails, default 3
	RequestTimeout   time.Duration // controlled: wait for the next request, default 6s
	KeyLifetime      time.Duration // default 24 h controlling, 48 h controlled (TS Table 9)
	KeyUses          uint32        // default 65535 controlling, 131070 controlled
	SaveTimeout      time.Duration // wait for KeyStore.Save, default 1s; past it the save is abandoned and the keys fenced
	RandTimeout      time.Duration // wait for a configured Rand, default 1s; a later read is discarded
}

const DefaultReplyTimeout, DefaultMaxReplyTimeouts, DefaultRequestTimeout, DefaultKeyLifetime, DefaultKeyUses // the controlling station's
const DefaultSaveTimeout, DefaultRandTimeout

func New(cfg Config) (*Endpoint, error)            // loads cfg.Store

func (e *Endpoint) Role() Role
func (e *Endpoint) Status() Status                 // state, algorithms, remote certificate, last error, store and random-source accounting; no keys
func (e *Endpoint) Ready() bool                    // application data can be protected now
func (e *Endpoint) Err() error                     // why the last procedure failed
func (e *Endpoint) Statistics() Statistics         // the counters of IEC 62351-5
func (e *Endpoint) Changed() <-chan struct{}       // closed at the next change worth waiting for
func (e *Endpoint) Reassociate() error             // controlling: Station Association at the next Tick
func (e *Endpoint) Renew() error                   // controlling: Session Key Change at the next Tick
func (e *Endpoint) Permits(t asdu.TypeID) bool     // the roles allow a request of type t
func (e *Endpoint) PermitsASDU(a *asdu.ASDU) bool  // ... of request a (file deletion needs FILEMNGT)
func (e *Endpoint) Refused(t asdu.TypeID)          // count a refusal

// Driving it, for callers other than client and server. Each returns the
// ASDUs to send, in order, on the connection that carries the association.
func (e *Endpoint) Up(now time.Time) [][]byte
func (e *Endpoint) Down()
func (e *Endpoint) Attach(owner any, now time.Time) [][]byte // Up for one connection of a group
func (e *Endpoint) Detach(owner any)
func (e *Endpoint) Owns(owner any) bool
func (e *Endpoint) Receive(now time.Time, raw []byte) (data []byte, out [][]byte, err error)
func (e *Endpoint) Protect(now time.Time, data []byte) ([][]byte, error) // ErrNotReady: wait for Changed; ErrNotPermitted: no MONITOR DATA
func (e *Endpoint) Deadline() time.Time            // when to call Tick; zero: no timer
func (e *Endpoint) Tick(now time.Time) [][]byte
```

### Identities, trust and keys

```go
type Identity struct {
	Certificate *x509.Certificate
	Key         crypto.PrivateKey // *ecdsa.PrivateKey (P-256) or *ecdh.PrivateKey (X25519)
}
func LoadIdentity(certFile, keyFile string) (*Identity, error) // PEM; PKCS #8, or SEC 1 for P-256
func ParseIdentity(certPEM, keyPEM []byte) (*Identity, error)
func NewIdentity(o IdentityOptions) (*Identity, error)         // for provisioning and tests
func (id *Identity) PEM() (certPEM, keyPEM []byte, err error)
func (id *Identity) Pin() Trust                                // accept exactly this self-signed identity
func ParseCertificates(data []byte) ([]*x509.Certificate, error)
func Fingerprint(c *x509.Certificate) [32]byte                 // SHA-256 of the DER

type IdentityOptions struct {
	Curve               Curve     // P256 (default) or X25519 (needs an Issuer)
	Subject             pkix.Name
	NotBefore, NotAfter time.Time // default now-1min .. +1 year
	Issuer              *Identity // a P-256 Central Authority; nil: self-signed
	CA                  bool
}

type Trust struct {
	Fingerprints [][32]byte          // self-signed certificates
	PublicKeys   [][]byte            // self-signed certificates' public keys
	Authorities  []*x509.Certificate // Central Authorities
	Subjects     [][]byte            // with Authorities: only these subjects (DER)
}

type KeyStore interface {
	Load() (s State, ok bool, err error)
	Save(State) error // off the Endpoint's lock, one at a time, waited for at most Settings.SaveTimeout
}
type FencedKeyStore interface { // optional: a conditional write
	KeyStore
	SaveNewer(State) error // only if State.Generation is greater than the stored one, else ErrStaleState
}
type MemoryStore struct{ /* zero value ready; not a FencedKeyStore */ }
type FileStore struct{ Path string } // JSON, mode 0600, written through a rename
type State struct{ /* association IDs, algorithms, update keys, remote certificate, last session keys, Generation */ }
var ErrKeyStoreUncertain error // a key change discarded while a save's outcome is not known
var ErrStaleState error        // what SaveNewer returns for a write that is not newer
var ErrRandomSource error      // a message discarded, or a procedure failed, without random data from Config.Rand
```

### Algorithms, roles, statistics

```go
var HMACSHA256, HMACSHA256Serial MACAlgorithm          // MAL 4 (16 octets), 3 (8 octets)
var HMACSHA3_256, HMACSHA3_256Serial MACAlgorithm      // MAL 8, 7
const AES256GCM uint8 = 11                             // DPA
const KeyWrapAES256 uint8 = 2                          // KWA
func MACByCode(code uint8) (MACAlgorithm, bool)
func DataProtectionByCode(code uint8) (DataProtection, bool)
type Curve uint8                                       // P256, X25519
func ParseCurve(s string) (Curve, error)

type AccessRole struct{ ID int; Name string; Perms Permission }
var RoleViewer, RoleOperator, RoleEngineer, RoleInstaller, RoleSecAdmin, RoleSecAudit, RoleRBACMaint AccessRole
var Roles []AccessRole
func RequiredPermission(t asdu.TypeID) Permission
func RequiredPermissionOf(a *asdu.ASDU) Permission     // F_SC_NA_1 delete file: PermFileManagement
func Authorized(roles []AccessRole, t asdu.TypeID) bool
func AuthorizedASDU(roles []AccessRole, a *asdu.ASDU) bool
func IsMonitorData(t asdu.TypeID) bool                 // types 1..44: need MONITOR DATA to be received

type Stat uint8                    // StatSuccessfulAssociations … StatDiscardedMessages, NumStats
func (s Stat) Event() (mnemonic string, sev Severity, ok bool)
func (s Stat) DefaultThreshold() uint32 // TS Table 10
type Statistics [NumStats]uint32   // 0 .. StatMax (2^31-1), then 0
type StatisticReport struct {
	IOA       asdu.IOA // where the integrated total is reported
	Threshold uint32   // growth since the last report; 0: DefaultThreshold
}
type Event struct {
	Stat     Stat      // NumStats for KEY_STORE_ERR, KEY_STORE_UNCERTAIN, KEY_STORE_RECONCILED and RANDOM_SOURCE_ERR
	Mnemonic string    // e.g. "KEY_AUTN_ERR"
	Severity Severity  // Notice, Warning, Alarm
	Count    uint32
	Err      error
}
```

### Codec

```go
type Direction uint8 // Control, Monitor
type Header struct {
	Type               asdu.TypeID
	Cause              asdu.Cause
	Negative, Test     bool
	Originator         uint8
	CommonAddr         asdu.CommonAddr
}
type Message interface{ Type() asdu.TypeID }
// AssociationRequest, AssociationResponse, UpdateKeyChangeRequest,
// UpdateKeyChangeResponse, SessionInitiationRequest, SessionRequest,
// SessionResponse, SessionKeyChangeRequest, SessionKeyChangeResponse,
// SecureData
func Encode(h Header, p asdu.Params, m Message) ([]byte, error)
func Decode(b []byte, p asdu.Params, d Direction) (Header, Message, error) // whole messages, without ASC
func PermittedCause(t asdu.TypeID, d Direction) (asdu.Cause, bool)
func Segment(msg []byte, p asdu.Params, max int, seq uint8) (segs [][]byte, next uint8, err error)
type ASC struct{ FIN, FIR bool; Seq uint8 }
func ParseASC(b byte) ASC
func AssociationOf(raw []byte, p asdu.Params) (aim uint16, ok bool) // the AIM of a first segment
```

Errors, all wrapped with detail: `ErrMessage`, `ErrNotReady`,
`ErrUnsecured`, `ErrAuthentication`, `ErrReplay`, `ErrUnexpected`,
`ErrCertificate`, `ErrAlgorithm`, `ErrProcedure`, `ErrConfig`,
`ErrNotPermitted`. Their meaning: [ERRORS.md](../../ERRORS.md#application-layer-security-errors).

## Package `apci`

`import "github.com/otfabric/go-iec60870-5/iec104/apci"`

Framing and parameters. Applications normally need only `Params`.

```go
type Params struct {
	K, W           int
	T0, T1, T2, T3 time.Duration
}
func DefaultParams() Params            // 12, 8, 30s, 15s, 10s, 20s
func (p Params) WithDefaults() Params  // fills zero K, W, T0, T1, T2
func (p Params) Validate() error       // 1 ≤ K ≤ 32767, 1 ≤ W ≤ 32767 (independent of K), T2 < T1, timers positive, T3 ≥ 0

const DefaultPort, DefaultTLSPort = 2404, 19998
```

```go
type Format uint8 // FormatI, FormatS, FormatU
type UFunction uint8 // StartDTAct, StartDTCon, StopDTAct, StopDTCon, TestFRAct, TestFRCon
func (fn UFunction) Valid() bool
func (fn UFunction) IsAct() bool
func (fn UFunction) Confirmation() UFunction

type Frame struct {
	Format   Format
	SendSeq  uint16    // I
	RecvSeq  uint16    // I, S
	Function UFunction // U
	ASDU     []byte    // I
}
func NewI(sendSeq, recvSeq uint16, asdu []byte) Frame
func NewS(recvSeq uint16) Frame
func NewU(fn UFunction) Frame
func Parse(b []byte) (Frame, error)       // one whole APDU; ASDU aliases b; an I frame without ASDU is ErrInvalidLength
func ReadFrame(r io.Reader) (Frame, error) // reads exactly one APDU
func (f Frame) MarshalBinary() ([]byte, error)
func (f Frame) AppendBinary(b []byte) ([]byte, error)
func (f Frame) Len() int
func (f Frame) String() string // "I N(S)=2 N(R)=300 len=10"

const StartByte, MaxAPDULength, MaxASDULength, MaxFrameLength = 0x68, 253, 249, 255
const SeqModulus = 1 << 15
func SeqNext(n uint16) uint16
func SeqDiff(a, b uint16) int
func SeqAcks(nr, ack, next uint16) (n int, ok bool)
```

Errors: `ErrInvalidStart`, `ErrInvalidLength`, `ErrInvalidControl`,
`ErrASDUTooLong`, `ErrInvalidParams`.

## Concurrency

- Every method of `Client`, `Server`, `Session`, `Mux` and `sec.Endpoint`
  is safe for concurrent use. `sec.Config.OnEvent` runs on the goroutine
  that drove the endpoint (a connection's protocol loop), without locks
  held, and must not block. The callbacks of a `tls.Config` given to
  `WithTLS` run during the handshake: on the goroutine of `Connect` or of
  the reconnect loop (client), and on the goroutine that accepted the
  connection (server, within t0).
- A client `Handler` runs on one goroutine per connection; a server
  `Handler` on one goroutine per session. ASDUs arrive in wire order.
- A server handler may call any method of the library, `Session.Close` and
  `Server.Close` included. For one session the `Handler` and the state
  handler run on the same goroutine, in protocol order.
- A client `Handler` and state handler may call `Send`, `State`, `StartDT`,
  `StopDT`, `Connect` and `Close`. The request methods (`Command`,
  `Interrogate`, `Read`, `GetFile`, …) fail there at once with
  `iec104.ErrInHandler`: their answers could wait behind what is queued for
  the callback. Use another goroutine.
- State notifications are delivered one at a time and in order, on either
  side. A closed client reports "disconnected" once, as the last thing.
  `Connect`, `StartDT`, `StopDT` and `Group.Switchover` return after their
  own notification has been delivered, but wait for a state or switch
  handler that another goroutine is calling only until their context ends;
  the notification then follows that call.
- A client `Handler` that blocks delays the ASDUs that follow on the same
  connection, not the answers other goroutines are waiting for in request
  methods: the client matches answers first and queues up to 256 ASDUs for
  the `Handler`. Past that it stops taking ASDUs from the connection, and
  the protocol's window stops the station. The `Handler` runs behind the
  state handler: "started" and "stopped" may be reported, and `StartDT`
  and `StopDT` return, before it has been given the ASDUs received before
  the change; "disconnected" follows its last call. A server `Handler` that blocks delays what follows on its session.
  Neither delays acknowledgements or test frames: the protocol machine
  keeps running.
- `sec.Config.OnEvent` runs on the protocol goroutine of the connection
  and stops it while it runs. `Close` called from it (`Session`, `Server`,
  `Client`, `Group`) returns at once; the connection ends when it returns.
- `Metrics` and the logger run on a goroutine of their own, never on the
  protocol goroutine: each client and server queues their calls, up to
  1024, and drops and counts what finds the queue full
  (`DroppedObservations`). One that blocks delays only the calls after it;
  `Close` does not wait for it, and `Close` called from it waits for the
  station.
- `Close` (`Client`, `Group`, `Session`, `Server`) returns when the last
  callback has returned and none follows; concurrent callers all wait for
  that. `Client.Close` first gives the `Handler` what the connection had
  already received and acknowledged. Called from inside a callback, `Close`
  cannot wait for it: it returns at once, the `Handler` is not called again,
  and the close completes when the callback returns.
- `Shutdown(ctx)` (`Client`, `Group`, `Server`) bounds that wait by `ctx`:
  when it ends first, it returns an `*iec60870.ShutdownError` whose
  `Running` counts the callbacks above still running (the logger is not
  counted), logged at Warn; the close goes on as `Close` would and
  completes on the goroutine of the callback that returns last.
- A start handler (`WithStartHandler`) runs on a goroutine of its own and may
  call any method. One call runs at a time: a call for a newer connection
  waits for it, replaces an older waiting call, and does not run if its
  connection ended meanwhile; such calls are logged at Warn and counted by
  `Client.StartHandlerSkipped`. A switch handler (`WithSwitchHandler`) is called one call at a
  time, in order, and may call the group, `Switchover` and `Close` included.
- A client `Handler`, state handler, start handler, switch handler,
  `Dialer`, callback of the
  `tls.Config` of `WithTLS` (`GetClientCertificate`,
  `VerifyPeerCertificate`, `VerifyConnection`) or `sec.Config.OnEvent` of
  the `WithSecurity` endpoint that does not return normally is logged
  with its stack and closes its client (the switch handler: its group):
  the state handler is told "disconnected"
  with an error that wraps `iec104.ErrClosed` and names the callback, and
  the process goes on. `Connect`, the reconnect loop or the request that
  called it fails with `iec104.ErrClosed`.
- A logger call that does not return normally, of a client or a server,
  loses its entry and is written once more through `Errorf` as `logger
  did not return normally`; the client, the server and the session go on.
- A `Metrics`, `RequestMetrics` or `HandlerMetrics` hook or an `Observer`
  function that panics is logged with its stack and changes nothing. An
  `Observer` function that ends its goroutine (`runtime.Goexit`) closes its
  connection with `iec104.ErrCallbackExited`, or rejects it; a `Metrics`
  hook that does is logged and counted by `DroppedObservations`, and the
  connection goes on.
- A server `Handler`, state handler, `WithAccept` filter,
  `WithSecurity` endpoint factory, `sec.Config.OnEvent` of a session's
  endpoint, or callback of the `tls.Config` of `WithTLS` or of a TLS
  listener given to `Serve` (`GetCertificate`, `GetConfigForClient`,
  `VerifyPeerCertificate`, `VerifyConnection`) that does not return
  normally is logged with its stack and closes its session (the filter
  and the `tls.Config` callbacks: reject the connection, logged as
  `connection rejected`); the other sessions go on. After a `Handler` that
  did not return normally no further ASDUs of that session reach the
  `Handler`.
- `asdu.ASDU` values passed to handlers are owned by the receiver; values
  passed to `Send` are not retained.
