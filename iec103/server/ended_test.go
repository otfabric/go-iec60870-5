// SPDX-License-Identifier: MIT

package server

import (
	"errors"
	"testing"

	"github.com/otfabric/go-iec60870-5/iec103"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
	"github.com/otfabric/go-iec60870-5/internal/testutil/serialline"
)

// TestSendAfterTheTransportFailed: once the transport failed under the
// server, without Close, Send returns an error wrapping ErrClosed instead
// of queuing for a station that sends nothing any more. Before, it
// returned nil.
func TestSendAfterTheTransportFailed(t *testing.T) {
	check := leakcheck.Check(t)
	a, b := serialline.Pair()
	s, err := New(a, Config{LinkAddr: 3, Fun: 128})
	if err != nil {
		t.Fatal(err)
	}
	ev := iec103.New(iec103.CauseGI, 3, iec103.FunGlobal, iec103.InfGIEnd, iec103.GIInit{SCN: 1})
	if err := s.Send(ev, Class1); err != nil {
		t.Fatalf("Send while the server runs: %v", err)
	}
	_ = b.Close() // the line fails under the server
	within(t, s.Done(), "the server to stop")
	if err := s.Send(ev, Class1); !errors.Is(err, iec103.ErrClosed) {
		t.Errorf("Send after the transport failed = %v, want ErrClosed", err)
	}
	if n := s.NoReplyDropped(); n != 0 {
		t.Errorf("NoReplyDropped %d, want 0", n)
	}
	_ = s.Close()
	if err := s.Send(ev, Class1); !errors.Is(err, iec103.ErrClosed) {
		t.Errorf("Send after Close = %v, want ErrClosed", err)
	}
	check()
}
