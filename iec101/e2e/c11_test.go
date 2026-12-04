// SPDX-License-Identifier: MIT

package e2e

import (
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-iec60870-5/iec101"
	"github.com/otfabric/go-iec60870-5/iec101/client"
	"github.com/otfabric/go-iec60870-5/iec101/server"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
)

// C11 (concurrency.md): Shutdown with an ended context, or Close from the
// callback itself, returns while OnState(StateUp) is held, and leaves
// exactly that callback's goroutine: no goroutine of the station, of its
// link or of the close remains. After the callback returns none is left.
// The other station is the peer and is closed by the test.
func TestC11ServerLeavesOnlyTheHeldCallback(t *testing.T) {
	c11Matrix(t, true)
}

// TestC11ClientLeavesOnlyTheHeldCallback is the same for the client.
func TestC11ClientLeavesOnlyTheHeldCallback(t *testing.T) {
	c11Matrix(t, false)
}

func c11Matrix(t *testing.T, serverHeld bool) {
	for _, mode := range []iec101.Mode{iec101.ModeUnbalanced, iec101.ModeBalanced} {
		for _, how := range leakcheck.Ways {
			t.Run(mode.String()+"/"+how, func(t *testing.T) {
				leakcheck.Bubble(t, 30*time.Second, func(t *testing.T) { c11(t, mode, how, serverHeld) })
			})
		}
	}
}

func c11(t *testing.T, mode iec101.Mode, how string, serverHeld bool) {
	before := leakcheck.Take()
	p := iec101.DefaultParams()
	p.Mode = mode
	h := leakcheck.NewHeld(t, how)
	hold := func(st iec101.State, _ error) {
		if st == iec101.StateUp {
			h.Enter()
		}
	}
	var sOnState, cOnState func(iec101.State, error)
	if serverHeld {
		sOnState = hold
	} else {
		cOnState = hold
	}
	a, b := net.Pipe()
	s, err := server.New(b, server.Config{Params: p, LinkAddr: 3, Remote: 1, CommonAddr: ca, OnState: sOnState})
	if err != nil {
		t.Fatal(err)
	}
	c, err := client.New(a, client.Config{Params: p, LinkAddr: 3, OwnAddr: 1, OnState: cOnState})
	if err != nil {
		t.Fatal(err)
	}
	if serverHeld {
		h.Run(before, s, func() { _ = c.Close() })
	} else {
		h.Run(before, c, func() { _ = s.Close() })
	}
}

// C8 (concurrency.md): OnState held when the link comes up holds only its
// own goroutine. Both stations report StateUp meanwhile, and once it
// returns the stations stay up and close as without it.
func TestC8ClientOnStateHeldWhenTheLinkComesUp(t *testing.T) {
	for _, mode := range []iec101.Mode{iec101.ModeUnbalanced, iec101.ModeBalanced} {
		leakcheck.Bubble(t, 30*time.Second, func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			p := iec101.DefaultParams()
			p.Mode = mode
			a, b := net.Pipe()
			s, err := server.New(b, server.Config{Params: p, LinkAddr: 3, Remote: 1, CommonAddr: ca})
			if err != nil {
				t.Fatal(err)
			}
			c, err := client.New(a, client.Config{Params: p, LinkAddr: 3, OwnAddr: 1, OnState: func(st iec101.State, _ error) {
				if st == iec101.StateUp {
					once.Do(func() { close(entered); <-release })
				}
			}})
			if err != nil {
				t.Fatal(err)
			}
			<-entered
			synctest.Wait()
			if c.State() != iec101.StateUp || s.State() != iec101.StateUp {
				t.Errorf("states %v (client) and %v (server) while OnState is held, want up", c.State(), s.State())
			}
			close(release)
			synctest.Wait()
			if c.State() != iec101.StateUp {
				t.Errorf("client state %v after OnState returned, want up", c.State())
			}
			if err := c.Close(); err != nil {
				t.Error(err)
			}
			_ = s.Close()
		})
	}
}

// C3 (concurrency.md): the callbacks of each station call the other
// station, and their own, at the same time: no lock-order inversion (a
// deadlock ends the bubble), and the link comes up on both sides.
func TestC3CallbacksCallTheOtherStation(t *testing.T) {
	for _, mode := range []iec101.Mode{iec101.ModeUnbalanced, iec101.ModeBalanced} {
		leakcheck.Bubble(t, 30*time.Second, func(t *testing.T) {
			var s *server.Server
			var c *client.Client
			ready := make(chan struct{})
			up := make(chan struct{}, 2)
			p := iec101.DefaultParams()
			p.Mode = mode
			a, b := net.Pipe()
			var err error
			s, err = server.New(b, server.Config{Params: p, LinkAddr: 3, Remote: 1, CommonAddr: ca, OnState: func(st iec101.State, _ error) {
				if st == iec101.StateUp {
					<-ready
					_ = c.State()
					_ = s.State()
					up <- struct{}{}
				}
			}})
			if err != nil {
				t.Fatal(err)
			}
			c, err = client.New(a, client.Config{Params: p, LinkAddr: 3, OwnAddr: 1, OnState: func(st iec101.State, _ error) {
				if st == iec101.StateUp {
					<-ready
					_ = s.State()
					_ = c.State()
					up <- struct{}{}
				}
			}})
			if err != nil {
				t.Fatal(err)
			}
			close(ready)
			<-up
			<-up
			if err := c.Close(); err != nil {
				t.Error(err)
			}
			if err := s.Close(); err != nil {
				t.Error(err)
			}
		})
	}
}

// The application's link.Config.OnStopped is called once for each
// station, when its link has stopped, before the close completes.
func TestLinkOnStoppedOfBothStations(t *testing.T) {
	leakcheck.Bubble(t, 30*time.Second, func(t *testing.T) {
		var sStopped, cStopped atomic.Int32
		sp, cp := iec101.DefaultParams(), iec101.DefaultParams()
		sp.Link.OnStopped = func() { sStopped.Add(1) }
		cp.Link.OnStopped = func() { cStopped.Add(1) }
		a, b := net.Pipe()
		s, err := server.New(b, server.Config{Params: sp, LinkAddr: 3, Remote: 1, CommonAddr: ca})
		if err != nil {
			t.Fatal(err)
		}
		c, err := client.New(a, client.Config{Params: cp, LinkAddr: 3, OwnAddr: 1})
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Close(); err != nil {
			t.Error(err)
		}
		if err := s.Close(); err != nil {
			t.Error(err)
		}
		if sStopped.Load() != 1 || cStopped.Load() != 1 {
			t.Errorf("OnStopped called %d times (server) and %d (client), want 1 each", sStopped.Load(), cStopped.Load())
		}
	})
}
