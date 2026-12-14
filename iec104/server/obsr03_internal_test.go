// SPDX-License-Identifier: MIT

package server

import (
	"errors"
	"fmt"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
)

// The tests of OBS-R03 of otfabric/engineering policy 1.11 for the lanes
// that report the connections closed at the admission bound (refusals.go;
// OBSERVABILITY.md, "Security-event capacity"): admission, saturation,
// delivery and shutdown, an ordinary consumer (the Logger) that blocks
// while security facts are pushed and the other way round, a failing
// security consumer, and a flood of security facts.

// laneLogger is a Logger whose entries that contain block wait for gate.
// It records every entry.
type laneLogger struct {
	block   string
	gate    chan struct{}
	entered chan string

	mu      sync.Mutex
	entries []string
}

func newLaneLogger(block string) *laneLogger {
	return &laneLogger{block: block, gate: make(chan struct{}), entered: make(chan string, 1024)}
}

func (l *laneLogger) log(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	l.mu.Lock()
	l.entries = append(l.entries, line)
	l.mu.Unlock()
	if l.block != "" && strings.Contains(line, l.block) {
		select {
		case l.entered <- line:
		default:
		}
		<-l.gate
	}
}

func (l *laneLogger) Debugf(format string, args ...any) { l.log(format, args...) }
func (l *laneLogger) Infof(format string, args ...any)  { l.log(format, args...) }
func (l *laneLogger) Warnf(format string, args ...any)  { l.log(format, args...) }
func (l *laneLogger) Errorf(format string, args ...any) { l.log(format, args...) }

// lines returns the entries that contain s.
func (l *laneLogger) lines(s string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, e := range l.entries {
		if strings.Contains(e, s) {
			out = append(out, e)
		}
	}
	return out
}

var (
	closedCount = regexp.MustCompile(`: (\d+) connections closed`)
	countField  = regexp.MustCompile(` count=(\d+)`)
)

// eventCount is how many connections a ConnectionRejected of the admission
// bound reports.
func eventCount(t *testing.T, ev ConnectionEvent) int {
	t.Helper()
	if ev.Kind != ConnectionRejected || ev.Reason != RejectAdmissionLimit || !errors.Is(ev.Err, errAdmissionLimit) {
		t.Fatalf("event %+v, want ConnectionRejected for the admission limit", ev)
	}
	m := closedCount.FindStringSubmatch(ev.Err.Error())
	if m == nil {
		t.Fatalf("no count in %q", ev.Err)
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

// loggedCount sums the count fields of the entries that contain s.
func loggedCount(l *laneLogger, s string) int {
	total := 0
	for _, e := range l.lines(s) {
		if m := countField.FindStringSubmatch(e); m != nil {
			n, _ := strconv.Atoi(m[1])
			total += n
		}
	}
	return total
}

// refusalRig is a sourceRig with an admission bound of one connection,
// held by the accept filter, so that every further connection is closed at
// the bound; observe replaces its observer.
func refusalRig(t *testing.T, log *laneLogger, observe func(ConnectionEvent)) *sourceRig {
	t.Helper()
	opts := []Option{WithMaxPendingConnections(1), WithMaxPendingPerAddress(1), WithLogger(log)}
	if observe != nil {
		opts = append(opts, WithObserver(Observer{Connection: observe}))
	}
	r := newSourceRig(t, opts...)
	if !r.offer(t, tcpAddr("10.0.0.1", 1)) {
		t.Fatal("the first connection was not admitted")
	}
	return r
}

// refuse offers n connections, each closed at the bound.
func (r *sourceRig) refuse(t *testing.T, n int) {
	t.Helper()
	for i := range n {
		if r.offer(t, tcpAddr("10.0.1.1", 1000+i)) {
			t.Fatalf("connection %d admitted beyond the bound", i)
		}
	}
}

// sumEvents receives events until their counts add up to want.
func sumEvents(t *testing.T, ch <-chan ConnectionEvent, want int) {
	t.Helper()
	for got := 0; got < want; {
		got += eventCount(t, recvEvent(t, ch))
		if got > want {
			t.Fatalf("events report %d connections, want %d", got, want)
		}
	}
}

// waitLogged waits until the entries that contain s count want.
func waitLogged(t *testing.T, l *laneLogger, s string, want int) {
	t.Helper()
	waitFor(t, func() bool { return loggedCount(l, s) >= want })
	if got := loggedCount(l, s); got != want {
		t.Fatalf("%q entries count %d, want %d", s, got, want)
	}
}

// TestOBSR03BlockedLoggerDoesNotHoldRejectionReports: while the Logger
// blocks in the entry of the first refusals, the observer gets every
// ConnectionRejected after it; the entries come, with the counts of all of
// them, once the Logger returns.
func TestOBSR03BlockedLoggerDoesNotHoldRejectionReports(t *testing.T) {
	check := leakcheck.Check(t)
	log := newLaneLogger("connections rejected")
	events := make(chan ConnectionEvent, 64)
	r := refusalRig(t, log, func(ev ConnectionEvent) { events <- ev })

	r.refuse(t, 1)
	sumEvents(t, events, 1)
	<-log.entered // the log lane is held
	r.refuse(t, 5)
	sumEvents(t, events, 5) // delivered while the Logger blocks

	close(log.gate)
	waitLogged(t, log, "connections rejected", 6)
	r.close(t)
	check()
}

// TestOBSR03BlockedObserverDoesNotHoldRejectionLog: while the observer
// blocks in the first ConnectionRejected, the entries of the refusals
// after it are written; the observer gets the rest, in one count, once it
// returns.
func TestOBSR03BlockedObserverDoesNotHoldRejectionLog(t *testing.T) {
	check := leakcheck.Check(t)
	log := newLaneLogger("")
	events := make(chan ConnectionEvent, 64)
	gate, entered := make(chan struct{}), make(chan struct{}, 1)
	var once sync.Once
	r := refusalRig(t, log, func(ev ConnectionEvent) {
		events <- ev
		once.Do(func() {
			entered <- struct{}{}
			<-gate
		})
	})

	r.refuse(t, 1)
	<-entered // the report lane is held
	r.refuse(t, 7)
	waitLogged(t, log, "connections rejected", 8)

	close(gate)
	sumEvents(t, events, 8)
	r.close(t)
	check()
}

// TestOBSR03ReportFailureLoggedOffTheReportLane: an observer that panics
// is logged by the log lane, with the number of such calls, and not on the
// report lane: while the Logger blocks, the report lane goes on with the
// next refusals.
func TestOBSR03ReportFailureLoggedOffTheReportLane(t *testing.T) {
	check := leakcheck.Check(t)
	log := newLaneLogger("connections rejected")
	events := make(chan ConnectionEvent, 64)
	var calls int
	var mu sync.Mutex
	r := refusalRig(t, log, func(ev ConnectionEvent) {
		mu.Lock()
		calls++
		first := calls == 1
		mu.Unlock()
		events <- ev
		if first {
			panic("observer fails")
		}
	})

	r.refuse(t, 1)
	sumEvents(t, events, 1) // the call that panics
	<-log.entered           // the log lane is held
	r.refuse(t, 3)
	sumEvents(t, events, 3) // the report lane went on

	close(log.gate)
	waitFor(t, func() bool { return len(log.lines("callback did not return normally")) == 1 })
	e := log.lines("callback did not return normally")[0]
	if !strings.Contains(e, "callback=Observer.Connection") || !strings.Contains(e, "value=observer fails") ||
		!strings.Contains(e, "count=1") {
		t.Fatalf("entry %q", e)
	}
	waitLogged(t, log, "connections rejected", 4)
	r.close(t)
	check()
}

// TestOBSR03ObserverGoexitKeepsReports: an observer that ends the
// goroutine of the report lane (runtime.Goexit) loses no report: a new
// goroutine reports the refusals after it, and the log lane logs the exit.
func TestOBSR03ObserverGoexitKeepsReports(t *testing.T) {
	check := leakcheck.Check(t)
	log := newLaneLogger("")
	events := make(chan ConnectionEvent, 64)
	var once sync.Once
	r := refusalRig(t, log, func(ev ConnectionEvent) {
		events <- ev
		once.Do(runtime.Goexit)
	})

	r.refuse(t, 1)
	sumEvents(t, events, 1)
	r.refuse(t, 4)
	sumEvents(t, events, 4)
	waitFor(t, func() bool { return len(log.lines("callback ended its goroutine")) == 1 })
	if e := log.lines("callback ended its goroutine")[0]; !strings.Contains(e, "callback=Observer.Connection") {
		t.Fatalf("entry %q", e)
	}
	r.close(t)
	check()
}

// TestOBSR03RejectionFloodBounded: a sustained flood of refusals while the
// observer and the Logger block adds no goroutine per refusal and nothing
// that grows with it (two counters per reason), the accept loop does not
// wait for either consumer, and once they return every refusal is
// reported and logged, in counts.
func TestOBSR03RejectionFloodBounded(t *testing.T) {
	check := leakcheck.Check(t)
	log := newLaneLogger("connections rejected")
	events := make(chan ConnectionEvent, 64)
	gate, entered := make(chan struct{}), make(chan struct{}, 1)
	var once sync.Once
	r := refusalRig(t, log, func(ev ConnectionEvent) {
		events <- ev
		once.Do(func() {
			entered <- struct{}{}
			<-gate
		})
	})

	r.refuse(t, 1)
	<-entered
	<-log.entered
	// Both lanes are held. Each offer below returns once the server has
	// closed the connection, so the accept loop has not waited.
	before := runtime.NumGoroutine()
	const flood = 2000
	r.refuse(t, flood)
	// The offers' own reader goroutines end as their connections close.
	waitFor(t, func() bool { return runtime.NumGoroutine() <= before+2 })
	r.srv.mu.Lock()
	toReport, toLog, reporting, logging := r.srv.toReport, r.srv.toLog, r.srv.reporting, r.srv.logging
	r.srv.mu.Unlock()
	// Each lane took the first refusal before it blocked; the flood is
	// counted on both.
	if toReport.pending != flood || toLog.pending != flood || !reporting || !logging {
		t.Fatalf("to report %+v, to log %+v, reporting %v, logging %v; want %d counted on each lane",
			toReport, toLog, reporting, logging, flood)
	}

	close(gate)
	close(log.gate)
	sumEvents(t, events, 1+flood)
	waitLogged(t, log, "connections rejected", 1+flood)
	r.close(t)
	check()
}

// TestOBSR03CloseWhileBothLanesBlock: Close returns while the observer and
// the Logger block on their lanes; once they return, the lanes deliver what
// was counted before the close, nothing after it is counted, and their
// goroutines end.
func TestOBSR03CloseWhileBothLanesBlock(t *testing.T) {
	check := leakcheck.Check(t)
	log := newLaneLogger("connections rejected")
	events := make(chan ConnectionEvent, 64)
	gate, entered := make(chan struct{}), make(chan struct{}, 1)
	var once sync.Once
	r := refusalRig(t, log, func(ev ConnectionEvent) {
		events <- ev
		once.Do(func() {
			entered <- struct{}{}
			<-gate
		})
	})

	r.refuse(t, 1)
	<-entered
	<-log.entered
	r.refuse(t, 3)

	closed := make(chan error, 1)
	go func() { closed <- r.srv.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close waited for a blocked lane")
	}
	if err := <-r.served; !errors.Is(err, ErrServerClosed) {
		t.Fatalf("Serve: %v", err)
	}

	close(gate)
	close(log.gate)
	sumEvents(t, events, 4)
	// The connection in the filter is rejected as the server closed.
	close(r.gate)
	for _, p := range r.peers {
		_ = p.Close()
	}
	if ev := recvEvent(t, events); ev.Reason != RejectServerClosed {
		t.Fatalf("event %+v, want RejectServerClosed", ev)
	}
	waitLogged(t, log, "connections rejected", 4)
	check()
	r.srv.mu.Lock()
	defer r.srv.mu.Unlock()
	if r.srv.reporting || r.srv.logging || r.srv.toReport.any() || r.srv.toLog.any() {
		t.Fatalf("after the lanes ended: reporting %v, logging %v, to report %+v, to log %+v",
			r.srv.reporting, r.srv.logging, r.srv.toReport, r.srv.toLog)
	}
}
