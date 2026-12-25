# IEC 60870-5 protocol introduction

For readers who do not know IEC 60870-5 yet. It explains the words and the
shape of the protocols that the other documents of `go-iec60870-5` assume. It
does not replace the standards.

## What it is

IEC 60870-5 is a family of telecontrol protocols: a control centre watches
and operates equipment that is far away. It is the usual choice of electric
utilities in Europe and in many other regions, in the place DNP3 has in North
America. The IEC publishes it. Parts 1 to 5 are building blocks; the
protocols people use are the **companion standards**:

| Standard | Used for | Carried by |
|---|---|---|
| IEC 60870-5-101 | control centre to substation | serial line |
| IEC 60870-5-102 | reading energy meters | serial line |
| IEC 60870-5-103 | protection relays inside a substation | serial line |
| IEC 60870-5-104 | the same job as 101 | TCP/IP |

People say "IEC 101" or "IEC 104".

`go-iec60870-5` implements both sides of all four;
[LIMITATIONS.md](LIMITATIONS.md) lists what it does not do.

## Roles and data model

The **controlling station** is the control centre. The **controlled station**
is the substation or its remote terminal unit (RTU).

- The **monitor direction** goes from the substation to the control centre:
  states and measurements.
- The **control direction** goes back: commands and set-points.

What travels is an **ASDU**, one application message. It carries **information
objects**, and its header says how to read them:

| Field | Question it answers | Example |
|---|---|---|
| Type identification | what kind of data | 13: measured value, short floating point |
| Cause of transmission | why it is sent now | 3: spontaneous, it changed |
| Common address | which station | 1 |
| Information object address | which point | 4001 |

The standard does not say what point 4001 is. That is in a list the two
parties exchange, and so are the sizes of the address fields in IEC 101: both
sides have to be configured alike.

## On the wire

```text
IEC 104: TCP port 2404             IEC 101, 102, 103: serial line
  └─ APCI   start 0x68, length,      └─ FT 1.2 link frame, checksum
       │    sequence numbers               └─ ASDU
       └─ ASDU
```

| Layer | Role | Package |
|---|---|---|
| ASDU of 101 and 104 | types, causes, addresses, time tags | `asdu`, `cp` |
| ASDU of 102 and 103 | codecs of their own | `iec102`, `iec103` |
| FT 1.2 | the serial frame | `ft12` |
| APCI | the TCP frame of 104 | `iec104/apci` |
| Roles | controlling and controlled station | `client` and `server` of `iec101` to `iec104` |

On a serial line the link is **unbalanced**, where the controlling station
polls and the others only answer, or, in IEC 101, **balanced**, where both
may start.

## A typical exchange

IEC 104, from the connection to a command:

```mermaid
sequenceDiagram
    participant C as Controlling station
    participant S as Controlled station
    C->>S: TCP connect to port 2404
    C->>S: STARTDT act
    S-->>C: STARTDT con
    C->>S: general interrogation, activation
    S-->>C: activation confirmed
    S-->>C: all points, cause "interrogated"
    S-->>C: activation terminated
    S-->>C: measured value, cause "spontaneous"
    C->>S: single command, select
    S-->>C: confirmed
    C->>S: single command, execute
    S-->>C: confirmed
```

- No data flow before STARTDT. A second, idle connection can stand by for
  redundancy.
- Messages are numbered and acknowledged. A side that has too many
  unacknowledged messages out (parameter **k**) stops sending; after a
  timeout without an answer (**t1**) the connection is closed.

## Terms

| Term | Meaning |
|---|---|
| ASDU | application service data unit: one message |
| APDU, APCI | in IEC 104, a whole frame, and its 6-octet header |
| I, S, U frame | IEC 104 frames with data, with an acknowledgement, or with a control function such as STARTDT |
| COT | cause of transmission |
| CA, IOA | common address of the station, information object address of the point |
| General interrogation | the request for the present value of every point |
| Select before operate | a command in two steps, so that one wrong message moves nothing |
| Quality descriptor | flags with a value: invalid, not topical, blocked, substituted, overflow |
| CP56Time2a | a time tag with date and milliseconds |
| Interoperability list | the form in which a vendor states what a device supports |

## Security

The protocols have none: whoever reaches port 2404 can send commands. The IEC
62351 series adds protection: TLS for the connection (IEC 62351-3) and
authentication of messages (IEC 62351-5). Many installations rely on a
separate network or a VPN. [SECURITY.md](SECURITY.md) has the settings of this
library.

## What to read next

- [README.md](README.md): install and quick starts
- [docs/iec104/README.md](docs/iec104/README.md): the guide to IEC 104
- [LIMITATIONS.md](LIMITATIONS.md): what is not implemented
- [docs/STANDARDS.md](docs/STANDARDS.md): which editions were used; the
  standards are sold by the [IEC](https://webstore.iec.ch/)
