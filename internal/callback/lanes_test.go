// SPDX-License-Identifier: MIT

package callback

import (
	"testing"

	"github.com/otfabric/go-iec60870-5/internal/lane"
)

type afterHook struct{ f func() }

func (a *afterHook) After(f func()) { a.f = f }

// A call running on a station's lane when its close completes is counted
// in AbandonedTotal, and in Abandoned until it returns; an idle lane and a
// nil lane count nothing; the record is taken once.
func TestRunningLanes(t *testing.T) {
	var r Running
	var held, idle lane.Lane
	hook := &afterHook{}
	r.Lanes(hook, &held, &idle, nil)
	if now, total := r.LanesLeft(); now != 0 || total != 0 || r.Abandoned() != 0 {
		t.Fatalf("before the close: %d, %d, Abandoned %d", now, total, r.Abandoned())
	}
	entered, release := make(chan struct{}), make(chan struct{})
	held.Put(func() { close(entered); <-release })
	<-entered
	hook.f() // the close completes
	hook.f() // once only
	if n, total := r.Abandoned(), r.AbandonedTotal(); n != 1 || total != 1 {
		t.Errorf("held at the close: Abandoned %d, AbandonedTotal %d; want 1 and 1", n, total)
	}
	if now, total := r.LanesLeft(); now != 1 || total != 1 {
		t.Errorf("LanesLeft = %d, %d; want 1, 1", now, total)
	}
	close(release)
	lane.Settle()
	if n, total := r.Abandoned(), r.AbandonedTotal(); n != 0 || total != 1 {
		t.Errorf("after the release: Abandoned %d, AbandonedTotal %d; want 0 and 1", n, total)
	}
	// A later call on the lane is not the one left running.
	entered2, release2 := make(chan struct{}), make(chan struct{})
	held.Put(func() { close(entered2); <-release2 })
	<-entered2
	if n := r.Abandoned(); n != 0 {
		t.Errorf("a later call counts as abandoned: %d", n)
	}
	close(release2)
	lane.Settle()
}
