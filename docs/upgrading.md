# Upgrading

What an application changes, if anything, when it moves to a release with
a `### Breaking` section in [RELEASE.md](../RELEASE.md).

## v0.24.0

Every client, server, group and link station.

- **The Logger and the IEC 104 Metrics run on a goroutine of their own,
  behind a queue of 1024 entries.** Nothing to change unless your code
  reads a log entry or a Metrics count right after the call that produced
  it: the entry may not be written yet, so wait for it. Entries that find
  the queue full are dropped; `DroppedObservations()` (clients, servers,
  groups) and `DroppedLogEntries()` (link stations) count them. Entries
  queued before `Close` returned may be written after it, so a logger
  whose sink you close after `Close` should accept a late call. A call of
  the Logger or Metrics still running when the close completes is counted
  in `AbandonedTotal()`, and in `Abandoned()` until it returns.

  To have every entry and Metrics call made before you read the log or
  the counts, or close the logger's sink, call `FlushObservations` after
  `Close` (`FlushLogEntries` on a link station), with a context of your
  own that bounds the wait: a Logger or Metrics method that does not
  return holds it until that context ends. Do not call it from a Logger
  or Metrics method; there it returns `iec60870.ErrFlushFromObserver`.

  ```go
  _ = c.Close()
  ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
  defer cancel()
  if err := c.FlushObservations(ctx); err != nil {
      log.Printf("log entries or Metrics calls still queued: %v", err)
  }
  if n := c.DroppedObservations(); n > 0 {
      log.Printf("%d log entries or Metrics calls dropped", n)
  }
  ```

- **Security entries have a queue of their own: the Logger is called on
  two goroutines at once, in order per kind.** Refusals of a request or a
  connection, TLS certificate refusals and the other security entries
  (OBSERVABILITY.md lists them) are written on their own goroutine, from a
  queue of 256 that ordinary entries cannot fill;
  `DroppedSecurityLogEntries()` counts what it dropped. Nothing to change
  if your Logger is safe for concurrent use, as a `slog.Handler` behind
  `iec60870.NewSlogLogger` is. A Logger that is not must take a lock; one
  that needs the entries of both kinds in one order must order them by
  time or by the fields.

  ```go
  if n := srv.DroppedSecurityLogEntries(); n > 0 {
      alert("%d security log entries dropped", n)
  }
  ```

- **`sec.Config.OnEvent` is called on a goroutine of its own, after the
  call that made the event.** Each `sec.Endpoint` tells its security
  events in order on its own goroutine for them, never on the IEC 104
  link's, so an `OnEvent` that blocks no longer holds a session or a
  client. It may now run at the same time as your Logger, Metrics and
  handlers: make it safe for concurrent use. At most 256 events
  (`sec.EventQueueLength`) wait for it; `Endpoint.DroppedSecurityEvents()`
  counts the ones dropped, and those of an `OnEvent` that ended its
  goroutine, which no longer ends the session or closes the client. To
  read what `OnEvent` recorded, wait for it first, with a context that
  bounds the wait: `FlushObservations` of the client or server covers the
  events of its endpoints, `Endpoint.FlushSecurityEvents` those of one
  Endpoint. An IEC 104 server tells the events of connections that do not
  carry an association yet on a queue of their redundancy group, with
  its own goroutine and bound; `Server.DroppedSecurityEvents()` counts
  what it drops, and `FlushObservations` waits for it.

  ```go
  ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
  defer cancel()
  if err := ep.FlushSecurityEvents(ctx); err != nil {
      log.Printf("security events still queued: %v", err)
  }
  if n := ep.DroppedSecurityEvents(); n > 0 {
      alert("%d security events dropped", n)
  }
  ```

## v0.22.0

The IEC 101 client.

- **A request whose frame a link response refused is held**
  (`link.ErrNack`, `link.ErrNotFunctioning` or `link.ErrNotImplemented`
  without `telecontrol.ErrNotSent`). Do not repeat it on that error: its
  outcome comes through the Handler and `Config.OnEnded`. When that
  outcome leaves it unknown (the abandon timeout), read the state of the
  process before making it again:

  ```go
  err := c.Command(ctx, ca, cmd)
  switch {
  case errors.Is(err, telecontrol.ErrNotSent):
      // Not transmitted: repeat it when the link is up again.
  case errors.Is(err, link.ErrNack):
      // Refused after its frame went out: it may still be confirmed.
      // Do not repeat it; its outcome comes through Config.OnEnded.
  }
  ```

Every client, server and group.

- **`Close` waits for the application's callbacks at most the drain
  timeout** (5 s, `iec60870.DefaultDrainTimeout`). After that it returns
  an `*iec60870.ShutdownError`, and the callbacks still running finish on
  their own. If a callback of yours may run longer than that at the close,
  raise the bound. If it must not outlive the close, return from it when
  its context ends or when the station closes.

  ```go
  srv, err := server.New(h, server.WithDrainTimeout(30*time.Second))
  // ...
  var se *iec60870.ShutdownError
  if err := srv.Close(); errors.As(err, &se) {
      log.Printf("closed; %d callbacks still running", se.Running)
  }
  ```

  For iec101, iec102 and iec103 set `Config.DrainTimeout`. `Abandoned()`
  reports how many callbacks the close left running that have not yet
  returned, and `AbandonedTotal()` how many it left in all.

## v0.21.0

The IEC 101 client and `telecontrol.Requester`.

- **A request whose link exchange failed after its frame went out is
  held** (`iec101.ErrLinkDown` wrapping `link.ErrTimeout`). The station
  may have taken it and may still confirm it. Repeat a request of the
  same kind after the ended event or the abandon timeout, as for a
  request that ended at its deadline:

  ```go
  err := c.Command(ctx, ca, cmd)
  switch {
  case errors.Is(err, telecontrol.ErrNotSent):
      // Not transmitted: repeat it when the link is up again.
  case errors.Is(err, iec101.ErrLinkDown):
      // It may have reached the station: wait for Config.OnEnded or
      // read the state of the process before repeating it.
  }
  ```
- **A request queued when the link goes down returns
  `iec101.ErrLinkDown` at once**, wrapping `telecontrol.ErrNotSent`; it
  is not held. Code that waited for the context's error in that case
  gets `iec101.ErrLinkDown` instead.
- **A request whose context had ended is not sent**, is not held, and
  `Config.OnEnded` is not told of it.
- **An application's `Requester.Send`** marks the error of a request it
  did not transmit with `telecontrol.NotSent`; any other error now holds
  the request.

## v0.20.0

Controlling stations: the IEC 101, IEC 102, IEC 103 and IEC 104 clients
and `telecontrol.Requester`.

A request that returns without its answer (its context ended, it hit
`MaxResult`, or the link or the started period ended after it was sent)
no longer hands that answer to the next request of its kind. It stays
registered until the answer came, the abandon timeout passed, the
connection ended (IEC 104) or the client was closed, and the outcome is
reported to a new callback (the IEC 102 client instead drains that answer
before its next request, see below).

- **A request of the same kind returns `ErrBusy` and `ErrPending` while
  an ended one is held.** Who notices: code that repeats a timed-out
  request at once, or that retries on `ErrBusy` in a tight loop. The
  error wraps both sentinels, so existing `ErrBusy` handling still
  classifies it. Wait for the outcome of the earlier request, then try
  again:

  ```go
  // IEC 104; iec101 and iec103 have Config.OnEnded with the same role.
  c, err := client.New(addr, client.WithEndedHandler(func(e telecontrol.Ended) {
      // Runs on the client's notice goroutine: hand it on, do not block.
      if e.Late == nil {
          // Outcome unknown (e.Err says why): read the state of the
          // process (an interrogation or a read) before acting on it.
      }
  }))
  ...
  err = c.Command(ctx, ca, cmd)
  if errors.Is(err, iec104.ErrPending) {
      // The previous command to this object may still be confirmed:
      // repeat after its ended event, or after the abandon timeout.
  }
  ```

- **IEC 104 client: an answer that is overdue ends the connection.** When
  an ended request's abandon timeout (`WithAbandonTimeout`, default: the
  request timeout) passes while the connection is up, the client ends
  the connection with an error wrapping `iec104.ErrConnectionLost` and
  `iec104.ErrAnswerOverdue` (logged at Warn, counted by
  `Client.StaleTimeouts`). The trigger is always that: an ended request's
  abandon timeout expiring while its connection is up. With
  `WithReconnect` the client connects again; without it the client stays
  disconnected, the state handler is told the cause, and requests return
  an error wrapping `iec104.ErrNotConnected` and that cause, so
  `errors.Is(err, iec104.ErrAnswerOverdue)` tells it from a peer
  disconnect.
  In a `Group` the end follows the transport-failure path: the group
  switches to another connection as it does when a connection fails.
  Who notices: an application whose station regularly answers later than
  the request timeout. Raise the request timeout or `WithAbandonTimeout`
  above the station's longest answer time; after a reconnect, interrogate
  before acting on state.

  ```go
  c, err := client.New(addr,
      client.WithRequestTimeout(5*time.Second),
      client.WithAbandonTimeout(30*time.Second), // the station's worst case
      client.WithReconnect(client.Reconnect{}),
  )
  ```

- **A request that the end of the link (serial) or of the started period
  (IEC 104) fails is held as well.** It still returns
  `iec101.ErrLinkDown`, `iec103.ErrLinkDown` or `iec104.ErrNotStarted`,
  but after the link is initialized again, or after `StartDT`, a request
  of the same kind returns `ErrBusy` and `ErrPending` until its answer
  came or the abandon timeout passed. In the IEC 104 client `WithRetry`
  waits for the reconnect after a connection end before the next attempt.

- **Stricter command matching.** A confirmation of a single, double or
  regulating step command completes only the request with the same
  command state and select/execute bit; of a set point only the request
  with the same select/execute bit; of a bitstring command only the
  request with the same bitstring. `telecontrol.Mirrored` lists what is
  compared per type. Who notices: a station that confirms with a command
  state or select/execute bit other than the request's (none of the 2024
  station mirrors in the recorded captures does). Such a confirmation now
  reaches the Handler and the request ends at its deadline.

- **IEC 103 client: `ClockSync` and `DisturbanceList` take turns.** A
  concurrent call waits for the one in progress within its context
  (before, both took the first answer); give it a context long enough for
  both.

- **IEC 102 client: `iec102.ErrUnfinishedAnswer`.** The request after one
  that ended before its answer was complete polls until that answer's
  end; when it has not ended within `Config.RequestTimeout`, the request
  fails with `iec102.ErrUnfinishedAnswer` without being sent. Treat it
  like a timeout and repeat the request.

- **`telecontrol.Requester.FailAll` holds the requests it fails;
  `ReleaseAll` releases them.** Code that drives a `Requester` of its own
  calls `ReleaseAll` when it closes, and `FailAll` when the link is lost.

## v0.19.0

All stations.

- **IEC 104 client: the start handler runs one call at a time.** Return
  when its context ends: the call for a newer connection waits for the
  running one, and a waiting call whose connection has ended meanwhile
  does not run (logged at Warn, counted by `Client.StartHandlerSkipped`).
  A start handler that returns when its context ends is called for every
  connection, as before; one that relied on overlapping with the call for
  an earlier connection does its work on a goroutine of its own.
- **The end of a close runs on the goroutine of the last callback.** After
  a `Close` from a callback, or a `Shutdown` whose context ended,
  StateClosed (serial stations) and "disconnected" (IEC 104 client) are
  told on the goroutine of the callback that returns last. Do not rely on
  them arriving on a goroutine of their own; they still come one at a
  time and last.
- **IEC 104 server: `Close` from the accept filter, a TLS handshake
  callback or `Observer.Connection` returns at once**, as from any other
  callback; call `Close` from another goroutine to wait.
- **Waits for a state notification end with the close.** An iec102 client
  request, and the IEC 104 client's `Connect`, `StartDT`, `StopDT` and
  `Switchover`, return once the client is closed even if the state
  handler is still running on another goroutine.

## v0.17.0

IEC 104.

- **Client Handler on its own goroutine.** The client matches answers
  before it queues an ASDU for the Handler (256 places), so a slow Handler
  no longer delays the requests of other goroutines. A Handler still sees
  every ASDU once, in order, and "disconnected" after its last call; it
  may see ASDUs after `StopDT` returned and after "stopped" was reported
  for a change that followed them.
- **`Connect`, `StartDT`, `StopDT`, `Group.Switchover`** return when their
  context ends even if another goroutine is still in the state or switch
  handler; their notification is delivered after that call. Do not take
  their return as proof that the handler has seen the change when the
  context ended.
- **`TLSCertPolicy.Revalidate`** must decide within t0 at establishment:
  a later decision refuses the connection.
- **`Close` from `Metrics.OnFrameSent`/`OnFrameReceived`** (or the logger,
  or `sec.Config.OnEvent`) returns at once instead of hanging.

## v0.16.0

Serial stations (`link`, `iec101`, `iec102`, `iec103`).

- **OnState for StateUp runs on the goroutine that calls the Handler** in
  the serial servers (iec101 unbalanced, iec102, iec103), after the reset
  of remote link is acknowledged and before the Handler gets anything
  received after it. An OnState that did work the link layer's first
  answers relied on does it elsewhere; a slow OnState delays the Handler,
  not the link. An OnState that ends its goroutine stops the server with
  the standard's `ErrCallbackExited` instead of `link.ErrCallbackExited`.
- **An undecodable ASDU is reported from the goroutine that calls the
  Handler** (iec101 and iec103 servers), in the order received, and it
  is refused like any user data while the queue to that goroutine is full.
- **`Send` of a serial server whose transport failed returns an error**
  wrapping `ErrClosed`. Check it; the station sends nothing any more.
- **iec101 client, unbalanced: `Send` and `SetDelay` from the Handler
  return `iec101.ErrInHandler`.** Call them from another goroutine.
- **A serial client whose Handler or OnState calls `runtime.Goexit` is
  stopped**, with `Err` wrapping `ErrCallbackExited`.
- **iec101 balanced client: user data that finds the Handler's queue full
  is refused** (NACK with DFC), or lost and counted (`NoReplyDropped`)
  for user data without reply. Keep the Handler fast or hand its work on.
- **iec101 server: `Close` reports what it drops.** `OnRequest` gets
  `OutcomeDropped` for each command acknowledged and not handled; a
  switch over `Outcome` without a default handles it. A link
  acknowledgement never meant execution: wait for ACT_CON.
- **`link`: OnFrame for a sent frame runs without the station's lock**,
  and a frame stopped by `Close` meanwhile is reported and not written.
  A transport whose `Read` or `Write` panics stops the station instead of
  the process.
- **iec102 client: `undecodable ASDU dropped` and `handler queue full,
  ASDU dropped` are logged once per request, after it, with `count`.**
- **iec103 server: a disturbance data order received before a reset is
  dropped** (Debug `disturbance order received before a reset dropped`).

## v0.15.0

IEC 104 controlled station (`iec104/server`).

- **Over TLS, only a connection with a verified client certificate
  becomes the active connection of a redundancy group.** This holds for
  declared groups (`WithRedundancyGroups`) and for the `default` group,
  with `WithTLS` and with a TLS listener given to `Serve`. A connection on
  which the `tls.Config` verified no client certificate (`ClientAuth`
  `NoClientCert`, `RequestClientCert` or `RequireAnyClientCert`, or
  `VerifyClientCertIfGiven` with a client that sends none) gets its
  STARTDT con, closes no other connection and receives no event of
  `Server.Enqueue`. A station whose controlling stations connect over TLS
  without client certificates and that relies on the event queue or on a
  takeover gives them client certificates and sets `ClientAuth:
  tls.RequireAndVerifyClientCert` with `ClientCAs` (or
  `VerifyClientCertIfGiven`, with every controlling station sending one).
  Until then its queued events wait, and the oldest are dropped when the
  queue is full. `Server.Broadcast`, `Session.Send` and the answers to
  requests are unchanged. When `WithTLS` is set, `ClientAuth` is not
  `RequireAndVerifyClientCert` and the `tls.Config` has no
  `GetConfigForClient`, the server logs a warning once (`redundancy groups
  switch only to connections with a verified TLS client certificate`):
  `server.New` with `WithRedundancyGroups`, and otherwise the first
  `Server.Enqueue`, so that a station that queues events for the
  `default` group is told too. There is no option to restore the earlier
  behaviour.

## v0.14.0

IEC 104 controlled station (`iec104/server`).

- **One source takes at most its share of the connections without a
  session.** A source is one IPv4 address, or one IPv6 /64 prefix. By
  default its share is one eighth of the smaller of
  `WithMaxPendingConnections` and `WithMaxSessions`, at least one: 8 of
  the default 64, and 1 for a bound below 16. A connection beyond it is closed as it is
  accepted and reported in a batch as the new `RejectAddressLimit`
  (logged as `connections rejected` with `reason` `address admission
  limit reached`). A station that has several controlling stations
  behind one address (a NAT gateway) which connect at the same moment,
  or whose controlling stations hold several connections in the TLS
  handshake at once, sets `WithMaxPendingPerAddress`. An
  `Observer.Connection` that switches over `RejectReason` handles the new
  value.
- **One source starts at most one call of the `WithSecurity` endpoint
  factory at a time.** While a call that a connection of one IPv4
  address or IPv6 /64 started runs (abandoned or not), a message from that
  source naming another AIM nobody has associated is discarded, logged as
  `no association for the controlling station` with an error saying too
  many calls run for this address. Controlling stations behind one
  address (a NAT gateway) that are first heard at the same moment are
  made their associations one after another: the later ones repeat their
  message, as for a factory call that did not return in time.
- **With `WithSecurity` and without `WithRedundancyGroups`, a STARTDT
  alone no longer takes the event queue.** The queue of `Server.Enqueue`
  goes to the connection that started last among those bound to their
  association; a connection gets it when it is bound while started. A
  controlling station that sends STARTDT and then authenticates gets the
  queue as before, once its first security procedure completes, so events
  queued meanwhile wait until then. Declared redundancy groups and
  stations without security are unchanged.

IEC 62351-5 (`sec`).

- **A connection that has not authenticated does not use `Config.Rand`.**
  The random data of the answers it gets (Association Response, Session
  Response) comes from `crypto/rand`, and what it sends neither reads
  `Config.Rand` nor waits for it. `Config.Rand` serves the connection that
  carries the association, and its first read starts when a connection is
  bound or attached, not when an unbound one sends a key management
  message. An application that relied on every random octet of a
  controlled station coming from `Config.Rand` (a deterministic source in
  a test, say) gets that only on the connection that carries the
  association. Without `Config.Rand` nothing changes.

## v0.13.0

IEC 62351-5 (`sec`).

- **`KeyStore.Save` no longer runs under the Endpoint's lock.** It runs on
  a goroutine of the Endpoint, one call at a time, and the call that
  changed the keys waits for it at most `Settings.SaveTimeout` (default
  1 s). A store that relied on being called on the protocol goroutine (a
  goroutine-local or thread-affine client) must not. A store that may take
  longer than the default sets `Settings.SaveTimeout`; the wait holds the
  connection's protocol goroutine, so keep it well below the remote
  station's reply timeout.
- **Key changes can be refused while a save is uncertain.** After a `Save`
  that did not return within `SaveTimeout`, Update Key Change and Session
  Key Change messages are discarded with `sec.ErrKeyStoreUncertain` until
  a save of the current state returns nil. Watch for the events
  `KEY_STORE_UNCERTAIN` and `KEY_STORE_RECONCILED`, and for
  `Status.StoreUncertain`. A store that can make its write conditional
  implements `sec.FencedKeyStore` (`SaveNewer`, comparing
  `State.Generation`); a store that embeds `sec.MemoryStore` is not one
  unless it implements `SaveNewer` itself.
- **A configured `Config.Rand` is read outside the lock, and fails
  closed.** A source that does not answer within `Settings.RandTimeout`
  (default 1 s) or fails makes the operation that needs random data fail
  with `sec.ErrRandomSource` and reports `RANDOM_SOURCE_ERR`; it no longer
  panics, and `crypto/rand` is never used in its place. A slow source (an
  HSM) sets `Settings.RandTimeout`. Without `Config.Rand` nothing changes.

IEC 104 controlled station (`iec104/server`).

- **At most 64 connections without a session.** A station that expects
  more controlling stations to connect at the same moment, or whose
  accept filter or TLS handshake takes long, sets
  `WithMaxPendingConnections`. A connection beyond the bound is closed as
  it is accepted; the controlling station connects again.
- **`WithMaxSessions` counts connections in the accept filter.** A filter
  that blocks (a lookup of an allow-list over the network, say) holds a
  place within the limit until it returns. Choose the limit with the
  connections in admission in mind, or keep the filter fast.
- **Refusals at a limit come in batches.** An `Observer.Connection` that
  counted `ConnectionRejected` events with `RejectSessionLimit` one per
  connection reads the count from `Err` instead, and gets `Remote` nil;
  `RejectAdmissionLimit` is new. A log query for `connection rejected`
  with `reason` `session limit reached` looks for `connections rejected`,
  whose `count` says how many.
