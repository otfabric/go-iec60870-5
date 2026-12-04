// SPDX-License-Identifier: MIT

package link

import (
	"errors"
	"net"
	"runtime"
	"testing"
	"time"

	iec104 "github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/apci"
)

// peerClosed waits until the link has closed its end of the connection.
func peerClosed(t *testing.T, p *peer) {
	t.Helper()
	_ = p.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 64)
	for {
		if _, err := p.conn.Read(buf); err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				t.Fatal("the link did not close the connection")
			}
			return
		}
	}
}

// A callback on the dispatcher that ends its goroutine with runtime.Goexit
// ends the link: the connection is closed, OnClose is told
// ErrCallbackExited, and Close returns.
func TestDispatcherCallbackGoexit(t *testing.T) {
	l, p, rec := setupConfig(t, Controlled, fastParams(), func(c *Config) {
		c.OnASDU = func([]byte) { runtime.Goexit() }
	})
	if l.Ending() {
		t.Fatal("Ending before anything happened")
	}
	p.send(apci.NewU(apci.StartDTAct))
	p.expectU(apci.StartDTCon)
	p.send(apci.NewI(0, 0, []byte{0xAA}))
	waitClosed(t, l, rec, iec104.ErrCallbackExited)
	peerClosed(t, p)
	if !l.Ending() {
		t.Error("Ending after the link terminated")
	}
	select {
	case <-l.Dispatched():
	case <-time.After(5 * time.Second):
		t.Fatal("dispatcher not finished")
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
}

// OnClose that ends its goroutine is not called a second time, and the
// dispatcher still finishes.
func TestOnCloseGoexit(t *testing.T) {
	calls := make(chan error, 4)
	l, _, _ := setupConfig(t, Controlled, fastParams(), func(c *Config) {
		c.OnClose = func(err error) {
			calls <- err
			runtime.Goexit()
		}
	})
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-calls; !errors.Is(err, iec104.ErrClosed) {
		t.Fatalf("OnClose: %v, want ErrClosed", err)
	}
	select {
	case err := <-calls:
		t.Fatalf("OnClose called again with %v", err)
	case <-time.After(100 * time.Millisecond):
	}
}

// goexitMetrics ends the protocol goroutine on the first frame received.
type goexitMetrics struct{ iec104.NopMetrics }

func (goexitMetrics) OnFrameReceived(net.Addr, apci.Frame, int) { runtime.Goexit() }

// A callback on the protocol goroutine (Metrics) that ends it terminates
// the link with ErrCallbackExited, which the dispatcher reports.
func TestProtocolGoroutineGoexit(t *testing.T) {
	l, p, rec := setupConfig(t, Controlled, fastParams(), func(c *Config) {
		c.Metrics = goexitMetrics{}
	})
	p.send(apci.NewU(apci.TestFRAct))
	waitClosed(t, l, rec, iec104.ErrCallbackExited)
	peerClosed(t, p)
}

// A link the peer ended is Ending without its owner closing it.
func TestEndingAfterPeerLeaves(t *testing.T) {
	l, p, rec := setup(t, Controlled, fastParams())
	_ = p.conn.Close()
	waitClosed(t, l, rec, iec104.ErrConnectionLost)
	if !l.Ending() {
		t.Fatal("not Ending after the peer left")
	}
}

// A callback on the dispatcher that ends its goroutine while the end of the
// connection is already queued behind it: OnClose is told
// ErrCallbackExited, once; Err keeps the connection's loss, which came
// first.
func TestDispatcherGoexitWithTheEndQueued(t *testing.T) {
	var l *Link
	gate := make(chan struct{})
	l, p, rec := setupConfig(t, Controlled, fastParams(), func(c *Config) {
		c.OnASDU = func([]byte) {
			<-gate
			for {
				l.qmu.Lock()
				queued := false
				for _, ev := range l.queue {
					queued = queued || ev.kind == evClose
				}
				l.qmu.Unlock()
				if queued {
					break
				}
				runtime.Gosched()
			}
			runtime.Goexit()
		}
	})
	p.send(apci.NewU(apci.StartDTAct))
	p.expectU(apci.StartDTCon)
	p.send(apci.NewI(0, 0, []byte{0xAA}))
	p.send(apci.NewI(1, 0, []byte{0xBB}))
	_ = p.conn.Close()
	close(gate)
	select {
	case err := <-rec.closed:
		if !errors.Is(err, iec104.ErrCallbackExited) {
			t.Fatalf("OnClose error = %v, want ErrCallbackExited", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("OnClose not called")
	}
	<-l.Dispatched()
	if err := l.Err(); !errors.Is(err, iec104.ErrConnectionLost) {
		t.Errorf("Err = %v, want the connection's loss", err)
	}
	select {
	case err := <-rec.closed:
		t.Errorf("OnClose called again with %v", err)
	default:
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
}
