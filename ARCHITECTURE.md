# Architecture: otfabric/go-iec60870-5

How the module is layered, what is shared between the companion standards
and why. The IEC 104 connection machinery (APCI, timers, redundancy,
security in the loop) is described in
[docs/iec104/ARCHITECTURE.md](docs/iec104/ARCHITECTURE.md).

## Layers

IEC 60870-5 is a family: parts 1 to 5 define frame formats, link
procedures, data structures, information elements and application
functions; the companion standards (101, 102, 103, 104) select from them.
The packages follow that split, and share code only where the companion
standards share the definition.

```text
iec102/client iec102/server (iec102/ree: REE profile, opt-in)
       \        /
        iec102 (time a, time b)
            |
iec103/client iec103/server  iec101/client  iec101/server        iec104/client  iec104/server
       \        /              \           /                      \           /
        iec103 (cp)            iec101  ----------- telecontrol ---  iec104 -- iec104/apci
                        |                     |                       (TCP, APCI)
                        |                    asdu  ------------------ sec
                        |                     |
                       link (IEC 60870-5-2)   cp (IEC 60870-5-4 time tags)
                        |
                       ft12 (IEC 60870-5-1)
                        |
                    io.ReadWriter: serial port, terminal server TCP stream, pipe
```

| Package | Shared by | Why there and not elsewhere |
|---|---|---|
| `cp` | 101, 104, 103 | IEC 60870-5-4 defines the time tags once; 103 uses CP32Time2a and CP56Time2a with the same octets. |
| `ft12` | 101, 102, 103 | IEC 60870-5-1 FT 1.2 is the only frame format the three serial companion standards allow (103: clause 6.1). |
| `link` | 101, 102, 103 | IEC 60870-5-2 procedures. The companion standards restrict them (function codes, address size, single character) through `link.Config` and caller choices; nothing standard-specific is built in. The one extension, function code 7 "reset FCB" of IEC 60870-5-103 clause 6.3, is a separate method (`Primary.ResetFCB`) a 101 station never calls. |
| `asdu` | 101, 104 | The telecontrol ASDU (type identifications 1..127 of IEC 60870-5-101 clause 7 and 104 clause 9) with configurable field sizes. IEC 102 and IEC 103 define different ASDUs and have their own codecs. |
| `iec102` | 102 only | Its own ASDU (record address, integrated totals with a common time tag) and its own time formats (time a CP40Time2a, time b CP56Time2b), which are not IEC 60870-5-4 types and so not in `cp`. We do not hold the 102 text; sources and classification in docs/iec102/INTEROPERABILITY.md. The Spanish REE profile is `iec102/ree`, applied only through `iec102.Params.Profile` and its helpers. |
| `iec103` | 103 only | Its own ASDU (one-octet data unit identifier, FUN/INF addressing, types 1-31), IEC 60870-5-103 cl. 7. |
| `telecontrol` | 101, 104 (rules only) | How a controlling station recognises the answers to its requests. Neither 101 nor 104 has a transaction identifier; both use the same matching rules (`Mirrored`, `FromStation`). `iec101/client` uses the whole `Requester`; `iec104/client` only the rules and keeps its own exchanges (started-period stamps, retries, metrics, its error types, file transfer). |
| `iec104/...` | 104 only | APCI framing, sequence numbers, k/w, t0..t3, TLS, redundancy groups: nothing of it applies to a serial line. |
| `sec` | 104 only | IEC TS 60870-5-7 profiles IEC 62351-5 for 101 and 104; it is wired into 104 only. `Config.Serial` selects the MAC lengths of serial links. The `Endpoint` also emits the statistic reports (M_IT_TB_1 Secure Data) with the output of the call that made them due, and refuses monitor-direction data for roles without MONITOR DATA in `Protect`, so the transport needs no extra wiring. |

What is deliberately not shared: there is no universal client or server
interface across the companion standards. IEC 103 (protection equipment,
function type and information number) and IEC 102 (integrated totals) get
APIs that follow their own application models.

## Import rules

- `cp`, `ft12` import only the standard library.
- `link` imports `ft12`.
- `asdu` imports `cp`; `telecontrol` imports `asdu`.
- `iec101` imports `asdu`, `ft12`, `link`; `iec101/client` and
  `iec101/server` add `telecontrol` and `internal/logx`.
- `iec102` imports `ft12` (link address sizes); `iec102/client` and
  `iec102/server` add `link` and `internal/logx`; `iec102/ree` imports
  `iec102`, `iec102/client` and `iec102/server`.
- `iec103` imports `cp`; `iec103/client` and `iec103/server` add `ft12`,
  `link` and `internal/logx`.
- `sec` imports `asdu`.
- The `iec104` tree imports `asdu`, `sec`, `internal/logx` and the root
  package, and `iec104/client` adds `telecontrol`; nothing outside
  `iec104/` imports it.
- The root package `iec60870` holds only the `Logger` interfaces; every
  package may import it.
- Test infrastructure of the capture suites: `internal/pcapio` (pcap,
  pcapng, TCP reassembly, RTAC serial lines) imports only the standard
  library; `internal/serialcap` adds `ft12` and `link`;
  `internal/testutil/corpus` adds `pcapio`. The `<standard>/internal/capture`
  packages build on them; no production package imports any of them.
- The graph is acyclic; the Go toolchain refuses import cycles.

## IEC 101 stations

### Transport

Every serial station takes an `io.ReadWriter` and owns it: `Close` closes
it when it is an `io.Closer`, and waits for the reader only then (without
one, the reader ends when its pending Read returns and delivers nothing
more). Without an `io.Closer` Close does not wait for a writer blocked in
`Write` either (a peer that stops reading): the writer ends when that
`Write` returns, and writes and traces nothing more. A station runs two goroutines on it:

- a reader that decodes FT 1.2 frames (`ft12.Decoder`, resynchronizing
  after noise) and hands each frame to the station logic;
- a writer that sends queued frames, so a station never blocks its receive
  path on a full transport. Balanced stations answer from the reader while
  their peer does the same; with synchronous transports (`net.Pipe`) a
  direct write would deadlock. An exchange waits for room in the send
  queue only as long as its context lasts, so a peer that stops reading
  cannot hold it past its deadline; the reader's own responses wait,
  which holds back the peer's next messages.

IEC 60870-5-101:2003 (6.1) does not require a receiver to measure gaps
between characters, but after a receive error it looks for a 33-bit line
idle. A generic `io.Reader` does not expose timing, so `ft12` validates
structure and checksum and hunts for the next start character instead, and
discards an unfinished frame when the time between reads inside it exceeds
`link.Config.FrameGap` (`ft12.Decoder.Gap`); see
[LIMITATIONS.md](LIMITATIONS.md#iec-60870-5-101).

### Link layer

`link.Primary` (unbalanced) serializes exchanges: one message out, wait
`Config.Timeout` for the response, repeat the identical frame (same FCB)
up to `Config.Retries` times. It toggles FCB per secondary for each new
message with FCV set and clears it after reset of remote link. A response
whose function code cannot answer the message sent (an ACK while a class 2
poll is outstanding: a late repetition) is discarded and the real answer
awaited; up to 8 frames queue for the exchange, and those left over are
discarded before the next message. When only such responses arrive until
the last repetition times out, the error wraps both `ErrUnexpected` and
`ErrTimeout`, so the IEC 101, 102 and 103 clients take the link down and
initialize it again. `Init` repeats request status of link
while the secondary reports DFC (IEC 60870-5-101:2003 figure 5).

`link.Secondary` follows the states of IEC 60870-5-101:2003 figure 6:
until the first reset of remote link it answers only request status of
link and reset of remote link. It keeps its expected FCB; a message with
FCV set whose FCB equals the previous one, and whose function code and
user data equal the previous message's, is a repetition and is answered
with the stored previous response without calling the user again. This is
what keeps a lost ACK from executing a command twice (test
`TestRepetitionNotProcessedTwice`); comparing function and data keeps a
master that does not toggle the FCB from getting a stale answer
(`TestSameFCBOtherRequest`).

Optional secondary hooks a `SecondaryHandler` may implement:
`FCBResetHandler` (function 7, 103 cl. 6.3; without it function 7 is
answered 15, as IEC 60870-5-101 table 3 has no function 7),
`FlowControlHandler` (DFC on every response, user data refused with NACK:
"secondary link busy", 101 figures 6 and 9; a `BalancedHandler` may
implement it too) and `FunctionFilter` (function codes outside 103 cl.
6.2.3 answered with 15 in any state, FCB still advancing). The IEC 101
server and the balanced client report busy while their handler queue is
more than half full.

`link.Balanced` is a primary for its own direction and a secondary for the
peer's, over a full-duplex line, with the DIR bit set by station A. Its
secondary has the not-reset state of figure 9; its primary waits for DFC
to clear before sending user data again (figure 8). Its responses carry the
receiver's address (6.2.1.2) unless `Config.SenderAddr`, and it accepts
responses with either address.

### Application layer

`iec101/client` runs one goroutine per role:

- unbalanced: a poller that initializes the link (request status of link,
  reset of remote link), sends queued user data, and polls class 1 while
  the station reports ACD, class 2 otherwise, pausing `PollInterval` when
  the station has nothing; DFC holds back user data;
- balanced: a supervisor that initializes this station's direction, sends
  the user data of requests and sends the test function for link every
  `TestInterval`. Every primary exchange runs on it under the client's own
  context, so a request that ends at its deadline does not abandon an
  exchange half way and the FCB stays in step.

Received ASDUs go to `telecontrol.Requester.Dispatch`; what no request
consumes is delivered to the application's handler on a goroutine of its
own, in order, through a queue of 256. A request issued from the handler
would wait for answers that cannot pass the handler's queue while it runs,
so it returns `iec101.ErrInHandler` at once: requests are issued from
other goroutines.

The serial stations call application code through `internal/callback`: a
callback that does not return normally is logged with its stack and stops
the station that called it, whose `Err` then wraps `ErrClosed` and names
the callback. Each station records the goroutines it calls callbacks on,
so that Close called from one of them stops the station and returns at
once instead of waiting for its own goroutine. OnState is called one
change at a time and in order, StateClosed last: the iec101, iec102 and
iec103 servers take a token for the change and its call, which Close
waits for; the clients report StateClosed after their goroutines have
ended; the iec102 client tells OnState on a goroutine of its own,
outside the request slot. Every call of the application's logger goes
through `internal/logx`, which queues it on a lane of its own
(`internal/lane`: a bounded queue of 1024 and a goroutine that runs while
it is not empty, so that no goroutine of a station calls the logger or
waits for it; an entry that finds the lane full is dropped and counted)
and turns one that does not return normally into a lost entry and a
report through `Errorf`. Security entries (`logx.Logger.Security`:
refusals of a request or a connection by an authorizer, the roles, an
admission limit, the accept filter or a TLS certificate policy, ASDUs the
security association discarded, and what binds a connection to an
association) have a lane of their own, with its own goroutine and a bound
of 256 (`logx.SecurityLength`), counted apart
(`DroppedSecurityLogEntries`): ordinary entries, which a peer's traffic
can drive by the thousand, never take its room, and an ordinary call of
the logger that blocks does not hold a security entry (OBS-R03). 256,
not 1024: a security entry follows a decision about one connection or
request, and repeated admission rejections are written as one entry with
a count, so a burst of 256 is far beyond what a station produces between
two calls of a working logger, while the bound keeps the memory of a
logger that has stopped small. The logger may therefore be called on two
goroutines at once, each in order. The security events of IEC 62351-5
(`sec.Config.OnEvent`) have a lane of their own per Endpoint, bound 256
(`sec.EventQueueLength`) for the same reasons, counted apart
(`Endpoint.DroppedSecurityEvents`): no call of the Endpoint, and so no IEC
104 link, waits for `OnEvent`, and no log entry or Metrics call shares its
lane. An IEC 104 server accounts the lane of an association once the
association is kept (`associations.commit`), so the lanes it holds are its
own, its groups' and those of its kept associations: an association that
is not kept leaves nothing with it. The events of a server's connections
that do not carry an association yet (what their key management reports
until a message authenticates them) go to one lane per redundancy group
instead (`unboundEvents`, `secbind.ReceiveAs`): bound 256, at most an
eighth of it for the connections of one source (an IPv4 address or an
IPv6 /64 prefix; those without one are one source), counted in
`Server.DroppedSecurityEvents`. However many connections there are, the
`OnEvent` calls running at once and the events waiting are bounded by the
kept associations and the groups, and those events never take the room or
the goroutine of a kept association's.

Each station counts the application's callbacks in progress (those of its
Config and the link's OnFrame and OnDiscard; not the logger, and not the
transport's Read and Write) in an `internal/callback.Running`.

The close completes on the last goroutine of the station, so that no
goroutine of the library waits for another one (`internal/lifecycle.Tail`).
Each goroutine of the station, and the link as a whole, holds the tail: a
hold is taken before the goroutine starts and released as its last action;
the link's is released by `link.Config.OnStopped`, which the link calls on
the last of its reader and writer. Close marks the tail closing and stops
the parts without waiting (cancels the context, fails what waits, and
`Shutdown` of the link, which closes the transport). The stop runs on a
goroutine of its own that holds the tail, because the transport's `Close`
is application code: Close and `Shutdown` wait for it within their bound,
as for a callback, but do not count it in `ShutdownError.Running`, and
Close from the transport's `Close` returns at once. A transport `Close`
that panics is logged and returned as the error of the first Close. The
release that
leaves no holder runs the station's finish (StateClosed and what is
reported at the end) on its own goroutine. Close from outside then waits
for finish, at most the drain timeout (`Config.DrainTimeout`,
`iec60870.DefaultDrainTimeout` by default), and past it returns as
`Shutdown` does below; Close from a callback returns at once, and the
callback's goroutine, when it returns, may be the one that finishes.
`Shutdown(ctx)` stops the station the same way and waits for finish only
until `ctx` ends or the drain timeout passes: it then returns an `iec60870.ShutdownError` with the count, logged
at Warn, and the only goroutines left are those still inside the
application's callbacks or the transport's `Close`; the one that returns
last completes the close.
The station counts them: `Abandoned()` while they run, `AbandonedTotal()`
in all.
From a callback, including OnState(StateClosed) called by finish,
`Shutdown` is Close. The IEC 104 client, group and server do the same
([docs/iec104/ARCHITECTURE.md](docs/iec104/ARCHITECTURE.md#closing)).

### Callbacks

What the stations promise for each point where application code runs
(otfabric/engineering `standards/concurrency.md`, requirement 9). Every
callback is counted while it runs, for `Shutdown`; one that does not
return normally stops the station (an observation only logs). Close and
`Shutdown` may be called from any of them and return at once there. No
callback runs under a lock of the station. The serial stations do not
reconnect: a callback left running belongs to the one station that called
it, and the station's close completes after it.

| Callback | Goroutine | Overlap | Context, deadline | Capacity | Close waits (at most the drain timeout); `Shutdown` abandons |
|---|---|---|---|---|---|
| Handler (servers) | the station's handler goroutine (iec101 unbalanced, iec102, iec103: the goroutine that serves the requests) | one call at a time, in order | none | queue of `QueueSize`; while it is more than half full the link answers with DFC (iec101) | waits for the call in progress; what was acknowledged behind it is reported as dropped |
| Handler (clients) | a delivery goroutine of its own, behind a queue of 256 | one call at a time, in order | none; requests from it return `ErrInHandler` where they would wait for it | the queue: the balanced reader refuses user data when full (iec101), `HandlerDropped` counts (iec102) | waits for the call in progress; nothing more is delivered |
| OnState | the handler goroutine or supervisor (changes to up and down), the goroutine that finishes the close (StateClosed); the iec102 client: a notifier goroutine | one at a time, in the order of the changes, StateClosed last | none; a request of the iec102 client waits for it only within its own context and until the close | not queued: the link answers while it runs | StateClosed is told after every other call has returned |
| OnRequest, Authorizer (servers) | the handler goroutine, before the Handler | one at a time | the Authorizer's context has no deadline and ends with the close; a decision that allows after it refuses | as the Handler | as the Handler |
| link `OnFrame`, `OnDiscard`, `OnStopped` | the link's reader or writer; `OnStopped` on the last of them | reader and writer may overlap | none | none | waits for a call in progress |
| Logger | the logger's two lanes, ordinary and security, each a goroutine of its own | one entry at a time and in order per lane; an ordinary and a security entry may be written at once | none | 1024 ordinary and 256 security entries; more are dropped and counted (`DroppedObservations`, `DroppedLogEntries`; `DroppedSecurityLogEntries`) | not waited for; a call still running when the close completes is counted (`Abandoned`, `AbandonedTotal`); a call that does not return normally loses its entry |
| `sec.Config.OnEvent` | the Endpoint's lane for security events, a goroutine of its own, apart from the Logger's and the Metrics'; on an IEC 104 server, the events of connections that do not carry an association yet are on the lane of their redundancy group | one event at a time per lane, in order per lane; an Endpoint's own and its group's may overlap; may overlap every other callback | none | 256 events per lane (`sec.EventQueueLength`), on a group's lane at most 32 from one source; more are dropped and counted (`Endpoint.DroppedSecurityEvents`, `Server.DroppedSecurityEvents`) | not waited for; on an IEC 104 client or server a call still running when the close completes is counted (`Abandoned`, `AbandonedTotal`); one that ends its goroutine loses its event, counted |

`iec101/server` holds class 1 and class 2 queues (unbalanced) or a send
queue (balanced). Control-direction ASDUs are queued to a handler goroutine;
while that queue is more than half full every response carries DFC and user
data is refused with NACK, as IEC 60870-5-101:2003 figures 6 and 9 provide.
A balanced server sends a refused ASDU again. With `Params.Strict` both
client and server apply `iec101.Validate`, the 101 profile checks the
shared codec leaves out. After the first reset of remote link it sends end of
initialization (M_EI_NA_1).

## Testing

See [TESTING.md](TESTING.md). The IEC 101 layers are tested bottom up:
`ft12` with known frames, every truncation and a fuzz target; `link` over
`net.Pipe` with lossy wrappers and scripted peers that send wrong or negative
answers; `iec101/e2e` runs client against server in both modes, including
link loss and recovery. Interoperability with independent implementations
runs from otfabric/iec60870-5-interop.
