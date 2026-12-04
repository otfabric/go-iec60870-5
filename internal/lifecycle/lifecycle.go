// SPDX-License-Identifier: MIT

// Package lifecycle holds small pieces of the lifecycle shared by the
// serial stations.
package lifecycle

import (
	"errors"
	"fmt"
)

// Ended returns the error of a call on a station that has stopped:
// closed, the station's ErrClosed, wrapping why (the transport's error,
// or the failure of a callback) unless why already wraps closed. A nil
// why is closed itself.
func Ended(closed, why error) error {
	if why == nil {
		return closed
	}
	if errors.Is(why, closed) {
		return why
	}
	return fmt.Errorf("%w: %w", closed, why)
}

// Wake signals ch, a channel with a buffer of one, without waiting: a
// signal still pending already covers this one.
func Wake(ch chan<- struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}
