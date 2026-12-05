// SPDX-License-Identifier: MIT

package e2e_test

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/client"
	"github.com/otfabric/go-iec60870-5/iec104/internal/testutil"
	"github.com/otfabric/go-iec60870-5/iec104/server"
	"github.com/otfabric/go-iec60870-5/internal/lane"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
)

// securityMessages are the security entries these tests drive.
var securityMessages = []string{"request refused by the authorizer", "TLS certificate refused"}

// laneLogger is a Logger with debug entries on that can hold the first
// ordinary entry and the first security entry it is called with, and
// records what it was called with.
type laneLogger struct {
	holdOrdinary, holdSecurity bool
	ordEntered, secEntered     chan struct{}
	release                    chan struct{}
	ordOnce, secOnce           sync.Once
	ordinary                   atomic.Int64
	mu                         sync.Mutex
	security                   []string
}

func newLaneLogger(holdOrdinary, holdSecurity bool) *laneLogger {
	return &laneLogger{holdOrdinary: holdOrdinary, holdSecurity: holdSecurity,
		ordEntered: make(chan struct{}), secEntered: make(chan struct{}), release: make(chan struct{})}
}

func (l *laneLogger) DebugEnabled() bool { return true }

func (l *laneLogger) entry(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	for _, s := range securityMessages {
		if strings.Contains(msg, s) {
			l.mu.Lock()
			l.security = append(l.security, s)
			l.mu.Unlock()
			if l.holdSecurity {
				l.secOnce.Do(func() { close(l.secEntered); <-l.release })
			}
			return
		}
	}
	l.ordinary.Add(1)
	if l.holdOrdinary {
		l.ordOnce.Do(func() { close(l.ordEntered); <-l.release })
	}
}

func (l *laneLogger) Debugf(f string, a ...any) { l.entry(f, a...) }
func (l *laneLogger) Infof(f string, a ...any)  { l.entry(f, a...) }
func (l *laneLogger) Warnf(f string, a ...any)  { l.entry(f, a...) }
func (l *laneLogger) Errorf(f string, a ...any) { l.entry(f, a...) }

// got reports how many security entries containing s were written.
func (l *laneLogger) got(s string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, m := range l.security {
		if m == s {
			n++
		}
	}
	return n
}

func (l *laneLogger) open() {
	select {
	case <-l.release:
	default:
		close(l.release)
	}
}

// refusedIOA is the object the authorizer of these tests refuses.
const refusedIOA = 999

func refusing(_ context.Context, req server.Request) error {
	for _, o := range req.ASDU.Objects {
		if c, ok := o.(asdu.SingleCommand); ok && c.IOA == refusedIOA {
			return errors.New("not this object")
		}
	}
	return nil
}

var refusedCmd = asdu.New(asdu.CauseActivation, 1, asdu.SingleCommand{IOA: refusedIOA})

// sendN sends n copies of a, each a separate I-frame.
func sendN(t *testing.T, c *client.Client, a *asdu.ASDU, n int) {
	t.Helper()
	for range n {
		if err := c.Send(context.Background(), a); err != nil {
			t.Fatalf("Send: %v", err)
		}
	}
}

// OBS-R03 (a), (c): with the Logger held on an ordinary entry and more
// than lane.Length ordinary entries driven by a controlling station's
// traffic, an authorizer's refusal and a TLS certificate refusal still
// reach the Logger: ordinary entries are dropped and counted, security
// entries are not.
func TestSecurityEntriesPassAFloodOfOrdinaryOnes(t *testing.T) {
	leakcheck.Bubble(t, 60*time.Second, func(t *testing.T) {
		pki := testutil.NewPKI(t)
		now := time.Now()
		stationCert := pki.Issue(t, now.Add(-time.Hour), now.Add(time.Hour))
		clientCert := pki.Issue(t, now.Add(-time.Hour), now.Add(time.Hour))
		var refuseTLS atomic.Bool
		log := newLaneLogger(true, false)
		srv, err := server.New(server.HandlerFunc(func(s *server.Session, a *asdu.ASDU) { _ = s.Confirm(a) }),
			server.WithParams(testutil.Params()), server.WithLogger(log), server.WithAuthorizer(refusing),
			server.WithTLS(&tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{stationCert},
				ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pki.Pool}),
			server.WithTLSCertPolicy(iec104.TLSCertPolicy{Revalidate: func(context.Context, iec104.TLSCheck) error {
				if refuseTLS.Load() {
					return errors.New("not this certificate")
				}
				return nil
			}}))
		if err != nil {
			t.Fatal(err)
		}
		ln := newPipeListener()
		go func() { _ = srv.Serve(ln) }()
		defer func() { log.open(); _ = srv.Close(); _ = ln.Close() }()
		clientTLS := client.WithTLS(&tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pki.Pool, ServerName: "127.0.0.1",
			Certificates: []tls.Certificate{clientCert}})
		c := c11Client(t, ln, nil, clientTLS)
		defer func() { _ = c.Close() }()
		<-log.ordEntered

		// Every frame each way is an ordinary debug entry.
		sendN(t, c, drainCmd, lane.Length)
		testutil.Eventually(t, "ordinary entries dropped", func() bool { return srv.DroppedObservations() > 0 })

		sendN(t, c, refusedCmd, 1)
		testutil.Eventually(t, "the authorizer's refusal written", func() bool { return log.got(securityMessages[0]) == 1 })

		refuseTLS.Store(true)
		refused, err := client.New("station:2404", client.WithDialer(ln), client.WithParams(testutil.Params()), clientTLS)
		if err != nil {
			t.Fatal(err)
		}
		c11Connect(refused.Connect)
		_ = refused.Close()
		testutil.Eventually(t, "the TLS certificate refusal written", func() bool { return log.got(securityMessages[1]) >= 1 })

		if n := srv.DroppedSecurityLogEntries(); n != 0 {
			t.Errorf("DroppedSecurityLogEntries = %d, want 0", n)
		}
		select {
		case <-log.release:
			t.Fatal("the ordinary entry was released during the test")
		default:
		}
	})
}

// OBS-R03 (b): with the Logger held on a security entry and more than
// logx.SecurityLength refused requests, the security entries past the
// bound are dropped and counted, and ordinary entries are written on as
// before, none dropped.
func TestSecurityFloodLeavesOrdinaryEntries(t *testing.T) {
	leakcheck.Bubble(t, 60*time.Second, func(t *testing.T) {
		log := newLaneLogger(false, true)
		srv, err := server.New(server.HandlerFunc(func(s *server.Session, a *asdu.ASDU) { _ = s.Confirm(a) }),
			server.WithParams(testutil.Params()), server.WithLogger(log), server.WithAuthorizer(refusing))
		if err != nil {
			t.Fatal(err)
		}
		ln := newPipeListener()
		go func() { _ = srv.Serve(ln) }()
		defer func() { log.open(); _ = srv.Close(); _ = ln.Close() }()
		c := c11Client(t, ln, nil)
		defer func() { _ = c.Close() }()

		const refusals = 300 // more than logx.SecurityLength (256) behind the held one
		sendN(t, c, refusedCmd, refusals)
		<-log.secEntered
		before := log.ordinary.Load()
		sendN(t, c, drainCmd, 3)
		testutil.Eventually(t, "ordinary entries written while a security entry is held", func() bool {
			return log.ordinary.Load() >= before+6 // each command: frame received, frame sent at least
		})
		// Every refusal is decided after its frame arrives: wait for the
		// last, then the count past the bound is exact.
		const want = refusals - 1 - 256
		testutil.Eventually(t, "the security entries past the bound dropped", func() bool {
			return srv.DroppedSecurityLogEntries() >= want
		})
		synctest.Wait()
		if n := srv.DroppedSecurityLogEntries(); n != want {
			t.Errorf("DroppedSecurityLogEntries = %d, want %d", n, want)
		}
		if n := srv.DroppedObservations(); n != 0 {
			t.Errorf("DroppedObservations = %d, want 0", n)
		}
	})
}

// Close with both lanes of the Logger held returns at once: each held
// call is counted, in Abandoned until it returns and in AbandonedTotal.
func TestCloseWithBothLoggerLanesHeld(t *testing.T) {
	for _, how := range []string{"Close", "Shutdown"} {
		t.Run(how, func(t *testing.T) {
			leakcheck.Bubble(t, 30*time.Second, func(t *testing.T) {
				log := newLaneLogger(true, true)
				srv, err := server.New(server.HandlerFunc(func(s *server.Session, a *asdu.ASDU) { _ = s.Confirm(a) }),
					server.WithParams(testutil.Params()), server.WithLogger(log), server.WithAuthorizer(refusing))
				if err != nil {
					t.Fatal(err)
				}
				ln := newPipeListener()
				go func() { _ = srv.Serve(ln) }()
				c := c11Client(t, ln, nil)
				<-log.ordEntered
				sendN(t, c, refusedCmd, 1)
				<-log.secEntered
				start := time.Now()
				stop := srv.Close
				if how == "Shutdown" {
					stop = func() error { return srv.Shutdown(context.Background()) }
				}
				if err := stop(); err != nil || time.Since(start) != 0 {
					t.Errorf("%s with both lanes held = %v after %v, want nil at once", how, err, time.Since(start))
				}
				if n, total := srv.Abandoned(), srv.AbandonedTotal(); n != 2 || total != 2 {
					t.Errorf("after the close, both lanes held: Abandoned %d, AbandonedTotal %d; want 2 and 2", n, total)
				}
				log.open()
				lane.Settle()
				if n, total := srv.Abandoned(), srv.AbandonedTotal(); n != 0 || total != 2 {
					t.Errorf("after the release: Abandoned %d, AbandonedTotal %d; want 0 and 2", n, total)
				}
				_ = c.Close()
				_ = ln.Close()
			})
		})
	}
}
