# Security Policy

## Reporting a Vulnerability

If you discover a security vulnerability in `go-iec60870-5`, please report it responsibly.

**Do not open a public GitHub issue for security vulnerabilities.**

Instead, please email **security@otfabric.io**, or open a private advisory on GitHub (the [Security](https://github.com/otfabric/go-iec60870-5/security) tab → **Advisories** → **Report a vulnerability**), with:

- A description of the vulnerability
- Steps to reproduce the issue, ideally a minimal program or test
- The affected version(s)
- Any potential impact you've identified

We will acknowledge your report within 48 hours and aim to provide a fix or mitigation within 7 days for critical issues.

## Supported Versions

| Version | Supported |
|---------|-----------|
| Latest release | Yes |
| Older releases | Best effort |

## Security Considerations

### IEC 60870-5-101, -102 and -103 have no security

The serial companion standards carry no authentication and no encryption,
and this module adds none: the FT 1.2 checksum detects line errors, not
tampering. IEC TS 60870-5-7 profiles security for 101 (and 104) only; `sec`
is wired into IEC 104 only. Keep serial lines and the terminal servers
that carry them on trusted, isolated networks.

Secure authentication for IEC 60870-5-101 is **not implemented**. Its
target is the A-Profile of IEC 62351-5:2023 as IEC TS 60870-5-7:2025
applies it to IEC 101. The work waits for the normative texts (IEC
62351-5:2023 is not held, [docs/STANDARDS.md](docs/STANDARDS.md)); no
interpretation of the serial mapping is implemented in the meantime, and
cB-Sigma/iec60870 is an interoperability peer, not normative evidence.
The 2013 edition (the challenge-response of IEC 62351-5:2013) would be a
separate legacy profile, considered only on demand from devices.

What the serial stations do against a faulty or hostile peer: every frame
and ASDU is checked before use and the decoders and receive paths are
fuzzed; the send queues are bounded (`QueueSize`, `server.ErrQueueFull`);
the hostile-peer suites (`iec101/e2e`, `iec102/e2e`, `iec103/e2e`,
`hostile_test.go`) check that a station stays bounded and serves a peer
that behaves afterwards ([TESTING.md](TESTING.md)). After a pause longer
than `link.Config.FrameGap` the FT 1.2 decoder neither completes an
unfinished frame nor waits for the rest of a rejected one, so the frames
that follow the pause are read. The IEC 103 client keeps a disturbance
record within the NOC channels of NOE values its ASDU 26 announced, and
within the fault (FAN) it selected: an end of transmission (ASDU 31) of
another FAN is skipped, a channel (ASDU 27) offered for another FAN ends
the transfer with `iec103.ErrInvalid`, and a channel whose disturbance
values (ASDU 30) carry another FAN is acknowledged negatively. ASDUs 30
that add nothing to the record (no values, or another FAN) count against
`Config.MaxResult` per channel. By default the IEC 103 server queues the
ASDUs of a channel all or none, and ends a channel that does not fit its
class 1 queue with TOO 37; a record whose longest channel cannot fit the
queue at all is refused at its selection with TOO 34. With
`Config.PaceChannels` (IEC 103) or `Config.PaceAnswers` (IEC 102) the
server queues a long channel or answer as the polls take the queue,
within `QueueSize`, and takes no other request meanwhile: requests wait
in its bounded input and are refused with NACK and DFC when it is full.
The IEC 102 client's
`ReadTotals` and `ReadSinglePoints` keep only the data of the requested
record address. The
IEC 103 server does not apply a time synchronization flagged invalid or
outside the CP56Time2a years 1970 to 2069, and holds its clock offset
within ±36525 days. The IEC 102 client takes as an answer only what
repeats the request's information object, and drains the rest of an
unfinished answer before the next request. The clients of IEC 101, 102
and 103 bound the ASDUs one request collects (`Config.MaxResult`, an
error wrapping `telecontrol.ErrResultLimit`, `iec102.ErrResultLimit` or
`iec103.ErrResultLimit`), so a station that keeps answering ends the
request at the bound instead of growing it until its deadline. A `link`
exchange ends with its context also while its frame waits for room in a
send queue that a peer which stops reading has filled; on a transport
that is not an `io.Closer`, Close does not wait for a writer blocked in
`Write`. A broadcast reaches `SecondaryHandler.UserData` only as send/no
reply in a variable-length frame, and only when the handler's
`FunctionFilter` serves function 4. A
callback of a serial station (a handler, OnState, `link.Config.OnFrame`
and `OnDiscard`) that does not return normally is logged with its stack
and stops that station only; `Err` reports it.

### IEC 60870-5-104 Has No Built-In Security

Plain IEC 60870-5-104 carries no authentication and no encryption: anyone who can reach a station on port 2404 can interrogate it and send it commands, and anyone on the path can read or alter the traffic. The commands operate physical equipment.

- **Keep plain IEC 104 traffic on isolated, trusted networks**; never expose port 2404 to the Internet
- **Use TLS across untrusted networks** (`client.WithTLS`, `server.WithTLS`), the application-layer security of IEC 62351-5 (`client.WithSecurity`, `server.WithSecurity`), or both, or put a VPN or secured gateway in front of the station

### TLS (IEC 62351-3)

- `server.WithTLS` and `client.WithTLS` take a standard `*tls.Config`; the library does not weaken or override it. Set `MinVersion` to TLS 1.2 or later
- For mutual authentication set `ClientAuth: tls.RequireAndVerifyClientCert` and `ClientCAs` on the server and `Certificates` on the client. Without it a TLS server still accepts commands from any client
- **Redundancy groups over TLS**: a TLS connection becomes the active connection of its redundancy group, declared (`WithRedundancyGroups`) or `default`, only when the `tls.Config` verified a client certificate on it (`ConnectionState().VerifiedChains` not empty: `RequireAndVerifyClientCert`, or `VerifyClientCertIfGiven` when the client sent one). A connection without one gets its STARTDT con and takes nothing over: the active connection is not closed and keeps the events of `Server.Enqueue`. TLS that authenticates the server only stays allowed, and its connections never become active; when `ClientAuth` is not `RequireAndVerifyClientCert` (and no `GetConfigForClient` chooses per connection) the server logs a warning once: `server.New` when `WithRedundancyGroups` is set, otherwise the first `Server.Enqueue`. This rule is the library's. IEC TS 60870-5-7:2025 7.3.2 treats each TLS connection of a redundancy group as independent of the others, shares one A-Profile security context over the group and has no authentication on stopped connections; it does not require an authentication before the active connection is switched. `Server.Broadcast`, `Session.Send` and the answers to requests do not depend on it: admission is the `tls.Config`'s, and per-request decisions `WithAuthorizer`'s
- Admission by certificate is the `tls.Config`'s: `VerifyConnection` (or `VerifyPeerCertificate`) sees the verified chains and refuses the connection with an error before a session exists. Authorization per request is `server.WithAuthorizer`'s (below): `Request.Session.Conn()` returns the `*tls.Conn`, whose `ConnectionState().PeerCertificates` identifies the controlling station
- `server.WithTLS` is in force on every listener: `ListenAndServe` listens with it, and `Serve` runs the handshake with it on every accepted connection that is not already a `*tls.Conn`
- Keep private keys out of source control and give key files restrictive permissions (`chmod 600`)
- TLS protects the connection; the application-layer security of IEC 62351-5, below, protects the ASDUs end to end and authorizes per request. The two combine
- An already-expired certificate is refused at establishment: the `tls.Config` verifies the validity period in the handshake (unless the application disables verification with `InsecureSkipVerify` and verifies nothing itself), on the client for the station's certificate and on the server for a client certificate that `ClientAuth` verifies. Tested in both directions (`TestTLSExpiredCertificateRefusedAtEstablishment`, `TestTLSExpiredClientCertificateRejected`) and against the reference stacks (`TestTLSCertificateLifecycleClient`, `TestTLSCertificateLifecycleServer`)

#### Certificate lifecycle (opt-in)

By default a connection's certificate is checked once, in its handshake. A certificate that expires while the connection is established does not end it: public material on IEC 62351-3:2014 says that expiry alone, unlike revocation, does not terminate an existing connection (we do not hold the text; another implementation's reading is not normative), so termination at `NotAfter` is not a default.

`client.WithTLSCertPolicy` and `server.WithTLSCertPolicy` add an opt-in policy (`iec104.TLSCertPolicy`) for the peer certificate of the TLS transport:

- **Observation**: the approaching (`Warning` before) and the passed expiry of the certificate are reported as typed facts (`TLSCertExpiring`, `TLSCertExpired`), keyed by session; the expiry watched is the earliest `NotAfter` of the verified chain. The clock is the `tls.Config`'s `Time` when it is set
- **Revalidation**: `Revalidate(ctx, TLSCheck)` is the application's decision, asked after every handshake before the connection is used, at the warning, at the expiry and every `Interval`. It sees the TLS state (verified chains, stapled OCSP response) and can verify the chain again with revocation (CRL, OCSP) from its own sources. The library fetches nothing
- **Termination is the application's**: an error (or a panic) refuses; at establishment the connection is closed unused, later it is ended with `iec104.ErrTLSCertificateRefused`. At establishment a decision is due within t0 (the connect's context): one that comes after it refuses, whatever it says. Expiry by itself ends nothing
- **Controlled reconnection**: a client with `WithReconnect` establishes a refused connection anew, with a full handshake in which the `tls.Config` verifies the certificate (an expired one fails) and with another revalidation; a renewed certificate is taken (`GetCertificate`, `GetClientCertificate`, or new files and a restart on the other side). A controlling station that reconnects to a server goes through the same checks
- **Scope**: the TLS transport certificates (IEC 62351-3) only. The certificates of the IEC 62351-5 application layer (package `sec`, below) are checked by `sec.Config.Trust` at every Station Association and are not affected; the two are configured and reported separately. The local certificate is the application's to renew through the `tls.Config` callbacks; a renewal applies to the next handshake
- A connection that is not TLS is refused while a policy is set, so that a configured policy is never silently unused

### Application-layer security (IEC 62351-5)

IEC 62351-5 authenticates application messages themselves, on top of or instead of TLS; IEC TS 60870-5-7 says how it applies to IEC 60870-5-101 and -104. Package `sec` implements the A-Profile of the 2023 edition with IEC TS 60870-5-7:2025: `client.WithSecurity` and `server.WithSecurity` switch it on, and [examples/secure](iec104/examples/secure/main.go) shows it end to end.

- **Station Association**: the stations exchange X.509 certificates; each checks the other's against its `sec.Trust` (pinned fingerprints or public keys of self-signed certificates, or Central Authorities with an optional list of subjects). A remote certificate with a key usage extension must allow keyAgreement or digitalSignature, and an authority certificate must be within its validity period unless `IgnoreValidity` is set. ECDH on secp256r1 or Curve25519 and HKDF give the update keys. The remote certificate becomes the association's (`Status().Remote`) only once the procedure has authenticated the remote station
- **Session Key Change**: the controlling station sends fresh session keys, wrapped with AES-256 key wrap, at every connection, after `Settings.KeyLifetime` or `Settings.KeyUses`, and on `Endpoint.Renew`. A controlled station whose keys are not valid asks for new ones. A new Station Association ends the session at the controlled station: the session keys of the earlier association are not accepted again, and the Session Key Change follows
- **Secure Data**: every application ASDU travels in `S_SD_NA_1` with a sequence number, under HMAC-SHA-256 or HMAC-SHA3-256 (16 octets of MAC over TCP/IP; 8 octets on serial links, `sec.Config.Serial`, TS 9.3 and 9.5) or AES-256-GCM, which also encrypts it. A controlled station accepts only the MAC lengths of its link unless `AcceptMAC` and `AcceptDataProtection` list others. An unprotected ASDU, a MAC that does not verify and a sequence number that does not increase are discarded
- **Role-based access control**: `sec.Config.Roles` gives the controlling station roles of IEC TS 60870-5-7 at the station; a request they do not permit is answered with a negative confirmation with cause `asdu.CauseNotAuthorized` and never reaches the handler. The client reports it as `*iec104.NegativeError`. Deleting a file (F_SC_NA_1 with the delete qualifier) needs FILEMNGT (TS 8.2); a role without MONITOR DATA receives no monitor-direction data (types 1 to 44): `Session.Send` fails with `sec.ErrNotPermitted`, `Server.Broadcast` skips the session and `Server.Enqueue` drops the event for it
- **Statistics and events**: the counters of IEC 62351-5 (`Endpoint.Statistics`, 0 to 2^31-1) and its security events with their mnemonics (`Config.OnEvent`). A controlled station reports the statistics listed in `sec.Config.Reports` spontaneously in M_IT_TB_1 at their configured IOAs once they grew by their threshold (TS 5.4.2.3, 9.7; the default thresholds of Table 10). The reports are Secure Data and go to every role: they are security information, not process data (an interpretation: TS 8.2 does not say)
- **Key usage**: the session keys are changed after 24 hours or 65535 messages by default (the lower ends of the ranges of TS Table 9); the controlled station allows twice that. The controlled station stops accepting the session keys the moment they reach their lifetime or `Settings.KeyUses`: it discards the message that finds them so, counts the invalidation (`StatKeyInvalidationsTime`, `StatKeyInvalidationsCount`) and asks for new keys at once; `Ready` and `Status().Ready` report false from then
- **Keys at rest**: `sec.FileStore` keeps the association in a file with mode 0600, so that a restart does not need a new Station Association. The file holds the keys as they are: put it where only the station's account can read it, on encrypted storage, or implement `sec.KeyStore` against a key vault or HSM
- **One association per controlling station**: every security message names its controlling station by the AIM, the controlling station's half of the association ID. `server.WithSecurity` makes the station's association for an AIM when that station is first heard, or refuses it. A connection is bound to that association only once a message on it is authenticated for it: a Station Association or a Session Key Change that completes, or Secure Data that verifies under the current session keys, also when those keys were set up on an earlier connection and are still within their limits, and its sequence numbers increase (a controlling station that keeps its session keys over a reconnect, as cB-Sigma does, sends data under them before it changes them). A Station Association completed on such a connection binds it without session keys. Until then the station answers the connection's key management on a copy of the association and changes nothing of it: the connection that carries the association keeps it, `Session.Security` of the other is nil, and what its messages fail is counted in the association's statistics and events. An association that no message has authenticated is kept only while a connection waits for it; `newEndpoint` is called again when that station is heard next. The connections of one controlling station (a client redundancy group, which shares one `Endpoint`) share its association, carried by the connection that is started; other controlling stations, in the same redundancy group or not, have their own and take nothing over. In the `default` group a connection that is not bound does not take the event queue of `Server.Enqueue` with its STARTDT; it is given the queue once it is bound while started. In a declared group a STARTDT takes the group over with no authentication exchange on that connection first: the group's association is kept, and no data goes out on the connection until a message on it is authenticated; an ordinary ASDU from it is discarded as unprotected (`sec.ErrUnsecured`). With TLS as well, a connection needs a verified client certificate to take a group over (above) and the binding before it is sent any data
- **Challenge data of unauthenticated connections does not draw from the association's random source**: a connection not yet bound takes the random data of its answers (Association Response, Session Response) from `crypto/rand`, and what it sends neither reads a configured `sec.Config.Rand` nor waits for it; an association that no connection carries yet starts no read of `Config.Rand`. `Config.Rand` serves the connection that carries the association
- **A connection not yet bound answers one Station Association per request timeout**: a repeated Association Request gets the same answer, with the same random data; another one within the request timeout is discarded as unexpected
- **Security output is bounded** (IEC 104): what the security answers waits for room in the `k` window, which only the peer's acknowledgements make. Above 128 KiB of such output the station stops acknowledging received I frames, so a conformant peer stops after `k` more; above 1 MiB it closes the connection with `iec104.ErrProtocol`
- **Reassembly is bounded**: the segments of one security message are joined up to the longest message the A-Profile defines, the Association Response with a certificate of 65535 octets (IEC TS 60870-5-7:2025, Figure 8; 65797 octets after the data unit identifier). A series that would grow beyond it is abandoned and counted in `StatDiscardedMessages`, as any other abandoned series
- **An AIM is a claim**: any station the `Trust` accepts can claim any AIM, and with it the association and roles of that AIM. Give each AIM a `Trust` that accepts only its own station (`Trust.Subjects` with an authority, or the pinned certificate), and the `Roles` of that station

What it does not have: the curves secp256k1 and X448 (both mandatory in the IEC TS 60870-5-7 PICS) and brainpool, BLAKE2s, the broadcast session key of IEC 60870-5-101, access tokens of IEC 62351-8 (the roles are configured, not carried), and certificate revocation lists (keep `Trust` current instead).

#### Provenance and interoperability

The IEC documents are not freely available, and this implementation was not written from them (IEC TS 60870-5-7:2025 was obtained afterwards and the framing checked against it, below). The message formats, the algorithms and the state machines were derived from [cB-Sigma/iec60870](https://github.com/cB-Sigma/iec60870) (Apache-2.0), the only open-source implementation of this edition we found, and implemented anew; no code was copied. The unit tests check our encodings against octet strings that its encoder produced, and differential tests run complete associations, in both roles and with every data protection algorithm, between the two implementations. Where the two differ, the difference is deliberate and listed in [docs/iec104/INTEROPERABILITY.md](docs/iec104/INTEROPERABILITY.md#application-layer-security). Neither implementation has been tested against a third, independent one or certified: treat the A-Profile as interoperable with cB-Sigma, not as conformance-tested, and keep TLS with client certificates where both ends support it.

#### Checked against IEC TS 60870-5-7:2025

On 2026-11-11 the framing was checked clause by clause against the text of
IEC TS 60870-5-7 Edition 2.0 (2025-03). Conforming: the type
identifications 81..89 and 91, the causes 14..17, the ASDU layouts (no IOA,
the ASC octet with FIN/FIR/ASN), segmentation and reassembly, the PRI and
BK bits, the MAC and AEAD input layouts the TS gives, the role table, the
handling of redundancy groups and link failure. What the TS delegates to
IEC 62351-5:2023 (algorithm code numbers, HKDF inputs, the GCM nonce,
the unsolicited key-management MAC inputs, replay rules) is still not
checked against a standard text: we do not hold IEC 62351-5.

Fixed after the check (v0.2.0): the security statistics are reported on
the wire (TS 5.4.2.3, 9.7, `Config.Reports`), wrap at 2^31 and count an
expired remote certificate as Remote Station's Certificate Expirations;
file deletion needs FILEMNGT and monitor-direction data needs MONITOR
DATA (TS 8.2); the key usage defaults are 24 hours / 65535 messages (TS
Table 9); over TCP/IP a controlled station accepts only the 16-octet MACs
(TS 9.3.3, 9.5.3).

Gaps against the TS, open:

- **Revocation statistics stay 0**: Remote and Local Station's Certificate
  Revocations and the two Cryptographic Keys Invalidations after a
  revocation are never incremented, since certificate revocation is not
  checked (keep `Trust` current instead).
- **Mandatory curves missing** (TS 9.2.1, 9.2.2): Curve448 and secp256k1
  are mandatory in the PICS and not implemented (the Go standard library
  has neither). A peer whose certificate uses them is refused.
- **Open reading, field width**: the TS contradicts itself on the length
  of the controlled station's random data (CGL) in S_AP_NA_1, S_SI_NA_1
  and S_SP_NA_1: Figures 8, 11 and 14 draw two octets, the text of
  5.4.3.8.4 defines UI8. The code uses one octet, as cB-Sigma does
  (citing IEC 62351-5); the shared reading means our differential tests
  cannot decide it.
- A Session Initiation Request received while waiting for a Session
  Response is accepted (crossing requests), where TS 5.3.4.3.3 discards
  it; the first Session Initiation Request of a restarted controlled
  station waits a third of the request timeout.


### Hardening a Server

- `server.WithAccept` restricts which addresses may connect; it is checked before any protocol exchange. Treat it as defence in depth: a source address is not an identity
- `server.WithMaxSessions` bounds the number of simultaneous connections, TLS handshakes in progress included: a connection beyond the limit is closed before its handshake starts
- `server.WithMaxPendingConnections` (64) bounds the connections that have no session yet (accept filter, TLS handshake, certificate policy), and `server.WithMaxPendingPerAddress` gives each source a share of them: one IPv4 address, or one IPv6 /64 prefix, whose addresses share one budget (by default one eighth of the smaller of the two bounds, at least one: 8 of 64). A connection beyond its source's share is closed as it is accepted, and connections from other sources are still admitted; it takes 8 sources to fill the bound at the default share. Sources with addresses of their own each have a share: 8 or more sources together can still take every place, which `WithAccept`, TLS client certificates and the network in front of the station limit
- The endpoint factory of `server.WithSecurity` runs at most 8 calls at once per redundancy group, abandoned ones included, and the connections of one source (one IPv4 address, or one IPv6 /64 prefix) start at most one of them until it returns: a message naming another AIM nobody has associated is discarded meanwhile, and stations at other addresses are still made their associations. It takes 8 sources to use up the calls
- The event queue of `Server.Enqueue` goes, in the `default` group (no `WithRedundancyGroups`), to the connection that started data transfer last. With `server.WithSecurity` only a connection bound to its association counts: a STARTDT on a connection that has not authenticated takes the queue from no one. With `server.WithTLS`, in every group, only a connection with a verified client certificate takes the queue or the group. Without security any connection the station admits takes the queue with its STARTDT, and the events go to it; declare one redundancy group per controlling station, with `Allow` lists, so that each has its own queue, and restrict admission with `WithAccept` and TLS client certificates
- `Serve` keeps serving through accept errors such as running out of file descriptors: each is logged (`accept failed`) and retried after a pause that doubles from 5 ms up to 1 s and ends when the server is closed
- `server.WithCommonAddrs` rejects ASDUs for stations the server does not represent
- Validate every command in the handler (address, value range, select-before-operate state, interlocks) before acting on the process. The library checks the encoding, not the meaning

### Decision points (SEC-R02)

The library gives the application one place to refuse each class of operation a controlling station can ask for, so that its own admission and access rules hold at the library's boundary instead of in every handler.

| Decision point | Class of operation | Kind | Goroutine | Grants |
|---|---|---|---|---|
| `server.WithAccept` | admission by network address, before the TLS handshake | supplemental | the one that serves that connection; it delays no other | the connection |
| `server.WithRedundancyGroups` (address lists) | admission into a group, a table | supplemental | as above | the connection in that group |
| `tls.Config` of `server.WithTLS` (`VerifyConnection`, `VerifyPeerCertificate`) | admission by verified certificate | the transport's own, offered whole | as above | the connection |
| `TLSCertPolicy.Revalidate` of `server.WithTLSCertPolicy` (and `client.WithTLSCertPolicy`) | the TLS certificate after the handshake, and again on the warning, the expiry and every `Interval` | supplemental: after the `tls.Config`'s verification, can only refuse | the accepting goroutine at establishment, then a goroutine of the policy per session; never the session's | the connection until the next check |
| `server.WithSecurity` (`newEndpoint`, `sec.Config.Roles`) | the IEC 62351-5 association of an AIM, and the roles it may exercise | delegated: the factory must return the endpoint whose trust accepts only that station's certificate, and the roles that station holds | the session's | the association, until it is replaced or the session ends |
| `server.WithAuthorizer` | every ASDU before the `Handler`: commands, set points, select and execute, interrogation, counter interrogation, read, clock synchronisation, reset process, test command, parameters, every ASDU of a file transfer | supplemental: after the roles and `WithCommonAddrs`, can only refuse | the session's, which calls the `Handler`; later ASDUs of that session wait, others do not | one ASDU |
| `iec101/server.Config.Authorizer` | every ASDU before the `Handler`, in unbalanced and balanced transmission: commands, set points, select and execute, interrogation, counter interrogation, read, clock synchronisation, reset process, test command, parameters, the file transfer | supplemental: after `Params.Strict` | the handler goroutine; the link layer goes on answering polls | one ASDU |
| `iec102/server.Config.Authorizer` | every ASDU to the station's common address before it is served: C_RD_NA_2, C_TI_NA_2, the reads of integrated totals (C_CI_NA_2 .. C_CI_NU_2, among them the tariff periods) and of single points, and every ASDU of the `Handler` (the REE profile's session, clock setting and tariff requests, private types) | supplemental: after the common address check | the goroutine that serves the requests; the link layer goes on answering polls | one ASDU |
| `iec103/server.Config.Authorizer` | every ASDU to the station (its common address or 255): time synchronization (addressed and broadcast; a refused one is not applied), general interrogation, general commands, generic services, the disturbance orders (whether a `DisturbanceSource` or the `Handler` serves them), private ASDUs | supplemental: after the common address check | the handler goroutine; the link layer goes on answering polls | one ASDU |
| `sec.Config.Trust` | which remote station may associate: pinned certificates or public keys, Central Authorities and subjects | the association's own, a table; checked cryptographically at every Station Association | the goroutine that drives the endpoint | the association |
| `sec.Config.Roles` (`Endpoint.PermitsASDU`) | which request types the associated station may send (IEC 62351-8 roles) | a table; the IEC 104 server applies it before the authorizer and answers `CauseNotAuthorized` | the session's | each ASDU |
| `client.WithAllowedTypes` | what the application's own client may send | supplemental, a table: empty allows nothing, unset allows all | the caller's | each request, refused before anything is sent with `iec104.ErrTypeNotAllowed` |

What each holds and when it ends:

- **While a decision runs** the connection keeps its place in `WithMaxSessions` and its redundancy group; nothing of that ASDU is handled, and nothing is taken back before the decision returns or the session ends. A blocking decision grants nothing.
- **Its context** (`WithAuthorizer`) is the session's: no deadline, cancelled when the session ends for any reason (the peer leaves, `Session.Close`, `Server.Close`, t1, a takeover in the redundancy group). A decision that returns nil after that has refused, with `iec104.ErrDecisionEnded`, and the `Handler` does not run. For the serial servers the context ends with `Close` or a stop, and a late allow refuses with `iec101.ErrDecisionEnded`, `iec102.ErrDecisionEnded` or `iec103.ErrDecisionEnded`. `WithAccept` has no context; one that returns true after `Server.Close` opens no session.
- **A failure never grants.** An error refuses; a panic refuses that ASDU with the default answer and the session goes on; `runtime.Goexit` ends the session (IEC 104) or stops the station (IEC 101, 102, 103) with `ErrCallbackExited`. A decision that calls `Session.Close` or `Server.Close` has refused.
- **Its input is a description**: `Request.ASDU` is a copy, with the values to be written; changing it changes nothing.
- **Refused as the standard says**: by default the ASDU is mirrored with the P/N bit and, for an activation or deactivation, its confirmation cause (a negative confirmation, IEC 60870-5-101 7.2.3); `server.Refusal` selects another cause (for example `CauseUnknownIOA`, or `CauseNotAuthorized` of IEC TS 60870-5-7) or no answer. The error text is never sent. A refusal of an ASDU whose cause is neither activation nor deactivation (a read, a file transfer) mirrors the cause received, which the standard does not define for a refusal: an interpretation. IEC 102 is refused the same way (`iec102/server.Refusal` selects one of the causes 13..18 instead); it has no cause for a refused authorization. IEC 103 answers a refused general command with a negative acknowledgement (cause 21, clause 7.4.4) and a refused generic write or read command with cause 41 or 43 (clause 7.4.8); it defines no negative answer for the other ASDUs, which are not answered.
- **What a grant lasts**: an ASDU decision grants that ASDU; select and execute are asked separately, and a time-tagged command is asked when it arrives, not when it takes effect. The admission of a connection grants the connection with STARTDT, STOPDT and, in a declared redundancy group, the takeover from another connection (over TLS only with a verified client certificate); the server does not ask again, also not when a client certificate expires, unless `server.WithTLSCertPolicy` is set, whose `Revalidate` can end the session. `Session.Close` ends what was granted.
- **Identity**: `Session.RemoteAddr` is a network address and the redundancy group is chosen by it; the certificates of `Session.Conn()` are verified cryptographically when `ClientAuth` verifies them (`RequireAndVerifyClientCert`, or `VerifyClientCertIfGiven` when sent) and claimed by the peer otherwise; `Session.Security()` is verified cryptographically for every ASDU the `Handler` and the authorizer see. The originator address of an ASDU is claimed. On a serial line (IEC 101, 102, 103) the controlling station has no identity beyond the configured link address.
- **Not asked** (exemptions): the APCI (STARTDT, STOPDT, TESTFR, S frames) that IEC 60870-5-104 5 makes the server answer; the IEC 62351-5 key management; an ASDU that does not decode, that the roles do not permit or whose common address is unknown, each answered by the library as before; for the serial standards the link procedures of IEC 60870-5-2 and IEC 60870-5-103 clause 6, among them the reset of user process (IEC 101) and the reset of remote link (IEC 102) that discard the queued data, and an ASDU to another common address (IEC 102 refuses it with cause 16, IEC 103 drops it). Each is listed in [LIMITATIONS.md](LIMITATIONS.md#security).

**No critical-function challenge**: the A-Profile of IEC 62351-5:2023 that `sec` implements authenticates every ASDU in Secure Data (S_SD_NA_1) once the session keys are agreed; it has no challenge of single critical ASDUs (the aggressive mode and challenge of the earlier editions), so there is no such decision point. The Station Association and the Session Key Change are the key management, which no authorizer is asked about; their outcomes are facts (`sec.Config.OnEvent`).

An application that must not execute a command without a durable audit record writes the record of intent in its authorizer and refuses when that fails; the outcome comes later from its handler, keyed by `Request.Seq` and `Session.ID`.

### Input Handling

- Every received APDU and ASDU is length- and structure-checked before use; malformed input closes the connection (APDU) or is dropped (ASDU) and cannot cause a panic. The decoders are fuzzed
- Memory per connection is bounded: a `FileServer` has at most `FileServer.MaxTransfers` transfers open per session (`DefaultMaxTransfers`, 16), files fetched and delivered together, and refuses one more like a file it does not have; frames are at most 255 octets, a security message is reassembled up to the longest the A-Profile defines (above), and a slow handler stops acknowledgements and ultimately reading instead of queueing without limit
- A file section that a controlling station announces (F_SR_NA_1) reserves no memory before its data arrives: an upload grows only with the segments received
- A TLS handshake must complete within `t0`; a peer that connects and stays silent does not hold a session
- A request of `iec104/client` that collects ASDUs collects at most `WithMaxResult` of them (`DefaultMaxResult`, 65536; a negative value is no bound): `Interrogate`, `CounterInterrogate` with `asdu.FreezeRead` and `ListFiles` (its directory entries) then end with the results so far and an error wrapping `telecontrol.ErrResultLimit`. A request that waits for one answer queues at most 16 mirrors ahead of it. `GetFile` ends with `iec104.ErrProtocol` when the station announces more than 255 sections, the most a file can have. `telecontrol.Requester.Collect` queues at most `MaxResult` plus a small margin while its request is still being sent
- A Handler, state handler, start handler or switch handler of `iec104/client` that does not return normally is logged with its stack and closes that client (or its group) only; the state handler is told "disconnected" with an error that wraps `iec104.ErrClosed`
- A Handler, state handler, `WithAccept` filter, `tls.Config` callback or `WithSecurity` endpoint factory of `iec104/server` that does not return normally is logged with its stack and closes that session (or rejects that connection) only; after a Handler panic no further ASDUs of that session are delivered
- A `Metrics`, `HandlerMetrics` or `RequestMetrics` hook, or an `Observer` function, that panics is logged with its stack and changes nothing: the session or client goes on
- A callback of `iec104/client`, `iec104/server`, `iec101/server` or the `link` stations that ends its goroutine with `runtime.Goexit`, which no `recover` sees, closes the connection (IEC 104) or stops the station (IEC 101, `link`) with `ErrCallbackExited` instead of leaving it open or without a goroutine: the place in `WithMaxSessions` is free again and the end is reported to the state handler, `Metrics.OnDisconnect` and `Observer.Connection`
- A `FileServer` upload section holds no more capacity than its announced length
