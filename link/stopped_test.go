// SPDX-License-Identifier: MIT

package link

import (
	"io"
	"net"
	"testing"

	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
)

type shutdowner interface {
	Close() error
	Shutdown() error
}

// Shutdown stops the station without waiting; OnStopped is called once,
// when its goroutines have ended, and Close and Shutdown called from it
// return at once. Close after it returns too.
func TestShutdownAndOnStopped(t *testing.T) {
	starts := []struct {
		name  string
		start func(t *testing.T, rw io.ReadWriter, cfg Config) shutdowner
	}{
		{"primary", func(t *testing.T, rw io.ReadWriter, cfg Config) shutdowner {
			pr, err := NewPrimary(rw, cfg)
			if err != nil {
				t.Fatal(err)
			}
			return pr
		}},
		{"secondary", func(t *testing.T, rw io.ReadWriter, cfg Config) shutdowner {
			s, err := NewSecondary(rw, cfg, 1, &station{})
			if err != nil {
				t.Fatal(err)
			}
			return s
		}},
		{"balanced", func(t *testing.T, rw io.ReadWriter, cfg Config) shutdowner {
			b, err := NewBalanced(rw, cfg, BalancedConfig{Addr: 1, Remote: 2}, &balancedStation{})
			if err != nil {
				t.Fatal(err)
			}
			return b
		}},
	}
	for _, k := range starts {
		t.Run(k.name, func(t *testing.T) {
			check := leakcheck.Check(t)
			a, b := net.Pipe()
			defer func() { _ = b.Close() }()
			stopped := make(chan struct{})
			calls := 0
			var st shutdowner
			cfg := fast
			cfg.OnStopped = func() {
				calls++
				if err := st.Shutdown(); err != nil {
					t.Errorf("Shutdown from OnStopped: %v", err)
				}
				if err := st.Close(); err != nil {
					t.Errorf("Close from OnStopped: %v", err)
				}
				close(stopped)
			}
			st = k.start(t, a, cfg)
			if err := st.Shutdown(); err != nil {
				t.Fatalf("Shutdown: %v", err)
			}
			<-stopped
			if err := st.Close(); err != nil {
				t.Fatalf("Close after Shutdown: %v", err)
			}
			if calls != 1 {
				t.Errorf("OnStopped called %d times, want 1", calls)
			}
			check()
		})
	}
}
