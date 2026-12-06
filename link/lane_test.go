// SPDX-License-Identifier: MIT

package link

import (
	"testing"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/internal/linklane"
	"github.com/otfabric/go-iec60870-5/internal/logx"
)

// The stations built on link account the lanes of a link station's logger
// at their close: linklane.Of finds them for each kind of station.
func TestLinkLaneOf(t *testing.T) {
	p := func() *port { return &port{log: logx.New(iec60870.NopLogger(), "link")} }
	pr, se, ba := &Primary{p: p()}, &Secondary{p: p()}, &Balanced{p: p()}
	for name, c := range map[string]struct {
		station any
		want    bool
	}{
		"primary": {pr, true}, "secondary": {se, true}, "balanced": {ba, true},
		"nil primary": {(*Primary)(nil), false}, "nil secondary": {(*Secondary)(nil), false},
		"nil balanced": {(*Balanced)(nil), false}, "other": {"x", false},
	} {
		if got := len(linklane.Of(c.station)) == 2; got != c.want {
			t.Errorf("%s: lane found %v, want %v", name, got, c.want)
		}
	}
	if ls := linklane.Of(pr); ls[0] != pr.p.log.Lanes()[0] || ls[1] != pr.p.log.Lanes()[1] {
		t.Error("the primary's lanes are not its logger's")
	}
}
