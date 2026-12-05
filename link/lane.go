// SPDX-License-Identifier: MIT

package link

import (
	"github.com/otfabric/go-iec60870-5/internal/lane"
	"github.com/otfabric/go-iec60870-5/internal/linklane"
)

func init() { linklane.Of = loggerLane }

// loggerLane is linklane.Of: the lane of a station's logger.
func loggerLane(station any) *lane.Lane {
	switch x := station.(type) {
	case *Primary:
		if x != nil {
			return x.p.log.Lane()
		}
	case *Secondary:
		if x != nil {
			return x.p.log.Lane()
		}
	case *Balanced:
		if x != nil {
			return x.p.log.Lane()
		}
	}
	return nil
}
