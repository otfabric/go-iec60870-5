// SPDX-License-Identifier: MIT

package sec

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-iec60870-5/asdu"
)

// Each step of the key management that needs random data from a
// configured Config.Rand, or that changes the keys, fails closed on its
// own: the message is discarded with ErrRandomSource or
// ErrKeyStoreUncertain, nothing is sent, and nothing of the procedure
// changes, so the same message, repeated once the random source answers or
// the store is reconciled, completes the procedure.

// randomPair is a pair whose stations both draw from a source of their
// own, with their events collected safely.
func randomPair(t *testing.T) (p *pair, ra, rb *gatedRand) {
	t.Helper()
	ra, rb = newGatedRand(), newGatedRand()
	p = newPair(t, nil)
	ca, cb := configs()
	for _, s := range []struct {
		st  *station
		cfg Config
		r   *gatedRand
	}{{p.a, ca, ra}, {p.b, cb, rb}} {
		ev := &events{}
		s.cfg.Rand, s.cfg.OnEvent, s.cfg.IgnoreValidity = s.r, ev.add, true
		e, err := New(s.cfg)
		if err != nil {
			t.Fatal(err)
		}
		s.st.e = e
	}
	return p, ra, rb
}

// setUncertain marks the outcome of e's last save as not known, as a Save
// abandoned at Settings.SaveTimeout leaves it (TestC9SaveThatCommitsAndHangs),
// or reconciles it.
func setUncertain(e *Endpoint, uncertain bool) {
	e.mu.Lock()
	e.uncertain = uncertain
	e.mu.Unlock()
}

func TestKeyManagementStepsFailClosed(t *testing.T) {
	const (
		noRandom = iota
		fenced
	)
	// The messages of the exchange, in order: an even one goes to the
	// controlled station, an odd one to the controlling station.
	names := []string{"association request", "association response", "update key change request",
		"update key change response", "session request", "session response", "session key change request",
		"session key change response"}
	for _, tc := range []struct {
		at    int
		fault int
	}{
		{1, noRandom}, // the controlling station's update key change random data
		{2, fenced},
		{3, fenced},
		{4, noRandom}, // the controlled station's session response random data
		{5, noRandom}, // the controlling station's new session keys
		{7, fenced},
	} {
		name := names[tc.at] + map[int]string{noRandom: " without random data", fenced: " while the store is uncertain"}[tc.fault]
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p, ra, rb := randomPair(t)
				a, b, now := p.a.e, p.b.e, p.now
				b.Up(now)
				out := a.Up(now)
				for i := range names {
					to, r := b, rb
					if i%2 == 1 {
						to, r = a, ra
					}
					if i == tc.at {
						synctest.Wait() // a refill of the pool in progress ends
						want := ErrKeyStoreUncertain
						if tc.fault == noRandom {
							want = ErrRandomSource
							drain(to)
							r.setFail(func() error { return errors.New("HSM unavailable") })
						} else {
							setUncertain(to, true)
						}
						discarded := to.Statistics()[StatDiscardedMessages]
						got, err := deliver(to, now, out)
						if !errors.Is(err, want) || len(got) != 0 {
							t.Fatalf("%s: %d segments sent, %v; want none and %v", names[i], len(got), err, want)
						}
						if n := to.Statistics()[StatDiscardedMessages]; n != discarded+1 {
							t.Fatalf("discarded messages %d, want %d", n, discarded+1)
						}
						if tc.fault == noRandom {
							r.setFail(nil)
							time.Sleep(to.cfg.Settings.RandTimeout) // past the pause after a failure
						} else {
							setUncertain(to, false)
						}
					}
					out = step(t, to, now, out)
				}
				if len(out) != 0 || !a.Ready() || !b.Ready() {
					t.Fatalf("no session after the repeated %s: %d segments left", names[tc.at], len(out))
				}
			})
		})
	}
}

// TestSessionInitiationWaitsForRandomData: a controlled station whose
// random source fails when it would ask for new session keys sends no
// Session Initiation Request, and sends it at a later call once the source
// answers.
func TestSessionInitiationWaitsForRandomData(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newGatedRand()
		p, _ := randPair(t, r, time.Second)
		p.up()
		p.mustReady()
		b := p.b.e
		b.Down()
		b.Up(p.now) // a new connection: the station asks for new keys soon
		p.now = p.now.Add(b.cfg.Settings.RequestTimeout)
		synctest.Wait()
		drain(b)
		r.setFail(func() error { return errors.New("HSM unavailable") })
		if out := b.Tick(p.now); len(out) != 0 {
			t.Fatalf("%d segments sent without random data", len(out))
		}
		r.setFail(nil)
		time.Sleep(b.cfg.Settings.RandTimeout) // past the pause after a failure
		out := b.Tick(p.now)
		if len(out) != 1 || asdu.TypeID(out[0][0]) != asdu.S_SI_NA_1 {
			t.Fatalf("after the source answers: %d segments, want one Session Initiation Request", len(out))
		}
	})
}
