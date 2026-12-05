// SPDX-License-Identifier: MIT

package e2e_test

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/client"
	"github.com/otfabric/go-iec60870-5/iec104/internal/testutil"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
)

// silentStopPeer accepts connections on ln and answers STARTDT and TESTFR
// but never STOPDT: a Switchover waits for the STOPDT confirmation of the
// active connection until t1. Each STOPDT act is told on stopAct.
func silentStopPeer(t *testing.T, ln *pipeListener, stopAct chan<- struct{}) (stop func()) {
	t.Helper()
	var wg sync.WaitGroup
	var mu sync.Mutex
	var conns []net.Conn
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, conn)
			mu.Unlock()
			wg.Add(1)
			go func() {
				defer wg.Done()
				buf := make([]byte, 255)
				for {
					if _, err := io.ReadFull(conn, buf[:2]); err != nil || buf[0] != 0x68 {
						return
					}
					n := int(buf[1])
					if _, err := io.ReadFull(conn, buf[:n]); err != nil {
						return
					}
					var con byte
					switch buf[0] {
					case 0x07: // STARTDT act
						con = 0x0b
					case 0x43: // TESTFR act
						con = 0x83
					case 0x13: // STOPDT act: no answer
						select {
						case stopAct <- struct{}{}:
						default:
						}
						continue
					default: // I and S frames: no answer
						continue
					}
					if _, err := conn.Write([]byte{0x68, 0x04, con, 0, 0, 0}); err != nil {
						return
					}
				}
			}()
		}
	}()
	return func() {
		_ = ln.Close()
		mu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
		wg.Wait()
	}
}

// A Switchover waits for another one only until its context ends. The
// first one waits for the STOPDT confirmation of the active connection,
// which the station does not send (until t1, 5 s here); the second, with a
// context of 200 ms, returns its context's error then. At v0.22.0 the
// second waited for the first without regard to its context, until t1.
func TestSwitchoverWaitsForAnotherOnlyUntilItsContextEnds(t *testing.T) {
	check := leakcheck.Check(t)
	ln := newPipeListener()
	stopAct := make(chan struct{}, 1)
	stopPeer := silentStopPeer(t, ln, stopAct)
	p := testutil.Params()
	p.T1 = 5 * time.Second
	g, err := client.NewGroup([]string{"a:2404", "b:2404"}, client.WithDialer(ln), client.WithParams(p))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := g.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	testutil.Eventually(t, "a standby connection", func() bool {
		for _, c := range g.Clients() {
			if c != g.Active() && c.State() == iec104.StateStopped {
				return true
			}
		}
		return false
	})
	first := make(chan error, 1)
	go func() { first <- g.Switchover(context.Background()) }()
	// The first holds the turn when its STOPDT act is out.
	select {
	case <-stopAct:
	case <-time.After(5 * time.Second):
		t.Fatal("the first Switchover sent no STOPDT act")
	}
	second := make(chan error, 1)
	start := time.Now()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		second <- g.Switchover(ctx)
	}()
	select {
	case err := <-second:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Switchover while another waits = %v, want context.DeadlineExceeded", err)
		}
	case <-time.After(2 * time.Second): // t1 is 5 s: a bound on a wrong answer
		t.Errorf("Switchover with a 200 ms context while another waits has not returned after %v", time.Since(start))
		_ = g.Close()
		t.Logf("the second Switchover returned %v after Close", <-second)
	}
	_ = g.Close()
	t.Logf("the first Switchover returned %v", <-first)
	stopPeer()
	check()
}
