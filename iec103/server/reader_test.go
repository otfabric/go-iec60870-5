// SPDX-License-Identifier: MIT

package server

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/ft12"
	"github.com/otfabric/go-iec60870-5/iec103"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
	"github.com/otfabric/go-iec60870-5/internal/testutil/serialline"
	"github.com/otfabric/go-iec60870-5/link"
)

// primaryOn starts a link primary on the other end of a line whose first
// end serves a server built with cfg.
func primaryOn(t *testing.T, cfg Config) (*Server, *link.Primary) {
	t.Helper()
	a, b := serialline.Pair()
	cfg.LinkAddr, cfg.Fun = 3, 128
	s, err := New(a, cfg)
	if err != nil {
		t.Fatal(err)
	}
	pri, err := link.NewPrimary(b, link.Config{FT12: ft12.Params{AddrSize: 1}, Timeout: 200 * time.Millisecond, Retries: 1})
	if err != nil {
		t.Fatal(err)
	}
	return s, pri
}

// TestC1OnStateUpDoesNotHoldTheLink (row C1 of the callback matrix):
// OnState for StateUp blocks. The reset is acknowledged all the same and
// the link answers the next messages. Before, OnState ran on the link's
// reader under the lock of the secondary station: nothing was answered
// until it returned.
func TestC1OnStateUpDoesNotHoldTheLink(t *testing.T) {
	check := leakcheck.Check(t)
	release := make(chan struct{})
	s, pri := primaryOn(t, Config{OnState: func(st iec103.State, _ error) {
		if st == iec103.StateUp {
			<-release
		}
	}})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := pri.Init(ctx, 3); err != nil {
		t.Fatalf("reset while OnState blocks: %v", err)
	}
	if _, err := pri.RequestStatus(ctx, 3); err != nil {
		t.Fatalf("status while OnState blocks: %v", err)
	}
	if st := s.State(); st != iec103.StateUp {
		t.Errorf("State = %v, want up", st)
	}
	close(release)
	_ = pri.Close()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	check()
}

// TestC1UndecodableObserverDoesNotHoldTheLink (row C1): OnRequest blocks
// when it is told of an ASDU that did not decode; the link goes on
// answering. Before, it ran on the link's reader under the lock of the
// secondary station.
func TestC1UndecodableObserverDoesNotHoldTheLink(t *testing.T) {
	check := leakcheck.Check(t)
	release := make(chan struct{})
	var once sync.Once
	told := make(chan struct{})
	s, pri := primaryOn(t, Config{OnRequest: func(ev RequestEvent) {
		if ev.Outcome == OutcomeUndecodable {
			once.Do(func() { close(told) })
			<-release
		}
	}})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := pri.Init(ctx, 3); err != nil {
		t.Fatal(err)
	}
	if _, err := pri.SendConfirm(ctx, 3, []byte{0xFF, 0x01}); err != nil {
		t.Fatalf("undecodable user data: %v", err)
	}
	within(t, told, "OnRequest for the undecodable ASDU")
	if _, err := pri.RequestStatus(ctx, 3); err != nil {
		t.Fatalf("status while OnRequest blocks: %v", err)
	}
	close(release)
	_ = pri.Close()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	check()
}

// TestC7FaultSelectionBeforeAReset (row C7: a result after its session
// ended): a selection of a fault received before a reset of the CU, and
// taken by the handler goroutine after it, starts no disturbance data
// transfer: the reset ended the transfer it belonged to (clause 7.4.1).
// Before, it set the transfer up again after the reset.
func TestC7FaultSelectionBeforeAReset(t *testing.T) {
	check := leakcheck.Check(t)
	hold, release := make(chan struct{}), make(chan struct{})
	handled := make(chan struct{}, 4)
	var first sync.Once
	rec := &iec103.Disturbance{FAN: 7, Channels: []iec103.Channel{{ACC: 1, Values: []int16{1, 2}}}}
	a, b := serialline.Pair()
	s, err := New(a, Config{LinkAddr: 3, Fun: 128, SyncDelay: -1, Disturbances: oneRecord{rec},
		Handler: HandlerFunc(func(*Server, *iec103.ASDU) {
			blocked := false
			first.Do(func() { blocked = true; close(hold); <-release })
			if !blocked {
				handled <- struct{}{}
			}
		})})
	if err != nil {
		t.Fatal(err)
	}
	u := secondaryUser{s}
	u.Reset(true) // the link is up
	feed(t, s, enc(t, gi), false)
	within(t, hold, "the Handler to hold the handler goroutine")
	sel := iec103.New(iec103.CauseDisturbanceData, 3, 128, 0, iec103.DisturbanceOrder{TOO: iec103.TOOSelectFault, FAN: 7})
	feed(t, s, enc(t, sel), false)
	u.Reset(true) // reset CU, after the selection was received
	_ = class1All(t, s)
	feed(t, s, enc(t, gi), false) // handled after the selection
	close(release)
	within(t, handled, "the selection to be taken")
	s.mu.Lock()
	dist := s.dist
	s.mu.Unlock()
	if dist != nil {
		t.Error("a selection received before the reset started a disturbance data transfer")
	}
	for _, x := range class1All(t, s) {
		if _, ok := x.Body.(iec103.DisturbanceReady); ok {
			t.Errorf("ASDU 23 queued for a selection received before the reset: %v", x)
		}
	}
	_ = b.Close()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	check()
}
