// SPDX-License-Identifier: MIT

package server

import (
	"net"
	"testing"

	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/iec101"
)

// Without an Authorizer and OnRequest the decision allocates nothing
// (OBS-R02: cheap when unset).
func TestDecisionAllocationsUnset(t *testing.T) {
	a, b := net.Pipe()
	s, err := New(b, Config{Params: iec101.DefaultParams(), LinkAddr: 3})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close(); _ = a.Close() })
	req := asdu.New(asdu.CauseActivation, 5, asdu.SingleCommand{IOA: 1})
	if n := testing.AllocsPerRun(100, func() { s.decide(1, req) }); n != 0 {
		t.Fatalf("%v allocations, want 0", n)
	}
}
