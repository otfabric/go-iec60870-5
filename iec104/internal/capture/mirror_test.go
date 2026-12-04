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

// difference names how the single information object of a mirror differs
// from its request's: "qualifier of command" when only the QU of a single,
// double or regulating step command differs, "set point value" when only
// the value of a set point command differs, "other" otherwise.
func difference(req, a *asdu.ASDU) string {
	if len(req.Objects) != 1 || len(a.Objects) != 1 {
		return "other"
	}
	r, m := req.Objects[0], a.Objects[0]
	switch r := r.(type) {
	case asdu.SingleCommand:
		if m, ok := m.(asdu.SingleCommand); ok && m.Qualifier != r.Qualifier {
			m.Qualifier = r.Qualifier
			if m == r {
				return "qualifier of command"
			}
		}
	case asdu.DoubleCommand:
		if m, ok := m.(asdu.DoubleCommand); ok && m.Qualifier != r.Qualifier {
			m.Qualifier = r.Qualifier
			if m == r {
				return "qualifier of command"
			}
		}
	case asdu.StepCommand:
		if m, ok := m.(asdu.StepCommand); ok && m.Qualifier != r.Qualifier {
			m.Qualifier = r.Qualifier
			if m == r {
				return "qualifier of command"
			}
		}
	case asdu.SetpointNormalized:
		if m, ok := m.(asdu.SetpointNormalized); ok && m.Value != r.Value {
			m.Value = r.Value
			if m == r {
				return "set point value"
			}
		}
	case asdu.SetpointScaled:
		if m, ok := m.(asdu.SetpointScaled); ok && m.Value != r.Value {
			m.Value = r.Value
			if m == r {
				return "set point value"
			}
		}
	case asdu.SetpointFloat:
		if m, ok := m.(asdu.SetpointFloat); ok && m.Value != r.Value {
			m.Value = r.Value
			if m == r {
				return "set point value"
			}
		}
	}
	return "other"
}

// otherCommands returns the commands for the object of req that differ
// from it in what tells one command from another: the command state and
// the S/E bit of a single, double or regulating step command, the S/E bit
// of a set point command, the bits of a bitstring. A mirror of req must
// not be taken as a mirror of any of them.
func otherCommands(req *asdu.ASDU) []*asdu.ASDU {
	var objs []asdu.InformationObject
	switch o := req.First().(type) {
	case asdu.SingleCommand:
		state, sel := o, o
		state.Value, sel.Select = !o.Value, !o.Select
		objs = append(objs, state, sel)
	case asdu.DoubleCommand:
		state, sel := o, o
		state.Value, sel.Select = asdu.DoubleOn+asdu.DoubleOff-o.Value, !o.Select
		objs = append(objs, state, sel)
	case asdu.StepCommand:
		state, sel := o, o
		state.Value, sel.Select = asdu.StepHigher+asdu.StepLower-o.Value, !o.Select
		objs = append(objs, state, sel)
	case asdu.SetpointNormalized:
		o.Select = !o.Select
		objs = append(objs, o)
	case asdu.SetpointScaled:
		o.Select = !o.Select
		objs = append(objs, o)
	case asdu.SetpointFloat:
		o.Select = !o.Select
		objs = append(objs, o)
	case asdu.BitstringCommand:
		o.Value = ^o.Value
		objs = append(objs, o)
	}
	out := make([]*asdu.ASDU, 0, len(objs))
	for _, o := range objs {
		other := *req
		other.Objects = []asdu.InformationObject{o}
		out = append(out, &other)
	}
	return out
}

// TestRecordedMirrors pairs every recorded mirror of a station (a
// confirmation, termination or refusal of a control-direction type) with
// the latest request of the controlling station whose answers it could
// be (telecontrol.Conflicting) and checks that telecontrol.Mirrored
// accepts it. Requests this library would not encode as recorded are left
// out. It also counts the mirrors whose information objects differ from
// their request's, other than those of clock synchronization, delay
// acquisition and read and the refusals: recorded stations that confirm
// and terminate a command with other elements than it carried. Every one
// of them differs in the qualifier of command or the set point value
// only, which telecontrol.Mirrored does not compare, and is still taken.
// No recorded mirror of a command is taken as the mirror of a command
// for the same object with the other command state (ON for OFF), the
// other S/E bit (select for execute) or other bits.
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
	checked, other, kinds, refused := 0, map[string]int{}, map[string]int{}, 0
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
				for _, o := range otherCommands(req) {
					refused++
					if telecontrol.Mirrored(p, o, a) {
						t.Errorf("%s frame %d: %s is taken as the mirror of %s", name, d.APDU.Frame, a, o)
					}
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
					kinds[difference(req, a)]++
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
	if want := map[string]int{"qualifier of command": 160, "set point value": 2}; !maps.Equal(kinds, want) {
		t.Errorf("mirrors with other objects than their request's differ in %v, want %v", kinds, want)
	}
	if refused == 0 {
		t.Error("no recorded mirror of a command checked against other commands")
	}
	t.Logf("%d recorded mirrors checked, against their requests and %d other commands; %v with other objects than their request's (%v)",
		checked, refused, other, kinds)
}
