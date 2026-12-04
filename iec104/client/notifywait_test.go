// SPDX-License-Identifier: MIT

package client_test

import (
	"context"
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
)

// guard is how long a test waits for a call that must return before the
// test releases what holds it: far more than the contexts involved.
const guard = 5 * time.Second

// C2: StopDT waits for the state handler that another goroutine is calling
// (StartDT's "started", held) only until its own context ends. It returns
// its own result; "stopped" is delivered after the held call.
func TestC2StopDTDoesNotOutwaitItsContext(t *testing.T) {
	st := newStation(t)
	gate := make(chan struct{})
	entered := make(chan struct{})
	var once sync.Once
	var mu sync.Mutex
	var states []iec104.State
	c, err := client.New(st.addr, client.WithParams(testutil.Params()), client.WithAutoStart(false),
		client.WithStateHandler(func(s iec104.State, _ error) {
			mu.Lock()
			states = append(states, s)
			mu.Unlock()
			if s == iec104.StateStarted {
				once.Do(func() { close(entered) })
				<-gate
			}
		}))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	started := make(chan error, 1)
	go func() { started <- c.StartDT(context.Background()) }()
	<-entered

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- c.StopDT(ctx) }()
	select {
	case err := <-stopped:
		if err != nil {
			t.Errorf("StopDT: %v", err)
		}
	case <-time.After(guard):
		t.Error("StopDT waited for the state handler past its context")
		close(gate)
		if err := <-stopped; err != nil {
			t.Logf("StopDT after release: %v", err)
		}
		gate = nil
	}
	if gate != nil {
		close(gate)
	}
	if err := <-started; err != nil {
		t.Errorf("StartDT: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Error(err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []iec104.State{iec104.StateConnecting, iec104.StateStopped, iec104.StateStarted, iec104.StateStopped, iec104.StateDisconnected}
	if len(states) != len(want) {
		t.Fatalf("states %v, want %v", states, want)
	}
	for i := range want {
		if states[i] != want[i] {
			t.Fatalf("states %v, want %v", states, want)
		}
	}
}

// C2: Switchover waits for a switch handler that another goroutine is
// calling (an earlier Switchover's, held) only until its own context ends;
// its change is told after the held call.
func TestC2SwitchoverDoesNotOutwaitItsContext(t *testing.T) {
	a := orderingServe(t, server.HandlerFunc(confirming))
	b := orderingServe(t, server.HandlerFunc(confirming))
	var (
		armed   atomic.Bool
		inside  = make(chan struct{})
		release = make(chan struct{})
		once    sync.Once
		calls   atomic.Int32
	)
	g := newGroup(t, []string{a, b}, client.WithSwitchHandler(func(*client.Client) {
		calls.Add(1)
		if armed.Load() {
			once.Do(func() { close(inside); <-release })
		}
	}))
	testutil.Eventually(t, "a standby", func() bool {
		for _, c := range g.Clients() {
			if c.State() == iec104.StateStopped {
				return true
			}
		}
		return false
	})
	armed.Store(true)
	first := make(chan error, 1)
	go func() { first <- g.Switchover(context.Background()) }() // holds the switch handler
	<-inside
	testutil.Eventually(t, "the old connection as a standby", func() bool {
		for _, c := range g.Clients() {
			if c != g.Active() && c.State() == iec104.StateStopped {
				return true
			}
		}
		return false
	})
	before := calls.Load()
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	second := make(chan error, 1)
	go func() { second <- g.Switchover(ctx) }()
	select {
	case err := <-second:
		_ = err // the switch itself may succeed or not; it returned
		if n := calls.Load(); n != before {
			t.Errorf("the switch handler was called %d more times while held", n-before)
		}
	case <-time.After(guard):
		t.Error("Switchover waited for the switch handler past its context")
	}
	close(release)
	if err := <-first; err != nil {
		t.Errorf("first Switchover: %v", err)
	}
	testutil.Eventually(t, "the second switch told", func() bool { return calls.Load() == before+1 })
	if err := g.Close(); err != nil {
		t.Error(err)
	}
}

// closingMetrics calls close from OnFrameReceived, on the goroutine that
// runs the protocol, once it is armed.
type closingMetrics struct {
	iec104.NopMetrics
	armed    atomic.Bool
	once     sync.Once
	close    func()
	returned chan struct{}
}

func (m *closingMetrics) OnFrameReceived(net.Addr, apci.Frame, int) {
	if m.armed.Load() {
		m.once.Do(func() { m.close(); close(m.returned) })
	}
}

// C4: Client.Close called from Metrics.OnFrameReceived, which runs on the
// protocol goroutine of the connection, returns at once; the client is
// closed when the hook has returned. Before, it waited for that goroutine,
// which never ended.
func TestC4ClientCloseFromAFrameHook(t *testing.T) {
	st := newStation(t)
	m := &closingMetrics{returned: make(chan struct{})}
	c, err := client.New(st.addr, client.WithParams(testutil.Params()), client.WithMetrics(m))
	if err != nil {
		t.Fatal(err)
	}
	m.close = func() { _ = c.Close() }
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.armed.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = c.TestLink(ctx) // the confirmation reaches the hook
	select {
	case <-m.returned:
	case <-time.After(guard):
		t.Fatal("Close from OnFrameReceived did not return")
	}
	if err := c.Close(); err != nil {
		t.Error(err)
	}
	if s := c.State(); s != iec104.StateDisconnected {
		t.Errorf("state %v after Close", s)
	}
}

// C5: while the Handler is held, the answers of a request made on another
// goroutine still reach it: the link's dispatcher matches them and queues
// the ASDUs for the Handler, which gets them all, in order, once released.
// Before, the dispatcher called the Handler itself, and the request timed
// out behind it.
func TestC5RequestAnsweredWhileTheHandlerIsHeld(t *testing.T) {
	st := newStation(t)
	held, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	var mu sync.Mutex
	var got []*asdu.ASDU
	c, err := client.New(st.addr, client.WithParams(testutil.Params()),
		client.WithHandler(client.HandlerFunc(func(a *asdu.ASDU) {
			once.Do(func() { close(held); <-release })
			mu.Lock()
			got = append(got, a)
			mu.Unlock()
		})))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), guard)
	defer cancel()
	answers, err := c.Interrogate(ctx, stationCA, asdu.QOIStation)
	// The Handler runs behind its queue: it may get the first ASDU only
	// after the request has returned.
	select {
	case <-held:
	case <-time.After(guard):
		t.Error("the Handler was not called")
	}
	close(release)
	if err != nil {
		t.Fatalf("Interrogate with the Handler held: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Error(err)
	}
	mu.Lock()
	defer mu.Unlock()
	// The Handler got every ASDU of the interrogation, in order: the
	// confirmation, the answers, the termination.
	i := 0
	for _, a := range got {
		if i < len(answers) && a == answers[i] {
			i++
		}
	}
	if i != len(answers) || len(got) < len(answers)+2 {
		t.Errorf("the Handler got %d ASDUs, %d of the %d answers in order", len(got), i, len(answers))
	}
}
