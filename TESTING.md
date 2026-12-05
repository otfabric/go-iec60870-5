# Testing

How to run each test tier of go-iec60870-5. What is implemented and at which evidence level: [docs/FEATURE-STATUS.md](docs/FEATURE-STATUS.md). Interop results: [INTEROPERABILITY.md](docs/iec104/INTEROPERABILITY.md#verification-status).

## Tiers

| Tier | Command | Prerequisites | Runs in CI |
|---|---|---|---|
| Unit and package tests, race detector | `make test` | none | CI workflow, Go 1.26 and 1.27 |
| IEC 104 end-to-end, on loopback TCP (`iec104/e2e`) | `make e2e` (also part of `make test`) | none | CI workflow |
| IEC 101 end-to-end: client against server over in-memory and lossy lines, unbalanced and balanced, hostile peers, short chaos (`iec101/e2e`) | `make test` | none | CI workflow |
| IEC 103 end-to-end: controlling system against protection equipment, lossy and muted lines, hostile peers, short chaos (`iec103/e2e`); annex B examples (`iec103`) | `make test` | none | CI workflow |
| IEC 102 end-to-end: controlling station against integrated total station, hostile peers, short chaos (`iec102/e2e`); recorded meter traffic and gisce/iec870ree vectors (`iec102`, testdata/innowatt) | `make test` | none | CI workflow |
| Coverage gate | `make coverage-check` | none | CI workflow |
| Per-package coverage floor | `make coverage-pkg-check` | none | CI workflow, `Per-package coverage` |
| Fuzz | `make fuzz` | none | CI workflow, 10s per discovered target; `Extended` workflow, 5 minutes per target |
| Long chaos: IEC 104 over TCP, IEC 101 (unbalanced and balanced), 102 and 103 over a faulty in-memory line | `make chaos` (`CHAOS_PKGS` narrows it) | none | `Extended` workflow, one job per standard; `make test` runs the short default |
| Benchmarks | `make bench` | none | no |
| Examples | `make examples` | none | CI workflow, job Examples |
| Cross-compilation | `make cross` | none | no |
| Recorded traffic, committed captures | `make test` (the capture suites below) | none | CI workflow |
| Recorded traffic, files unchanged | `make captures-verify` (the SHA256SUMS of `iec104`, `iec101`, `iec103` and `iec102/testdata/captures`) | `sha256sum` or `shasum` | CI workflow, job Captures |
| Recorded traffic, the full recordings | `make captures-extended` | network (GitHub), 251 MB | no |
| Recorded traffic, regenerate the tshark oracle, the manifest and the fuzz seeds | `make captures-oracle`, `make captures-manifest` | `tshark` for the oracle | no |
| IEC 104 interop with reference images | `make interop` | Docker | Interop workflow, every pull request except Markdown-only changes |
| IEC 101 interop (lib60870-C, cB-Sigma, digitalpetri) | `make interop-iec101` | Docker | Interop workflow, job `iec101` |
| IEC 103 interop (vitusdong, ARIEC103, Open103, go-iecp5) | `make interop-iec103` | Docker | Interop workflow, job `iec103` |
| IEC 102 interop (gisce/iec870ree against the server) | `make interop-iec102` | Docker; the iec60870-5-interop v0.5.0 image, pinned by digest | Interop workflow, job `iec102` |
| IEC 62351-5 against cB-Sigma/iec60870, in process | `make test-cbsigma` | Go 1.26 (`iec104/interop/cbsigma` is a module of its own) | Interop workflow, job cB-Sigma |

`make check` is the local gate: format, lint, vet, vulnerability scan, capture checksums, tests, per-package coverage, examples and `docs-check` (docsync, as the Docs workflow runs it). It needs `staticcheck`, `golangci-lint` and `govulncheck` on the `PATH`. It fails on the per-package floor; `make coverage-check` fails on the floor of the total.

The `Extended` workflow runs nightly: every fuzz target for 5 minutes and each chaos suite for 20 seeds of 30 seconds. A fuzz failure uploads its inputs as the artifact `fuzz-failures`. It can be started by hand with other durations.

## What each suite does

- **IEC 104 package tests**: `iec104/apci`, `asdu`, `sec` and `iec104/internal/link` test the codecs and the protocol machine; `internal/link` also runs against scripted peers, for what a correct peer never sends.
- **`iec104/e2e`**: the IEC 104 client against the IEC 104 server of this module.
  - `e2e_test.go` runs the station scenarios on the baseline fixture (`internal/station/baseline.json`) over plain TCP, TLS, `k = w = 1`, IEC 62351-5 with HMAC, and IEC 62351-5 with AES-256-GCM over TLS.
  - `matrix_test.go` sends every type identification through both codecs and both protocol machines, repeats this with other field sizes, and wraps the sequence numbers.
  - `features_test.go` covers states, logs, metrics, retries, admission, the event queue and failing requests.
  - `statemachine_test.go` covers start, stop, close and switchover races.
  - The test station (`internal/station`) listens on `127.0.0.1:0`, which the suites dial (`fixture_test.go`, `TestStationListensOnLoopback`); the interop suites, which a container dials, set it to the wildcard.
  - `chaos_test.go` runs seeded random operations while connections are cut.
  - `hostile_test.go` sends broken framing, control fields, sequence numbers, idle and flooding peers, malformed ASDUs and out-of-turn file transfer to the server, and plays a hostile station against the client; each case checks the time bound, that a legitimate client is then served, and goroutines. `FuzzServerStream` (in `hostile_fuzz_test.go`) feeds arbitrary octets to a running server over an in-memory connection.
- **Serial standards against hostile peers and faulty lines** (`iec101/e2e`, `iec102/e2e`, `iec103/e2e`), on the in-memory line of `internal/testutil/serialline`, whose directions drop, duplicate, corrupt, delay, split, truncate and reorder writes and add noise, and whose raw peer writes FT 1.2 octets straight onto it:
  - `hostile_test.go` plays a raw primary against each server (line noise, truncated, oversized and corrupted frames, other and broadcast addresses, secondary frames, function codes the station does not serve, stuck FCB and repetitions with other content, ASDUs of the other standards, malformed ASDUs of every length, request floods, a half-open line with the longest length, slow drip, a reset in the middle of an exchange, a peer that vanishes) and a raw station against each client (silence, noise, wrong functions and addresses, truncated and dripped answers, DFC and ACD floods, class 1 floods, answers that never end, stray answers, undecodable data, NACK and function 14 forever). Each case checks the station's answer or silence, bounded queues, deadlines, that a peer that behaves is served afterwards, that Close returns, and goroutines.
  - `chaos_test.go` (`TestChaos`) runs client and server over the faulty line with concurrent requests and spontaneous data and checks that no command is executed twice, that every request ends, and that the link comes up again when the faults stop. `E2E_CHAOS_SECONDS` and `E2E_CHAOS_SEEDS` apply as for IEC 104.
  - The fuzz targets of the link procedures (`link`: `FuzzSecondary`, `FuzzBalanced` with arbitrary frame sequences, `FuzzPrimary` with arbitrary answers), of `telecontrol.Requester.Dispatch` (`FuzzDispatch`) and of the station receive paths (`iec101/client`, `iec101/server`: `FuzzReceive`; `iec102/server`: `FuzzServe`; `iec102/e2e`: `FuzzClientAnswers`; `iec103/server`: `FuzzDispatch`; `iec103/client`: `FuzzReceive`).
- **Recorded traffic, shared readers**: `internal/pcapio` reads pcap and pcapng (gzip or not; Ethernet, loopback, Linux cooked, raw IPv4 and SEL RTAC serial-line frames) and reassembles TCP per direction; `internal/serialcap` splits FT 1.2 frames out of RTAC lines and TCP streams of serial port servers and checks the link procedures (FCV per function, FCB toggled and kept for repetitions, FCB 1 after a reset, every request answered by a matching response); `internal/testutil/corpus` holds the manifest, SHA256SUMS and tshark-oracle helpers of the serial corpora.
- **Recorded IEC 101** ([iec101/testdata/captures](iec101/testdata/captures/README.md)): `iec101/internal/capture` decodes every frame and ASDU with the manifest's field sizes, encodes both again, checks the link analysis and compares with Wireshark (`TestCorpus`, `TestOracleTshark`, `TestManifest`); `iec101/client/capture_test.go` replays the recorded controlled stations against the client (the client makes the recorded requests through `Interrogate`, `Command` and `Send`; every request must equal the recording and every station ASDU must reach the handler), `iec101/server/capture_test.go` sends the recorded requests to the server and compares the confirmations and terminations it builds.
- **Recorded IEC 103** ([iec103/testdata/captures](iec103/testdata/captures/README.md)): `iec103/internal/capture` does the same for the SEL RTAC excerpts and the ARIEC103 vectors, with the frames the codec refuses or does not re-encode exactly listed with their reason; no replay.
- **IEC 102 frames** ([iec102/testdata/captures](iec102/testdata/captures/README.md)): `iec102/internal/capture` checks FT 1.2 framing and checksum of every frame of a meter log and of the gisce tests.
- **Recorded IEC 104** ([iec104/testdata/captures](iec104/testdata/captures/README.md)): `iec104/internal/capture` reads the captures (pcap, pcapng, gzip), reassembles TCP and checks every conversation's sequence numbers, acknowledgements and procedures; `TestCorpusReencode` decodes and encodes every APDU; `TestOracleTshark` and `TestOracleZeek` compare the decoded fields with Wireshark's (the `*.tshark.tsv.gz` files next to the captures) and with CERT.LV's Zeek logs; `TestManifest` checks testdata/captures/manifest.json. `client/capture_test.go` plays every recorded controlled station against the client (through `Send`, and through the request and file methods), `server/capture_test.go` every recorded controlling station against the server. The comparison rules: sequence numbers are rebuilt from the live link, ASDU octets are compared as recorded, and every difference is classified in the test that finds it. `IEC104_CAPTURE_EXTENDED=1` adds the files of `make captures-fetch`.
- **`iec104/interop`** (build tag `interop`): this module as client and as server against the IEC 104 images of [otfabric/iec60870-5-interop](https://github.com/otfabric/iec60870-5-interop) v0.5.0 (lib60870-C, OpenMUC j60870, wendy512/iec104, cB-Sigma/iec60870, pascaldekloe/part5), pinned by digest in `iec104/interop/harness.go`, the Makefile and `.github/workflows/interop.yml`; keep the three in step.
- **`iec101/interop`, `iec103/interop`, `iec102/interop`** (build tag `interop`): the serial standards against the images of the same harness, pinned in each package's `harness.go`; results in [INTEROPERABILITY.md](INTEROPERABILITY.md), [docs/iec103/INTEROPERABILITY.md](docs/iec103/INTEROPERABILITY.md) and [docs/iec102/INTEROPERABILITY.md](docs/iec102/INTEROPERABILITY.md).
- **`iec104/interop/cbsigma`**: `sec` against cB-Sigma/iec60870 in memory.

## Contract test matrix

The lifecycle contract of every long-lived type, row by row (L1 to L16 of
the otfabric/engineering lifecycle standard), and the tests that check it.
Long-lived types:

- IEC 104: `iec104/internal/link.Link`, `client.Client`, `client.Group`,
  `server.Server`, `server.Session`.
- Serial: `link.Primary`, `link.Secondary`, `link.Balanced`, the clients
  and servers of `iec101`, `iec102` and `iec103`, and
  `telecontrol.Requester` (no goroutine and no Close: only L6 and L7
  apply).
- Not in the matrix: `sec.Endpoint` has no goroutine and no Close (its
  owner is the IEC 104 link, which drives it), and `ree.Session` is not
  long-lived.

Every package whose tests start goroutines checks for leaks with
`internal/testutil/leakcheck`, which compares goroutine stacks, not counts:
`leakcheck.Main` after the package's tests (`link`, `telecontrol`,
`iec101/client`, `iec101/server`, `iec102/client`, `iec102/server`,
`iec103/client`, `iec103/server`, `iec104/client`, `iec104/server`,
`iec104/internal/link`), `leakcheck.Check` in the e2e suites (through
`serialline.Goroutines` in the serial ones).

| Row | IEC 104 | Serial stations | n/a, open |
|---|---|---|---|
| L1 Close twice | `TestPendingRequests`, `TestGroup` (client), `TestServerLifecycle` (server), `TestConnectInTwoSteps` (e2e); `link.Link` closes once | `link.TestL01CloseTwice` (Primary, Secondary, Balanced), `link.TestL01CloseAfterAWriteError`; `iec101/e2e.TestL01CloseTwice` (both modes); `TestCloseTwice` in `iec102/client`, `iec102/server`, `iec103/client`, `iec103/server` | - |
| L2 Concurrent Close | `TestOrderingConcurrentClientClose`, `TestReentrantConcurrentGroupClose` (client), `TestOrderingConcurrentServerClose` (server) | `link.TestL02ConcurrentClose`; `iec101/e2e.TestL02ConcurrentClose`; `TestConcurrentClose` in the iec102 and iec103 clients and servers | - |
| L3 Close during a blocked read | `TestPendingControlFailsOnClose` (link), `TestRequestFailsWhenConnectionDrops`, `TestCloseIsSynchronous` (client), `TestServeEndsWhenTheListenerIsClosed` (server) | `link.TestCloseAndCancel`, `link.TestCloseWithoutCloser` (a transport that is not an `io.Closer`: Close does not wait for its pending Read, and the frame that Read returns reaches no handler), `TestWaitUpCloseWhileWaiting` (iec101 and iec103 clients), `TestRequestsFailWithErrClosed` (`iec101/e2e`, both modes, and `iec103/client`), the "Close returns" checks of the hostile suites | - |
| L4 Close during a write | `TestOrderingSendRacingCloseReturnsLinkError`, `TestWriteFailures` (link) | `link.TestCloseWaitsForTheWriter`, `link.TestCloseWithoutCloserBlockedWrite` (a transport that is not an `io.Closer`: Close does not wait for a writer blocked in `Write`), `link.TestCloseWithoutCloserIdleWriter` | - |
| L5 Close during the handshake | `TestCloseDuringStartDTReportsErrClosed`, `TestConnectClosedWhileSTARTDTIsConfirmed` (client: closed while the link confirms STARTDT, Connect fails with ErrClosed and "disconnected" is told once), `TestTLSHandshakeIsBounded`, `TestTLSHandshakesCountAgainstTheSessionLimit` (server) | `TestWaitUpCloseWhileWaiting`, the hostile "silent station" cases | the iec102 client has no test of its own |
| L6 Cancel a pending request | `TestCancellation` (client), `TestCancelledContexts` (link) | `iec101/e2e.TestRequestDeadlineWhileTheLinkRepeats`, `TestBalancedRequestDeadlineWhileTheLinkRepeats`, `TestBalancedSendAfterItsDeadline`; `iec103/e2e.TestRequestDeadlineWhileTheLinkRepeats`; `telecontrol` `FuzzDispatch` | - |
| L7 Response after the request ended | `TestRequestTakesOnlyItsOwnAnswers`, `TestRequestsAllAtOnce`, `TestRetryWaitsForEarlierAttempt`, `TestOverdueAnswerEndsTheConnection`, `TestOverdueAnswerWithoutReconnect`, `TestEndedRequestsHeldAcrossStartedPeriods`, `TestWaitingRequestHeldAtStopDT`, `TestGroupSwitchoverKeepsEndedRequestsWithTheirConnection`, `TestFileTransfersConflict` (client); `TestDelayedAnswersStayWithTheirRequest` (plain, HMAC and AEAD, an order-preserving delay beyond and within request timeout plus abandon timeout), `TestConfirmationOwedAcrossStopDT` (e2e); `iec104/internal/capture.TestRecordedMirrors` (every recorded station mirror is still matched; a late ON never completes OFF, a Select never an Execute) | `iec102/e2e.TestUnfinishedAnswerNotTaken`, `iec102/client.TestIdenticalRequestAfterAnAbandonedOne`, `TestAbandonedAnswerPacedPastTheDeadline`, `TestAbandonedAnswerWithAGapIsNotTaken`, `TestUnfinishedAnswerBound`; `iec103/e2e.TestStaleGIAnswers`, `iec103/client.TestLateTimeSyncAnswerNotTakenByNext`, `TestRestOfEndedInterrogationStaysOut`, `TestEndedHeldAcrossLinkReinit`, `TestFailedByLinkDownHeld`, `TestTimeSyncsTakeTurns`; `iec101/e2e.TestLateAnswerNotTakenByNextRequest`, `TestConfirmationAcceptedOnlyForItsCommand`, `TestEndedHeldAcrossLinkReinit` (both modes); `telecontrol.TestEndedCommandWaitsForItsConfirmation`, `TestEndedRequestRelease`, `TestMirroredCommands`, `FuzzDispatch`; `iec101/internal/capture.TestRecordedMirrors` | an answer later than the request timeout plus the abandon timeout can still complete a later identical request of a serial client (LIMITATIONS.md); counted by `StaleDropped` and `StaleTimeouts` |
| L8 Response after reconnect | `TestRetryAcrossReconnect` (client), `TestPendingRequestsWhenTransferStops` (e2e) | `iec101/e2e.TestLinkRecovery` | n/a for the serial servers and `link` (no reconnect) |
| L9 Callback calls a public method | `TestRequestFromHandlerFailsAtOnce` (`ErrInHandler`), `TestReentrantStateHandlerDrivesTheClient` (client); server handlers call Session methods throughout | the serial server handlers answer through their station in every e2e suite; `TestRequestFromHandlerFailsAtOnce` in `iec101/e2e` (both modes) and `iec103/client`: a request from the Handler or OnState (in `iec103/client` also OnEnded) returns `ErrInHandler` at once; `iec102/client.TestRequestFromOnState`: OnState runs outside the request slot, and a request it makes is answered | - |
| L10 Callback calls Close | `TestOrderingHandlerCalledAfterCloseFromHandler` (client and server), `TestOrderingCloseFromServerCallbacks`, `TestReentrantCloseFromHandlerStopsReconnecting`, `TestReview2GroupCloseFromStateHandler`, `TestCloseFromTheStartHandler`, `TestCloseWaitsForTheStartHandler` (client), `TestCloseWaitsForCallbacks` (link) | Close from the callback itself: `link.TestL10CallbackClosesSynchronously` (the handlers, OnFrame), `iec101/e2e.TestL10CallbackClosesSynchronously` (Handler and OnState of client and server, both modes), `iec101/e2e.TestC4CloseFromOnStateClosed` and `iec101/e2e.TestC4CloseAfterHandlerPanic` (the server's OnState(StateClosed), both modes; C4 of policy 1.8), `TestCloseFromCallbacksSynchronously` in `iec102/server` (Handler, Clock, OnState), `iec103/client` (Handler, OnState, OnEnded) and `iec103/server` (Handler, OnTimeSync, DisturbanceSource, OnState), `iec102/client.TestCloseFromHandlerSynchronously`, `iec102/client.TestCloseFromOnState`; Close in a new goroutine: `link.TestL10CallbackClosesAsynchronously`, `iec101/e2e.TestL10CallbackClosesAsynchronously`, `TestCloseFromHandler` in the iec102 and iec103 clients and servers | - |
| L11 Slow callback | `TestBurstWithSlowHandler` (server), `TestGroupFailsOverBehindABusyHandler` (client) | `iec101/e2e.TestServerBusySetsDFC` | no slow-handler test for the serial clients |
| L12 Queue at capacity | `TestEventQueueOverflow` (with its dropped counter), `TestCloseWaitsForEventQueues`, `TestFileServerMaxTransfers` (server), `TestReceiveBackpressure`, `TestThrottledLinkStillProcessesAcks`, `TestSecurityOutputSlowAcknowledgementStaysBounded`, `TestSecurityOutputPeerPastWindowIsClosed` (link); the result bounds of the client: `TestInterrogateResultLimit`, `TestListFilesResultLimit`, `TestGetFileSectionLimit`, `TestExchangeQueueBound` | `iec101/e2e.TestServerUnbalancedEdges` (`ErrQueueFull`), `iec102/client.TestHandlerQueueFull`, `iec102/server.TestJunkAndBusy`, `iec103/server.TestClass1QueueFull`, `link` `FuzzSecondary` (response queue bound); the result bounds of the clients, with an allocation budget on the fake clock: `telecontrol.TestCollectResultLimit`, `iec101/e2e.TestInterrogationResultLimit`, `iec102/client.TestRequestResultLimit`, `iec103/client.TestInterrogationResultLimit`, `telecontrol.TestCollectQueueBound`; `iec103/client.TestWaitOverflow` (`ErrOverflow`); `link.TestExchangeEndsWithContextOnFullQueue` (a peer that stops reading), `iec103/server.TestDisturbanceChannelQueuedWhole` (a channel queued all or none), `iec102/server.TestAnswerLongerThanTheQueue` (an answer cut at the queue bound, the default); paced by the polls: `iec102/server.TestPacedAnswer`, `TestPacedAnswerEnds`, `iec102/e2e.TestPacedAnswers` (`PaceAnswers`), `iec103/server.TestPacedChannel`, `TestPacedChannelEnds`, `iec103/e2e.TestPacedChannels` (`PaceChannels`, on and off), on the fake clock where unit | no drop counters in the serial stations; by default server answers are cut at the queue bound (`PaceAnswers`, `PaceChannels` pace them); iec103 tags are not paced |
| L13 Concurrent sessions | `TestOrderingSessionCallbacksOnOneGoroutine`, `TestDefaultGroupKeepsIndependentSessions`, `TestTakeoverStopsThePreviousSessionAtOnce` (a takeover ends the previous session before the STARTDT con of the new one), `TestFileTransfersPerSession`, `TestUnauthenticatedMessageLeavesTheAssociation`, `TestAuthenticatedSessionTakesTheAssociationOver`, `TestPendingAssociationIsShared` (server) | n/a: one line and one peer per station | - |
| L14 Failure during construction | the connect-failure tests of the client, `TestDialerWithoutConnection`; `TestServeRetriesAcceptErrors` (server); validation in `New` before any goroutine | `link.TestConfigErrors`, `iec101/e2e.TestConfigErrors`, the config tests of iec102 and iec103 | - |
| L15 `Shutdown(ctx)` | `TestC11ClientShutdownAbandonsAHeldCallback`, `TestC11GroupShutdownAbandonsAHeldCallback` (client), `TestC11ServerShutdownAbandonsAHeldCallback` (server); `TestCloseDeliversWhatWasAcknowledged` (client) | `TestC11ShutdownAbandonsAHeldCallback` in `iec101/client`, `iec101/server`, `iec102/client`, `iec102/server`, `iec103/client`, `iec103/server`; `iec102/client.TestC11ShutdownCountsAHeldFrameObserver` | - |
| L16 Close racing reconnect | `TestCloseWhileLossIsBeingReportedWithReconnect`, `TestReentrantCloseFromHandlerStopsReconnecting`, `TestReview2GroupCloseRacingSwitchover`, `TestReview2GroupStress` (client) | `iec101/e2e.TestHostileBalancedServer` (Close while re-initializing), `TestWaitUpCloseWhileWaiting` | n/a for types without reconnect |

A callback that does not return normally is logged with its stack and
stops only the station that called it: `TestCallbackThatDoesNotReturnNormally`
in `link` (the station handlers, OnFrame sent and received, OnDiscard),
`iec101/e2e` (Handler and OnState of client and server, both modes),
`iec102/client`, `iec102/server` (Handler, Clock, OnState),
`iec103/client` (Handler, OnState, OnEnded), `iec103/server` (Handler,
OnTimeSync, DisturbanceSource, OnState) and `iec104/client` (Handler, state handler, start handler), and
`iec104/client.TestSwitchHandlerThatDoesNotReturnNormally`; the helper
itself in `internal/callback`. In `iec104/server` such a callback closes
only its session: `TestStateHandlerPanicClosesOnlyItsSession`,
`TestMetricsPanicClosesOnlyItsSession`,
`TestAcceptFilterPanicRejectsOnlyThatConnection`,
`TestEndpointFactoryPanicEndsTheSession`, and
`TestHandlerPanicStopsDelivery` (no ASDU of that session after the
panic). `Done` and `Err` of the iec102 client and
the iec103 server: `TestDoneAndErr`; `Err` of the iec102 server:
`TestErr`.

The `Dialer` and the metrics of `iec104/client` close the
client: `TestHookThatDoesNotReturnNormally` (the Dialer at Connect and
at a reconnect, OnConnect, OnFrameSent, OnFrameReceived, OnDisconnect,
OnRequest, each on the goroutine that calls it) and
`TestMetricsThatDoNotReturnNormally` (every metrics callback, of
`RequestMetrics` included); `TestConnectWhenTheDialerStopsDuringClose`
(a Dialer that stops after Close has closed the client: Connect fails
with ErrClosed). A logger call that does not return normally
loses its entry and nothing else: `internal/logx.TestLoggerThatDoesNotReturnNormally`
(every method, With and DebugEnabled included),
`iec104/client.TestLoggerThatDoesNotReturnNormally` (client and
station) and `iec101/e2e.TestLoggerThatDoesNotReturnNormally` (both
modes, link layers included).

The callbacks of a `tls.Config` end only what they belong to, and
`sec.Config.OnEvent`, an observation, changes nothing: `iec104/client.TestTLSCallbackThatDoesNotReturnNormally`
(GetClientCertificate, VerifyPeerCertificate, VerifyConnection, at
Connect and at a reconnect: the client is closed),
`iec104/server.TestTLSCallbackRejectsOnlyThatConnection`
(GetCertificate, GetConfigForClient, VerifyPeerCertificate,
VerifyConnection, with `WithTLS` and with a TLS listener given to
`Serve`: that connection is rejected and the next is served),
`iec104/e2e.TestSecurityEventHandlerOfTheClient` (the client stays
connected and is served), `TestSecurityEventHandlerOfTheStation` (at the
association and for a request the roles refuse: the session goes on, the
refusal is answered) and `sec.TestOnEventPanicChangesNothing` (the
association and the session key change complete, the panic is logged).

OnState of the serial stations is called one change at a time and in the
order of the changes, StateClosed last, also when Close runs while a call
is in progress: `TestStateNotificationsInOrder` in `iec102/client`,
`iec102/server`, `iec103/client` and `iec103/server`, and
`iec101/e2e.TestServerStateNotificationsInOrder` and
`TestClientStateNotificationsInOrder` (both modes), on the fake clock of
`testing/synctest`. The servers' tests run on a transport that is not an
`io.Closer`, whose pending Read Close does not wait for.

## Callback matrix (policy 1.9)

Rows C1 to C12 of otfabric/engineering `standards/concurrency.md` for every
type that calls application code. A package prefix is relative to the
column (`client.`, `server.` and `e2e.` are the packages of that protocol);
n/a gives the reason. The C11 tests of the `e2e` packages hold a callback
that the close does not call, then close with `Shutdown` and an ended
context, with `Close` from the held callback, and (IEC 104 server and
group) with `Close` from another callback, and check with
`leakcheck.Abandoned`, in a `testing/synctest` bubble, that exactly the
held callback's goroutine is left and, after its release, none. The
details of each row follow the matrix.

| Row | IEC 104 client | Group | IEC 104 server, Session | sec.Endpoint | link | iec101 client | iec101 server | iec102 client | iec102 server | iec103 client | iec103 server |
|---|---|---|---|---|---|---|---|---|---|---|---|
| C1 A callback blocks | `client.TestC5RequestAnsweredWhileTheHandlerIsHeld` | `client.TestGroupFailsOverBehindABusyHandler`, `TestGroupNotHeldByAStateHandler` | `server.TestC1AdmissionSessionsBeyondABlockedFilter`, `TestBurstWithSlowHandler`, `TestAuthorizerBlockingHoldsSession`, `TestC1EndpointFactoryWaitIsBounded` | `sec.TestC1SaveDoesNotHoldTheEndpoint`, `TestC1RandomSourceThatBlocks` | `link.TestExchangeEndsWithContextOnFullQueue` | `client.TestC5BalancedReaderDoesNotWaitForTheHandler`, `TestC11UnbalancedReceiveEndsWithClose` | `e2e.TestC1OnStateUpDoesNotHoldTheLink`, `TestC1UndecodableObserverDoesNotHoldTheLink` | `e2e.TestC8ClientOnStateHeldWhenTheLinkComesUp`, `client.TestHandlerQueueFull` | `server.TestC1OnStateUpDoesNotHoldTheLink` | `e2e.TestC8ClientOnStateHeldWhenTheLinkComesUp`, `e2e.TestRequestDeadlineWhileTheLinkRepeats` | `server.TestC1OnStateUpDoesNotHoldTheLink`, `TestC1UndecodableObserverDoesNotHoldTheLink` |
| C2 A callback re-enters | `client.TestRequestFromHandlerFailsAtOnce`, `TestC2StopDTDoesNotOutwaitItsContext`, `TestReentrantStateHandlerDrivesTheClient` | `client.TestC2SwitchoverDoesNotOutwaitItsContext`, `TestReentrantSwitchHandler` | `server.TestOrderingSessionCallbacksOnOneGoroutine`, `TestBroadcast` (handlers answer through their Session) | `sec.TestC2SaveCallsTheEndpoint` | n/a: OnFrame, OnDiscard and OnStopped are observations; the one call they may make is Close (C4) | `e2e.TestC2SendFromTheClientHandler`, `TestRequestFromHandlerFailsAtOnce` | e2e station handlers answer through `Server.Send` (L9) | `client.TestRequestFromOnState` | e2e handlers answer through Send and Mirror (L9) | `client.TestRequestFromHandlerFailsAtOnce` | e2e handlers answer through the Server (L9) |
| C3 Another API of the library | `e2e.TestC3CallbacksCallTheOtherStation` | `client.TestReentrantConcurrentGroupClose`, `TestReview2GroupSwitchoverFromStateHandler` | `e2e.TestC3CallbacksCallTheOtherStation` | `iec104/server.TestC11ServerCloseWhileKeyStoreSaveIsHeld` (Save holds no lock of the server) | n/a: as C2 | `e2e.TestC3CallbacksCallTheOtherStation` | `e2e.TestC3CallbacksCallTheOtherStation` | `e2e.TestC3CallbacksCallTheOtherStation`, `client.TestC3LoggerDoesNotHoldTheRequestSlot` | `e2e.TestC3CallbacksCallTheOtherStation` | `e2e.TestC3CallbacksCallTheOtherStation` | `e2e.TestC3CallbacksCallTheOtherStation` |
| C4 A callback calls Close | `client.TestOrderingHandlerCalledAfterCloseFromHandler`, `TestCloseFromTheStartHandler`, `TestC4ClientCloseFromAFrameHook`; `e2e.TestC11ClientLeavesOnlyTheHeldCallback` | `client.TestReview2GroupCloseFromStateHandler`; `e2e.TestC11GroupLeavesOnlyTheHeldSwitchHandler` (switch handler, Handler) | `server.TestOrderingCloseFromServerCallbacks`, `TestC4CloseFromAFrameHook`, `TestC4EndpointFactoryClosesTheServer`; `e2e.TestC11ServerLeavesOnlyTheHeldCallback` (Handler, accept filter) | n/a: the Endpoint has no Close; its owner's (IEC 104 columns) | `link.TestL10CallbackClosesSynchronously`, `TestC4CloseWhileOnFrameReportsASentFrame` | `e2e.TestL10CallbackClosesSynchronously`, `TestC11ClientLeavesOnlyTheHeldCallback` | `e2e.TestC4CloseFromOnStateClosed`, `TestC4CloseAfterHandlerPanic`, `TestC11ServerLeavesOnlyTheHeldCallback` | `client.TestCloseFromHandlerSynchronously`, `TestCloseFromOnState`; `e2e.TestC11ClientLeavesOnlyTheHeldCallback` | `server.TestCloseFromCallbacksSynchronously`; `e2e.TestC11ServerLeavesOnlyTheHeldCallback` | `client.TestCloseFromCallbacksSynchronously`; `e2e.TestC11ClientLeavesOnlyTheHeldCallback` | `server.TestCloseFromCallbacksSynchronously`; `e2e.TestC11ServerLeavesOnlyTheHeldCallback` |
| C5 Every reservation is occupied | `client.TestC5RequestAnsweredWhileTheHandlerIsHeld` (Handler queue), `TestC6StartHandlerCallsAreBoundedAcrossReconnects` (start handler) | n/a: no reservation of its own; its clients' (IEC 104 client) | `server.TestC5EndpointFactoryBudget`, `TestC5AdmissionBoundBeforeTheAcceptFilter`, `TestC5PendingShareBySource`, `TestC5PendingShareReleased`, `TestEventQueueOverflow` | `sec.TestMessageForAnEndpointWithoutAConnectionReadsNoRandomSource` | `link.TestSecondaryCountsRefusedNoReplyData`, `TestBalancedCountsRefusedNoReplyData` | `client.TestC5BalancedReaderDoesNotWaitForTheHandler` | `e2e.TestServerBusySetsDFC` | `client.TestHandlerQueueFull` | `server.TestAnswerLongerThanTheQueue` | `client.TestWaitOverflow`, `TestInterrogationResultLimit` | `server.TestClass1QueueFull`; `e2e.TestDFCHeldBack` |
| C6 Timeouts repeat, reconnects | `client.TestC6StartHandlerCallsAreBoundedAcrossReconnects`, `TestC6StartHandlerThatReturnsIsCalledForEveryConnection` | `client.TestReview2GroupStress` | `server.TestC5PendingShareReleased`, `TestC5EndpointFactoryBudget` (abandoned factory calls count) | `sec.TestC1RandomSourceThatBlocks` (one read at a time however often the bound passes) | `link.TestExchangeEndsWithContextOnFullQueue` | `e2e.TestRequestDeadlineWhileTheLinkRepeats`, `TestBalancedRequestDeadlineWhileTheLinkRepeats`; no reconnect | n/a: no request timeouts and no reconnect | `client.TestC3LoggerDoesNotHoldTheRequestSlot` (one request slot); no reconnect | n/a: no request timeouts and no reconnect | `e2e.TestRequestDeadlineWhileTheLinkRepeats`; no reconnect | n/a: no request timeouts and no reconnect |
| C7 A late result | `client.TestRequestTakesOnlyItsOwnAnswers`, `TestTLSCertPolicyLateAnswerAndPanickingObserver` | n/a: no callback of its own returns a result; requests go to the active client | `server.TestC7LateAllowAtEstablishmentRefuses`, `TestAuthorizerLateAllowRefuses`, `TestC1EndpointFactoryWaitIsBounded` | `sec.TestC7RandomSourceThatAnswersWithinTheBound`, `TestC1RandomSourceThatBlocks` | `link.TestLateResponseDiscarded` | `e2e.TestBalancedSendAfterItsDeadline` | `server.TestAuthorizerLateAllowRefuses`; `e2e.TestServerSendAfterTheTransportFailed` | `e2e.TestUnfinishedAnswerNotTaken` | `server.TestAuthorizerLateAllowRefuses`, `TestSendAfterTheTransportFailed` | `e2e.TestStaleGIAnswers` | `server.TestAuthorizerLateAllowRefuses`, `TestAuthorizerClosedWhileDeciding`, `TestC7FaultSelectionBeforeAReset` |
| C8 An observer blocks or fails | `e2e.TestC8ClientStateHandlerHeldDuringStart`; `client.TestMetricsHookPanicChangesNothing` | `e2e.TestC8GroupSwitchHandlerHeld` | `e2e.TestC8ServerObserverHeldWhenAConnectionOpens`; `server.TestObserverPanicChangesNothing`, `TestMetricsPanicChangesNothing` | `sec.TestC8OnEventThatBlocksLeavesTheStateReadable`, `TestOnEventPanicChangesNothing` | n/a: the link tells no state change to an observer; OnStopped follows the stop | `e2e.TestC8ClientOnStateHeldWhenTheLinkComesUp` | `e2e.TestC1OnStateUpDoesNotHoldTheLink` (State is up while OnState is held), `TestC1UndecodableObserverDoesNotHoldTheLink` | `e2e.TestC8ClientOnStateHeldWhenTheLinkComesUp` | `server.TestC1OnStateUpDoesNotHoldTheLink` (State is up while OnState is held) | `e2e.TestC8ClientOnStateHeldWhenTheLinkComesUp` | `server.TestC1OnStateUpDoesNotHoldTheLink`, `TestC1UndecodableObserverDoesNotHoldTheLink` |
| C9 A store commits and fails or hangs | n/a: no store | n/a: no store | `server.TestC11ServerCloseWhileKeyStoreSaveIsHeld` (through sec.KeyStore) | `sec.TestC9SaveThatCommitsAndHangs`, `TestC9SaveThatDoesNotWriteAndHangs`, `TestC9FencedStoreGenerations` | n/a: no store | n/a: no store | n/a: no store | n/a: no store | n/a: no store | n/a: no store | n/a: no store |
| C10 Panic or Goexit | `client.TestCallbackThatDoesNotReturnNormally` (panic and Goexit: Handler, state, start, ended handler, Dialer), `TestTLSCallbackThatDoesNotReturnNormally` (panic and Goexit), `TestHandlerThatEndsItsGoroutineWithMoreQueued`, `TestDialerThatEndsTheReconnectLoop`, `TestMetricsThatDoNotReturnNormally`, `TestTLSCertPolicyRevalidateGoexit` | `client.TestSwitchHandlerThatDoesNotReturnNormally` (panic and Goexit), `TestGroupDialerThatEndsItsGoroutine` | `server.TestCallbackGoexitReleasesSession`, `TestHandlerPanicStopsDelivery`, `TestAcceptFilterGoexitClosesConnection`, `TestC10EndpointFactoryGoexitEndsTheSession` | `sec.TestC10SaveThatFails`, `TestC10RandomSourceThatFails`, `TestC10ControllingRandomSourceFails` | `link.TestReaderCallbackGoexit`, `TestWriterCallbackGoexit`, `TestC10TransportThatPanics` | `e2e.TestC10ClientCallbackGoexit` | `server.TestCallbackGoexitStopsStation`, `TestOnStateGoexitStopsBalancedStation` | `client.TestC10CallbackGoexitStopsTheClient` | `server.TestCallbackGoexitStopsServer` | `client.TestC10CallbackGoexitStopsTheClient` | `server.TestCallbackGoexitStopsServer` |
| C11 Shutdown with an abandoned callback | `e2e.TestC11ClientLeavesOnlyTheHeldCallback`, `TestC11ClientLeavesOnlyTheHeldStateHandler`; `client.TestC11ClientShutdownAbandonsAHeldCallback` | `e2e.TestC11GroupLeavesOnlyTheHeldSwitchHandler`; `client.TestC11GroupShutdownAbandonsAHeldCallback` | `e2e.TestC11ServerLeavesOnlyTheHeldCallback`; `server.TestC11ServerShutdownAbandonsAHeldCallback`, `TestC11ServerShutdownCountsAHeldHandler`, `TestC11ServerCloseWithAbandonedFactory` | `iec104/server.TestC11ServerCloseWhileKeyStoreSaveIsHeld` | `link.Shutdown` does not wait; through a station: `iec102/client.TestC11ShutdownCountsAHeldFrameObserver` | `e2e.TestC11ClientLeavesOnlyTheHeldCallback` (both modes); `client.TestC11ShutdownAbandonsAHeldCallback` | `e2e.TestC11ServerLeavesOnlyTheHeldCallback` (both modes); `server.TestC11ShutdownAbandonsAHeldCallback` | `e2e.TestC11ClientLeavesOnlyTheHeldCallback`; `client.TestC11ShutdownAbandonsAHeldCallback` | `e2e.TestC11ServerLeavesOnlyTheHeldCallback`; `server.TestC11ShutdownAbandonsAHeldCallback` | `e2e.TestC11ClientLeavesOnlyTheHeldCallback`; `client.TestC11ShutdownAbandonsAHeldCallback` | `e2e.TestC11ServerLeavesOnlyTheHeldCallback`; `server.TestC11ShutdownAbandonsAHeldCallback` |
| C12 No callback configured | n/a: no optional callback on the request path; the metrics wrapper exists only when WithMetrics is set (iec104/client/client.go:161-163) | n/a: as the client | `server.TestRequestPathAllocationsUnset` | `sec.TestC12SecureDataAllocations` | n/a: OnFrame and OnDiscard are behind a nil check, before any closure is made (link/link.go:278, 379, 410) | n/a: no optional callback on the request path (Handler and OnState are not on it) | `server.TestDecisionAllocationsUnset` | n/a: as the iec101 client | `server.TestDecisionAllocationsUnset` | n/a: as the iec101 client | `server.TestDecisionAllocationsUnset` |

### Callback matrix: details

| Row | Tests |
|---|---|
| C1 A callback blocks | `iec104/server.TestC1EndpointFactoryOutsideTheGroupLock`, `TestC1EndpointFactoryWaitIsBounded`, `sec.TestC1SaveDoesNotHoldTheEndpoint` (`KeyStore.Save`), `sec.TestC1RandomSourceThatBlocks` (`Config.Rand`), `sec.TestCandidateSessionRequestsLeaveTheAssociationsRandomData` (a slow `Config.Rand` while connections that have not authenticated send Session Requests), `iec104/server.TestC1AdmissionSessionsBeyondABlockedFilter` (`WithAccept`), `iec104/server.TestPendingShareLeavesRoomForOtherAddresses` (`WithAccept` held by one address); serial stations: `iec101/e2e.TestC1OnStateUpDoesNotHoldTheLink`, `iec102/server.TestC1OnStateUpDoesNotHoldTheLink`, `iec103/server.TestC1OnStateUpDoesNotHoldTheLink` (OnState for StateUp blocks: the reset is acknowledged and the link answers), `iec101/e2e.TestC1UndecodableObserverDoesNotHoldTheLink` (both modes) and `iec103/server.TestC1UndecodableObserverDoesNotHoldTheLink` (OnRequest for an undecodable ASDU blocks: the link answers); `iec104/client.TestC5RequestAnsweredWhileTheHandlerIsHeld` (the Handler held: a request made on another goroutine is answered, and the Handler gets every ASDU in order once released) |
| C2 A callback re-enters | `sec.TestC2SaveCallsTheEndpoint`, `iec101/e2e.TestC2SendFromTheClientHandler` (`Send` and `SetDelay` from the client's Handler: `ErrInHandler` in unbalanced transmission, sent in balanced); `iec104/client.TestC2StopDTDoesNotOutwaitItsContext` and `TestC2SwitchoverDoesNotOutwaitItsContext` (a state or switch handler held on another goroutine: `StopDT` and `Switchover` return when their context ends, and the notification follows the held call) |
| C3 A callback calls another API of the library | `iec102/client.TestC3LoggerDoesNotHoldTheRequestSlot` (a logger that blocks holds the request that logs, not the next one), `TestC3CallbacksCallTheOtherStation` in `iec104/e2e` (the server's Handler calls the client; the client's Handler and state handler call `Sessions` and `Broadcast`), `iec101/e2e` (both modes), `iec102/e2e` and `iec103/e2e` (OnState of each station reads both stations) |
| C4 A callback calls Close | `iec104/server.TestC4EndpointFactoryClosesTheServer`, `iec101/e2e.TestC4CloseFromOnStateClosed`, `iec101/e2e.TestC4CloseAfterHandlerPanic`, `link.TestC4CloseWhileOnFrameReportsASentFrame` (OnFrame for a sent frame runs with no lock of the station: a Close from another goroutine does not wait for it on a transport that is not an `io.Closer`); `iec104/server.TestC4CloseFromAFrameHook` (`Session.Close` and `Server.Close` from `Metrics.OnFrameReceived`, on the protocol goroutine, return at once) and `iec104/client.TestC4ClientCloseFromAFrameHook`; `Shutdown` from a callback returns as `Close` does: the L10 close-from-callback tests run with both (`iec101/e2e.TestL10CallbackClosesSynchronously`, `TestC4CloseFromOnStateClosed` with `Shutdown` from the `OnState(StateClosed)` its own close calls, `TestCloseFromCallbacksSynchronously` in `iec102/server`, `iec103/client`, `iec103/server`, `iec102/client.TestCloseFromHandlerSynchronously`, `TestCloseFromOnState`, `iec104/server.TestOrderingCloseFromServerCallbacks`, `iec104/client.TestCloseFromTheStartHandler`, `TestReview2GroupCloseFromStateHandler`) |
| C5 Every reservation is occupied | `iec104/server.TestC5EndpointFactoryBudget`, `TestFactoryShareLeavesRoomForOtherStations`, `TestFactoryShareTakesEightSourcesToUseUpTheBudget` and `TestFactoryShareByIPv6Prefix` (one factory call per source), `iec104/server.TestC5AdmissionBoundBeforeTheAcceptFilter` (`WithMaxPendingConnections`, `WithMaxSessions`), `iec104/server.TestC5PendingShareBySource` and `TestC5PendingShareReleased` (`WithMaxPendingPerAddress`: IPv4 by address, IPv6 by /64), `TestPendingShareCapsOneSource` and `TestPendingShareTakesEightSourcesToFillTheBound` (the default share, one eighth of the bound), `sec.TestMessageForAnEndpointWithoutAConnectionReadsNoRandomSource` and `iec104/server.TestMessageNamingANewAIMReadsNoRandomSource` (the pool of `Config.Rand` is the association's); `iec101/client.TestC5BalancedReaderDoesNotWaitForTheHandler` (the Handler's queue full: the balanced link's reader refuses user data at once), `link.TestSecondaryCountsRefusedNoReplyData`, `link.TestBalancedCountsRefusedNoReplyData`, `iec102/client.TestHandlerQueueFull` (`HandlerDropped`) |
| C6 Timeouts repeat, reconnects | `iec104/client.TestC6StartHandlerCallsAreBoundedAcrossReconnects` (a start handler that ignores its context, ten reconnects: one call runs, the newest waits, the others are counted by `StartHandlerSkipped` and logged, and the waiting call does not run once its connection has ended), `TestC6StartHandlerThatReturnsIsCalledForEveryConnection` (a start handler that returns is called for every connection, none skipped) |
| C7 A late result | `iec104/server.TestC1EndpointFactoryOutsideTheGroupLock`, `TestC1EndpointFactoryWaitIsBounded` (a factory result after every connection stopped waiting is discarded), `sec.TestC1RandomSourceThatBlocks` (a read after `RandTimeout` is discarded), `sec.TestC7RandomSourceThatAnswersWithinTheBound`, `iec104/server.TestC5AdmissionBoundBeforeTheAcceptFilter` (an allow after `Close` opens no session); `iec103/server.TestC7FaultSelectionBeforeAReset` (a selection received before a reset starts no transfer), `TestSendAfterTheTransportFailed` in `iec102/server` and `iec103/server`, `iec101/e2e.TestServerSendAfterTheTransportFailed` (both modes: nothing is queued for a station whose transport failed); `iec104/server.TestC7LateAllowAtEstablishmentRefuses` (a `TLSCertPolicy.Revalidate` that allows after t0 at establishment: the connection is refused) |
| C8 An observer blocks or fails during a state change | held during the change, the committed state is read on another goroutine and the outcome is unchanged after the release: `iec104/e2e.TestC8ClientStateHandlerHeldDuringStart` (State), `TestC8GroupSwitchHandlerHeld` (Active; the group sends meanwhile), `TestC8ServerObserverHeldWhenAConnectionOpens` (Sessions), `sec.TestC8OnEventThatBlocksLeavesTheStateReadable` (Statistics), `TestC8ClientOnStateHeldWhenTheLinkComesUp` in `iec101/e2e` (both modes), `iec102/e2e` and `iec103/e2e` (State of both stations); the C1 OnState tests of the serial servers check State while OnState is held; failing observers: `iec104/server.TestObserverPanicChangesNothing`, `TestMetricsPanicChangesNothing`, `iec104/client.TestMetricsHookPanicChangesNothing`, `sec.TestOnEventPanicChangesNothing` |
| C9 A store commits and fails or hangs | `sec.TestC9SaveThatCommitsAndHangs`, `sec.TestC9SaveThatDoesNotWriteAndHangs`, `sec.TestC9FencedStoreGenerations` |
| C10 Panic or Goexit | IEC 104 client and group: a callback that ends its goroutine (`runtime.Goexit`) stops the client (the group, for the switch handler) with an error wrapping `iec104.ErrCallbackExited` and naming it, as a panic does, and `Close` returns; a Handler that does so with more queued than the queue holds leaves the link free (`iec104/client.TestHandlerThatEndsItsGoroutineWithMoreQueued`); a Dialer or `tls.Config` callback that does so at Connect, at a reconnect or in a group's dial leaves no connection open and no dial marked as running (`TestDialerThatEndsTheReconnectLoop`, `TestTLSCallbackThatDoesNotReturnNormally`, `TestGroupDialerThatEndsItsGoroutine`); each fails at v0.21.0 (the switch handler's with `fatal error: sync: unlock of unlocked mutex`, the others with a client that Close waits for without end). `iec104/server.TestEndpointFactoryPanicEndsTheSession`, `TestC10EndpointFactoryGoexitEndsTheSession`, `sec.TestC10SaveThatFails`, `sec.TestC10RandomSourceThatFails`, `sec.TestC10ControllingRandomSourceFails`; serial clients: `iec101/e2e.TestC10ClientCallbackGoexit` (Handler and OnState, both modes), `TestC10CallbackGoexitStopsTheClient` in `iec102/client` and `iec103/client` (also OnEnded); `link.TestC10TransportThatPanics` (the application's transport `Read` or `Write` panics: the station stops); `TestCallbackGoexitStopsServer` in `iec102/server` and `iec103/server` (OnState for StateUp now on the goroutine that serves the requests) |
| C11 Shutdown with an abandoned callback | No library goroutine is left: `TestC11ServerLeavesOnlyTheHeldCallback` and `TestC11ClientLeavesOnlyTheHeldCallback` in `iec101/e2e` (both modes), `iec102/e2e`, `iec103/e2e` (OnState(StateUp) held) and `iec104/e2e` (the Handler held), `iec104/e2e.TestC11ClientLeavesOnlyTheHeldStateHandler`, `TestC11GroupLeavesOnlyTheHeldSwitchHandler`: `Shutdown` with an ended context, `Close` from the held callback, and `Close` from another callback (the accept filter of a second connection; the group's Handler), then `leakcheck.Abandoned` finds exactly the held callback's goroutine and, after its release, none; each fails at v0.18.0, where the close left a goroutine waiting. `iec104/server.TestC11ServerCloseWithAbandonedFactory`, `iec104/server.TestC11ServerCloseWhileKeyStoreSaveIsHeld`, `iec104/server.TestC5AdmissionBoundBeforeTheAcceptFilter` (`Close` with filters blocked; counted until they return); `iec101/e2e.TestCloseReportsAcceptedCommandsAsDropped` (both modes: `Close` while the Handler holds a command; the commands the link layer acknowledged behind it are reported as `OutcomeDropped`, logged once, and not confirmed); `iec101/server.TestCloseReportsWhatIsQueued` (both modes: an undecodable ASDU behind the held Handler reported as `OutcomeUndecodable`, the queued monitor-direction ASDUs counted, user data after `Close` refused); `iec101/client.TestC11UnbalancedReceiveEndsWithClose` (the poller waiting for room behind a held Handler: `Close` ends the wait); `Shutdown(ctx)` with a held callback (OnState or the state handler, called by the close itself): it returns an `iec60870.ShutdownError` counting 1 and wrapping `context.Canceled`, and with nothing held what `Close` returns, then goroutines are checked after the release: `TestC11ShutdownAbandonsAHeldCallback` in `iec101/client`, `iec101/server`, `iec102/client`, `iec102/server`, `iec103/client`, `iec103/server`, `iec104/client.TestC11ClientShutdownAbandonsAHeldCallback`, `TestC11GroupShutdownAbandonsAHeldCallback`, `iec104/server.TestC11ServerShutdownAbandonsAHeldCallback`, `TestC11ServerShutdownCountsAHeldHandler` (a held Handler is counted), `iec102/client.TestC11ShutdownCountsAHeldFrameObserver` (the link's `OnFrame` is counted), `internal/callback.TestRunning`, `TestShutdown` (one close however often `Shutdown` is called), `TestCounted` |
| C12 No callback configured | `iec104/server.TestRequestPathAllocationsUnset`, `sec.TestC12SecureDataAllocations` |

## Options

| Variable or flag | Effect |
|---|---|
| `E2E_CHAOS_SECONDS` | Duration of each chaos seed, default 2 |
| `E2E_CHAOS_SEEDS` | Number of chaos seeds, default 3 |
| `-short` | Reduces chaos (all four suites) to one seed of one second, skips the 40,000-frame sequence wrap, and reduces the rounds of the crosstalk test in `iec104/client` |
| `FUZZTIME` | Duration of each fuzz target in `make fuzz`, default 30s |
| `CHAOS_SECONDS`, `CHAOS_SEEDS` | Duration and number of seeds of `make chaos`, default 30 and 20 |
| `CHAOS_PKGS` | Chaos suites of `make chaos`, default `./iec104/e2e/ ./iec101/e2e/ ./iec102/e2e/ ./iec103/e2e/` |
| `IEC104_REQUIRE_INTEROP=1` | An interop test that no selected reference can run fails instead of skipping. The Interop workflow sets it |
| `IEC104_INTEROP_ADAPTERS` | Comma-separated subset of `lib60870`, `openmuc`, `wendy512`, `cbsigma`, `part5`, `otfabric` |
| `IEC104_INTEROP_<ADAPTER>_IMAGE` | Image of that reference, to test another build; `IEC104_INTEROP_OTFABRIC_IMAGE` adds an image of this module's own stack (unset by default) |
| `IEC101_REQUIRE_INTEROP`, `IEC102_REQUIRE_INTEROP`, `IEC103_REQUIRE_INTEROP` | As `IEC104_REQUIRE_INTEROP` for the serial suites; `make interop-iec101`, `make interop-iec102` and `make interop-iec103` set them to 1 |
| `IEC101_INTEROP_ADAPTERS`, `IEC103_INTEROP_ADAPTERS`, `IEC10x_INTEROP_<STACK>_IMAGE`, `IEC102_INTEROP_GISCE_IMAGE` | Subset and images of the serial suites (see each `harness.go`) |

## Skips

The tests that can skip are:

- Interop tests skip what a reference image does not declare in `print-capabilities`, and the read cases of j60870 listed as a known bug. Those cases fail when the bug no longer reproduces ([INTEROPERABILITY.md](docs/iec104/INTEROPERABILITY.md#verification-status)). A test that no reference at all can run skips only without `IEC104_REQUIRE_INTEROP=1`.
- Three tests in `iec104/client` skip when their port cannot be bound again.
- `make interop` without Docker fails; it does not skip.

## Coverage policy

The gate is 90% of statements in total, the same value as `coverage-min` in `.github/workflows/ci.yml` and `COVER_MIN` in the Makefile. Each package has a floor of its own, `COVER_PKG_MIN` (90%), checked by `make coverage-pkg-check`. Coverage is measured over `COVER_PKGS` at once, so the e2e suite counts for the packages it exercises; `make coverpkg-check` keeps `coverpkg` in the workflow equal to it. `TEST_PKGS` in the Makefile and `test-exclude-regex` in the workflow define the same packages. Excluded:

| Package | Why |
|---|---|
| `examples/...` | Programs, run by `make examples` |
| `internal/testutil` | Test helpers, no production code |
| `internal/station` | Test station for the suites, no production code |
| `iec104/internal/capture`, `iec101/internal/capture`, `iec103/internal/capture`, `iec102/internal/capture` | Readers and replay of the recorded captures, test infrastructure; their own tests run |
| `internal/testutil/corpus` | Manifest and oracle helpers of the capture suites, no production code |
| `internal/testutil/serialline` | Faulty in-memory line, raw FT 1.2 peers and the goroutine check of the serial hostile and chaos suites, no production code |
| `internal/testutil/leakcheck` | The goroutine leak check of the package tests and the e2e suites, no production code |

The `interop` packages are outside the default build by their build tag, and `iec104/interop/cbsigma` is another module.

## Fuzz regressions

The targets include `FuzzParse` in `iec104/apci`, `FuzzDecode` in `asdu`, `ft12`, `iec103` and `sec`, and the protocol targets of the serial standards listed above. The seeds `testdata/fuzz/<Target>/capture-*` of `apci`, `asdu`, `ft12` and `iec103` are one APDU, frame or ASDU of every shape in the recorded captures of levels A to D (`make captures-manifest` writes them). A new decoder gets a target; `make fuzz` discovers it.

When a target fails, `go test` writes the input to `testdata/fuzz/<Target>/` in the package; CI uploads the same directory as the artifact `fuzz-failures`. To keep it as a regression test:

1. Copy the file into `testdata/fuzz/<Target>/` if it came from CI.
2. Reproduce it: `go test -run '<Target>/<file>' ./<package>`.
3. Fix the decoder and commit the file with the fix. Plain `go test` then runs it on every pull request.

## When CI runs

| Event | Workflow | What runs |
|---|---|---|
| Pull request | `pr.yml` | `docs.yml` (docsync, otfabric-policy) always; `ci.yml`, `interop.yml` unless every changed file is documentation; then `OT Fabric Required Checks` |
| Push to a branch | none | nothing; dispatch `ci.yml`, `interop.yml` to test a branch without a pull request |
| Push to `main` | `docs.yml` | the light checks; the merged commit was tested as the pull request's merge commit |
| Schedule | `extended.yml` | the scheduled runs, on `main` |
| Release | `release.yml` | the release workflow tests the release commit again |

Documentation means an added or modified `*.md` file outside `.github/`, `testdata/` and `vendor/`, other than `AGENTS.md` and `CLAUDE.md`. A deleted or renamed document, or any other file, runs everything. `OT Fabric Required Checks` fails unless every job that applies succeeded; its summary lists them.
