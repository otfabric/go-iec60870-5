// SPDX-License-Identifier: MIT

package client_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"
	iec104 "github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/client"
	"github.com/otfabric/go-iec60870-5/iec104/internal/testutil"
	"github.com/otfabric/go-iec60870-5/iec104/server"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
)

// holdDisconnected returns a state handler that holds its first
// "disconnected" while hold is set, closing entered.
func holdDisconnected(hold bool, entered, release chan struct{}) func(iec104.State, error) {
	var once sync.Once
	return func(s iec104.State, _ error) {
		if hold && s == iec104.StateDisconnected {
			once.Do(func() { close(entered); <-release })
		}
	}
}

// shutdownHeld runs shutdown, waits for entered when held, ends its
// context and checks the result: nil when nothing was held, a
// ShutdownError counting one callback otherwise.
func shutdownHeld(t *testing.T, hold bool, entered, release chan struct{}, shutdown func(context.Context) error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- shutdown(ctx) }()
	if !hold {
		if err := <-done; err != nil {
			t.Errorf("Shutdown with nothing held: %v", err)
		}
		return
	}
	select {
	case <-entered:
	case <-time.After(guard):
		t.Fatal("the state handler was not told")
	}
	cancel()
	err := <-done
	var se *iec60870.ShutdownError
	if !errors.As(err, &se) || se.Running != 1 || !errors.Is(err, context.Canceled) {
		t.Errorf("Shutdown with the state handler held = %v, want a ShutdownError counting 1", err)
	}
	close(release)
}

// C11: Client.Shutdown stops waiting for a state handler that does not
// return when its context ends, and counts it.
func TestC11ClientShutdownAbandonsAHeldCallback(t *testing.T) {
	t.Cleanup(leakcheck.Check(t))
	st := newStation(t)
	for _, hold := range []bool{false, true} {
		entered, release := make(chan struct{}), make(chan struct{})
		c, err := client.New(st.addr, client.WithParams(testutil.Params()),
			client.WithStateHandler(holdDisconnected(hold, entered, release)))
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Connect(context.Background()); err != nil {
			t.Fatal(err)
		}
		shutdownHeld(t, hold, entered, release, c.Shutdown)
		_ = c.Close()
	}
}

// C11: Group.Shutdown counts the callbacks of its connections.
func TestC11GroupShutdownAbandonsAHeldCallback(t *testing.T) {
	t.Cleanup(leakcheck.Check(t))
	a := orderingServe(t, server.HandlerFunc(confirming))
	for _, hold := range []bool{false, true} {
		entered, release := make(chan struct{}), make(chan struct{})
		g, err := client.NewGroup([]string{a}, client.WithParams(testutil.Params()),
			client.WithStateHandler(holdDisconnected(hold, entered, release)))
		if err != nil {
			t.Fatal(err)
		}
		if err := g.Connect(context.Background()); err != nil {
			t.Fatal(err)
		}
		shutdownHeld(t, hold, entered, release, g.Shutdown)
		_ = g.Close()
	}
}

// closeHows are the two ways to close in the tests of a callback that
// closes: Close, and Shutdown without a deadline, which returns at once
// from a callback as Close does.
var closeHows = []string{"Close", "Shutdown"}

// closeBy closes x the way how names.
func closeBy(how string, x interface {
	Close() error
	Shutdown(context.Context) error
}) error {
	if how == "Shutdown" {
		return x.Shutdown(context.Background())
	}
	return x.Close()
}
