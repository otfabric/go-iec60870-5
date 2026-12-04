// SPDX-License-Identifier: MIT

package server

import (
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/ft12"
	"github.com/otfabric/go-iec60870-5/iec102"
	"github.com/otfabric/go-iec60870-5/internal/testutil/serialline"
	"github.com/otfabric/go-iec60870-5/link"
)

// A reset that is waiting on the line when New starts the link is read at
// once, possibly before New has returned. The station handles it and stays
// up. With -race the test also fails when the link's reader reads the link
// station without ordering against New storing it.
func TestFrameWhileNewRuns(t *testing.T) {
	fp, err := iec102.LinkParams(0)
	if err != nil {
		t.Fatal(err)
	}
	a, b := serialline.Pair()
	t.Cleanup(func() { _ = b.Close() })
	peer := serialline.NewPeer(t, b, fp)
	peer.Send(serialline.Fixed(serialline.Primary(link.FuncResetLink, false, false), 1))
	s, err := New(a, Config{LinkAddr: 1, CommonAddr: 1})
	if err != nil {
		t.Fatal(err)
	}
	f, err := peer.Next(5 * time.Second)
	if err != nil {
		t.Fatalf("acknowledgement: %v", err)
	}
	if f.Kind != ft12.KindSingle && serialline.Func(f) != int(link.FuncAck) {
		t.Fatalf("answer %v, want an acknowledgement", f)
	}
	select {
	case <-s.Done():
		t.Fatalf("station stopped: %v", s.Err())
	default:
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}
