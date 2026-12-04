// SPDX-License-Identifier: MIT

package e2e_test

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	iec104 "github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/apci"
	"github.com/otfabric/go-iec60870-5/iec104/client"
	"github.com/otfabric/go-iec60870-5/iec104/internal/testutil"
	"github.com/otfabric/go-iec60870-5/iec104/server"
	"github.com/otfabric/go-iec60870-5/telecontrol"
)

// sentFrames counts the I frames the client has written.
type sentFrames struct {
	iec104.NopMetrics
	n atomic.Int64
}

func (m *sentFrames) OnFrameSent(_ net.Addr, f apci.Frame, _ int) {
	if f.Format == apci.FormatI {
		m.n.Add(1)
	}
}

// gatedSetpoints is a station that executes a set point only when the test
// opens the gate of its value, and then confirms it.
type gatedSetpoints struct {
	mu       sync.Mutex
	gates    map[int16]chan struct{}
	executed int16
}

func (g *gatedSetpoints) gate(v int16) chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.gates == nil {
		g.gates = map[int16]chan struct{}{}
	}
	ch, ok := g.gates[v]
	if !ok {
		ch = make(chan struct{})
		g.gates[v] = ch
	}
	return ch
}

func (g *gatedSetpoints) open(v int16) { close(g.gate(v)) }

func (g *gatedSetpoints) value() int16 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.executed
}

func (g *gatedSetpoints) HandleASDU(s *server.Session, req *asdu.ASDU) {
	cmd, ok := req.First().(asdu.SetpointScaled)
	if !ok || req.Cause != asdu.CauseActivation {
		return
	}
	select {
	case <-g.gate(cmd.Value):
	case <-s.Context().Done():
		return
	}
	g.mu.Lock()
	g.executed = cmd.Value
	g.mu.Unlock()
	_ = s.Confirm(req)
}

// A set point that ended at its deadline is confirmed by the station only
// after the client has stopped and started data transfer again. That
// confirmation does not complete the next set point on the same object:
// the next one is refused at once while the first awaits its confirmation,
// the ended handler receives the confirmation, and then the next one is
// executed and confirmed by the station.
func TestConfirmationOwedAcrossStopDT(t *testing.T) {
	const ca, ioa = asdu.CommonAddr(1), asdu.IOA(102003)
	g := &gatedSetpoints{}
	_, addr := serve(t, g)
	frames := &sentFrames{}
	ended := make(chan telecontrol.Ended, 4)
	c := connect(t, addr, client.WithMetrics(frames),
		client.WithEndedHandler(func(e telecontrol.Ended) { ended <- e }))
	ctx := context.Background()

	short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	err := c.Command(short, ca, asdu.SetpointScaled{IOA: ioa, Value: 18})
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("set point 18: %v, want DeadlineExceeded", err)
	}
	if err := c.StopDT(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.StartDT(ctx); err != nil {
		t.Fatal(err)
	}

	// Set point 28 on the same object: it returns at once, or it is sent
	// and waits. Only then does the station execute 18 and confirm it.
	sent := frames.n.Load()
	second := make(chan error, 1)
	go func() { second <- c.Command(ctx, ca, asdu.SetpointScaled{IOA: ioa, Value: 28}) }()
	var got error
	returned := false
	testutil.Eventually(t, "set point 28 returned or sent", func() bool {
		select {
		case got = <-second:
			returned = true
			return true
		default:
			return frames.n.Load() > sent
		}
	})
	g.open(18)
	if !returned {
		got = <-second
	}
	if got == nil {
		t.Fatalf("set point 28 completed with the confirmation of 18; the station has %d", g.value())
	}
	if !errors.Is(got, iec104.ErrBusy) || !errors.Is(got, iec104.ErrPending) {
		t.Fatalf("set point 28 while 18 awaits its confirmation: %v, want ErrBusy and ErrPending", got)
	}

	select {
	case e := <-ended:
		if e.Late == nil || e.Request.First().(asdu.SetpointScaled).Value != 18 {
			t.Errorf("ended handler: %+v, want the late confirmation of 18", e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the ended handler was not told of 18")
	}

	g.open(28)
	if err := c.Command(ctx, ca, asdu.SetpointScaled{IOA: ioa, Value: 28}); err != nil {
		t.Fatalf("set point 28 after 18 was confirmed: %v", err)
	}
	if v := g.value(); v != 28 {
		t.Errorf("set point 28 confirmed; the station has %d", v)
	}
}
