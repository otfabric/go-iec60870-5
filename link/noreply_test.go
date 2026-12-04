// SPDX-License-Identifier: MIT

package link

import (
	"context"
	"net"
	"testing"

	"github.com/otfabric/go-iec60870-5/ft12"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
)

// TestSecondaryCountsRefusedNoReplyData: user data without reply
// (function 4), addressed and broadcast, that the handler refuses is
// counted by NoReplyDropped; no answer could tell the primary. Before, it
// was lost without a trace.
func TestSecondaryCountsRefusedNoReplyData(t *testing.T) {
	check := leakcheck.Check(t)
	a, b := net.Pipe()
	h := &station{refuse: true}
	se, err := NewSecondary(b, fast, 7, h)
	if err != nil {
		t.Fatal(err)
	}
	pr, err := NewPrimary(a, fast)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	if _, err := pr.Init(ctx, 7); err != nil {
		t.Fatal(err)
	}
	if err := pr.SendNoReply(7, []byte{1}); err != nil {
		t.Fatal(err)
	}
	if err := pr.SendNoReply(fast.Broadcast(), []byte{2}); err != nil {
		t.Fatal(err)
	}
	// The secondary answers in order: once the status is answered, both
	// messages before it were taken.
	if _, err := pr.RequestStatus(ctx, 7); err != nil {
		t.Fatal(err)
	}
	if n := se.NoReplyDropped(); n != 2 {
		t.Errorf("NoReplyDropped = %d, want 2", n)
	}
	_ = pr.Close()
	_ = se.Close()
	check()
}

// refusing is a BalancedHandler that refuses all user data.
type refusing struct{}

func (refusing) UserData([]byte) bool { return false }
func (refusing) Reset(bool)           {}

// TestBalancedCountsRefusedNoReplyData: as for the secondary, user data
// without reply that a balanced station's handler refuses is counted.
func TestBalancedCountsRefusedNoReplyData(t *testing.T) {
	check := leakcheck.Check(t)
	x, y := net.Pipe()
	a, err := NewBalanced(x, fast, BalancedConfig{Addr: 1, Remote: 2, DIR: true}, &balancedUser{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewBalanced(y, fast, BalancedConfig{Addr: 2, Remote: 1}, refusing{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	if err := a.Init(ctx); err != nil {
		t.Fatal(err)
	}
	f := ft12.Frame{Kind: ft12.KindVariable, Addr: 2, Data: []byte{1},
		Control: byte(PrimaryControl(FuncUserDataNoRepl, false, false, true))}
	if err := a.p.write(ctx, f); err != nil {
		t.Fatal(err)
	}
	if err := a.Test(ctx); err != nil { // answered after the message before it
		t.Fatal(err)
	}
	if n := b.NoReplyDropped(); n != 1 {
		t.Errorf("NoReplyDropped = %d, want 1", n)
	}
	_ = a.Close()
	_ = b.Close()
	check()
}
