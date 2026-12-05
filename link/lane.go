// SPDX-License-Identifier: MIT

package link

import (
	"github.com/otfabric/go-iec60870-5/internal/lane"
	"github.com/otfabric/go-iec60870-5/internal/linklane"
)

func init() { linklane.Of = loggerLane }

// loggerLane is linklane.Of: the lanes of a station's logger.
func loggerLane(station any) []*lane.Lane {
	switch x := station.(type) {
	case *Primary:
		if x != nil {
			return x.p.log.Lanes()
		}
	case *Secondary:
		if x != nil {
			return x.p.log.Lanes()
		}
	case *Balanced:
		if x != nil {
			return x.p.log.Lanes()
		}
	}
	return nil
}
