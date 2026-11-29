// SPDX-License-Identifier: MIT

package link

import (
	"context"
	"errors"
	"runtime"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/ft12"
)

// goexitStation ends the reader's goroutine on the first user data.
type goexitStation struct{ station }

func (*goexitStation) UserData([]byte, bool) bool { runtime.Goexit(); return true }

func stopped(t *testing.T, done <-chan struct{}, errf func() error) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("station not stopped")
	}
	if err := errf(); !errors.Is(err, ErrCallbackExited) || !errors.Is(err, ErrClosed) {
		t.Fatalf("Err = %v, want ErrClosed wrapping ErrCallbackExited", err)
	}
}

// A callback on the reader that ends its goroutine (runtime.Goexit) stops
// the station with ErrCallbackExited instead of leaving it without one.
func TestReaderCallbackGoexit(t *testing.T) {
	pr, se := pair(t, fast, 7, &goexitStation{})
	ctx := context.Background()
	if _, err := pr.Init(ctx, 7); err != nil {
		t.Fatal(err)
	}
	_, _ = pr.SendConfirm(ctx, 7, []byte{1})
	stopped(t, se.Done(), se.Err)
}

// So does OnFrame on the writer's goroutine.
func TestWriterCallbackGoexit(t *testing.T) {
	cfg := fast
	cfg.OnFrame = func(tx bool, _ ft12.Frame) {
		if tx {
			runtime.Goexit()
		}
	}
	pr, se := pair(t, cfg, 7, &station{})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, _ = pr.Init(ctx, 7)
	stopped(t, pr.Done(), pr.Err)
	_ = se.Close()
}
