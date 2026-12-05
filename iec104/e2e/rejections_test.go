// SPDX-License-Identifier: MIT

package e2e_test

import (
	"context"
	"net"
	"runtime"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec104/internal/testutil"
	"github.com/otfabric/go-iec60870-5/iec104/server"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
)

// An Observer.Connection that ends its goroutine (runtime.Goexit) on the
// report of connections refused at the admission bound does not end the
// reports: the refusals counted while it ran, and those that follow, are
// reported (concurrency.md C10).
func TestRejectionsReportedAfterAnObserverEndsItsGoroutine(t *testing.T) {
	leakcheck.Bubble(t, 30*time.Second, func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		exit := make(chan struct{})
		var once atomic.Bool
		var exited atomic.Bool
		var reported atomic.Int32
		srv, err := server.New(server.HandlerFunc(func(*server.Session, *asdu.ASDU) {}),
			server.WithParams(testutil.Params()),
			server.WithMaxPendingConnections(1),
			server.WithAccept(func(net.Addr) bool {
				if once.CompareAndSwap(false, true) {
					close(entered)
				}
				<-release
				return true
			}),
			server.WithObserver(server.Observer{Connection: func(e server.ConnectionEvent) {
				if e.Kind != server.ConnectionRejected || e.Reason != server.RejectAdmissionLimit {
					return
				}
				if exited.CompareAndSwap(false, true) {
					<-exit
					runtime.Goexit()
				}
				reported.Add(int32(1))
			}}))
		if err != nil {
			t.Fatal(err)
		}
		ln := newPipeListener()
		go func() { _ = srv.Serve(ln) }()
		var conns []net.Conn
		dial := func() {
			if c, err := ln.DialContext(context.Background(), "pipe", "station"); err == nil {
				conns = append(conns, c)
			}
		}
		dial() // held in the accept filter: the one pending slot
		<-entered
		dial() // refused: its report's Observer ends its goroutine
		synctest.Wait()
		if !exited.Load() {
			t.Fatal("the refusal was not reported")
		}
		for range 3 {
			dial() // refused while the Observer runs: counted
			synctest.Wait()
		}
		close(exit)
		synctest.Wait()
		if reported.Load() == 0 {
			t.Errorf("3 connections refused at the admission bound while the Observer ran, which then ended its goroutine: none reported")
		}
		before := reported.Load()
		for range 3 {
			dial() // refused
			synctest.Wait()
		}
		if reported.Load() == before {
			t.Errorf("3 connections refused at the admission bound after the Observer ended a report with runtime.Goexit: none reported")
		}
		close(release)
		for _, c := range conns {
			_ = c.Close()
		}
		_ = srv.Close()
		_ = ln.Close()
	})
}
