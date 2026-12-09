# IEC 60870-5-102

The companion standard for the transmission of integrated totals (energy
meter readings) in electric power systems: a controlling station reads
integration periods of counters from a meter or data concentrator over a
serial line or modem (FT 1.2, unbalanced IEC 60870-5-2 link).

| Package | What it is |
|---|---|
| [`iec102`](../api/iec102.md) | ASDU model and codec, time a and time b, shared errors and link state |
| [`iec102/ree`](../api/iec102-ree.md) | the Spanish REE profile: its type identifications, quality bits, session helpers; applied only when asked for |
| [`iec102/client`](../api/iec102-client.md) | the controlling station (link primary) |
| [`iec102/server`](../api/iec102-server.md) | the integrated total station (link secondary) with a store of records |
| `iec102/e2e` | client against server over an in-memory line, hostile-peer, chaos and fuzz tests (tests only) |
| `iec102/interop` | gisce/iec870ree against `iec102/server` (build tag `interop`, `make interop-iec102`) |
| `iec102/examples/quickstart` | both sides in one program; `make examples` runs it |

**We do not hold the text of IEC 60870-5-102.** Every layout and procedure
is traced to the Beckhoff TS650x manual (vendor documentation of a
commercial IEC 102 master), to recorded meter traffic and to independent
implementations read for comparison. [INTEROPERABILITY.md](INTEROPERABILITY.md)
classifies every type identification, cause, field and procedure as
standard, REE profile, vendor-specific or unresolved, with its source and
confidence, and lists where the sources disagree. Independent evidence:
the controlling station of gisce/iec870ree (REE profile) against
`iec102/server` (`make interop-iec102`, 18 checks); the client has no
independent peer.

## The ASDU model

IEC 60870-5-102 does not use the telecontrol ASDU of 101/104 (package
`asdu`). After the data unit identifier comes a record address, then the
information objects; lists of integrated totals end with one common time
tag:

```text
type | VSQ | cause | common address (1 or 2) | record address | objects ... | [time a]
```

`iec102.Decode` returns an `*iec102.ASDU` whose `Body` is one of
`IntegratedTotals` (types 2..13), `SinglePoints` (1), `ProductSpec` (71),
`SystemTime` (72), `Read` (100..123), or `Raw` for everything else. A raw
body keeps every octet, and every body this package decodes encodes back to
the same octets: the 749 frames of the recorded meter traffic do, and the
fuzz target checks it for arbitrary input.

```go
a, err := iec102.Decode(frame.Data, iec102.Params{})
if b, ok := a.Body.(iec102.IntegratedTotals); ok {
	for _, t := range b.Totals {
		fmt.Println(t.Addr, t.Value, t.Quality.IV(), b.Time)
	}
}
```

`iec102.Params` sets the common address size (default two octets, as in
all sources), the time zone of conversions and an optional `Profile`.

The time formats are 102's own, not IEC 60870-5-4 time tags: **time a**
(`iec102.TimeA`, CP40Time2a: minute to year with the tariff flags TIS, ETI,
PTI) and **time b** (`iec102.TimeB`, CP56Time2b: milliseconds and seconds
before a time a). Their fields hold the octets as received; `Time(loc)`
converts and uses SU to resolve the repeated hour at the end of summer
time.

## The REE profile

Spanish fiscal metering uses IEC 60870-5-102 with a session (access key),
clock setting, tariff and configuration requests in the private range of
type identifications, and other meanings for the low bits of the quality
descriptor. None of it is IEC 102. Package `iec102/ree` provides it, and it
applies only where the caller asks:

```go
import "github.com/otfabric/go-iec60870-5/iec102/client"

p := iec102.Params{Profile: ree.Profile} // decode REE bodies
c, _ := client.New(port, client.Config{LinkAddr: 1, CommonAddr: 1, Params: p})
_ = ree.Login(ctx, c, key)
periods, _ := c.ReadTotals(ctx, ree.RecordLoadProfile, iec102.Read{
	T: iec102.C_CI_NU_2, First: 1, Last: 6, From: from, To: to,
})
_ = ree.Logout(ctx, c)
```

On the server side `ree.Session` answers the session and clock requests and
passes everything else on.

## Controlling station

`client.New(rw, cfg)` takes the transport (serial port, modem or terminal
server stream) and a `Config`: the link address and its size (two octets
by default, `iec102.NoLinkAddr` for none), the common address, timing,
codec parameters, a `Handler` for ASDUs of another common address, and a
logger. The link is initialized by `Init` or the first request.

IEC 102 is request driven: the client polls only while a request is open.
`Request(ctx, a, until)` sends an ASDU and polls until the answer is
complete: the first reply (`UntilReply`), the activation confirmation
(`UntilConfirmation`) or the activation termination (`UntilTermination`).
An answer belongs to the request when it mirrors it: the same type
identification, common address, record address and information object
(the requested addresses and time range). A request that ends before its
answer is complete (its context ended, or the link failed) leaves the rest
of that answer at the station; the next request first polls until the
station has no more data and drops that rest
([application procedures](INTEROPERABILITY.md#application-procedures)).
A refusal (cause 13..18 or P/N) returns `*iec102.RefusedError`. A request
collects at most `Config.MaxResult` ASDUs (131072 by default), then ends
with `iec102.ErrResultLimit` and the ASDUs so far. `Done` and `Err` tell
when and why the client stopped; a `Handler` or `OnState` that does not
return normally is logged with its stack and closes the client, and both
may call `Close`, which then returns at once. `OnState` is called on a
goroutine of the client's own, one change at a time and in order,
`StateClosed` last, outside the request slot: a request made from it is
answered, after the request in progress; the request that changed the
state returns once `OnState` has returned for that change. The typed
helpers are `ReadProductSpec`, `ReadTime`, `ReadTotals` (any of the 20 read
commands C_CI_NA_2 .. C_CI_NU_2) and `ReadSinglePoints`; both keep only
the data of the requested record address.

## Integrated total station

`server.New(rw, cfg)` answers the link and serves from a `server.Store`:
`AddPeriod(record, IntegratedTotals)` adds one integration period (oldest
first), `AddSinglePoints(record, ...)` adds events, and `TrimTotals` and
`TrimPoints` drop the oldest of a record address beyond a bound, for an
application that adds periods as they end and keeps a bounded history
(`TestTrimTotalsKeepsTheNewestPeriods`). It answers C_RD_NA_2
and C_TI_NA_2 itself and runs C_CI_* and C_SP_* reads with confirmation,
data and termination, splitting periods over several frames where needed.
Other requests go to the `Handler`, which answers with `Send` and `Mirror`.
All answers are class 2 data. By default an answer the server builds
itself is queued until the class 2 queue (`QueueSize`) is full, and the
rest of it, the termination included, is dropped (logged "answer not
queued"). With `Config.PaceAnswers` the server queues such an answer as
the controlling station's class 2 polls take the queue, so it goes out
whole however long it is; meanwhile it serves no other request (up to
16 wait, more are refused with NACK and DFC), a reset of remote link
drops the rest of the answer, and `Send`, `Mirror` and the `Handler` are
not paced (`TestPacedAnswer`, `TestPacedAnswerEnds`,
`iec102/e2e.TestPacedAnswers`). The `Handler`, `Clock` and `OnState` may call
`Close`, which then returns at once; one that does not return normally is
logged with its stack and stops the server, and `Err` reports it.
`OnState` is called one change at a time and in order, `StateClosed`
last: Close waits for a call in progress before it reports `StateClosed`.

## Not implemented

See the last section of [INTEROPERABILITY.md](INTEROPERABILITY.md):
M_EI_NA_2 and many REE types stay raw, signatures are not checked, no
class 1 or spontaneous data, no shared-line polling of several stations.
