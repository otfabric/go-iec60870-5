// SPDX-License-Identifier: MIT

package server_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/asdu"
	iec104 "github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/iec104/client"
	"github.com/otfabric/go-iec60870-5/iec104/internal/testutil"
	"github.com/otfabric/go-iec60870-5/iec104/server"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
)

// C11: Server.Shutdown stops waiting for a session's state handler that
// does not return when its context ends, and counts it; with nothing held
// it returns what Close returns.
func TestC11ServerShutdownAbandonsAHeldCallback(t *testing.T) {
	t.Cleanup(leakcheck.Check(t))
	for _, hold := range []bool{false, true} {
		entered, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		srv := newServer(t, server.WithParams(testutil.Params()),
			server.WithStateHandler(func(_ *server.Session, s iec104.State, _ error) {
				if hold && s == iec104.StateDisconnected {
					once.Do(func() { close(entered); <-release })
				}
			}))
		c, err := client.Dial(context.Background(), listen(t, srv), client.WithParams(testutil.Params()))
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- srv.Shutdown(ctx) }()
		if hold {
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("the state handler was not told")
			}
			cancel()
			err := <-done
			var se *iec60870.ShutdownError
			if !errors.As(err, &se) || se.Running != 1 || !errors.Is(err, context.Canceled) {
				t.Errorf("Shutdown with the state handler held = %v, want a ShutdownError counting 1", err)
			}
			close(release)
		} else if err := <-done; err != nil {
			t.Errorf("Shutdown with nothing held: %v", err)
		}
		cancel()
		_ = c.Close()
		_ = srv.Close()
	}
}

// C11: a Handler that does not return is counted by Server.Shutdown,
// which stops waiting for it when its context ends.
func TestC11ServerShutdownCountsAHeldHandler(t *testing.T) {
	t.Cleanup(leakcheck.Check(t))
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	srv, addr := serve(t, server.HandlerFunc(func(*server.Session, *asdu.ASDU) {
		once.Do(func() { close(entered); <-release })
	}))
	c, err := client.Dial(context.Background(), addr, client.WithParams(testutil.Params()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if err := c.Send(context.Background(), asdu.New(asdu.CauseActivation, 1, asdu.SingleCommand{IOA: 1, Value: true})); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the Handler was not called")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err = srv.Shutdown(ctx)
	var se *iec60870.ShutdownError
	if !errors.As(err, &se) || se.Running != 1 || !errors.Is(err, context.Canceled) {
		t.Errorf("Shutdown with the Handler held = %v, want a ShutdownError counting 1", err)
	}
	close(release)
	if err := srv.Close(); err != nil {
		t.Errorf("Close after the Handler returned: %v", err)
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
