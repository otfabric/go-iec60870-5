// SPDX-License-Identifier: MIT

package e2e_test

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	iec104 "github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/client"
	"github.com/otfabric/go-iec60870-5/iec104/internal/station"
	"github.com/otfabric/go-iec60870-5/iec104/internal/testutil"
	"github.com/otfabric/go-iec60870-5/iec104/server"
	"github.com/otfabric/go-iec60870-5/sec"
)

// Which connection the event queue of Server.Enqueue goes to when a
// connection that sent only STARTDT, and no security message, is present.

// bareStation is a connection that sends STARTDT act and nothing else; it
// acknowledges the I frames it receives, counted, and answers TESTFR.
type bareStation struct {
	c      net.Conn
	iCount atomic.Int32
}

func startBare(t *testing.T, addr string) *bareStation {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	return startBareOn(t, c)
}

// startBareOn is startBare on an established connection, TLS for one.
func startBareOn(t *testing.T, c net.Conn) *bareStation {
	t.Helper()
	t.Cleanup(func() { _ = c.Close() })
	if _, err := c.Write([]byte{0x68, 0x04, 0x07, 0x00, 0x00, 0x00}); err != nil {
		t.Fatal(err)
	}
	con := make([]byte, 6)
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second)) // bounds a hang only
	if _, err := io.ReadFull(c, con); err != nil || con[2] != 0x0B {
		t.Fatalf("STARTDT con: % X, %v", con, err)
	}
	_ = c.SetReadDeadline(time.Time{})
	b := &bareStation{c: c}
	go b.read()
	return b
}

func (b *bareStation) read() {
	hdr := make([]byte, 2)
	var nr uint16
	for {
		if _, err := io.ReadFull(b.c, hdr); err != nil {
			return
		}
		body := make([]byte, hdr[1])
		if _, err := io.ReadFull(b.c, body); err != nil {
			return
		}
		switch {
		case body[0]&0x01 == 0: // I frame
			b.iCount.Add(1)
			nr++
			_, _ = b.c.Write([]byte{0x68, 0x04, 0x01, 0x00, byte(nr << 1), byte(nr >> 7)})
		case body[0] == 0x43: // TESTFR act
			_, _ = b.c.Write([]byte{0x68, 0x04, 0x83, 0x00, 0x00, 0x00})
		}
	}
}

// queueRig is a station with an event queue and how to fill it.
type queueRig struct {
	l     *link
	srv   *server.Server
	next  int
	group string
}

func newQueueRig(t *testing.T, secure bool, opts ...server.Option) *queueRig {
	t.Helper()
	return newQueueRigTLS(t, nil, secure, opts...)
}

// newQueueRigTLS is newQueueRig with TLS by cfg; nil is without TLS.
func newQueueRigTLS(t *testing.T, cfg *tls.Config, secure bool, opts ...server.Option) *queueRig {
	t.Helper()
	fx := station.Baseline(t)
	l := &link{fx: fx, ca: fx.Station.CommonAddr}
	if secure {
		srv, cli, controlling := secureOptions(t, fx.Station.CommonAddr, sec.HMACSHA256.Code)
		opts = append(srv, opts...)
		l.opts, l.secure = cli, controlling
	} else {
		opts = append([]server.Option{server.WithParams(testutil.Params())}, opts...)
		l.opts = []client.Option{client.WithParams(testutil.Params())}
	}
	l.st = station.StartTLS(t, fx, cfg, opts...)
	return &queueRig{l: l, srv: l.st.Server, group: "default"}
}

// send queues n events.
func (r *queueRig) send(t *testing.T, n int) {
	t.Helper()
	for range n {
		r.next++
		a := asdu.New(asdu.CauseSpontaneous, r.l.ca, asdu.MeasuredScaled{IOA: 201, Value: int16(r.next), Time: asdu.Now()})
		if err := r.srv.Enqueue(a); err != nil {
			t.Fatal(err)
		}
	}
}

func spontaneous(r *recorder) int {
	n := 0
	for _, a := range r.all() {
		if _, ok := a.First().(asdu.MeasuredScaled); ok && a.Cause == asdu.CauseSpontaneous {
			n++
		}
	}
	return n
}

// bound counts the sessions bound to an association.
func (r *queueRig) bound() int {
	n := 0
	for _, s := range r.srv.Sessions() {
		if s.Security() != nil {
			n++
		}
	}
	return n
}

// TestSecureDefaultQueueStaysWithTheBoundStation: with WithSecurity and
// no declared redundancy group, a connection that sends STARTDT without
// authenticating does not take the event queue: the controlling station
// whose association is bound receives every event, none is dropped, and
// the other connection receives none.
func TestSecureDefaultQueueStaysWithTheBoundStation(t *testing.T) {
	r := newQueueRig(t, true, server.WithEventQueue(50))
	got := &recorder{}
	r.l.dial(t, client.WithHandler(got))
	r.send(t, 1)
	testutil.Eventually(t, "the first event", func() bool { return spontaneous(got) == 1 })
	testutil.Eventually(t, "the first event acknowledged", func() bool { return r.srv.Pending(r.group) == 0 })

	bare := startBare(t, r.l.st.Loopback())
	for range 10 {
		r.send(t, 10)
		testutil.Eventually(t, "the events acknowledged", func() bool { return r.srv.Pending(r.group) == 0 })
	}
	if n := spontaneous(got); n != 101 {
		t.Errorf("the bound station received %d of 101 events", n)
	}
	if n := bare.iCount.Load(); n != 0 {
		t.Errorf("the connection without security received %d I frames", n)
	}
	if d := r.srv.Dropped(r.group); d != 0 {
		t.Errorf("%d events dropped", d)
	}
}

// TestSecureDefaultQueueFollowsABoundStation: a second controlling station
// whose association is bound while started takes the queue, and the first
// takes it back with STOPDT and STARTDT.
func TestSecureDefaultQueueFollowsABoundStation(t *testing.T) {
	r := newQueueRig(t, true)
	first, second := &recorder{}, &recorder{}
	a := r.l.dial(t, client.WithHandler(first))
	r.send(t, 1)
	testutil.Eventually(t, "the first event", func() bool { return spontaneous(first) == 1 })

	testutil.Eventually(t, "the first event acknowledged", func() bool { return r.srv.Pending(r.group) == 0 })
	r.l.dial(t, client.WithHandler(second))
	testutil.Eventually(t, "the second station bound", func() bool { return r.bound() == 2 })
	r.send(t, 5)
	testutil.Eventually(t, "the events on the second station", func() bool { return spontaneous(second) == 5 })
	testutil.Eventually(t, "the events acknowledged", func() bool { return r.srv.Pending(r.group) == 0 })
	if n := spontaneous(first); n != 1 {
		t.Errorf("the first station received %d events after the second bound", n-1)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.StopDT(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.StartDT(ctx); err != nil {
		t.Fatal(err)
	}
	r.send(t, 3)
	testutil.Eventually(t, "the events on the first station again", func() bool { return spontaneous(first) == 4 })
	testutil.Eventually(t, "the events acknowledged", func() bool { return r.srv.Pending(r.group) == 0 })
	if n := spontaneous(second); n != 5 {
		t.Errorf("the second station received %d events after the first started again", n-5)
	}
}

// TestSecureDeclaredGroupSwitchesOnStartDT: in a declared redundancy
// group the connection that sends STARTDT becomes the active one, also
// before it authenticates (clause 10 of IEC 60870-5-104), and the
// connection that was active is closed. This is unchanged.
func TestSecureDeclaredGroupSwitchesOnStartDT(t *testing.T) {
	r := newQueueRig(t, true, server.WithRedundancyGroups(server.RedundancyGroup{Name: "scada"}))
	r.group = "scada"
	got := &recorder{}
	a := r.l.dial(t, client.WithHandler(got))
	r.send(t, 1)
	testutil.Eventually(t, "the first event", func() bool { return spontaneous(got) == 1 })
	testutil.Eventually(t, "the first event acknowledged", func() bool { return r.srv.Pending(r.group) == 0 })

	bare := startBare(t, r.l.st.Loopback())
	testutil.Eventually(t, "the active connection closed", func() bool { return a.State() == iec104.StateDisconnected })
	r.send(t, 2)
	time.Sleep(100 * time.Millisecond) // the events would have been sent by now
	if n := r.srv.Pending(r.group); n != 2 {
		t.Errorf("%d events pending, want the 2 held for the connection that started", n)
	}
	if n := spontaneous(got); n != 1 {
		t.Errorf("the closed connection received %d more events", n-1)
	}
	if n := bare.iCount.Load(); n != 0 {
		t.Errorf("the connection without security received %d I frames", n)
	}
}

// TestDefaultQueueFollowsTheLastStartDT: without security the queue goes
// to the connection that sent STARTDT last, whichever it is (SECURITY.md).
func TestDefaultQueueFollowsTheLastStartDT(t *testing.T) {
	r := newQueueRig(t, false)
	got := &recorder{}
	r.l.dial(t, client.WithHandler(got))
	r.send(t, 1)
	testutil.Eventually(t, "the first event", func() bool { return spontaneous(got) == 1 })
	testutil.Eventually(t, "the first event acknowledged", func() bool { return r.srv.Pending(r.group) == 0 })

	bare := startBare(t, r.l.st.Loopback())
	r.send(t, 3)
	testutil.Eventually(t, "the events on the last connection started", func() bool { return bare.iCount.Load() == 3 })
	testutil.Eventually(t, "the events acknowledged", func() bool { return r.srv.Pending(r.group) == 0 })
	if n := spontaneous(got); n != 1 {
		t.Errorf("the first connection received %d of the later events", n-1)
	}
}
