// SPDX-License-Identifier: MIT

package server

import (
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/iec104/internal/testutil"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
	"github.com/otfabric/go-iec60870-5/sec"
)

// The share of one source among the calls of the security endpoint
// factory of a redundancy group: connections of one address that name
// AIMs nobody has associated take one call, and other stations are served.

// lineLogger sends the lines it logs at warn level to a channel.
type lineLogger struct{ lines chan string }

func (l lineLogger) Debugf(string, ...any) {}
func (l lineLogger) Infof(string, ...any)  {}
func (l lineLogger) Errorf(string, ...any) {}
func (l lineLogger) Warnf(format string, args ...any) {
	select {
	case l.lines <- fmt.Sprintf(format, args...):
	default:
	}
}

// factoryShareRig is a secured server on a sourceListener whose endpoint
// factory blocks until the end of the test, and reports the AIMs it is
// called for.
type factoryShareRig struct {
	srv     *Server
	ln      *sourceListener
	served  chan error
	entered chan uint16
	gate    chan struct{}
	log     lineLogger
	peers   []net.Conn
}

func newFactoryShareRig(t *testing.T) *factoryShareRig {
	t.Helper()
	srvID, err := sec.NewIdentity(sec.IdentityOptions{Subject: pkix.Name{CommonName: "station"}})
	if err != nil {
		t.Fatal(err)
	}
	cliID, err := sec.NewIdentity(sec.IdentityOptions{Subject: pkix.Name{CommonName: "scada"}})
	if err != nil {
		t.Fatal(err)
	}
	r := &factoryShareRig{ln: newSourceListener(), served: make(chan error, 1), entered: make(chan uint16, 64),
		gate: make(chan struct{}), log: lineLogger{lines: make(chan string, 1024)}}
	srv, err := New(nil, WithParams(testutil.Params()), WithLogger(r.log),
		WithSecurity(func(_ string, aim uint16) (*sec.Endpoint, error) {
			r.entered <- aim
			<-r.gate
			return sec.New(sec.Config{Role: sec.Controlled, AssociationID: 9, Identity: srvID, Trust: cliID.Pin(), CommonAddr: 1})
		}))
	if err != nil {
		t.Fatal(err)
	}
	r.srv = srv
	go func() { r.served <- srv.Serve(r.ln) }()
	return r
}

// name connects from remote, starts data transfer and sends a security
// message that names aim. It reports whether the factory was called for
// aim, or the message was discarded because too many calls run.
func (r *factoryShareRig) name(t *testing.T, remote string, aim uint16) bool {
	t.Helper()
	station, peer := net.Pipe()
	r.peers = append(r.peers, peer)
	r.ln.conns <- sourceConn{Conn: station, remote: tcpAddr(remote, 40000)}
	if _, err := peer.Write([]byte{0x68, 0x04, 0x07, 0x00, 0x00, 0x00}); err != nil {
		t.Fatal(err)
	}
	con := make([]byte, 6)
	if _, err := io.ReadFull(peer, con); err != nil || con[2] != 0x0B {
		t.Fatalf("STARTDT con: % X, %v", con, err)
	}
	go func() { _, _ = io.Copy(io.Discard, peer) }()
	raw := request(t, aim)
	frame := append([]byte{0x68, byte(4 + len(raw)), 0, 0, 0, 0}, raw...)
	if _, err := peer.Write(frame); err != nil {
		t.Fatal(err)
	}
	refused := fmt.Sprintf("aim=%d error=security endpoint factory: too many calls running", aim)
	deadline := time.After(10 * time.Second) // bounds a hang only
	for {
		select {
		case got := <-r.entered:
			if got != aim {
				t.Fatalf("the factory was called for AIM %d, want %d", got, aim)
			}
			return true
		case line := <-r.log.lines:
			if strings.Contains(line, "no association for the controlling station") && strings.Contains(line, refused) {
				return false
			}
		case <-deadline:
			t.Fatalf("AIM %d from %s: neither made nor refused", aim, remote)
			return false
		}
	}
}

func (r *factoryShareRig) close(t *testing.T) {
	t.Helper()
	close(r.gate)
	if err := r.srv.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-r.served; !errors.Is(err, ErrServerClosed) {
		t.Errorf("Serve: %v", err)
	}
	for _, p := range r.peers {
		_ = p.Close()
	}
}

// TestFactoryShareLeavesRoomForOtherStations: connections of one address
// that name 8 AIMs nobody has associated start one call of the factory,
// and a controlling station at another address is still made its
// association.
func TestFactoryShareLeavesRoomForOtherStations(t *testing.T) {
	check := leakcheck.Check(t)
	r := newFactoryShareRig(t)
	made := 0
	for i := range 8 {
		if r.name(t, "192.0.2.1", 200+uint16(i)) {
			made++
		}
	}
	if made != 1 {
		t.Errorf("one address started %d factory calls, want 1", made)
	}
	if !r.name(t, "198.51.100.7", 300) {
		t.Error("the station at another address was refused")
	}
	r.close(t)
	check()
}

// TestFactoryShareTakesEightSourcesToUseUpTheBudget: 8 addresses that
// each name 2 AIMs start one call each, and only then is the budget used
// up for a ninth.
func TestFactoryShareTakesEightSourcesToUseUpTheBudget(t *testing.T) {
	check := leakcheck.Check(t)
	r := newFactoryShareRig(t)
	for source := range 8 {
		ip := net.IPv4(192, 0, 2, byte(source+1)).String()
		made := 0
		for i := range 2 {
			if r.name(t, ip, uint16(200+10*source+i)) {
				made++
			}
		}
		if made != 1 {
			t.Errorf("address %s started %d factory calls, want 1", ip, made)
		}
	}
	if r.name(t, "198.51.100.7", 300) {
		t.Error("a ninth address started a call beyond the budget")
	}
	r.close(t)
	check()
}

// TestFactoryShareByIPv6Prefix: the addresses of one IPv6 /64 share one
// source's share; another /64 has its own.
func TestFactoryShareByIPv6Prefix(t *testing.T) {
	check := leakcheck.Check(t)
	r := newFactoryShareRig(t)
	for _, step := range []struct {
		remote string
		aim    uint16
		want   bool
	}{
		{"2001:db8:1:2::1", 200, true},
		{"2001:db8:1:2::2", 201, false}, // the same /64
		{"2001:db8:1:3::1", 202, true},  // another /64
	} {
		if got := r.name(t, step.remote, step.aim); got != step.want {
			t.Errorf("%s naming AIM %d: made %v, want %v", step.remote, step.aim, got, step.want)
		}
	}
	r.close(t)
	check()
}
