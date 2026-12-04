// SPDX-License-Identifier: MIT

package server

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/iec103"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
)

// C11: Shutdown stops waiting for a callback that does not return when its
// context ends, and counts it; with nothing held it returns what Close
// returns. The held callback is OnState for StateClosed, which the close
// itself calls. Goroutines are checked after it is released.
func TestC11ShutdownAbandonsAHeldCallback(t *testing.T) {
	t.Cleanup(leakcheck.Check(t))
	for _, hold := range []bool{false, true} {
		a, b := net.Pipe()
		entered, release := make(chan struct{}), make(chan struct{})
		x, err := New(b, Config{LinkAddr: 3, Fun: 128, OnState: func(st iec103.State, _ error) {
			if hold && st == iec103.StateClosed {
				close(entered)
				<-release
			}
		}})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- x.Shutdown(ctx) }()
		if !hold {
			if err := <-done; err != nil {
				t.Errorf("Shutdown with nothing held: %v", err)
			}
			cancel()
			_ = a.Close()
			continue
		}
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("OnState(StateClosed) not called")
		}
		cancel()
		err = <-done
		var se *iec60870.ShutdownError
		if !errors.As(err, &se) || se.Running != 1 || !errors.Is(err, context.Canceled) {
			t.Errorf("Shutdown with OnState held = %v, want a ShutdownError counting 1", err)
		}
		close(release)
		_ = a.Close()
	}
}

// closeHows are the two ways to close a station in the tests of a callback
// that closes it: Close, and Shutdown without a deadline, which returns at
// once from a callback as Close does.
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
