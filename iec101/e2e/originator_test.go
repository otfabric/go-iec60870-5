// SPDX-License-Identifier: MIT

package e2e

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec101"
	"github.com/otfabric/go-iec60870-5/iec101/client"
	"github.com/otfabric/go-iec60870-5/iec101/server"
)

// originators records the originator address of every ASDU the station
// receives, and answers as the station of e2e_test.go does.
type originators struct {
	station
	mu   sync.Mutex
	seen []uint8
}

func (o *originators) HandleASDU(s *server.Server, a *asdu.ASDU) {
	o.mu.Lock()
	o.seen = append(o.seen, a.Originator)
	o.mu.Unlock()
	o.station.HandleASDU(s, a)
}

// With a two-octet cause of transmission (IEC 60870-5-101:2003 7.2.3) the
// requests carry Config.Originator, and so does an ASDU given to Send
// without an originator of its own; one with its own keeps it.
func TestRequestsCarryTheOriginator(t *testing.T) {
	for _, mode := range []iec101.Mode{iec101.ModeUnbalanced, iec101.ModeBalanced} {
		t.Run(mode.String(), func(t *testing.T) {
			p := params(mode)
			p.ASDU.CauseSize = 2
			a, b := net.Pipe()
			st := &originators{}
			s, err := server.New(b, server.Config{Params: p, LinkAddr: 3, Remote: 1, CommonAddr: ca, Handler: st, RetryInterval: 50 * time.Millisecond})
			if err != nil {
				t.Fatal(err)
			}
			c, err := client.New(a, client.Config{Params: p, LinkAddr: 3, OwnAddr: 1, Originator: 7,
				PollInterval: 10 * time.Millisecond, RetryInterval: 50 * time.Millisecond, TestInterval: 50 * time.Millisecond})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = c.Close(); _ = s.Close() })
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := c.WaitUp(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Interrogate(ctx, ca, asdu.QOIStation); err != nil {
				t.Fatalf("interrogation: %v", err)
			}
			if err := c.ClockSync(ctx, ca, time.Now()); err != nil {
				t.Fatalf("clock synchronization: %v", err)
			}
			own := asdu.New(asdu.CauseActivation, ca, asdu.TestCommand{})
			if err := c.Send(ctx, own); err != nil {
				t.Fatalf("send: %v", err)
			}
			if own.Originator != 0 {
				t.Errorf("Send changed the caller's ASDU: originator %d", own.Originator)
			}
			mine := asdu.New(asdu.CauseActivation, ca, asdu.TestCommand{})
			mine.Originator = 9
			if err := c.Send(ctx, mine); err != nil {
				t.Fatalf("send: %v", err)
			}
			deadline := time.Now().Add(5 * time.Second)
			for {
				st.mu.Lock()
				seen := append([]uint8(nil), st.seen...)
				st.mu.Unlock()
				if len(seen) >= 4 {
					want := []uint8{7, 7, 7, 9}
					for i, w := range want {
						if seen[i] != w {
							t.Fatalf("originators %v, want %v", seen, want)
						}
					}
					return
				}
				if time.Now().After(deadline) {
					t.Fatalf("the station received %d ASDUs: %v", len(seen), seen)
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
}
