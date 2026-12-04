// SPDX-License-Identifier: MIT

package client

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-iec60870-5/iec104/apci"
	"github.com/otfabric/go-iec60870-5/iec104/internal/testutil"
)

// droppingDialer accepts n connections: each answers STARTDT and ends
// after a while. Later dials fail.
type droppingDialer struct {
	n     int
	mu    sync.Mutex
	dials int
}

func (d *droppingDialer) DialContext(context.Context, string, string) (net.Conn, error) {
	d.mu.Lock()
	d.dials++
	n := d.dials
	d.mu.Unlock()
	if n > d.n {
		return nil, errors.New("station unreachable")
	}
	station, cli := net.Pipe()
	go func() {
		defer func() { _ = station.Close() }()
		if f, err := apci.ReadFrame(station); err != nil || f.Function != apci.StartDTAct {
			return
		}
		con, _ := apci.NewU(apci.StartDTCon).MarshalBinary()
		if _, err := station.Write(con); err != nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}()
	return cli, nil
}

// C6 (IEC104-16(c)): a start handler that ignores its context does not
// pile up one call per reconnect. One call runs at a time; the call for a
// newer connection waits for it and replaces an older waiting one, and a
// call whose connection has ended by then does not run. Each call that
// does not run is counted and logged.
func TestC6StartHandlerCallsAreBoundedAcrossReconnects(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const conns = 10
		release := make(chan struct{})
		var running, peak, calls atomic.Int32
		d := &droppingDialer{n: conns}
		c, err := New("station:2404", WithDialer(d), WithParams(testutil.Params()),
			WithReconnect(Reconnect{MinDelay: 10 * time.Millisecond, MaxDelay: 10 * time.Millisecond}),
			WithStartHandler(func(context.Context, *Client) {
				calls.Add(1)
				n := running.Add(1)
				for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
				}
				<-release // ignores its context
				running.Add(-1)
			}))
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Connect(context.Background()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Duration(2*conns) * 200 * time.Millisecond)
		synctest.Wait()
		d.mu.Lock()
		dials := d.dials
		d.mu.Unlock()
		if dials <= conns {
			t.Fatalf("%d dials, want more than the %d connections", dials, conns)
		}
		if calls.Load() != 1 || running.Load() != 1 {
			t.Errorf("%d calls, %d running while the first is held, want 1 and 1", calls.Load(), running.Load())
		}
		// The call for the last connection waits; the others were
		// replaced.
		if got := c.StartHandlerSkipped(); got != conns-2 {
			t.Errorf("StartHandlerSkipped = %d while the first call is held, want %d", got, conns-2)
		}
		close(release)
		synctest.Wait()
		// The waiting call's connection has ended: it does not run.
		if calls.Load() != 1 || peak.Load() != 1 {
			t.Errorf("%d calls, at most %d at a time, want 1 and 1", calls.Load(), peak.Load())
		}
		if got := c.StartHandlerSkipped(); got != conns-1 {
			t.Errorf("StartHandlerSkipped = %d, want %d", got, conns-1)
		}
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

// A start handler that returns when its context ends is called for every
// connection, in order: the bound changes nothing for it.
func TestC6StartHandlerThatReturnsIsCalledForEveryConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const conns = 5
		var calls atomic.Int32
		d := &droppingDialer{n: conns}
		c, err := New("station:2404", WithDialer(d), WithParams(testutil.Params()),
			WithReconnect(Reconnect{MinDelay: 10 * time.Millisecond, MaxDelay: 10 * time.Millisecond}),
			WithStartHandler(func(ctx context.Context, _ *Client) {
				calls.Add(1)
				<-ctx.Done()
			}))
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Connect(context.Background()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Duration(2*conns) * 200 * time.Millisecond)
		synctest.Wait()
		if calls.Load() != conns || c.StartHandlerSkipped() != 0 {
			t.Errorf("%d calls, %d skipped, want %d and 0", calls.Load(), c.StartHandlerSkipped(), conns)
		}
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
	})
}
