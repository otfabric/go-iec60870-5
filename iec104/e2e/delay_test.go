// SPDX-License-Identifier: MIT

package e2e_test

import (
	"context"
	"crypto/x509/pkix"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	iec104 "github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/apci"
	"github.com/otfabric/go-iec60870-5/iec104/client"
	"github.com/otfabric/go-iec60870-5/iec104/internal/testutil"
	"github.com/otfabric/go-iec60870-5/iec104/server"
	"github.com/otfabric/go-iec60870-5/sec"
	"github.com/otfabric/go-iec60870-5/telecontrol"
)

// holdProxy relays TCP between a client and a station. It holds the
// station's direction of the connections that are open when hold is
// called, as a slow path does: what the station sends is queued, whole
// APDUs in order, and released in that order. Nothing is changed, left
// out or reordered.
type holdProxy struct {
	ln     net.Listener
	target string

	mu    sync.Mutex
	cond  *sync.Cond
	pipes []*heldPipe
}

// heldPipe is the station's direction of one connection.
type heldPipe struct {
	held    bool
	queue   []byte
	iFrames int // I frames queued while held
	ended   bool
}

func newHoldProxy(t *testing.T, target string) *holdProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &holdProxy{ln: ln, target: target}
	p.cond = sync.NewCond(&p.mu)
	t.Cleanup(func() {
		_ = ln.Close()
		p.release()
	})
	go p.serve()
	return p
}

func (p *holdProxy) addr() string { return p.ln.Addr().String() }

func (p *holdProxy) serve() {
	for {
		cc, err := p.ln.Accept()
		if err != nil {
			return
		}
		sc, err := net.Dial("tcp", p.target)
		if err != nil {
			_ = cc.Close()
			continue
		}
		hp := &heldPipe{}
		p.mu.Lock()
		p.pipes = append(p.pipes, hp)
		p.mu.Unlock()
		go func() { _, _ = io.Copy(sc, cc); _ = sc.Close() }() // the client's direction, as it is
		go p.read(sc, hp)
		go p.write(cc, hp)
	}
}

// read queues the station's APDUs.
func (p *holdProxy) read(sc net.Conn, hp *heldPipe) {
	defer func() {
		p.mu.Lock()
		hp.ended = true
		p.cond.Broadcast()
		p.mu.Unlock()
	}()
	hdr := make([]byte, 2)
	for {
		if _, err := io.ReadFull(sc, hdr); err != nil {
			return
		}
		body := make([]byte, int(hdr[1]))
		if _, err := io.ReadFull(sc, body); err != nil {
			return
		}
		p.mu.Lock()
		if hp.held && len(body) > 0 && body[0]&1 == 0 {
			hp.iFrames++
		}
		hp.queue = append(append(hp.queue, hdr...), body...)
		p.cond.Broadcast()
		p.mu.Unlock()
	}
}

// write passes the queue on to the client whenever it is not held.
func (p *holdProxy) write(cc net.Conn, hp *heldPipe) {
	defer func() { _ = cc.Close() }()
	for {
		p.mu.Lock()
		for hp.held || len(hp.queue) == 0 {
			if hp.ended && !hp.held {
				p.mu.Unlock()
				return
			}
			p.cond.Wait()
		}
		out := hp.queue
		hp.queue = nil
		p.mu.Unlock()
		if _, err := cc.Write(out); err != nil {
			return
		}
	}
}

// hold holds the station's direction of the open connections.
func (p *holdProxy) hold() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, hp := range p.pipes {
		hp.held, hp.iFrames = true, 0
	}
}

// release lets everything held through, in order.
func (p *holdProxy) release() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, hp := range p.pipes {
		hp.held = false
	}
	p.cond.Broadcast()
}

// heldIFrames counts the I frames held so far.
func (p *holdProxy) heldIFrames() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, hp := range p.pipes {
		if hp.held {
			n += hp.iFrames
		}
	}
	return n
}

// delayed is a client of a station behind a holdProxy. The station
// confirms a single command ON and refuses OFF.
type delayed struct {
	c        *client.Client
	proxy    *holdProxy
	received chan bool // the value of each single command the station received
	ended    chan telecontrol.Ended
	overdue  chan error // the end of a connection with ErrAnswerOverdue
}

const delayCA, delayIOA = asdu.CommonAddr(1), asdu.IOA(500)

func newDelayed(t *testing.T, secure bool, dpa uint8, opts ...client.Option) *delayed {
	t.Helper()
	d := &delayed{received: make(chan bool, 8), ended: make(chan telecontrol.Ended, 8), overdue: make(chan error, 8)}
	h := server.HandlerFunc(func(s *server.Session, a *asdu.ASDU) {
		cmd, ok := a.First().(asdu.SingleCommand)
		if a.Type != asdu.C_SC_NA_1 || a.Cause != asdu.CauseActivation || !ok {
			return
		}
		if cmd.Value {
			_ = s.Confirm(a)
		} else {
			_ = s.Negative(a)
		}
		d.received <- cmd.Value
	})
	// t1 is far beyond the time anything is held.
	params := apci.DefaultParams()
	srvOpts := []server.Option{server.WithParams(params)}
	opts = append([]client.Option{client.WithParams(params),
		client.WithEndedHandler(func(e telecontrol.Ended) { d.ended <- e }),
		client.WithStateHandler(func(_ iec104.State, err error) {
			if errors.Is(err, iec104.ErrAnswerOverdue) {
				d.overdue <- err
			}
		})}, opts...)
	if secure {
		stationID, err := sec.NewIdentity(sec.IdentityOptions{Subject: pkix.Name{CommonName: "station"}})
		if err != nil {
			t.Fatal(err)
		}
		controlID, err := sec.NewIdentity(sec.IdentityOptions{Subject: pkix.Name{CommonName: "control"}})
		if err != nil {
			t.Fatal(err)
		}
		settings := sec.Settings{ReplyTimeout: time.Second, RequestTimeout: 3 * time.Second}
		srvOpts = append(srvOpts, server.WithSecurity(func(string, uint16) (*sec.Endpoint, error) {
			return sec.New(sec.Config{Role: sec.Controlled, AssociationID: 9, Identity: stationID, Trust: controlID.Pin(),
				CommonAddr: delayCA, Settings: settings})
		}))
		ep, err := sec.New(sec.Config{Role: sec.Controlling, AssociationID: 7, Identity: controlID, Trust: stationID.Pin(),
			CommonAddr: delayCA, DataProtection: dpa, Settings: settings})
		if err != nil {
			t.Fatal(err)
		}
		opts = append(opts, client.WithSecurity(ep))
	}
	_, addr := serve(t, h, srvOpts...)
	d.proxy = newHoldProxy(t, addr)
	d.c = connect(t, d.proxy.addr(), opts...)
	return d
}

// station waits until the station has received a single command.
func (d *delayed) station(t *testing.T, value bool) {
	t.Helper()
	select {
	case v := <-d.received:
		if v != value {
			t.Fatalf("the station received the command %v, want %v", v, value)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("the station did not receive the command %v", value)
	}
}

// command sends a single command, bounded by the request timeout.
func (d *delayed) command(value bool) error {
	return d.c.Command(context.Background(), delayCA, asdu.SingleCommand{IOA: delayIOA, Value: value})
}

// offAfterOn sends OFF and returns its result. When the station's
// answers to ON and OFF are both held, on one connection, they are
// released in order; otherwise what is held is released when OFF has
// returned.
func (d *delayed) offAfterOn(t *testing.T) error {
	t.Helper()
	errOff := make(chan error, 1)
	go func() { errOff <- d.command(false) }()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case err := <-errOff:
			d.proxy.release()
			return err
		case <-deadline:
			t.Fatal("OFF did not return")
		case <-time.After(time.Millisecond):
			if d.proxy.heldIFrames() >= 2 {
				d.proxy.release()
			}
		}
	}
}

func (d *delayed) endedEvent(t *testing.T) (telecontrol.Ended, bool) {
	t.Helper()
	select {
	case e := <-d.ended:
		return e, true
	case <-time.After(3 * time.Second):
		t.Error("the ended handler was not told of ON")
		return telecontrol.Ended{}, false
	}
}

func wantOn(t *testing.T, e telecontrol.Ended) {
	t.Helper()
	if e.Request == nil || e.Request.Type != asdu.C_SC_NA_1 || e.Request.CommonAddr != delayCA ||
		e.Request.First().Address() != delayIOA {
		t.Errorf("ended handler told of %v, want ON", e.Request)
	}
}

// TestDelayedAnswersStayWithTheirRequest holds the station's direction of
// the connection, as a slow path does, while the client commands ON: the
// command ends at its request timeout, and the station's confirmation of
// ON arrives later, in order, followed by its refusal of OFF. The
// confirmation of ON never completes OFF. Plain, with HMAC-SHA-256 and
// with AES-256-GCM data protection (IEC 62351-5): authenticated delivery
// in order does not tell which request an answer belongs to.
//
// Held beyond the abandon timeout, the client ends the connection, tells
// the ended handler that the outcome of ON is unknown, reconnects, and
// OFF and a later ON go out on the new connection and take their own
// answers. Held within it, OFF is refused at once with ErrPending; the
// late confirmation of ON is told to the ended handler, and OFF then gets
// the station's refusal.
func TestDelayedAnswersStayWithTheirRequest(t *testing.T) {
	for _, protection := range []struct {
		name   string
		secure bool
		dpa    uint8
	}{
		{"plain", false, 0},
		{"HMAC-SHA-256", true, sec.HMACSHA256.Code},
		{"AES-256-GCM", true, sec.AES256GCM},
	} {
		t.Run(protection.name+"/beyond the abandon timeout", func(t *testing.T) {
			d := newDelayed(t, protection.secure, protection.dpa, client.WithRequestTimeout(200*time.Millisecond),
				client.WithAbandonTimeout(300*time.Millisecond),
				client.WithReconnect(client.Reconnect{MinDelay: 10 * time.Millisecond, MaxDelay: 20 * time.Millisecond}))
			d.proxy.hold()
			if err := d.command(true); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("ON: %v, want the request timeout", err)
			}
			d.station(t, true)
			select {
			case err := <-d.overdue:
				if !errors.Is(err, iec104.ErrConnectionLost) {
					t.Errorf("connection ended with %v, want ErrConnectionLost as well", err)
				}
			case <-time.After(3 * time.Second):
				t.Error("the connection did not end with ErrAnswerOverdue")
			}
			if e, ok := d.endedEvent(t); ok {
				wantOn(t, e)
				if e.Late != nil || !errors.Is(e.Err, iec104.ErrAnswerOverdue) {
					t.Errorf("ended handler told %v, %v; want the outcome unknown, ErrAnswerOverdue", e.Late, e.Err)
				}
			}
			testutil.Eventually(t, "started", func() bool { return d.c.State() == iec104.StateStarted })

			var neg *iec104.NegativeError
			switch err := d.offAfterOn(t); {
			case err == nil:
				t.Error("OFF, which the station refused, completed with the confirmation of ON")
			case !errors.As(err, &neg):
				t.Errorf("OFF: %v, want the station's refusal", err)
			}
			if err := d.command(true); err != nil {
				t.Errorf("ON on the new connection: %v", err)
			}
			if n := d.c.StaleTimeouts(); n != 1 {
				t.Errorf("StaleTimeouts %d, want 1", n)
			}
		})
		t.Run(protection.name+"/within the abandon timeout", func(t *testing.T) {
			d := newDelayed(t, protection.secure, protection.dpa, client.WithRequestTimeout(200*time.Millisecond),
				client.WithAbandonTimeout(10*time.Second))
			d.proxy.hold()
			if err := d.command(true); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("ON: %v, want the request timeout", err)
			}
			d.station(t, true)
			err := d.offAfterOn(t)
			if !errors.Is(err, iec104.ErrBusy) || !errors.Is(err, iec104.ErrPending) {
				t.Fatalf("OFF while ON awaits its confirmation: %v, want ErrBusy and ErrPending", err)
			}
			if e, ok := d.endedEvent(t); ok {
				wantOn(t, e)
				if e.Err != nil || e.Late == nil || e.Late.Cause != asdu.CauseActivationCon || e.Late.Negative {
					t.Errorf("ended handler told %v, %v; want the late positive confirmation of ON", e.Late, e.Err)
				}
			}
			var neg *iec104.NegativeError
			if err := d.command(false); !errors.As(err, &neg) {
				t.Errorf("OFF: %v, want the station's refusal", err)
			}
			if n := d.c.StaleTimeouts(); n != 0 {
				t.Errorf("StaleTimeouts %d, want 0", n)
			}
		})
	}
}
