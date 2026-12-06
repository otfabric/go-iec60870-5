# Observability: otfabric/go-iec60870-5

Logging and metrics for the client and the server. Both are off by default
and cost nothing when off. The sections up to [Connection state](#connection-state)
describe the IEC 60870-5-104 packages; the stations of IEC 101, 102 and 103
are in [Serial companion standards](#serial-companion-standards).

## Contents

- [Logging](#logging)
- [Metrics](#metrics)
- [Connection state](#connection-state)
- [Serial companion standards](#serial-companion-standards)

## Logging

Silent by default. `client.WithLogger` and `server.WithLogger` accept an
`iec60870.Logger`:

```go
type Logger interface {
	Debugf(format string, args ...any)
	Infof(format string, args ...any)
	Warnf(format string, args ...any)
	Errorf(format string, args ...any)
}
```

The logger is application code and every call of it is guarded, in every
package of the module: a call that does not return normally (of `Logger`,
`FieldLogger`, `ContextLogger` or `DebugEnabled`) loses its entry, and the
failure is written once more through `Errorf` at error level as `logger
did not return normally`, with the fields `method`, `value` and `stack`.
When `Errorf` does not return normally either, the failure is dropped. The
station that logged goes on. A `FieldLogger` whose `With` does not return
normally is used through its formatted methods; a `DebugEnabled` that does
not return normally counts as false.

### Structured logging

The library writes every entry as a constant message plus key-value fields.
When the logger also implements `iec60870.FieldLogger` the fields are passed on
as such; otherwise they are appended to the message as `key=value`.

```go
type FieldLogger interface {
	Logger
	With(keysAndValues ...any) FieldLogger
	DebugKV(msg string, keysAndValues ...any)
	InfoKV(msg string, keysAndValues ...any)
	WarnKV(msg string, keysAndValues ...any)
	ErrorKV(msg string, keysAndValues ...any)
}
```

`iec60870.NewSlogLogger(handler)` wraps a `log/slog` handler and implements
`FieldLogger`, so `slog` users get structured output without doing anything:

```go
logger := iec60870.NewSlogLogger(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{
	Level: slog.LevelDebug,
}))
c, err := client.Dial(ctx, "10.0.0.5:2404", client.WithLogger(logger))
```

```json
{"level":"INFO","msg":"connection state","component":"iec104.client","remote":"10.0.0.5:2404","state":"started"}
{"level":"DEBUG","msg":"frame sent","component":"iec104.client","remote":"10.0.0.5:2404","format":"I","ns":0,"nr":0,"len":10}
{"level":"DEBUG","msg":"request","component":"iec104.client","remote":"10.0.0.5:2404","type":"C_IC_NA_1","ca":1,"duration":"3.1ms"}
```

To add your own fields to everything the library logs, use
`NewSlogFieldLogger` and `With`:

```go
logger := iec60870.NewSlogFieldLogger(handler).With("site", "north", "station", 7)
srv, err := server.New(mux, server.WithLogger(logger))
```

A printf-style logger (`iec60870.NewStdLogger`, or your own four methods)
receives the same entries as one line each:

```text
INFO  iec104 client remote=10.0.0.5:2404: connection state state=started
DEBUG iec104 client remote=10.0.0.5:2404: frame sent format=I ns=0 nr=0 len=10
```

### Context

When the logger implements `iec60870.ContextLogger`, entries that belong to a
request (`request`, `request failed, retrying`) are logged with the context
the request method was called with, so a handler can add trace and span
identifiers. `NewSlogLogger` implements it through
`slog.Logger.DebugContext` and friends.

### Entries

| Level | Message | Fields |
|-------|---------|--------|
| Info | `connection state` (client) | `state`, `error` when there is a reason |
| Info | `listening`, `session connected`, `session disconnected`, `session closed` (server) | `address`; `session`, `remote`, `error` |
| Debug | `frame sent`, `frame received` | `format` (`I`, `S`, `U`), and `ns`, `nr`, `len` or `function` |
| Debug | `request` (client) | `type`, `ca`, `duration`, `error` on failure |
| Debug | `connection closed`, `connection terminated` | `error` |
| Warn | `request failed, retrying` (client) | `type`, `ca`, `attempt`, `retry_in`, `error` |
| Warn | `reconnect failed` (client) | `retry_in`, `error` |
| Warn | `connection terminated` (`t1` or a protocol violation) | `error` |
| Warn | `dropping undecodable ASDU` | `error` |
| Warn | `connection rejected` (server; `reason` is `not accepted`, `accept filter did not return normally`, or `tls.Config callback did not return normally`) | `remote`, `reason` |
| Warn | `accept failed` (server; Serve retries after `retry_in`) | `retry_in`, `error` |
| Warn | `connections rejected` (server; `reason` is `admission limit reached`, `WithMaxPendingConnections`, `address admission limit reached`, `WithMaxPendingPerAddress`, or `session limit reached`, `WithMaxSessions`; one entry per batch of connections closed as they were accepted) | `reason`, `count`, `limit` |
| Warn | `event queue full, dropping the oldest events` (server; once per overflow) | `group`, `size` |
| Warn | `file transfer refused: the session has the most transfers open` (server, `FileServer.MaxTransfers`) | `open`, `max` |
| Info | `redundancy group switched over` (server) | `group`, `session`, `previous` |
| Debug | `session not made the active connection: no verified TLS client certificate` (server; its STARTDT took nothing over) | `group`, `session` |
| Debug | `event queue not handed to a session that is not bound to its association` (server, `WithSecurity`, `default` group) | `group`, `session` |
| Warn | `redundancy groups switch only to connections with a verified TLS client certificate` (server, once per server, when `WithTLS` has a `ClientAuth` other than `RequireAndVerifyClientCert` and no `GetConfigForClient`: at construction with `WithRedundancyGroups`, otherwise at the first `Server.Enqueue`) | `client_auth` |
| Debug | `ignoring unsolicited confirmation`, `ignoring U frame from controlled station` | `function` |
| Error | `handler panic` (server; the session is closed) | `asdu`, `panic`, `stack` |
| Error | `logger did not return normally` (written through `Errorf`; the entry is lost) | `method`, `value`, `stack` |
| Error | `callback did not return normally` (client: `Handler`, `state handler`, `start handler`, `switch handler`, `Dialer`, `tls.Config callback`; the client is closed. Server: `state handler`, `security endpoint factory`, which close the session, and `accept filter` and `tls.Config callback`, which reject the connection. Observations that change nothing: the `Metrics` hooks (`Metrics.OnConnect` and the other methods), `RequestMetrics.OnRequest`, `OnRequestDone`, `OnRetry`, `HandlerMetrics.OnHandled`, `Observer.Connection`, `Observer.Request`, the `OnRequest` of the serial servers, and `sec.Config.OnEvent` (logged to `sec.Config.Logger`). `authorizer`: the request is refused) | `callback`, `value`, `stack` |
| Info | `metrics configured` (client and server, once at construction) | `request_metrics` (client) or `handler_metrics` (server): whether the optional interface was found |
| Info | `request refused by the authorizer` (server) | `asdu`, `error` |
| Warn | `request refused: the authorizer did not return normally` (server) | `asdu` |
| Warn | `request refused: type not allowed` (client, `WithAllowedTypes`) | `type` |
| Warn | `connection rejected` with `reason` `callback ended its goroutine` (server: the accept filter or a `tls.Config` callback called `runtime.Goexit`) | `remote`, `reason` |
| Warn | `TLS certificate expiring`, `TLS certificate expired` (`WithTLSCertPolicy`, client and server) | `not_after` |
| Warn | `TLS certificate refused` (`WithTLSCertPolicy`: Revalidate refused, panicked, or the connection is not TLS) | `check`, `error` |
| Warn | `shutdown stopped waiting for callbacks` (`Shutdown` of a client, group or server whose context ended before the callbacks returned) | `running`, `error` |

Every entry carries `component` (`iec104.client` or `iec104.server`). Client
entries carry `remote`; entries of a server session carry `session`,
`remote` and `group`.

Messages are constants: match on `msg` and the fields, not on formatted
text. The logger is never called on the protocol path: each client,
server and link station queues its entries, up to 1024, and one goroutine
per logger writes them in order. An entry that finds the queue full is
dropped and counted (`DroppedObservations()` of a client, server or group,
`DroppedLogEntries()` of a link station). A logger that blocks delays only
the entries after it, and `Close` does not wait for it; entries queued
before `Close` returned may be written after it, and
`FlushObservations(ctx)` (`FlushLogEntries(ctx)` of a link station)
waits for them within a context.

Security entries have a queue and a goroutine of their own, of 256
entries, counted apart (`DroppedSecurityLogEntries()` of a client, server
or group): the IEC 104 server's refusals by the authorizer
(`request refused by the authorizer`, `request refused: the authorizer
did not return normally`) and by the roles (`request not permitted by the
roles of the controlling station`), its connection rejections
(`connections rejected`, `connection rejected`), the TLS certificate
policy's `TLS certificate refused`, `TLS certificate expiring` and
`TLS certificate expired` (client and server), `security discarded an
ASDU`, `dropping ASDU: the association is carried by another connection`,
the association entries of the server (`no association for the
controlling station`, `session bound to the association of the
controlling station`, `security endpoint factory returned after every
connection stopped waiting: discarded`), its redundancy entries about
verified certificates and associations, the client's `request refused:
type not allowed`, the refusals of the IEC 101, 102 and 103 servers'
authorizers, and the report of a security callback that did not return
normally (the IEC 104 server's security endpoint factory; on
`sec.Config.Logger`, `OnEvent`, `KeyStore.Save` and `Rand`). A flood of ordinary entries, such as per-frame debug entries
that a peer's traffic drives, never takes their room, and a logger call
for an ordinary entry that blocks does not hold them. So the logger may be
called on two goroutines at once, in order per kind. Why 256: see
ARCHITECTURE.md. `DebugEnabled` is asked
when the station is made and after each entry. Per-frame debug entries are
not built at all when the logger is not enabled for debug.

Other adapters: `iec60870.NewStdLogger(logger)` for the standard `log` package
and `iec60870.NopLogger()`.

## Metrics

`client.WithMetrics` and `server.WithMetrics` accept an `iec104.Metrics`:

```go
type Metrics interface {
	OnConnect(remote net.Addr)
	OnDisconnect(remote net.Addr, err error)
	OnFrameSent(remote net.Addr, f apci.Frame, size int)
	OnFrameReceived(remote net.Addr, f apci.Frame, size int)
	OnDecodeError(remote net.Addr, err error)
}
```

| Callback | When | Useful for |
|----------|------|------------|
| `OnConnect` | A transport connection is established (client: each successful dial; server: each accepted session) | Connection counts, reconnect rate |
| `OnDisconnect` | A connection ends; `err` is nil when the local application closed it | Classifying losses with `errors.Is` (`ErrTimeout`, `ErrProtocol`, `ErrConnectionLost`) |
| `OnFrameSent` / `OnFrameReceived` | Every APDU; `f.Format` distinguishes I, S and U, `f.Function` the U function | Throughput, TESTFR activity, bytes on the wire |
| `OnDecodeError` | A received ASDU did not decode and was dropped | Detecting a peer with a different ASDU layout |

### Request and handler metrics

Two optional extensions, detected on the same value:

```go
// Client: every request method call.
type RequestMetrics interface {
	OnRequest(remote net.Addr, t asdu.TypeID, ca asdu.CommonAddr)
	OnRequestDone(remote net.Addr, t asdu.TypeID, ca asdu.CommonAddr, duration time.Duration, err error)
	OnRetry(remote net.Addr, t asdu.TypeID, ca asdu.CommonAddr, attempt int, err error)
}

// Server: every ASDU passed to the Handler.
type HandlerMetrics interface {
	OnHandled(remote net.Addr, t asdu.TypeID, cause asdu.Cause, duration time.Duration)
}
```

| Callback | When | Useful for |
|----------|------|------------|
| `OnRequest` | Once, before a request method sends | In-flight gauge, request rate by type |
| `OnRequestDone` | Once, with the final outcome; the duration includes retries and their delays | Latency histograms; error rate split by `*NegativeError`, `context.DeadlineExceeded`, connection errors |
| `OnRetry` | For each attempt that failed and will be repeated | Retry rate: a rising value points at a slow station or a flapping link |
| `OnHandled` | After the server's handler returned or panicked | Handler latency by type identification |

Request metrics are request-level, like the log: one `OnRequest` and one
`OnRequestDone` per call, whatever happened in between.

Embed `iec104.NopMetrics` to implement only what you need:

```go
type metrics struct {
	iec104.NopMetrics
	iFrames  atomic.Int64
	requests *prometheus.HistogramVec
}

func (m *metrics) OnFrameReceived(_ net.Addr, f apci.Frame, _ int) {
	if f.Format == apci.FormatI {
		m.iFrames.Add(1)
	}
}

func (m *metrics) OnRequest(net.Addr, asdu.TypeID, asdu.CommonAddr)             {}
func (m *metrics) OnRetry(net.Addr, asdu.TypeID, asdu.CommonAddr, int, error)   {}
func (m *metrics) OnRequestDone(_ net.Addr, t asdu.TypeID, _ asdu.CommonAddr, d time.Duration, err error) {
	outcome := "ok"
	var neg *iec104.NegativeError
	switch {
	case errors.As(err, &neg):
		outcome = "refused"
	case err != nil:
		outcome = "failed"
	}
	m.requests.WithLabelValues(t.String(), outcome).Observe(d.Seconds())
}
```

The callbacks never run on the protocol path. A client or a server queues
each call, up to 1024, and one goroutine of its own makes them in order, so
they are called one at a time. A call that finds the queue full is dropped
and counted (`DroppedObservations()`). One that blocks delays only the calls
after it; `Close` does not wait for it, and `Close` called from it waits for
the station as from any other goroutine. The frame given to `OnFrameSent`
and `OnFrameReceived` is a copy the callback may keep. One that panics is
logged as `callback did not return normally` with its stack and changes
nothing else. One that ends its goroutine (`runtime.Goexit`) is logged and
counted as dropped, and the calls after it go on; the connection is not
affected.

`RequestMetrics` and `HandlerMetrics` are found by a type assertion on the
value given to `WithMetrics`. A wrapper around another `Metrics` value
(a struct that embeds `iec104.Metrics`, for example) does not implement
them, and they are then not called, without an error. A wrapper must
implement and forward them; assert them at compile time, as
`iec104/examples/observability` does:

```go
var (
	_ iec104.Metrics        = (*counters)(nil)
	_ iec104.RequestMetrics = (*counters)(nil)
)
```

The server logs which it found at construction (`metrics configured`,
field `handler_metrics`).

`f.ASDU` in the frame callbacks is memory the library still uses: do not
modify it.

## Security-relevant facts

`server.WithObserver` reports what the IEC 104 server decides about
connections and requests as typed values, keyed so that a decision, the
exchange it concerns and the close of its connection can be joined:

| Fact | Key | Stage it names | Goroutine |
|---|---|---|---|
| `ConnectionEvent{Kind: ConnectionRejected}` with a `RejectReason` (`RejectNotAccepted`, `RejectNoGroup`, `RejectTLSHandshake`, `RejectCallback`, `RejectServerClosed`, `RejectTLSCertificate`) and `Err` | `Remote`, `Group` when chosen; `SessionID` 0 | the connection is closed, no session existed | the one that accepted that connection |
| `ConnectionEvent{Kind: ConnectionRejected}` with `RejectAdmissionLimit` (`WithMaxPendingConnections`), `RejectAddressLimit` (`WithMaxPendingPerAddress`) or `RejectSessionLimit` (`WithMaxSessions`); `Err` says how many | none: `Remote` nil, `SessionID` 0; one event per batch | the connections were closed as they were accepted, before the accept filter | one goroutine of the server that reports the batches |
| `ConnectionEvent{Kind: ConnectionOpened}` | `SessionID` | a session serves the connection, before its first state notification | the session's |
| `ConnectionEvent{Kind: ConnectionClosed}` with `Err` | `SessionID` | the session ended and its connection is closed; `Err` nil when the server or the application closed it | the session's |
| `RequestEvent` with an `Outcome`: `OutcomeUndecodable`, `OutcomeNotPermitted` (IEC 62351-5 roles), `OutcomeUnknownCommonAddr`, `OutcomePassed` (no authorizer), `OutcomeAllowed`, `OutcomeRefused`, `OutcomeFailed`, `OutcomeEnded` | `SessionID`, `Seq` (the ASDU's number on the session, from 1) | decided, before the `Handler` runs. Not that the `Handler` executed anything, nor that an answer was written | the session's, before the `Handler` |

`SessionID` is `Session.ID()`, unique within the server for its lifetime;
`Seq` counts every ASDU received on a session. Neither is a metric label.
The library adds no severity or schema.

The certificate policy of the TLS transport (IEC 62351-3;
`client.WithTLSCertPolicy`, `server.WithTLSCertPolicy`) reports
`iec104.TLSCertEvent` values to `TLSCertPolicy.OnEvent`, keyed by
`SessionID` (0 on a client, and on a server before the session exists)
and `Remote`, with the peer's leaf `Certificate`, the `NotAfter` the policy
watches and the `Reason` of the check (`TLSCheckEstablished`,
`TLSCheckInterval`, `TLSCheckExpiring`, `TLSCheckExpired`):

| Fact | Stage it names | Goroutine |
|---|---|---|
| `TLSCertExpiring` | the expiry of the peer certificate of an established connection is within `Warning` | the policy's goroutine of that connection |
| `TLSCertExpired` | the expiry has passed; the connection goes on unless `Revalidate` refuses | as above |
| `TLSCertRevalidated` | `Revalidate` allowed the certificate | the connecting goroutine at establishment (the client's Connect or reconnect loop, the server's accepting goroutine), the policy's later |
| `TLSCertRefused` with `Err` (wraps `iec104.ErrTLSCertificateRefused`) | the policy refused: the connection was closed unused (server: `ConnectionRejected` with `RejectTLSCertificate`) or is ended (server: `ConnectionClosed` with the same `Err`; client: the state handler is told it) | as above |

They concern the TLS transport certificates only, never the certificates
of IEC 62351-5 (`sec`), whose events are below. An `OnEvent` that panics
is logged and changes nothing.

Security events of IEC 62351-5 (`sec.Config.OnEvent`) are reported by the
association in order, on the Endpoint's own goroutine for security events,
after the call that caused them has returned: never on the goroutine that
drives it (the session's or the client's connection's), and apart from the
Logger's and the Metrics' goroutines, so no log entry or Metrics call takes
their room or runs before them. At most 256 (`sec.EventQueueLength`) wait;
past that an event is dropped and counted in
`Endpoint.DroppedSecurityEvents`, as is the event of an `OnEvent` that ends
its goroutine. An IEC 104 server tells the events of its connections that
do not carry an association yet (what their key management reports until
a message authenticates them) on one queue per redundancy group instead,
with its own goroutine: 256 events, at most 32 of them from the
connections of one source (an IPv4 address or an IPv6 /64 prefix; those
without one are one source), the rest dropped and counted in
`Server.DroppedSecurityEvents`. Each queue keeps its order: an event
reported before a message authenticated a connection may be told after
later ones of its association. `FlushObservations` of an IEC 104 client or
server waits for the events of its endpoints and its groups' queues,
`Endpoint.FlushSecurityEvents` for one Endpoint's own; a call still running
when the close completes is counted in `Abandoned` and `AbandonedTotal`.
`OnEvent` may run at the same time as the other callbacks, and for one
Endpoint on both its queue and its group's, and must be safe for that. Each event is a
`sec.Event` with its `Stat`, the mnemonic and severity of IEC 62351-5
(`STAS_PROC_SUCC`, `STAS_PROC_FAIL`, `SKEY_PROC_SUCC`, `SKEY_PROC_FAIL`, the
key invalidations, `KEY_AUTN_ERR`, `DATA_AUTN_ERR`, `NODE_NOT_AUTR`,
`OPER_NOT_AUTR`, the certificate failures and others), the counter after
the increment and `Err` for why. An Endpoint is one association: its key
is the Endpoint, so an OnEvent made for each one (in the factory of
`server.WithSecurity`, which is given the group and the AIM) keys its
events. `Endpoint.Statistics` holds the counters. An OnEvent that panics
is logged to `sec.Config.Logger` and changes nothing.

Four events of the library itself have `Stat` `NumStats`:
`KEY_STORE_ERR` (Alarm: a `KeyStore.Save` returned an error, panicked or
ended its goroutine; nothing is known to be stored), `KEY_STORE_UNCERTAIN`
(Alarm: a `Save` did not return within `Settings.SaveTimeout`; key changes
are discarded with `sec.ErrKeyStoreUncertain` until it is reconciled),
`KEY_STORE_RECONCILED` (Notice: a save of the full, current state
returned) and `RANDOM_SOURCE_ERR` (Alarm: a configured `Config.Rand`
failed). The first three and the late outcome of an abandoned save or
read may be reported on the Endpoint's own goroutine that ran it. A
connection that has not authenticated (in the IEC 104 server, a session
not yet bound to its association) reads nothing of `Config.Rand`: its
challenge data comes from `crypto/rand`, so it adds nothing to these
counts.
`Endpoint.Status` reports `StoreUncertain`, `SavesAbandoned`,
`RandomAbandoned` and `RandomDiscarded`.

The serial servers report a `RequestEvent` for every ASDU to
`Config.OnRequest`, keyed by `Seq` since the server started:

| Server | Outcomes | Also carries | Goroutine |
|---|---|---|---|
| `iec101/server` | `OutcomeUndecodable` (`Seq` 0), `OutcomeProfileRefused` (`Params.Strict`), `OutcomePassed`, `OutcomeAllowed`, `OutcomeRefused`, `OutcomeFailed`, `OutcomeEnded`, `OutcomeDropped` (`Seq` 0: acknowledged by the link layer, not handled before Close) | type, cause, common address, first IOA, P/N, test | the link's reader for an undecodable ASDU, the goroutine that completes Close for a dropped one, the handler goroutine otherwise |
| `iec102/server` | `OutcomeUndecodable` (`Seq` 0), `OutcomeUnknownCommonAddr` (refused with cause 16), `OutcomePassed`, `OutcomeAllowed`, `OutcomeRefused`, `OutcomeFailed`, `OutcomeEnded` | type, cause, common address, record address | the goroutine that serves the requests |
| `iec103/server` | `OutcomeUndecodable` (`Seq` 0), `OutcomeOtherCommonAddr` (dropped), `OutcomePassed`, `OutcomeAllowed`, `OutcomeRefused`, `OutcomeFailed`, `OutcomeEnded` | type, cause, common address, FUN, INF, broadcast | the link's reader for an undecodable ASDU, the handler goroutine otherwise |

Each names the stage it reports: decided, before the server acts on the
ASDU; not that the `Handler` executed anything, nor that an answer was
written.

Delivery is synchronous, on the goroutine named: the function must return
at once, and an application that forwards the facts elsewhere owns the
queue, its bound and what it drops. One that panics is logged and changes
nothing; the values are copies. Without an observer, the request path
allocates nothing more than decoding the ASDU does (3 allocations for a
single command on go1.27.4, pinned by `TestRequestPathAllocationsUnset`),
as before the observer and the authorizer existed. The decision of the
serial servers allocates nothing without an `Authorizer` and `OnRequest`
(`TestDecisionAllocationsUnset` in `iec101/server`, `iec102/server` and
`iec103/server`).

## Connection state

State is observable without logs or metrics:

- `Client.State()` and `client.WithStateHandler` on the client
- `Client.Phase()`: what the connection is doing on the way to being
  usable (`PhaseIdle`, `PhaseWaiting` for the backoff delay, `PhaseDialing`,
  `PhaseHandshaking` for the TLS handshake and the certificate policy's
  establishment check, `PhaseStarting`, `PhaseEstablished`), which
  `StateConnecting` does not tell apart
- `Group.Active()`, `Group.Clients()` and `client.WithSwitchHandler` on a redundancy group.
  The switch handler is told `nil` at once when the active connection is
  lost and no standby can take over; `Group.Status()` says what the group
  is doing about it: `Recovery` is `RecoveryTakeover` (a standby is
  established and being started), `RecoveryAuthenticating` (a connection
  is in its TLS handshake), `RecoveryConnecting` (one is being dialed or
  started), `RecoveryWaiting` (no attempt under way until a backoff delay
  has passed) or `RecoveryStopped` (closed, or not connected yet: no
  recovery), and `RecoveryNotNeeded` while a connection has data transfer
  started; `Paths` gives the `Phase` of each connection. It may be called
  from the switch handler. It is an observation and changes nothing
- `Server.Sessions()`, `Session.Started()`, `Session.Group()`,
  `Session.Err()` and `server.WithStateHandler` on the server
- `Server.Pending(group)` and `Server.Dropped(group)` for the event queues:
  export them as gauges to see a control centre falling behind

See [ERRORS.md](ERRORS.md#connection-fatal-errors) for the errors the state
handlers receive.

## Serial companion standards

The clients and servers of `iec101`, `iec102` and `iec103` take the same
`iec60870.Logger` (and use `FieldLogger` and `ContextLogger` the same way)
through `Config.Logger`; nil is silent. They have no metrics interface.

| Level | Message | Fields |
|-------|---------|--------|
| Info | `link state` | `state`, `error` |
| Debug | `link init failed` (IEC 101 and 103 clients, IEC 101 server) | `error` |
| Warn | `undecodable ASDU dropped` | `error` |
| Warn | `ASDU dropped by the IEC 60870-5-101 profile` (client), `ASDU refused by the IEC 60870-5-101 profile` (server); only with `Params.Strict` | `error` |
| Debug | `controlling station busy, sending again` (IEC 101 balanced server) | - |
| Warn | `send failed` (IEC 101 server) | `error` |
| Warn | `ASDUs dropped at close` (IEC 101 server: control-direction ASDUs the link layer acknowledged that the Handler did not get, each also reported to `OnRequest` as `OutcomeDropped`, and monitor-direction ASDUs still queued; once per Close, only when either is not zero) | `received`, `queued` |
| Warn | `handler queue full, ASDU dropped` (IEC 102 client), `answer not queued` (IEC 102 server) | - |
| Warn | `identification not queued`, `disturbance data not queued` (IEC 103 server) | - |
| Warn | `disturbance channel not queued` (IEC 103 server; the channel ends with TOO 37) | `fan`, `acc`, `asdus`, `error` |
| Info | `disturbance channel ended by a reset` (IEC 103 server with `Config.PaceChannels`; the rest of the channel is dropped) | `fan`, `acc`, `queued`, `asdus` |
| Warn | `shutdown stopped waiting for callbacks` (`Shutdown` whose context ended before the callbacks returned; also the IEC 104 client, group and server) | `running`, `error` |
| Warn | `disturbance record not announced: NOC or NOE does not fit` (IEC 103 server; the selection ends with TOO 34) | `fan`, `channels`, `values`, `queue` |
| Debug | `interrogation cycle aborted`, `ASDU for another common address dropped` (IEC 103 server) | - |
| Debug | `unexpected ASDU in disturbance data transfer`, `end of transmission of another fault in disturbance data transfer` (IEC 103 client) | `asdu` |
| Warn | `time synchronization after initialization failed`, `general interrogation after initialization failed` (IEC 103 client) | `error` |
| Error | `callback did not return normally` (every client and server, and the `link` stations with `link.Config.Logger`, also for a `Read` or `Write` of the transport that panics, named `transport Read`, `transport Write`; the station stops and `Err` reports it. Not the servers' `OnRequest`, which changes nothing, nor the `Authorizer`, which refuses that request) | `callback`, `value`, `stack` |
| Error | `callback ended its goroutine` (IEC 101, 102 and 103 clients and servers, and the `link` stations: a callback called `runtime.Goexit`; the station stops with `ErrCallbackExited`) | `goroutine` |
| Info | `request refused by the authorizer` (IEC 101, 102 and 103 servers) | `asdu`, `error` |
| Warn | `request refused: the authorizer did not return normally` (IEC 101, 102 and 103 servers) | `asdu` |
| Error | `logger did not return normally` (written through `Errorf`, as for IEC 104; the entry is lost and the station goes on) | `method`, `value`, `stack` |

Every entry carries `component` and `link` (the link address). The
component is `<standard>.<role>`: `iec101.client`, `iec101.server`,
`iec102.client`, `iec102.server`, `iec103.client`, `iec103.server` (and
`iec104.client`, `iec104.server` for IEC 104). The `link` stations log as
`link.primary`, `link.secondary` and `link.balanced`, without the `link`
field; a station whose `Config.Link.Logger` is nil gives its link its own
`Config.Logger`. The error field is `error` in every package.

State without logs:

- `State()` on every client and server (`Done()` and `Err()` as well on
  every serial client and server: why it stopped, a callback that did not
  return normally included), and
  `Config.OnState`, called for every change of the link state. The
  `WaitUp` of the IEC 101 and IEC 103 clients returns after `OnState` for
  the change to `StateUp` has returned.
- `link.Config.OnFrame` (every frame sent and received) and
  `link.Config.OnDiscard` (octets the FT 1.2 decoder skipped, with the
  reason: noise, a bad checksum, a frame cut off by `FrameGap`), passed in
  `Config.Link` of the IEC 102 and 103 stations and in the `link.Config`
  the IEC 101 stations build from `iec101.Params.Link`.
- `Server.Pending` (IEC 101) for the class 1 and class 2 queues.
