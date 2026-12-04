// SPDX-License-Identifier: MIT

package capture

import (
	"bytes"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/otfabric/go-iec60870-5/asdu"
	"github.com/otfabric/go-iec60870-5/telecontrol"
)

// mirrorCause reports whether a station's ASDU with cause c is a mirror of
// a request: a confirmation, a termination or a refusal.
func mirrorCause(c asdu.Cause) bool {
	return c == asdu.CauseActivationCon || c == asdu.CauseActivationTerm || c == asdu.CauseDeactivationCon ||
		c == asdu.CauseNotAuthorized || c.IsUnknown()
}

// sameObjects reports whether the information objects of a encode as
// those of req do.
func sameObjects(p asdu.Params, req, a *asdu.ASDU) bool {
	if len(req.Objects) != len(a.Objects) {
		return false
	}
	for i := range req.Objects {
		x, errx := (&asdu.ASDU{Type: req.Type, Cause: asdu.CauseActivation, Objects: req.Objects[i : i+1]}).Encode(p)
		y, erry := (&asdu.ASDU{Type: req.Type, Cause: asdu.CauseActivation, Objects: a.Objects[i : i+1]}).Encode(p)
		if errx != nil || erry != nil || !bytes.Equal(x, y) {
			return false
		}
	}
	return true
}

// TestRecordedMirrors pairs every recorded mirror of a station (a
// confirmation, termination or refusal of a control-direction type) with
// the latest request of the controlling station whose answers it could
// be (telecontrol.Conflicting) and checks that telecontrol.Mirrored
// accepts it. Requests this library would not encode as recorded are left
// out. It also counts the mirrors whose information objects differ from
// their request's, other than those of clock synchronization, delay
// acquisition and read and the refusals: recorded stations that confirm
// and terminate a command with other elements than it carried.
func TestRecordedMirrors(t *testing.T) {
	// The files, by the end of their name, with the number of such
	// mirrors. The IEC TestServer of the UOWM dataset confirms and
	// terminates C_SC_NA_1 with qualifier of command 10 (reserved) as
	// qualifier 2; the station of the EmreEkin capture confirms and
	// terminates a C_SE_TC_1 of value 0 with the octets 00 00 40 00.
	differ := map[string]int{
		"iec-testserver_c-sc-na-1.pcap":    160,
		"unknown_unknown_c-se-tc-1-2.pcap": 2,
	}
	p := asdu.IEC104
	checked, other := 0, map[string]int{}
	for _, f := range committed(t) {
		name := strings.TrimPrefix(filepath.ToSlash(f), "../../testdata/captures/")
		convs, err := ReadFile(f)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, c := range convs {
			var reqs []*asdu.ASDU
			for _, d := range Analyze(c, p).Decoded {
				a := d.ASDU
				if a == nil || !a.Type.InControlDirection() || a.First() == nil {
					continue
				}
				if d.FromClient {
					if d.Exact() {
						reqs = append(reqs, a)
					}
					continue
				}
				if !mirrorCause(a.Cause) {
					continue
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
					t.Errorf("%s frame %d: %s is not taken as the mirror of %s", name, d.APDU.Frame, a, req)
				}
				identity := req.Type != asdu.C_CS_NA_1 && req.Type != asdu.C_CD_NA_1 && req.Type != asdu.C_RD_NA_1 &&
					!a.Cause.IsUnknown() && a.Cause != asdu.CauseNotAuthorized
				if identity && !sameObjects(p, req, a) {
					key := name
					for suffix := range differ {
						if strings.HasSuffix(name, suffix) {
							key = suffix
						}
					}
					other[key]++
				}
			}
		}
	}
	for _, key := range slices.Sorted(maps.Keys(other)) {
		if differ[key] == 0 {
			t.Errorf("%s: %d mirrors with other objects than their request's, want none", key, other[key])
		}
	}
	for suffix, n := range differ {
		if other[suffix] != n {
			t.Errorf("%s: %d mirrors with other objects than their request's, want %d", suffix, other[suffix], n)
		}
	}
	t.Logf("%d recorded mirrors checked; %v with other objects than their request's", checked, other)
}
