# Architecture: IEC 60870-5-104 (iec104 packages)

How the IEC 60870-5-104 packages are divided, why, and how a connection
works inside. The layering of the whole module, shared with the serial
companion standards, is in the root [ARCHITECTURE.md](../../ARCHITECTURE.md).

## Layers

IEC 60870-5-104 is two things in one standard: a control protocol for
running a TCP connection (APCI) and the application data it carries (ASDU).

```text
                 IEC 60870-5-104
┌──────────────────────────────────────────────┐
│  ASDU   type identification, cause of        │  package asdu
│         transmission, common address,        │  (shared with IEC 60870-5-101)
│         information objects                  │
├──────────────────────────────────────────────┤
│  A-Profile (optional) association, session  │  package sec
│         keys, Secure Data: IEC 62351-5,      │
│         IEC TS 60870-5-7                     │
├──────────────────────────────────────────────┤
│  APCI   APDU framing, I/S/U frames,          │  package iec104/apci (codec)
│         sequence numbers, acknowledgements,  │  iec104/internal/link (state machine)
│         STARTDT / STOPDT / TESTFR            │
└──────────────────────────────────────────────┘
                      TCP (optionally TLS)
```

The packages follow the reuse boundaries rather than the picture:

- **APCI stays inside the `iec104` tree.** It has no life outside
  IEC 60870-5-104. It is split into a pure codec (`iec104/apci`, exported,
  useful to analysers and test tools) and the state machine
  (`iec104/internal/link`, private, because its API is shaped by the client
  and the server and nothing else).
- **ASDU is the reusable part.** IEC 60870-5-101 carries the same ASDUs over
  a serial link layer with different field widths, and this module's
  `iec101` uses `asdu` for it. `asdu` therefore knows nothing about TCP or
  APCI and takes the widths as `asdu.Params`.
- **TCP is the standard library.** The client accepts any `Dialer`, the
  server any `net.Listener`.
- **The application-layer security sits between them.** IEC TS 60870-5-7
  wraps every application ASDU in a Secure Data ASDU and adds its own key
  management ASDUs; the APCI carries both like any other. `sec` is
  sans-IO: an `Endpoint` takes received ASDUs and the time and returns the
  ASDUs to send, so the same code could serve an IEC 60870-5-101 link
  (not wired into `iec101`).

## Packages and import rules

Import paths are relative to the module, github.com/otfabric/go-iec60870-5.

```text
iec60870 (module root)  Logger interfaces                               imports: nothing
asdu                    ASDU model and codec                            imports: cp
sec                     IEC 62351-5 A-Profile, sans-IO                  imports: asdu
internal/logx           structured or formatted log entries             imports: iec60870
iec104                  errors, State, Metrics                          imports: apci, asdu
  ├── apci              frames, sequence arithmetic, Params             imports: nothing
  ├── internal/link     connection state machine                        imports: iec104, apci, logx
  ├── internal/tlscert  TLS certificate policy (IEC 62351-3)            imports: iec104, callback, logx
  ├── client            controlling station                             imports: iec60870, iec104, apci, asdu, sec, link, tlscert, logx
  └── server            controlled station                              imports: iec60870, iec104, apci, asdu, sec, link, tlscert, logx
```

- `iec104/apci` imports nothing from the module and nothing outside the
  standard library; `asdu` only `cp`. They do no I/O beyond
  `apci.ReadFrame(io.Reader)`.
- `iec104/internal/link` deals in raw ASDU bytes. It never imports `asdu`
  or `sec`: the protocol machine is independent of what the I frames carry.
  It sees the security through a small interface (`link.Security`) that
  `*sec.Endpoint` satisfies.
- `sec` imports `asdu` for the field sizes and type identifications only,
  and nothing outside the standard library: the cryptography is
  `crypto/...`.
- `iec104/client` and `iec104/server` never import each other (their tests
  do, to use the other side as a peer).
- `iec104` imports `iec104/apci` and `asdu` only for the types in its
  `Metrics` and `NegativeError` signatures.

## One connection

Both stations run the same machine, `link.Link`, with a role flag. A link
owns an established `net.Conn` and three goroutines:

```text
           ┌────────┐  frames   ┌──────────────────────────┐  events  ┌────────────┐
 net.Conn ─► reader ├──────────►│ loop                     ├─────────►│ dispatcher ├─► callbacks
           └────────┘           │  owns V(S) V(R) ack      │  (queue) └────────────┘   OnASDU
                                │  unacked[], timers,      │                           OnState
 Send/StartDT/StopDT ──────────►│  STARTDT/STOPDT state    │                           OnClose
   (channels)                   │  performs every write    ├─► net.Conn
                                └──────────────────────────┘
```

- **The loop owns all protocol state** and is the only writer. There are no
  locks around sequence numbers or timers because nothing else touches them.
  `Send` and the U-frame procedures are requests on channels; the loop stops
  receiving from the send channel while `k` I frames are unacknowledged,
  which is what makes `Send` block.
- **One timer** is armed for the earliest deadline among `t1` (oldest
  unacknowledged I frame, each pending U activation), `t2` (first
  unacknowledged received I frame) and `t3` (idle).
- **The dispatcher decouples callbacks from the protocol.** A handler may
  take as long as it likes, and may call `Send`, without stalling
  acknowledgements or test frames. Events are delivered in order: an ASDU,
  a start/stop notification and the final close arrive exactly as they
  happened on the wire.
- **Receive flow control uses the protocol's own window.** When 256 events
  wait for the dispatcher the loop stops acknowledging received I frames,
  so the peer stops after `k` more. Frames are still read: the peer's
  acknowledgements keep arriving, which matters when the slow handler is
  itself blocked in `Send`. Only a peer that ignores its window (or has an
  enormous `k`) reaches the second limit, where the loop stops reading and
  TCP pushes back. Memory per connection is bounded either way.

### Closing

No goroutine of the library waits for another one to complete a close
(`internal/lifecycle.Tail`, as in the serial stations). A link ends on the
last of its reader, loop and dispatcher (`OnEnded`); when it is closed with
nothing left to deliver, the dispatcher exits and the link delivers the
remaining notifications and `OnClose` on the goroutine that closes it. Each
owner holds its tail for every goroutine it starts and for each link, and
releases the link's hold in `OnEnded`:

- **Server**: each `Serve`, each connection being admitted (released while
  the accept filter, the TLS handshake and the observer run, which the
  close does not wait for), each session's link, each event pump. A
  session's end removes it from the server in `OnEnded`; there is no
  watcher goroutine.
- **Client**: an outer tail for the close and an inner one (workers) for
  `Connect`, the reconnect loop, each link, each Handler goroutine and the
  start handler's goroutine. The last worker runs the client's finish,
  which fails what is pending and queues "disconnected"; the outer tail
  completes when that notice has been told, on the goroutine that tells it.
- **Group**: the supervisor, each switch handler call in progress, and one
  hold per client, released by the client's finish.

`Close` waits for the tail, at most the drain timeout (`WithDrainTimeout`,
`iec60870.DefaultDrainTimeout` by default); called from a callback it
returns at once and the callback's goroutine may be the last one.
`Shutdown(ctx)` waits until `ctx` ends or the drain timeout passes. Either
one that stops waiting returns an `iec60870.ShutdownError` and leaves only
the goroutines still inside application code, counted by `Abandoned()`
and `AbandonedTotal()`.

### Callbacks

Requirement 9 of otfabric/engineering `standards/concurrency.md`. Every
callback is counted while it runs, for `Shutdown`; one that does not
return normally closes the client (or group), or ends the session or
rejects the connection on the server; an observation only logs. `Close`
and `Shutdown` may be called from any callback and return at once there.
No callback runs under a lock of the station.

| Callback | Goroutine | Overlap | Context, deadline | Capacity | Close waits (at most the drain timeout); `Shutdown` abandons | Across reconnects |
|---|---|---|---|---|---|---|
| client Handler | one goroutine per connection, behind a queue of 256 | one call at a time, in wire order | none; a request from it returns `ErrInHandler` | when 256 ASDUs wait the dispatcher waits and the window stops the station | waits for the call in progress and for what was acknowledged before `Close`; from a callback, nothing more | "disconnected" follows its last call for the connection |
| client state handler | the goroutine that caused the change, or the link's dispatcher | one at a time, in order | callers wait for it only within their context and until the close | not queued: callers stop waiting | "disconnected" is told last | one sequence of notices per client |
| start handler | one goroutine per client | one call at a time; the call for a newer connection waits in one slot, replacing an older waiting one | ctx ends with its connection or the close | at most one call running; calls that did not run are counted (`StartHandlerSkipped`) | waits for the call in progress (its ctx cancelled) | a call whose connection ended while it waited does not run |
| switch handler (Group) | the group's notifier | one at a time, in order | `Switchover` waits for it only within its context | not queued | waits for the call in progress | per group |
| `Dialer`, `tls.Config` callbacks, `TLSCertPolicy` | `Connect` or the reconnect loop; the certificate watch | one connect at a time | the connect's context (bounded by t0) | one dial at a time | waits | each reconnect dials anew |
| `Metrics`, frame hooks | the client's or server's metrics lane, a goroutine of its own | one call at a time, in order | none | 1024 calls; more are dropped and counted (`DroppedObservations`) | not waited for; a call still running when the close completes is counted (`Abandoned`, `AbandonedTotal`); `Close` from a hook waits for the station | per client or server |
| server Handler, state handler | the session's dispatcher | one at a time per session, in protocol order; sessions run concurrently | `Session.Context` ends with the session | 256 events, then the window | waits for every session's call in progress | n/a |
| accept filter (`WithAccept`) | the connection's admission goroutine | one per pending connection, bounded by `WithMaxPendingConnections` and the share per source | none | the admission bounds | not waited for; counted; an allow after `Close` opens no session | n/a |
| Authorizer, `Observer` | the session's dispatcher (rejections: the admission goroutine) | as the Handler | the authorizer's ctx ends with the session | as the Handler | as the Handler | n/a |
| security endpoint factory (`WithSecurity`) | the session's goroutine, outside the group's lock | at most 8 calls per group, one per source | bounded wait | counted budget | not waited for past its bound; counted | n/a |
| `sec.KeyStore.Save`, `sec.Config.Rand`, `OnEvent` | the goroutine that drives the endpoint | as the session | `SaveTimeout`, `RandTimeout` | abandoned calls counted (`SavesAbandoned`, `RandomAbandoned`) | as the session | n/a |
| `FileServer` callbacks | the session's dispatcher; an `OnDone` after the session ended, the session's last goroutine | as the Handler | as the Handler | as the Handler | as the Handler | n/a |
| Logger | the logger's lane, a goroutine of its own | one entry at a time, in order | none | 1024 entries; more are dropped and counted (`DroppedObservations`) | not waited for; a call still running when the close completes is counted (`Abandoned`, `AbandonedTotal`); a call that does not return normally loses its entry | - |

### Security in the loop

With an `Endpoint` the loop passes every received I frame's ASDU through
`Receive`, and every ASDU to send through `Protect`, on its own goroutine.
Both return ASDUs to send (key management, Secure Data, segments), which go
into one ordered transmit queue that the loop drains as the `k` window
allows: the receiver accepts Secure Data only with increasing sequence
numbers, and the segments of one message must not be interleaved. A send
request that finds no session keys (`ErrNotReady`) is held, and the send
channel is not read, until the endpoint announces a change; a held request
whose caller gives up is cancelled without being sent. The transmit
queue is bounded in octets of ASDU, since only the peer's
acknowledgements drain it: above 128 KiB (two of the longest security
messages, so a normal exchange never reaches it) the loop stops
acknowledging received I frames, as at the receive limit, and a
conformant peer stops after `k` more; above 1 MiB the peer went on past
its window and the loop ends the connection with `iec104.ErrProtocol`.
The endpoint's
deadline joins the loop's one timer.

The connections that one controlling station keeps to a station (a client
`Group`) share one `Endpoint`, and with it the association: `Attach` when
data transfer starts hands it to that connection, `Detach` takes it away. A
connection that does not carry the association drops what it receives.

A station keeps one association per controlling station. Its sessions do
not know at first whose connection they are: a session's `link.Security`
is a router that holds back what the station sends until the first
security message arrives, takes the AIM from it (`sec.AssociationOf`),
fetches or makes that station's `Endpoint` in the redundancy group, attaches
to it and from then on hands everything to it.

### Conformance decisions

| Situation | Behaviour |
|-----------|-----------|
| APDU that does not parse, including an I frame without ASDU | Close (`ErrProtocol`, wrapping the `apci` error) |
| I frame with unexpected N(S) | Close (`ErrProtocol`) |
| N(R) acknowledging frames never sent | Close (`ErrProtocol`) |
| I frame received while stopped | Close (`ErrProtocol`); edition 2 behaviour, see [INTEROPERABILITY.md](INTEROPERABILITY.md#clauses-4-and-5-protocol-structure-and-apci) |
| STOPDT act sent (client) | Received I frames are acknowledged first, and at once until the con arrives |
| I frame received between STOPDT act and con | Accepted and acknowledged immediately |
| `t1` expires on an I frame or a U activation | Close (`ErrTimeout`) |
| `w` I frames received, or `t2` since the first | S frame |
| Own I frame sent | Counts as the acknowledgement; no S frame |
| `t3` without any received frame | TESTFR act, supervised by `t1` |
| STOPDT act received (server) | Acknowledge what was received; STOPDT con once the peer has acknowledged every I frame sent to it (`t1` applies) |
| STARTDT/STOPDT act received by a client | Ignored with a warning |
| U confirmation nobody asked for | Ignored with a warning |

## Client

`client.Client` wraps at most one link and adds:

- **Connection lifecycle**: `Connect` dials (bounded by `t0`), starts the
  link and sends STARTDT. With `WithReconnect` a loop re-dials with
  exponential backoff after a loss.
- **Request matching**: IEC 60870-5-104 has no transaction identifier. An
  answer is recognised by type identification, common address, information
  object address and cause of transmission. Each request method registers an
  *exchange* (a matcher plus a queue), sends, and consumes what the matcher
  selects. Two requests whose answers could not be told apart
  (`telecontrol.Conflicting`) are not outstanding together: the second
  fails with `ErrBusy`. A request that returns without its answer leaves
  its exchange registered as *ended* on its connection: it takes its own
  late answer from every other request (counted, `StaleDropped`, and
  given to the `Handler` and the ended handler), and a conflicting request
  fails with `ErrBusy` and `ErrPending` until the answer, the end of the
  connection, `Close` or the abandon timeout releases it. The abandon
  timeout ends the connection (`ErrAnswerOverdue`), so that no later
  request on it can take that answer.
- **Delivery**: every ASDU goes to the `Handler`, whether an exchange took
  it or not. Request methods are a convenience on top of the stream, never a
  filter in front of it. The dispatcher matches an ASDU to the exchanges and
  then queues it for the `Handler`, which runs on a goroutine of its own per
  connection (256 places): a slow `Handler` does not hold back the answers
  of requests until the queue is full, and then the dispatcher waits, which
  stops the acknowledgements as above.
- **Retries**: every request method runs through one function that bounds
  each attempt, repeats only requests marked idempotent and only for
  transport failures, and reports to metrics and log. Commands are not
  marked, by design.

`client.Group` composes several clients into a redundancy group. A supervisor
goroutine, woken by the clients' state changes, keeps every connection
established and exactly one started. It is the protocol's own notion of
multiple connections; a pool of interchangeable connections would contradict
how a station sends its data.

## Server

`server.Server` accepts connections and wraps each in a `Session`. A session
decodes received ASDUs, applies the common address filter and calls the
`Handler` on the session's dispatcher goroutine: one session is served
serially, sessions are served concurrently. `Mux` is a `Handler` that routes
by type identification and produces the negative answers of the standard for
what is not registered.

Events take a different path from replies. `Server.Enqueue` appends to one
queue per redundancy group; a pump goroutine per group sends the oldest
pending event on the group's active session and marks it in flight. The link
reports when the peer has acknowledged that I frame, and only then is the
event removed. A session that stops or ends returns its in-flight events to
pending, in their original order. That is what makes delivery "at least
once" across a switchover without the application tracking anything.
`Server.Close` waits for the pump goroutines to end.

## Testing

The test tiers, what each suite covers and how to run them are in
[TESTING.md](../../TESTING.md). Per layer: `iec104/apci` and `asdu` with
byte vectors, round trips and fuzzing; `iec104/internal/link` against a
scripted peer over loopback TCP; `sec` with octet strings from
cB-Sigma/iec60870's encoder, RFC 3394 and RFC 5869 vectors and two
endpoints on a simulated clock; `iec104/client` and `iec104/server`
against each other; `iec104/e2e` end to end; `iec104/interop` against the
reference images; `iec104/interop/cbsigma` against cB-Sigma in process.
