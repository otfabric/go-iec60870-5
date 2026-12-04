// SPDX-License-Identifier: MIT

package server_test

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	iec104 "github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/apci"
	"github.com/otfabric/go-iec60870-5/iec104/client"
	"github.com/otfabric/go-iec60870-5/iec104/internal/testutil"
	"github.com/otfabric/go-iec60870-5/iec104/server"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
)

// closingMetrics closes, from OnFrameReceived on the goroutine that runs
// the protocol, what close says, once it is armed.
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

// C4: Session.Close and Server.Close called from Metrics.OnFrameReceived,
// which runs on the protocol goroutine of the session, return at once; the
// session ends when the hook has returned. Before, they waited for that
// goroutine, which never ended.
func TestC4CloseFromAFrameHook(t *testing.T) {
	for _, what := range []string{"session", "server"} {
		t.Run(what, func(t *testing.T) {
			t.Cleanup(leakcheck.Check(t))
			m := &closingMetrics{returned: make(chan struct{})}
			srv := newServer(t, server.WithParams(testutil.Params()), server.WithMetrics(m))
			m.close = func() {
				if what == "server" {
					_ = srv.Close()
					return
				}
				for _, s := range srv.Sessions() {
					_ = s.Close()
				}
			}
			c, err := client.Dial(context.Background(), listen(t, srv), client.WithParams(testutil.Params()))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = c.Close() }()
			m.armed.Store(true)
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_ = c.TestLink(ctx) // a frame for the hook; the answer may not come
			select {
			case <-m.returned:
			case <-time.After(5 * time.Second):
				t.Fatalf("%s Close from OnFrameReceived did not return", what)
			}
			testutil.Eventually(t, "the connection to end", func() bool {
				return c.State() == iec104.StateDisconnected
			})
			if err := srv.Close(); err != nil {
				t.Error(err)
			}
		})
	}
}
