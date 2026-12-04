// SPDX-License-Identifier: MIT

package sec

import (
	"sync"
	"testing"
	"time"
)

// C8: an OnEvent that blocks during an association holds only the
// goroutine that drives the Endpoint. The event it is told is committed:
// the statistics, read from another goroutine meanwhile, count it; once it
// returns the association completes as without an observer.
func TestC8OnEventThatBlocksLeavesTheStateReadable(t *testing.T) {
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
	if got := p.b.e.Statistics()[ev.Stat]; got < ev.Count {
		t.Errorf("statistic %v = %d while OnEvent is held, want at least %d", ev.Stat, got, ev.Count)
	}
	_ = p.b.e.Status()
	close(release)
	<-done
	p.mustReady()
	if st := p.b.e.Statistics(); st[StatSuccessfulAssociations] != 1 {
		t.Errorf("statistics %v, want one association", st)
	}
}
