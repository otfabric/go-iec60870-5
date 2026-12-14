// SPDX-License-Identifier: MIT

// Package tlscert carries out an [iec104.TLSCertPolicy] for one connection,
// for the IEC 104 client and server alike: the check at establishment, and
// the watch of an established connection that reports the expiry of the
// peer certificate and asks the application to revalidate it.
package tlscert

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"time"

	iec104 "github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/internal/callback"
	"github.com/otfabric/go-iec60870-5/internal/logx"
)

// ErrNotTLS is why a policy refuses a connection that is not a TLS
// connection.
var ErrNotTLS = errors.New("not a TLS connection")

// errEnded is why a check stops: the connection ended meanwhile.
var errEnded = errors.New("connection ended")

// maxWait bounds every wait of a watch, so that a step of the wall clock,
// against which certificates expire, is noticed within that time.
const maxWait = time.Minute

// Watch is the policy of one connection.
type Watch struct {
	Policy *iec104.TLSCertPolicy
	Log    *logx.Logger
	// SessionID and Remote identify the connection in the checks and
	// facts; SessionID is zero on a client.
	SessionID uint64
	Remote    net.Addr
	// Running counts the policy's callbacks in progress for the owner's
	// Shutdown.
	Running *callback.Running
	// Now is the clock of the checks, the tls.Config's Time when it is
	// set; nil is time.Now.
	Now func() time.Time
	// after, when not nil, replaces time.After for the waits. Tests only.
	after func(d time.Duration) <-chan time.Time
}

func (w *Watch) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

func (w *Watch) wait(d time.Duration) <-chan time.Time {
	if w.after != nil {
		return w.after(d)
	}
	return time.After(d)
}

// Establish asks the policy about conn, whose handshake has completed,
// before the connection is used. It returns nil to allow, or an error
// that wraps [iec104.ErrTLSCertificateRefused].
func (w *Watch) Establish(ctx context.Context, conn net.Conn) error {
	tc, ok := conn.(*tls.Conn)
	if !ok {
		err := fmt.Errorf("%w: %w", iec104.ErrTLSCertificateRefused, ErrNotTLS)
		w.emit(iec104.TLSCertEvent{Kind: iec104.TLSCertRefused, Reason: iec104.TLSCheckEstablished,
			SessionID: w.SessionID, Remote: w.Remote, Err: err})
		return err
	}
	return w.check(ctx, iec104.TLSCheckEstablished, tc.ConnectionState())
}

// State returns the TLS state of conn, the zero state for a connection
// that is not a TLS connection (which Establish refuses).
func State(conn net.Conn) tls.ConnectionState {
	if tc, ok := conn.(*tls.Conn); ok {
		return tc.ConnectionState()
	}
	return tls.ConnectionState{}
}

// Run watches an established connection with the TLS state state until
// ctx ends. When the policy refuses the certificate, or a callback of the
// policy ends this goroutine, it calls end with the reason, which ends the
// connection, and returns.
func (w *Watch) Run(ctx context.Context, state tls.ConnectionState, end func(error)) {
	normal := false
	defer func() {
		if !normal {
			end(fmt.Errorf("%w: %w", iec104.ErrTLSCertificateRefused, iec104.ErrCallbackExited))
		}
	}()
	err := w.run(ctx, state)
	normal = true
	if err != nil && !errors.Is(err, errEnded) {
		end(err)
	}
}

func (w *Watch) run(ctx context.Context, state tls.ConnectionState) error {
	p := w.Policy
	notAfter := iec104.TLSExpiry(state)
	warned, expired := notAfter.IsZero() || p.Warning <= 0, notAfter.IsZero()
	var nextInterval time.Time
	if p.Interval > 0 {
		nextInterval = w.now().Add(p.Interval)
	}
	for {
		now := w.now()
		var reason iec104.TLSCheckReason
		switch {
		case !expired && now.After(notAfter):
			// An expiry that has passed makes a warning that is still due
			// pointless.
			expired, warned = true, true
			reason = iec104.TLSCheckExpired
		case !warned && !now.Before(notAfter.Add(-p.Warning)):
			warned = true
			reason = iec104.TLSCheckExpiring
		case !nextInterval.IsZero() && !now.Before(nextInterval):
			nextInterval = now.Add(p.Interval)
			reason = iec104.TLSCheckInterval
		}
		if reason != 0 {
			if err := w.check(ctx, reason, state); err != nil {
				return err
			}
			continue
		}

		if expired && nextInterval.IsZero() {
			// Nothing is due any more.
			<-ctx.Done()
			return errEnded
		}
		wait := maxWait
		if !warned {
			wait = min(wait, notAfter.Add(-p.Warning).Sub(now))
		}
		if !expired {
			// x509 holds a certificate valid up to and including NotAfter.
			wait = min(wait, notAfter.Sub(now)+time.Nanosecond)
		}
		if !nextInterval.IsZero() {
			wait = min(wait, nextInterval.Sub(now))
		}
		select {
		case <-ctx.Done():
			return errEnded
		case <-w.wait(max(wait, 0)):
		}
	}
}

// check reports the fact of reason, asks Revalidate and reports its
// decision. It returns nil to allow, errEnded when ctx ended first, or the
// refusal.
func (w *Watch) check(ctx context.Context, reason iec104.TLSCheckReason, state tls.ConnectionState) error {
	p := w.Policy
	var leaf *x509.Certificate
	if len(state.PeerCertificates) > 0 {
		leaf = state.PeerCertificates[0]
	}
	notAfter := iec104.TLSExpiry(state)
	ev := iec104.TLSCertEvent{Reason: reason, SessionID: w.SessionID, Remote: w.Remote, Certificate: leaf, NotAfter: notAfter}
	switch reason {
	case iec104.TLSCheckExpiring:
		ev.Kind = iec104.TLSCertExpiring
		w.emit(ev)
	case iec104.TLSCheckExpired:
		ev.Kind = iec104.TLSCertExpired
		w.emit(ev)
	case iec104.TLSCheckEstablished, iec104.TLSCheckInterval:
		// No fact of their own; the outcome is reported below.
	}
	if p.Revalidate == nil {
		return nil
	}
	if ctx.Err() != nil {
		return w.ended(ctx, reason, ev)
	}
	in := iec104.TLSCheck{Reason: reason, SessionID: w.SessionID, Remote: w.Remote, State: state,
		Certificate: leaf, NotAfter: notAfter, Now: w.now()}
	var err error
	if cerr := w.Running.Call(w.Log, "TLSCertPolicy.Revalidate", func() { err = p.Revalidate(ctx, in) }); cerr != nil {
		err = cerr
	}
	if ctx.Err() != nil {
		// The connection ended, or at establishment its deadline passed,
		// while it was asked: the answer changes nothing.
		return w.ended(ctx, reason, ev)
	}
	if err != nil {
		return w.refuse(reason, ev, fmt.Errorf("%w: %w", iec104.ErrTLSCertificateRefused, err))
	}
	ev.Kind = iec104.TLSCertRevalidated
	w.emit(ev)
	return nil
}

// ended is the outcome of a check whose ctx ended before Revalidate was
// asked or answered. A later check stops (errEnded). At establishment the
// connection is not used: ctx ends there when the connect's deadline (t0)
// passes or the client is closed, and an answer after that is not taken
// as an allow.
func (w *Watch) ended(ctx context.Context, reason iec104.TLSCheckReason, ev iec104.TLSCertEvent) error {
	if reason != iec104.TLSCheckEstablished {
		return errEnded
	}
	return w.refuse(reason, ev, fmt.Errorf("%w: no decision before the connection was due: %w",
		iec104.ErrTLSCertificateRefused, ctx.Err()))
}

// refuse reports the refusal err of a check and returns it.
func (w *Watch) refuse(reason iec104.TLSCheckReason, ev iec104.TLSCertEvent, err error) error {
	ev.Kind, ev.Err = iec104.TLSCertRefused, err
	w.emit(ev)
	w.Log.Warn("TLS certificate refused", "check", reason.String(), "error", err)
	return err
}

// emit hands a fact to OnEvent, then logs it. One that panics is logged
// and changes nothing. The fact comes before the entry, so that a Logger
// that blocks does not hold the fact it would log (OBS-R03); the watch
// runs on a goroutine of its own connection, where Revalidate runs too,
// and a callback that blocks there holds that connection's later checks
// only (OBSERVABILITY.md, "Security-event capacity").
func (w *Watch) emit(ev iec104.TLSCertEvent) {
	if f := w.Policy.OnEvent; f != nil {
		_ = w.Running.Call(w.Log, "TLSCertPolicy.OnEvent", func() { f(ev) })
	}
	switch ev.Kind {
	case iec104.TLSCertExpiring:
		w.Log.Warn("TLS certificate expiring", "not_after", ev.NotAfter.Format(time.RFC3339))
	case iec104.TLSCertExpired:
		w.Log.Warn("TLS certificate expired", "not_after", ev.NotAfter.Format(time.RFC3339))
	case iec104.TLSCertRevalidated, iec104.TLSCertRefused:
		// A revalidation is not logged; a refusal is logged by refuse.
	}
}
