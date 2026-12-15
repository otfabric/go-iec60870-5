# Limitations

What go-iec60870-5 does not do, or does only partly. IEC 60870-5-104 has its
own list: [docs/iec104/LIMITATIONS.md](docs/iec104/LIMITATIONS.md).

## Scope

- Nothing is certified or conformance tested. Interoperability runs are not
  conformance tests.
- **Standard texts not held** ([docs/STANDARDS.md](docs/STANDARDS.md)):
  IEC 60870-5-102, Amendment 1 of IEC 60870-5-101, edition 2 and
  Amendment 1 of IEC 60870-5-104, parts 1 to 5 (only as profiled by the
  101 and 103 texts) and IEC 62351-5. Behaviour that depends on them is an
  interpretation and marked as such in the per-standard documents.

## Security

- Only IEC 60870-5-104 has security (TLS, and IEC 62351-5 with IEC TS
  60870-5-7). IEC 101, 102 and 103 have none; IEC TS 60870-5-7 covers 101
  and 104 only, and `sec` is not wired into `iec101`.
- **IEC 101 secure authentication is not implemented.** The target is
  IEC 62351-5:2023 with IEC TS 60870-5-7:2025 (A-Profile); it waits for
  the normative texts (IEC 62351-5:2023 is not held), and no
  interpretation is implemented meanwhile. cB-Sigma/iec60870 is an
  interoperability peer, not a source of the standard's meaning.
- Open gaps of `sec` against IEC TS 60870-5-7:2025, detailed in
  [SECURITY.md](SECURITY.md#checked-against-iec-ts-60870-5-72025): the
  curves secp256k1 and X448 (mandatory in the PICS), the contradictory
  width of the controlled station's random data (CGL; we use one octet, as
  cB-Sigma does), crossing Session Initiation Requests accepted, the
  revocation statistics stay 0, and no broadcast session key, IEC 62351-8
  tokens, brainpool, BLAKE2s or certificate revocation.
- The procedures that IEC TS 60870-5-7 delegates to IEC 62351-5 were
  derived from cB-Sigma/iec60870 and are verified against that one
  implementation only.
- Decision points (SEC-R02, [SECURITY.md](SECURITY.md#decision-points-sec-r02)):
  `iec104/server`, `iec101/server`, `iec102/server` and `iec103/server`
  decide every ASDU, and the IEC 104 server admits connections by address,
  redundancy group and TLS. Not
  asked, by design: the APCI of IEC 104 (STARTDT, STOPDT, TESTFR, S
  frames), which the admission of the connection grants and for which the
  standard has no refusal; the IEC 62351-5 key management; undecodable
  ASDUs, ASDUs the roles of an association do not permit and unknown
  common addresses, which the library answers itself; for IEC 101 the
  link procedures of IEC 60870-5-2, including the reset of user process,
  which discards the queued class 1 and class 2 data; for IEC 102 and 103
  the link procedures likewise (the reset of remote link of IEC 102
  empties the class 2 queue; the resets of IEC 103 send the
  identification) and ASDUs to another common address.
- The admission of an IEC 104 connection is asked once by default: a
  session is not re-evaluated when a client certificate expires.
  `server.WithTLSCertPolicy` (and `client.WithTLSCertPolicy`) is the opt-in
  revalidation; expiry alone ends nothing even then, the application's
  `Revalidate` decides. The library does not fetch revocation information
  (CRL, OCSP) itself: `Revalidate` does, from the application's sources.
  `Session.Close` ends a session.
- The certificate policy watches the peer's TLS certificate, not the local
  one, and not the certificates of IEC 62351-5 (`sec`).
- The serial servers (`iec101`, `iec102`, `iec103`) have no decision on
  admission: a serial line has one controlling station, identified only by
  its configured link address. The serial clients restrict nothing of what
  they send.
- IEC 60870-5-103 defines no negative answer for most control-direction
  ASDUs: a request its `Authorizer` refuses is answered only for a general
  command (negative acknowledgement) and the generic write and read
  commands (causes 41 and 43, without data sets); any other is not
  answered. IEC 60870-5-102 has no cause for a refused authorization: the
  default refusal is the mirror with the P/N bit set.
- A callback that ends its goroutine (`runtime.Goexit`) cannot be stopped;
  the library ends what that goroutine served (the session or the station),
  so an `Observer` function, a `Metrics` hook, an `OnRequest` or a
  `sec.Config.OnEvent` that calls it ends a session or stops a station
  although a panic in it changes nothing.

## IEC 60870-5-101

- **Independent interoperability evidence** covers the default field sizes
  and the sets 2/2/2/3, 1/2/1/3, 2/1/2/2 and (balanced) 0/1/1/2 against
  lib60870-C, cB-Sigma and digitalpetri/iec60870 (iec60870-5-interop v0.9.0,
  contract 2.4, pinned by digest); it is interop with these stacks, not
  with field devices. Balanced against a digitalpetri
  station nothing beyond the link start-up interworks: the station does not
  initialize its own direction (an upstream defect, known-bugs.tsv). See
  [INTEROPERABILITY.md](INTEROPERABILITY.md).
- **Line idle after an error.** IEC 60870-5-101:2003 relaxes the
  inter-character rule (6.1: the receiver need not measure gaps), but after
  a receive error a station looks for a line idle of 33 bits (figures 6 and
  9). `ft12.Decoder` cannot see character timing on an `io.Reader`; it
  hunts for the next start character instead, and the checksum rejects
  false frames. What it can see is the time between reads: the stations
  discard a frame whose next octet comes later than `link.Config.FrameGap`
  (default `Timeout`), so a start character in line noise or a peer that
  stopped mid-frame does not swallow the frames that follow. A transport
  that pauses longer than that inside a frame needs a larger `FrameGap`.
- **The FCB is one bit** (IEC 60870-5-2 5.1; also IEC 60870-5-102 and
  -103): a repetition that a transport delivers after the primary's next
  message is a new message to the secondary and is executed again. A
  serial line delivers in order; over a transport that may reorder or hold
  back frames (a terminal server, a radio link with retransmission) keep
  `link.Config.Timeout` above its worst delay. The chaos suites found it
  when they let frames of the primary overtake each other; they now keep
  primary messages in order (`link.TestRepetitionAfterTheNextMessage`).
- **One controlled station per client.** The link layer filters by address
  and a `link.Primary` can poll several secondaries, but `iec101/client`
  serves one link address. Multidrop polling needs one client per address on
  separate lines, or the link layer directly.
- **No file transfer** and **no application-layer security** over IEC 101,
  although the ASDU codec carries the file transfer types.
- **Class assignment** is the application's: `server.Send` queues class 1,
  `server.SendClass` chooses. The library does not move class 2 data to
  class 1 when class 2 is empty.
- **No way to clear the class queues.** The IEC 104 server has
  `Server.ClearEvents` for a reset process with QRP 2; the IEC 101 server
  has no counterpart yet.
- **Balanced test function** is sent every `TestInterval` regardless of
  other traffic.
- **No transaction identifier.** IEC 60870-5-101 has none: the client
  recognises an answer by type identification, common address,
  information object address, cause of transmission and, for commands,
  the command state and the select/execute bit (`telecontrol.Mirrored`
  lists what is compared per type and why). A request that ends before
  its answer (at its deadline, say, or because the link went down after
  it was sent) stays registered until that answer came, `Close`, or
  `Config.AbandonTimeout` (default: the request timeout) passed, also
  when the link is initialized again in the meantime: a confirmation is
  accepted only for the request it answers. The late answer reaches the Handler and
  `Config.OnEnded`; an identical request meanwhile returns an error
  wrapping `telecontrol.ErrBusy` and `telecontrol.ErrPending`. An answer
  that arrives later than the request timeout plus `AbandonTimeout` can
  still be taken by a later identical request. The comparison of command
  state and select/execute bit is defence in depth there (a late ON
  confirmation never completes OFF, a Select never confirms an Execute),
  but it does not tell two setpoints of the same address with different
  values apart. Set `AbandonTimeout` above the station's longest answer
  time. When `OnEnded` reports an unknown outcome, read the state again
  (an interrogation or a read) before acting on it.
- **A link acknowledgement is not an execution.** The server's link layer
  acknowledges a frame when its ASDU is queued for the Handler; a command
  still queued when the server is closed is never handled or answered.
  `Close` reports each such ASDU (`server.OutcomeDropped` to `OnRequest`,
  and one Warn entry with the counts), but the controlling station learns
  only from the missing confirmation: only ACT_CON confirms that the
  station took a command. Close does not hand queued commands to the
  Handler, whose confirmations could no longer be sent.
- **Requests from the Handler.** `client.Config.Handler` runs behind a
  queue of 256 ASDUs that nothing empties while it runs, so a request
  made from it (or from `OnState` on a client goroutine) returns
  `iec101.ErrInHandler` at once and is not sent. Issue requests from
  another goroutine. In unbalanced transmission `Send` and `SetDelay`
  from the Handler return `iec101.ErrInHandler` too: the poller that
  would send them waits for room in that queue. In balanced transmission
  they are still sent, by the supervisor, and wait for the link layer.
- **Open deviations from IEC 60870-5-101:2003:**
  - While busy, reset of remote link (0) is still acknowledged, where
    figures 6 and 9 show NACK with DFC = 1.
  - The default link time-out (1 s) is short for slow lines: 101 6.2.2
    gives the formula (e.g. 2.25 s at 1200 bit/s with 240-octet frames).
    Set `link.Config.Timeout` from the line speed.
  - The 101 profile checks are opt-in (`iec101.Params.Strict`).
  - No automatic interrogation after end of initialization or link
    recovery (7.4.5): the application issues it. The server does not apply
    the transmission delay to clock synchronization (7.4.6, 7.4.12).
  - The balanced receiver address (6.2.1.2) is backed by the text and a
    manual run against lib60870-C only.

## IEC 60870-5-102

- **We do not hold the standard's text.** All layouts and procedures are
  interpretations of vendor documentation (Beckhoff TS650x), recorded
  traffic of one meter and other implementations; see
  [docs/iec102/INTEROPERABILITY.md](docs/iec102/INTEROPERABILITY.md).
- **Independent evidence for the server only, and only for the REE
  profile as one master uses it**: gisce/iec870ree (the iec102-gisce image
  of iec60870-5-interop, contract 2.2) runs its session, integrated totals
  (C_CI_NT_2, C_CI_NU_2), clock, product and tariff requests against
  `iec102/server` with `ree.Session` (18 pass, 0 fail, 0 known
  differences; `make interop-iec102`). Two octets of link and common
  address only; the other read commands (C_CI_NA_2 .. C_CI_NS_2), single
  points, blocks and the REE configuration requests are not exercised; the
  tariff answers come from the suite's handler, not from `iec102/server`.
  The client has no independent peer: we found no open controlled station
  (meter), so its evidence is the recorded traffic of one meter.
- The layout of M_EI_NA_2 (70) is unknown (carried raw); signatures are not
  checked; the server has no class 1 or spontaneous data and does not
  enforce a session; one station per client.
- After a request ends before its answer is complete, the next request
  first polls the station until that answer has ended: its termination,
  its refusal, or its confirmation or reply by the rule the ended request
  waited with; a poll the station answers without data does not end it
  (no reset of remote link). When it has not ended within
  `Config.RequestTimeout` of polling for it, summed over the requests
  that poll for it (one whose own context ends sooner leaves the rest of
  the bound to the next), the request fails with
  `iec102.ErrUnfinishedAnswer` without being sent, and the next one no
  longer waits for it: what of that answer arrives later than that can
  be taken by a later request to the same common address.
- `ree.Session.OnSetTime` receives the time b of C_CS_TA_2 as received;
  checking it is the application's. The session state of `ree.Session`
  follows the last access key received: a C_AC_NA_2 with a wrong key
  closes a session that is open.

## IEC 60870-5-103

- Independent evidence is mostly for the server: the clients of
  vitusdong/iec103-dotnet, ARIEC103, Open103 and riclolsen/go-iecp5 replay
  the harness cases against it (53 pass, 0 fail, 7 skipped: 6 known
  client differences, 1 feature a client does not declare). The client has only vitusdong's server to run against,
  which deviates from the standard in its GI answers, command
  acknowledgements and identification: link start-up, clock
  synchronization and the GI termination pass, the rest is unverified
  against an independent server. The server's disturbance transfer is
  exercised by Open103 (its values hit a known Open103 bug); generic
  services, the disturbance list and the client side of both have no
  conforming reference; broadcast synchronization is exercised by no
  reference; the cause 12
  report after a command only towards the reference clients. See
  [docs/iec103/INTEROPERABILITY.md](docs/iec103/INTEROPERABILITY.md).
- One controlling system polls one protection device per client (no shared
  line with several devices).
- Test mode and monitor-direction blocking are left to the application.
- The 23 h rule for the IV bit is tested with a shortened timeout only.
- The time correction covers the frame time, not internal delays.
- The client cannot abort a disturbance transfer. One that ends with
  `ErrInvalid` (a value or channel beyond what its ASDU 26 announced, or
  a channel offered for another FAN) leaves the equipment in its transfer: the client sends no abort (TOO 3,
  9, 17).
- A time synchronization that cannot be applied is answered with ASDU 6
  with IV set; clause 7.4.2 defines no negative answer (interpretation 13
  of [docs/iec103/INTEROPERABILITY.md](docs/iec103/INTEROPERABILITY.md)).
- A request issued from `client.Config.Handler` or `OnState` returns
  `iec103.ErrInHandler` at once and is not sent: the link loop that would
  carry its answers waits for the Handler. Issue requests from another
  goroutine.
- The answers of a time synchronization, of a request for the list of
  recorded disturbances and of a disturbance transfer carry nothing that
  tells which request they answer, nor do the measurands that answer a
  general interrogation. A client request of such a kind that ends before
  its answer (at its deadline, or because the link went down after it
  was sent) holds its kind until that answer came, `Close`, or
  `client.Config.AbandonTimeout` (default: `RequestTimeout`) passed, also
  when the link is initialized again in the meantime;
  an answer that arrives later than `RequestTimeout` plus
  `AbandonTimeout` can be taken by a later request of the same kind. Set
  `AbandonTimeout` above the equipment's longest answer time.
  `client.Config.OnEnded` reports late answers and unknown outcomes; read
  the state again (a general interrogation, a generic read) after an
  unknown outcome of a command or generic write before acting on it.
- A generic data element is never split over several ASDUs (the GDD CONT
  bit); long answers are split by element.
- The 15 s limit on DFC (cl. 6.3) is not enforced.
- Interpretations of the text are listed in
  [docs/iec103/INTEROPERABILITY.md](docs/iec103/INTEROPERABILITY.md).
