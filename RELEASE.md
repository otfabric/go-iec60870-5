# Release notes

## v0.24.0

**Date:** 2026-12-05
**Previous release:** v0.23.0

A minor release of where the stations call the Logger, the IEC 104
Metrics and `sec.Config.OnEvent`: on goroutines of their own, behind
bounded queues, with security entries and security events kept apart
from ordinary entries, and a flush that waits for the queues within a
context. gorelease against v0.23.0 reports only additions
(`DroppedObservations`, `DroppedSecurityLogEntries`, `DroppedLogEntries`,
`FlushObservations`, `FlushLogEntries`, `ErrFlushFromObserver`,
`sec.EventQueueLength`, `sec.Endpoint.DroppedSecurityEvents`,
`sec.Endpoint.FlushSecurityEvents`, the IEC 104
`Server.DroppedSecurityEvents`); three behaviours change as listed
under Breaking.

### Breaking

- **The Logger and the IEC 104 Metrics are called on a goroutine of
  their own, never on the protocol's.** Each client, server, group member
  and link station queues every log entry and every Metrics call; one
  goroutine per logger, and one per IEC 104 client or server for Metrics,
  makes the calls in order. The queue holds 1024 entries; one that finds
  it full is dropped and counted (`DroppedObservations` of every client,
  server and group, `DroppedLogEntries` of the link stations). The
  `*asdu.ASDU` bytes given to `OnFrameSent` and `OnFrameReceived` are a
  copy. `DebugEnabled` is asked when the station is made and after each
  entry; a `FieldLogger`'s `With` is called on a logging goroutine.
  Before, these calls ran on the goroutine of the link or the session:
  while one blocked, that link sent no acknowledgement, no test frame and
  no answer, `Server.Broadcast` waited for it, and `Close` waited for it
  up to the drain timeout. Who notices: an application that reads its log
  or its Metrics counts right after the call that produced them returns
  (the entry may not be written yet); one that writes more than 1024
  entries faster than its logger takes them (the rest are dropped, where
  they used to slow the station down); one whose logger or Metrics relies
  on running on the station's goroutine; one that closes its log sink
  right after `Close` returns (entries already queued may still be
  written). Migration: call `FlushObservations` (link stations:
  `FlushLogEntries`) after `Close`, or before reading the log or the
  counts, with a context of your own that bounds the wait; read
  `DroppedObservations` to see what was dropped; or make the logger
  tolerate a call after its sink is closed. Close from a Logger or
  Metrics method now waits for the station, as from any goroutine that is
  not one of its callbacks. No close waits for the queue, and none
  discards what is queued: a Logger or Metrics call still running when
  the close completes is counted in `AbandonedTotal`, and in `Abandoned`
  until it returns, as a callback that a close stopped waiting for. See
  [docs/upgrading.md](docs/upgrading.md).
- **Security entries have a queue and a goroutine of their own, so the
  Logger is called on two goroutines at once, in order per kind.** A
  security entry is a refusal of a request or a connection (by an
  authorizer, the IEC 104 roles, an admission limit, the accept filter or
  a TLS certificate policy), a TLS certificate expiry warning, an ASDU the
  security association discarded, or what binds a connection to an
  association; ARCHITECTURE.md and OBSERVABILITY.md list them. Their
  queue holds 256 entries, and one that finds it full is dropped and
  counted in the new `DroppedSecurityLogEntries`, not in
  `DroppedObservations`. A flood of ordinary entries, such as the
  per-frame debug entries a peer's traffic drives, no longer takes their
  room, and a Logger call for an ordinary entry that blocks no longer
  holds them. Before (the lanes are new in this release; at v0.23.0 the
  Logger was called on the protocol's goroutine), every entry of a station
  was written in one order on one goroutine. Now the order holds within
  each kind, not across them, and a security entry may be written while
  an ordinary one is. Who notices: a Logger that relied on the total
  order of entries, or one that is not safe for concurrent use (a
  `slog.Handler` must already be, so `NewSlogLogger` loggers are not
  affected). Migration: make the Logger safe for concurrent use; order by
  a timestamp or the fields when a total order matters.
- **`sec.Config.OnEvent` is called on a goroutine of its own, after the
  call that made the event.** Each `sec.Endpoint` queues its security
  events and tells them to `OnEvent` in order on the Endpoint's own
  goroutine for security events. That goroutine is apart from the
  Logger's and the Metrics': no log entry or Metrics call takes the
  queue's room or runs before the events. The queue holds 256 events
  (`sec.EventQueueLength`); one that finds it full is dropped and counted
  in the new `Endpoint.DroppedSecurityEvents`, and so is the event of an
  `OnEvent` that ends its goroutine (`runtime.Goexit`). An IEC 104
  server tells the events of its connections that do not carry an
  association yet (what their key management reports until a message
  authenticates them) on one queue per redundancy group instead, with one
  goroutine: it holds 256 events, at most 32 of them from the connections
  of one source (an IPv4 address or an IPv6 /64 prefix; those without one
  are one source), and the new `Server.DroppedSecurityEvents` counts what
  it drops. Those events never take the room or the goroutine of a kept
  association's, and however many connections there are, the `OnEvent`
  calls running at once and the events waiting are bounded by the kept
  associations and the groups. Each queue keeps its order, not both
  together: an event reported before a message authenticated a connection
  may be told after later ones of its association, and `OnEvent` of one
  Endpoint may run on both goroutines at once. The server accounts the
  lane of an association once it is kept; an association that is not kept
  leaves nothing with the server. Before,
  `OnEvent` ran on the goroutine that called the Endpoint, before the
  call returned: on an IEC 104 client or server, the link's own
  goroutine. While it blocked, that link received, acknowledged, timed
  and sent nothing: `Server.Broadcast` waited for that session until its
  context ended and the sessions after it were not served,
  `Session.Close` waited for it, and a client's link stopped answering
  test frames. An `OnEvent` that ended its goroutine ended that session
  or closed that client; now it loses that event, counted, and the
  connection goes on. Who notices: an application that reads what
  `OnEvent` recorded right after the call that made the event returns
  (it may not be told yet); one whose `OnEvent` relied on running on the
  Endpoint's caller; one whose `OnEvent` is not safe for concurrent use.
  `OnEvent` may now run at the same time as the application's other
  callbacks (the Logger, the Metrics, the handlers), as calls of the
  Endpoint and, on an IEC 104 server, as itself for one Endpoint, and
  must be safe for that. Migration: make `OnEvent` safe for
  concurrent use; to have every event made so far, call
  `FlushObservations` of the IEC 104 client or server, or
  `Endpoint.FlushSecurityEvents`, with a context that bounds the wait;
  read `DroppedSecurityEvents` of the Endpoint and of the IEC 104 server
  to see what was lost. A client or server
  accounts the calls of `OnEvent` of its endpoints with those of the
  Logger and the Metrics: no close waits for them, and one still running
  when the close completes is counted in `AbandonedTotal`, and in
  `Abandoned` until it returns. The save of the association
  (`KeyStore.Save`) is unchanged: the call that staged it waits for it at
  most `SaveTimeout`, whatever `OnEvent` does.

### Added

- `DroppedObservations` on every client, server and group (log entries
  and Metrics calls dropped at a full queue), and `DroppedLogEntries` on
  the link stations (`link.Balanced`, `link.Primary`, `link.Secondary`).
  Both are cumulative totals.
- `DroppedSecurityLogEntries` on every client, server and group: the
  security entries dropped at their full queue (256), a cumulative total
  apart from `DroppedObservations`. Tests (OBS-R03):
  `iec104/e2e.TestSecurityEntriesPassAFloodOfOrdinaryOnes` (the Logger
  held on an ordinary entry, more than 1024 ordinary entries driven by a
  controlling station's traffic: an authorizer's refusal and a TLS
  certificate refusal still reach the Logger, no security entry is
  dropped, ordinary ones are counted), `TestSecurityFloodLeavesOrdinaryEntries`
  (the Logger held on a security entry, 300 refused requests: 43 security
  entries dropped and counted, ordinary entries written on, none
  dropped), `TestCloseWithBothLoggerLanesHeld` (`Close` and `Shutdown`
  return at once; `Abandoned` 2 and `AbandonedTotal` 2 while both are
  held, 0 and 2 after). Each fails before the change: the refusal is
  never written, the ordinary entries are not written, the close test
  never sees the security call.
- `FlushObservations(ctx)` on every client, server and group, and
  `FlushLogEntries(ctx)` on the link stations: it returns nil once every
  entry and Metrics call queued before it has been made, or dropped and
  counted, and `ctx.Err()` when `ctx` ends first. It works after `Close`.
  While it waits it holds no lock of the station and takes no goroutine
  of the protocol; a call that does not return is waited for only until
  `ctx` ends, and a Flush that `ctx` ends changes no count. No goroutine
  of this module calls it. Called from a Logger or Metrics method it
  returns the new `iec60870.ErrFlushFromObserver` at once: the calls run
  in order on their goroutines, so the flush would wait for itself. It
  waits for the security entries too.
  Tests: `iec104/e2e.TestFlushObservationsLeavesTheLinkRunning` (the
  link engine of the side whose Metrics are held, server and client,
  goes on exchanging more than k I-frames each way, acknowledging them
  and exchanging test frames past t3 within t1 during the Flush),
  `TestFlushObservationsAbandonedAtItsContext` (no goroutine left, counts
  unchanged), `TestFlushObservationsAfterClose`,
  `TestFlushObservationsFromAnObserver`, `TestGroupFlushObservations`,
  `iec101/e2e.TestFlushObservationsAfterCloseOfASerialClient`,
  `link.TestFlushLogEntries`, `internal/lane.TestWait`,
  `TestWaitFromLane`.
- `sec.EventQueueLength` (256), `sec.Endpoint.DroppedSecurityEvents` and
  `sec.Endpoint.FlushSecurityEvents(ctx)`: the bound of an Endpoint's
  queue of security events, the events dropped at it or lost to an
  `OnEvent` that ended its goroutine (a cumulative total), and a wait for
  the events queued before the call, bounded by `ctx`, as
  `FlushObservations` is. `FlushObservations` of an IEC 104 client or
  server waits for the events of its endpoints too. Tests:
  `sec.TestSecurityEventQueueBound` (`OnEvent` held, 300 refused
  requests: the calls go on, the events past the bound are dropped and
  counted, the queued ones are told in order after the release),
  `TestFlushSecurityEventsFromOnEvent`, `TestOnEventGoexitLeavesTheSaveFenceUp`
  (an `OnEvent` that ends its goroutine while `KeyStore.Save` hangs: the
  key change waits `SaveTimeout`, a further key change is discarded with
  `ErrKeyStoreUncertain` until the save returns, and the events are
  counted), `TestC8OnEventThatBlocksLeavesTheStateReadable`.
- `Server.DroppedSecurityEvents` (IEC 104): the security events of
  connections that do not carry an association yet that the queue of
  their redundancy group dropped, past its 256 events or past the 32 of
  their source, or lost to an `OnEvent` that ended its goroutine.
  `FlushObservations` waits for that queue. Tests:
  `iec104/server.TestLanesOfAssociationsThatAreNotKept` (2000 connections
  that name an AIM and end before a message authenticates them: the
  server's lanes are unchanged, every endpoint the factory made is
  collected and the heap is back within 1 MiB; one kept association adds
  one lane), `TestEventsOfUnboundSessionsAreBounded` (`OnEvent` held, 1001
  such connections of two sources and 1000 more that name a kept
  association: one call runs at a time, the goroutines grow by at most
  2, the events past the queue are dropped and counted, the kept
  association's events are told meanwhile and it drops none, and
  everything is told or counted after the release),
  `TestEventsOfUnboundSessionsBySource` (one source's events past 32 are
  dropped while another source's are told; those without an address are
  one source). Each fails when those events are on the lanes of their
  associations and the server accounts every endpoint its factory makes
  (2003 lanes, 2000 endpoints still reachable, 1000 calls at once, 1001
  goroutines, 680 events dropped by the kept association, 400 events of
  one source told).

### Fixed

- **IEC 104 server: `Broadcast` no longer waits for a Metrics method that
  blocks.** Before, a Metrics method that blocked on one session's frame
  held that session's link, and `Broadcast` waited for it until its
  context ended; the sessions after that one were served only then. The
  wait for a session's send window is unchanged: a session whose window
  of k unacknowledged frames is full still holds `Broadcast` until its
  controlling station acknowledges, the context ends or the session
  times out (t1). Test: `iec104/e2e.TestBroadcastWhileMetricsAreHeld`;
  it fails at v0.23.0.
- **IEC 104: a `sec.Config.OnEvent` that blocks no longer holds the
  link.** `Broadcast` reaches every session while the `OnEvent` of one
  association is held, `Session.Close` and `Close` return at once, and a
  client's link goes on confirming commands, delivering data and
  answering test frames. Tests: `iec104/e2e.TestBroadcastWhileOnEventHeld`
  (four secured sessions, each association held in turn on a session key
  change) and `TestLinkContinuesWhileOnEventHeld`; both fail before the
  change.

---

## v0.23.0

**Date:** 2026-12-05
**Previous release:** v0.22.0

A minor release of how the stations close while application code or the
transport's `Close` blocks, and of how an IEC 104 group's switchovers
wait for each other. gorelease against v0.22.0 reports no API change.

### Fixed

- **IEC 104 client, group and server: `Close` from the Dialer, or from
  the Logger on the goroutine of `Serve`, returns at once.** The close
  completes when that call has returned, as for every other callback.
  Before, `Close` from the Dialer (at `Connect`, at a reconnect or in a
  group's dial) waited for the goroutine that called it. `Close` from the
  Logger's entries on `Serve`'s goroutine did the same. Both waited
  without end. Tests:
  `iec104/e2e.TestCloseFromTheDialer` (Connect, reconnect, group) and
  `TestCloseFromTheServeLogger`. Each fails at v0.22.0.
- **IEC 104 group: a `Switchover` waits for another switchover, or for
  a failover under way, only until its context ends.** It then returns an
  error wrapping the context's error. Before, the group held a lock across
  the STOPDT and STARTDT of a switchover, and that wait was bounded only by
  the first caller's context. While the active connection's link engine
  ran application code (Metrics, the Logger), every later `Switchover` and
  the failover waited without a bound. So did the end of `Close`. The
  close no longer waits for the switchover. Test:
  `iec104/e2e.TestSwitchoverWaitsForAnotherOnlyUntilItsContextEnds`. It
  fails at v0.22.0.
- **Serial stations: `Shutdown(ctx)` returns when `ctx` ends, and `Close`
  at the drain timeout, also while the transport's `Close` blocks.** The
  iec101, iec102 and iec103 clients and servers now close the transport
  on a goroutine of their own that the close waits for within its bound,
  as for a callback; it is not counted in `ShutdownError.Running`. The
  station's context is cancelled, and waiting requests fail, before
  that, on the caller. `Close` from the transport's `Close` returns at
  once. Before, the transport's `Close` ran on the caller of `Close` or
  `Shutdown` before any wait, so a `Close` that blocked held both without
  a bound, and `Close` from it did not return. Tests:
  `iec101/e2e.TestSerialShutdownIsBoundedWhileTheTransportCloseBlocks`,
  `TestSerialCloseFromTheTransportClose` (client and server, both modes);
  each fails at v0.22.0.
- **Link stations: a transport `Close` that panics is logged and returned
  as the error of the first `Close`.** Later `Close` calls return nil.
  Before, the panic ended the process. Test:
  `iec101/e2e.TestSerialTransportCloseThatPanics`; it fails at v0.22.0.

---

## v0.22.0

**Date:** 2026-12-05
**Previous release:** v0.21.0

A minor release of how the stations end when application code does not
return, of the `sec` Endpoint's key store saves, and of the IEC 101
client's requests. gorelease against v0.21.0 reports only additions (the
drain-timeout settings and the abandoned-callback counts); two behaviours
change as listed under Breaking.

### Breaking

- **An IEC 101 request whose frame a link response refused is held.**
  Old: a NACK, "link service not functioning" (14) or "not implemented"
  (15) in answer to the user data of a request returned an error wrapping
  `telecontrol.ErrNotSent`, and the request was not held. New: the error
  wraps the link error (`link.ErrNack`, `link.ErrNotFunctioning`,
  `link.ErrNotImplemented`) without `telecontrol.ErrNotSent`, and the
  request is held until its answer or `Config.AbandonTimeout`, like a
  request whose confirmation did not come. FT1.2 responses carry no frame
  count bit, so a refusal that arrives after the frame went out may answer
  an earlier message while the station took this frame and confirms it
  next. Who notices: applications that repeat an IEC 101 command at once
  after a link refusal; an identical command now returns an error wrapping
  `telecontrol.ErrBusy` and `telecontrol.ErrPending` until the first one's
  answer or the abandon timeout. A request held back by data flow control
  before its frame went out (`link.ErrDataFlow`) still wraps
  `telecontrol.ErrNotSent`. Migration: do not repeat a request whose
  error does not wrap `telecontrol.ErrNotSent`; its outcome comes through
  the Handler and `Config.OnEnded`, as for a request that ended at its
  deadline (see [docs/upgrading.md](docs/upgrading.md)). The
  documentation of `link.ErrNack`, `link.ErrNotFunctioning`,
  `link.ErrNotImplemented` and of the client's request methods says so.
  Test:
  `iec101/e2e.TestLinkRefusalAfterTheWriteHoldsTheRequest` (both modes);
  it fails on v0.21.0.
- **`Close` of every client, server and group waits for the
  application's callbacks at most a drain timeout, 5 s by default
  (`iec60870.DefaultDrainTimeout`); so does `Shutdown`, whatever its
  context.** Before, `Close` and `Shutdown(context.Background())` waited
  for a callback that did not return (a Handler, a state, switch or start
  handler, an Observer, an Authorizer, the accept filter, Metrics on the
  link engine) without end. Past the drain timeout they now return an
  `*iec60870.ShutdownError` that counts the callbacks still running and
  wraps `context.DeadlineExceeded`; the close goes on and completes when
  those callbacks have returned. The callbacks left running are counted:
  `Abandoned()` while they run, `AbandonedTotal()` in all, on every
  client, server and group. There is no setting that makes the wait
  unbounded. Who notices: an application whose callback is still running
  5 s into `Close`. Its `Close` returns a non-nil error, where it returned
  nil (or the transport's error), and that callback can still be running
  after `Close` has returned. Migration: give the callbacks the time they
  need with `Config.DrainTimeout` (iec101, iec102, iec103) or
  `WithDrainTimeout` (iec104 client, group and server), and treat a
  `*iec60870.ShutdownError` from `Close` as "closed, with callbacks left
  running". See [docs/upgrading.md](docs/upgrading.md).

### Added

- `iec60870.DefaultDrainTimeout`. Drain-timeout settings:
  `Config.DrainTimeout` on the iec101, iec102 and iec103 clients and
  servers, and `WithDrainTimeout` on the iec104 client (also for a group)
  and server. `Abandoned` and `AbandonedTotal` on every client, server and
  group.

### Fixed

- **`sec`: an `OnEvent` that ends its goroutine (`runtime.Goexit`) leaves
  the save of the association settled.** The save that the same call of
  the Endpoint started is now awaited in a deferred call, at most
  `Settings.SaveTimeout`, also when `OnEvent` ends the goroutine: once
  `KeyStore.Save` has returned, the next key change is taken; one that
  does not return within the bound is reported as for any other save
  (`Status().StoreUncertain`, `Status().SavesAbandoned`,
  `KEY_STORE_UNCERTAIN`) and reconciled when it returns. Tests:
  `sec.TestC10EventHandlerThatEndsItsGoroutine`,
  `TestC10EventHandlerThatEndsItsGoroutineWhileTheSaveHangs`; both fail
  on v0.21.0.

- **IEC 104 client and group: a callback that ends its goroutine
  (`runtime.Goexit`) stops the client or the group, as a panic does.**
  The client is told "disconnected" with an error wrapping
  `iec104.ErrClosed` and `iec104.ErrCallbackExited` that names the
  callback, the entry is logged at Error ("callback ended its goroutine"),
  and `Close` returns. Before, a switch handler that did so ended the
  process with `fatal error: sync: unlock of unlocked mutex`; a state or
  ended handler left the notices undelivered and `Close` waiting without
  end; a Handler left its queue undrained, so the link stopped
  acknowledging once 256 ASDUs waited and `Close` did not return; a start
  handler left the client without a start handler for later connections;
  a Dialer or `tls.Config` callback at `Connect`, at a reconnect or in a
  group's dial left the dial marked as running, so the client or the
  group never dialed again, and a handshake's connection open. Tests:
  `iec104/client.TestCallbackThatDoesNotReturnNormally`,
  `TestTLSCallbackThatDoesNotReturnNormally`,
  `TestSwitchHandlerThatDoesNotReturnNormally` (each now with a Goexit
  case), `TestHandlerThatEndsItsGoroutineWithMoreQueued`,
  `TestDialerThatEndsTheReconnectLoop`,
  `TestGroupDialerThatEndsItsGoroutine`; each Goexit case fails at
  v0.21.0.
- **IEC 104 server: an `Observer.Connection` (or the Logger) that ends its
  goroutine while it reports connections refused at the admission bound
  no longer ends those reports.** The refusals counted meanwhile are
  reported on a new goroutine, and later ones start one as before. Before,
  every later `RejectAdmissionLimit`, `RejectAddressLimit` and
  `RejectSessionLimit` was counted but never reported again for the
  server's life. Test:
  `iec104/e2e.TestRejectionsReportedAfterAnObserverEndsItsGoroutine`; it
  fails at v0.21.0.
- **Servers: the Authorizer's error is read inside the containment of
  application code.** Whether it selects a `Refusal` is found with at most
  64 errors of its tree looked at, and a panic in its `Unwrap` or `As` is
  logged; either way the request is refused with the default answer
  (it was refused already). Before, a panic in its `Unwrap` or `As` was
  not contained, and an `Unwrap` cycle held the station's goroutine for
  good.
  Tests: `TestAuthorizerErrorThatDoesNotUnwrap` in `iec101/server`,
  `iec102/server`, `iec103/server` and `iec104/server`;
  `internal/callback.TestAs`.

### Consumers

- **iec60870ctl** (v0.18.0): classifies `link.ErrNack`,
  `link.ErrNotFunctioning` and `link.ErrNotImplemented` by the link error
  (`internal/iec101ctl/iec/errors.go:41`), not by
  `telecontrol.ErrNotSent`, so its exit codes are unchanged; it sends
  each command once. It sets `sec.Config.OnEvent`
  (`internal/iec104ctl/station/security.go:36`,
  `internal/iec104ctl/iec/security.go:246`); neither ends its goroutine.
  Its simulated stations close with `Close` and return its error
  (iec103ctl `station.Run`, iec104ctl `Station.Close`); their handlers
  return promptly, so the drain timeout is not reached and the error is
  unchanged.
  No change needed beyond the bump.

---

## v0.21.0

**Date:** 2026-12-05
**Previous release:** v0.20.1

A minor release of the IEC 101 client's requests at the loss of the link.
A request whose frame went out but whose link exchange failed stays held
like any other request that ended without its answer, and a request that
was never transmitted is told apart from one that may have reached the
station. gorelease against v0.20.1 reports compatible additions only
(`telecontrol.ErrNotSent`, `telecontrol.NotSent`); behaviours change as
listed under Breaking. See [docs/upgrading.md](docs/upgrading.md).

### Breaking

- **IEC 101 client: a request whose link exchange failed after its frame
  went out is held.** When the station did not acknowledge the user data
  through all of `Link.Retries` (`link.ErrTimeout`), the request returned
  that error and was forgotten, although the station may have taken it:
  its confirmation, sent after the link was initialized again, was taken
  by the next request of the same kind (same type, object address, common
  address, command state and select/execute bit), as that request's
  answer, also when the station refused that one. The request now returns
  an error wrapping `iec101.ErrLinkDown` and the link error, and is held
  until its answer, the abandon timeout (`Config.AbandonTimeout`) or the
  close; meanwhile a request of the same kind returns `ErrBusy` and
  `ErrPending`, and `Config.OnEnded` is told of its outcome. A refusal by
  the station's link layer (`link.ErrNack`, `link.ErrNotFunctioning`,
  `link.ErrNotImplemented`) or user data held back by data flow control
  (`link.ErrDataFlow`) is not held: nothing was taken. Who notices: code
  that repeats a command at once after a link failure. Migration: repeat
  after the ended event or the abandon timeout; after an unknown outcome
  read the state of the process first.
- **IEC 101 client: a request whose user data waits for the link when the
  link goes down returns `iec101.ErrLinkDown` at once.** It waited until
  its deadline (`Config.RequestTimeout`, 10 s by default), returned the
  context's error and was held, although it was never sent. It now
  returns when the link goes down, with an error wrapping
  `iec101.ErrLinkDown` and `telecontrol.ErrNotSent`, and is not held.
- **IEC 101 client: a request whose context had ended before it was made
  is not sent.** It could be handed to the link and transmitted, and was
  held. It now returns an error wrapping its context's error and
  `telecontrol.ErrNotSent`, is not held, and `Config.OnEnded` is not told
  of it.
- **`telecontrol.Requester` holds a request whose `Send` fails unless the
  error wraps the new `telecontrol.ErrNotSent`.** Before, it held one only
  when the error wrapped the context's error and forgot every other: a
  transport that fails after it wrote the request may have delivered it.
  Who notices: an application that drives a `Requester` with its own
  `Send`. Migration: wrap the errors of a request that was not
  transmitted, or that the station's link layer refused, with
  `telecontrol.NotSent`; the message stays the error's.

  ```go
  r := telecontrol.Requester{Send: func(ctx context.Context, a *asdu.ASDU) error {
      if !linkUp() {
          return telecontrol.NotSent(errLinkDown) // never transmitted
      }
      return transmit(ctx, a) // may have reached the station: held on error
  }}
  ```

### Added

- `telecontrol.ErrNotSent` and `telecontrol.NotSent`: the mark of a
  request that was not transmitted, or that the station's link layer
  refused.

### Tests

- `iec101/e2e`: `TestTransmittedRequestHeldWhenItsLinkExchangeFails`
  (unbalanced, a raw station that loses its acknowledgements and then
  sends the late confirmation) and
  `TestTransmittedRequestHeldWhenItsLinkExchangeFailsBalanced` (this
  module's server on a line that loses its acknowledgements): at v0.20.1
  the second command returns nil, taking the first one's confirmation.
  `TestRequestQueuedAtLinkDownFailsPromptly`: at v0.20.1 the request
  returns after 10 s and is held. `TestRequestWithEndedContextIsNotSent`,
  `TestRequestQueuedAtCloseIsNotSent`; `iec101/client`:
  `TestSentClassifiesTheLinkExchange` (every link error of a taken request).
- `iec101/e2e`: a request with an ended context is not sent and no
  longer tells OnEnded. The OnEnded tests make their command again while
  it was not sent (`ErrNotSent`), and `TestEndedCommandsReported` leaves
  its step command for `Close` by cancelling it after the station took
  it.

### Consumers

- otfabric/iec60870ctl v0.17.0 (pins v0.20.0), iec101ctl:
  `internal/iec101ctl/iec/errors.go` classifies `link.ErrTimeout` before
  `iec101.ErrLinkDown`, so a request whose link exchange failed keeps its
  class (link timeout) and stays fatal (`Fatal`). A request queued when
  the link goes down now maps to `CodeLinkDown` at once and is fatal,
  where it was a request timeout after 10 s and not fatal: the read over
  a list of object addresses (`interrogate.go`) and the scan over common
  addresses (`scan.go`) stop there with the link-down error instead of
  going on to the next item. Their items are of different kinds (other
  object or common address), so a held request does not make the next
  one busy. No change is needed; the bump is a PR of its own.

---

## v0.20.1

**Date:** 2026-12-05
**Previous release:** v0.20.0

Fixes of the serial servers and the IEC 104 client. The API is unchanged.

### Fixed

- iec101 server (both modes) and iec103 server: a frame that arrives
  while `New` runs no longer stops the station. `New` starts the link
  before it stores the link station in the server, and the link reads a
  frame that is already waiting at once: a reset of the link or of the
  user process queues the end of initialization (iec101) or the
  identification (iec103), which read the link station before it was
  stored. The station could then stop with an error wrapping
  `ErrClosed`, and the read was not ordered against the store. Every
  method that uses the link station now waits until `New` has stored
  it; the iec102 server, whose link callbacks do not use it, gets the
  same guard. Regression tests `TestFrameWhileNewRuns` in `iec101/server`
  (both modes), `iec102/server` and `iec103/server`: the iec101 and
  iec103 ones fail at v0.20.0 under `-race`.
- IEC 104 client: a `Connect` that fails after the link is up (STARTDT
  not confirmed, the secure session not established, or the client closed
  meanwhile) no longer waits for the link's callbacks. When the state
  handler held the link's dispatcher (for example in "started"), `Connect`
  returned only once the application released it, also after its deadline
  and after `Close` or `Shutdown` had returned. The link's goroutines stay
  counted, and the close waits for them as before. Regression test
  `iec104/client.TestConnectFailureDoesNotWaitForTheStateHandler` (fails at
  v0.20.0). The same wait made
  `iec104/e2e.TestC11ClientLeavesOnlyTheHeldStateHandler` fail now and
  then (its "Close from the callback" and "Shutdown" cases): a `Connect`
  whose STARTDT failed was left in the link's close.

### Tests

- `iec101/e2e`: the lifecycle tests no longer depend on the order of the
  station's end of initialization and the test's own ASDU, nor on a
  command's answer reaching it before it returns. The client Handler of
  the L10 tests closes on the test's spontaneous ASDU only (the end of
  initialization can reach it after `WaitUp`; new
  `TestL10HandlerGetsEndOfInitialization`), and the OnEnded tests end a
  command the station never answers.
- `iec104/interop.TestClientRedundancy`: the count of ASDUs on the first
  connection is taken once the handler has been given the request's
  answers. `Interrogate`, `Command` and `StopDT` return before the handler
  has them (documented on `Handler`), and the count could miss the end of
  the interrogation's answer.
- `iec104/client.TestOverdueAnswerWithoutReconnect`: waits for the state
  handler to be told of the end. The client changes its state before it
  tells the handler, on its own goroutine, and the check could come in
  between.

---

## v0.20.0

**Date:** 2026-12-04
**Previous release:** v0.19.0

A minor release of how the controlling stations take answers: a
confirmation, termination or data answer is accepted only for the request
it answers. A request that returns without its answer (its deadline, its
result limit, or the end of the link or of the started period after it
was sent) no longer hands that answer to the next request of its kind: it
stays registered until the answer has come, an abandon timeout passed,
the connection ended (IEC 104) or the client was closed, and the
application is told what became of it. In the IEC 104 client an ended
request whose answer is overdue ends its connection. Command
confirmations are compared on the command state and the select/execute
bit as well. gorelease against v0.19.0 reports compatible additions only;
behaviours change as listed under Breaking. See
[docs/upgrading.md](docs/upgrading.md).

### Breaking

New exported identifiers are listed under Added; none is removed or
changed. See [docs/upgrading.md](docs/upgrading.md) for each item.

- **A request returns `ErrBusy` and `ErrPending` while an ended one of its
  kind awaits its answer** (IEC 101, IEC 103 and IEC 104 clients,
  `telecontrol.Requester`). A request that returned without its answer
  stays registered: its late answer reaches the Handler and the new ended
  callback (`Config.OnEnded`, `WithEndedHandler`), counted by
  `StaleDropped`, and is taken by no other request. Meanwhile a request
  whose answers could not be told apart from it (`telecontrol.Conflicting`:
  same type, first object address, and the same common address or the
  broadcast address) returns an error wrapping `ErrBusy` and the new
  `ErrPending`, and so does every request while 64 ended ones are held.
  The abandon timeout (`Config.AbandonTimeout`, `WithAbandonTimeout`,
  `Requester.AbandonTimeout`; default: the request timeout, always
  finite) releases it, counted by `StaleTimeouts`. Who notices: code that
  repeats a timed-out request at once. Migration: repeat after the ended
  event or the abandon timeout; after an unknown outcome read the state
  of the process first.

  ```go
  err := c.Command(ctx, ca, cmd)
  if errors.Is(err, iec104.ErrPending) { // iec101, iec103: telecontrol.ErrPending, iec103.ErrPending
      // An earlier command to this object may still be confirmed.
  }
  ```
- **IEC 104 client: an overdue answer ends the connection.** When an ended
  request's abandon timeout expires while its connection is up, the
  client ends that connection with an error wrapping
  `iec104.ErrConnectionLost` and `iec104.ErrAnswerOverdue`, logged at Warn
  ("answer of an ended request overdue, ending the connection") and
  counted by `Client.StaleTimeouts`: an answer the station sends later
  arrives on a connection no request uses. The end takes the path of a
  lost connection: the ended callback is told first, then the state
  handler; with `WithReconnect` the client connects again, without it it
  stays disconnected and its requests return an error wrapping
  `iec104.ErrNotConnected` and that cause. In a `Group` it is the loss of
  that connection (a switchover to a standby when it was the active one).
  No option turns it off. Who notices: an application whose station
  answers later than the request timeout. Migration: set
  `WithAbandonTimeout` above the station's longest answer time; after a
  reconnect, interrogate before acting on state.

  ```go
  c, err := client.New(addr,
      client.WithRequestTimeout(5*time.Second),
      client.WithAbandonTimeout(30*time.Second),
      client.WithReconnect(client.Reconnect{}),
      client.WithEndedHandler(func(e telecontrol.Ended) { /* outcome */ }),
  )
  ```
- **The end of the link or of the started period holds a request that was
  sent.** It still returns `iec101.ErrLinkDown`, `iec103.ErrLinkDown` or
  `iec104.ErrNotStarted`, but after the link is initialized again, or
  after the next STARTDT on that connection, a request of the same kind
  returns `ErrBusy` and `ErrPending` until the earlier answer arrives or
  the abandon timeout passes: the station may still send it. In the IEC
  104 client the requests held at a switchover stay with the connection
  the group left. A request made while the link is down still returns
  `ErrLinkDown`. Migration: retry after the abandon timeout, or watch the
  late-answer event.
- **`telecontrol.Requester.FailAll` keeps its name but holds the requests
  it fails.** Their answers or the abandon timeout release them; the new
  `Requester.ReleaseAll` releases everything, for a close (the IEC 101
  client calls it there). Migration: a `Requester` driven by the
  application calls `ReleaseAll` where it closes and keeps `FailAll` for
  the loss of the link.
- **Stricter command matching.** A confirmation of a single, double or
  regulating step command completes only the request with the same
  command state and select/execute bit, of a set point only the request
  with the same select/execute bit, of a bitstring command only the
  request with the same bitstring; clock synchronization, delay
  acquisition, read and refusals with an "unknown" cause match by object
  address (`telecontrol.Mirrored` documents the table). All 2024 station
  mirrors in the recorded IEC 104 captures still match, among them 162
  that do not echo the qualifier of command or the set point value. Who notices: a station
  that confirms a command with another state or select/execute bit than
  the request's; that confirmation now reaches the Handler and the
  request ends at its deadline. Migration: none for a conforming station.
- **IEC 103 client: requests whose answers carry no RII or scan number
  hold their kind after they end.** A general interrogation, a time
  synchronization, a request for the list of recorded disturbances (per
  function type) or a disturbance transfer that ends before its answer
  stays registered, as above. `ClockSync` and `DisturbanceList` take
  turns: a concurrent call waits within its context for the one in
  progress (before, both took the first answer). The general
  interrogation and time synchronization after link initialization wait
  for a held one of their kind.
- **IEC 102 client: an ended answer is drained up to its own end.** The
  request after one that ended before its answer was complete polls until
  that answer's termination, refusal, or confirmation or reply (by the
  ended request's rule), not until the first poll without data; when it
  has not ended within `Config.RequestTimeout`, the request fails with
  the new `iec102.ErrUnfinishedAnswer` without being sent, and the next
  one proceeds. Migration: treat `ErrUnfinishedAnswer` like a timeout and
  repeat the request.

### Added

- `telecontrol`: `ErrPending`, `ErrAnswerOverdue`, `MaxAbandoned`,
  `DefaultAbandonTimeout`, `Conflicting`, `type Ended`,
  `Requester.AbandonTimeout`, `Requester.OnEnded`,
  `(*Requester).ReleaseAll`, `(*Requester).StaleDropped`,
  `(*Requester).StaleTimeouts`.
- `iec101/client`: `Config.AbandonTimeout`, `Config.OnEnded`,
  `Client.StaleDropped`, `Client.StaleTimeouts`.
- `iec102.ErrUnfinishedAnswer`; `iec102/client`: `Client.StaleDropped`,
  `Client.StaleTimeouts`.
- `iec103.ErrPending`, `iec103.ErrAnswerOverdue`; `iec103/client`:
  `Config.AbandonTimeout`, `Config.OnEnded`, `type Ended`,
  `MaxAbandoned`, `Client.StaleDropped`, `Client.StaleTimeouts`.
- `iec104.ErrPending`, `iec104.ErrAnswerOverdue`; `iec104/client`:
  `WithAbandonTimeout`, `WithEndedHandler`, `Client.StaleDropped`,
  `Client.StaleTimeouts`.
- IEC 104 client: after a connection ended other than by `Close`, a
  request returns an error wrapping `iec104.ErrNotConnected` and the
  error the connection ended with, until the next connection.

### Fixed

- IEC 101, IEC 103 and IEC 104 clients: an answer that arrives after its
  request ended is no longer taken as the answer to a later request of
  the same kind; a confirmation is accepted only for the exchange it
  answers.
- IEC 104 client: with `WithRetry`, a later attempt no longer takes the
  answer of an earlier one; it waits for that one's release, and after a
  connection end for the reconnect, within its context.
- IEC 104 client: file transfers to the same address conflict whatever
  their type, so one transfer cannot take another's answers.
- IEC 101 and IEC 104 clients: a request to the broadcast address and an
  addressed one of the same type and object are no longer outstanding
  together (one confirmation completed both).
- IEC 102 client: a station that answered a poll without data in the
  middle of an answer it was still building had the rest of an ended
  request's answer returned as part of the next request's answer; a
  request the station's link layer refused (NACK, link service not
  functioning or not implemented) no longer makes the next request drain
  an answer that was never under way.
- IEC 103 client: a late time synchronization answer, list of recorded
  disturbances or measurands of an ended general interrogation were
  taken for the next request of that kind; the RII or scan number of a
  request whose answer is still awaited is no longer reused.

### Tests

Fail at v0.19.0 (run with the v0.19.0 code, stubs for the new
identifiers) and pass now:

- `iec104/e2e.TestDelayedAnswersStayWithTheirRequest`: plain, HMAC and
  AEAD (`WithSecurity`), each with an order-preserving delay of the
  station's answers beyond and within request timeout plus abandon
  timeout. Beyond: the connection ends with `ErrAnswerOverdue`, no later
  request completes with an old answer, the ended event reports the
  unknown outcome, and with `WithReconnect` the next request succeeds.
- `iec104/e2e.TestConfirmationOwedAcrossStopDT`: a set point confirmed in
  the next started period does not complete a later set point to the
  same object (at v0.19.0 set point 28 completed with the confirmation of
  18).
- `iec104/internal/capture.TestRecordedMirrors`: every recorded station
  mirror (2024) still matches its request, and none of them is taken for
  one of 1326 other commands (a late ON for OFF, a Select for an
  Execute); `iec101/internal/capture.TestRecordedMirrors` likewise for
  the IEC 101 captures.
- `iec101/e2e.TestLateAnswerNotTakenByNextRequest`,
  `TestConfirmationAcceptedOnlyForItsCommand`,
  `TestEndedHeldAcrossLinkReinit` (both modes).
- `iec103/client.TestLateTimeSyncAnswerNotTakenByNext`,
  `TestRestOfEndedInterrogationStaysOut`.
- `iec102/client.TestIdenticalRequestAfterAnAbandonedOne`,
  `TestAbandonedAnswerPacedPastTheDeadline`,
  `TestAbandonedAnswerWithAGapIsNotTaken`, `TestUnfinishedAnswerBound`.

Further:

- IEC 104 client: `TestRetryWaitsForEarlierAttempt`,
  `TestOverdueAnswerEndsTheConnection`, `TestOverdueAnswerWithoutReconnect`,
  `TestEndedRequestsHeldAcrossStartedPeriods`,
  `TestWaitingRequestHeldAtStopDT`,
  `TestGroupSwitchoverKeepsEndedRequestsWithTheirConnection`,
  `TestFileTransfersConflict`.
- IEC 103 client: `TestEndedHeldAcrossLinkReinit`,
  `TestFailedByLinkDownHeld`, `TestTimeSyncsTakeTurns`,
  `TestInitInterrogationAfterHeld`, `TestEndedCommandOutcome`.
- `telecontrol`: `TestEndedCommandWaitsForItsConfirmation`,
  `TestEndedInterrogationTakesTheRestOfItsAnswer`, `TestEndedRequestRelease`,
  `TestMirroredCommands`, `TestOnEnded`; `FuzzDispatch` now checks that
  only ended requests are left, until `ReleaseAll`.

### Documentation

- LIMITATIONS.md and docs/iec104/LIMITATIONS.md: what is matched per
  type, how ended requests are held and released, the residual of the
  serial clients (an answer later than the request timeout plus the
  abandon timeout), and that the application reads the state again after
  an unknown outcome.
- docs/upgrading.md: v0.20.0, with migration examples.
- docs/iec104/ARCHITECTURE.md (request matching), TESTING.md (L7),
  ERRORS.md and docs/api.

---

## v0.19.0

**Date:** 2026-12-04
**Previous release:** v0.18.0

A minor release of how the stations complete a close: no goroutine of the
library waits for another one any more, so a `Close` from a callback or a
`Shutdown` that stops waiting leaves only the goroutines still inside the
application's callbacks, and the one that returns last completes the
close. The IEC 104 client's start handler runs one call at a time.
gorelease against v0.18.0 reports five compatible additions and no
incompatible change; behaviours change as listed under Breaking. See [docs/upgrading.md](docs/upgrading.md).

Policy 1.8 (otfabric/engineering, CONC-R01 and CONC-R02): this release
closes IEC104-6 (C11: after `Close` or `Shutdown` returns with a callback
held, only that callback's goroutine is left, and none after it returns)
and bounds IEC104-16(c) (C6: start handlers that ignore their context no
longer accumulate across reconnects). TESTING.md has the callback matrix
C1 to C12 for every type, C8 included.

### Breaking

Behaviour only; no exported identifier changes or is removed. See
[docs/upgrading.md](docs/upgrading.md).

- **IEC 104 client: one start handler call at a time.** The call for a
  connection established while the call for an earlier one is still
  running waits for it and then runs on the same goroutine; a newer
  connection's call replaces an older waiting one, and a waiting call
  whose connection has ended by then does not run. Such calls are logged
  at Warn and counted by `Client.StartHandlerSkipped`. Before, every
  reconnect started a call of its own, so a start handler that did not
  return when its context ended left one goroutine per reconnect. Who
  notices: a start handler that ignores its context (its calls for later
  connections are delayed or skipped), or one that relied on running
  concurrently with the call for an earlier connection. A start handler
  that returns when its context ends is called for every connection, in
  order, as before. Consumers: iec60870ctl (`iec104ctl monitor`, pinned at
  v0.12.1) passes the context to `Interrogate`, which returns when it ends:
  unaffected.
- **Where the close completes.** StateClosed (serial stations) and
  "disconnected" (IEC 104 client) after a `Close` from a callback or a
  `Shutdown` whose context ended are now told on the goroutine of the
  callback that returns last, or on the caller of `Close` when no callback
  is running, instead of on a goroutine the library started to wait. The
  calls stay one at a time and in order, StateClosed last; a `Close` or
  `Shutdown` from that call returns at once. In the IEC 104 server and
  client, `OnClose` of a connection that is closed with nothing left to
  deliver runs on the goroutine that closes it.
- **IEC 104 server: `Close` from the accept filter (`WithAccept`), the TLS
  handshake callbacks or `Observer.Connection` for a rejection returns at
  once.** Before, it waited for the server's other callbacks, like a
  `Close` from outside; it now behaves as a `Close` from any other
  callback of the server.
- **Waits for a state notification end with the close.** A request of the
  iec102 client waits for `OnState` to be told the change it made only
  until its context ends or the client is closed (before: until `OnState`
  returned). `Connect`, `StartDT`, `StopDT` and `Switchover` of the IEC 104
  client stop waiting for a notification that another goroutine delivers
  when the client is closed, and `Connect` that finds the client closed no
  longer waits for the connection's callbacks.

### Added

- `link.Config.OnStopped func()`: called once, on the last of the
  station's goroutines, when the station has stopped.
- `Shutdown() error` on `link.Primary`, `link.Secondary` and
  `link.Balanced`: stops the station as `Close` does without waiting for
  its goroutines.
- `iec104/client.Client.StartHandlerSkipped() uint64`: the calls of the
  start handler that did not run because the call for an earlier
  connection had not returned.

### Fixed

- `Close` from a callback and `Shutdown` whose context ended no longer
  leave a goroutine of the library waiting for the callbacks: one per
  station, plus a closer and a watcher per connection in the IEC 104
  server, a closer in the IEC 104 client and group, and the closer of
  `Shutdown` (`internal/lifecycle.Tail`).
- iec102 client: a request no longer waits for an `OnState` that does not
  return past its context or the close.

### Tests

Each C11 and C6 test fails at v0.18.0 (run with the v0.18.0 code): there
the close leaves one to four library goroutines, and ten reconnects leave
ten start handler calls running.

- C11: `TestC11ServerLeavesOnlyTheHeldCallback` and
  `TestC11ClientLeavesOnlyTheHeldCallback` in `iec101/e2e` (both modes),
  `iec102/e2e`, `iec103/e2e` and `iec104/e2e`;
  `iec104/e2e.TestC11ClientLeavesOnlyTheHeldStateHandler`,
  `TestC11GroupLeavesOnlyTheHeldSwitchHandler`. Each holds a callback that
  the close does not call, closes with `Shutdown` and an ended context,
  with `Close` from the held callback, and (IEC 104 server and group) with
  `Close` from another callback, and checks in a `testing/synctest` bubble
  with `leakcheck.Abandoned` that exactly the held callback's goroutine is
  left, and none after its release.
- C6: `iec104/client.TestC6StartHandlerCallsAreBoundedAcrossReconnects`,
  `TestC6StartHandlerThatReturnsIsCalledForEveryConnection`.
- C8: `iec104/e2e.TestC8ClientStateHandlerHeldDuringStart`,
  `TestC8GroupSwitchHandlerHeld`, `TestC8ServerObserverHeldWhenAConnectionOpens`,
  `sec.TestC8OnEventThatBlocksLeavesTheStateReadable`,
  `TestC8ClientOnStateHeldWhenTheLinkComesUp` in `iec101/e2e`, `iec102/e2e`
  and `iec103/e2e`.
- C3: `TestC3CallbacksCallTheOtherStation` in `iec101/e2e`, `iec102/e2e`,
  `iec103/e2e` and `iec104/e2e`.
- The new close paths: `link.TestShutdownAndOnStopped` (each kind;
  `Close` and `Shutdown` from `OnStopped`), `TestLinkOnStoppedOfBothStations`
  in `iec101/e2e`, `iec102/e2e` and `iec103/e2e`,
  `iec104/server.TestCloseReturnsTheListenersError`, `TestWhenEndedRunsOnce`,
  `iec104/client.TestCloseFinishesBehindAnotherNotifier`,
  `TestCloseFailsARequestLeftWithoutALink`, `TestGoBoundAfterClose`,
  `TestNotifyWaitEndsWithTheClose`,
  `iec104/internal/link.TestDispatcherGoexitWithTheEndQueued`;
  `internal/lifecycle.TestTailLastReleaseFinishes`, `TestTailGo`,
  `TestCloser`, `TestCloserBeginFinishesInline`;
  `internal/callback.TestInside`.

### Documentation

- ARCHITECTURE.md and docs/iec104/ARCHITECTURE.md: how the close
  completes, and a table of every callback (goroutine, overlap, context,
  capacity, what `Close` waits for and `Shutdown` abandons, reconnects).
- TESTING.md: the callback matrix C1 to C12 for every type, with n/a and
  its reason where a row does not apply.
- API.md (link `Shutdown`, `OnStopped`), docs/iec104/API.md
  (`WithStartHandler`, `StartHandlerSkipped`), docs/upgrading.md, docs/api.

---

## v0.18.0

**Date:** 2026-12-04
**Previous release:** v0.17.0

A minor release that adds `Shutdown(ctx)` to every client and server: a
close whose wait for the application's callbacks is bounded by a
context. No behaviour of an existing identifier changes.

Policy 1.8 (otfabric/engineering, CONC-R01 and CONC-R02): this release
adds the `Shutdown(ctx)` of IEC104-6 of the policy 1.8 review, with the
accounting of the callbacks it stops waiting for. IEC104-6 stays open
until a following release: when `Shutdown` returns before a callback, a
goroutine of the library still waits for that callback (one per station,
and in the IEC 104 server the connection's), and C11 allows only the
callback's own goroutine; the same holds for `Close` called from a
callback. The policy pin stays at 1.7.

### Added

- `Shutdown(ctx context.Context) error` on `iec101/client.Client`,
  `iec101/server.Server`, `iec102/client.Client`, `iec102/server.Server`,
  `iec103/client.Client`, `iec103/server.Server`, `iec104/client.Client`,
  `iec104/client.Group` and `iec104/server.Server`. It closes as `Close`
  does and returns what `Close` returns; when `ctx` ends first, it returns
  an `*iec60870.ShutdownError` and logs it at Warn, and the close goes on
  and completes when the callbacks still running return. Called from a
  callback it returns at once, as `Close` does.
- `iec60870.ShutdownError`: `Running`, the number of the application's
  callbacks still running when the context ended, and `Err`, the
  context's error, which it wraps. The callbacks counted are those of the
  station's options or Config (handlers, state, start and switch handlers,
  authorizers, accept filter, `Dialer`, `Metrics` hooks, the callbacks of
  the `tls.Config`, `TLSCertPolicy`, `sec.Config.OnEvent`) and the link's
  `OnFrame` and `OnDiscard`; the logger is not counted.

### Tests

Each fails at v0.17.0, which has no `Shutdown`, and is listed in TESTING.md.
The C11 tests hold a callback that the close itself calls, cancel the
context, expect a `ShutdownError` counting 1 and wrapping
`context.Canceled`, and check for leaked goroutines after the callback is
released.

- C11: `TestC11ShutdownAbandonsAHeldCallback` in `iec101/client`,
  `iec101/server`, `iec102/client`, `iec102/server`, `iec103/client` and
  `iec103/server`; `iec104/client.TestC11ClientShutdownAbandonsAHeldCallback`,
  `TestC11GroupShutdownAbandonsAHeldCallback`;
  `iec104/server.TestC11ServerShutdownAbandonsAHeldCallback` and
  `TestC11ServerShutdownCountsAHeldHandler`;
  `iec102/client.TestC11ShutdownCountsAHeldFrameObserver` (a held
  `link.Config.OnFrame`); `internal/callback.TestRunning`,
  `TestShutdown` (one close however often `Shutdown` is called),
  `TestCounted`.
- `iec104/client.TestC5RequestAnsweredWhileTheHandlerIsHeld` waits for the
  Handler's first call instead of checking it once: the Handler runs behind
  its queue and may get it after the request returned.
- C4/L10, `Shutdown` from a callback returns as `Close` does: the
  close-from-callback tests now run with both, `TestL10CallbackClosesSynchronously`
  and `TestC4CloseFromOnStateClosed` (`iec101/e2e`, both modes; the latter
  with `Shutdown` from the `OnState(StateClosed)` that `Shutdown` itself
  causes), `TestCloseFromCallbacksSynchronously` (`iec102/server`,
  `iec103/client`, `iec103/server`), `TestCloseFromHandlerSynchronously`
  and `TestCloseFromOnState` (`iec102/client`),
  `iec104/server.TestOrderingCloseFromServerCallbacks`,
  `iec104/client.TestCloseFromTheStartHandler` and
  `TestReview2GroupCloseFromStateHandler`.

### Documentation

- The `Shutdown` methods, `iec60870.ShutdownError`, `WithStartHandler`
  (start handlers left running are counted); API.md, ERRORS.md,
  OBSERVABILITY.md, ARCHITECTURE.md, TESTING.md, docs/iec104/API.md, docs/api.

---

## v0.17.0

**Date:** 2026-12-04
**Previous release:** v0.16.0

A minor release of the IEC 104 client and of the waits of the IEC 104
stations on application code: the client's Handler no longer holds back
the answers of requests, the methods that report a state change wait for
a handler on another goroutine only within their context, and Close called
from a hook on a connection's protocol goroutine returns. No exported
identifier changes; behaviours change as listed under Breaking. See
[docs/upgrading.md](docs/upgrading.md).

Policy 1.8 (otfabric/engineering, CONC-R01 and CONC-R02): this release
closes IEC104-4 (the IEC 104 part: `Close` from a frame hook; the hooks
stay on the protocol goroutine, documented), IEC104-7, IEC104-8 (the IEC
104 client), IEC104-9 (documented at the Handler), IEC104-13 (documented:
the library sets no deadline on a decision), IEC104-15(a) (hardening)
and IEC104-16(c) (documented) of the policy 1.8 review. IEC104-6
(`Shutdown(ctx)`) stays open; the policy pin stays at 1.7.

### Breaking

Behaviour only; no exported identifier changes. See
[docs/upgrading.md](docs/upgrading.md).

- **IEC 104 client: the Handler runs on a goroutine of its own per
  connection, behind a queue of 256 ASDUs.** The link's dispatcher
  matches each ASDU to the waiting requests first and then queues it, so
  a Handler that blocks no longer holds back the answers that requests on
  other goroutines wait for; once 256 ASDUs wait, the dispatcher waits too
  and the protocol's window stops the station, as before. The Handler
  still gets every ASDU once, in wire order, on one goroutine per
  connection, and "disconnected" is reported after its last call for the
  connection. It runs behind the state handler: "started" and "stopped"
  may be reported, and `StartDT` and `StopDT` return, before the Handler
  has been given the ASDUs received before the change (before, this was
  so only when the Handler was slower than the connection). Who notices:
  code that counted the ASDUs its Handler had got when `StopDT` returned,
  or that relied on the Handler running on the dispatcher, for example on
  a request's caller seeing an ASDU only after the Handler had returned
  for it; nothing in the library did. The request methods still
  fail with `ErrInHandler` from the Handler.
- **IEC 104 client: `Connect`, `StartDT`, `StopDT` and
  `Group.Switchover` wait for a handler on another goroutine only until
  their context ends.** Each returns after its own state change has been
  told to the state handler (and the switch to the switch handler). When
  another goroutine is in that handler, the method now gives up waiting
  when its context ends and returns its own result; the notification is
  delivered after the call in progress. Before, it waited without bound.
  Who notices: code that took the return of `StopDT` (or the others) with
  an ended context as proof that the state handler had seen the change.
  `Close` still waits.
- **Hardening, IEC 104 TLS certificate policy: a decision after t0 at
  establishment refuses.** A `TLSCertPolicy.Revalidate` asked at establishment that
  returns only after its context ended (the connect's t0 passed, or the
  client was closed) refuses the connection with an error that wraps
  `ErrTLSCertificateRefused` and the context's error, whatever it
  returned, as later checks already discarded a late result. Before, a
  late allow was applied. Who notices: a Revalidate slower than t0, whose
  connections are now refused (reported as `TLSCertRefused`, and on a
  server as `RejectTLSCertificate`).

### Fixed

- **`Close` from a frame hook returns.** `Session.Close`, `Server.Close`,
  `Client.Close` and `Group.Close` called from `Metrics.OnFrameSent` or
  `OnFrameReceived`, or from another hook on a connection's protocol
  goroutine (the logger, `sec.Config.OnEvent`), return at once; the
  connection ends when the hook returns. Before, they waited for that
  goroutine, and never returned.

### Tests

Each fails at v0.15.0 and is listed in TESTING.md by row of the callback
matrix.

- C1/C5: `iec104/client.TestC5RequestAnsweredWhileTheHandlerIsHeld`.
- C2: `iec104/client.TestC2StopDTDoesNotOutwaitItsContext`,
  `iec104/client.TestC2SwitchoverDoesNotOutwaitItsContext`.
- C4: `iec104/server.TestC4CloseFromAFrameHook` (session and server),
  `iec104/client.TestC4ClientCloseFromAFrameHook`.
- C7: `iec104/server.TestC7LateAllowAtEstablishmentRefuses`.

### Documentation

- iec104 client `Handler`, `WithStateHandler`, `WithStartHandler`
  (successive start handlers are not waited for: one that ignores its
  context stays running), `Group.Switchover`; `iec104.Metrics` (the frame
  hooks run on the protocol goroutine); server `Handler` (closing another
  session waits for its handler; two that close each other's wait for
  good); the `Authorizer` of the IEC 104 and serial servers (no deadline
  of the library's, and how to bound one); `TLSCertPolicy.Revalidate`.
- docs/iec104/API.md, docs/iec104/ARCHITECTURE.md, SECURITY.md,
  TESTING.md, docs/upgrading.md, docs/api.

---

## v0.16.0

**Date:** 2026-12-04
**Previous release:** v0.15.0

A minor release of the serial stations (`link`, `iec101`, `iec102`,
`iec103`): application callbacks no longer run on the link's reader or
under a lock of the station, a callback that ends its goroutine stops a
client as it already stopped a server, and a command that the link layer
acknowledged but the station never handled is reported at `Close`. The API
changes are additions; behaviours change as listed under Breaking. See
[docs/upgrading.md](docs/upgrading.md).

Policy 1.8 (otfabric/engineering, CONC-R01 and CONC-R02): this release
closes IEC104-10, IEC104-11, IEC104-12, IEC104-14, IEC104-15(b),
IEC104-15(c) and IEC104-16(a, b) of the policy 1.8 review, the serial part
of IEC104-4 (OnFrame under the writer's lock) and of IEC104-8 (the reader of
a balanced iec101 client waiting for the Handler), and the reporting of
iec101 commands dropped at `Close`. The IEC 104 items of that review and
IEC104-6 stay open and are worked on; the policy pin stays at 1.7.

A link acknowledgement means that the controlled station's link layer
accepted the frame, not that the command was executed: only the
confirmation (ACT_CON) says that the station took it. This was so before;
it is now documented (API.md, LIMITATIONS.md) and an iec101 server reports
what it acknowledged and dropped.

### Breaking

Behaviour only; no exported identifier changes or disappears. See
[docs/upgrading.md](docs/upgrading.md).

- **Serial servers call OnState for StateUp on the goroutine that calls
  the Handler** (`iec101/server` in unbalanced transmission,
  `iec102/server`, `iec103/server`). Before, it ran on the link's reader,
  under the lock of `link.Secondary`, before the reset of remote link was
  acknowledged, so a slow OnState held every answer of the link. Now the
  reset is acknowledged at once, `State` reports StateUp, and OnState is
  called after it, before the Handler gets anything received after the
  reset; a slow OnState delays the Handler instead of the link. An
  OnState that ends its goroutine (`runtime.Goexit`) now stops the server
  with `ErrCallbackExited` of its standard (before: `link.ErrCallbackExited`
  of the link). Who notices: an application whose OnState(StateUp) set
  something up that the link's first answers depended on; none of the
  stations' own answers do. Nothing to restore.
- **An ASDU that does not decode is reported off the link's reader**
  (`iec101/server`, `iec103/server`). Its Warn entry and its
  `OutcomeUndecodable` event come from the goroutine that calls the
  Handler, in the order received, and it takes a place in the queue to
  that goroutine: while the queue is full it is refused (NACK with DFC)
  as any user data, where before it was acknowledged. Who notices: an
  `OnRequest` that relied on running on the reader; a peer that sends
  undecodable ASDUs while the station is busy, which now repeats them.
- **`Send` after a transport failure returns an error** (`iec101/server`
  `Send`/`SendClass` and the confirmation helpers, `iec102/server` `Send`
  and the answers, `iec103/server` `Send`). Once the transport failed
  under a server that was not closed, the call returns an error wrapping
  `ErrClosed` (and the transport's error). Before, it returned nil and
  queued for a station that sends nothing any more. Who notices: code that
  checks the error of `Send`; it now learns that the event was not sent.
- **iec101 client: `Send` and `SetDelay` from the Handler return
  `iec101.ErrInHandler` in unbalanced transmission.** The poller that would
  send them waits for room in the Handler's queue, so the call could wait
  for good once 256 ASDUs waited. Before, the call was made and usually
  returned. In balanced transmission nothing changes. What to do: send
  from another goroutine, as the request methods already require.
- **A serial client whose Handler or OnState ends its goroutine
  (`runtime.Goexit`) is stopped** (`iec101/client`, `iec102/client`,
  `iec103/client`): Done is closed and Err wraps `ErrClosed` and
  `ErrCallbackExited`, as for a panic. Before, the goroutine ended and the
  client went on without it: no more ASDUs reached the Handler (or, for
  the poller, nothing was polled), and Err was nil.
- **iec101 balanced client: user data that finds the Handler's queue full
  is refused.** The link's reader, which also takes the answers of the
  requests, no longer waits for room in that queue: user data with
  confirmation is answered NACK with DFC (the station sends it again),
  and user data without reply (function 4) is lost and counted
  (`NoReplyDropped`). Before, the reader waited, and with it every answer
  and every acknowledgement of the link. Unbalanced transmission is
  unchanged (the poller waits, and polls nothing meanwhile).
- **iec101 server: commands acknowledged and not handled are reported at
  `Close`.** Each control-direction ASDU the link layer acknowledged and
  the Handler did not get before `Close` is told to `OnRequest` with the
  new `OutcomeDropped` (`Err` `iec101.ErrClosed`, `Seq` 0), once, before
  OnState(StateClosed), and `Close` logs one Warn entry `ASDUs dropped at
  close` with the numbers `received` and `queued` (monitor-direction ASDUs
  still queued, discarded as before). Close does not hand them to the
  Handler: their confirmations could no longer be sent. Who notices: an
  `OnRequest` with a switch over `Outcome` that has no default.
- **`link`: OnFrame for a sent frame runs with no lock of the station
  held.** Before, it ran under the writer's lock, which `Close` takes for
  a transport that is not an `io.Closer`, so such a `Close` waited for it.
  A frame that `Close` stops while OnFrame reports it is now reported and
  not written.
- **`link`: a `Read` or `Write` of the transport that panics stops the
  station** (logged with its stack as `transport Read` or `transport
  Write`; Done closed, Err wraps `link.ErrClosed`), as a callback that does
  not return normally does. Before, the panic ended the process.
- **iec102 client: two log entries are written once per request, after
  it.** `undecodable ASDU dropped` (now with `count`, and the last
  `error`) and `handler queue full, ASDU dropped` (now with `count`, and
  the last `asdu`) are logged after the request gave the request slot up,
  so that a logger that blocks does not hold the next request. Before,
  each was logged when it happened, with the slot held.
- **iec103 server: a selection of a fault received before a reset is not
  acted on.** A disturbance data order (selection of a fault, or any
  order of a transfer) that was received before a reset of the CU or the
  FCB and reaches the handler goroutine after it is dropped and logged at
  Debug (`disturbance order received before a reset dropped`): the reset
  ended the transfer it belonged to (IEC 60870-5-103 clause 7.4.1).
  Before, it set the transfer up again after the reset.

### Added

- `iec101/server.OutcomeDropped`.
- `link.Secondary.NoReplyDropped`, `link.Balanced.NoReplyDropped`,
  `iec101/client.Client.NoReplyDropped`,
  `iec101/server.Server.NoReplyDropped`,
  `iec102/server.Server.NoReplyDropped`,
  `iec103/server.Server.NoReplyDropped`: user data without reply that the
  station refused, so lost, since it started.
- `iec102/server.Server.NotQueued`: answers not queued whole, each also
  logged as `answer not queued`.
- `iec102/client.Client.HandlerDropped`: ASDUs for the Handler dropped
  because its queue was full.

### Changed

- iec103 server: the Debug entry `interrogation cycle aborted` is logged
  after the queue's lock is released.

### Tests

Each fails at v0.15.0 (a test of a new identifier does not build there)
and is listed in TESTING.md by row of the callback matrix.

- C1: `iec101/e2e.TestC1OnStateUpDoesNotHoldTheLink`,
  `iec102/server.TestC1OnStateUpDoesNotHoldTheLink`,
  `iec103/server.TestC1OnStateUpDoesNotHoldTheLink`,
  `iec101/e2e.TestC1UndecodableObserverDoesNotHoldTheLink` (both modes),
  `iec103/server.TestC1UndecodableObserverDoesNotHoldTheLink`.
- C2: `iec101/e2e.TestC2SendFromTheClientHandler` (both modes).
- C3: `iec102/client.TestC3LoggerDoesNotHoldTheRequestSlot`.
- C4: `link.TestC4CloseWhileOnFrameReportsASentFrame`.
- C5: `iec101/client.TestC5BalancedReaderDoesNotWaitForTheHandler`,
  `link.TestSecondaryCountsRefusedNoReplyData`,
  `link.TestBalancedCountsRefusedNoReplyData`,
  `iec102/client.TestHandlerQueueFull` (`HandlerDropped`).
- C7: `iec103/server.TestC7FaultSelectionBeforeAReset`,
  `TestSendAfterTheTransportFailed` in `iec102/server` and
  `iec103/server`, `iec101/e2e.TestServerSendAfterTheTransportFailed`.
- C10: `iec101/e2e.TestC10ClientCallbackGoexit` (Handler and OnState,
  both modes), `TestC10CallbackGoexitStopsTheClient` in `iec102/client`
  and `iec103/client`, `link.TestC10TransportThatPanics`;
  `TestCallbackGoexitStopsServer` in `iec102/server` and `iec103/server`
  now expect the server's `ErrCallbackExited` for OnState.
- C11: `iec101/e2e.TestCloseReportsAcceptedCommandsAsDropped` (both
  modes): N commands acknowledged behind a Handler that holds the first,
  then `Close`: N `OutcomeDropped` events, one Warn entry, no ACT_CON,
  no goroutine left once the Handler is released;
  `iec101/server.TestCloseReportsWhatIsQueued` (both modes): an
  undecodable ASDU behind the held Handler is reported as
  `OutcomeUndecodable`, the queued monitor-direction ASDUs are counted in
  the Warn entry, and user data handed over after `Close` is refused;
  `iec101/client.TestC11UnbalancedReceiveEndsWithClose`: the poller
  waiting for room behind a held Handler is ended by `Close`.

### Documentation

- API.md, LIMITATIONS.md (a link acknowledgement is not an execution;
  requests from the Handler), ERRORS.md (`ErrInHandler`,
  `ErrCallbackExited` of the clients), OBSERVABILITY.md (`OutcomeDropped`,
  `ASDUs dropped at close`, the transport entries, the clients'
  `callback ended its goroutine`), TESTING.md (callback matrix),
  docs/upgrading.md, docs/api and the godoc of every changed callback.

---

## v0.15.0

**Date:** 2026-12-04
**Previous release:** v0.14.0

A minor release of the IEC 104 controlled station: over TLS, a redundancy
group switches only to a connection with a client certificate that the
station's `tls.Config` verified. No exported identifier changes; one
behaviour changes, below. See [docs/upgrading.md](docs/upgrading.md).

IEC 104 controlled station (`iec104/server`): a TLS connection (the
T-Profile, IEC 62351-3) becomes the active connection of its redundancy
group, declared or `default`, only when `ConnectionState().VerifiedChains`
is not empty. A connection without a verified client certificate still
gets its STARTDT con; it takes nothing over: the active connection is not
closed and keeps the event queue, and the connection receives no queued
event. It is logged at Debug, as a connection not yet bound to its
association is. Under the A-Profile of IEC 62351-5 nothing changes: a
declared group switches on STARTDT without an authentication exchange on
that connection first, the group's association is kept, and no data goes
out on the connection before it is bound; the `default` group gives the
queue only to a bound connection. With both profiles on, a connection
needs the verified certificate to take a group over and the binding
before it is sent any data. TLS that authenticates the station only stays
allowed; the server warns once: `server.New` when it is combined with
`WithRedundancyGroups`, and otherwise the first `Server.Enqueue`.

The rule for TLS is this library's. IEC TS 60870-5-7:2025 7.3.2 treats
each TLS connection of a redundancy group as independent of the others,
shares the A-Profile security context over the group and has no
authentication on stopped connections; it does not require an
authentication before the active connection is switched.

### Breaking

Behaviour only; no exported identifier changes or disappears. See
[docs/upgrading.md](docs/upgrading.md).

- **Over TLS, a connection without a verified client certificate never
  becomes the active connection of a redundancy group.** Before, its
  STARTDT took a declared group over (the active connection was closed)
  and the event queue of `Server.Enqueue` with it, and in the `default`
  group its STARTDT took the queue (with `WithSecurity`, once it was
  bound). Now it gets its STARTDT con and takes nothing over:
  no connection is closed, and the queue stays with the active
  connection, or waits for a verified one.

  Who is affected: deployments of `iec104/server` that use TLS
  (`WithTLS`, or a TLS listener given to `Serve`) whose controlling
  stations present no client certificate the `tls.Config` verifies
  (`ClientAuth` `NoClientCert`, `RequestClientCert`,
  `RequireAnyClientCert`, or `VerifyClientCertIfGiven` with a client that
  sends none), together with redundancy groups or the event queue. Their
  declared groups no longer switch the active connection, and their
  queued events are not delivered to those connections: they wait, and
  when the queue is full the oldest are dropped. This includes a station
  without `WithRedundancyGroups` that uses `Server.Enqueue` over such TLS.
  Not affected: TLS with `RequireAndVerifyClientCert`, connections without
  TLS, `Server.Broadcast`, `Session.Send` and the answers to requests.
  What to do: give the controlling stations client certificates and set
  `ClientAuth: tls.RequireAndVerifyClientCert` and `ClientCAs`.

  There is no option to restore the earlier behaviour. This is the
  maintainer's rule: a connection whose TLS peer has no verified identity
  must not take a redundancy group over or receive its events.

### Changed

- The warning `redundancy groups switch only to connections with a
  verified TLS client certificate` (field `client_auth`) is logged once
  per server when `WithTLS` is set, `ClientAuth` is not
  `RequireAndVerifyClientCert` and the `tls.Config` has no
  `GetConfigForClient`: by `server.New` when `WithRedundancyGroups` is
  set, and otherwise by the first `Server.Enqueue` (the `default` group).
  The configuration is not refused.
- A STARTDT that takes nothing over because the connection has no
  verified client certificate is logged at Debug: `session not made the
  active connection: no verified TLS client certificate`.

### Tests

- `iec104/e2e.TestTLSClientWithoutCertificateDoesNotTakeOver`
  (`VerifyClientCertIfGiven`, a client that sends no certificate): it gets
  its STARTDT con, the active connection stays started and receives the
  events, and the new connection receives 0 I frames. Fails at v0.14.0
  (the active connection is closed and the events go to the new one).
- `iec104/e2e.TestTLSNoClientCertDoesNotTakeOver` (`NoClientCert`, a
  client that has a certificate and is not asked for it): the same, in a
  declared group and in the `default` group; with no verified connection
  at all, nothing becomes active and the events wait. Fails at v0.14.0 in
  all four subtests.
- `iec104/e2e.TestTLSAndSecurityBothApply`: with TLS and IEC 62351-5, a
  connection without a verified certificate takes a declared group from
  no one; a verified connection that is not bound takes it over and gets
  no I frame until a bound connection takes the pending events; in the
  `default` group a bound connection without a verified certificate does
  not take the queue. Fails at v0.14.0 (the first and the third subtest).
- `iec104/e2e.TestTLSVerifiedClientTakesOverDeclaredGroup`
  (`RequireAndVerifyClientCert`: a verified client's STARTDT takes the
  group over and the queue) and
  `TestSecureDeclaredGroupKeepsTheAssociation` (IEC 62351-5 alone: an
  unbound STARTDT takes a declared group over and gets 0 I frames, an
  ordinary ASDU from it is refused with `sec.ErrUnsecured`, and the
  controlling station's next connection is bound to the same association
  with no new Station Association and gets the pending events): unchanged
  behaviour, pinned.
- `iec104/server.TestNewWarnsOfGroupsWithoutVerifiedClientCertificates`
  and `TestEnqueueWarnsOnceWithoutVerifiedClientCertificates` (two
  Enqueue calls give one warning; a verifying configuration, one with
  `GetConfigForClient` and one without TLS give none; declared groups are
  warned about by New only).
- The `tls` and `secure-gcm-tls` variants of the e2e station scenarios
  use client certificates (`RequireAndVerifyClientCert`), so that their
  event queue has a connection to go to.

### Documentation

- SECURITY.md (TLS, the associations of IEC 62351-5, hardening, decision
  points), docs/iec104/INTEROPERABILITY.md (redundancy),
  docs/iec104/API.md, docs/iec104/LIMITATIONS.md,
  docs/iec104/FEATURE-STATUS.md, OBSERVABILITY.md (the two Debug entries
  and the warning), docs/upgrading.md and the godoc of `WithTLS`,
  `WithRedundancyGroups`, `RedundancyGroup` and `Server.Enqueue`.

---

## v0.14.0

**Date:** 2026-12-04
**Previous release:** v0.13.0

A minor release of the IEC 104 controlled station and the IEC 62351-5
associations: each source has a share of the connections without a
session, the event queue of the `default` group stays with the
connections bound to their association, and connections that have not
authenticated no longer draw on a configured random source. This release
closes GHSA-hxxq-rvjq-7wr6, GHSA-6j69-qmjr-pfmg and GHSA-9hrj-6qxw-h95f.
The API changes are additions; four behaviours change, below. See
[docs/upgrading.md](docs/upgrading.md).

IEC 104 controlled station (`iec104/server`): one controlling station
whose connections wait in a slow accept filter or TLS handshake no longer
takes every place among the connections without a session. Each source,
one IPv4 address or one IPv6 /64 prefix, has a share of them (the new
`WithMaxPendingPerAddress`, by default one eighth of the bound, 8 of the
64 of `WithMaxPendingConnections`); a connection beyond it is closed as it is
accepted, and connections from other sources are still admitted. With
`WithSecurity` and without `WithRedundancyGroups`, the event queue of
`Server.Enqueue` goes to the connection that started last among those
bound to their association; a STARTDT on a connection that has not
authenticated takes it from no one. Declared redundancy groups switch on
STARTDT as before. The connections of one source start at most one call
of the `WithSecurity` endpoint factory at a time, so that stations at
other addresses are still made their associations.

IEC 62351-5 (`sec`): a connection that has not authenticated takes the
random data of its answers from `crypto/rand`; what it sends neither
reads a configured `Config.Rand` nor waits for it, so the connection
that carries the association keeps the random data it needs. An
association that no connection carries yet starts no read of
`Config.Rand`.

### Breaking

Behaviour only; no exported identifier changes or disappears. See
[docs/upgrading.md](docs/upgrading.md).

- **One source holds at most its share of the connections without a
  session.** A connection accepted while its source (one IPv4 address,
  also when mapped into IPv6, or one IPv6 /64 prefix) has
  `WithMaxPendingPerAddress` connections counted is closed at once,
  before any application code runs for it, and reported in a batch as
  `ConnectionRejected` with the new `RejectAddressLimit` (`Remote` nil,
  `Err` says how many) and logged as `connections rejected` with `reason`
  `address admission limit reached`. The default is one eighth of the smaller
  of `WithMaxPendingConnections` and `WithMaxSessions`, at least one, so
  that it takes 8 sources to fill the bound. Before, one source could hold every place. The bounds of
  `WithMaxPendingConnections` and `WithMaxSessions` are checked first and
  reported as before. A remote address that is not an IP address has no
  share.
- **One source starts at most one call of the `WithSecurity` endpoint
  factory at a time.** Of the 8 calls a redundancy group runs at once,
  abandoned ones included, the connections of one source (one IPv4
  address, or one IPv6 /64 prefix) start at most one, counted until it
  returns. A message from that source that names another AIM needing a
  call meanwhile is discarded, as one beyond the 8 is, and logged as `no
  association for the controlling station`. Before, the connections of
  one source could start all 8. A connection whose remote address is not
  an IP address has no share.
- **With `WithSecurity` in the `default` group, a connection takes the
  event queue only once it is bound to its association.** Its STARTDT no
  longer moves the queue to it; it is given the queue when a message on
  it authenticates while data transfer is started, and the hand-over at a
  STOPDT or the end of the active connection passes over connections not
  yet bound. Before, any connection's STARTDT took the queue, and the
  events waited for a connection that could not receive them, until the
  queue was full and the oldest were dropped. A declared redundancy group
  (`WithRedundancyGroups`) and a station without security behave as
  before: there the last STARTDT takes the queue (SECURITY.md).
- **A connection that has not authenticated does not use `Config.Rand`.**
  Its Association Response and Session Response take their random data
  from `crypto/rand`, and its key management messages start no read of
  `Config.Rand` and wait for none. Before, they took from the pool of the
  association and started and waited for its reads, so that they could
  use up the random data that the connection carrying the association
  needed, and an association made for an AIM read `Config.Rand` for a
  message that was then discarded. Now a read starts only for the
  connection that carries the association, and when a connection becomes
  bound. Without `Config.Rand` nothing changes.

### Added

- `server.WithMaxPendingPerAddress`.
- `server.RejectAddressLimit`.

### Tests

- `iec104/server.TestPendingShareLeavesRoomForOtherAddresses`: one
  address that keeps connecting while its connections wait in the accept
  filter holds no more than its share, and a controlling station at
  another address is admitted. Fails at v0.13.0 (the address holds all 4
  places, and the other address is closed at accept).
- `iec104/server.TestPendingShareCapsOneSource` (with the default bounds
  one address holds 8 of 64) and
  `TestPendingShareTakesEightSourcesToFillTheBound` (8 addresses hold 8
  each before the bound is reached, a ninth is closed). Both fail at
  v0.13.0 (one address holds 9; the first seven fill the bound).
- `iec104/server.TestC5PendingShareBySource` (IPv4 by address, an IPv4
  address mapped into IPv6 as that address, IPv6 by /64, the events),
  `TestC5PendingShareReleased` (a share is released when the session
  exists; non-IP addresses have none), `TestPendingShareOption`,
  `TestSourceOf`.
- `iec104/server.TestFactoryShareLeavesRoomForOtherStations` (connections
  of one address naming 8 AIMs start one factory call, and a station at
  another address is made its association),
  `TestFactoryShareTakesEightSourcesToUseUpTheBudget` (8 addresses start
  one call each, a ninth is refused) and `TestFactoryShareByIPv6Prefix`.
  All three fail at v0.13.0 (one address starts all 8 calls; the first
  four addresses use up the budget; a second address of one /64 starts a
  call).
- `iec104/e2e.TestSecureDefaultQueueStaysWithTheBoundStation`: with
  `WithSecurity`, a connection that sends STARTDT and nothing else does
  not take the queue; the bound controlling station receives all 101
  events, none is dropped (`WithEventQueue(50)`), and the other
  connection receives none. Fails at v0.13.0.
- `iec104/e2e.TestSecureDefaultQueueFollowsABoundStation` (a second bound
  station takes the queue, and the first takes it back with STOPDT and
  STARTDT), `TestSecureDeclaredGroupSwitchesOnStartDT` (a declared group
  still switches on STARTDT and closes the connection that was active)
  and `TestDefaultQueueFollowsTheLastStartDT` (without security, the last
  STARTDT takes the queue): unchanged behaviour, pinned.
- `sec.TestCandidateSessionRequestsLeaveTheAssociationsRandomData`
  (testing/synctest, a slow `Config.Rand`): Session Requests on eight
  connections that have not authenticated, while a read runs, leave the
  bound connection's own Session Request answered, with no read of
  `Config.Rand` and no wait. Fails at v0.13.0 (`ErrRandomSource` for the
  bound connection).
- `sec.TestMessageForAnEndpointWithoutAConnectionReadsNoRandomSource` and
  `iec104/server.TestMessageNamingANewAIMReadsNoRandomSource`: a message
  for an association no connection carries reads nothing of
  `Config.Rand`. Both fail at v0.13.0 (one read).

---

## v0.13.0

**Date:** 2026-12-04
**Previous release:** v0.12.1

A minor release with policy 1.8 fixes of the IEC 104 controlled station,
the IEC 62351-5 associations and the IEC 101 controlled station. v0.12.2
was prepared but never tagged; its fix ships in this release.

Policy 1.8 (otfabric/engineering, CONC-R01 and CONC-R02): this release
closes IEC104-1, IEC104-2 (its `KeyStore.Save` and its `Config.Rand`
paths), IEC104-3 and IEC104-5 of the policy 1.8 review. Nothing else of
that review is closed or mitigated here; the other findings stay open, and
the policy pin stays at 1.7.

IEC 62351-5 (`sec`): the association's `KeyStore` and a configured random
source no longer run under the Endpoint's lock. Saving the association's
state is a staged transaction: one `KeyStore.Save` at a time, outside the
lock, waited for within a bound, with an uncertain outcome told apart from
a known one and key changes fenced until it is reconciled; an optional
conditional write keeps a late write from replacing newer state. A
configured `Config.Rand` is read outside the lock into a small pool, within
a bound, and an operation that has no random data fails closed instead of
panicking. The API changes are additions; three behaviours change, below.
See [docs/upgrading.md](docs/upgrading.md).

IEC 104 controlled station (`iec104/server`): every accepted connection is
counted as it is accepted, before the accept filter runs, and a connection
beyond the bound is closed at once by the accept loop, without a goroutine
of its own and without application code. The bound is the new
`WithMaxPendingConnections` (default 64) for connections that have no
session yet, and `WithMaxSessions` with them. `Close` closes the
connections still in admission and returns without waiting for an accept
filter or a `tls.Config` callback that blocks; they stay counted until
they return. The API changes are additions; three behaviours change,
below. See [docs/upgrading.md](docs/upgrading.md).

### Breaking

Behaviour only; no exported identifier changes or disappears. See
[docs/upgrading.md](docs/upgrading.md).

- **`KeyStore.Save` runs on a goroutine of the Endpoint, outside its lock,
  and is waited for at most `Settings.SaveTimeout` (default 1 s).** Before,
  it ran under the lock on the goroutine that changed the keys, without a
  bound, and a `Save` that called the Endpoint deadlocked. A `Save` may now
  call the Endpoint (`Status`, for one), and calls of the Endpoint from
  other goroutines (other connections of a redundancy group, `Status`,
  link shutdown) no longer wait for it. Saves of one Endpoint never
  overlap.
- **A key change can be refused while a save's outcome is uncertain.** A
  `Save` still running at `SaveTimeout` is abandoned and counted
  (`Status.SavesAbandoned`), and the association is uncertain
  (`Status.StoreUncertain`, event `KEY_STORE_UNCERTAIN`) until a save of
  the full, current state returns nil (event `KEY_STORE_RECONCILED`): the
  late return of the abandoned one, or a rewrite the Endpoint starts.
  Meanwhile no other `Save` starts, and an Update Key Change or Session Key
  Change, request or response, is discarded with the new
  `sec.ErrKeyStoreUncertain`; the remote station repeats it. A `Save` that
  returns an error, panics or ends its goroutine has a known outcome:
  `KEY_STORE_ERR`, as before, and nothing is fenced.
- **A configured `Config.Rand` is read outside the Endpoint's lock, and
  without random data the operation fails closed.** The Endpoint reads it
  on a goroutine of its own, one read at a time, into a pool of 256 octets,
  refilled when it runs low; a call that needs random data waits for the
  read at most `Settings.RandTimeout` (default 1 s). A read that returns
  later is discarded (`Status.RandomDiscarded`) and, while it runs,
  counted (`Status.RandomAbandoned`). A read that fails, panics or ends its
  goroutine is reported (event `RANDOM_SOURCE_ERR`); before, a failing
  source panicked on the goroutine that drove the association. Without
  random data, the key management message that needs it is discarded with
  the new `sec.ErrRandomSource` (the remote station repeats it), and a
  controlling station's Session Key Change does not start and is tried
  again after the backoff. `crypto/rand` is never used in place of a
  configured source. Without `Config.Rand` nothing changes: `crypto/rand`
  is read directly.
- **At most 64 accepted connections without a session, by default.** A
  connection counts from accept until its session exists or it is
  rejected: in the accept filter, the choice of the redundancy group, the
  TLS handshake and the certificate policy. Before, only `WithMaxSessions`
  bounded them, and only from the TLS handshake on. A connection accepted
  while 64 are counted is closed at once. Set `WithMaxPendingConnections` for a station that
  expects more controlling stations to connect at once.
- **`WithMaxSessions` counts a connection from accept.** Before, a
  connection counted from the start of its TLS handshake, or, without TLS,
  only once its session existed; a connection the accept filter was still
  deciding did not count. Now it counts before the filter, so a filter
  that blocks holds a place within the limit.
- **Connections closed at a limit are reported in batches.** A connection
  closed at `WithMaxPendingConnections` or `WithMaxSessions` is not seen
  by the accept filter, and is reported, with the others closed since the
  last report, as one `ConnectionRejected` with the new
  `RejectAdmissionLimit` or with `RejectSessionLimit`, whose `Err` says
  how many, with `Remote` nil, and logged once per batch as `connections
  rejected` with `reason`, `count` and `limit`. Before, each was reported
  on its own, with its `Remote`, and logged as `connection rejected`. The
  batches are reported by one goroutine of the server, which `Close` does
  not wait for.

### Added

- `sec.Settings.SaveTimeout` and `sec.DefaultSaveTimeout`;
  `sec.Settings.RandTimeout` and `sec.DefaultRandTimeout`.
- `sec.FencedKeyStore`, a `KeyStore` with `SaveNewer(State) error`, which
  stores a state only if its new `State.Generation` is greater than the
  stored one and otherwise returns `sec.ErrStaleState`; an Endpoint whose
  store implements it writes with `SaveNewer`. `sec.MemoryStore` does not
  implement it, so that a store embedding it keeps its own `Save`.
- `sec.State.Generation`: every save has a greater one than the last, also
  across a restart (`New` continues from the loaded one).
- `sec.Status.StoreUncertain`, `SavesAbandoned`, `RandomAbandoned` and
  `RandomDiscarded`; `sec.ErrKeyStoreUncertain`, `sec.ErrStaleState`,
  `sec.ErrRandomSource`.
- `server.WithMaxPendingConnections` and
  `server.DefaultMaxPendingConnections`.
- `server.RejectAdmissionLimit`.

### Fixed

- `server.WithSecurity`: the endpoint factory ran under the lock of the
  redundancy group's associations, on the protocol goroutine of the
  connection that named the AIM. A factory that did not return held every
  other connection of the group that started or ended its association,
  that connection's protocol timers and `Server.Close`, and a factory that
  called `Server.Close` did not return. Now a placeholder marks the AIM
  under the lock, and the factory runs after unlocking, on a goroutine of
  its own: one call at a time per AIM, at most 8 at once per redundancy
  group (a message naming another AIM beyond that is discarded). A
  connection waits for the call at most the link parameter t2 and only
  until it closes; a call still running then is abandoned and keeps its
  place until it returns, and a message naming its AIM is discarded at
  once meanwhile. What a call returns after every connection waiting for
  it stopped waiting is discarded, and the AIM is made again when that
  station is heard next. `Server.Close` does not wait for the factory; a
  factory that panics or ends its goroutine ends the sessions waiting for
  it. Regression tests `TestC1EndpointFactoryOutsideTheGroupLock`,
  `TestC1EndpointFactoryWaitIsBounded` (testing/synctest),
  `TestC5EndpointFactoryBudget`, `TestC10EndpointFactoryGoexitEndsTheSession`,
  `TestC11ServerCloseWithAbandonedFactory` and
  `TestC4EndpointFactoryClosesTheServer` (rows C1, C4, C5, C7, C10, C11).
- `iec101/server`: a `Close` called from `Config.OnState` when it is told
  `StateClosed` never returned, and the `Close` that reported that state
  never returned either, although the documentation allows `Close` from
  `OnState`. The close ran again, nested, and waited for the call of
  `OnState` it ran in. The same happened when a Handler or `OnState` that
  did not return normally closed the server and `OnState(StateClosed)`
  called `Close`: every later `Close` hung. The close now runs once, as in
  the iec102 and iec103 servers, and `StateClosed` is reported outside it,
  so a `Close` from `OnState(StateClosed)` returns nil at once; the first
  `Close` still returns the transport's error. The goroutine-identity check
  that lets a callback on the server's own goroutines close it stays as it
  was (a transitional mechanism under policy 1.8). Regression tests
  `iec101/e2e.TestC4CloseFromOnStateClosed` and
  `iec101/e2e.TestC4CloseAfterHandlerPanic`, both modes (row C4).

### Tests

- `KeyStore.Save` (rows C1, C2, C9, C10, C11, C12 of the callback matrix):
  `sec.TestC9SaveThatCommitsAndHangs` and
  `sec.TestC9SaveThatDoesNotWriteAndHangs` (testing/synctest),
  `sec.TestC10SaveThatFails` (error, panic, Goexit),
  `sec.TestC2SaveCallsTheEndpoint`, `sec.TestC1SaveDoesNotHoldTheEndpoint`,
  `sec.TestC9FencedStoreGenerations`,
  `iec104/server.TestC11ServerCloseWhileKeyStoreSaveIsHeld`.
- `Config.Rand` (C1, C7, C10): `sec.TestC1RandomSourceThatBlocks`,
  `sec.TestC7RandomSourceThatAnswersWithinTheBound`,
  `sec.TestC10RandomSourceThatFails` (error, panic, Goexit),
  `sec.TestC10ControllingRandomSourceFails`.
- Each key management step fails closed on its own and completes when
  repeated: `sec.TestKeyManagementStepsFailClosed` (no random data, or
  the store uncertain, at each step of either station),
  `sec.TestSessionInitiationWaitsForRandomData`.
- `sec.TestC12SecureDataAllocations`: the Secure Data path allocates no
  more than v0.12.2, with and without a configured `Config.Rand`.
- Admission (rows C1, C5, C7, C11 of the callback matrix):
  `iec104/server.TestC5AdmissionBoundBeforeTheAcceptFilter`
  (`WithMaxPendingConnections` and `WithMaxSessions`: connections beyond
  the bound are closed without the filter; `Close` with filters blocked;
  an allow after `Close` opens no session; no goroutine is left),
  `iec104/server.TestC1AdmissionSessionsBeyondABlockedFilter`,
  `iec104/server.TestMaxPendingConnectionsOption`.

---

## v0.12.1

**Date:** 2026-12-01
**Previous release:** v0.12.0

A fix of the IEC 104 file server. The API is unchanged.

### Fixed

- `server.FileServer.OnDone` was not called for a file the controlling
  station acknowledged (`F_AF_NA_1`, file positive) when the station closed
  the connection right behind that acknowledgement, as `client.GetFile`
  followed by `Close` does. The file server dropped the transfers of a
  session as soon as the session's context ended, which happens when the
  connection ends, while the acknowledgement could still wait for the
  Handler; it then found no transfer and answered "unknown information
  object address" on a closed connection. The transfers of a session now go
  away once the session has made its last call of the Handler, so every
  ASDU received before the connection closed is handled against them, and
  `OnDone` reports the acknowledged file with `nil`, possibly after
  `Session.Context` has ended. A transfer that ends because its session did
  is still not reported. Regression test
  `TestFileDoneWhenTheConnectionClosesBehindTheAck` (testing/synctest).

---

## v0.12.0

**Date:** 2026-12-01
**Previous release:** v0.11.0

An opt-in lifecycle policy for the TLS certificates of IEC 104
connections (IEC 62351-3, the transport), for the client and the server,
and a recovery state for a redundancy group that tells a group still
recovering from one that has nothing left to try. Nothing changes
without the new options: a certificate is verified once, by the
`tls.Config`, during the handshake, an already expired one fails it, and
one that expires later does not end the connection. The API changes are
additions only.

### Added

- `client.WithTLSCertPolicy` and `server.WithTLSCertPolicy` with
  `iec104.TLSCertPolicy{Warning, Interval, Revalidate, OnEvent}`: after
  every handshake, before the connection is used, the application's
  `Revalidate` is asked (`TLSCheckEstablished`); on the established
  connection the policy reports the approaching and the passed expiry of
  the peer certificate as facts (`TLSCertExpiring`, `TLSCertExpired`) and
  asks `Revalidate` again then and every `Interval`. A refusal (an error,
  or a panic) closes the connection unused at establishment and ends it
  later, with an error wrapping the new `iec104.ErrTLSCertificateRefused`.
  A client with `WithReconnect` then establishes the connection anew,
  with a full handshake and another revalidation, so an expired or
  refused certificate is not taken and a renewed one is. Expiry alone
  ends nothing: that is the decision of `Revalidate`. A policy refuses a
  connection that is not TLS. The client and server take the clock of
  `tls.Config.Time`. The policy concerns the TLS certificates only, not
  those of IEC 62351-5 (`sec`).
- `iec104.TLSCheck`, `TLSCheckReason`, `TLSCertEvent`, `TLSCertEventKind`
  (expiring, expired, revalidated, refused) and `iec104.TLSExpiry`, the
  earliest NotAfter of the verified chain.
- `server.RejectTLSCertificate`: the `RejectReason` of a connection that
  the certificate policy refused at establishment.
- `client.(*Client).Phase` with `client.Phase` (idle, waiting, dialing,
  handshaking, starting, established): where the client's connection
  stands, the TLS handshake told apart from a usable connection.
- `client.(*Group).Status` with `client.GroupStatus`, `client.PathStatus`
  and `client.Recovery` (not needed, takeover, authenticating,
  connecting, waiting, stopped). The switch handler is still told nil at
  once when the active connection is lost and no standby could take
  over; it, or a monitor, can now ask `Status` whether a standby is being
  started, is in its TLS handshake or is being dialed, or whether the
  group has stopped.
- The station and the client log `TLS certificate expiring`,
  `TLS certificate expired` and `TLS certificate refused` (warning).

### Documentation

- SECURITY.md and LIMITATIONS.md state the target of the IEC 101
  application-layer security, which is not implemented: IEC 62351-5:2023
  with IEC TS 60870-5-7:2025 (A-Profile). SECURITY.md describes the
  certificate lifecycle and its decision point.
- The interop suite shows the policy against independent TLS peers: the
  client against the lib60870, OpenMUC and cB-Sigma stations, the station
  against the lib60870, OpenMUC, wendy512 and cB-Sigma clients.

---

## v0.11.0

**Date:** 2026-11-30
**Previous release:** v0.10.0

Decision points and security-relevant facts for the controlled stations of
IEC 104, IEC 101, IEC 102 and IEC 103 (otfabric/engineering policy 1.7,
review rules SEC-R02 and OBS-R02): one place where an application refuses
any ASDU before the station acts on it, typed facts about connections and
requests, and a client that can be restricted to the types it may send. A
callback that ends its goroutine with `runtime.Goexit` no longer leaves a
connection open or a station without its goroutine, an observation that
panics (a metrics hook, `sec.Config.OnEvent`) no longer ends a session, and
`server.WithTLS` is in force on `Serve` as well. The API changes are
additions only (gorelease against v0.10.0); four behaviours change, below.

### Breaking

Behaviour only; no exported identifier changes.

- **IEC 104 `server.WithTLS` is in force on `Serve`.** Before, it applied to
  `ListenAndServe` only, and a plain listener given to `Serve` served
  plaintext while the option was set. Now `Serve` runs the handshake with the
  configured `tls.Config` on every accepted connection that is not already a
  `*tls.Conn`. A TLS listener given to `Serve` keeps its own configuration.
  Consumers: iec60870ctl and the iec60870-5-interop adapter wrap their
  listener in `tls.NewListener` themselves and are not affected.
- **A `Metrics`, `HandlerMetrics` or `RequestMetrics` hook that panics
  changes nothing.** Before, it closed the server's session or the client.
  Now it is logged with its stack (`callback did not return normally`) and
  the session or client goes on, as an observation must (OBS-R02). An
  application that relied on a panicking hook to end a connection calls
  `Session.Close` or `Client.Close` instead. Consumers: none relies on it.
- **The context of an IEC 104 server session (`Session.Context`) ends when
  the connection ends**, not only once the session's goroutine has
  reported the end. A Handler or authorizer that blocks is told at once.
- **A `sec.Config.OnEvent` that panics changes nothing.** Before, on the
  goroutines of an IEC 104 client or server, it closed that client or ended
  that session, and the output of the endpoint call that raised the event
  was lost. Now the endpoint recovers it, logs it to the new
  `sec.Config.Logger` and delivers the other events; the call's result
  stands. Consumers: iec60870ctl's `OnEvent` functions log and do not
  panic, and are not affected.

### Added

- `server.WithAuthorizer(func(ctx, server.Request) error)` (IEC 104): a
  decision point for every ASDU a controlling station sends, asked before the
  `Handler`, and so before `Mux` and `FileServer`, after the IEC 62351-5
  roles and `WithCommonAddrs`. It covers commands, set points, select and
  execute, interrogation, counter interrogation, read, clock
  synchronisation, reset process, test command, parameters and every ASDU of
  a file transfer. nil allows. An error refuses with a negative confirmation
  (IEC 60870-5-101 7.2.3), or as `*server.Refusal{Cause, Silent}` selects;
  the error text is not sent. A panic refuses that ASDU and the session
  goes on. A nil returned after the session ended refuses, with
  `iec104.ErrDecisionEnded`. A decision that closes its session has
  refused. `server.Request` carries the `Session`, the ASDU's number `Seq`
  and a copy of the ASDU.
- `server.WithObserver(server.Observer{Connection, Request})` (IEC 104):
  typed facts. `ConnectionEvent` reports a connection rejected (with a
  `RejectReason`: not accepted, no redundancy group, session limit, TLS
  handshake, callback, server closed), opened or closed, keyed by
  `SessionID`. `RequestEvent` reports the `Outcome` of every ASDU
  (undecodable, not permitted, unknown common address, passed, allowed,
  refused, failed, ended), keyed by `SessionID` and `Seq`. Each names the
  stage "decided, before the Handler" and no later one. A panicking observer
  changes nothing.
- `iec101/server.Config.Authorizer` and `Config.OnRequest`: the same
  decision point and request facts for the IEC 101 controlled station, with
  `server.Request`, `server.Refusal`, `server.RequestEvent`,
  `server.Outcome` and `iec101.ErrDecisionEnded`.
- `iec102/server.Config.Authorizer` and `Config.OnRequest` (IEC 102): a
  decision point for every ASDU to the station's common address, before it
  is served: the product specification and time reads, the reads of
  integrated totals and single points, and the Handler's ASDUs (the REE
  profile's session, clock setting and tariff requests). An error mirrors
  the request with the P/N bit, or as `*server.Refusal{Cause, Silent}`
  selects. With `server.Request`, `server.RequestEvent`, `server.Outcome`,
  `iec102.ErrCallbackExited` and `iec102.ErrDecisionEnded`.
- `iec103/server.Config.Authorizer` and `Config.OnRequest` (IEC 103): a
  decision point for every ASDU to the station: time synchronization (a
  refused one is not applied), general interrogation, general commands,
  generic services, the disturbance orders and private ASDUs. A refused
  general command is acknowledged negatively (cause 21), a refused generic
  write or read command answered with cause 41 or 43; the standard has no
  negative answer for the others, which are not answered, and
  `*server.Refusal{Silent}` answers nothing at all. With `server.Request`
  (with `Broadcast`), `server.RequestEvent`, `server.Outcome`,
  `iec103.ErrCallbackExited` and `iec103.ErrDecisionEnded`.
- `sec.Config.Logger`: where an `OnEvent` that panicked is logged.
- `client.WithAllowedTypes(...asdu.TypeID)` (IEC 104): a table of the types
  the client may send. Any other type fails with `iec104.ErrTypeNotAllowed`
  before anything is sent. An empty table allows nothing.
- `iec104.ErrCallbackExited`, `iec101.ErrCallbackExited` and
  `link.ErrCallbackExited` name the end of a connection or station whose
  callback ended its goroutine.
- `asdu.(*ASDU).Clone`: a copy that shares no memory with the original.
- The client and the server log once at construction which optional
  metrics interface they found (`metrics configured`).

### Fixed

- A callback that ends its goroutine with `runtime.Goexit`, which no
  `recover` sees, left an IEC 104 connection open, its place in
  `WithMaxSessions` taken and its end unreported. This held for the
  `Handler`, the state handler, a `Metrics` hook on the protocol goroutine
  and `HandlerMetrics`. An accept filter or a `tls.Config` callback left the
  accepted socket open. Now the connection is closed, the place is free,
  and the end is reported with `iec104.ErrCallbackExited` to the state
  handler, `Metrics.OnDisconnect` and `Observer.Connection`. The same
  holds in `iec104/client`, through the shared link.
- The same in the IEC 101 server (its handler and balanced supervisor
  goroutines), the IEC 102 server (the goroutine that serves the requests:
  the Handler and the Clock), the IEC 103 server (the handler goroutine: the
  Handler, `OnTimeSync`, the `DisturbanceSource`) and in the `link`
  stations (reader and writer, where `OnState` of the serial servers
  runs). The station now stops with `ErrCallbackExited` instead of running
  on without the goroutine, acknowledging frames it no longer serves.

### Tests

- `TestAuthorizerRefuseAllSweep` (IEC 104, IEC 101 in unbalanced and
  balanced transmission, IEC 102, IEC 103): a refusing authorizer is asked
  for every type identification the codec decodes, the file transfer of
  IEC 101 and the reads of IEC 102 included, and every cause of
  transmission 0 to 63. Nothing reaches the `Handler`, nothing is answered
  or applied (IEC 103: the clock is not set), and every refusal is
  observed.
- `TestAuthorizerDecisions`, `TestAuthorizerLateAllowRefuses`,
  `TestCallbackGoexitStopsServer` (the Authorizer, the Handler, the Clock
  or `OnTimeSync` and the `DisturbanceSource`, and `OnState` on the link's
  reader), `TestOnRequestFacts`, `TestRequestIsACopy` and
  `TestDecisionAllocationsUnset` (IEC 102 and IEC 103; the allocation test
  also for IEC 101), `TestAuthorizerWithoutOctets`, and
  `TestAuthorizerClosedWhileDeciding` (IEC 103).
- `sec.TestOnEventPanicChangesNothing` and `TestOnEventPanicWithoutLogger`;
  `iec104/e2e.TestSecurityEventHandlerOfTheClient` and
  `TestSecurityEventHandlerOfTheStation` now test that a panicking
  `OnEvent` changes nothing.
- `TestAuthorizerRefusalAnswers`, `TestAuthorizerPanicRefusesOnlyThatRequest`,
  `TestAuthorizerDecisions` (IEC 101): the default negative confirmation,
  `Refusal.Cause`, `Refusal.Silent`, a panicking decision.
- `TestAuthorizerLateAllowRefuses` (IEC 104: after `Session.Close`,
  `Server.Close` and the peer leaving; IEC 101: after `Close`),
  `TestAuthorizerClosingItsSessionRefuses`,
  `TestAuthorizerBlockingHoldsSession` (the place in `WithMaxSessions` is
  held, nothing is handled, the context is not done) and
  `TestAuthorizerRequestIsACopy`.
- `TestCallbackGoexitReleasesSession`: `runtime.Goexit` in the Handler, the
  authorizer, the state handler, `Metrics.OnFrameReceived`,
  `HandlerMetrics.OnHandled` and `Observer.Request`, with
  `WithMaxSessions(1)`. The place is freed, the close is reported with
  `ErrCallbackExited`, and the next connection is served.
  `TestAcceptFilterGoexitClosesConnection` and
  `TestTLSCallbackGoexitRejectsConnection` cover admission.
  `TestCallbackGoexitStopsStation` covers IEC 101.
  `TestDispatcherCallbackGoexit`, `TestOnCloseGoexit` and
  `TestProtocolGoroutineGoexit` cover the IEC 104 link.
  `TestReaderCallbackGoexit` and `TestWriterCallbackGoexit` cover `link`.
- `TestObserverFacts`, `TestObserverPanicChangesNothing`,
  `TestObserverNames` and `TestOnRequestFacts` (IEC 101) check each fact from
  a real exchange, with its key and its outcome.
- `TestMetricsPanicChangesNothing` (server), and
  `TestMetricsHookPanicChangesNothing` and `TestMetricsThatDoNotReturnNormally`
  (client), now test the new behaviour.
- `TestObserverNotPermittedByRoles`: a request the IEC 62351-5 roles refuse
  is observed as not permitted and is never asked of the authorizer.
- `TestAcceptAfterCloseRejects` (a plain connection and a TLS connection
  accepted while the server closes), `TestEndingAfterPeerLeaves`,
  `TestAuthorizerRefusesRead` and `TestOnStateGoexitStopsBalancedStation`
  (IEC 101).
- `TestWithTLSInForceOnServe`, `TestWithAllowedTypes`, `TestASDUClone`.
- `TestRequestPathAllocationsUnset`: with nothing configured, the request
  path allocates no more than decoding the ASDU. That is 3 allocations for a
  single command on go1.27.4, the same as v0.10.0.

### Documentation

- SECURITY.md has a section on decision points. For each one it says the
  class of operation, the kind, the goroutine, what it holds and grants,
  its context, the events that end it, the identities and their kinds, the
  refusals, and the exemptions. LIMITATIONS.md lists the classes of
  operation without a decision point and the exemptions.
- OBSERVABILITY.md has a section on security-relevant facts (key, stage,
  goroutine, delivery, cost when unset). It says that a wrapper around
  `Metrics` must forward `RequestMetrics` and `HandlerMetrics`; the
  observability example asserts them at compile time and shows an
  observer and an authorizer.
- SECURITY.md says why `sec` has no decision point for a critical-function
  challenge: the A-Profile authenticates every ASDU.
- ERRORS.md documents the new sentinels and `server.Refusal`. API.md,
  docs/iec104/API.md and docs/api cover the new API.
- The repository follows otfabric/engineering policy 1.7.

---

## v0.10.0

**Date:** 2026-11-19
**Previous release:** v0.9.0

Confirmed parameter loading and activation in the controlling station of
IEC 104 and IEC 101, and a way for the IEC 104 controlled station to clear
its event queue for a reset process with QRP 2. Both were contributed by
@MatthewReed303 (#20, #21). Nothing is removed or changed, and no default
changes.

### Added

- `Parameter` on the IEC 104 `client.Client` and `client.Group`, on
  `iec101/client.Client` and on `telecontrol.Requester`: sends a parameter
  of measured value (P_ME_NA_1, P_ME_NB_1, P_ME_NC_1) or a parameter
  activation (P_AC_NA_1) with cause activation and waits for the
  activation confirmation (IEC 60870-5-104:2000 7.9; IEC 60870-5-101:2003
  7.4.9, 7.4.10), as `Command` does for process commands. Another type is
  `asdu.ErrTypeMismatch`, nil is `asdu.ErrInvalidValue`, a refusal is a
  `NegativeError`. Like `Command`, it is never repeated by the request
  retries. Before, parameters could only be sent with `Send`, which does not
  wait for the station's answer. (#20)
- `asdu.TypeID.IsParameter` names those four types. (#20)
- `server.Server.ClearEvents(group, timeTagged)` on the IEC 104 controlled
  station removes the events a redundancy group (or every group) holds that
  are not yet sent, all of them or only those with a time tag, and returns
  how many: what a reset process command with QRP 2 ("reset of pending
  information with time tag of the event buffer", IEC 60870-5-101:2003
  7.2.6.27) asks of a station. Events sent and awaiting their
  acknowledgement stay; that they are not "pending" is our interpretation.
  Before, a station had no way to empty its queue short of closing the
  server. (#21)

### Documentation

- The clause table of docs/iec104/INTEROPERABILITY.md names the evidence
  for 7.9 and QRP 2 under 7.1; ERRORS.md lists `Parameter` among the
  requests that are never repeated; requirement 101-10 in
  docs/REQUIREMENTS.md; LIMITATIONS.md notes that the IEC 101 server has no
  counterpart of `ClearEvents`.

### Tests

- `TestParameters` (IEC 104 client), parameters in `iec101/e2e.TestServices`
  and `telecontrol.TestRequests`, `TestClearEvents` and
  `TestClearEventsKeepsWhatIsInFlight`.
- The IEC 101 chaos suite loads parameters and checks none is applied twice;
  the IEC 104 chaos suite queues time-tagged events and clears them with
  `ClearEvents` while the queue is delivered and switched over, and still
  requires every event without a time tag to arrive.
- `TestSwitchHandlerToldWhenSwitchoverReturns` waits for an established
  standby before its first `Switchover`; it counted one still connecting,
  and failed now and then under load.
- `link.TestCloseWaitsForTheWriter` and `TestCloseWithoutCloserIdleWriter`
  check that the writer of their own station has returned; they searched
  every goroutine's stack and failed when a writer of a station an earlier
  test closed was still on its way out.

---

## v0.9.0

**Date:** 2026-11-16
**Previous release:** v0.8.0

Opt-in pacing of the iec102 server's answers and of the iec103 server's
disturbance channels by the controlling station's polls, an
`iec103.MEAOf` that sets ER for NaN, `tls.Config` callbacks and
`sec.Config.OnEvent` of the IEC 104 client and server that end only what
they belong to, an IEC 104 `Connect` that fails with `ErrClosed` when
its `Dialer` stops during `Close`, and an IEC 104 test station that
listens on loopback. Three changes of behaviour are breaking; each says
who notices and how to get the previous behaviour back. Two fields are
added; no identifier is removed or changed, and no default changes.

### Breaking

- `iec103`: `MEAOf(NaN)` returns `MEA{Error: true}`: ER set ("MVAL is
  not a valid value", clause 7.2.6.8) and MVAL 0. Before, it converted
  NaN to `int16`, a result that Go leaves to the platform, without ER.
  Who notices: an application that passes NaN for a measurand it has no
  value for, and a controlling system that then sees ER set where it saw
  a plain value. Previous behaviour: pass `iec103.MEA{}` instead of
  `MEAOf(v)` when `math.IsNaN(v)`.
- `iec104/client`: a callback of the `tls.Config` given to `WithTLS`
  (`GetClientCertificate`, `VerifyPeerCertificate`, `VerifyConnection`
  and the others the handshake calls) or the `sec.Config.OnEvent` of the
  `WithSecurity` endpoint that does not return normally is logged at
  Error as `callback did not return normally` with its stack and closes
  the client: `Connect`, the reconnect loop or the request in progress
  fails with `iec104.ErrClosed`, and the state handler is told
  "disconnected" with an error that names `tls.Config callback` or
  `sec.Config.OnEvent`. Who notices: an application whose callback ended
  the process. Previous behaviour: the process ended; an application
  that wants that ends it itself in the callback.
- `iec104/server`: a callback of the `tls.Config` of `WithTLS`, or of a
  TLS listener given to `Serve` (`GetCertificate`, `GetConfigForClient`,
  `VerifyPeerCertificate`, `VerifyConnection` and the others), that does
  not return normally is logged with its stack and rejects only that
  connection, as for `WithAccept`: Warn `connection rejected` with the
  reason `tls.Config callback did not return normally`. A session's
  `sec.Config.OnEvent` that does not return normally is logged with its
  stack and ends that session. The server serves the others. Who
  notices: an application whose callback ended the process. Previous
  behaviour: the process ended; an application that wants that ends it
  itself in the callback.

### Added

- `iec102/server`: `Config.PaceAnswers`. The answers the server builds
  itself (C_RD_NA_2, C_TI_NA_2, the reads of integrated totals and single
  points, refusals included) are queued as the controlling station's
  class 2 polls take the queue, so an answer longer than `QueueSize`
  goes out whole, its termination included. Meanwhile the server serves
  no other request: up to 16 wait, and more are refused with NACK and
  DFC. A reset of remote link drops the rest of the answer; `Close` ends
  the wait. `Send`, `Mirror` and the `Handler` are not paced. Off by
  default: an answer is cut where the queue is full, as before.
- `iec103/server`: `Config.PaceChannels`. The ASDUs 30 and the ASDU 31
  of a disturbance channel are queued as the controlling system's class
  1 polls take the queue, so a channel longer than `QueueSize` goes out
  whole, and a record whose longest channel does not fit the queue is
  announced at its selection. Meanwhile other requests wait in the
  server's input, with DFC set while it is more than half full. A reset
  of the communication unit or of the FCB drops the rest of the channel,
  logged at Info as `disturbance channel ended by a reset`; `Close` ends
  the wait. Tags are not paced. Off by default: a channel is queued all
  or none (TOO 37 when it does not fit now, TOO 34 at the selection when
  it can never fit), as before.

### Fixed

- `iec104/client`: `Connect` returns `iec104.ErrClosed` when a `Dialer`
  that does not return normally races with `Close`; it no longer
  continues without a connection.

### Documentation

- The OnState docs of the iec101 server (unbalanced mode), the iec102
  server and the iec103 server say that OnState for `StateUp` runs on
  the link's reader under the lock of the secondary station, before the
  reset is acknowledged, so a slow OnState delays the link's answers.
- `iec103.Uints` and `iec103.Ints` say that each value keeps its low
  `size` octets and that nothing reports a value that needs more.
- `WithTLS` and `WithSecurity` of `iec104/client` and `iec104/server`,
  and `sec.Config.OnEvent`, say on which goroutine the callbacks run and
  what happens to one that does not return normally; the client's
  `WithTLS` says that a renegotiation, which `tls.Config.Renegotiation`
  allows, runs them later on the connection's reader.
  docs/iec102/README.md, docs/iec103/README.md,
  docs/iec103/INTEROPERABILITY.md (interpretation 15), docs/iec104/API.md,
  ERRORS.md, OBSERVABILITY.md, SECURITY.md and TESTING.md follow the
  changes above; docs/api is regenerated.

### Tests

- Pacing, on the fake clock of `testing/synctest` where unit:
  `iec102/server` `TestAnswerLongerThanTheQueue` (the default),
  `TestPacedAnswer`, `TestPacedAnswerEnds` (reset and Close);
  `iec102/e2e.TestPacedAnswers`; `iec103/server` `TestPacedChannel`,
  `TestPacedChannelEnds` (reset of the communication unit, of the FCB,
  Close); `iec103/e2e.TestPacedChannels` (on and off).
- `iec103.TestMEA` covers 0, the largest value below full scale, full
  scale, beyond it in both directions, the infinities and NaN;
  `TestGenericValues` pins the octets `Uints` and `Ints` keep.
- `iec104/client.TestConnectWhenTheDialerStopsDuringClose`: the Dialer
  stops once `Close` has closed the client, every time.
- `iec104/client.TestTLSCallbackThatDoesNotReturnNormally`,
  `iec104/server.TestTLSCallbackRejectsOnlyThatConnection`,
  `iec104/e2e.TestSecurityEventHandlerOfTheClient` and
  `TestSecurityEventHandlerOfTheStation`.
- The IEC 104 test station (`iec104/internal/station`) listens on
  `127.0.0.1:0`, the address the e2e suites dial, and on the wildcard
  only for the interop suites, which a container dials
  (`iec104/e2e.TestStationListensOnLoopback`). Another process that
  listens on the loopback address with the same port no longer takes the
  suites' connections.

---

## v0.8.0

**Date:** 2026-11-16
**Previous release:** v0.7.0

State notifications of the serial stations that come one at a time and
in order, an iec102 client whose OnState may make requests, IEC 104
client callbacks and loggers that no longer end the process when they do
not return normally, a takeover in a redundancy group that ends the
previous session's started state at once, and the remaining tests that
waited a fixed time rewritten to wait for what they check. Four changes
of behaviour are breaking; each says who notices and how to get the
previous behaviour back where there is a way. No identifier is added,
removed or changed.

### Breaking

- `iec102/client`: `Config.OnState` runs on a goroutine of the client's
  own, outside the request slot, one call at a time and in the order of
  the changes, `StateClosed` last. A request made from OnState is
  answered after the request in progress, instead of waiting for the
  slot until its deadline. The request that changed the state goes on
  while OnState runs and returns once OnState has returned for that
  change, as before. Close called from OnState returns at once; the
  close completes, `StateClosed` reported included, when OnState has
  returned, so `Done` may close before OnState is told `StateClosed`.
  Who notices: an OnState that relies on running on the goroutine of the
  request that changed the state. Previous behaviour: none; the request
  still returns only after OnState for its change.
- `iec101/server`, `iec102/server`, `iec103/server`: OnState is called
  one change at a time and in order, `StateClosed` last: Close waits for
  an OnState call in progress before it reports `StateClosed`. Before,
  on a transport that is not an `io.Closer`, `StateClosed` could be
  reported while OnState for the link coming up still ran on the link's
  reader. Who notices: an OnState that waits for something the closing
  goroutine does after Close returns. Previous behaviour: none; such an
  OnState returns and waits on another goroutine.
- `iec104/client`: a `Dialer` (`WithDialer`) or a metrics callback
  (`WithMetrics`, `iec104.RequestMetrics` included) that does not return
  normally is logged at Error as `callback did not return normally` with
  its stack and closes the client, from whichever goroutine called it:
  the state handler is told "disconnected" with an error that wraps
  `iec104.ErrClosed` and names the callback, and `Connect`, the
  reconnect loop or the request that called it fails with
  `iec104.ErrClosed`. Previous behaviour: the process ended. An
  application that wants that ends it itself in the callback.
- Every package: a call of the application's logger (`Logger`,
  `FieldLogger`, `ContextLogger`, `DebugEnabled`) that does not return
  normally loses its entry; the failure is written once more through
  `Errorf` as `logger did not return normally` with the method, the
  value and the stack, and dropped when `Errorf` does not return
  normally either. The client, server or session that logged goes on. A
  `FieldLogger` whose `With` does not return normally is used through
  its formatted methods; a `DebugEnabled` that does not return normally
  counts as false. Previous behaviour: the process ended. An application
  that wants that ends it itself in its logger.

### Fixed

- `iec104/server`: `Session.Started` reports false for a session that a
  takeover in a declared redundancy group ends, from before the STARTDT
  con of the new connection; it reported true until the session's
  protocol goroutine had seen its connection closed, so `Sessions` could
  show two started sessions of one group.
- `iec104/client`: the "disconnected" notice names a callback that
  closed the client during a reconnect attempt, or while the loss of the
  connection was being reported (the metrics' `OnDisconnect`), as it
  does after a local close.
- `iec104/client`: `Connect` on a client that is closed while it
  connects, by `Close` or by a callback that does not return normally,
  fails with `iec104.ErrClosed`, wrapped in the failure that names the
  callback where there is one; it returned nil when the link confirmed
  STARTDT, or the secure session came up, before the close reached it.
  The state handler is then told "disconnected" once, and no "started"
  or "stopped" that the link confirms after the close.

### Documentation

- The OnState docs of the iec101, iec102 and iec103 clients and servers
  say that the calls come one at a time and in order; the iec102 client
  no longer says that OnState must not make a request. `WithDialer`,
  `WithMetrics` and `WithLogger` of `iec104/client` and `iec104/server`,
  and `iec60870.Logger`, say what happens to a callback or a logger call
  that does not return normally. ARCHITECTURE.md, ERRORS.md,
  OBSERVABILITY.md, TESTING.md, docs/iec102/README.md and
  docs/iec104/API.md follow the changes above; docs/api is regenerated.

### Tests

- State order: `TestStateNotificationsInOrder` in `iec102/client`,
  `iec102/server`, `iec103/client` and `iec103/server`;
  `iec101/e2e.TestServerStateNotificationsInOrder` and
  `TestClientStateNotificationsInOrder` (both modes), on the fake clock
  of `testing/synctest`; `iec102/client.TestRequestFromOnState`.
- Callbacks and loggers: `iec104/client`
  `TestHookThatDoesNotReturnNormally`, `TestMetricsThatDoNotReturnNormally`,
  `TestLoggerThatDoesNotReturnNormally`;
  `internal/logx.TestLoggerThatDoesNotReturnNormally`;
  `iec101/e2e.TestLoggerThatDoesNotReturnNormally`.
- `iec104/server.TestTakeoverStopsThePreviousSessionAtOnce`.
- `iec104/client.TestConnectClosedWhileSTARTDTIsConfirmed`: the client
  is closed while the link confirms STARTDT, held there by a failpoint.
- `iec104/server.TestTakeoverEndsThePreviousConnection`,
  `iec104/e2e.TestStopDuringEventStream` and
  `iec104/e2e.TestSecurityStations` wait for the events they check:
  the event stream test counts the events on the wire before each STOPDT
  con and waits until the Handler has been given exactly those, and the
  station test waits for the standby connection before the switchover
  and checks the associations of the started sessions only.
  `iec104/client.TestGroupFailsOverBehindABusyHandler` waits for both
  connections to be established, not connecting, before it switches
  over. Fixed waits
  in the iec101, iec102, iec103 and iec104 tests that synchronised on
  time now wait for what they check; the waits left are pacing, a
  duration under test, or need a hook the library does not have.

---

## v0.7.0

**Date:** 2026-11-14
**Previous release:** v0.6.0

Bounds on what a peer can make the IEC 104 client, the IEC 104 security
and the serial stations hold, IEC 104 server callbacks that close only
their own session when they do not return normally, session keys that
the controlled station stops accepting at their limits, and disturbance
transfers that keep to one fault. Five changes of behaviour are
breaking; each says how to get the previous behaviour back where there
is a way. The only new identifiers are `client.WithMaxResult` and
`client.DefaultMaxResult` of `iec104/client`; none is removed or
changed.

### Breaking

- `iec104/client`: `WithMaxResult` bounds what one collecting request
  returns: the ASDUs of `Interrogate` and of `CounterInterrogate` with
  `asdu.FreezeRead`, the directory entries of `ListFiles`. The answer
  that would exceed it ends the request with the results so far and an
  error wrapping `telecontrol.ErrResultLimit`, instead of growing it
  until its deadline; such a request is not retried. The default is
  `DefaultMaxResult`, 65536, as for the IEC 101 client. Why: a station
  that keeps answering held the request's memory until its deadline.
  Previous behaviour: `WithMaxResult(-1)`.
- `iec104/server`: a state handler (`WithStateHandler`), a `Metrics` or
  `HandlerMetrics` hook, an accept filter (`WithAccept`) or a security
  endpoint factory (`WithSecurity`) that does not return normally is
  logged at Error as `callback did not return normally` with its stack
  and closes only its session (the accept filter: rejects only that
  connection, logged as `connection rejected` with the reason `accept
  filter did not return normally`); the server goes on serving the
  others. After a `Handler` panic the session ends at once: ASDUs
  already received on it are no longer delivered to the `Handler`.
  Previous behaviour: the process ended (the Handler: the session closed
  in the background and later ASDUs were still delivered). An
  application that wants the process to end ends it itself in the
  callback.
- `sec`: `Trust` checks the key usage of the remote certificate and the
  validity period of the authority certificates. A remote certificate
  with a key usage extension that allows neither keyAgreement nor
  digitalSignature is refused, and an authority certificate outside its
  validity period authorizes nothing. Why: the key of the certificate
  serves the key agreement of the Station Association, and an expired
  authority issues nothing valid. Previous behaviour: for the authority
  validity, `Config.IgnoreValidity` (which also skips the validity
  check of the station certificate); for the key usage there is none:
  issue the certificate with keyAgreement or digitalSignature, or
  without the extension.
- `sec`: a Station Association completed at the controlled station ends
  its session: the session keys of the earlier association are no longer
  accepted, `Ready` reports false, and the Session Key Change that
  follows sets up new ones (IEC TS 60870-5-7:2025 Table 15). Why: new
  update keys replace the association the session keys were sent under.
  There is no way back; a controlling station that follows the TS, this
  module's included, changes the session keys right after the
  association.
- `iec103/server`: the ASDUs 30 of a disturbance channel and the ASDU 31
  that ends it are queued all or none. When the class 1 queue has no
  room for all of them the channel ends with TOO 37 (aborted by the
  protection equipment), which the controlling station acknowledges
  negatively and may request again. The selection of a record whose
  longest channel cannot fit the class 1 queue at all is answered with
  TOO 34 and no transfer starts. Why: a channel cut at the queue bound
  went out with values missing.
  Previous behaviour, for long records: raise `Config.QueueSize`.

### Added

- `iec104/client`: `WithMaxResult` and `DefaultMaxResult` (above).

### Changed

- `iec104/client`: a request that waits for one answer (`Command`,
  `Read`, `ClockSync`, ...) queues at most 16 mirrors of earlier requests
  ahead of its answer, and otherwise ends with an error wrapping
  `telecontrol.ErrResultLimit`.
- `iec104/client`: `GetFile` ends with `iec104.ErrProtocol` when the
  station announces more than 255 sections, the most a file can have (one
  per name of section, IEC 60870-5-101 7.2.6.33).
- `telecontrol`: `Requester.Collect` queues at most `MaxResult` plus a
  small margin while its request is still being sent.
- `iec104`: with IEC 62351-5, security output waiting for the peer's
  acknowledgements is bounded: above 128 KiB received I frames are no
  longer acknowledged, so a conformant peer stops after `k` more; a peer
  that keeps sending past its window is closed with `ErrProtocol` above
  1 MiB.
- `iec104`: ignored or unsolicited STARTDT/STOPDT frames are logged at
  Debug instead of Warn.
- `sec`: a controlled station stops accepting session keys as soon as
  they reach `Settings.KeyUses` or their lifetime, not only at its next
  `Tick`: it discards the message that finds them so, counts the
  invalidation and asks for new keys at once. `Ready` and
  `Status().Ready` report false from then.
- `sec`: the remote certificate of an association (`Status().Remote`) is
  taken only once the Station Association has authenticated it.
- `sec`: a connection not yet bound to an association answers one
  Station Association request per request timeout; a repeated request
  gets the same answer, with the same random data.
- `iec103/server`: NOE announces the longest channel of a record, so
  that no channel carries values beyond it.
- `link`: a broadcast reaches `SecondaryHandler.UserData` only as
  send/no reply in a variable-length frame, and only when the handler's
  `FunctionFilter` serves function 4, as an addressed message.
- `ci`: the Extended workflow validates its `fuzztime` and `chaos_seeds`
  inputs and passes them to the shell through the environment.

### Fixed

- `iec104/client`: a callback that stops the client while it is still
  connecting is named in the "disconnected" notice, as after the connect.
- `link`: an exchange (`Primary`, `Balanced`) ends with its context also
  while its frame waits for room in a full send queue, which a peer that
  stops reading leaves full.
- `link`: Close on a transport that is not an `io.Closer` no longer waits
  for a writer blocked in `Write`; the writer ends when that `Write`
  returns and writes nothing more.
- `iec103/client`: `Disturbance` keeps to the selected fault (FAN,
  IEC 60870-5-103 7.4.7): it skips an end of transmission of another
  FAN, ends with `iec103.ErrInvalid` (and the record so far) on a channel
  offered for another FAN, and acknowledges negatively a channel whose
  disturbance values carry another FAN. Disturbance values that add
  nothing to the record (no values, or another FAN) count against
  `Config.MaxResult` per channel.
- `iec102/client`: `ReadTotals` and `ReadSinglePoints` keep only the data
  of the requested record address.
- `iec104/server`: `FileServer` upload sections no longer hold more
  capacity than their announced length.
- `internal/pcapio`: capture lengths are checked before they are
  converted to `int`, which is 32 bits wide on some platforms.

### Documentation

- `iec102/ree`: `Session` documents that its state follows the last
  access key received, so a C_AC_NA_2 with a wrong key closes an open
  session.
- SECURITY.md, LIMITATIONS.md, ERRORS.md (new section Result bounds),
  ARCHITECTURE.md, OBSERVABILITY.md, TESTING.md, docs/REQUIREMENTS.md
  (LK-9, LK-16), docs/iec102, docs/iec103 (interpretations 14 and 15),
  docs/iec104/API.md, docs/iec104/ARCHITECTURE.md,
  docs/iec104/INTEROPERABILITY.md and docs/iec104/LIMITATIONS.md follow
  the changes above; docs/api is regenerated.

### Tests

- Result and queue bounds: `iec104/client` `TestInterrogateResultLimit`,
  `TestListFilesResultLimit`, `TestGetFileSectionLimit`,
  `TestExchangeQueueBound`; `telecontrol.TestCollectQueueBound`.
- Security output: `iec104/internal/link`
  `TestSecurityOutputSlowAcknowledgementStaysBounded`,
  `TestSecurityOutputPeerPastWindowIsClosed`.
- `iec104/server` callbacks: `TestStateHandlerPanicClosesOnlyItsSession`,
  `TestMetricsPanicClosesOnlyItsSession`,
  `TestAcceptFilterPanicRejectsOnlyThatConnection`,
  `TestEndpointFactoryPanicEndsTheSession`,
  `TestHandlerPanicStopsDelivery`.
- `sec`: `TestControlledKeyUsesEnforced`,
  `TestControlledKeyLifetimeAtUse`, `TestAssociationEndsSession`,
  `TestRemoteAfterAuthentication`, `TestCandidateAssociationRequests`,
  `TestCandidateKeyUses`, `TestCandidateAssociationEndsSession`,
  `TestTrustKeyUsage`, `TestTrustAuthorityValidity`.
- `link`: `TestExchangeEndsWithContextOnFullQueue`,
  `TestCloseWithoutCloserBlockedWrite`, `TestCloseWithoutCloserIdleWriter`,
  `TestSecondaryBroadcastKindAndFilter`.
- IEC 103 disturbance data: `iec103/e2e` `TestDisturbanceOtherFAN`,
  `TestDisturbanceEmptyValues`; `iec103/server`
  `TestDisturbanceChannelQueuedWhole`, `TestDisturbanceSelectNOE`.
- `iec102/client.TestReadOtherRecord`,
  `internal/pcapio.TestPacketsLengthsBeyondInt32`; the `iec104/e2e`
  station that announces sections without end now expects
  `iec104.ErrProtocol` after 255 sections.

---

## v0.6.0

**Date:** 2026-11-14
**Previous release:** v0.5.3

Bounds on what a peer can make a station hold, callbacks that stop only
their own station when they do not return normally, Close from inside a
callback in every serial station, and `Done`/`Err` where they were
missing. Three changes of behaviour are breaking; each says how to get
the previous behaviour back. No exported identifier is removed or
changed.

### Breaking

- `iec104/server`: a `FileServer` session has at most
  `FileServer.MaxTransfers` transfers open at once, files fetched and
  files delivered together; the default is `DefaultMaxTransfers` (16). A
  selection (F_SC_NA_1) or a file ready (F_FR_NA_1) beyond it is refused
  like a file the station does not have, with "unknown information object
  address", and logged at Warn, until a transfer of that session ends.
  Why: an open delivery keeps what arrived of up to `asdu.MaxFileLength`
  octets, and IEC 60870-5-101 7.4.11 has the files of a station
  transferred one after the other, so a controlling station has one or
  two open. Previous behaviour: set `MaxTransfers` to a negative value.
- `iec101/client`, `iec102/client`, `iec103/client`: `Config.MaxResult`
  bounds the ASDUs one request collects; the request that would collect
  more ends with the ASDUs so far and an error wrapping
  `telecontrol.ErrResultLimit` (IEC 101: `Interrogate`,
  `CounterInterrogate`), `iec102.ErrResultLimit` (every request) or
  `iec103.ErrResultLimit` (`Interrogate`, the generic services, the tags
  of a disturbance transfer), instead of growing until its deadline. The
  defaults are `DefaultMaxResult`: 65536 (IEC 101, IEC 103) and 131072
  (IEC 102, more than three years of quarter-hour periods). The bound
  comes from `telecontrol.Requester.MaxResult` in IEC 101, whose zero
  value still means no bound. Previous behaviour: set `MaxResult` to a
  negative value.
- A callback that does not return normally is recovered where the
  library calls it, logged at Error as `callback did not return normally`
  with its stack (fields `callback`, `value`, `stack`), and stops only the
  station that called it; the process goes on. The call sites:
  - `link`: the `SecondaryHandler` and `BalancedHandler` methods,
    `Config.OnFrame` (frames sent and received) and `Config.OnDiscard`.
    The station stops; `Done` closes and `Err` wraps `link.ErrClosed`
    and names the callback. The new `link.Config.Logger` receives the
    entry; the clients and servers pass theirs when it is nil.
  - `iec101/client` and `iec101/server`: `Config.Handler`,
    `Config.OnState`.
  - `iec102/client`: `Config.Handler`, `Config.OnState`;
    `iec102/server`: `Config.Handler`, `Config.Clock`, `Config.OnState`.
  - `iec103/client`: `Config.Handler`, `Config.OnState`;
    `iec103/server`: `Config.Handler`, `Config.OnTimeSync`, the methods of
    `Config.Disturbances` (`DisturbanceSource`), `Config.OnState`.
  - In those serial stations `Done` closes, `Err` wraps the standard's
    `ErrClosed` and names the callback, and requests in progress fail
    with `ErrClosed`.
  - `iec104/client`: the `Handler` (`WithHandler`), the state handler
    (`WithStateHandler`) and the start handler (`WithStartHandler`) close
    their client, which does not reconnect: the state handler is told
    "disconnected" with an error that wraps `iec104.ErrClosed` and names
    the callback. The switch handler (`WithSwitchHandler`) closes its
    group.

  Previous behaviour: the process ended. An application that wants that
  ends it itself when `Err` names a callback (serial), or when the state
  handler reports such an error (IEC 104).

### Added

- `iec101.ErrInHandler`, `iec103.ErrInHandler`: a request called where its
  answer cannot arrive (below).
- `telecontrol.ErrResultLimit`, `telecontrol.Requester.MaxResult`,
  `iec102.ErrResultLimit`, `iec103.ErrResultLimit`, `Config.MaxResult`
  and `DefaultMaxResult` of the three serial clients,
  `server.FileServer.MaxTransfers` and `server.DefaultMaxTransfers` of
  `iec104/server`, `link.Config.Logger`.
- `iec103.ErrOverflow`: a request that missed answers, which arrived
  faster than it took them beyond the 1024 ASDUs it buffers. It is the
  error such a request returned before, now exported, with the same text.
- `Done` and `Err` on `iec102/client.Client` and `iec103/server.Server`,
  `Err` on `iec102/server.Server`: when and why the station stopped (the
  transport, or a callback that did not return normally); `Err` is nil
  while it runs and after Close.

### Changed

- `iec101/client`: a request that waits for an answer (`Interrogate`,
  `CounterInterrogate`, `Read`, `Command`, `Deactivate`, `ClockSync`,
  `TestCommand`, `ResetProcess`, `MeasureDelay`), called from
  `Config.Handler` or `Config.OnState` on one of the client's goroutines,
  returns `iec101.ErrInHandler` at once and is not sent; from `OnState`
  on a client goroutine so do `Send` and `SetDelay`. Before, such a
  request waited behind the Handler's queue and failed at its deadline
  once the station sent more than 256 ASDUs (LIMITATIONS.md; the
  Handler documentation of v0.5.3 says it must not wait for the
  station). Issue it from another goroutine.
- `iec103/client`: the requests, `Send`, `Broadcast` and
  `BroadcastClockSync`, called from `Config.Handler` or `Config.OnState`
  on one of the client's goroutines, return `iec103.ErrInHandler` at once
  and are not sent, where they waited for the link loop that waits for
  the Handler. Issue them from another goroutine.
- `iec104/server`: `Server.Close` waits for the goroutine of each event
  queue to end, and an event queued after Close starts none.

### Fixed

- Serial stations (`link.Primary`, `link.Secondary`, `link.Balanced`, the
  clients and servers of `iec101`, `iec102` and `iec103`): Close called
  from one of the station's own callbacks (a handler, OnState, the iec102
  server's `Clock`, the iec103 server's `OnTimeSync` and
  `DisturbanceSource`, `link.Config.OnFrame` and `OnDiscard`) stops the
  station and returns at once, instead of waiting for the goroutine it
  runs on. The callback is not called again, the close completes when it
  has returned, and `Err` stays nil. The `iec102/client` reports
  `StateClosed` after its Close has completed, so OnState may call Close
  then too.
- `link`: on a transport that is not an `io.Closer`, Close no longer
  waits for the reader's pending Read; the reader ends when that Read
  returns. A frame read after Close or after a callback stopped the
  station reaches no handler.
- `iec101/client`: a request in flight at Close and every request after
  it return `iec101.ErrClosed`, in both modes, as Close documents; a
  request after Close returned `iec101.ErrLinkDown` before.
- `iec102`: `SinglePoints` with a `Qualifier` above 127, which SPQ cannot
  hold, does not encode (`ErrInvalid`) where bit 7 was dropped.
- `iec103`: `Measurands` with an `MEA.Raw` outside -4096..4095 does not
  encode (`ErrInvalid`) where the 13-bit MVAL kept the low bits.
- `iec103/server`: a disturbance record is ended with TOO 34 when any of
  its channels has more values than NOE holds, not only the first, so the
  NFE of every ASDU 31 fits its two octets.

### Deferred

- Pacing a server answer longer than the send queue, or ending it with a
  negative termination (`iec103/server` disturbance data,
  `iec102/server`): it changes what a valid controlling station receives.
- `iec103.MEAOf(NaN)` and the truncation of `Uints`/`Ints` in generic
  data: their documentation does not call those values invalid, so a
  change is a change of behaviour for valid input.
- `iec102/client`: a request from OnState still waits for the request
  slot that the request calling OnState holds; OnState documents that it
  must not issue one.
- Callbacks of `iec104/server` other than the handlers it already
  recovers (the state handler, `WithAccept`, the logger, metrics) and the
  `Dialer`, logger and metrics of `iec104/client`.

### Documentation

- Every handler, OnState and hook of the serial stations says it may call
  Close, what happens when it does not return normally, and which
  requests return `ErrInHandler`. LIMITATIONS.md, ERRORS.md, SECURITY.md,
  ARCHITECTURE.md, OBSERVABILITY.md, API.md, docs/iec102,
  docs/iec103, docs/iec104/API.md and docs/iec104/ARCHITECTURE.md follow
  the changes above; TESTING.md lists the new tests against the contract
  rows L3, L9, L10 and L12.

### Tests

- Callbacks that do not return normally, per call site:
  `TestCallbackThatDoesNotReturnNormally` in `link`, `iec101/e2e` (both
  modes), `iec102/client`, `iec102/server`, `iec103/client`,
  `iec103/server` and `iec104/client`;
  `iec104/client.TestSwitchHandlerThatDoesNotReturnNormally`;
  `internal/callback`.
- Close from a callback: `TestL10CallbackClosesSynchronously` in `link`
  and `iec101/e2e`, `TestCloseFromCallbacksSynchronously` in
  `iec102/server`, `iec103/client` and `iec103/server`,
  `iec102/client.TestCloseFromHandlerSynchronously`,
  `iec102/client.TestCloseFromOnState`; `link.TestCloseWithoutCloser`.
- Requests from a callback and after Close:
  `TestRequestFromHandlerFailsAtOnce` and `TestRequestsFailWithErrClosed`
  in `iec101/e2e` and `iec103/client`; `TestServerWithoutHandlerRejects`
  now expects `iec101.ErrClosed` after Close.
- Bounds, on the fake clock of `testing/synctest` with an allocation
  budget: `telecontrol.TestCollectResultLimit`,
  `iec101/e2e.TestInterrogationResultLimit`,
  `iec102/client.TestRequestResultLimit`,
  `iec103/client.TestInterrogationResultLimit`;
  `iec103/client.TestWaitOverflow`;
  `iec104/server.TestFileServerMaxTransfers`. `iec104/e2e`
  `TestHostileSectionAnnouncementBudget` announces
  `DefaultMaxTransfers / 2` files per round, so both rounds fit the
  bound.
- `Done`/`Err`: `TestDoneAndErr` in `iec102/client` and `iec103/server`,
  `iec102/server.TestErr`.
- `iec104/server`: `TestCloseWaitsForEventQueues`,
  `TestNoEventQueueAfterClose`.
- Value bounds: `iec102.TestSinglePointQualifierBounds`,
  `iec103.TestMeasurandRawBounds`, the case "NOE of a later channel" of
  `iec103/e2e.TestDisturbanceTooLarge`.
- `iec101/client.TestCaptureReplay` waits for each recorded request and
  delivery as an event (`capture.Station.Changed`) instead of a fixed
  pause, which made it fail on slow runners (linux/386).

---

## v0.5.3

**Date:** 2026-11-14
**Previous release:** v0.5.2

Bounds and lifecycle fixes in every companion standard, from the policy 1.6
review: limits on what a peer can make a station hold or wait for, Close
that is safe to call more than once in the serial stations, balanced IEC 101
sends on the client's own goroutine, and the callback, ownership and Close
contracts documented on every station. No exported identifier is added,
removed or changed.

### Fixed

- `sec`: the segments of one security message are reassembled up to the
  longest message the A-Profile defines, the Association Response with a
  certificate of 65535 octets (IEC TS 60870-5-7:2025, Figure 8; 65797
  octets after the data unit identifier). A series that would grow beyond
  it is abandoned and counted in `StatDiscardedMessages`.
- `iec104/server` with `WithSecurity`: a connection is bound to the
  association of its controlling station only once a message on it is
  authenticated for it (a Station Association or Session Key Change that
  completes, or Secure Data under the current session keys). Until then
  its key management runs on a copy of the association and changes
  nothing of it: the connection that carries the association keeps it,
  and `Session.Security` of the other is nil. An association that no
  message has authenticated is kept only while a connection waits for it;
  `newEndpoint` is called again for that AIM when its station is heard
  next.
- `iec104/server`: `Serve` keeps serving through accept errors other than
  a closed listener (out of file descriptors, a connection aborted before
  accept, a timeout); each is logged and retried after a pause that
  doubles from 5 ms up to 1 s and ends when the server is closed. With
  `WithMaxSessions`, a TLS handshake in progress counts as a session, and
  a connection beyond the limit is closed before its handshake starts.
  Without a limit nothing changes.
- `iec104/server`: `FileServer` reserves no memory for a file section a
  controlling station announces; an upload grows only with the segments
  that arrive.
- `iec104/client`: a `Dialer` that returns neither a connection nor an
  error fails the connect with `iec104.ErrConnectFailed`. `Close` waits
  for the start handlers (`WithStartHandler`) to return, after cancelling
  their contexts; called from a start handler, it waits for everything
  else and returns.
- `ft12`: after a pause longer than `Decoder.Gap` the rest of a rejected
  frame is no longer awaited, as an unfinished frame already was not:
  the octets after the pause start a new frame (IEC 60870-5-1 6.2.4.2, as
  `Gap` documents). `Decoder.Reset` also forgets the rest of a rejected
  frame still to come and the single-character hold-off.
- `iec101/client`, balanced transmission: the supervisor goroutine sends
  the user data of requests, under the client's own context, as the
  poller does in unbalanced transmission. A request returns at its
  deadline even while the link repeats another frame, and an exchange
  whose request ended is still finished on the link, so the station
  receives the message once and the FCB stays in step. OnState for a
  failed send is called from the supervisor. The first test function for
  link follows one `TestInterval` after the link came up.
- `iec103/client`: `Disturbance` keeps at most the NOC channels of NOE
  values its ASDU 26 announced (clauses 7.2.6.10, 7.2.6.11). A value or a
  channel beyond them ends the transfer at once with an error wrapping
  `iec103.ErrInvalid`, returns the record so far and sends no further
  order.
- `iec103/server`: `AnswerGI` and `AckCommand` return an error wrapping
  `iec103.ErrInvalid`, and send nothing, for a request whose body is not
  a general interrogation or general command (an ASDU 7 or 20 with a
  private cause decodes as `iec103.Raw`). The quickstart example checks
  the body the same way.
- `iec103/server`: a time synchronization whose time is flagged invalid,
  or lies outside the years 1970 to 2069 of CP56Time2a, is not applied:
  the clock and `OnTimeSync` stay as they were, and an addressed one is
  answered with ASDU 6 carrying the station's time with IV set (clause
  7.4.2 defines no negative answer; interpretation 13 of
  docs/iec103/INTEROPERABILITY.md). The clock offset is held within
  ±36525 days. `iec101/server` and `iec102/server` apply no clock
  synchronization themselves (the handler, or `ree.Session.OnSetTime`,
  does).
- `iec102/client`: an answer belongs to a request only when it also
  repeats the request's information object, its addresses and time range
  (`iec102.ASDU.Mirrors` is unchanged). A request after one that ended
  before its answer was complete first polls the station until it has no
  more data and drops the rest of that answer; ASDUs of other common
  addresses still go to the Handler.
- Serial stations (`link.Primary`, `link.Secondary`, `link.Balanced`, the
  clients and servers of `iec101`, `iec102` and `iec103`): Close is safe
  to call more than once and from several goroutines. The first call
  closes the transport, once, also when the writer closed it after a
  write error, and returns its error; later calls return nil.

### Changed

- `iec104/client`: each reconnect, request retry and `Group` redial wait
  is chosen at random between half the delay and the delay (equal
  jitter); the logged `retry_in` is that wait.

### Documentation

- Every handler and OnState of the serial stations says which goroutine
  calls it, what it may call, and that it must not call Close (Close
  waits for that goroutine; call it in a new goroutine, which returns
  once the handler has returned). The iec101 and iec103 client Handlers
  no longer say they may issue requests: a request from them stalls
  behind their queue (LIMITATIONS.md).
- Ownership: the slices that cross the `link` API (`SendNoReply`,
  `SendConfirm`, `Balanced.Send`, what `Class1`, `Class2` and `UserData`
  hand over, the `OnDiscard` buffer), the ASDUs the iec102 and iec103
  handlers receive, and the `*asdu.ASDU` that the iec104 client shares
  between its Handler and the request that collects it (read-only).
- Close needs a transport whose Close unblocks Read (`link`, `iec101`).
  `iec104/server.Server.Close` does not wait for the goroutines of the
  event queues.
- No transaction identifier: a late confirmation of a request that ended
  completes the next identical request (LIMITATIONS.md,
  docs/iec104/LIMITATIONS.md, the `telecontrol` package doc).
- TESTING.md lists the long-lived types against the contract test matrix
  (L1 to L16). SECURITY.md, ERRORS.md, ARCHITECTURE.md, OBSERVABILITY.md,
  docs/iec104/API.md, docs/iec102 and docs/iec103 follow the changes
  above.

### Tests

- `sec`: `TestReassemblyLengthLimit` (the bound, one octet below, at and
  above it), `TestReassemblyAllocationBudget` (20,000 segments without
  FIN within 8 times the bound); `FuzzDecode` checks the bound on every
  input.
- `iec104/server`: `TestUnauthenticatedMessageLeavesTheAssociation`,
  `TestAuthenticatedSessionTakesTheAssociationOver`,
  `TestPendingAssociationIsShared`,
  `TestUnauthenticatedAssociationsAreNotKept`,
  `TestServeRetriesAcceptErrors`, `TestServeEndsWhenTheListenerIsClosed`,
  `TestTLSHandshakesCountAgainstTheSessionLimit`; `iec104/e2e`:
  `TestHostileSectionAnnouncementBudget`.
- `iec104/client`: `TestReconnectPausesAreJittered`,
  `TestRetryPausesAreJittered`, `TestGroupRedialPausesAreJittered`,
  `TestDialerWithoutConnection`, `TestCloseWaitsForTheStartHandler`,
  `TestCloseFromTheStartHandler`.
- `ft12`: the rejected-header case of `TestDecoderGap`,
  `TestDecoderResetForgetsARejectedFrame`,
  `TestDecoderGapKeepsAFrameWithoutPause`; `iec101/e2e`: the
  rejected-header case of the half-open line in `TestHostileServer`.
- `iec101/e2e`: `TestBalancedRequestDeadlineWhileTheLinkRepeats`,
  `TestBalancedSendAfterItsDeadline`.
- `iec103`: `TestDisturbanceWithinAnnounced` (e2e),
  `TestAnswersNeedTheirRequestBody`, `TestTimeSyncValidity`,
  `TestTimeSyncRefusedKeepsTheClock`, `TestTimeSyncOffsetClamped`
  (server).
- `iec102`: `TestUnfinishedAnswerNotTaken` (e2e),
  `TestMirrorOfAnotherRange` (client).
- Contract rows L1, L2 and L10 for the serial stations:
  `link.TestL01CloseTwice`, `link.TestL01CloseAfterAWriteError`,
  `link.TestL02ConcurrentClose`, `link.TestL10CallbackClosesAsynchronously`,
  the same three in `iec101/e2e`, and `TestCloseTwice`,
  `TestConcurrentClose`, `TestCloseFromHandler` in the iec102 and iec103
  clients and servers.
- `internal/testutil/leakcheck` compares goroutine stacks instead of counting
  goroutines; `leakcheck.Main` runs after the tests of `link`, `telecontrol`,
  the iec101, iec102, iec103 and iec104 clients and servers and
  `iec104/internal/link`, and the e2e suites use `leakcheck.Check`. The
  `iec104/internal/capture` replay peer queues frames without a bound,
  so its reader ends with the connection.
- Waits that slept are now events, hooks or `testing/synctest` in
  `link/close_test.go`, `iec101/client/waitup_test.go`,
  `iec101/e2e/hostile_test.go`, `iec101/e2e/deadline_test.go`,
  `ft12/gap_test.go`, `iec102/client/client_test.go`,
  `iec103/e2e/silent_test.go`, `iec104/server/ordering_test.go`,
  `iec104/server/reconnect_test.go`, `iec104/internal/link/link_test.go`
  and `iec104/internal/link/invariants_test.go`.

---

## v0.5.2

**Date:** 2026-11-12
**Previous release:** v0.5.1

The interop suites of all four standards move to the reference images of
otfabric/iec60870-5-interop v0.5.0 (was v0.4.0). No change to the library's
code or API.

### Changed

- Interop pin: iec60870-5-interop v0.5.0 (contract 2.3, unchanged; the same
  upstream revisions as v0.4.0, rebuilt), its 13 reference images pinned by
  multi-arch index digest in `iec101/interop/harness.go`,
  `iec102/interop/harness.go`, `iec103/interop/harness.go`,
  `iec104/interop/harness.go`, the Makefile and the Interop workflow. The
  copied harness tables (`testdata/cases.tsv`, `known-bugs.tsv`,
  `known-bugs-consumer.tsv`) are refreshed from v0.5.0.
- `iec103/interop`: `known-bugs-consumer.tsv` entries may name a role
  (`vitusdong@client`, `vitusdong@server`, `open103@client`), as the harness
  writes them since v0.5.0. The suite strips the role after checking that it
  agrees with its own table of client bugs; a disagreement fails the run.
- Docs (README, TESTING, LIMITATIONS, INTEROPERABILITY, docs/FEATURE-STATUS,
  docs/iec102, docs/iec103, docs/iec104) name the v0.5.0 images.

### Verified

Locally on linux/arm64 (Docker on macOS), 2026-11-12, on the pinned v0.5.0
images: IEC 101 3 top-level tests, 490 subtests passed, 5 skipped (the
digitalpetri balanced known bug), 0 failed; IEC 102 2 top-level tests, 19
subtests passed, 0 failed; IEC 103 4 top-level tests, 75 subtests passed, 38
skipped (known bugs and undeclared features), 0 failed; IEC 104 31 top-level
tests, 519 subtests passed, 35 skipped (undeclared features and the j60870
known bug), 0 failed.
The same counts as on the v0.4.0 images.

---

## v0.5.1

**Date:** 2026-11-12
**Previous release:** v0.5.0

Fixes a silent loss of data on a noisy line in every serial standard (IEC
101, 102, 103): the FT 1.2 decoder could take an E5 octet inside the user
data of a corrupted frame for a single-character answer.

### Fixed

- `ft12`: after rejecting a frame, `Decoder` resynchronized on the next
  start character inside the rejected octets. A single character (E5) has
  no checksum, so an E5 in the user data of a corrupted variable frame was
  returned as a frame: the controlling station took it for "no data"
  (or a positive acknowledgement), toggled FCB on its next request, and the
  message the corrupted frame carried was lost while the procedure ended
  successfully (otfabric/iec60870ctl's chaos test: 7 of 8 general
  interrogation messages). Since v0.1.0. Now a rejected variable frame
  whose two length octets agree is dropped whole (4 + L + 2 octets, also
  when the rest arrives in later reads), and after any other error a
  single character is accepted only from octets that arrive after a pause
  of `ErrorIdle` (10 ms), the line idle IEC 60870-5-1 asks for after an
  error. A real answer follows a request sent after the error, so it is
  not affected; a frame dropped in error is repeated by the link layer.

### Added

- `ft12.ErrorIdle`.

### Tests

- `ft12`: `TestDecoderNoSingleFromRejectedFrame` (five corruptions, one read
  and one octet per read), `TestDecoderDropsTheRestOfARejectedFrame`,
  `TestDecoderSingleAfterIdle`; `TestDecoderResync` now expects the E5 read
  with a rejected header to be dropped.

---

## v0.5.0

**Date:** 2026-11-12
**Previous release:** v0.4.1

Two lifecycle fixes, found by otfabric/iec60870ctl's tests: a link station
no longer outlives its Close, and the IEC 101 and IEC 103 clients no longer
wait in vain for a link whose transport has failed.

### Added

- `iec103/client`: `Client.Done` and `Client.Err`, as `iec101/client` has
  them: Done is closed when the transport failed or the client was closed,
  Err returns the transport error.

### Fixed

- `link`: `Close` of a `Primary`, `Secondary` or `Balanced` waits for the
  writer goroutine as well as the reader. `Config.OnFrame` is no longer
  called, and no frame is written, after `Close` returned; a frame queued
  before the station stopped is not sent after it.
- `iec101/client`, `iec103/client`: `WaitUp` returns the transport error
  when the transport fails before the link came up (a peer that closed the
  connection, say), instead of waiting until its context ended; it returns
  `ErrClosed` after `Close`. The client stops initializing the link on a
  failed transport instead of retrying every `RetryInterval`.
  (`iec102/client.Init` already returned the error.)

### Tests

- `link`: `TestCloseWaitsForTheWriter`; `iec101/client`, `iec103/client`:
  `TestWaitUpTransportClosedBeforeLinkUp`, `TestWaitUpCloseWhileWaiting`.
  Each fails on v0.4.1.

---

## v0.4.1

**Date:** 2026-11-12
**Previous release:** v0.4.0

`iec103/client` keeps every identification a station sends after a reset,
so the one with cause 4 is not lost behind a start/restart (cause 5).

### Added

- `iec103/client`: `Client.IdentificationFor(cause)` returns the last
  identification (ASDU 5) with that cause (IEC 60870-5-103:1997 7.4.1,
  table 8). `Identification` still returns the last one of any cause.

### Fixed

- `iec103/interop`: the identification case reads the cause 4
  identification with `IdentificationFor`. A station that follows clause
  7.4.1 and sends start/restart (cause 5) after it, as the fixed
  vitusdong/iec103-dotnet (vitusdong/iec103-dotnet#10) does, failed the
  case.

---

## v0.4.0

**Date:** 2026-11-12
**Previous release:** v0.3.0

More independent evidence for the serial standards: IEC 101 against a third
reference, digitalpetri/iec60870, and with four non-default sets of field
sizes; IEC 103 generic services and disturbance data against the harness's
contract 2.3, with the server's disturbance data transfer evidenced by
Open103. `iec104/client` returns from a counter freeze or reset at the
confirmation and shares the matching rules of `telecontrol`. SAST stays at
zero. All interop suites pin the images of iec60870-5-interop v0.4.0
(contract 2.3) by digest.

### Fixed

- `iec104/client`: `CounterInterrogate` with a freeze or reset qualifier
  returns at the activation confirmation with no ASDUs, instead of waiting
  for a termination the station does not send (IEC 60870-5-104 7.8;
  IEC 60870-5-101:2003 7.4.8 mode C, figures 95 and 96). It is still never
  retried. A termination or totals a station sends anyway reach the
  Handler.
- `telecontrol`: the test sequence counter of C_TS_TA_1 starts at 0
  (IEC 60870-5-104 8.8), as in `iec104/client`.

### Changed

- `iec104/client` uses the matching rules of `telecontrol` (`Mirrored`,
  `FromStation`) instead of its own copy; behaviour is unchanged. It keeps
  its own request handling; see docs/IEC104_PARITY.md for why it does not
  use `telecontrol.Requester`.

### Security hardening

- `internal/testutil/serialline`: the noise octet of the faulty test line is
  bounded to a byte before conversion (gosec G115). Its use of `math/rand`
  (G404, a seeded, reproducible test line, not security relevant) is
  recorded as a false positive in the organisation's triage records. SAST
  (gosec, opengrep) at the lowest thresholds: 0 findings, also in the nested
  module `iec104/interop/cbsigma`.

### Tests

- All interop suites pin the images of otfabric/iec60870-5-interop v0.4.0
  (contract 2.3) by multi-arch index digest (`iec101`, `iec102`, `iec103`
  and `iec104/interop/harness.go`, the Makefile, the Interop workflow); the
  testdata copies of its case and known-bug tables are those of v0.4.0. On
  those images (2026-11-12, linux/arm64): IEC 101 490 subtests passed and 5
  skipped (known bug), IEC 102 18 passed, IEC 103 75 passed and 38 skipped
  (known bugs, undeclared features), IEC 104 519 passed and 35 skipped, the
  cB-Sigma IEC 62351-5 tests pass; 0 failures.
- `iec101/interop`: digitalpetri/iec60870 as third reference, and the field
  sizes 2/2/2/3, 1/2/1/3, 2/1/2/2 and (balanced) 0/1/1/2 (link address,
  cause, common address, object address). This module's client: 5 + 5
  scenarios and 12 + 16 field-size runs pass against lib60870-C and against
  cB-Sigma (unbalanced + balanced), against digitalpetri 5 scenarios and 12
  field-size runs unbalanced; balanced against a digitalpetri station is
  skipped as the harness's known bug
  `digitalpetri-balanced-server-no-link-reset` (`testdata/known-bugs.tsv`),
  checked to reproduce on every run. The reference clients replay the
  harness's 64 cases (33 with field sizes) against this module's server:
  61 + 64 pass for lib60870-C and for cB-Sigma, 55 + 64 for digitalpetri (6
  cases with a common address other than its link address not run). 0
  failures ([INTEROPERABILITY.md](INTEROPERABILITY.md)).
- `iec103/interop`: the 7 cases of generic services and disturbance data and
  5 value checks. Open103's client against `iec103/server`: the disturbance
  transfer case passes and the description, tags and channel ratings match
  the fixture; its values hit the known Open103 bug `open103-asdu30-nfe`.
  vitusdong's client: the disturbance list case passes; the generic cases,
  the transfer and the value checks are known vitusdong bugs. This module's
  client against vitusdong's server: generic read, generic write and the
  list are known server bugs, asserted on the octets; the transfer is
  skipped (vitusdong declares no `disturbanceDataServer`). The bugs no
  harness pairing shows are in `testdata/known-bugs-consumer.tsv` (six
  entries); none is counted as a pass
  ([docs/iec103/INTEROPERABILITY.md](docs/iec103/INTEROPERABILITY.md)).
- Unit and e2e: the counter freeze returning at the confirmation
  (`iec104/client`), the C_TS_TA_1 counter starting at 0 (`telecontrol`),
  a full IEC 103 class 1 queue (`iec103/server`), a broadcast on a closed
  IEC 103 client.

### Documentation

- docs/IEC104_PARITY.md: the decision that `iec104/client` shares the
  matching rules of `telecontrol` but not `telecontrol.Requester`, and why.
- docs/iec103/INTEROPERABILITY.md: interpretation 12, the numbering of the
  disturbance values (NFE counts from 0, as TAP counts tag positions), and
  the contract 2.3 results.
- README, LIMITATIONS, ROADMAP, FEATURE-STATUS, STANDARDS: the IEC 101 and
  IEC 103 evidence of this release.

### Behaviour changes

`CounterInterrogate` with a freeze or reset qualifier returns at the
confirmation.

---

## v0.3.0

**Date:** 2026-11-11
**Previous release:** v0.2.0

Hardening: SAST to zero, chaos, hostile-peer and fuzz suites for the serial
standards (and the defects they found), IEC 104 checked against its text,
independent IEC 102 interoperability, and the IEC 104 suite on the harness
images. Several behaviours change; see "Behaviour changes".

### Fixed

- `iec101/client`, `iec103/client`: `WaitUp` returns only after
  `Config.OnState` for the change to `StateUp` has returned (the cause of a
  rare `TestBusy` failure under load: 2 in 200 runs, none in 260 after the
  fix). `State` still reports a change first.
- `link`: line noise or a peer stopping in the middle of a frame no longer
  silences a station: an unfinished frame followed by a pause longer than
  `Config.FrameGap` (default `Timeout`; negative disables) is discarded
  (`ft12.Decoder.Gap` for direct decoder users).
- `link`: when only answers that cannot answer the message arrive until the
  last time-out, `ErrUnexpected` also wraps `ErrTimeout`, so the IEC 101,
  102 and 103 clients take the link down and initialize it again instead of
  polling a confused station forever.
- IEC 101 and IEC 103 client requests return at their context deadline even
  while the link layer is still repeating their user data; after a failed
  poll the clients wait `PollInterval` before polling again.
- `iec103/client`: `Broadcast` and `BroadcastClockSync` return
  `iec103.ErrLinkDown` when the link goes down before the broadcast was
  sent, instead of blocking until Close.
- IEC 60870-5-104, checked against edition 1 (2000):
  - `apci`: an I frame without ASDU is refused on receipt (the connection
    closes) and on send (clause 5);
  - `apci`: `Params.Validate` accepts `w` up to 32767 independently of `k`
    (5.5, clause 9);
  - `iec104/client`: the test sequence counter of C_TS_TA_1 starts at 0
    (8.8);
  - `iec104/server`: `Mux` refuses a deactivation of C_CS_NA_1, C_RP_NA_1,
    C_TS_TA_1 and P_ME_NA/NB/NC_1 with cause 45 (7.1, 7.6, 7.9, 7.10, 8.8).
- `iec102/ree`: requests without information elements (C_FS_NA_2,
  C_TA_VC_2, C_RM_NA_2, C_PC_NA_2, C_DF_NA_2) encode VSQ 0, as the Beckhoff
  manual says and gisce sends (found on the wire).
- `iec103`: a generic data value whose DATASIZE or NUMBER exceeds 255 fails
  to encode instead of being announced modulo 256; `iec103/server` ends a
  disturbance transfer with TOO 34 for a record with more than 255 channels
  or 65535 values per channel instead of announcing a truncated count.

### Security hardening

- SAST (gosec, opengrep) at the lowest thresholds: 44 findings to 0. 34
  integer conversions are bounded or masked to their field widths (`cp`,
  `ft12`, `iec102`, `iec103`, `sec`, `telecontrol`); encodings are
  byte-identical. 10 findings in test-only capture tooling are recorded as
  false positives in the organisation's triage records.
- `iec101/examples/serial`: `-link` and `-ca` above 65535 are refused.

### Tests

- Hostile-peer suites for IEC 101 (both modes), 102 and 103 (noise, broken
  and foreign frames, FCB abuse, floods, half-open and slow lines, resets in
  the middle of exchanges); chaos suites over a line that drops,
  duplicates, corrupts, delays, splits and reorders (`make chaos`, Extended
  workflow, one job per standard); fuzz targets for the link layer
  (`FuzzSecondary`, `FuzzBalanced`, `FuzzPrimary`), `telecontrol`
  (`FuzzDispatch`) and the station receive paths of IEC 101, 102 and 103.
  Soak: 40 minutes under -race, about 400,000 frames, no duplicate
  execution, no leak.
- IEC 102 interop (`iec102/interop`, `make interop-iec102`, Interop job
  `iec102`): the gisce/iec870ree controlling station (REE profile,
  iec60870-5-interop contract 2.2) against `iec102/server`: 18 pass, 0
  fail. The first independent IEC 102 evidence, for the server only.
- All interop suites pin the images of otfabric/iec60870-5-interop v0.3.0
  (contract 2.2). The IEC 104 suite runs against its IEC 104 images
  instead of iec104-interop v0.5.0, with
  pascaldekloe/part5 as a fifth independent reference: 519 subtests pass,
  0 fail.

### Documentation

- docs/iec104/INTEROPERABILITY.md: clause-by-clause result against IEC
  60870-5-104 edition 1 (63 rows) and a clause 9 PICS summary; edition 2
  behaviour marked as not verifiable from the held text.
- New documented limit: the one-bit FCB of IEC 60870-5-2 cannot recognise a
  repetition delivered after the next message.
- All documents read against the code, the tests and each other: stale
  go-iec104 and iec104-interop references, the IEC 102, 103 and 104
  evidence, the serial stations in OBSERVABILITY.md and API.md, the
  security gaps and texts not held in LIMITATIONS.md.

- Logs: the serial stations log with component `iec101.client`,
  `iec101.server`, `iec102.*`, `iec103.*` (they carried an `iec104.`
  prefix) and name the error field `error` (was `err`), as IEC 104 does.
  The Makefile builds every example under its own name, `make e2e` runs
  the end-to-end suites of all four standards, `make bench` the codec
  benchmarks.

### Behaviour changes

The frame gap in `link`, `ErrUnexpected` wrapping `ErrTimeout`, requests
returning at their deadline, the IEC 103 broadcast error, the IEC 104 I
frame and `w` validation, the C_TS_TA_1 counter start, and the IEC 104 Mux
refusals.

---

## v0.2.0

**Date:** 2026-11-11
**Previous release:** v0.1.0

IEC 60870-5-102, conformance fixes from checking IEC 101, IEC 103 and the
application-layer security against the standard texts, recorded traffic for
every companion standard, and a defect it found. Several defaults and
behaviours change; see "Behaviour changes".

### IEC 60870-5-102 (new)

- Packages `iec102` (codec: integrated totals, single points, product
  specification, system time, read requests; everything else carried raw,
  octet for octet), `iec102/client`, `iec102/server`, opt-in Spanish REE
  profile `iec102/ree` (session login/logout, time set, tariffs, contracted
  power, special days), quickstart example.
- We do not hold the IEC 60870-5-102 text: every layout and procedure is
  traced to the Beckhoff TS650x manual (vendor documentation), recorded
  meter traffic (an Actaris SL762B: 749 frames decode and re-encode byte for
  byte) and the gisce/iec870ree test vectors; the classification standard /
  REE / vendor / unresolved and seven source conflicts are in
  docs/iec102/INTEROPERABILITY.md. No independent interoperability run yet.

### IEC 60870-5-101 and the link layer (checked against IEC 60870-5-101:2003)

- A secondary answers only status of link (9) and reset (0) before the
  first reset of remote link (figures 6, 9).
- While busy, DFC is set in every response and user data is refused
  (`link.FlowControlHandler`; the IEC 101 server reports busy above half its
  queue); `Init` waits for DFC = 0 and a balanced `Send` waits after DFC
  (figures 5, 8).
- Access demand (8) is answered with status of link (11); reset of FCB (7)
  only for a handler that implements `link.FCBResetHandler`, otherwise 15.
- Responses that cannot answer the request (a late repetition) are
  discarded; a frame is a repetition only when the FCB is unchanged and the
  function and data match the stored request.
- Empty user data fails with `link.ErrNoData`.
- Balanced responses carry the receiver's address (6.2.1.2);
  `link.Config.SenderAddr` restores the own address; either is accepted.
- Opt-in 101 profile checks: `iec101.Params.Strict`, `iec101.Validate`.

### IEC 60870-5-103 (checked against IEC 60870-5-103:1997 and six independent implementations)

- Server: the disturbance list after a GI carries the equipment's function
  type; a new GI or generic GI aborts the running cycle without its
  termination; TOO 34 ends a transfer and the updated list follows; user
  data is refused with NACK while DFC is set; time sync is corrected by the
  frame time at `Config.BitRate` (default 9600; negative `SyncDelay`
  disables); a broadcast time sync is not answered unless
  `AnswerBroadcastSync`; DCO 0/3, and OFF for INF 19 and 23-26, are
  acknowledged negatively, and so is, for a compatible function type, an
  INF outside table 17 (clause 7.2.5.2), which the client refuses to send;
  `Config.Fun` is required.
- Client: a write with execution over several ASDUs sends INF 248 ... 250
  with one RII; staged writes with `BeginWrite`; every ASDU 31 of a
  disturbance transfer is acknowledged (TOO 37/40 negatively and the
  transfer continues; TOO 34 with 65); time sync is stamped at transmission.
- Codec: VSQ, GDD and NDE ranges are checked (VSQ 01H is accepted for a
  single object, as ARIEC103 and Wireshark send it); RES1 of the time tags
  is ignored; INF 73 is accepted with ASDU 4; ASDU 3 and 9 carry up to 127
  measurands (recorded equipment sends 14 and 16; the standard says four
  and nine).
- Interop suite `iec103/interop` (`make interop-iec103`): the clients of
  vitusdong/iec103-dotnet, ARIEC103, Open103 and go-iecp5 replay the
  iec60870-5-interop cases against the server (53 pass, 0 fail, 6 known
  client differences, all ARIEC103's); the client runs against the vitusdong server, whose
  deviations are asserted as known differences.

### Application-layer security (checked against IEC TS 60870-5-7:2025)

- Security statistics reported as M_IT_TB_1, cause spontaneous, at
  configured information object addresses with thresholds
  (`sec.Config.Reports`, `Stat.DefaultThreshold`); counters wrap at 2^31;
  an expired remote certificate is counted as such.
- File deletion needs FILEMNGT (`sec.RequiredPermissionOf`,
  `Endpoint.PermitsASDU`).
- No monitor-direction data to an association whose roles lack MONITOR
  DATA (`sec.ErrNotPermitted`).
- Key usage defaults 24 h / 65535 messages (controlling station; twice that
  at the controlled station), from TS Table 9.
- Over TCP/IP only the 16-octet MACs are accepted by default
  (`sec.Config.Serial` for serial links).

### Behaviour changes

Link-state gating before reset, the balanced receiver address, the MAC
algorithms accepted by default, the key usage defaults, the IEC 103 time
correction default and the unanswered broadcast time sync. Each has an
option that restores the old behaviour where the standard allows it.

### Recorded traffic

- `telecontrol`: an activation termination that arrives right after a
  command's confirmation, before `Command` returned, now reaches the
  handler instead of being consumed by the finished request (found by
  replaying a recorded SEL RTAC select-before-operate against
  `iec101/client`; it depended on timing). Each request knows the answer
  that ends it; nothing is handed to a request after that.
- IEC 101 corpus (`iec101/testdata/captures`): SEL RTAC serial-line
  captures and an Energisa utility's lines (level B), generated captures
  (E). Every frame decodes and encodes back byte for byte, the link
  procedures check out, Wireshark agrees; the recorded stations are
  replayed against `iec101/client` and `iec101/server`.
- IEC 103 corpus (`iec103/testdata/captures`): SEL RTAC excerpts (B) and
  the ARIEC103 vectors (E). ASDU 9 with 14 and 16 measurands, sent by the
  recorded equipment, is refused as before (LIMITATIONS.md).
- IEC 102: a meter's frame log and the gisce test frames kept for the
  coming work, FT 1.2 checked.
- IEC 104 corpus: 36 more public captures (Industroyer2, an MIO8 RTU,
  Wireshark issues and wiki, ITI, nDPI, EmreEkin) under the corpus, oracle
  and replay suites.
- Shared capture reading in `internal/pcapio` (with the SEL RTAC serial
  link type) and FT 1.2 link analysis in `internal/serialcap`; fuzz seeds
  for `ft12`, `asdu` and `iec103` from the recordings.
- `make captures-verify` covers every corpus; `make captures-extended`
  runs the IEC 104 suites again (it pointed at removed paths), and the
  capture cache is git-ignored where the script writes it.

---

## v0.1.0

**Date:** 2026-11-11
**Previous release:** none

First version of go-iec60870-5.

- IEC 60870-5-104: the client, server, APCI, ASDU codec, file transfer,
  redundancy, TLS and IEC 62351-5 security of go-iec104 v0.3.0 (4a375b3),
  under `iec104/`, `asdu` and `sec`, with all of its tests, captures and the
  interop suite against iec104-interop v0.5.0. The `Logger` interfaces moved
  to the root package `iec60870`; see docs/IEC104_PARITY.md.
- `cp`: the IEC 60870-5-4 time tags, now shared; `asdu.Timestamp` is an
  alias of `cp.Timestamp`. Adds CP16Time2a and CP32Time2a.
- `ft12`: FT 1.2 frames and a resynchronizing stream decoder.
- `link`: IEC 60870-5-2 link procedures, unbalanced primary and secondary,
  balanced station.
- `telecontrol`: the request procedures IEC 101 and IEC 104 share. A
  counter freeze command returns at its confirmation (101:2003 7.4.8);
  delay acquisition is `MeasureDelay` (activation) and `SetDelay`
  (spontaneous), per 101:2003 7.4.12.
- `iec101`: IEC 60870-5-101 controlling station (`iec101/client`) and
  controlled station (`iec101/server`), unbalanced and balanced, with
  `Done`/`Err`, checked against IEC 60870-5-101:2003 (open deviations in
  LIMITATIONS.md). Interop suite `iec101/interop` (`make interop-iec101`)
  against the lib60870-C and cB-Sigma images of iec60870-5-interop.
- `iec103`: IEC 60870-5-103 codec for every compatible type, controlling
  system (`iec103/client`) and protection equipment (`iec103/server`),
  quickstart example. No independent interoperability evidence yet.
- `link` gains optional secondary hooks for IEC 103: `FCBResetHandler`,
  `FlowControlHandler`, `FunctionFilter`.

---
