// SPDX-License-Identifier: MIT

package client_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"runtime"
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

// certStation is a TLS station whose certificate a test replaces, as an
// operator renews it.
type certStation struct {
	*tlsStation
	cert atomic.Pointer[tls.Certificate]
}

func newCertStation(t *testing.T, cert tls.Certificate) *certStation {
	t.Helper()
	st := &certStation{}
	st.cert.Store(&cert)
	cfg := &tls.Config{MinVersion: tls.VersionTLS12,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return st.cert.Load(), nil }}
	st.tlsStation = newTLSStation(t, cfg)
	return st
}

func (st *certStation) renew(cert tls.Certificate) { st.cert.Store(&cert) }

// certEvents records the facts of a policy.
type certEvents struct {
	mu  sync.Mutex
	evs []iec104.TLSCertEvent
}

func (r *certEvents) add(ev iec104.TLSCertEvent) {
	r.mu.Lock()
	r.evs = append(r.evs, ev)
	r.mu.Unlock()
}

func (r *certEvents) kinds() []iec104.TLSCertEventKind {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]iec104.TLSCertEventKind, len(r.evs))
	for i, ev := range r.evs {
		out[i] = ev.Kind
	}
	return out
}

func (r *certEvents) has(k iec104.TLSCertEventKind) bool {
	for _, got := range r.kinds() {
		if got == k {
			return true
		}
	}
	return false
}

func (r *certEvents) last() iec104.TLSCertEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.evs[len(r.evs)-1]
}

// stateLog records what the state handler is told.
type stateLog struct {
	mu   sync.Mutex
	errs []error
	sts  []iec104.State
}

func (l *stateLog) handler() client.Option {
	return client.WithStateHandler(func(s iec104.State, err error) {
		l.mu.Lock()
		l.sts = append(l.sts, s)
		l.errs = append(l.errs, err)
		l.mu.Unlock()
	})
}

func (l *stateLog) sawErr(target error) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, err := range l.errs {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

func (l *stateLog) sawErrAs(target any) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, err := range l.errs {
		if err != nil && errors.As(err, target) {
			return true
		}
	}
	return false
}

func trusting(pki *testutil.PKI) *tls.Config {
	return &tls.Config{RootCAs: pki.Pool, MinVersion: tls.VersionTLS12}
}

// A certificate that has expired before the connection is established
// fails the handshake: without a policy, as the tls.Config verifies it,
// and with one, whose Revalidate is then not asked.
func TestTLSExpiredCertificateRefusedAtEstablishment(t *testing.T) {
	pki := testutil.NewPKI(t)
	now := time.Now()
	st := newCertStation(t, pki.Issue(t, now.Add(-48*time.Hour), now.Add(-time.Hour)))
	for _, withPolicy := range []bool{false, true} {
		var asked atomic.Int32
		opts := []client.Option{client.WithParams(testutil.Params()), client.WithTLS(trusting(pki))}
		if withPolicy {
			opts = append(opts, client.WithTLSCertPolicy(iec104.TLSCertPolicy{
				Revalidate: func(context.Context, iec104.TLSCheck) error { asked.Add(1); return nil },
			}))
		}
		c, err := client.Dial(context.Background(), st.addr, opts...)
		if err == nil {
			_ = c.Close()
			t.Fatalf("policy %v: connected with an expired certificate", withPolicy)
		}
		var invalid x509.CertificateInvalidError
		if !errors.Is(err, iec104.ErrConnectFailed) || !errors.As(err, &invalid) || invalid.Reason != x509.Expired {
			t.Errorf("policy %v: %v, want ErrConnectFailed and an expired certificate", withPolicy, err)
		}
		if n := asked.Load(); n != 0 {
			t.Errorf("policy %v: Revalidate asked %d times", withPolicy, n)
		}
	}
	if n := len(st.srv.Sessions()); n != 0 {
		t.Errorf("%d sessions", n)
	}
}

// Revalidate is asked after the handshake and before anything is sent; an
// error refuses the connection, which Connect reports with both errors.
func TestTLSCertPolicyRefusesAtEstablishment(t *testing.T) {
	pki := testutil.NewPKI(t)
	now := time.Now()
	cert := pki.Issue(t, now.Add(-time.Hour), now.Add(time.Hour))
	st := newCertStation(t, cert)
	revoked := errors.New("revoked")
	var evs certEvents
	var check iec104.TLSCheck
	c, err := client.Dial(context.Background(), st.addr, client.WithParams(testutil.Params()), client.WithTLS(trusting(pki)),
		client.WithTLSCertPolicy(iec104.TLSCertPolicy{
			Revalidate: func(ctx context.Context, in iec104.TLSCheck) error {
				check = in
				if _, ok := ctx.Deadline(); !ok {
					t.Error("the establishment check has no deadline")
				}
				return revoked
			},
			OnEvent: evs.add,
		}))
	if err == nil {
		_ = c.Close()
		t.Fatal("connected")
	}
	if !errors.Is(err, iec104.ErrConnectFailed) || !errors.Is(err, iec104.ErrTLSCertificateRefused) || !errors.Is(err, revoked) {
		t.Errorf("Dial: %v", err)
	}
	if check.Reason != iec104.TLSCheckEstablished || check.Certificate == nil || !check.Certificate.Equal(cert.Leaf) ||
		!check.NotAfter.Equal(cert.Leaf.NotAfter) || check.SessionID != 0 || check.Remote == nil || check.Now.IsZero() ||
		len(check.State.VerifiedChains) == 0 {
		t.Errorf("check %+v", check)
	}
	if got := evs.kinds(); len(got) != 1 || got[0] != iec104.TLSCertRefused || !errors.Is(evs.last().Err, revoked) {
		t.Errorf("events %v", got)
	}
	// Nothing was sent: the station never started data transfer.
	testutil.Eventually(t, "no session", func() bool { return len(st.srv.Sessions()) == 0 })
}

// A Revalidate that panics refuses, and the client goes on.
func TestTLSCertPolicyRevalidatePanicRefuses(t *testing.T) {
	pki := testutil.NewPKI(t)
	now := time.Now()
	st := newCertStation(t, pki.Issue(t, now.Add(-time.Hour), now.Add(time.Hour)))
	c, err := client.New(st.addr, client.WithParams(testutil.Params()), client.WithTLS(trusting(pki)),
		client.WithTLSCertPolicy(iec104.TLSCertPolicy{
			Revalidate: func(context.Context, iec104.TLSCheck) error { panic("no answer") },
		}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	err = c.Connect(context.Background())
	if !errors.Is(err, iec104.ErrTLSCertificateRefused) || errors.Is(err, iec104.ErrClosed) {
		t.Fatalf("Connect: %v", err)
	}
	if c.State() != iec104.StateDisconnected {
		t.Errorf("state %v", c.State())
	}
}

// The policy needs a TLS connection: a plain one is refused without asking
// Revalidate.
func TestTLSCertPolicyRefusesPlainConnection(t *testing.T) {
	addr := serveHandler(t, server.HandlerFunc(func(s *server.Session, req *asdu.ASDU) { _ = s.Confirm(req) }))
	var asked atomic.Int32
	var evs certEvents
	c, err := client.Dial(context.Background(), addr, client.WithParams(testutil.Params()),
		client.WithTLSCertPolicy(iec104.TLSCertPolicy{
			Revalidate: func(context.Context, iec104.TLSCheck) error { asked.Add(1); return nil },
			OnEvent:    evs.add,
		}))
	if err == nil {
		_ = c.Close()
		t.Fatal("connected without TLS")
	}
	if !errors.Is(err, iec104.ErrTLSCertificateRefused) || asked.Load() != 0 {
		t.Errorf("Dial: %v, asked %d", err, asked.Load())
	}
	if got := evs.kinds(); len(got) != 1 || got[0] != iec104.TLSCertRefused {
		t.Errorf("events %v", got)
	}
}

// Expiry alone ends nothing: without a policy, and with one that only
// observes, the connection goes on past the certificate's NotAfter. The
// policy reports the warning and the expiry, in that order.
func TestTLSCertExpiryDoesNotEndConnection(t *testing.T) {
	for _, withPolicy := range []bool{false, true} {
		pki := testutil.NewPKI(t)
		now := time.Now()
		// Certificates hold whole seconds: an expiry 1 to 2 s ahead.
		cert := pki.Issue(t, now.Add(-time.Hour), now.Truncate(time.Second).Add(2*time.Second))
		st := newCertStation(t, cert)
		var evs certEvents
		opts := []client.Option{client.WithParams(testutil.Params()), client.WithTLS(trusting(pki))}
		if withPolicy {
			opts = append(opts, client.WithTLSCertPolicy(iec104.TLSCertPolicy{Warning: time.Second, OnEvent: evs.add}))
		}
		c, err := client.Dial(context.Background(), st.addr, opts...)
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Until(cert.Leaf.NotAfter) + 300*time.Millisecond)
		if err := c.TestCommand(context.Background(), 1); err != nil {
			t.Errorf("policy %v: TestCommand after the expiry: %v", withPolicy, err)
		}
		if c.State() != iec104.StateStarted {
			t.Errorf("policy %v: state %v", withPolicy, c.State())
		}
		if withPolicy {
			got := evs.kinds()
			if len(got) != 2 || got[0] != iec104.TLSCertExpiring || got[1] != iec104.TLSCertExpired {
				t.Errorf("events %v, want expiring, expired", got)
			}
			if ev := evs.last(); !ev.NotAfter.Equal(cert.Leaf.NotAfter) || ev.Reason != iec104.TLSCheckExpired || ev.Certificate == nil {
				t.Errorf("expired event %+v", ev)
			}
		}
		_ = c.Close()
	}
}

// The application ends the connection when the certificate has expired;
// the controlled reconnection verifies the certificate in a full
// handshake, which refuses the expired one, and takes the renewed one,
// which Revalidate is asked about again.
func TestTLSCertPolicyTerminatesAndReconnectsWithRenewed(t *testing.T) {
	pki := testutil.NewPKI(t)
	now := time.Now()
	// Certificates hold whole seconds: an expiry 1 to 2 s ahead.
	old := pki.Issue(t, now.Add(-time.Hour), now.Truncate(time.Second).Add(2*time.Second))
	st := newCertStation(t, old)
	expired := errors.New("certificate expired")
	var evs certEvents
	var log stateLog
	var checks sync.Map // reason -> count
	c, err := client.Dial(context.Background(), st.addr, client.WithParams(testutil.Params()), client.WithTLS(trusting(pki)),
		client.WithReconnect(client.Reconnect{MinDelay: 20 * time.Millisecond, MaxDelay: 50 * time.Millisecond}),
		log.handler(),
		client.WithTLSCertPolicy(iec104.TLSCertPolicy{
			Warning: 500 * time.Millisecond,
			Revalidate: func(_ context.Context, in iec104.TLSCheck) error {
				n, _ := checks.LoadOrStore(in.Reason, new(atomic.Int32))
				n.(*atomic.Int32).Add(1)
				if in.Now.After(in.NotAfter) {
					return expired
				}
				return nil
			},
			OnEvent: evs.add,
		}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	testutil.Eventually(t, "the refusal at the expiry", func() bool { return log.sawErr(expired) })
	if !log.sawErr(iec104.ErrTLSCertificateRefused) {
		t.Error("the state handler was not told ErrTLSCertificateRefused")
	}
	// The reconnection is refused by the handshake while the certificate is
	// the expired one.
	var invalid x509.CertificateInvalidError
	testutil.Eventually(t, "a reconnect refused by the handshake", func() bool { return log.sawErrAs(&invalid) })
	if invalid.Reason != x509.Expired {
		t.Errorf("reconnect refused with %v", invalid)
	}
	if s := c.State(); s == iec104.StateStarted {
		t.Fatal("started with an expired certificate")
	}

	renewed := pki.Issue(t, time.Now().Add(-time.Minute), time.Now().Add(time.Hour))
	st.renew(renewed)
	testutil.Eventually(t, "reconnected", func() bool { return c.State() == iec104.StateStarted })
	if err := c.TestCommand(context.Background(), 1); err != nil {
		t.Errorf("TestCommand on the renewed connection: %v", err)
	}
	if ev := evs.last(); ev.Kind != iec104.TLSCertRevalidated || ev.Reason != iec104.TLSCheckEstablished || !ev.NotAfter.Equal(renewed.Leaf.NotAfter) {
		t.Errorf("last event %+v", ev)
	}
	for _, k := range []iec104.TLSCertEventKind{iec104.TLSCertExpiring, iec104.TLSCertExpired, iec104.TLSCertRefused, iec104.TLSCertRevalidated} {
		if !evs.has(k) {
			t.Errorf("no %v event: %v", k, evs.kinds())
		}
	}
	for _, r := range []iec104.TLSCheckReason{iec104.TLSCheckEstablished, iec104.TLSCheckExpiring, iec104.TLSCheckExpired} {
		if n, ok := checks.Load(r); !ok || n.(*atomic.Int32).Load() == 0 {
			t.Errorf("Revalidate not asked for %v", r)
		}
	}
}

// Interval asks Revalidate again on the established connection; without
// WithReconnect a refusal disconnects the client.
func TestTLSCertPolicyInterval(t *testing.T) {
	pki := testutil.NewPKI(t)
	now := time.Now()
	st := newCertStation(t, pki.Issue(t, now.Add(-time.Hour), now.Add(time.Hour)))
	var n atomic.Int32
	revoked := errors.New("revoked")
	var log stateLog
	c, err := client.Dial(context.Background(), st.addr, client.WithParams(testutil.Params()), client.WithTLS(trusting(pki)),
		log.handler(),
		client.WithTLSCertPolicy(iec104.TLSCertPolicy{
			Interval: 20 * time.Millisecond,
			Revalidate: func(_ context.Context, in iec104.TLSCheck) error {
				if n.Add(1) >= 4 {
					if in.Reason != iec104.TLSCheckInterval {
						t.Errorf("reason %v", in.Reason)
					}
					return revoked
				}
				return nil
			},
		}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	// The state is "disconnected" before the state handler is told so.
	testutil.Eventually(t, "the state handler told of the end", func() bool {
		return log.sawErr(revoked) && log.sawErr(iec104.ErrTLSCertificateRefused)
	})
	if c.State() != iec104.StateDisconnected {
		t.Errorf("state %v", c.State())
	}
	if c.Phase() != client.PhaseIdle {
		t.Errorf("phase %v", c.Phase())
	}
}

// A Revalidate that is still asked when the connection ends changes
// nothing with its answer, and an OnEvent that panics changes nothing.
func TestTLSCertPolicyLateAnswerAndPanickingObserver(t *testing.T) {
	pki := testutil.NewPKI(t)
	now := time.Now()
	st := newCertStation(t, pki.Issue(t, now.Add(-time.Hour), now.Add(time.Hour)))
	blocked := make(chan struct{})
	var evs certEvents
	c, err := client.Dial(context.Background(), st.addr, client.WithParams(testutil.Params()), client.WithTLS(trusting(pki)),
		client.WithTLSCertPolicy(iec104.TLSCertPolicy{
			Interval: 10 * time.Millisecond,
			Revalidate: func(ctx context.Context, in iec104.TLSCheck) error {
				if in.Reason == iec104.TLSCheckEstablished {
					return nil
				}
				close(blocked)
				<-ctx.Done()
				return ctx.Err()
			},
			OnEvent: func(ev iec104.TLSCertEvent) {
				evs.add(ev)
				panic("observer")
			},
		}))
	if err != nil {
		t.Fatal(err)
	}
	<-blocked
	// The OnEvent of the establishment panicked; the connection is up.
	if c.State() != iec104.StateStarted || !evs.has(iec104.TLSCertRevalidated) {
		t.Fatalf("state %v, events %v", c.State(), evs.kinds())
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if evs.has(iec104.TLSCertRefused) {
		t.Errorf("a late answer was reported: %v", evs.kinds())
	}
}

// Revalidate may close the client: Close returns, from the policy's own
// goroutine, and a Close from elsewhere returns too.
func TestTLSCertPolicyRevalidateCloses(t *testing.T) {
	pki := testutil.NewPKI(t)
	now := time.Now()
	st := newCertStation(t, pki.Issue(t, now.Add(-time.Hour), now.Add(time.Hour)))
	var c *client.Client
	closed := make(chan struct{})
	ready := make(chan struct{})
	c, err := client.New(st.addr, client.WithParams(testutil.Params()), client.WithTLS(trusting(pki)),
		client.WithTLSCertPolicy(iec104.TLSCertPolicy{
			Interval: 10 * time.Millisecond,
			Revalidate: func(_ context.Context, in iec104.TLSCheck) error {
				if in.Reason == iec104.TLSCheckInterval {
					<-ready
					_ = c.Close()
					close(closed)
				}
				return nil
			},
		}))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	close(ready)
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close from Revalidate did not return")
	}
	_ = c.Close()
}

// A Revalidate that ends its goroutine ends the connection.
func TestTLSCertPolicyRevalidateGoexit(t *testing.T) {
	pki := testutil.NewPKI(t)
	now := time.Now()
	st := newCertStation(t, pki.Issue(t, now.Add(-time.Hour), now.Add(time.Hour)))
	var log stateLog
	c, err := client.Dial(context.Background(), st.addr, client.WithParams(testutil.Params()), client.WithTLS(trusting(pki)),
		log.handler(),
		client.WithTLSCertPolicy(iec104.TLSCertPolicy{
			Interval: 10 * time.Millisecond,
			Revalidate: func(_ context.Context, in iec104.TLSCheck) error {
				if in.Reason == iec104.TLSCheckInterval {
					runtime.Goexit()
				}
				return nil
			},
		}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	testutil.Eventually(t, "the state handler told of the end", func() bool {
		return log.sawErr(iec104.ErrCallbackExited) && log.sawErr(iec104.ErrTLSCertificateRefused)
	})
	if c.State() != iec104.StateDisconnected {
		t.Errorf("state %v", c.State())
	}
}

// The policy applies to a TLS connection a Dialer returns, whose
// handshake it completes; a failing handshake fails the connect, and a
// callback of the Dialer's tls.Config that panics closes the client.
func TestTLSCertPolicyWithTLSDialer(t *testing.T) {
	pki := testutil.NewPKI(t)
	now := time.Now()
	st := newCertStation(t, pki.Issue(t, now.Add(-time.Hour), now.Add(time.Hour)))
	dialer := func(cfg *tls.Config) client.Option {
		return client.WithDialer(dialFn(func(ctx context.Context, network, addr string) (net.Conn, error) {
			raw, err := (&net.Dialer{}).DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return tls.Client(raw, cfg), nil
		}))
	}
	var asked atomic.Int32
	policy := client.WithTLSCertPolicy(iec104.TLSCertPolicy{
		Revalidate: func(_ context.Context, in iec104.TLSCheck) error {
			if len(in.State.PeerCertificates) == 0 {
				t.Error("no peer certificate")
			}
			asked.Add(1)
			return nil
		},
	})
	good := trusting(pki)
	good.ServerName = "127.0.0.1"
	c, err := client.Dial(context.Background(), st.addr, client.WithParams(testutil.Params()), dialer(good), policy)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	if asked.Load() != 1 {
		t.Errorf("asked %d", asked.Load())
	}

	bad := &tls.Config{RootCAs: x509.NewCertPool(), ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12}
	if c, err := client.Dial(context.Background(), st.addr, client.WithParams(testutil.Params()), dialer(bad), policy); err == nil {
		_ = c.Close()
		t.Error("connected to an untrusted station")
	} else if errors.Is(err, iec104.ErrTLSCertificateRefused) || !errors.Is(err, iec104.ErrConnectFailed) {
		t.Errorf("Dial: %v", err)
	}

	panicking := good.Clone()
	panicking.VerifyConnection = func(tls.ConnectionState) error { panic(stopValue) }
	if c, err := client.Dial(context.Background(), st.addr, client.WithParams(testutil.Params()), dialer(panicking), policy); err == nil {
		_ = c.Close()
		t.Error("connected")
	} else if !errors.Is(err, iec104.ErrClosed) {
		t.Errorf("Dial: %v", err)
	}
}

// The clock of the policy is the tls.Config's Time when it is set: a
// station whose certificate is an hour from its expiry by that clock is
// in the warning at once.
func TestTLSCertPolicyClockFromConfig(t *testing.T) {
	pki := testutil.NewPKI(t)
	now := time.Now()
	cert := pki.Issue(t, now.Add(-time.Hour), now.Add(3*time.Hour))
	st := newCertStation(t, cert)
	cfg := trusting(pki)
	cfg.Time = func() time.Time { return time.Now().Add(2 * time.Hour) }
	var evs certEvents
	var seen atomic.Pointer[iec104.TLSCheck]
	c, err := client.Dial(context.Background(), st.addr, client.WithParams(testutil.Params()), client.WithTLS(cfg),
		client.WithTLSCertPolicy(iec104.TLSCertPolicy{
			Warning: 90 * time.Minute,
			Revalidate: func(_ context.Context, in iec104.TLSCheck) error {
				seen.Store(&in)
				return nil
			},
			OnEvent: evs.add,
		}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	testutil.Eventually(t, "the warning", func() bool { return evs.has(iec104.TLSCertExpiring) })
	if in := seen.Load(); in == nil || in.Now.Before(now.Add(time.Hour)) {
		t.Errorf("the check's time is not the config's: %+v", in)
	}
}

// Phase follows the connection: dialing, the TLS handshake, starting,
// established, waiting for a reconnect, and idle once closed.
func TestClientPhase(t *testing.T) {
	pki := testutil.NewPKI(t)
	now := time.Now()
	cert := pki.Issue(t, now.Add(-time.Hour), now.Add(time.Hour))
	hold := make(chan struct{})
	inHandshake := make(chan struct{}, 1)
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		select {
		case inHandshake <- struct{}{}:
		default:
		}
		<-hold
		return &cert, nil
	}}
	st := newTLSStation(t, cfg)
	c, err := client.New(st.addr, client.WithParams(testutil.Params()), client.WithTLS(trusting(pki)),
		client.WithReconnect(client.Reconnect{MinDelay: time.Hour}))
	if err != nil {
		t.Fatal(err)
	}
	if p := c.Phase(); p != client.PhaseIdle {
		t.Errorf("before Connect: %v", p)
	}
	done := make(chan error, 1)
	go func() { done <- c.Connect(context.Background()) }()
	<-inHandshake
	if p := c.Phase(); p != client.PhaseHandshaking {
		t.Errorf("in the handshake: %v", p)
	}
	close(hold)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if p := c.Phase(); p != client.PhaseEstablished {
		t.Errorf("connected: %v", p)
	}
	st.dropSessions()
	testutil.Eventually(t, "waiting", func() bool { return c.Phase() == client.PhaseWaiting })
	_ = c.Close()
	if p := c.Phase(); p != client.PhaseIdle {
		t.Errorf("closed: %v", p)
	}
	for p, want := range map[client.Phase]string{client.PhaseIdle: "idle", client.PhaseWaiting: "waiting",
		client.PhaseDialing: "dialing", client.PhaseHandshaking: "handshaking", client.PhaseStarting: "starting",
		client.PhaseEstablished: "established", client.Phase(99): "unknown"} {
		if p.String() != want {
			t.Errorf("%d: %q", p, p.String())
		}
	}
}

// Dialing and starting: a Dialer that has not returned, and a station that
// does not confirm STARTDT.
func TestClientPhaseDialingStarting(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	var conns sync.WaitGroup
	conns.Add(1)
	go func() {
		defer conns.Done()
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		// Reads and never answers.
		buf := make([]byte, 64)
		for {
			if _, err := conn.Read(buf); err != nil {
				_ = conn.Close()
				return
			}
		}
	}()
	release := make(chan struct{})
	dialing := make(chan struct{})
	c, err := client.New(ln.Addr().String(), client.WithParams(testutil.Params()),
		client.WithDialer(dialFn(func(ctx context.Context, network, addr string) (net.Conn, error) {
			close(dialing)
			<-release
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		})))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- c.Connect(context.Background()) }()
	<-dialing
	if p := c.Phase(); p != client.PhaseDialing {
		t.Errorf("dialing: %v", p)
	}
	close(release)
	testutil.Eventually(t, "starting", func() bool { return c.Phase() == client.PhaseStarting })
	_ = c.Close()
	if err := <-done; err == nil {
		t.Error("Connect succeeded")
	}
	if p := c.Phase(); p != client.PhaseIdle {
		t.Errorf("closed: %v", p)
	}
	_ = ln.Close()
	conns.Wait()
}

// A Revalidate that is still asked when Close is called makes Close wait
// until it returns, which it does when its context ends.
func TestTLSCertPolicyCloseWaitsForRevalidate(t *testing.T) {
	pki := testutil.NewPKI(t)
	now := time.Now()
	st := newCertStation(t, pki.Issue(t, now.Add(-time.Hour), now.Add(time.Hour)))
	inside := make(chan struct{})
	var returned atomic.Bool
	c, err := client.Dial(context.Background(), st.addr, client.WithParams(testutil.Params()), client.WithTLS(trusting(pki)),
		client.WithTLSCertPolicy(iec104.TLSCertPolicy{
			Interval: 5 * time.Millisecond,
			Revalidate: func(ctx context.Context, in iec104.TLSCheck) error {
				if in.Reason == iec104.TLSCheckInterval {
					close(inside)
					<-ctx.Done()
					time.Sleep(20 * time.Millisecond)
					returned.Store(true)
				}
				return nil
			},
		}))
	if err != nil {
		t.Fatal(err)
	}
	<-inside
	_ = c.Close()
	if !returned.Load() {
		t.Error("Close returned before Revalidate")
	}
}

// iec104TLSPolicyEvery is a policy that calls f at every interval check
// and allows.
func iec104TLSPolicyEvery(d time.Duration, f func()) iec104.TLSCertPolicy {
	return iec104.TLSCertPolicy{
		Interval: d,
		Revalidate: func(_ context.Context, in iec104.TLSCheck) error {
			if in.Reason == iec104.TLSCheckInterval {
				f()
			}
			return nil
		},
	}
}

// A Revalidate that ends the goroutine of the connect at establishment
// leaves no connection open, and Close returns.
func TestTLSCertPolicyGoexitAtEstablishment(t *testing.T) {
	pki := testutil.NewPKI(t)
	now := time.Now()
	st := newCertStation(t, pki.Issue(t, now.Add(-time.Hour), now.Add(time.Hour)))
	c, err := client.New(st.addr, client.WithParams(testutil.Params()), client.WithTLS(trusting(pki)),
		client.WithTLSCertPolicy(iec104.TLSCertPolicy{
			Revalidate: func(context.Context, iec104.TLSCheck) error { runtime.Goexit(); return nil },
		}))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = c.Connect(context.Background())
	}()
	<-done
	testutil.Eventually(t, "no session", func() bool { return len(st.srv.Sessions()) == 0 })
	_ = c.Close()
}

// A connection that is lost while the Handler is busy, before the client
// has reacted, is no longer established: its phase is idle at once
// without reconnection, waiting with it.
func TestClientPhaseLostBeforeReported(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts []client.Option
		want client.Phase
	}{
		{"without reconnection", nil, client.PhaseIdle},
		{"with reconnection", []client.Option{client.WithReconnect(client.Reconnect{MinDelay: time.Minute})}, client.PhaseWaiting},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := make(chan struct{})
			got := make(chan struct{}, 1)
			var sess atomic.Pointer[server.Session]
			addr := serveHandler(t, server.HandlerFunc(func(s *server.Session, req *asdu.ASDU) {
				sess.Store(s)
				_ = s.Confirm(req)
			}))
			opts := append([]client.Option{client.WithParams(testutil.Params()),
				client.WithHandler(client.HandlerFunc(func(*asdu.ASDU) {
					select {
					case got <- struct{}{}:
					default:
					}
					<-release
				}))}, tc.opts...)
			c, err := client.Dial(context.Background(), addr, opts...)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = c.Close() }()
			defer close(release)
			if err := c.Send(context.Background(), asdu.New(asdu.CauseActivation, 1, asdu.Interrogation{Qualifier: asdu.QOIStation})); err != nil {
				t.Fatal(err)
			}
			<-got // the Handler holds the confirmation
			_ = sess.Load().Close()
			testutil.Eventually(t, tc.want.String(), func() bool { return c.Phase() == tc.want })
			if c.State() != iec104.StateStarted {
				t.Errorf("the state changed before the Handler returned: %v", c.State())
			}
		})
	}
}
