// SPDX-License-Identifier: MIT

package iec104

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"time"
)

// ErrTLSCertificateRefused reports a connection that a [TLSCertPolicy]
// refused: its Revalidate returned an error (wrapped alongside) or did not
// return normally, or the connection was not a TLS connection. At
// establishment the connection is not used; later it is ended. A client
// with reconnection treats the end as a lost connection and establishes
// the connection anew, with a full handshake and another revalidation.
var ErrTLSCertificateRefused = errors.New("iec104: TLS certificate refused by the certificate policy")

// TLSCertPolicy is an opt-in policy for the lifecycle of the peer
// certificate of an IEC 104 connection secured with TLS (the transport
// profile of IEC 62351-3), for client.WithTLSCertPolicy and
// server.WithTLSCertPolicy. It concerns the X.509 certificates of the TLS
// handshake only; the certificates of the application-layer security of
// IEC 62351-5 (package sec) have their own checks, in sec.Config.Trust.
//
// Without a policy a connection is verified once, by the tls.Config,
// during its handshake: a certificate that is already expired then fails
// the handshake, and one that expires later does not end the connection.
// That stays so with a policy. Expiry alone never ends a connection here;
// the policy reports it as a fact ([TLSCertExpiring], [TLSCertExpired])
// and asks the application's Revalidate, which decides, for example by
// verifying the chain again and asking for its revocation status.
//
// The zero value observes nothing and refuses nothing; it only makes the
// connection be a TLS connection (see Revalidate).
type TLSCertPolicy struct {
	// Warning is how long before the certificate's expiry the policy
	// reports [TLSCertExpiring] and asks Revalidate with
	// [TLSCheckExpiring]. Zero gives no warning. The expiry is the
	// earliest NotAfter of the verified chain (of the presented
	// certificates when nothing was verified, as with InsecureSkipVerify).
	Warning time.Duration

	// Interval, when positive, also asks Revalidate every Interval on an
	// established connection ([TLSCheckInterval]).
	Interval time.Duration

	// Revalidate is the application's decision on the certificate. It is
	// asked after the handshake, before the connection is used
	// ([TLSCheckEstablished]), at the warning, at the expiry and every
	// Interval. nil allows. An error refuses: at establishment the
	// connection is closed unused, later it is ended, with an error that
	// wraps [ErrTLSCertificateRefused] and this error. A Revalidate that
	// panics refuses too; one that ends its goroutine (runtime.Goexit)
	// ends the connection. A connection without a peer certificate (a
	// server whose tls.Config asks for none) is asked as well, with
	// TLSCheck.Certificate nil.
	//
	// The connection is not a TLS connection (a client whose Dialer
	// returns a plain connection without WithTLS, a server given a plain
	// listener without WithTLS): it is refused, whatever Revalidate says,
	// which is not asked.
	//
	// It runs on a goroutine of the policy for that connection, never on
	// the one that delivers ASDUs, and must return when ctx ends: ctx is
	// the connect's at establishment (bounded by t0) and ends with the
	// connection afterwards. A result after the connection ended changes
	// nothing; at establishment, a result after ctx ended (t0 passed, or
	// the client was closed) refuses the connection, with an error that
	// wraps [ErrTLSCertificateRefused] and ctx's error, whatever
	// Revalidate returned.
	Revalidate func(ctx context.Context, check TLSCheck) error

	// OnEvent receives the facts of the policy, in order for each
	// connection. It is an observation: one that panics is logged and
	// changes nothing. It must return soon; the next check waits for it.
	OnEvent func(TLSCertEvent)
}

// TLSCheckReason is why a [TLSCertPolicy] checks a certificate.
type TLSCheckReason uint8

// Reasons of a check.
const (
	// TLSCheckEstablished: the handshake completed; the connection is not
	// used yet.
	TLSCheckEstablished TLSCheckReason = iota + 1
	// TLSCheckInterval: TLSCertPolicy.Interval has passed.
	TLSCheckInterval
	// TLSCheckExpiring: the expiry is within TLSCertPolicy.Warning.
	TLSCheckExpiring
	// TLSCheckExpired: the expiry has passed on an established connection.
	TLSCheckExpired
)

// String returns "established", "interval", "expiring" or "expired".
func (r TLSCheckReason) String() string {
	switch r {
	case TLSCheckEstablished:
		return "established"
	case TLSCheckInterval:
		return "interval"
	case TLSCheckExpiring:
		return "expiring"
	case TLSCheckExpired:
		return "expired"
	default:
		return "unknown"
	}
}

// TLSCheck is what [TLSCertPolicy.Revalidate] is asked about.
type TLSCheck struct {
	Reason TLSCheckReason
	// SessionID is the ID of the server's session; zero on a client, and
	// on a server before the session exists (TLSCheckEstablished).
	SessionID uint64
	Remote    net.Addr
	// State is the TLS state of the connection: PeerCertificates,
	// VerifiedChains, and OCSPResponse and SignedCertificateTimestamps when
	// the peer stapled them. Treat it as read-only.
	State tls.ConnectionState
	// Certificate is the peer's leaf certificate, nil when it sent none.
	Certificate *x509.Certificate
	// NotAfter is the expiry the policy watches (see
	// [TLSCertPolicy.Warning]); zero without a certificate.
	NotAfter time.Time
	// Now is the time of the check, from the tls.Config's Time when it is
	// set.
	Now time.Time
}

// TLSCertEventKind is the kind of a [TLSCertEvent].
type TLSCertEventKind uint8

// Kinds of certificate facts.
const (
	// TLSCertExpiring: the expiry of the certificate of an established
	// connection is within TLSCertPolicy.Warning.
	TLSCertExpiring TLSCertEventKind = iota + 1
	// TLSCertExpired: the expiry of the certificate of an established
	// connection has passed. The connection goes on unless Revalidate
	// refuses.
	TLSCertExpired
	// TLSCertRevalidated: Revalidate allowed the certificate.
	TLSCertRevalidated
	// TLSCertRefused: the policy refused the certificate (Err says why);
	// the connection is closed unused or ended.
	TLSCertRefused
)

// String returns "expiring", "expired", "revalidated" or "refused".
func (k TLSCertEventKind) String() string {
	switch k {
	case TLSCertExpiring:
		return "expiring"
	case TLSCertExpired:
		return "expired"
	case TLSCertRevalidated:
		return "revalidated"
	case TLSCertRefused:
		return "refused"
	default:
		return "unknown"
	}
}

// TLSCertEvent is a fact of a [TLSCertPolicy] about the peer certificate
// of one connection.
type TLSCertEvent struct {
	Kind TLSCertEventKind
	// Reason is the check that produced the fact.
	Reason TLSCheckReason
	// SessionID and Remote identify the connection, as in [TLSCheck].
	SessionID uint64
	Remote    net.Addr
	// Certificate is the peer's leaf certificate, nil when it sent none.
	Certificate *x509.Certificate
	// NotAfter is the expiry the policy watches; zero without one.
	NotAfter time.Time
	// Err is why the certificate was refused (TLSCertRefused), wrapping
	// [ErrTLSCertificateRefused].
	Err error
}

// TLSExpiry returns the expiry a [TLSCertPolicy] watches in state: the
// earliest NotAfter of a verified chain, the latest of these when several
// chains were verified, or the earliest NotAfter of the presented
// certificates when none was. It is zero when the peer presented none.
func TLSExpiry(state tls.ConnectionState) time.Time {
	var best time.Time
	for _, chain := range state.VerifiedChains {
		if end := earliest(chain); end.After(best) {
			best = end
		}
	}
	if !best.IsZero() {
		return best
	}
	return earliest(state.PeerCertificates)
}

func earliest(certs []*x509.Certificate) time.Time {
	var end time.Time
	for _, c := range certs {
		if c != nil && (end.IsZero() || c.NotAfter.Before(end)) {
			end = c.NotAfter
		}
	}
	return end
}
