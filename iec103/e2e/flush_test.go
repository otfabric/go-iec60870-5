// SPDX-License-Identifier: MIT

package e2e

import "testing"

// FlushObservations of the client and of the controlled station returns
// nil once nothing is queued.
func TestFlushObservations(t *testing.T) {
	r := start(t, options{handler: true})
	if err := r.c.FlushObservations(ctx(t)); err != nil {
		t.Errorf("client FlushObservations = %v", err)
	}
	if err := r.s.FlushObservations(ctx(t)); err != nil {
		t.Errorf("server FlushObservations = %v", err)
	}
}
