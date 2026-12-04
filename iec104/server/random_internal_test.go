// SPDX-License-Identifier: MIT

package server

import (
	"sync/atomic"
	"testing"

	"github.com/otfabric/go-iec60870-5/sec"
)

// countingRand counts its reads.
type countingRand struct{ reads atomic.Int32 }

func (c *countingRand) Read(p []byte) (int, error) {
	c.reads.Add(1)
	clear(p)
	return len(p), nil
}

// TestMessageNamingANewAIMReadsNoRandomSource: a message that names an
// AIM no message has authenticated makes the factory make an association,
// and reads nothing of that association's Config.Rand.
func TestMessageNamingANewAIMReadsNoRandomSource(t *testing.T) {
	f := newSecFixture(t)
	rnd := &countingRand{}
	f.set.newEndpoint = func(string, uint16) (*sec.Endpoint, error) {
		f.made++
		return sec.New(sec.Config{Role: sec.Controlled, AssociationID: 9, Identity: f.srvID, Trust: f.cliID.Pin(),
			CommonAddr: 1, Rand: rnd})
	}
	s := f.session()
	s.r.Attach(s.owner, f.now)
	if _, _, err := s.r.Receive(f.now, request(t, 77)); !associated(err) {
		t.Fatalf("no association made: %v", err)
	}
	if f.made != 1 {
		t.Fatalf("%d factory calls", f.made)
	}
	if n := rnd.reads.Load(); n != 0 {
		t.Fatalf("%d reads of the random source", n)
	}
	s.r.Detach(s.owner)
}
