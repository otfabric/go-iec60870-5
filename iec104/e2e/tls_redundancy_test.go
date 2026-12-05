// SPDX-License-Identifier: MIT

package e2e_test

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/asdu"
	iec104 "github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/client"
	"github.com/otfabric/go-iec60870-5/iec104/internal/testutil"
	"github.com/otfabric/go-iec60870-5/iec104/server"
	"github.com/otfabric/go-iec60870-5/internal/lane"
	"github.com/otfabric/go-iec60870-5/sec"
)

// Which connection of a redundancy group may become its active one.
//
// Over TLS (the T-Profile, IEC 62351-3) only a connection on which the
// station's tls.Config verified a client certificate, in declared groups
// and in the default group alike. A connection without one still gets its
// STARTDT con, takes nothing over and receives no queued event. This is the
// library's rule: IEC TS 60870-5-7:2025 7.3.2 makes each TLS connection of a
// redundancy group independent and does not set it.
//
// Under the A-Profile of IEC 62351-5 a declared group switches on STARTDT
// without a new authentication on that connection; the group's association
// is kept, and nothing goes out before the connection is bound. With both
// profiles, both apply.

// tlsSetup returns the station's tls.Config with client authentication
// auth, and the configurations of a client that has a certificate of the
// station's authority and of one that has none.
func tlsSetup(t *testing.T, auth tls.ClientAuthType) (srv, withCert, without *tls.Config) {
	t.Helper()
	pki := testutil.NewPKI(t)
	now := time.Now()
	stationCert := pki.Issue(t, now.Add(-time.Hour), now.Add(time.Hour))
	clientCert := pki.Issue(t, now.Add(-time.Hour), now.Add(time.Hour))
	srv = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{stationCert},
		ClientAuth: auth, ClientCAs: pki.Pool}
	without = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pki.Pool}
	withCert = without.Clone()
	withCert.Certificates = []tls.Certificate{clientCert}
	return srv, withCert, without
}

// startBareTLS is startBare over TLS with cfg: STARTDT act and nothing else.
func startBareTLS(t *testing.T, addr string, cfg *tls.Config) *bareStation {
	t.Helper()
	c, err := tls.Dial("tcp", addr, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return startBareOn(t, c)
}

// newGroupRig is newQueueRigTLS with one declared redundancy group, in
// the sense of clause 10 of IEC 60870-5-104 edition 2, or with the default
// group when declare is false.
func newGroupRig(t *testing.T, cfg *tls.Config, secure, declare bool, opts ...server.Option) *queueRig {
	t.Helper()
	if !declare {
		return newQueueRigTLS(t, cfg, secure, opts...)
	}
	r := newQueueRigTLS(t, cfg, secure, append(opts, server.WithRedundancyGroups(server.RedundancyGroup{Name: "scada"}))...)
	r.group = "scada"
	return r
}

// settle lets what the station would send arrive: a station that sends
// nothing is shown by the absence of frames after it.
func settle() { time.Sleep(200 * time.Millisecond) }

// keepsTheActive checks that a started connection without a verified
// client certificate took nothing from the active connection a, whose
// recorder got had received `before` events: a is not closed and receives
// the next events, the other connection none.
func keepsTheActive(t *testing.T, r *queueRig, a *client.Client, got *recorder, before int, other *bareStation) {
	t.Helper()
	r.send(t, 3)
	testutil.Eventually(t, "the events on the active connection", func() bool { return spontaneous(got) == before+3 })
	testutil.Eventually(t, "the events acknowledged", func() bool { return r.srv.Pending(r.group) == 0 })
	if s := a.State(); s != iec104.StateStarted {
		t.Errorf("the active connection is %v, want it started", s)
	}
	if n := other.iCount.Load(); n != 0 {
		t.Errorf("the connection without a verified client certificate received %d I frames", n)
	}
}

// T1: with RequireAndVerifyClientCert, a verified client's STARTDT takes a
// declared group over and gets the queue.
func TestTLSVerifiedClientTakesOverDeclaredGroup(t *testing.T) {
	srvTLS, withCert, _ := tlsSetup(t, tls.RequireAndVerifyClientCert)
	r := newGroupRig(t, srvTLS, false, true)
	got := &recorder{}
	a := r.l.dial(t, client.WithTLS(withCert), client.WithHandler(got))
	r.send(t, 1)
	testutil.Eventually(t, "the first event", func() bool { return spontaneous(got) == 1 })
	testutil.Eventually(t, "the first event acknowledged", func() bool { return r.srv.Pending(r.group) == 0 })

	bare := startBareTLS(t, r.l.st.Loopback(), withCert)
	testutil.Eventually(t, "the active connection closed", func() bool { return a.State() == iec104.StateDisconnected })
	r.send(t, 3)
	testutil.Eventually(t, "the events on the connection that took over", func() bool { return bare.iCount.Load() == 3 })
	testutil.Eventually(t, "the events acknowledged", func() bool { return r.srv.Pending(r.group) == 0 })
	if n := spontaneous(got); n != 1 {
		t.Errorf("the closed connection received %d more events", n-1)
	}
}

// T2: with VerifyClientCertIfGiven, a client that sends no certificate gets
// its STARTDT con (startBareTLS checks it) and takes nothing over: the
// active connection stays started and keeps the events.
func TestTLSClientWithoutCertificateDoesNotTakeOver(t *testing.T) {
	srvTLS, withCert, without := tlsSetup(t, tls.VerifyClientCertIfGiven)
	r := newGroupRig(t, srvTLS, false, true)
	got := &recorder{}
	a := r.l.dial(t, client.WithTLS(withCert), client.WithHandler(got))
	r.send(t, 1)
	testutil.Eventually(t, "the first event", func() bool { return spontaneous(got) == 1 })
	testutil.Eventually(t, "the first event acknowledged", func() bool { return r.srv.Pending(r.group) == 0 })

	bare := startBareTLS(t, r.l.st.Loopback(), without)
	keepsTheActive(t, r, a, got, 1, bare)
}

// verifyFirstOnly makes cfg verify the client certificate of the first
// connection only: the connections after it negotiate with cfg as it is.
// It gives a station whose ClientAuth is NoClientCert an active connection
// to take over from.
func verifyFirstOnly(cfg *tls.Config) {
	verifying := cfg.Clone()
	verifying.ClientAuth = tls.RequireAndVerifyClientCert
	var first atomic.Bool
	cfg.GetConfigForClient = func(*tls.ClientHelloInfo) (*tls.Config, error) {
		if first.CompareAndSwap(false, true) {
			return verifying, nil
		}
		return nil, nil
	}
}

// T3: with NoClientCert the station asks for no certificate, so a client
// that has one presents none: as T2, in a declared group and in the
// default group. Without any verified connection no connection becomes
// active, and the events wait.
func TestTLSNoClientCertDoesNotTakeOver(t *testing.T) {
	for _, group := range []string{"declared", "default"} {
		declare := group == "declared"
		t.Run(group, func(t *testing.T) {
			srvTLS, withCert, _ := tlsSetup(t, tls.NoClientCert)
			verifyFirstOnly(srvTLS)
			r := newGroupRig(t, srvTLS, false, declare)
			got := &recorder{}
			a := r.l.dial(t, client.WithTLS(withCert), client.WithHandler(got))
			r.send(t, 1)
			testutil.Eventually(t, "the first event", func() bool { return spontaneous(got) == 1 })
			testutil.Eventually(t, "the first event acknowledged", func() bool { return r.srv.Pending(r.group) == 0 })

			bare := startBareTLS(t, r.l.st.Loopback(), withCert)
			keepsTheActive(t, r, a, got, 1, bare)
		})
		t.Run(group+"/none verified", func(t *testing.T) {
			srvTLS, withCert, _ := tlsSetup(t, tls.NoClientCert)
			r := newGroupRig(t, srvTLS, false, declare)
			got := &recorder{}
			a := r.l.dial(t, client.WithTLS(withCert), client.WithHandler(got))
			bare := startBareTLS(t, r.l.st.Loopback(), withCert)
			r.send(t, 2)
			settle()
			if n := r.srv.Pending(r.group); n != 2 {
				t.Errorf("%d events pending, want the 2 held for a verified connection", n)
			}
			if n := spontaneous(got); n != 0 {
				t.Errorf("the first connection received %d events", n)
			}
			if n := bare.iCount.Load(); n != 0 {
				t.Errorf("the second connection received %d I frames", n)
			}
			if s := a.State(); s != iec104.StateStarted {
				t.Errorf("the first connection is %v, want it started", s)
			}
		})
	}
}

// errorLog records the errors of the entries a station logs.
type errorLog struct {
	mu   sync.Mutex
	errs []error
}

func (l *errorLog) Enabled(context.Context, slog.Level) bool { return true }
func (l *errorLog) WithAttrs([]slog.Attr) slog.Handler       { return l }
func (l *errorLog) WithGroup(string) slog.Handler            { return l }
func (l *errorLog) Handle(_ context.Context, r slog.Record) error {
	r.Attrs(func(a slog.Attr) bool {
		if err, ok := a.Value.Any().(error); ok {
			l.mu.Lock()
			l.errs = append(l.errs, err)
			l.mu.Unlock()
		}
		return true
	})
	return nil
}

func (l *errorLog) has(target error) bool {
	lane.Settle() // the Logger and Metrics run on lanes
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, err := range l.errs {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

// interrogate sends an unprotected interrogation command as the I frame
// N(S) = 0, N(R) = 0: the bare station has received no I frame.
func (b *bareStation) interrogate(t *testing.T, ca asdu.CommonAddr) {
	t.Helper()
	raw, err := asdu.New(asdu.CauseActivation, ca, asdu.Interrogation{Qualifier: asdu.QOIStation}).Encode(asdu.IEC104)
	if err != nil {
		t.Fatal(err)
	}
	frame := append([]byte{0x68, byte(4 + len(raw)), 0x00, 0x00, 0x00, 0x00}, raw...)
	if _, err := b.c.Write(frame); err != nil {
		t.Fatal(err)
	}
}

// association returns the association of the session that is started.
func (r *queueRig) association(t *testing.T) *sec.Endpoint {
	t.Helper()
	for _, s := range r.srv.Sessions() {
		if s.Started() && s.Security() != nil {
			return s.Security()
		}
	}
	t.Fatal("no started session is bound to an association")
	return nil
}

// A1: under the A-Profile alone, a declared group switches on an unbound
// STARTDT, which gets no I frame, and an ordinary ASDU from that connection
// is refused as unprotected. The group's association is kept: when the
// controlling station's connection takes over again it is bound to it with
// no new Station Association (Update Key Change), and gets the pending
// events.
func TestSecureDeclaredGroupKeepsTheAssociation(t *testing.T) {
	log := &errorLog{}
	r := newGroupRig(t, nil, true, true, server.WithLogger(iec60870.NewSlogLogger(log)))
	ctl := r.l.secure(t) // one controlling station, one endpoint
	r.l.secure = nil
	got := &recorder{}
	a := r.l.dial(t, ctl, client.WithHandler(got))
	r.send(t, 1)
	testutil.Eventually(t, "the first event", func() bool { return spontaneous(got) == 1 })
	testutil.Eventually(t, "the first event acknowledged", func() bool { return r.srv.Pending(r.group) == 0 })
	assoc := r.association(t)
	associations := assoc.Statistics()[sec.StatSuccessfulAssociations]
	if associations == 0 {
		t.Fatal("no Station Association counted")
	}

	bare := startBare(t, r.l.st.Loopback())
	testutil.Eventually(t, "the active connection closed", func() bool { return a.State() == iec104.StateDisconnected })
	_ = a.Close()
	r.send(t, 2)
	bare.interrogate(t, r.l.ca)
	testutil.Eventually(t, "the unprotected ASDU refused", func() bool { return log.has(sec.ErrUnsecured) })
	settle()
	if n := bare.iCount.Load(); n != 0 {
		t.Errorf("the unbound connection received %d I frames", n)
	}
	if n := r.srv.Pending(r.group); n != 2 {
		t.Errorf("%d events pending, want 2", n)
	}

	again := &recorder{}
	r.l.dial(t, ctl, client.WithHandler(again))
	testutil.Eventually(t, "the pending events on the bound connection", func() bool { return spontaneous(again) == 2 })
	testutil.Eventually(t, "the events acknowledged", func() bool { return r.srv.Pending(r.group) == 0 })
	if now := r.association(t); now != assoc {
		t.Error("the connection is bound to another association")
	}
	if n := assoc.Statistics()[sec.StatSuccessfulAssociations]; n != associations {
		t.Errorf("%d Station Associations, want %d: the association was made again", n, associations)
	}
}

// B1: with both profiles, a connection becomes active only with a verified
// client certificate, and gets data only once it is bound.
func TestTLSAndSecurityBothApply(t *testing.T) {
	// A connection without a verified certificate takes nothing over.
	t.Run("declared, unverified", func(t *testing.T) {
		srvTLS, withCert, without := tlsSetup(t, tls.VerifyClientCertIfGiven)
		r := newGroupRig(t, srvTLS, true, true)
		got := &recorder{}
		a := r.l.dial(t, client.WithTLS(withCert), client.WithHandler(got))
		r.send(t, 1)
		testutil.Eventually(t, "the first event", func() bool { return spontaneous(got) == 1 })
		testutil.Eventually(t, "the first event acknowledged", func() bool { return r.srv.Pending(r.group) == 0 })

		bare := startBareTLS(t, r.l.st.Loopback(), without)
		keepsTheActive(t, r, a, got, 1, bare)
	})
	// A verified connection that is not bound takes a declared group over
	// and gets nothing; the events wait for a bound connection.
	t.Run("declared, verified and not bound", func(t *testing.T) {
		srvTLS, withCert, _ := tlsSetup(t, tls.VerifyClientCertIfGiven)
		r := newGroupRig(t, srvTLS, true, true)
		got := &recorder{}
		a := r.l.dial(t, client.WithTLS(withCert), client.WithHandler(got))
		r.send(t, 1)
		testutil.Eventually(t, "the first event", func() bool { return spontaneous(got) == 1 })
		testutil.Eventually(t, "the first event acknowledged", func() bool { return r.srv.Pending(r.group) == 0 })

		bare := startBareTLS(t, r.l.st.Loopback(), withCert)
		testutil.Eventually(t, "the active connection closed", func() bool { return a.State() == iec104.StateDisconnected })
		r.send(t, 2)
		settle()
		if n := bare.iCount.Load(); n != 0 {
			t.Errorf("the connection that is not bound received %d I frames", n)
		}
		if n := r.srv.Pending(r.group); n != 2 {
			t.Errorf("%d events pending, want 2", n)
		}
		again := &recorder{}
		r.l.dial(t, client.WithTLS(withCert), client.WithHandler(again))
		testutil.Eventually(t, "the pending events on the bound connection", func() bool { return spontaneous(again) == 2 })
		testutil.Eventually(t, "the events acknowledged", func() bool { return r.srv.Pending(r.group) == 0 })
	})
	// In the default group a bound connection without a verified
	// certificate does not take the queue.
	t.Run("default, bound and unverified", func(t *testing.T) {
		srvTLS, withCert, without := tlsSetup(t, tls.VerifyClientCertIfGiven)
		r := newGroupRig(t, srvTLS, true, false)
		got, other := &recorder{}, &recorder{}
		r.l.dial(t, client.WithTLS(withCert), client.WithHandler(got))
		r.send(t, 1)
		testutil.Eventually(t, "the first event", func() bool { return spontaneous(got) == 1 })
		testutil.Eventually(t, "the first event acknowledged", func() bool { return r.srv.Pending(r.group) == 0 })

		r.l.dial(t, client.WithTLS(without), client.WithHandler(other))
		testutil.Eventually(t, "the second station bound", func() bool { return r.bound() == 2 })
		r.send(t, 3)
		testutil.Eventually(t, "the events on the verified connection", func() bool { return spontaneous(got) == 4 })
		testutil.Eventually(t, "the events acknowledged", func() bool { return r.srv.Pending(r.group) == 0 })
		if n := spontaneous(other); n != 0 {
			t.Errorf("the connection without a verified client certificate received %d events", n)
		}
	})
}
