// SPDX-License-Identifier: MIT

package server

import (
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/ft12"
	"github.com/otfabric/go-iec60870-5/iec101"
	"github.com/otfabric/go-iec60870-5/internal/testutil/serialline"
	"github.com/otfabric/go-iec60870-5/link"
)

// A reset that is waiting on the line when New starts the link is read at
// once, possibly before New has returned; the end of initialization it
// queues reads the link station. The station handles it and stays up. With
// -race the test also fails when the link's reader reads the link station
// without ordering against New storing it.
func TestFrameWhileNewRuns(t *testing.T) {
	for _, m := range []struct {
		name string
		mode iec101.Mode
		fns  []byte // the reset of the link, then of the user process (balanced)
	}{
		{"unbalanced", iec101.ModeUnbalanced, []byte{link.FuncResetLink}},
		{"balanced", iec101.ModeBalanced, []byte{link.FuncResetLink, link.FuncResetUser}},
	} {
		t.Run(m.name, func(t *testing.T) {
			p := iec101.DefaultParams()
			p.Mode = m.mode
			a, b := serialline.Pair()
			t.Cleanup(func() { _ = b.Close() })
			peer := serialline.NewPeer(t, b, p.Link.FT12)
			for _, fn := range m.fns {
				peer.Send(serialline.Fixed(serialline.Primary(fn, false, false), 3))
			}
			s, err := New(a, Config{Params: p, LinkAddr: 3, Remote: 1})
			if err != nil {
				t.Fatal(err)
			}
			awaitAcks(t, peer, len(m.fns))
			select {
			case <-s.Done():
				t.Fatalf("station stopped: %v", s.Err())
			default:
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// awaitAcks waits for n acknowledgements from the station, skipping its
// own primary messages.
func awaitAcks(t *testing.T, peer *serialline.Peer, n int) {
	t.Helper()
	for n > 0 {
		f, err := peer.Next(5 * time.Second)
		if err != nil {
			t.Fatalf("acknowledgement: %v", err)
		}
		if f.Kind == ft12.KindSingle || f.Control&serialline.PRM == 0 && serialline.Func(f) == int(link.FuncAck) {
			n--
		}
	}
}
