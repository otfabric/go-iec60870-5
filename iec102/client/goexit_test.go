// SPDX-License-Identifier: MIT

package client

import (
	"errors"
	"runtime"
	"testing"

	"github.com/otfabric/go-iec60870-5/iec102"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
)

// Row C10 of the callback matrix (TESTING.md): a Handler or OnState that
// ends its goroutine with runtime.Goexit stops the client, as a panic
// does. Before, the goroutine ended and the client went on without it:
// Done stayed open, Err was nil and the Handler was never called again.
func TestC10CallbackGoexitStopsTheClient(t *testing.T) {
	foreign := func(t *testing.T) []byte {
		return enc(t, iec102.New(iec102.CauseSpontaneous, 2, 0, iec102.Raw{Data: []byte{1}}))
	}
	for _, tc := range []struct {
		name string
		mod  func(*Config)
	}{
		{"Handler", func(cfg *Config) { cfg.Handler = func(*iec102.ASDU) { runtime.Goexit() } }},
		{"OnState", func(cfg *Config) {
			cfg.OnState = func(s iec102.State, _ error) {
				if s == iec102.StateUp {
					runtime.Goexit()
				}
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Registered first, so it runs after the cleanups of the
			// stations: no goroutine is left once they are closed.
			t.Cleanup(leakcheck.Check(t))
			st := &station{answers: [][]byte{foreign(t)}} // never the answer
			c, _ := counted(t, st, tc.mod)
			_, _ = c.ReadTime(tctx(t))
			within(t, c.Done(), "the client to stop")
			if err := c.Err(); !errors.Is(err, iec102.ErrClosed) || !errors.Is(err, iec102.ErrCallbackExited) {
				t.Errorf("Err = %v, want ErrClosed and ErrCallbackExited", err)
			}
			if _, err := c.ReadTime(tctx(t)); !errors.Is(err, iec102.ErrClosed) {
				t.Errorf("ReadTime after the stop: %v, want ErrClosed", err)
			}
			if err := c.Close(); err != nil {
				t.Errorf("Close = %v", err)
			}
		})
	}
}
