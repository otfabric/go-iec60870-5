// SPDX-License-Identifier: MIT

package iec60870

import "fmt"

// ShutdownError is what Shutdown of a client or server returns when its
// context ends before the application's callbacks have returned: the close
// goes on as Close would, the callbacks still running finish on their own,
// and the close completes when they have returned.
type ShutdownError struct {
	// Running is how many callbacks of the application were still running
	// when the context ended.
	Running int
	// Err is the context's error.
	Err error
}

// Error reports the number of callbacks still running.
func (e *ShutdownError) Error() string {
	return fmt.Sprintf("shutdown: %d callbacks still running: %v", e.Running, e.Err)
}

// Unwrap returns the context's error.
func (e *ShutdownError) Unwrap() error { return e.Err }
