// SPDX-License-Identifier: MIT

package iec60870

import (
	"errors"
	"fmt"
	"time"

	"github.com/otfabric/go-iec60870-5/internal/lane"
)

// ErrFlushFromObserver is what FlushObservations of a client, server or
// group, FlushLogEntries of a link station and FlushSecurityEvents of a
// sec.Endpoint return at once when they are called from a method of a
// Logger or of the IEC 104 Metrics that a station calls, or from a
// sec.Config.OnEvent: those calls run in order on a goroutine of their
// own, so the flush would wait for itself or hold the calls behind it.
var ErrFlushFromObserver = errors.New("iec60870: flush called from a Logger or Metrics method")

func init() { lane.ErrWaitFromLane = ErrFlushFromObserver }

// DefaultDrainTimeout is how long Close, and Shutdown whatever its
// context, wait for the application's callbacks of a client or server
// that sets no drain timeout of its own. Past it they return an
// [*ShutdownError] that counts the callbacks still running: the close goes
// on and completes when they have returned.
const DefaultDrainTimeout = 5 * time.Second

// ShutdownError is what Shutdown (or Close) of a client or server returns
// when its context ends, or its drain timeout passes, before the
// application's callbacks have returned: the close goes on, the callbacks
// still running finish on their own, and the close completes when they
// have returned.
type ShutdownError struct {
	// Running is how many callbacks of the application were still running
	// when the context ended.
	Running int
	// Err is the context's error, context.DeadlineExceeded when the drain
	// timeout passed.
	Err error
}

// Error reports the number of callbacks still running.
func (e *ShutdownError) Error() string {
	return fmt.Sprintf("shutdown: %d callbacks still running: %v", e.Running, e.Err)
}

// Unwrap returns the context's error.
func (e *ShutdownError) Unwrap() error { return e.Err }
