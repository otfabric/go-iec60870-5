// SPDX-License-Identifier: MIT

package e2e

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/ft12"
	"github.com/otfabric/go-iec60870-5/iec101"
	"github.com/otfabric/go-iec60870-5/iec101/client"
	"github.com/otfabric/go-iec60870-5/iec101/server"
	"github.com/otfabric/go-iec60870-5/internal/lane"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
)

// TestCloseReportsAcceptedCommandsAsDropped: the link layer of the server
// acknowledges N commands while its Handler is busy with an earlier one,
// and the server is closed before the Handler gets them. Close reports
// each of them to OnRequest as OutcomeDropped with ErrClosed, logs one
// Warn entry, and no confirmation (ACT_CON) is sent for them: a link
// acknowledgement means only that the link layer accepted the frame.
// Before, they were discarded without a trace. Row C11 of the callback
// matrix (Close while the Handler is held), with goroutines checked after
// it is released.
func TestCloseReportsAcceptedCommandsAsDropped(t *testing.T) {
	const n = 5
	const first asdu.IOA = 900
	for _, mode := range modes {
		t.Run(mode.String(), func(t *testing.T) {
			check := leakcheck.Check(t)
			inHandler, release := make(chan struct{}), make(chan struct{})
			var handled atomic.Int32
			var mu sync.Mutex
			var dropped []server.RequestEvent
			var logs bytes.Buffer
			var confirmations atomic.Int32
			warned := make(chan struct{}, 1)
			p := params(mode)
			c, s, _, _ := stations(t, mode, func(cc *client.Config, sc *server.Config) {
				sc.NoEndOfInit = true
				sc.Logger = iec60870.NewStdLogger(log.New(&lockedWriter{mu: &mu, w: &logs, on: "ASDUs dropped at close", seen: warned}, "", 0))
				sc.Handler = server.HandlerFunc(func(s *server.Server, a *asdu.ASDU) {
					if handled.Add(1) == 1 {
						close(inHandler)
						<-release
					}
					_ = s.Confirm(a)
				})
				sc.OnRequest = func(ev server.RequestEvent) {
					if ev.Outcome == server.OutcomeDropped {
						mu.Lock()
						dropped = append(dropped, ev)
						mu.Unlock()
					}
				}
				sc.Link.OnFrame = func(tx bool, f ft12.Frame) {
					if !tx || f.Data == nil {
						return
					}
					if a, err := asdu.Decode(f.Data, p.ASDU); err == nil && a.Cause == asdu.CauseActivationCon {
						confirmations.Add(1)
					}
				}
			})
			ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
			defer cancel()
			command := func(ioa asdu.IOA) {
				t.Helper()
				if err := c.Send(ctx, asdu.New(asdu.CauseActivation, ca, asdu.SingleCommand{IOA: ioa, Value: true})); err != nil {
					t.Fatalf("command %d: %v", ioa, err)
				}
			}
			command(first)
			recv(t, inHandler, "the Handler to hold the first command")
			for i := 1; i <= n; i++ {
				command(first + asdu.IOA(i)) // acknowledged by the link layer
			}
			closed := make(chan error, 1)
			go func() { closed <- s.Close() }()
			recv(t, s.Done(), "the server to stop") // Close has begun
			close(release)
			if err := recv(t, closed, "Close"); err != nil {
				t.Fatal(err)
			}
			if h := handled.Load(); h != 1 {
				t.Errorf("Handler called %d times, want 1", h)
			}
			if k := confirmations.Load(); k != 0 {
				t.Errorf("%d confirmations sent, want 0", k)
			}
			recv(t, warned, "the Warn entry for the dropped ASDUs")
			// The logger shares mu: settle it before taking mu.
			lane.Settle()
			mu.Lock()
			if len(dropped) != n {
				t.Fatalf("%d ASDUs reported dropped, want %d: %+v", len(dropped), n, dropped)
			}
			seen := map[asdu.IOA]bool{}
			for _, ev := range dropped {
				if ev.Type != asdu.C_SC_NA_1 || ev.Cause != asdu.CauseActivation || !errors.Is(ev.Err, iec101.ErrClosed) {
					t.Errorf("dropped event %+v, want C_SC_NA_1 act with ErrClosed", ev)
				}
				seen[ev.IOA] = true
			}
			for i := 1; i <= n; i++ {
				if !seen[first+asdu.IOA(i)] {
					t.Errorf("command %d not reported dropped", first+asdu.IOA(i))
				}
			}
			if k := strings.Count(logs.String(), "ASDUs dropped at close"); k != 1 {
				t.Errorf("%d Warn entries for the dropped ASDUs, want 1:\n%s", k, logs.String())
			}
			mu.Unlock()
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
			check()
		})
	}
}

// TestServerSendAfterTheTransportFailed: once the transport failed under
// the server, without Close, Send returns an error wrapping ErrClosed
// instead of queuing for a station that sends nothing any more. Before,
// it returned nil.
func TestServerSendAfterTheTransportFailed(t *testing.T) {
	for _, mode := range modes {
		t.Run(mode.String(), func(t *testing.T) {
			check := leakcheck.Check(t)
			c, s, _, _ := stations(t, mode, nil)
			ev := asdu.New(asdu.CauseSpontaneous, ca, asdu.SinglePoint{IOA: 1, Value: true})
			// The client closes its end: the line fails under the server.
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
			recv(t, s.Done(), "the server to stop")
			if err := s.Send(ev); !errors.Is(err, iec101.ErrClosed) {
				t.Errorf("Send after the transport failed = %v, want ErrClosed", err)
			}
			_ = s.Close()
			check()
		})
	}
}
