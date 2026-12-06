// SPDX-License-Identifier: MIT

package sec

import (
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// C8: an OnEvent that blocks during an association holds only the
// Endpoint's own goroutine for events, never the goroutine that drives the
// Endpoint: the association completes while it is held, the statistics
// count the event it is told, and the events behind it are told, in
// order, once it returns.
func TestC8OnEventThatBlocksLeavesTheStateReadable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ca, cb := configs()
		p := &pair{t: t, now: time.Now(), a: &station{}, b: &station{}}
		entered, release := make(chan Event), make(chan struct{})
		var once sync.Once
		for _, x := range []struct {
			s    *station
			c    Config
			hold bool
		}{{p.a, ca, false}, {p.b, cb, true}} {
			s, c := x.s, x.c
			hold := x.hold
			c.IgnoreValidity = true // the bubble's clock starts in 2000
			c.OnEvent = func(e Event) {
				s.events = append(s.events, e)
				if hold {
					once.Do(func() {
						entered <- e
						<-release
					})
				}
			}
			e, err := New(c)
			if err != nil {
				t.Fatal(err)
			}
			s.e = e
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			p.up()
		}()
		ev := <-entered
		<-done // at 9014da9 the association waited for OnEvent: deadlock
		p.mustReady()
		if got := p.b.e.Statistics()[ev.Stat]; got < ev.Count {
			t.Errorf("statistic %v = %d while OnEvent is held, want at least %d", ev.Stat, got, ev.Count)
		}
		_ = p.b.e.Status()
		close(release)
		if !p.b.hasEvent("STAS_PROC_SUCC") || !p.b.hasEvent("SKEY_PROC_SUCC") {
			t.Errorf("events after the release %+v", p.b.evs())
		}
		if st := p.b.e.Statistics(); st[StatSuccessfulAssociations] != 1 {
			t.Errorf("statistics %v, want one association", st)
		}
		if n := p.b.e.DroppedSecurityEvents(); n != 0 {
			t.Errorf("DroppedSecurityEvents = %d, want 0", n)
		}
	})
}
