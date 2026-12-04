// SPDX-License-Identifier: MIT

package capture

import (
	"bytes"
	"testing"

	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/telecontrol"
)

// TestRecordedMirrors pairs every recorded mirror of a controlled station
// (a confirmation, termination or refusal of a control-direction type)
// with the latest request of the controlling station whose answers it
// could be (telecontrol.Conflicting), checks that telecontrol.Mirrored
// accepts it, and that it carries the information objects of its request.
func TestRecordedMirrors(t *testing.T) {
	checked := 0
	for _, s := range specs {
		p := s.p.ASDU()
		for _, r := range read(t, s) {
			var reqs []*asdu.ASDU
			for _, d := range r.Decoded {
				a := d.ASDU
				if a == nil || !a.Type.InControlDirection() || a.First() == nil {
					continue
				}
				switch a.Cause {
				case asdu.CauseActivation, asdu.CauseDeactivation, asdu.CauseRequest:
					// A request when the controlling station sent it: the
					// primary station of unbalanced transmission, DIR set
					// in balanced transmission.
					if d.Control().PRM() && (!r.Link.Balanced || d.Control().DIR()) && d.Exact() {
						reqs = append(reqs, a)
					}
					continue
				case asdu.CauseActivationCon, asdu.CauseActivationTerm, asdu.CauseDeactivationCon, asdu.CauseNotAuthorized:
				default:
					if !a.Cause.IsUnknown() {
						continue
					}
				}
				var req *asdu.ASDU
				for i := len(reqs) - 1; i >= 0 && req == nil; i-- {
					if telecontrol.Conflicting(p, reqs[i], a) {
						req = reqs[i]
					}
				}
				if req == nil {
					continue // the request was not recorded
				}
				checked++
				if !telecontrol.Mirrored(p, req, a) {
					t.Errorf("%s %s frame %d: %s is not taken as the mirror of %s", s.Path, r.Name, d.Last, a, req)
				}
				y, _ := a.Encode(p)
				x, _ := req.Reply(a.Cause, a.Negative).Encode(p)
				if !bytes.Equal(x, y) {
					t.Errorf("%s %s frame %d: %s carries other objects than its request %s", s.Path, r.Name, d.Last, a, req)
				}
			}
		}
	}
	if checked != 5 {
		t.Errorf("%d recorded mirrors, want 5", checked)
	}
}
