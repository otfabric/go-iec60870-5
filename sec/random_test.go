// SPDX-License-Identifier: MIT

package sec

import (
	"bytes"
	"errors"
	mrand "math/rand/v2"
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
)

// Rows C1, C5, C7, C10 and C11 of the callback matrix (TESTING.md) for a
// configured Config.Rand: it is read outside the Endpoint's lock, one read
// at a time, a call waits for a read at most Settings.RandTimeout, a read
// that returns later is discarded, and an operation without random data
// fails closed.

// gatedRand is a random source the test controls: a deterministic stream
// whose reads can be held on a gate, fail, panic or end their goroutine.
type gatedRand struct {
	mu      sync.Mutex
	src     *mrand.ChaCha8
	reads   int
	hold    chan struct{} // the next read waits for it to close
	entered chan struct{} // closed when a held read waits
	fail    func() error  // every read does this while set
	given   [][]byte      // what each read returned
}

func newGatedRand() *gatedRand {
	return &gatedRand{src: mrand.NewChaCha8([32]byte{1, 2, 3})}
}

func (g *gatedRand) Read(p []byte) (int, error) {
	g.mu.Lock()
	g.reads++
	hold, entered, fail := g.hold, g.entered, g.fail
	g.hold = nil
	g.mu.Unlock()
	if hold != nil {
		close(entered)
		<-hold
	}
	if fail != nil {
		return 0, fail()
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	n, err := g.src.Read(p)
	g.given = append(g.given, bytes.Clone(p[:n]))
	return n, err
}

func (g *gatedRand) holdNext() (gate, entered chan struct{}) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.hold, g.entered = make(chan struct{}), make(chan struct{})
	return g.hold, g.entered
}

func (g *gatedRand) setFail(f func() error) {
	g.mu.Lock()
	g.fail = f
	g.mu.Unlock()
}

func (g *gatedRand) count() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.reads
}

// randPair is a pair whose controlled station draws from r, with its
// events collected safely; the controlling station uses crypto/rand.
func randPair(t *testing.T, r *gatedRand, timeout time.Duration) (*pair, *events) {
	t.Helper()
	p := newPair(t, func(a, b *Config) { a.IgnoreValidity, b.IgnoreValidity = true, true })
	ev := &events{}
	_, cb := configs()
	cb.Rand, cb.Settings.RandTimeout, cb.OnEvent, cb.IgnoreValidity = r, timeout, ev.add, true
	e, err := New(cb)
	if err != nil {
		t.Fatal(err)
	}
	p.b.e = e
	return p, ev
}

// drain empties the pool of e, as if its random data had been used.
func drain(e *Endpoint) {
	e.mu.Lock()
	clear(e.pool)
	e.pool = nil
	e.poolLen.Store(0)
	e.mu.Unlock()
}

// associationRequest returns the controlling station's first message.
func associationRequest(p *pair) [][]byte { return p.a.e.Up(p.now) }

// TestC1RandomSourceThatBlocks: a read of Config.Rand that does not return
// holds the call that needs random data only until RandTimeout, never the
// Endpoint's lock; the message is discarded with ErrRandomSource; a second
// such message is discarded at once while the read is still running (one
// read at a time); the read's data, returned after the bound, is
// discarded; with a source that answers, the association completes.
func TestC1RandomSourceThatBlocks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const timeout = 3 * time.Second
		r := newGatedRand()
		p, _ := randPair(t, r, timeout)
		p.b.e.Up(p.now)
		drain(p.b.e)
		reads := r.count()
		ar := associationRequest(p)

		gate, entered := r.holdNext()
		start := time.Now()
		res := make(chan error, 1)
		go func() {
			_, err := deliver(p.b.e, p.now, ar)
			res <- err
		}()
		<-entered
		synctest.Wait() // the call waits for the read, the read for the gate
		if st := p.b.e.Status(); st.Associated || time.Since(start) != 0 {
			t.Fatalf("Status while the read is held: %+v after %v", st, time.Since(start))
		}
		if err := <-res; !errors.Is(err, ErrRandomSource) {
			t.Fatalf("the message that needs random data: %v, want ErrRandomSource", err)
		}
		if waited := time.Since(start); waited != timeout {
			t.Fatalf("waited %v for the random source, want RandTimeout %v", waited, timeout)
		}
		if st := p.b.e.Status(); st.RandomAbandoned != 1 || st.Associated {
			t.Fatalf("after the bound: %+v", st)
		}

		before := time.Now()
		if _, err := deliver(p.b.e, p.now, ar); !errors.Is(err, ErrRandomSource) || time.Since(before) != 0 {
			t.Fatalf("again while the read runs: %v after %v; want ErrRandomSource at once", err, time.Since(before))
		}
		if n := r.count() - reads; n != 1 {
			t.Fatalf("%d reads of the random source, want one at a time", n)
		}

		close(gate)
		synctest.Wait()
		st := p.b.e.Status()
		if st.RandomAbandoned != 0 || st.RandomDiscarded != 1 {
			t.Fatalf("after the late read: %+v; want its data discarded", st)
		}
		// A fresh read may have refilled the pool; the late read's data
		// is not in it.
		r.mu.Lock()
		late := r.given[reads] // the held read: the reads before it each gave once
		r.mu.Unlock()
		p.b.e.mu.Lock()
		if bytes.Contains(p.b.e.pool, late[:32]) {
			t.Fatal("the pool holds data of the read that returned after the bound")
		}
		p.b.e.mu.Unlock()

		// The source answers now: the remote station repeats, and the
		// association completes with random data from the source.
		p.b.e.Up(p.now)
		p.send(p.a, ar)
		p.mustReady()
		if r.count() <= reads+1 {
			t.Fatalf("%d reads: the association did not use the configured source", r.count())
		}
	})
}

// TestC10RandomSourceThatFails: a source that returns an error, panics or
// ends its goroutine is reported (RANDOM_SOURCE_ERR) and ends nothing: the
// call returns, the message that needed random data is discarded with
// ErrRandomSource, nothing is associated (no other source is used), and
// the next read waits RandTimeout after the failure.
func TestC10RandomSourceThatFails(t *testing.T) {
	for name, fail := range map[string]func() error{
		"error":  func() error { return errors.New("HSM unavailable") },
		"panic":  func() error { panic("HSM driver") },
		"Goexit": func() error { runtime.Goexit(); return nil },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newGatedRand()
				r.setFail(fail)
				p, ev := randPair(t, r, time.Second)
				p.b.e.Up(p.now)
				ar := associationRequest(p)
				out, err := deliver(p.b.e, p.now, ar)
				if !errors.Is(err, ErrRandomSource) || len(out) != 0 {
					t.Fatalf("Receive: %d ASDUs, %v; want none and ErrRandomSource", len(out), err)
				}
				synctest.Wait()
				if !ev.has("RANDOM_SOURCE_ERR") {
					t.Fatal("the failure is not reported")
				}
				if st := p.b.e.Status(); st.Associated || st.RandomAbandoned != 0 {
					t.Fatalf("%+v", st)
				}
				reads := r.count()
				if _, err := deliver(p.b.e, p.now, ar); !errors.Is(err, ErrRandomSource) || r.count() != reads {
					t.Fatalf("right after the failure: %v, %d reads; want ErrRandomSource and no read", err, r.count()-reads)
				}
				time.Sleep(time.Second) // synctest: past the pause after a failure
				r.setFail(nil)
				p.b.e.Up(p.now)
				p.send(p.a, ar)
				p.mustReady()
			})
		})
	}
}

// TestC7RandomSourceThatAnswersWithinTheBound: a read that is slow but
// returns within RandTimeout is used: the call waits for it and the
// message is answered.
func TestC7RandomSourceThatAnswersWithinTheBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const timeout = 3 * time.Second
		r := newGatedRand()
		p, _ := randPair(t, r, timeout)
		p.b.e.Up(p.now)
		drain(p.b.e)
		ar := associationRequest(p)
		gate, entered := r.holdNext()
		res := make(chan [][]byte, 1)
		go func() {
			out, _ := deliver(p.b.e, p.now, ar)
			res <- out
		}()
		<-entered
		time.Sleep(timeout - time.Millisecond)
		close(gate)
		if out := <-res; len(out) == 0 {
			t.Fatal("not answered with random data that came within the bound")
		}
		if st := p.b.e.Status(); st.RandomDiscarded != 0 || st.RandomAbandoned != 0 {
			t.Fatalf("%+v", st)
		}
	})
}

// TestC10ControllingRandomSourceFails: a controlling station whose source
// fails does not start a session key change; the procedure fails with
// ErrRandomSource and is tried again later, and nothing panics.
func TestC10ControllingRandomSourceFails(t *testing.T) {
	check := leakcheck.Check(t)
	r := newGatedRand()
	p := newPair(t, func(a, _ *Config) { a.Rand = r })
	p.up()
	p.mustReady()
	r.setFail(func() error { return errors.New("HSM unavailable") })
	drain(p.a.e) // the key change needs a read
	if err := p.a.e.Renew(); err != nil {
		t.Fatal(err)
	}
	if out := p.a.e.Tick(p.now); len(out) != 0 {
		t.Fatalf("a session key change started without random data: %d ASDUs", len(out))
	}
	if err := p.a.e.Status().Err; !errors.Is(err, ErrRandomSource) {
		t.Fatalf("Status.Err = %v, want ErrRandomSource", err)
	}
	check()
}

// TestRandTimeoutSetting: RandTimeout defaults to DefaultRandTimeout and
// is validated.
func TestRandTimeoutSetting(t *testing.T) {
	if s := (Settings{}).withDefaults(Controlling); s.RandTimeout != DefaultRandTimeout {
		t.Fatalf("default %v", s.RandTimeout)
	}
	for _, d := range []time.Duration{-1, 2 * time.Hour} {
		if err := (Settings{RandTimeout: d}).validate(); !errors.Is(err, ErrConfig) {
			t.Fatalf("RandTimeout %v: %v", d, err)
		}
	}
}
