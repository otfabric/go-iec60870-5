// SPDX-License-Identifier: MIT

package e2e_test

import (
	"context"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec104/client"
	"github.com/otfabric/go-iec60870-5/iec104/internal/testutil"
	"github.com/otfabric/go-iec60870-5/iec104/server"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
)

// Metrics held on one session's frame do not hold that session's link
// engine: Server.Broadcast reaches every started session and returns
// (ADR-0021 Decision 4: metrics drop and count, off the protocol path).
func TestBroadcastWhileMetricsAreHeld(t *testing.T) {
	leakcheck.Bubble(t, 30*time.Second, func(t *testing.T) {
		gate := newDrainGate()
		m := &drainMetrics{gate: gate}
		srv, err := server.New(server.HandlerFunc(func(*server.Session, *asdu.ASDU) {}),
			server.WithParams(testutil.Params()), server.WithMetrics(m))
		if err != nil {
			t.Fatal(err)
		}
		ln := newPipeListener()
		go func() { _ = srv.Serve(ln) }()
		got := make(chan struct{}, 4)
		h := client.WithHandler(client.HandlerFunc(func(*asdu.ASDU) { got <- struct{}{} }))
		a := c11Client(t, ln, nil, h)
		b := c11Client(t, ln, nil, h)
		m.armed.Store(true)
		if err := a.Send(context.Background(), drainCmd); err != nil {
			t.Fatal(err)
		}
		<-gate.entered
		m.armed.Store(false)
		// A bound on a wrong answer: the sessions are served at once.
		bctx, bcancel := context.WithTimeout(context.Background(), time.Second)
		n, err := srv.Broadcast(bctx, asdu.New(asdu.CauseSpontaneous, 1, asdu.SinglePoint{IOA: 9, Value: true}))
		bcancel()
		if err != nil || n != 2 {
			t.Errorf("Broadcast with Metrics held = %d, %v; want 2 sessions", n, err)
		}
		for range n {
			<-got
		}
		gate.open()
		_ = a.Close()
		_ = b.Close()
		_ = srv.Close()
		_ = ln.Close()
	})
}
