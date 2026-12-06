// SPDX-License-Identifier: MIT

package sec

import (
	"fmt"
	"io"
	"slices"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/asdu"
)

// Config configures one end of an association.
type Config struct {
	// Role of the station: Controlling (the client) or Controlled (the
	// server).
	Role Role

	// AssociationID is this station's half of the association ID, 1 to
	// 65535: the AIM of a controlling station, the AIS of a controlled one.
	AssociationID uint16

	// Identity is the station's certificate and private key, needed for
	// the Station Association. Without it only an association kept in
	// Store can be used.
	Identity *Identity

	// Trust says which remote stations may associate.
	Trust Trust

	// IgnoreValidity accepts certificates outside their validity period,
	// for devices without a reliable clock.
	IgnoreValidity bool

	// Serial says that the association runs over a serial link
	// (IEC 60870-5-101) rather than TCP/IP (IEC 60870-5-104, the default).
	// It selects the MAC lengths of IEC TS 60870-5-7:2025 9.3 and 9.5: 8
	// octets on serial links, 16 on TCP/IP.
	Serial bool

	// MAC is the MAC algorithm a controlling station selects for the key
	// management messages and the key derivation; default
	// [HMACSHA256].Code, or [HMACSHA256Serial].Code when Serial.
	MAC uint8

	// DataProtection is the algorithm a controlling station selects for
	// Secure Data: a MAC algorithm code or [AES256GCM]; default MAC.
	DataProtection uint8

	// AcceptMAC and AcceptDataProtection limit what a controlled station
	// accepts. Empty accepts the algorithms of the link
	// (IEC TS 60870-5-7:2025 9.3.2, 9.3.3, 9.5.2, 9.5.3) this package
	// implements: over TCP/IP HMAC-SHA-256 and HMAC-SHA3-256 truncated to
	// 16 octets (and AES-256-GCM for data), over a serial link the same
	// truncated to 8 octets. List codes to accept others.
	AcceptMAC            []uint8
	AcceptDataProtection []uint8

	// Settings are the timers and key usage limits.
	Settings Settings

	// Store keeps the association over reconnects and restarts. Nil keeps
	// it in a MemoryStore of the Endpoint.
	Store KeyStore

	// Params are the ASDU field sizes; zero means asdu.IEC104.
	Params asdu.Params

	// CommonAddr and Originator fill the data unit identifier of the key
	// management messages this station sends.
	CommonAddr asdu.CommonAddr
	Originator uint8

	// Roles are the roles of the controlling station at a controlled
	// station, for [Endpoint.Permits] and [Endpoint.PermitsASDU]; without
	// MONITOR DATA, [Endpoint.Protect] also refuses monitor-direction
	// data. Nil applies no role-based access control: every request is
	// permitted.
	Roles []AccessRole

	// Reports are the statistics a controlled station reports on the wire
	// and where (IEC TS 60870-5-7:2025 5.4.2.3, 9.7): see
	// [StatisticReport]. The reports are Secure Data, sent with the output
	// of the call that made them due. Empty reports nothing. Only for a
	// controlled station.
	Reports map[Stat]StatisticReport

	// OnEvent is called for every security event (a statistic with an
	// event mnemonic was incremented), in order, on the Endpoint's own
	// goroutine for security events, after the call that made the event
	// has released the Endpoint's lock: never on the goroutine that drives
	// the Endpoint (on an iec104 client or server, the link's), so a slow
	// OnEvent holds no connection. It may run concurrently with the
	// application's other callbacks (the Logger, Metrics, handlers) and
	// with calls of the Endpoint, and must be safe for that. At most
	// EventQueueLength events wait for it; past that an event is dropped
	// and counted ([Endpoint.DroppedSecurityEvents]). It is an observation:
	// one that panics is logged to Logger with its stack and changes
	// nothing; one that ends its goroutine (runtime.Goexit) loses that
	// event, counted, and the events behind it are told. Use
	// [Endpoint.FlushSecurityEvents] (or FlushObservations of the iec104
	// client or server) to wait, bounded by a context, for the events
	// queued so far. The event says nothing of which association it is
	// about: the Endpoint is one association, so an OnEvent made for each
	// Endpoint (for an iec104 server, in the factory of
	// server.WithSecurity, which is given the group and the AIM) keys it.
	//
	// An iec104 server tells the events of its connections that do not
	// carry an association yet (what their key management reports before
	// a message authenticates them) on a queue of its own instead, with
	// its own goroutine and bound (server.WithSecurity): those are in
	// order on that queue, the Endpoint's own in order on the Endpoint's,
	// not across the two, and OnEvent of one Endpoint may run on both
	// goroutines at once. [Endpoint.FlushSecurityEvents] and
	// [Endpoint.DroppedSecurityEvents] cover the Endpoint's own queue;
	// the server's FlushObservations and DroppedSecurityEvents cover its.
	OnEvent func(Event)

	// Logger receives the log entry of an OnEvent that panicked; nil is
	// silent.
	Logger iec60870.Logger

	// Rand is the source of random data and keys; nil uses crypto/rand.
	//
	// A configured Rand is application code: the Endpoint reads it on a
	// goroutine of its own, never while it holds its lock, one read at a
	// time, into a small pool that the key management takes from. A call
	// waits for a read at most Settings.RandTimeout; a read that returns
	// later is discarded and counted (Status.RandomDiscarded,
	// Status.RandomAbandoned). A read that fails, panics or ends its
	// goroutine is reported (event RANDOM_SOURCE_ERR) and changes nothing
	// else. Without random data the dependent operation fails closed: the
	// message that needs it is discarded with [ErrRandomSource] and the
	// remote station repeats it, or the procedure that needs it fails and
	// is tried again later. The Endpoint never uses crypto/rand in place
	// of a configured Rand for the connection that carries the
	// association. A connection of a shared association that has not
	// authenticated yet (see [Endpoint.Attach]) does not draw on Rand:
	// its challenge data comes from crypto/rand, and what it receives
	// neither reads Rand nor waits for it.
	Rand io.Reader
}

// Settings are the timers and key usage limits of an association. A zero
// field takes its default.
type Settings struct {
	// ReplyTimeout is how long a controlling station waits for each answer
	// of the remote station before it sends the request again. Default 2 s.
	ReplyTimeout time.Duration

	// MaxReplyTimeouts is how many times in a row a controlling station
	// waits in vain before the procedure fails. Default 3.
	MaxReplyTimeouts int

	// RequestTimeout is how long a controlled station waits for the next
	// request of a procedure it answered. Default 6 s.
	RequestTimeout time.Duration

	// KeyLifetime and KeyUses limit how long and for how many messages a
	// pair of session keys is used: a controlling station changes them when
	// either is reached, a controlled station stops accepting them.
	// Defaults 24 hours and 65535 messages at a controlling station, the
	// lower ends of the ranges IEC TS 60870-5-7:2025 Table 9 recommends,
	// and twice that at a controlled one, which must allow more than its
	// peer (Table 9, notes 2 and 3).
	KeyLifetime time.Duration
	KeyUses     uint32

	// SaveTimeout is how long the call that changed the keys waits for
	// KeyStore.Save (see [KeyStore]). Default [DefaultSaveTimeout].
	SaveTimeout time.Duration

	// RandTimeout bounds how long a call waits for a read of a configured
	// Config.Rand; a read that returns later is discarded (see
	// [Config].Rand). Default [DefaultRandTimeout].
	RandTimeout time.Duration
}

// Defaults of [Settings] at a controlling station; a controlled station
// doubles the key usage limits.
const (
	DefaultReplyTimeout     = 2 * time.Second
	DefaultMaxReplyTimeouts = 3
	DefaultRequestTimeout   = 6 * time.Second
	DefaultKeyLifetime      = 24 * time.Hour
	DefaultKeyUses          = 1<<16 - 1
)

func (s Settings) withDefaults(r Role) Settings {
	f := time.Duration(1)
	if r == Controlled {
		f = 2
	}
	if s.ReplyTimeout == 0 {
		s.ReplyTimeout = DefaultReplyTimeout
	}
	if s.MaxReplyTimeouts == 0 {
		s.MaxReplyTimeouts = DefaultMaxReplyTimeouts
	}
	if s.RequestTimeout == 0 {
		s.RequestTimeout = DefaultRequestTimeout
	}
	if s.KeyLifetime == 0 {
		s.KeyLifetime = f * DefaultKeyLifetime
	}
	if s.KeyUses == 0 {
		s.KeyUses = uint32(f) * DefaultKeyUses
	}
	if s.SaveTimeout == 0 {
		s.SaveTimeout = DefaultSaveTimeout
	}
	if s.RandTimeout == 0 {
		s.RandTimeout = DefaultRandTimeout
	}
	return s
}

func (s Settings) validate() error {
	switch {
	case s.ReplyTimeout < 0 || s.ReplyTimeout > time.Hour:
		return fmt.Errorf("%w: reply timeout %v, want at most 1 h", ErrConfig, s.ReplyTimeout)
	case s.RequestTimeout < 0 || s.RequestTimeout > 3*time.Hour:
		return fmt.Errorf("%w: request timeout %v, want at most 3 h", ErrConfig, s.RequestTimeout)
	case s.MaxReplyTimeouts < 0 || s.MaxReplyTimeouts > 255:
		return fmt.Errorf("%w: max reply timeouts %d, want 1 to 255", ErrConfig, s.MaxReplyTimeouts)
	case s.KeyLifetime < 0 || s.KeyLifetime > 14*24*time.Hour:
		return fmt.Errorf("%w: key lifetime %v, want at most two weeks", ErrConfig, s.KeyLifetime)
	case s.SaveTimeout < 0 || s.SaveTimeout > time.Hour:
		return fmt.Errorf("%w: save timeout %v, want at most 1 h", ErrConfig, s.SaveTimeout)
	case s.RandTimeout < 0 || s.RandTimeout > time.Hour:
		return fmt.Errorf("%w: random source timeout %v, want at most 1 h", ErrConfig, s.RandTimeout)
	case s.KeyUses > 1<<31-1:
		return fmt.Errorf("%w: key uses %d, want at most 2^31-1", ErrConfig, s.KeyUses)
	}
	return nil
}

func (c *Config) check() error {
	if c.Params == (asdu.Params{}) {
		c.Params = asdu.IEC104
	}
	if err := checkParams(c.Params); err != nil {
		return err
	}
	if c.Role != Controlling && c.Role != Controlled {
		return fmt.Errorf("%w: role %d", ErrConfig, c.Role)
	}
	if c.AssociationID == 0 {
		return fmt.Errorf("%w: association ID must be 1 to 65535", ErrConfig)
	}
	if err := c.Settings.validate(); err != nil {
		return err
	}
	c.Settings = c.Settings.withDefaults(c.Role)
	if c.MAC == 0 {
		c.MAC = HMACSHA256.Code
		if c.Serial {
			c.MAC = HMACSHA256Serial.Code
		}
	}
	if c.DataProtection == 0 {
		c.DataProtection = c.MAC
	}
	if _, ok := MACByCode(c.MAC); !ok {
		return fmt.Errorf("%w: MAC algorithm %d", ErrConfig, c.MAC)
	}
	if _, ok := DataProtectionByCode(c.DataProtection); !ok {
		return fmt.Errorf("%w: data protection algorithm %d", ErrConfig, c.DataProtection)
	}
	if c.Identity != nil {
		if _, _, err := c.Identity.check(); err != nil {
			return err
		}
	}
	if c.Store == nil {
		c.Store = &MemoryStore{}
	}
	c.AcceptMAC = slices.Clone(c.AcceptMAC)
	c.AcceptDataProtection = slices.Clone(c.AcceptDataProtection)
	if len(c.AcceptMAC) == 0 {
		c.AcceptMAC = linkMACs(c.Serial)
	}
	if len(c.AcceptDataProtection) == 0 {
		c.AcceptDataProtection = append(linkMACs(c.Serial), AES256GCM)
	}
	c.Roles = slices.Clone(c.Roles)
	if len(c.Reports) > 0 {
		if c.Role != Controlled {
			return fmt.Errorf("%w: statistics are reported by the controlled station", ErrConfig)
		}
		r := make(map[Stat]StatisticReport, len(c.Reports))
		for s, v := range c.Reports {
			if s >= NumStats {
				return fmt.Errorf("%w: statistic %d", ErrConfig, s)
			}
			if v.Threshold == 0 {
				v.Threshold = s.DefaultThreshold()
			}
			r[s] = v
		}
		c.Reports = r
	}
	return nil
}

// linkMACs are the MAC algorithms of IEC TS 60870-5-7:2025 9.3 for the
// link: 8-octet MACs on serial links, 16-octet ones on TCP/IP.
func linkMACs(serial bool) []uint8 {
	if serial {
		return []uint8{HMACSHA256Serial.Code, HMACSHA3_256Serial.Code}
	}
	return []uint8{HMACSHA256.Code, HMACSHA3_256.Code}
}

// accepts reports whether code is implemented and, when the list is not
// empty, in it.
func accepts(list []uint8, code uint8, known bool) bool {
	return known && (len(list) == 0 || slices.Contains(list, code))
}
