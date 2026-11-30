// SPDX-License-Identifier: MIT

package link

import (
	"errors"
	"testing"

	iec104 "github.com/otfabric/go-iec60870-5/iec104"
)

// Abort ends the link with the owner's reason instead of ErrClosed, and
// only the first of Shutdown and Abort counts.
func TestAbort(t *testing.T) {
	why := errors.New("certificate refused")
	l, p, rec := setup(t, Controlled, fastParams())
	l.Abort(why)
	l.Abort(errors.New("second"))
	waitClosed(t, l, rec, why)
	peerClosed(t, p)

	l, p, rec = setup(t, Controlled, fastParams())
	l.Shutdown()
	l.Abort(why)
	waitClosed(t, l, rec, iec104.ErrClosed)
	peerClosed(t, p)
}
