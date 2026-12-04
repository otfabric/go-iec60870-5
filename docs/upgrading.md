# Upgrading

What an application changes, if anything, when it moves to a release with
a `### Breaking` section in [RELEASE.md](../RELEASE.md).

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
