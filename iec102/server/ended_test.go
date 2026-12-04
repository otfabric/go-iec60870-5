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
	for _, paced := range []bool{false, true} {
		check := leakcheck.Check(t)
		s, pri, a := run(t, Config{PaceAnswers: paced}, func(*Server) {}, nil)
		ev := iec102.New(iec102.CauseSpontaneous, 0, 0, iec102.Raw{Data: []byte{1}})
		if err := s.Send(ev); err != nil {
			t.Fatalf("paced %v: Send while the server runs: %v", paced, err)
		}
		_ = pri.Close()
		_ = a.Close() // the line fails under the server
		within(t, s.Done(), "the server to stop")
		if err := s.Send(ev); !errors.Is(err, iec102.ErrClosed) {
			t.Errorf("paced %v: Send after the transport failed = %v, want ErrClosed", paced, err)
		}
		// An answer, as the Handler sends it: paced, it does not wait for
		// room in a queue that nobody empties any more.
		if err := s.newAnswer().send(ev); !errors.Is(err, iec102.ErrClosed) {
			t.Errorf("paced %v: answer after the transport failed = %v, want ErrClosed", paced, err)
		}
		if n, d := s.NotQueued(), s.NoReplyDropped(); n != 0 || d != 0 {
			t.Errorf("paced %v: NotQueued %d, NoReplyDropped %d, want 0 (nothing was cut short or refused)", paced, n, d)
		}
		_ = s.Close()
		check()
	}
}
