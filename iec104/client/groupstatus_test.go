// SPDX-License-Identifier: MIT

package client_test

import (
	"context"
	"crypto/tls"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec104/client"
	"github.com/otfabric/go-iec60870-5/iec104/internal/testutil"
	"github.com/otfabric/go-iec60870-5/iec104/server"
)

// confirmingServer serves plain connections on its own listener and
// confirms every request; the test closes it to take the path away.
func confirmingServer(t *testing.T) (*server.Server, string) {
	t.Helper()
	srv, err := server.New(server.HandlerFunc(func(s *server.Session, req *asdu.ASDU) { _ = s.Confirm(req) }),
		server.WithParams(testutil.Params()))
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return srv, ln.Addr().String()
}

// silentStation accepts connections and never answers: STARTDT is not
// confirmed.
func silentStation(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	var conns []net.Conn
	wg.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, conn)
			mu.Unlock()
			wg.Go(func() {
				buf := make([]byte, 64)
				for {
					if _, err := conn.Read(buf); err != nil {
						return
					}
				}
			})
		}
	})
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
		wg.Wait()
	})
	return ln.Addr().String()
}

// closedAddr is an address nothing listens on.
func closedAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

var fastReconnect = client.WithReconnect(client.Reconnect{MinDelay: 20 * time.Millisecond, MaxDelay: 40 * time.Millisecond})

// The status of a group: stopped before Connect and after Close, a usable
// connection with a standby beside it, and the takeover when the active
// path is lost and the standby is being started. The switch handler is
// told nil at once when no standby could take over, and may read the
// status, which then says the group is still recovering.
func TestGroupStatusTakeover(t *testing.T) {
	srvA, a := confirmingServer(t)
	b := silentStation(t)
	recovery := make(chan client.Recovery, 4)
	var g *client.Group
	g, err := client.NewGroup([]string{a, b}, client.WithParams(testutil.Params()), fastReconnect,
		client.WithSwitchHandler(func(active *client.Client) {
			if active == nil {
				recovery <- g.Status().Recovery
			}
		}))
	if err != nil {
		t.Fatal(err)
	}
	if st := g.Status(); st.Recovery != client.RecoveryStopped || st.Active != nil || len(st.Paths) != 2 {
		t.Errorf("before Connect: %+v", st)
	}
	if err := g.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	st := g.Status()
	if st.Recovery != client.RecoveryNotNeeded || st.Active == nil || st.Active.Addr() != a ||
		!st.Paths[0].Started || st.Paths[0].Phase != client.PhaseEstablished || st.Paths[0].Client != st.Active {
		t.Errorf("connected: %+v", st)
	}
	// The silent station is established, a standby that has not been asked.
	testutil.Eventually(t, "the standby", func() bool {
		p := g.Status().Paths[1]
		return p.Phase == client.PhaseEstablished && !p.Started
	})

	_ = srvA.Close()
	testutil.Eventually(t, "the takeover", func() bool { return g.Status().Recovery == client.RecoveryTakeover })
	select {
	case r := <-recovery:
		if r == client.RecoveryNotNeeded || r == client.RecoveryStopped {
			t.Errorf("switch handler saw %v", r)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the switch handler was not told nil")
	}
	_ = g.Close()
	if st := g.Status(); st.Recovery != client.RecoveryStopped {
		t.Errorf("closed: %v", st.Recovery)
	}
}

// Waiting: no path can be reached, and no attempt is under way between the
// backoff delays.
func TestGroupStatusWaiting(t *testing.T) {
	g, err := client.NewGroup([]string{closedAddr(t)}, client.WithParams(testutil.Params()), fastReconnect)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = g.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := g.Connect(ctx); err == nil {
		t.Fatal("connected")
	}
	testutil.Eventually(t, "waiting", func() bool {
		st := g.Status()
		return st.Recovery == client.RecoveryWaiting && st.Paths[0].Phase == client.PhaseWaiting
	})
}

// Connecting and authenticating: a path that is being dialed, and one in
// its TLS handshake, are recovery in progress, and the handshake the
// nearer of the two.
func TestGroupStatusConnectingAuthenticating(t *testing.T) {
	pki := testutil.NewPKI(t)
	now := time.Now()
	cert := pki.Issue(t, now.Add(-time.Hour), now.Add(time.Hour))
	hold := make(chan struct{})
	tlsSt := newTLSStation(t, &tls.Config{MinVersion: tls.VersionTLS12,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { <-hold; return &cert, nil }})
	defer close(hold)
	release := make(chan struct{})
	defer close(release)
	g, err := client.NewGroup([]string{tlsSt.addr}, client.WithParams(testutil.Params()), fastReconnect,
		client.WithTLS(trusting(pki)),
		client.WithDialer(dialFn(func(ctx context.Context, network, addr string) (net.Conn, error) {
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		})))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = g.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_ = g.Connect(ctx) // starts the group
	testutil.Eventually(t, "connecting", func() bool {
		st := g.Status()
		return st.Recovery == client.RecoveryConnecting && st.Paths[0].Phase == client.PhaseDialing
	})
	release <- struct{}{}
	testutil.Eventually(t, "authenticating", func() bool {
		st := g.Status()
		return st.Recovery == client.RecoveryAuthenticating && st.Paths[0].Phase == client.PhaseHandshaking
	})
}

func TestRecoveryString(t *testing.T) {
	for r, want := range map[client.Recovery]string{client.RecoveryNotNeeded: "not needed", client.RecoveryTakeover: "takeover",
		client.RecoveryAuthenticating: "authenticating", client.RecoveryConnecting: "connecting",
		client.RecoveryWaiting: "waiting", client.RecoveryStopped: "stopped", client.Recovery(99): "unknown"} {
		if r.String() != want {
			t.Errorf("%d: %q", r, r.String())
		}
	}
}

// Revalidate of a group's connection may close the group: Close returns
// at once from there, and the group closes.
func TestGroupClosedFromRevalidate(t *testing.T) {
	pki := testutil.NewPKI(t)
	now := time.Now()
	st := newCertStation(t, pki.Issue(t, now.Add(-time.Hour), now.Add(time.Hour)))
	var g *client.Group
	ready := make(chan struct{})
	returned := make(chan struct{})
	var once sync.Once
	g, err := client.NewGroup([]string{st.addr}, client.WithParams(testutil.Params()), client.WithTLS(trusting(pki)),
		client.WithTLSCertPolicy(iec104TLSPolicyEvery(5*time.Millisecond, func() {
			<-ready
			once.Do(func() {
				_ = g.Close()
				close(returned)
			})
		})))
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	close(ready)
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("Group.Close from Revalidate did not return")
	}
	_ = g.Close()
}
