// SPDX-License-Identifier: MIT

package server

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/ft12"
	"github.com/otfabric/go-iec60870-5/iec102"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
	"github.com/otfabric/go-iec60870-5/link"
)

// TestC1OnStateUpDoesNotHoldTheLink (row C1 of the callback matrix):
// OnState for StateUp blocks. The reset of remote link is acknowledged all
// the same and the link answers the next messages. Before, OnState ran on
// the link's reader under the lock of the secondary station: nothing was
// answered until it returned.
func TestC1OnStateUpDoesNotHoldTheLink(t *testing.T) {
	check := leakcheck.Check(t)
	release := make(chan struct{})
	a, b := net.Pipe()
	s, err := New(b, Config{LinkAddr: 1, OnState: func(st iec102.State, _ error) {
		if st == iec102.StateUp {
			<-release
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	pri, err := link.NewPrimary(a, link.Config{FT12: ft12.Params{AddrSize: 2}, Timeout: 200 * time.Millisecond, Retries: 1})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := pri.Init(ctx, 1); err != nil {
		t.Fatalf("reset while OnState blocks: %v", err)
	}
	if _, err := pri.RequestStatus(ctx, 1); err != nil {
		t.Fatalf("status while OnState blocks: %v", err)
	}
	if st := s.State(); st != iec102.StateUp {
		t.Errorf("State = %v, want up", st)
	}
	close(release)
	_ = pri.Close()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	check()
}
