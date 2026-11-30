//go:build interop

// SPDX-License-Identifier: MIT

package interop

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	iec104 "github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/client"
	"github.com/otfabric/go-iec60870-5/iec104/internal/station"
	"github.com/otfabric/go-iec60870-5/iec104/server"
)

// The lifecycle of the TLS certificates (IEC 62351-3, the transport) with
// client.WithTLSCertPolicy and server.WithTLSCertPolicy, against the
// references that declare TLS. The certificates are made when the test
// runs; the reference sees each as it would see an operator's. What the
// tests show is the behaviour of go-iec60870-5 against an independent TLS
// peer; the references' own treatment of expiry is not a reference for
// anything.

// errs collects what a state handler is told.
type errs struct {
	mu   sync.Mutex
	list []error
}

func (e *errs) add(_ iec104.State, err error) {
	if err == nil {
		return
	}
	e.mu.Lock()
	e.list = append(e.list, err)
	e.mu.Unlock()
}

func (e *errs) any(match func(error) bool) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, err := range e.list {
		if match(err) {
			return true
		}
	}
	return false
}

func expiredCert(err error) bool {
	var invalid x509.CertificateInvalidError
	return errors.As(err, &invalid) && invalid.Reason == x509.Expired
}

// facts collects what a certificate policy reports.
type facts struct {
	mu  sync.Mutex
	evs []iec104.TLSCertEvent
}

func (f *facts) add(ev iec104.TLSCertEvent) {
	f.mu.Lock()
	f.evs = append(f.evs, ev)
	f.mu.Unlock()
}

func (f *facts) last(kind iec104.TLSCertEventKind) (iec104.TLSCertEvent, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.evs) - 1; i >= 0; i-- {
		if f.evs[i].Kind == kind {
			return f.evs[i], true
		}
	}
	return iec104.TLSCertEvent{}, false
}

// TestTLSCertificateLifecycleClient: the go-iec60870-5 client with a
// certificate policy against a reference station with --tls. The client's
// clock (tls.Config.Time, which the policy uses too) is moved past the
// station certificate's expiry: the policy reports it and the
// application's Revalidate ends the connection; the controlled
// reconnection is refused by the handshake with the reference; the
// operator renews the station certificate (new files, container
// restarted) and the client takes it after a full handshake and a new
// revalidation. Last, a station whose certificate has really expired is
// refused at establishment.
func TestTLSCertificateLifecycleClient(t *testing.T) {
	forEachAdapter(t, func(t *testing.T, a adapter) {
		tr := newTransport(t)
		// The station's certificate expires 12 h from now, well before the
		// authority (48 h), which must stay valid by the moved clock.
		tr.reissue(t, "station", time.Now().Add(-time.Hour), time.Now().Add(12*time.Hour), tlsStationName)
		fx := loadExtended(t, a)
		ca := fx.Station.CommonAddr
		srv := startServerWith(t, a, tr.mount(), append(append([]string{}, extendedFlags...), tlsFlags("station", "ca")...)...)
		srv.waitEvent(t, "tls ready", func(e event) bool { return e["event"] == "ready" && e["tls"] == true })
		ctx := context.Background()

		var shift atomic.Int64
		cfg := tlsClientConfig(tr.scada, tr.authority)
		cfg.Time = func() time.Time { return time.Now().Add(time.Duration(shift.Load())) }
		refused := errors.New("station certificate expired")
		var seen errs
		var f facts
		c := dial(t, srv.addr, client.WithTLS(cfg), client.WithStateHandler(seen.add),
			client.WithReconnect(client.Reconnect{MinDelay: 50 * time.Millisecond, MaxDelay: 200 * time.Millisecond}),
			client.WithTLSCertPolicy(iec104.TLSCertPolicy{
				Interval: 50 * time.Millisecond,
				Revalidate: func(_ context.Context, in iec104.TLSCheck) error {
					if in.Now.After(in.NotAfter) {
						return refused
					}
					return nil
				},
				OnEvent: f.add,
			}))
		if _, err := c.CounterInterrogate(ctx, ca, asdu.CounterGeneral, asdu.FreezeRead); err != nil {
			t.Fatalf("CounterInterrogate: %v", err)
		}
		if ev, ok := f.last(iec104.TLSCertRevalidated); !ok || ev.Reason != iec104.TLSCheckEstablished ||
			ev.Certificate == nil || ev.Certificate.Subject.CommonName != "station" {
			t.Errorf("establishment: %+v", ev)
		}

		// The station certificate expires (by the client's clock).
		shift.Store(int64(13 * time.Hour))
		eventually(t, 10*time.Second, "the policy's refusal", func() bool {
			return seen.any(func(err error) bool {
				return errors.Is(err, refused) && errors.Is(err, iec104.ErrTLSCertificateRefused)
			})
		})
		if _, ok := f.last(iec104.TLSCertExpired); !ok {
			t.Error("no expired fact")
		}
		eventually(t, 10*time.Second, "a reconnect refused by the handshake", func() bool { return seen.any(expiredCert) })
		if c.State() == iec104.StateStarted {
			t.Fatal("started with an expired station certificate")
		}

		// The operator renews the station certificate.
		renewed := tr.reissue(t, "station", time.Now().Add(-time.Hour), time.Now().Add(40*time.Hour), tlsStationName)
		srv.restart(t)
		eventually(t, 30*time.Second, "the renewed connection", func() bool { return c.State() == iec104.StateStarted })
		if _, err := c.CounterInterrogate(ctx, ca, asdu.CounterGeneral, asdu.FreezeRead); err != nil {
			t.Errorf("CounterInterrogate after the renewal: %v", err)
		}
		if ev, ok := f.last(iec104.TLSCertRevalidated); !ok || !ev.NotAfter.Equal(renewed.Leaf.NotAfter) {
			t.Errorf("revalidation of the renewed certificate: %+v", ev)
		}
		_ = c.Close()

		// A station certificate that has expired before the connection: the
		// handshake refuses it, and the policy is not asked.
		tr.reissue(t, "station", time.Now().Add(-48*time.Hour), time.Now().Add(-time.Hour), tlsStationName)
		srv.restart(t)
		var asked atomic.Int32
		short, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		c2, err := client.Dial(short, srv.addr, client.WithTLS(tlsClientConfig(tr.scada, tr.authority)),
			client.WithTLSCertPolicy(iec104.TLSCertPolicy{
				Revalidate: func(context.Context, iec104.TLSCheck) error { asked.Add(1); return nil },
			}))
		if err == nil {
			_ = c2.Close()
			t.Fatal("connected to a station whose certificate has expired")
		}
		if !expiredCert(err) || asked.Load() != 0 {
			t.Errorf("Dial: %v, asked %d", err, asked.Load())
		}
	}, featTLSServer)
}

// TestTLSCertificateLifecycleServer: the reference clients with --tls
// against a go-iec60870-5 station with a certificate policy. A client
// certificate that has expired fails the station's handshake; one the
// policy's Revalidate refuses gets no session; a valid one is served, and
// the policy reports its revalidation.
func TestTLSCertificateLifecycleServer(t *testing.T) {
	forEachAdapter(t, func(t *testing.T, a adapter) {
		tr := newTransport(t)
		fx := loadExtended(t, a)
		now := time.Now()
		tr.reissue(t, "scada-expired", now.Add(-48*time.Hour), now.Add(-time.Hour))
		tr.reissue(t, "scada-revoked", now.Add(-time.Hour), now.Add(48*time.Hour))
		// The station of this test is the go-iec60870-5 one.
		cfg := tlsServerConfig(tr)
		var mu sync.Mutex
		var conns []server.ConnectionEvent
		var started atomic.Int64
		var f facts
		st := station.StartTLS(t, fx, cfg,
			server.WithObserver(server.Observer{Connection: func(ev server.ConnectionEvent) {
				mu.Lock()
				conns = append(conns, ev)
				mu.Unlock()
			}}),
			server.WithStateHandler(func(_ *server.Session, state iec104.State, _ error) {
				if state == iec104.StateStarted {
					started.Add(1)
				}
			}),
			server.WithTLSCertPolicy(iec104.TLSCertPolicy{
				Revalidate: func(_ context.Context, in iec104.TLSCheck) error {
					if in.Certificate != nil && in.Certificate.Subject.CommonName == "scada-revoked" {
						return errors.New("revoked by the application")
					}
					return nil
				},
				OnEvent: f.add,
			}))
		rejected := func(reason server.RejectReason, match func(error) bool) bool {
			mu.Lock()
			defer mu.Unlock()
			for _, ev := range conns {
				if ev.Kind == server.ConnectionRejected && ev.Reason == reason && match(ev.Err) {
					return true
				}
			}
			return false
		}

		t.Run("expired", func(t *testing.T) {
			r := runClientWith(t, a, st.Addr, tr.mount(), append([]string{"counter-interrogate", "--timeout-ms", "3000"},
				tlsFlags("scada-expired", "ca")...)...)
			if r.exit == 0 || r.OK || r.StartDT || len(r.ASDUs) != 0 {
				t.Errorf("a client with an expired certificate got through: %s", r.summary())
			}
			eventually(t, 5*time.Second, "the handshake's refusal", func() bool { return rejected(server.RejectTLSHandshake, expiredCert) })
		})
		t.Run("refused by the policy", func(t *testing.T) {
			r := runClientWith(t, a, st.Addr, tr.mount(), append([]string{"counter-interrogate", "--timeout-ms", "3000"},
				tlsFlags("scada-revoked", "ca")...)...)
			if r.exit == 0 || r.OK || r.StartDT || len(r.ASDUs) != 0 {
				t.Errorf("a refused client got through: %s", r.summary())
			}
			eventually(t, 5*time.Second, "the policy's refusal", func() bool {
				return rejected(server.RejectTLSCertificate, func(err error) bool { return errors.Is(err, iec104.ErrTLSCertificateRefused) })
			})
		})
		if n := started.Load(); n != 0 {
			t.Errorf("%d refused connections started data transfer", n)
		}
		t.Run("valid", func(t *testing.T) {
			r := runClientWith(t, a, st.Addr, tr.mount(), append([]string{"counter-interrogate"}, tlsFlags("scada", "ca")...)...)
			if !r.OK || r.exit != 0 {
				t.Errorf("a valid client was refused: %s", r.summary())
			}
			ev, ok := f.last(iec104.TLSCertRevalidated)
			if !ok || ev.Certificate == nil || ev.Certificate.Subject.CommonName != "scada" {
				t.Errorf("revalidation: %+v", ev)
			}
		})
	}, featTLSClient, featGroups, featBitstringQ)
}

// tlsServerConfig is the go-iec60870-5 station's tls.Config of the TLS tests:
// mutual authentication with the test authority.
func tlsServerConfig(tr *transport) *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{tr.station},
		ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: tr.authority}
}
