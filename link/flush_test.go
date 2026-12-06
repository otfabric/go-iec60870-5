// SPDX-License-Identifier: MIT

package link

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/internal/lane"
	"github.com/otfabric/go-iec60870-5/internal/logx"
)

// heldLogger holds its first Errorf until release, calling flush (when
// set) before, and counts the entries.
type heldLogger struct {
	iec60870.Logger
	once    sync.Once
	entered chan struct{}
	release chan struct{}
	flush   func(context.Context) error
	flushed chan error
	entries atomic.Int64
}

func (l *heldLogger) Errorf(string, ...any) {
	l.entries.Add(1)
	l.once.Do(func() {
		if l.flush != nil {
			l.flushed <- l.flush(context.Background())
		}
		close(l.entered)
		<-l.release
	})
}

// FlushLogEntries of each link station waits for the entries queued
// before it: context.DeadlineExceeded while its Logger is held, nil after
// the release with every entry written that was not dropped past the
// lane's bound and counted in DroppedLogEntries. Called from the Logger, it
// returns iec60870.ErrFlushFromObserver at once.
func TestFlushLogEntries(t *testing.T) {
	for _, kind := range []string{"primary", "secondary", "balanced"} {
		t.Run(kind, func(t *testing.T) {
			l := &heldLogger{Logger: iec60870.NopLogger(), entered: make(chan struct{}),
				release: make(chan struct{}), flushed: make(chan error, 1)}
			p := &port{log: logx.New(l, "link")}
			var flush func(context.Context) error
			var dropped func() uint64
			switch kind {
			case "primary":
				flush, dropped = (&Primary{p: p}).FlushLogEntries, (&Primary{p: p}).DroppedLogEntries
			case "secondary":
				flush, dropped = (&Secondary{p: p}).FlushLogEntries, (&Secondary{p: p}).DroppedLogEntries
			default:
				flush, dropped = (&Balanced{p: p}).FlushLogEntries, (&Balanced{p: p}).DroppedLogEntries
			}
			l.flush = flush
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := flush(ctx); err != nil {
				t.Errorf("FlushLogEntries with nothing queued = %v", err)
			}
			p.log.Error("first")
			p.log.Error("second")
			<-l.entered
			if err := <-l.flushed; !errors.Is(err, iec60870.ErrFlushFromObserver) {
				t.Errorf("FlushLogEntries from the Logger = %v, want ErrFlushFromObserver", err)
			}
			short, scancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			err := flush(short)
			scancel()
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("FlushLogEntries with the Logger held = %v, want context.DeadlineExceeded", err)
			}
			// The second entry and lane.Length more: one past the bound.
			for range lane.Length {
				p.log.Error("flood")
			}
			if d := dropped(); d != 1 {
				t.Errorf("DroppedLogEntries = %d with the Logger held, want 1", d)
			}
			close(l.release)
			if err := flush(ctx); err != nil {
				t.Errorf("FlushLogEntries after the release = %v", err)
			}
			if n := l.entries.Load(); n != 1+lane.Length {
				t.Errorf("%d entries written after the Flush, want %d", n, 1+lane.Length)
			}
			if d := dropped(); d != 1 {
				t.Errorf("DroppedLogEntries = %d after the Flush, want 1", d)
			}
		})
	}
}
