// SPDX-License-Identifier: MIT

package server_test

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

	iec104 "github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/client"
	"github.com/otfabric/go-iec60870-5/iec104/internal/testutil"
	"github.com/otfabric/go-iec60870-5/iec104/server"
)

// conns records the connection facts of a server.
type conns struct {
	mu  sync.Mutex
	evs []server.ConnectionEvent
}

func (c *conns) add(ev server.ConnectionEvent) {
	c.mu.Lock()
	c.evs = append(c.evs, ev)
	c.mu.Unlock()
}

func (c *conns) find(kind server.ConnectionKind) (server.ConnectionEvent, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, ev := range c.evs {
		if ev.Kind == kind {
			return ev, true
		}
	}
	return server.ConnectionEvent{}, false
}

// certFacts records the facts of a policy.
type certFacts struct {
	mu  sync.Mutex
	evs []iec104.TLSCertEvent
}

func (f *certFacts) add(ev iec104.TLSCertEvent) {
	f.mu.Lock()
	f.evs = append(f.evs, ev)
	f.mu.Unlock()
}

func (f *certFacts) find(kind iec104.TLSCertEventKind) (iec104.TLSCertEvent, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, ev := range f.evs {
		if ev.Kind == kind {
			return ev, true
		}
	}
	return iec104.TLSCertEvent{}, false
}

// mutualTLS returns the station's tls.Config, which verifies client
// certificates of pki, and a client's with cert.
func mutualTLS(t *testing.T, pki *testutil.PKI, cert tls.Certificate) (srv, cli *tls.Config) {
	t.Helper()
	now := time.Now()
	station := pki.Issue(t, now.Add(-time.Hour), now.Add(time.Hour))
	srv = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{station},
		ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pki.Pool}
	cli = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pki.Pool, Certificates: []tls.Certificate{cert}}
	return srv, cli
}

// listen serves srv on a plain listener (WithTLS runs the handshake).
func listen(t *testing.T, srv *server.Server) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	return ln.Addr().String()
}

// A controlling station whose certificate has expired fails the handshake,
// without a policy and with one, whose Revalidate is not asked.
func TestTLSExpiredClientCertificateRejected(t *testing.T) {
	pki := testutil.NewPKI(t)
	now := time.Now()
	expired := pki.Issue(t, now.Add(-48*time.Hour), now.Add(-time.Hour))
	for _, withPolicy := range []bool{false, true} {
		srvCfg, cliCfg := mutualTLS(t, pki, expired)
		var seen conns
		var asked atomic.Int32
		opts := []server.Option{server.WithParams(testutil.Params()), server.WithTLS(srvCfg),
			server.WithObserver(server.Observer{Connection: seen.add})}
		if withPolicy {
			opts = append(opts, server.WithTLSCertPolicy(iec104.TLSCertPolicy{
				Revalidate: func(context.Context, iec104.TLSCheck) error { asked.Add(1); return nil },
			}))
		}
		srv := newServer(t, opts...)
		addr := listen(t, srv)
		if c, err := client.Dial(context.Background(), addr, client.WithParams(testutil.Params()), client.WithTLS(cliCfg)); err == nil {
			_ = c.Close()
			t.Fatalf("policy %v: connected with an expired certificate", withPolicy)
		}
		var ev server.ConnectionEvent
		testutil.Eventually(t, "the rejection", func() bool {
			var ok bool
			ev, ok = seen.find(server.ConnectionRejected)
			return ok
		})
		var invalid x509.CertificateInvalidError
		if ev.Reason != server.RejectTLSHandshake || !errors.As(ev.Err, &invalid) || invalid.Reason != x509.Expired {
			t.Errorf("policy %v: %+v", withPolicy, ev)
		}
		if asked.Load() != 0 {
			t.Errorf("policy %v: Revalidate asked", withPolicy)
		}
	}
}

// Revalidate refuses after the handshake: no session exists, and the
// rejection is reported as RejectTLSCertificate.
func TestTLSCertPolicyRejectsConnection(t *testing.T) {
	pki := testutil.NewPKI(t)
	now := time.Now()
	cert := pki.Issue(t, now.Add(-time.Hour), now.Add(time.Hour))
	srvCfg, cliCfg := mutualTLS(t, pki, cert)
	revoked := errors.New("revoked")
	var seen conns
	var facts certFacts
	var check iec104.TLSCheck
	srv := newServer(t, server.WithParams(testutil.Params()), server.WithTLS(srvCfg),
		server.WithObserver(server.Observer{Connection: seen.add}),
		server.WithTLSCertPolicy(iec104.TLSCertPolicy{
			Revalidate: func(_ context.Context, in iec104.TLSCheck) error { check = in; return revoked },
			OnEvent:    facts.add,
		}))
	addr := listen(t, srv)
	if c, err := client.Dial(context.Background(), addr, client.WithParams(testutil.Params()), client.WithTLS(cliCfg)); err == nil {
		_ = c.Close()
		t.Fatal("connected")
	}
	var ev server.ConnectionEvent
	testutil.Eventually(t, "the rejection", func() bool {
		var ok bool
		ev, ok = seen.find(server.ConnectionRejected)
		return ok
	})
	if ev.Reason != server.RejectTLSCertificate || !errors.Is(ev.Err, iec104.ErrTLSCertificateRefused) || !errors.Is(ev.Err, revoked) {
		t.Errorf("rejection %+v", ev)
	}
	if _, ok := seen.find(server.ConnectionOpened); ok {
		t.Error("a session was opened")
	}
	if check.Reason != iec104.TLSCheckEstablished || check.SessionID != 0 || check.Certificate == nil || !check.Certificate.Equal(cert.Leaf) {
		t.Errorf("check %+v", check)
	}
	if f, ok := facts.find(iec104.TLSCertRefused); !ok || !errors.Is(f.Err, revoked) {
		t.Errorf("fact %+v", f)
	}
	if server.RejectTLSCertificate.String() != "TLS certificate" {
		t.Errorf("String %q", server.RejectTLSCertificate.String())
	}
}

// The policy needs TLS: a server given a plain listener without WithTLS
// refuses every connection.
func TestTLSCertPolicyRejectsPlainConnection(t *testing.T) {
	var seen conns
	srv := newServer(t, server.WithParams(testutil.Params()), server.WithObserver(server.Observer{Connection: seen.add}),
		server.WithTLSCertPolicy(iec104.TLSCertPolicy{}))
	addr := listen(t, srv)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if c, err := client.Dial(ctx, addr, client.WithParams(testutil.Params())); err == nil {
		_ = c.Close()
		t.Fatal("connected without TLS")
	}
	testutil.Eventually(t, "the rejection", func() bool {
		ev, ok := seen.find(server.ConnectionRejected)
		return ok && ev.Reason == server.RejectTLSCertificate
	})
}

// On a session the policy reports the warning and the expiry of the client
// certificate, keyed by the session; the session goes on until Revalidate
// refuses, which ends it with ErrTLSCertificateRefused.
func TestTLSCertPolicyEndsSession(t *testing.T) {
	pki := testutil.NewPKI(t)
	now := time.Now()
	// Certificates hold whole seconds: an expiry 1 to 2 s ahead.
	cert := pki.Issue(t, now.Add(-time.Hour), now.Truncate(time.Second).Add(2*time.Second))
	srvCfg, cliCfg := mutualTLS(t, pki, cert)
	var seen conns
	var facts certFacts
	expired := errors.New("expired")
	srv := newServer(t, server.WithParams(testutil.Params()), server.WithTLS(srvCfg),
		server.WithObserver(server.Observer{Connection: seen.add}),
		server.WithTLSCertPolicy(iec104.TLSCertPolicy{
			Warning: time.Second,
			Revalidate: func(_ context.Context, in iec104.TLSCheck) error {
				if in.Reason == iec104.TLSCheckExpired {
					return expired
				}
				return nil
			},
			OnEvent: facts.add,
		}))
	addr := listen(t, srv)
	c, err := client.Dial(context.Background(), addr, client.WithParams(testutil.Params()), client.WithTLS(cliCfg))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	var closed server.ConnectionEvent
	testutil.Eventually(t, "the session's end", func() bool {
		var ok bool
		closed, ok = seen.find(server.ConnectionClosed)
		return ok
	})
	if !errors.Is(closed.Err, iec104.ErrTLSCertificateRefused) || !errors.Is(closed.Err, expired) || closed.SessionID == 0 {
		t.Errorf("closed %+v", closed)
	}
	for _, k := range []iec104.TLSCertEventKind{iec104.TLSCertExpiring, iec104.TLSCertExpired, iec104.TLSCertRefused} {
		f, ok := facts.find(k)
		if !ok || f.SessionID != closed.SessionID || !f.NotAfter.Equal(cert.Leaf.NotAfter) {
			t.Errorf("%v: %+v", k, f)
		}
	}
	testutil.Eventually(t, "the client disconnected", func() bool { return c.State() == iec104.StateDisconnected })
}

// Revalidate may close the server: Close returns from there, and the
// server is closed.
func TestTLSCertPolicyRevalidateClosesServer(t *testing.T) {
	pki := testutil.NewPKI(t)
	now := time.Now()
	srvCfg, cliCfg := mutualTLS(t, pki, pki.Issue(t, now.Add(-time.Hour), now.Add(time.Hour)))
	var srv *server.Server
	returned := make(chan struct{})
	var once sync.Once
	srv = newServer(t, server.WithParams(testutil.Params()), server.WithTLS(srvCfg),
		server.WithTLSCertPolicy(iec104.TLSCertPolicy{
			Interval: 5 * time.Millisecond,
			Revalidate: func(_ context.Context, in iec104.TLSCheck) error {
				if in.Reason == iec104.TLSCheckInterval {
					once.Do(func() {
						_ = srv.Close()
						close(returned)
					})
				}
				return nil
			},
		}))
	addr := listen(t, srv)
	c, err := client.Dial(context.Background(), addr, client.WithParams(testutil.Params()), client.WithTLS(cliCfg))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("Close from Revalidate did not return")
	}
	_ = srv.Close()
}

// The clock of the policy is the tls.Config's Time when it is set, and a
// TLS listener given to Serve is watched as well.
func TestTLSCertPolicyServerClockAndTLSListener(t *testing.T) {
	pki := testutil.NewPKI(t)
	now := time.Now()
	srvCfg, cliCfg := mutualTLS(t, pki, pki.Issue(t, now.Add(-time.Hour), now.Add(3*time.Hour)))
	srvCfg.Time = func() time.Time { return time.Now().Add(2 * time.Hour) }
	var facts certFacts
	srv := newServer(t, server.WithParams(testutil.Params()), server.WithTLS(srvCfg),
		server.WithTLSCertPolicy(iec104.TLSCertPolicy{Warning: 90 * time.Minute, OnEvent: facts.add}))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(tls.NewListener(ln, srvCfg)) }()
	c, err := client.Dial(context.Background(), ln.Addr().String(), client.WithParams(testutil.Params()), client.WithTLS(cliCfg))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	testutil.Eventually(t, "the warning", func() bool {
		_, ok := facts.find(iec104.TLSCertExpiring)
		return ok
	})
}
