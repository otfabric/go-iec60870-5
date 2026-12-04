// SPDX-License-Identifier: MIT

package link

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/otfabric/go-iec60870-5/ft12"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
)

// panicLine is a transport whose Read or Write panics, as an application's
// transport may.
type panicLine struct {
	*stalledLine
	read, write bool
}

func (l panicLine) Read(b []byte) (int, error) {
	if l.read {
		panic("transport read panicked")
	}
	return l.stalledLine.Read(b)
}

func (l panicLine) Write(b []byte) (int, error) {
	if l.write {
		panic("transport write panicked")
	}
	return l.stalledLine.Write(b)
}

func (l panicLine) Close() error { l.free(); return nil }

// TestC10TransportThatPanics: a Read or Write of the application's
// transport that panics stops the station, as a callback that does not
// return normally does: Done is closed and Err wraps ErrClosed and names
// the call, the process goes on and Close returns. Before, the panic
// ended the process.
func TestC10TransportThatPanics(t *testing.T) {
	for _, tc := range []struct {
		name        string
		read, write bool
	}{
		{"Read", true, false},
		{"Write", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check := leakcheck.Check(t)
			pr, err := NewPrimary(panicLine{newStalledLine(), tc.read, tc.write}, fast)
			if err != nil {
				t.Fatal(err)
			}
			if tc.write {
				_ = pr.p.write(context.Background(), ft12.Frame{Kind: ft12.KindSingle})
			}
			recv(t, pr.Done(), "the station to stop")
			if err := pr.Err(); !errors.Is(err, ErrClosed) || !strings.Contains(err.Error(), "transport "+tc.name) {
				t.Errorf("Err = %v, want ErrClosed naming transport %s", err, tc.name)
			}
			if err := pr.Close(); err != nil {
				t.Fatal(err)
			}
			check()
		})
	}
}

// TestC4CloseWhileOnFrameReportsASentFrame: OnFrame for a sent frame runs
// with no lock of the station held. On a transport that is not an
// io.Closer, a Close from another goroutine while it runs returns without
// waiting for it, and the frame is not written. Before, OnFrame ran under
// the lock that Close takes, and Close waited for it.
func TestC4CloseWhileOnFrameReportsASentFrame(t *testing.T) {
	check := leakcheck.Check(t)
	l := newStalledLine()
	in, release := make(chan struct{}), make(chan struct{})
	cfg := fast
	cfg.OnFrame = func(tx bool, _ ft12.Frame) {
		if tx {
			close(in)
			<-release
		}
	}
	pr, err := NewPrimary(l, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := pr.p.write(context.Background(), ft12.Frame{Kind: ft12.KindSingle}); err != nil {
		t.Fatal(err)
	}
	recv(t, in, "OnFrame for the sent frame")
	closed := make(chan error, 1)
	go func() { closed <- pr.Close() }()
	if err := recv(t, closed, "Close while OnFrame runs"); err != nil {
		t.Fatal(err)
	}
	close(release)
	l.free()
	recv(t, pr.Done(), "the reader to end")
	check()
	if n := l.writes.Load(); n != 0 {
		t.Errorf("%d writes, want 0: the frame was stopped by Close", n)
	}
}
