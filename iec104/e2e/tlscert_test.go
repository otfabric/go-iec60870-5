// SPDX-License-Identifier: MIT

package e2e_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	iec104 "github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/client"
	"github.com/otfabric/go-iec60870-5/iec104/internal/testutil"
	"github.com/otfabric/go-iec60870-5/iec104/server"
)

// The lifecycle of a controlling station's certificate, both ends with a
// certificate policy: the station reports the approaching expiry and ends
// the session when it has passed (its own decision, not a default); the
// client reconnects with the expired certificate, which the station's
// handshake refuses; the client renews its certificate and the controlled
// reconnection is admitted and revalidated. A session whose certificate
// is valid is never ended.
func TestTLSClientCertificateLifecycle(t *testing.T) {
	pki := testutil.NewPKI(t)
	now := time.Now()
	stationCert := pki.Issue(t, now.Add(-time.Hour), now.Add(time.Hour))
	// Certificates hold whole seconds: an expiry 1 to 2 s ahead.
	shortLived := pki.Issue(t, now.Add(-time.Hour), now.Truncate(time.Second).Add(2*time.Second))
	var current atomic.Pointer[tls.Certificate]
	current.Store(&shortLived)

	var mu sync.Mutex
	var rejected []server.ConnectionEvent
	var closed []server.ConnectionEvent
	var stationFacts []iec104.TLSCertEvent
	refusedExpired := errors.New("client certificate expired")
	srv, err := server.New(server.HandlerFunc(func(s *server.Session, req *asdu.ASDU) { _ = s.Confirm(req) }),
		server.WithParams(testutil.Params()),
		server.WithTLS(&tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{stationCert},
			ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pki.Pool}),
		server.WithObserver(server.Observer{Connection: func(ev server.ConnectionEvent) {
			mu.Lock()
			defer mu.Unlock()
			switch ev.Kind {
			case server.ConnectionRejected:
				rejected = append(rejected, ev)
			case server.ConnectionClosed:
				closed = append(closed, ev)
			case server.ConnectionOpened:
			}
		}}),
		server.WithTLSCertPolicy(iec104.TLSCertPolicy{
			Warning: time.Second,
			Revalidate: func(_ context.Context, in iec104.TLSCheck) error {
				if in.Now.After(in.NotAfter) {
					return refusedExpired
				}
				return nil
			},
			OnEvent: func(ev iec104.TLSCertEvent) {
				mu.Lock()
				stationFacts = append(stationFacts, ev)
				mu.Unlock()
			},
		}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()

	var clientChecks atomic.Int32
	c, err := client.Dial(context.Background(), ln.Addr().String(), client.WithParams(testutil.Params()),
		client.WithReconnect(client.Reconnect{MinDelay: 20 * time.Millisecond, MaxDelay: 50 * time.Millisecond}),
		client.WithTLS(&tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pki.Pool,
			GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return current.Load(), nil }}),
		client.WithTLSCertPolicy(iec104.TLSCertPolicy{
			Revalidate: func(context.Context, iec104.TLSCheck) error { clientChecks.Add(1); return nil },
		}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()

	// The station ends the session once the certificate has expired.
	testutil.Eventually(t, "the session ended by the station's policy", func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, ev := range closed {
			if errors.Is(ev.Err, refusedExpired) && errors.Is(ev.Err, iec104.ErrTLSCertificateRefused) {
				return true
			}
		}
		return false
	})
	// The reconnection presents the expired certificate: the handshake
	// refuses it.
	testutil.Eventually(t, "a reconnect refused by the handshake", func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, ev := range rejected {
			var invalid x509.CertificateInvalidError
			if ev.Reason == server.RejectTLSHandshake && errors.As(ev.Err, &invalid) && invalid.Reason == x509.Expired {
				return true
			}
		}
		return false
	})
	if c.State() == iec104.StateStarted {
		t.Fatal("started with an expired certificate")
	}

	renewed := pki.Issue(t, time.Now().Add(-time.Minute), time.Now().Add(time.Hour))
	current.Store(&renewed)
	testutil.Eventually(t, "the renewed connection", func() bool { return c.State() == iec104.StateStarted })
	if err := c.TestCommand(context.Background(), 1); err != nil {
		t.Errorf("TestCommand: %v", err)
	}
	mu.Lock()
	var kinds []iec104.TLSCertEventKind
	for _, ev := range stationFacts {
		kinds = append(kinds, ev.Kind)
	}
	last := stationFacts[len(stationFacts)-1]
	mu.Unlock()
	if last.Kind != iec104.TLSCertRevalidated || last.Reason != iec104.TLSCheckEstablished || !last.NotAfter.Equal(renewed.Leaf.NotAfter) {
		t.Errorf("last station fact %+v (all %v)", last, kinds)
	}
	if n := clientChecks.Load(); n < 2 {
		t.Errorf("the client's policy was asked %d times", n)
	}
	// The renewed session is not ended.
	time.Sleep(100 * time.Millisecond)
	if c.State() != iec104.StateStarted {
		t.Errorf("state %v", c.State())
	}
}
