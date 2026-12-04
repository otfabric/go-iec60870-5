// SPDX-License-Identifier: MIT

package lifecycle

import (
	"errors"
	"testing"
)

func TestEnded(t *testing.T) {
	closed := errors.New("closed")
	lost := errors.New("lost")
	if err := Ended(closed, nil); err != closed {
		t.Errorf("nil: %v", err)
	}
	already := errors.Join(closed, lost)
	if err := Ended(closed, already); err != already {
		t.Errorf("wrapping closed: %v", err)
	}
	if err := Ended(closed, lost); !errors.Is(err, closed) || !errors.Is(err, lost) {
		t.Errorf("lost: %v", err)
	}
}

func TestWake(t *testing.T) {
	ch := make(chan struct{}, 1)
	Wake(ch)
	Wake(ch) // pending: no second signal, no wait
	<-ch
	select {
	case <-ch:
		t.Error("two signals")
	default:
	}
}
