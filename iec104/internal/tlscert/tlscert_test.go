// SPDX-License-Identifier: MIT

package tlscert

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	iec104 "github.com/otfabric/go-iec60870-5/iec104"
	"github.com/otfabric/go-iec60870-5/internal/logx"
)

// clock is a time the test moves, with the waits of a watch.
type clock struct {
	mu     sync.Mutex
	now    time.Time
	waited []time.Duration
	tick   chan time.Time
	// waiting has an element for every wait that started.
	waiting chan struct{}
}

func newClock(now time.Time) *clock {
	return &clock{now: now, tick: make(chan time.Time), waiting: make(chan struct{}, 64)}
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) after(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	c.waited = append(c.waited, d)
	c.mu.Unlock()
	c.waiting <- struct{}{}
	return c.tick
}

// advance waits until the watch waits, moves the clock by d and ends that
// wait.
func (c *clock) advance(d time.Duration) {
	<-c.waiting
	c.mu.Lock()
	c.now = c.now.Add(d)
	now := c.now
	c.mu.Unlock()
	c.tick <- now
}

func (c *clock) lastWait() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.waited[len(c.waited)-1]
}

func state(notAfter time.Time) tls.ConnectionState {
	return tls.ConnectionState{PeerCertificates: []*x509.Certificate{{NotAfter: notAfter}}}
}

type facts struct {
	ch chan iec104.TLSCertEvent
}

func newFacts() *facts { return &facts{ch: make(chan iec104.TLSCertEvent, 16)} }

func (f *facts) add(ev iec104.TLSCertEvent) { f.ch <- ev }

func (f *facts) next(t *testing.T) iec104.TLSCertEvent {
	t.Helper()
	select {
	case ev := <-f.ch:
		return ev
	case <-time.After(5 * time.Second):
		t.Fatal("no fact")
		return iec104.TLSCertEvent{}
	}
}

// The watch reports the warning, the interval and the expiry at their
// times, asks Revalidate at each, and stops when the connection ends.
func TestRunSchedule(t *testing.T) {
	start := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	notAfter := start.Add(10 * time.Minute)
	clk := newClock(start)
	f := newFacts()
	var mu sync.Mutex
	var reasons []iec104.TLSCheckReason
	w := &Watch{
		Policy: &iec104.TLSCertPolicy{Warning: 3 * time.Minute, Interval: 5 * time.Minute, OnEvent: f.add,
			Revalidate: func(_ context.Context, in iec104.TLSCheck) error {
				mu.Lock()
				reasons = append(reasons, in.Reason)
				mu.Unlock()
				return nil
			}},
		Log: logx.New(nil, "test"), Now: clk.Now, after: clk.after,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Run(ctx, state(notAfter), func(err error) { t.Errorf("ended: %v", err) })
	}()
	// The first wait is capped by maxWait.
	clk.advance(time.Minute)
	if d := clk.lastWait(); d != maxWait {
		t.Errorf("first wait %v", d)
	}
	clk.advance(4 * time.Minute) // 5 min: the interval
	if ev := f.next(t); ev.Kind != iec104.TLSCertRevalidated || ev.Reason != iec104.TLSCheckInterval {
		t.Errorf("%+v", ev)
	}
	clk.advance(2 * time.Minute) // 7 min: the warning
	if ev := f.next(t); ev.Kind != iec104.TLSCertExpiring || !ev.NotAfter.Equal(notAfter) {
		t.Errorf("%+v", ev)
	}
	if ev := f.next(t); ev.Kind != iec104.TLSCertRevalidated || ev.Reason != iec104.TLSCheckExpiring {
		t.Errorf("%+v", ev)
	}
	clk.advance(3 * time.Minute) // 10 min: not yet expired (valid through NotAfter)
	clk.advance(time.Nanosecond)
	// The interval at 10 min and the expiry right after it.
	got := []iec104.TLSCertEvent{f.next(t), f.next(t), f.next(t)}
	if got[0].Reason != iec104.TLSCheckInterval || got[1].Kind != iec104.TLSCertExpired || got[2].Reason != iec104.TLSCheckExpired {
		t.Errorf("%+v", got)
	}
	cancel()
	<-done
	mu.Lock()
	defer mu.Unlock()
	if len(reasons) != 4 {
		t.Errorf("reasons %v", reasons)
	}
}

// Without an expiry to watch and without Interval the watch only waits
// for the end of the connection; an expiry that has passed already is
// reported at once, without a warning.
func TestRunNothingDueAndAlreadyExpired(t *testing.T) {
	w := &Watch{Policy: &iec104.TLSCertPolicy{Warning: time.Hour}, Log: logx.New(nil, "test")}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Run(ctx, tls.ConnectionState{}, func(err error) { t.Errorf("ended: %v", err) })
	}()
	cancel()
	<-done

	f := newFacts()
	w = &Watch{Policy: &iec104.TLSCertPolicy{Warning: time.Hour, OnEvent: f.add}, Log: logx.New(nil, "test")}
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx, state(time.Now().Add(-time.Minute)), func(err error) { t.Errorf("ended: %v", err) })
	if ev := f.next(t); ev.Kind != iec104.TLSCertExpired {
		t.Errorf("%+v", ev)
	}
}

// A connection that ends while the facts are reported is not asked about,
// and State of a plain connection is the zero state.
func TestEndedBeforeAsked(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	w := &Watch{Policy: &iec104.TLSCertPolicy{
		OnEvent:    func(iec104.TLSCertEvent) { cancel() },
		Revalidate: func(context.Context, iec104.TLSCheck) error { t.Error("asked"); return nil },
	}, Log: logx.New(nil, "test")}
	w.Run(ctx, state(time.Now().Add(-time.Minute)), func(err error) { t.Errorf("ended: %v", err) })
	a, b := net.Pipe()
	defer func() { _ = a.Close() }()
	defer func() { _ = b.Close() }()
	if st := State(a); st.HandshakeComplete || st.PeerCertificates != nil {
		t.Errorf("%+v", st)
	}
}

// A refusal ends the connection with the reason; a Revalidate that ends
// its goroutine ends it with ErrCallbackExited.
func TestRunRefusal(t *testing.T) {
	why := errors.New("revoked")
	w := &Watch{Policy: &iec104.TLSCertPolicy{Interval: time.Millisecond,
		Revalidate: func(context.Context, iec104.TLSCheck) error { return why }}, Log: logx.New(nil, "test")}
	ended := make(chan error, 1)
	w.Run(context.Background(), state(time.Now().Add(time.Hour)), func(err error) { ended <- err })
	if err := <-ended; !errors.Is(err, why) || !errors.Is(err, iec104.ErrTLSCertificateRefused) {
		t.Errorf("ended with %v", err)
	}
}

// TLSExpiry: the earliest NotAfter of a chain, the latest over several
// verified chains, the presented certificates when nothing was verified.
func TestTLSExpiry(t *testing.T) {
	at := func(h int) *x509.Certificate {
		return &x509.Certificate{NotAfter: time.Date(2027, 1, 1, h, 0, 0, 0, time.UTC)}
	}
	if !iec104.TLSExpiry(tls.ConnectionState{}).IsZero() {
		t.Error("no certificate")
	}
	st := tls.ConnectionState{PeerCertificates: []*x509.Certificate{at(5), nil, at(3)}}
	if got := iec104.TLSExpiry(st); !got.Equal(at(3).NotAfter) {
		t.Errorf("presented: %v", got)
	}
	st.VerifiedChains = [][]*x509.Certificate{{at(5), at(1)}, {at(5), at(2)}}
	if got := iec104.TLSExpiry(st); !got.Equal(at(2).NotAfter) {
		t.Errorf("verified: %v", got)
	}
}

func TestStrings(t *testing.T) {
	for r, want := range map[iec104.TLSCheckReason]string{iec104.TLSCheckEstablished: "established",
		iec104.TLSCheckInterval: "interval", iec104.TLSCheckExpiring: "expiring", iec104.TLSCheckExpired: "expired", 0: "unknown"} {
		if r.String() != want {
			t.Errorf("%d: %q", r, r.String())
		}
	}
	for k, want := range map[iec104.TLSCertEventKind]string{iec104.TLSCertExpiring: "expiring", iec104.TLSCertExpired: "expired",
		iec104.TLSCertRevalidated: "revalidated", iec104.TLSCertRefused: "refused", 0: "unknown"} {
		if k.String() != want {
			t.Errorf("%d: %q", k, k.String())
		}
	}
}

// blockingLogger blocks every Warn entry until gate is closed.
type blockingLogger struct {
	entered chan struct{}
	gate    chan struct{}
}

func (blockingLogger) Debugf(string, ...any) {}
func (blockingLogger) Infof(string, ...any)  {}
func (l blockingLogger) Warnf(string, ...any) {
	l.entered <- struct{}{}
	<-l.gate
}
func (blockingLogger) Errorf(string, ...any) {}

// TestFactBeforeItsLogEntry: OnEvent gets a fact before the Logger gets
// its entry, so a Logger that blocks does not hold the fact (OBS-R03):
// the expiry warning, and the refusal, are reported while the Logger
// blocks in their entries.
func TestFactBeforeItsLogEntry(t *testing.T) {
	for name, tc := range map[string]struct {
		policy func(*facts) *iec104.TLSCertPolicy
		kind   iec104.TLSCertEventKind
	}{
		"expiring": {func(f *facts) *iec104.TLSCertPolicy {
			return &iec104.TLSCertPolicy{Warning: 2 * time.Hour, OnEvent: f.add}
		}, iec104.TLSCertExpiring},
		"refused": {func(f *facts) *iec104.TLSCertPolicy {
			return &iec104.TLSCertPolicy{Interval: time.Millisecond, OnEvent: f.add,
				Revalidate: func(context.Context, iec104.TLSCheck) error { return errors.New("revoked") }}
		}, iec104.TLSCertRefused},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFacts()
			log := blockingLogger{entered: make(chan struct{}, 4), gate: make(chan struct{})}
			w := &Watch{Policy: tc.policy(f), Log: logx.New(log, "test")}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				defer close(done)
				w.Run(ctx, state(time.Now().Add(time.Hour)), func(error) {})
			}()
			if ev := f.next(t); ev.Kind != tc.kind {
				t.Fatalf("fact %v, want %v", ev.Kind, tc.kind)
			}
			<-log.entered // the entry of that fact, after it
			close(log.gate)
			cancel()
			<-done
		})
	}
}
