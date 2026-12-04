// SPDX-License-Identifier: MIT

package server

import (
	"errors"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
)

// Row C5 of the callback matrix (TESTING.md) for the share of one source
// among the connections without a session (WithMaxPendingPerAddress).

// TestC5PendingShareBySource: IPv4 addresses are sources of their own, an
// IPv4 address mapped into IPv6 is the same source, and the addresses of
// one IPv6 /64 share one budget; a source at its share is closed at accept
// and reported as RejectAddressLimit, while other sources are admitted.
func TestC5PendingShareBySource(t *testing.T) {
	check := leakcheck.Check(t)
	r := newSourceRig(t, WithMaxPendingConnections(16), WithMaxPendingPerAddress(2))
	for _, step := range []struct {
		remote string
		want   bool
	}{
		{"192.0.2.1", true},
		{"::ffff:192.0.2.1", true}, // the same IPv4 address
		{"192.0.2.1", false},
		{"192.0.2.2", true}, // IPv4: the exact address
		{"2001:db8:1:2::1", true},
		{"2001:db8:1:2:ffff:ffff:ffff:fffe", true}, // the same /64
		{"2001:db8:1:2::3", false},
		{"fe80::1%eth0", true},
		{"2001:db8:1:3::1", true}, // another /64
	} {
		if got := r.offer(t, tcpAddr(step.remote, 40000)); got != step.want {
			t.Fatalf("%s: admitted %v, want %v", step.remote, got, step.want)
		}
	}
	ev := recvEvent(t, r.events)
	if ev.Kind != ConnectionRejected || ev.Reason != RejectAddressLimit || !errors.Is(ev.Err, errAddressLimit) ||
		ev.Remote != nil || ev.SessionID != 0 {
		t.Fatalf("event %+v, want RejectAddressLimit without a remote address", ev)
	}
	r.close(t)
	check()
}

// TestC5PendingShareReleased: a connection leaves its source's share when
// its session exists, and the source is admitted again; addresses that
// are not IP addresses have no share and count against the bound only.
func TestC5PendingShareReleased(t *testing.T) {
	check := leakcheck.Check(t)
	r := newSourceRig(t, WithMaxPendingConnections(4), WithMaxPendingPerAddress(1))
	a := tcpAddr("192.0.2.1", 40000)
	if !r.offer(t, a) {
		t.Fatal("the first connection was closed")
	}
	if r.offer(t, a) {
		t.Fatal("a second connection beyond the share was admitted")
	}
	r.gate <- struct{}{} // the first connection's filter allows: its session starts
	waitFor(t, func() bool {
		r.srv.mu.Lock()
		defer r.srv.mu.Unlock()
		return len(r.srv.sessions) == 1 && len(r.srv.pendingBy) == 0
	})
	if !r.offer(t, a) {
		t.Fatal("the source was not admitted after its connection got its session")
	}
	pipe := &net.UnixAddr{Name: "station", Net: "unix"}
	for i := range 4 {
		if want := i < 3; r.offer(t, pipe) != want {
			t.Fatalf("connection %d without a source: admitted %v, want %v (bound 4)", i, !want, want)
		}
	}
	ev := recvEvent(t, r.events)
	for ev.Kind != ConnectionRejected || ev.Reason == RejectAddressLimit {
		ev = recvEvent(t, r.events)
	}
	if ev.Reason != RejectAdmissionLimit {
		t.Fatalf("event %+v, want RejectAdmissionLimit", ev)
	}
	r.close(t)
	check()
	r.srv.mu.Lock()
	defer r.srv.mu.Unlock()
	if len(r.srv.admitting) != 0 || len(r.srv.pendingBy) != 0 {
		t.Fatalf("still counted: %v, %v", r.srv.admitting, r.srv.pendingBy)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
	}
}

// TestPendingShareOption: a negative share is refused; zero takes one
// eighth of the smaller bound, at least one.
func TestPendingShareOption(t *testing.T) {
	if _, err := New(nil, WithMaxPendingPerAddress(-1)); err == nil {
		t.Fatal("a negative share was accepted")
	}
	for _, tc := range []struct {
		opts []Option
		want int
	}{
		{nil, 8},
		{[]Option{WithMaxPendingConnections(6)}, 1},
		{[]Option{WithMaxPendingConnections(1)}, 1},
		{[]Option{WithMaxPendingConnections(200)}, 25},
		{[]Option{WithMaxSessions(16)}, 2},
		{[]Option{WithMaxSessions(100)}, 8},
		{[]Option{WithMaxPendingPerAddress(20)}, 20},
	} {
		srv, err := New(nil, tc.opts...)
		if err != nil {
			t.Fatal(err)
		}
		if srv.opts.maxPerAddr != tc.want {
			t.Errorf("share %d, want %d", srv.opts.maxPerAddr, tc.want)
		}
	}
	if RejectAddressLimit.String() != "address admission limit" {
		t.Fatalf("String %q", RejectAddressLimit.String())
	}
}

// TestSourceOf: the sources of remote addresses.
func TestSourceOf(t *testing.T) {
	for _, tc := range []struct {
		addr net.Addr
		want string // empty: no source
	}{
		{nil, ""},
		{(*net.TCPAddr)(nil), ""},
		{&net.TCPAddr{Port: 1}, ""},
		{tcpAddr("192.0.2.1", 1), "192.0.2.1/32"},
		{tcpAddr("::ffff:192.0.2.1", 1), "192.0.2.1/32"},
		{tcpAddr("2001:db8:1:2:3:4:5:6", 1), "2001:db8:1:2::/64"},
		{&net.TCPAddr{IP: net.ParseIP("fe80::1"), Port: 1, Zone: "eth0"}, "fe80::/64"},
		{&net.UDPAddr{IP: net.ParseIP("2001:db8::9"), Port: 1}, "2001:db8::/64"},
		{&net.UnixAddr{Name: "/run/station", Net: "unix"}, ""},
	} {
		src, ok := sourceOf(tc.addr)
		if got := map[bool]string{true: src.String()}[ok]; got != tc.want {
			t.Errorf("sourceOf(%v) = %q, want %q", tc.addr, got, tc.want)
		}
		if ok && src != src.Masked() {
			t.Errorf("sourceOf(%v) = %v, not masked", tc.addr, src)
		}
	}
	_ = netip.Prefix{}
}

// TestAdmitAfterClose: a connection accepted while Close runs is closed
// at once, counted neither as pending nor as refused, and its source keeps
// no share.
func TestAdmitAfterClose(t *testing.T) {
	s, err := New(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	a, b := net.Pipe()
	defer func() { _ = b.Close() }()
	conn := sourceConn{Conn: a, remote: tcpAddr("192.0.2.1", 40000)}
	if s.admit(conn) {
		t.Fatal("a connection was admitted after Close")
	}
	if _, err := a.Write([]byte{0}); !errors.Is(err, io.ErrClosedPipe) {
		t.Errorf("write on the connection after admit: %v, want it closed", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.admitting) != 0 || len(s.pendingBy) != 0 || s.refusedPending+s.refusedAddress+s.refusedSessions != 0 || s.reporting {
		t.Errorf("after Close: admitting %d, by source %d, refused %d/%d/%d, reporting %v",
			len(s.admitting), len(s.pendingBy), s.refusedPending, s.refusedAddress, s.refusedSessions, s.reporting)
	}
}
