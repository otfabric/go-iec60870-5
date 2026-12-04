// SPDX-License-Identifier: MIT

package server

import "testing"

// What waits for the end of a session runs once at its end, and at once
// when the session has ended already.
func TestWhenEndedRunsOnce(t *testing.T) {
	s := &Session{}
	var before, after int
	s.whenEnded(func() { before++ })
	if before != 0 {
		t.Fatal("ran before the end")
	}
	s.runEnded()
	s.whenEnded(func() { after++ })
	s.runEnded()
	if before != 1 || after != 1 {
		t.Errorf("ran %d and %d times, want 1 and 1", before, after)
	}
}
