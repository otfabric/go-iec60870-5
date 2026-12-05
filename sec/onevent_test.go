// SPDX-License-Identifier: MIT

package sec

import (
	"bytes"
	"log"
	"strings"
	"sync"
	"testing"
	"time"

	iec60870 "github.com/otfabric/go-iec60870-5"
	"github.com/otfabric/go-iec60870-5/internal/lane"
)

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	lane.Settle() // the Logger and Metrics run on lanes
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// An OnEvent that panics is an observation that failed: it is logged with
// its stack and changes nothing. The association and the session key
// change complete, every event is still delivered, and the statistics
// count them (OBS-R02).
func TestOnEventPanicChangesNothing(t *testing.T) {
	var logs lockedBuffer
	ca, cb := configs()
	p := &pair{t: t, now: time.Now(), a: &station{}, b: &station{}}
	for _, x := range []struct {
		s *station
		c Config
	}{{p.a, ca}, {p.b, cb}} {
		s := x.s
		c := x.c
		c.Logger = iec60870.NewStdLogger(log.New(&logs, "", 0))
		c.OnEvent = func(e Event) {
			s.events = append(s.events, e)
			panic("observer broke")
		}
		e, err := New(c)
		if err != nil {
			t.Fatal(err)
		}
		s.e = e
	}
	p.up()
	p.mustReady()
	for _, s := range []*station{p.a, p.b} {
		if !s.hasEvent("STAS_PROC_SUCC") || !s.hasEvent("SKEY_PROC_SUCC") {
			t.Fatalf("events %+v", s.events)
		}
		if st := s.e.Statistics(); st[StatSuccessfulAssociations] != 1 || st[StatSuccessfulSessionKeyChanges] != 1 {
			t.Fatalf("statistics %v", st)
		}
	}
	lane.Settle()
	text := logs.String()
	if !strings.Contains(text, "sec.Config.OnEvent") || !strings.Contains(text, "did not return normally") || !strings.Contains(text, "goroutine ") {
		t.Fatalf("no log entry with the stack:\n%s", text)
	}
}

// Without a Logger, an OnEvent that panics is silent and changes nothing.
func TestOnEventPanicWithoutLogger(t *testing.T) {
	p := newPair(t, nil)
	p.b.e.cfg.OnEvent = func(Event) { panic("observer broke") }
	p.up()
	p.mustReady()
}
