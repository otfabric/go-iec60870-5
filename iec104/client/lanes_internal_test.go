// SPDX-License-Identifier: MIT

package client

import (
	"testing"

	"github.com/otfabric/go-iec60870-5/iec104"
)

// The client accounts the calls still running on its lanes on the tail
// whose Done Close and Shutdown wait for, so that Abandoned counts a held
// Metrics call as soon as they return. Not on the workers' tail: that one
// can end after Shutdown has returned (Abandoned read 0 in 2 of 100 race
// runs of TestClientCloseIsBoundedWhileACallbackBlocks).
func TestLanesAccountedOnTheTailOfDone(t *testing.T) {
	c, err := New("station:2404", WithMetrics(iec104.NopMetrics{}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if c.shutdownStop().Done != c.tail.Done() {
		t.Fatal("Close and Shutdown no longer wait for the client's tail")
	}
	if !c.tail.HasAfter() || c.workers.HasAfter() {
		t.Errorf("lanes accounted on the client's tail %v, on the workers' tail %v; want true, false",
			c.tail.HasAfter(), c.workers.HasAfter())
	}
}
