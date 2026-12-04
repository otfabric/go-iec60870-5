// SPDX-License-Identifier: MIT

package e2e

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-iec60870-5/iec102"
	"github.com/otfabric/go-iec60870-5/iec102/client"
	"github.com/otfabric/go-iec60870-5/iec102/server"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
	"github.com/otfabric/go-iec60870-5/link"
)

// C11 (concurrency.md): Shutdown with an ended context, or Close from the
// callback itself, returns while OnState(StateUp) is held, and leaves
// exactly that callback's goroutine: no goroutine of the station, of its
// link or of the close remains. After the callback returns none is left.
// The other station is the peer and is closed by the test.
func TestC11ServerLeavesOnlyTheHeldCallback(t *testing.T) { c11Matrix(t, true) }

// TestC11ClientLeavesOnlyTheHeldCallback is the same for the client.
func TestC11ClientLeavesOnlyTheHeldCallback(t *testing.T) { c11Matrix(t, false) }

func c11Matrix(t *testing.T, serverHeld bool) {
	for _, how := range leakcheck.Ways {
		t.Run(how, func(t *testing.T) {
			leakcheck.Bubble(t, 30*time.Second, func(t *testing.T) { c11(t, how, serverHeld) })
		})
	}
}

func c11(t *testing.T, how string, serverHeld bool) {
	before := leakcheck.Take()
	h := leakcheck.NewHeld(t, how)
	hold := func(st iec102.State, _ error) {
		if st == iec102.StateUp {
			h.Enter()
		}
	}
	scfg := server.Config{LinkAddr: linkAddr, CommonAddr: commonAddr, Store: server.NewStore()}
	ccfg := client.Config{LinkAddr: linkAddr, CommonAddr: commonAddr}
	if serverHeld {
		scfg.OnState = hold
	} else {
		ccfg.OnState = hold
	}
	a, b := net.Pipe()
	s, err := server.New(b, scfg)
	if err != nil {
		t.Fatal(err)
	}
	c, err := client.New(a, ccfg)
	if err != nil {
		t.Fatal(err)
	}
	// The client initializes the link when asked to; Init returns once
	// the client is closed, before the goroutines are checked.
	go func() { _ = c.Init(context.Background()) }()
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
	leakcheck.Bubble(t, 30*time.Second, func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		a, b := net.Pipe()
		s, err := server.New(b, server.Config{LinkAddr: linkAddr, CommonAddr: commonAddr, Store: server.NewStore()})
		if err != nil {
			t.Fatal(err)
		}
		c, err := client.New(a, client.Config{LinkAddr: linkAddr, CommonAddr: commonAddr, OnState: func(st iec102.State, _ error) {
			if st == iec102.StateUp {
				once.Do(func() { close(entered); <-release })
			}
		}})
		if err != nil {
			t.Fatal(err)
		}
		initDone := make(chan error, 1)
		go func() { initDone <- c.Init(context.Background()) }()
		<-entered
		synctest.Wait()
		if c.State() != iec102.StateUp || s.State() != iec102.StateUp {
			t.Errorf("states %v (client) and %v (server) while OnState is held, want up", c.State(), s.State())
		}
		close(release)
		if err := <-initDone; err != nil {
			t.Errorf("Init: %v", err)
		}
		synctest.Wait()
		if c.State() != iec102.StateUp {
			t.Errorf("client state %v after OnState returned, want up", c.State())
		}
		if err := c.Close(); err != nil {
			t.Error(err)
		}
		_ = s.Close()
	})
}

// C3 (concurrency.md): the callbacks of each station call the other
// station, and their own, at the same time: no lock-order inversion (a
// deadlock ends the bubble), and the link comes up on both sides.
func TestC3CallbacksCallTheOtherStation(t *testing.T) {
	leakcheck.Bubble(t, 30*time.Second, func(t *testing.T) {
		var s *server.Server
		var c *client.Client
		ready := make(chan struct{})
		up := make(chan struct{}, 2)

		a, b := net.Pipe()
		var err error
		s, err = server.New(b, server.Config{LinkAddr: linkAddr, CommonAddr: commonAddr, Store: server.NewStore(), OnState: func(st iec102.State, _ error) {
			if st == iec102.StateUp {
				<-ready
				_ = c.State()
				_ = s.State()
				up <- struct{}{}
			}
		}})
		if err != nil {
			t.Fatal(err)
		}
		c, err = client.New(a, client.Config{LinkAddr: linkAddr, CommonAddr: commonAddr, OnState: func(st iec102.State, _ error) {
			if st == iec102.StateUp {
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
		if err := c.Init(context.Background()); err != nil {
			t.Fatal(err)
		}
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

// The application's link.Config.OnStopped is called once for each
// station, when its link has stopped, before the close completes.
func TestLinkOnStoppedOfBothStations(t *testing.T) {
	leakcheck.Bubble(t, 30*time.Second, func(t *testing.T) {
		var sStopped, cStopped atomic.Int32

		a, b := net.Pipe()
		s, err := server.New(b, server.Config{LinkAddr: linkAddr, CommonAddr: commonAddr, Store: server.NewStore(), Link: link.Config{OnStopped: func() { sStopped.Add(1) }}})
		if err != nil {
			t.Fatal(err)
		}
		c, err := client.New(a, client.Config{LinkAddr: linkAddr, CommonAddr: commonAddr, Link: link.Config{OnStopped: func() { cStopped.Add(1) }}})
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
