// SPDX-License-Identifier: MIT

package server

import (
	"net"
	"runtime"
	"testing"

	"github.com/otfabric/go-iec60870-5/asdu"
)

// The request path with no authorizer, observer or metrics configured
// allocates no more than decoding the ASDU does (OBS-R02, "cheap when
// unset"). Measured with go1.27.4 darwin/arm64: 3 allocations for a single
// command (the ASDU, its object slice and the object), the same as v0.10.0
// before the authorizer and the observer were added.
func TestRequestPathAllocationsUnset(t *testing.T) {
	if testing.Short() || raceEnabled {
		t.Skip("allocation counts need a normal build")
	}
	handled := 0
	srv, err := New(HandlerFunc(func(*Session, *asdu.ASDU) { handled++ }))
	if err != nil {
		t.Fatal(err)
	}
	local, remote := net.Pipe()
	defer func() { _ = remote.Close() }()
	sess := newSession(srv, local, srv.groups[0])
	sess.start()
	defer func() { _ = sess.link.Close() }()
	raw, err := asdu.New(asdu.CauseActivation, 1, asdu.SingleCommand{IOA: 1, Value: true}).Encode(asdu.IEC104)
	if err != nil {
		t.Fatal(err)
	}
	decode := testing.AllocsPerRun(1000, func() { _, _ = asdu.Decode(raw, asdu.IEC104) })
	path := testing.AllocsPerRun(1000, func() { sess.onASDU(raw) })
	if handled == 0 {
		t.Fatal("handler not called")
	}
	const budget = 3
	t.Logf("%s: decode %.0f, request path %.0f allocations", runtime.Version(), decode, path)
	if path > decode || path > budget {
		t.Fatalf("request path allocates %.0f, decode alone %.0f, budget %d", path, decode, budget)
	}
}
