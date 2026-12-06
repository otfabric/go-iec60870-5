// SPDX-License-Identifier: MIT

package e2e

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/iec101"
	"github.com/otfabric/go-iec60870-5/iec101/client"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
)

// FlushObservations of the client and of the controlled station returns
// nil once nothing is queued, and nothing was dropped, in both modes.
func TestFlushObservations(t *testing.T) {
	for _, mode := range []iec101.Mode{iec101.ModeUnbalanced, iec101.ModeBalanced} {
		t.Run(mode.String(), func(t *testing.T) {
			r := start(t, params(mode), nil)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := r.c.FlushObservations(ctx); err != nil {
				t.Errorf("client FlushObservations = %v", err)
			}
			if err := r.s.FlushObservations(ctx); err != nil {
				t.Errorf("server FlushObservations = %v", err)
			}
			for name, d := range map[string]uint64{
				"client DroppedObservations": r.c.DroppedObservations(), "client DroppedSecurityLogEntries": r.c.DroppedSecurityLogEntries(),
				"server DroppedObservations": r.s.DroppedObservations(), "server DroppedSecurityLogEntries": r.s.DroppedSecurityLogEntries(),
			} {
				if d != 0 {
					t.Errorf("%s = %d, want 0", name, d)
				}
			}
		})
	}
}

// FlushObservations of the balanced client works after Close: while its
// Logger is held on the entry of an undecodable ASDU, with a second entry
// queued behind it, a Flush with a short context returns
// context.DeadlineExceeded; after the release a Flush returns nil and the
// second entry was written. Called from the Logger, it returns
// iec60870.ErrFlushFromObserver at once.
func TestFlushObservationsAfterCloseOfASerialClient(t *testing.T) {
	leakcheck.Bubble(t, 30*time.Second, func(t *testing.T) {
		var once sync.Once
		var cp atomic.Pointer[client.Client]
		var warned atomic.Int64
		entered, release, fromLogger := make(chan struct{}), make(chan struct{}), make(chan error, 1)
		c, peer := balancedWithLogger(t, warnLogger{warn: func(f string) {
			if strings.Contains(f, "undecodable") {
				warned.Add(1)
				once.Do(func() {
					fromLogger <- cp.Load().FlushObservations(context.Background())
					close(entered)
					<-release
				})
			}
		}})
		cp.Store(c)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		for range 2 {
			if err := peer.Send(ctx, []byte{0xFF}); err != nil {
				t.Fatalf("undecodable user data: %v", err)
			}
		}
		<-entered
		if err := <-fromLogger; !errors.Is(err, iec60870.ErrFlushFromObserver) {
			t.Errorf("FlushObservations from the Logger = %v, want ErrFlushFromObserver", err)
		}
		if err := c.Close(); err != nil {
			t.Errorf("Close with the Logger held: %v", err)
		}
		short, scancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		err := c.FlushObservations(short)
		scancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("FlushObservations after Close, with the Logger held = %v, want context.DeadlineExceeded", err)
		}
		close(release)
		if err := c.FlushObservations(ctx); err != nil {
			t.Errorf("FlushObservations after Close and the release = %v, want nil", err)
		}
		if n := warned.Load(); n != 2 {
			t.Errorf("%d entries of undecodable user data written after the Flush, want 2", n)
		}
		_ = peer.Close()
	})
}
