// SPDX-License-Identifier: MIT

package server

import (
	"errors"
	"net"
	"testing"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/iec104/internal/testutil"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
)

// sourceListener hands out the station's ends of net.Pipe connections
// with the remote addresses a test chooses, so that a test can connect
// from any address.
type sourceListener struct {
	conns  chan net.Conn
	closed chan struct{}
}

func newSourceListener() *sourceListener {
	return &sourceListener{conns: make(chan net.Conn), closed: make(chan struct{})}
}

func (l *sourceListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *sourceListener) Close() error {
	select {
	case <-l.closed:
	default:
		close(l.closed)
	}
	return nil
}

func (l *sourceListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 2404} }

// sourceConn is the station's end of a net.Pipe with a chosen remote
// address.
type sourceConn struct {
	net.Conn
	remote net.Addr
}

func (c sourceConn) RemoteAddr() net.Addr { return c.remote }
func (sourceConn) LocalAddr() net.Addr    { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 2404} }

// sourceRig is a server on a sourceListener whose accept filter reports
// the remote address and blocks on gate.
type sourceRig struct {
	srv     *Server
	ln      *sourceListener
	served  chan error
	entered chan net.Addr
	gate    chan struct{}
	events  chan ConnectionEvent
	peers   []net.Conn
}

func newSourceRig(t *testing.T, opts ...Option) *sourceRig {
	t.Helper()
	r := &sourceRig{ln: newSourceListener(), served: make(chan error, 1), entered: make(chan net.Addr, 64),
		gate: make(chan struct{}), events: make(chan ConnectionEvent, 64)}
	opts = append([]Option{WithParams(testutil.Params()), WithLogger(iec60870.NopLogger()),
		WithAccept(func(remote net.Addr) bool {
			r.entered <- remote
			<-r.gate
			return true
		}),
		WithObserver(Observer{Connection: func(ev ConnectionEvent) {
			select {
			case r.events <- ev:
			default: // a test reads the events it needs
			}
		}}),
	}, opts...)
	srv, err := New(nil, opts...)
	if err != nil {
		t.Fatal(err)
	}
	r.srv = srv
	go func() { r.served <- srv.Serve(r.ln) }()
	return r
}

// offer connects from remote and reports whether the server admitted the
// connection (its accept filter ran for it) or closed it at once.
func (r *sourceRig) offer(t *testing.T, remote net.Addr) bool {
	t.Helper()
	station, peer := net.Pipe()
	r.peers = append(r.peers, peer)
	closed := make(chan struct{})
	go func() {
		_, _ = peer.Read(make([]byte, 1))
		close(closed)
	}()
	r.ln.conns <- sourceConn{Conn: station, remote: remote}
	select {
	case got := <-r.entered:
		if got.String() != remote.String() {
			t.Fatalf("the filter ran for %v, want %v", got, remote)
		}
		return true
	case <-closed:
		return false
	case <-time.After(10 * time.Second):
		t.Fatalf("%v: neither admitted nor closed", remote)
		return false
	}
}

// close ends the server, lets the filters return and waits for every
// goroutine.
func (r *sourceRig) close(t *testing.T) {
	t.Helper()
	if err := r.srv.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-r.served; !errors.Is(err, ErrServerClosed) {
		t.Errorf("Serve: %v", err)
	}
	close(r.gate)
	for _, p := range r.peers {
		_ = p.Close()
	}
}

func tcpAddr(ip string, port int) net.Addr { return &net.TCPAddr{IP: net.ParseIP(ip), Port: port} }

// TestPendingShareLeavesRoomForOtherAddresses: one address that keeps
// connecting while its connections wait in a slow accept filter takes no
// more than its share of the connections without a session; a controlling
// station at another address is still admitted.
func TestPendingShareLeavesRoomForOtherAddresses(t *testing.T) {
	check := leakcheck.Check(t)
	r := newSourceRig(t, WithMaxPendingConnections(4))
	admitted := 0
	for port := range 6 {
		if r.offer(t, tcpAddr("192.0.2.1", 40000+port)) {
			admitted++
		}
	}
	if admitted >= 4 {
		t.Errorf("one address holds %d of the 4 connections without a session", admitted)
	}
	if !r.offer(t, tcpAddr("198.51.100.7", 40000)) {
		t.Error("a controlling station at another address was closed at accept")
	}
	r.close(t)
	check()
}

// TestPendingShareCapsOneSource: with the default bounds, one address
// holds at most 8 of the 64 connections without a session.
func TestPendingShareCapsOneSource(t *testing.T) {
	check := leakcheck.Check(t)
	r := newSourceRig(t)
	admitted := 0
	for port := range 9 {
		if r.offer(t, tcpAddr("192.0.2.1", 40000+port)) {
			admitted++
		}
	}
	if admitted != 8 {
		t.Errorf("one address holds %d connections without a session, want 8", admitted)
	}
	r.close(t)
	check()
}

// TestPendingShareTakesEightSourcesToFillTheBound: with the default
// bounds, each of 8 addresses that keep connecting holds 8 of the 64
// connections without a session, and only then is the bound reached.
func TestPendingShareTakesEightSourcesToFillTheBound(t *testing.T) {
	check := leakcheck.Check(t)
	r := newSourceRig(t)
	for source := range 8 {
		ip := net.IPv4(192, 0, 2, byte(source+1)).String()
		admitted := 0
		for port := range 9 {
			if r.offer(t, tcpAddr(ip, 40000+port)) {
				admitted++
			}
		}
		if admitted != 8 {
			t.Errorf("address %s holds %d connections without a session, want 8", ip, admitted)
		}
	}
	if r.offer(t, tcpAddr("198.51.100.7", 40000)) {
		t.Error("a ninth address was admitted beyond the bound")
	}
	r.close(t)
	check()
}
