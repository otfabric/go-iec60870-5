// SPDX-License-Identifier: MIT

package e2e

import "testing"

// FlushObservations of the client and of the controlled station returns
// nil once nothing is queued, and nothing was dropped.
func TestFlushObservations(t *testing.T) {
	r := start(t, options{handler: true})
	if err := r.c.FlushObservations(ctx(t)); err != nil {
		t.Errorf("client FlushObservations = %v", err)
	}
	if err := r.s.FlushObservations(ctx(t)); err != nil {
		t.Errorf("server FlushObservations = %v", err)
	}
	for name, d := range map[string]uint64{
		"client DroppedObservations": r.c.DroppedObservations(), "client DroppedSecurityLogEntries": r.c.DroppedSecurityLogEntries(),
		"server DroppedObservations": r.s.DroppedObservations(), "server DroppedSecurityLogEntries": r.s.DroppedSecurityLogEntries(),
	} {
		if d != 0 {
			t.Errorf("%s = %d, want 0", name, d)
		}
	}
}
