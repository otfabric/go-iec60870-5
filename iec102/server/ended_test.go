// SPDX-License-Identifier: MIT

package server

import (
	"errors"
	"testing"

	"github.com/otfabric/go-iec60870-5/iec102"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
)

// TestSendAfterTheTransportFailed: once the transport failed under the
// server, without Close, Send returns an error wrapping ErrClosed instead
// of queuing for a station that sends nothing any more. Before, it
// returned nil.
func TestSendAfterTheTransportFailed(t *testing.T) {
	check := leakcheck.Check(t)
	s, pri, a := run(t, Config{}, func(*Server) {}, nil)
	ev := iec102.New(iec102.CauseSpontaneous, 0, 0, iec102.Raw{Data: []byte{1}})
	if err := s.Send(ev); err != nil {
		t.Fatalf("Send while the server runs: %v", err)
	}
	_ = pri.Close()
	_ = a.Close() // the line fails under the server
	within(t, s.Done(), "the server to stop")
	if err := s.Send(ev); !errors.Is(err, iec102.ErrClosed) {
		t.Errorf("Send after the transport failed = %v, want ErrClosed", err)
	}
	_ = s.Close()
	check()
}
