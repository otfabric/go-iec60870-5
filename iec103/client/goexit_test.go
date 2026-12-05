// SPDX-License-Identifier: MIT

package client

import (
	"errors"
	"runtime"
	"testing"

	"github.com/otfabric/go-iec60870-5/iec103"
	"github.com/otfabric/go-iec60870-5/iec103/server"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
)

// Row C10 of the callback matrix (TESTING.md): a Handler or OnState that
// ends its goroutine with runtime.Goexit stops the client, as a panic
// does. Before, the goroutine ended and the client went on without it:
// Done stayed open and Err was nil.
func TestC10CallbackGoexitStopsTheClient(t *testing.T) {
	for _, name := range []string{"Handler", "OnState", "OnEnded"} {
		t.Run(name, func(t *testing.T) {
			// Registered first, so it runs after the cleanups of the
			// stations: no goroutine is left once they are closed.
			t.Cleanup(leakcheck.Check(t))
			var cfg Config
			switch name {
			case "Handler":
				// The general interrogation after initialization brings
				// the first ASDUs to the Handler.
				cfg.Handler = func(*iec103.ASDU) { runtime.Goexit() }
			case "OnEnded":
				endedSoon(&cfg, func(Ended) { runtime.Goexit() })
			default:
				cfg.OnState = func(s iec103.State, _ error) {
					if s == iec103.StateUp {
						runtime.Goexit()
					}
				}
			}
			c, _ := pair(t, cfg, server.Config{})
			if name == "OnEnded" {
				provokeEnded(t, c)
			}
			within(t, c.Done(), "the client to stop")
			if err := c.Err(); !errors.Is(err, iec103.ErrClosed) || !errors.Is(err, iec103.ErrCallbackExited) {
				t.Errorf("Err = %v, want ErrClosed and ErrCallbackExited", err)
			}
			if err := c.Close(); err != nil {
				t.Errorf("Close = %v", err)
			}
		})
	}
}
