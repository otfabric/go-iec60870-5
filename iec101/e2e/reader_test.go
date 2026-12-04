// SPDX-License-Identifier: MIT

package e2e

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec101"
	"github.com/otfabric/go-iec60870-5/iec101/client"
	"github.com/otfabric/go-iec60870-5/iec101/server"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
)

// TestC1OnStateUpDoesNotHoldTheLink (row C1 of the callback matrix): in
// unbalanced transmission the server's OnState for StateUp blocks. The
// reset of remote link is acknowledged all the same, the link answers the
// controlling station's user data, and the Handler gets that data only
// after OnState returned. Before, OnState ran on the link's reader under
// the lock of the secondary station: nothing was answered until it
// returned.
func TestC1OnStateUpDoesNotHoldTheLink(t *testing.T) {
	check := leakcheck.Check(t)
	release := make(chan struct{})
	var stateDone atomic.Bool
	handled := make(chan bool, 1)
	c, s, _, _ := stations(t, iec101.ModeUnbalanced, func(_ *client.Config, sc *server.Config) {
		sc.NoEndOfInit = true
		sc.OnState = func(st iec101.State, _ error) {
			if st == iec101.StateUp {
				<-release
				stateDone.Store(true)
			}
		}
		sc.Handler = server.HandlerFunc(func(*server.Server, *asdu.ASDU) {
			select {
			case handled <- stateDone.Load():
			default:
			}
		})
	}) // returns once the client's link is up: the reset was acknowledged
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	if err := c.Send(ctx, asdu.New(asdu.CauseActivation, ca, asdu.SingleCommand{IOA: 500, Select: true})); err != nil {
		t.Fatalf("Send while OnState(StateUp) blocks: %v", err)
	}
	if st := s.State(); st != iec101.StateUp {
		t.Errorf("State = %v, want up", st)
	}
	close(release)
	if after := recv(t, handled, "the Handler"); !after {
		t.Error("the Handler ran before OnState(StateUp) returned")
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	check()
}

// TestC1UndecodableObserverDoesNotHoldTheLink (row C1): OnRequest blocks
// when it is told of an ASDU that did not decode. The link goes on
// acknowledging the controlling station's user data. Before, OnRequest
// ran for such an ASDU on the link's reader, under the lock of the
// secondary station in unbalanced transmission: nothing was answered
// until it returned.
func TestC1UndecodableObserverDoesNotHoldTheLink(t *testing.T) {
	for _, mode := range modes {
		t.Run(mode.String(), func(t *testing.T) {
			check := leakcheck.Check(t)
			release := make(chan struct{})
			var once sync.Once
			told := make(chan struct{})
			c, s, _, _ := stations(t, mode, func(_ *client.Config, sc *server.Config) {
				sc.NoEndOfInit = true
				sc.OnRequest = func(ev server.RequestEvent) {
					if ev.Outcome == server.OutcomeUndecodable {
						once.Do(func() { close(told) })
						<-release
					}
				}
			})
			ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
			defer cancel()
			bad := &asdu.ASDU{Type: asdu.C_SC_NA_1, Cause: asdu.CauseActivation, CommonAddr: ca, Raw: make([]byte, 9), RawCount: 1}
			if err := c.Send(ctx, bad); err != nil {
				t.Fatalf("Send of an undecodable ASDU: %v", err)
			}
			recv(t, told, "OnRequest for the undecodable ASDU")
			if err := c.Send(ctx, asdu.New(asdu.CauseActivation, ca, asdu.SingleCommand{IOA: 500, Select: true})); err != nil {
				t.Fatalf("Send while OnRequest blocks: %v", err)
			}
			close(release)
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			check()
		})
	}
}
