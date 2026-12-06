// SPDX-License-Identifier: MIT

package sec

import (
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-iec60870-5/internal/lane"
	"github.com/otfabric/go-iec60870-5/internal/testutil/leakcheck"
)

// Rows C1, C2, C9, C10 and C11 of the callback matrix (TESTING.md) for
// KeyStore.Save: it runs outside the Endpoint's lock, one call at a time,
// the caller waits for it within Settings.SaveTimeout, and a save whose
// outcome is not known fences the keys until it is reconciled.

// gatedStore is a KeyStore over a MemoryStore whose Save can be held on a
// gate the test opens (after writing, before writing, or instead of
// writing, to fail then), and can fail, panic, end its goroutine or call
// back into the Endpoint.
type gatedStore struct {
	mem MemoryStore

	mu      sync.Mutex
	saves   []State       // every State given to Save, in order
	hold    chan struct{} // the next Save waits for it to close
	mode    holdMode
	entered chan struct{} // closed when a held Save waits
	fail    func() error  // the next Save does this instead of writing
	during  func()        // every Save calls it first
}

type holdMode int

const (
	writeThenHold holdMode = iota // the write reaches the store, then Save hangs
	holdThenWrite                 // Save hangs, then writes
	holdThenFail                  // Save hangs, then fails without writing
)

func (g *gatedStore) Load() (State, bool, error) { return g.mem.Load() }

func (g *gatedStore) Save(s State) error { return g.save(s, g.mem.Save) }

func (g *gatedStore) save(s State, write func(State) error) error {
	g.mu.Lock()
	g.saves = append(g.saves, s)
	hold, mode, entered, fail, during := g.hold, g.mode, g.entered, g.fail, g.during
	g.hold, g.fail = nil, nil
	g.mu.Unlock()
	if during != nil {
		during()
	}
	if fail != nil {
		return fail()
	}
	if hold == nil {
		return write(s)
	}
	var err error
	if mode == writeThenHold {
		err = write(s)
	}
	close(entered)
	<-hold
	switch mode {
	case writeThenHold: // written before the hold
	case holdThenWrite:
		err = write(s)
	case holdThenFail:
		err = errors.New("database down")
	}
	return err
}

// holdNext makes the next Save wait for the returned gate in mode;
// entered closes when it waits.
func (g *gatedStore) holdNext(mode holdMode) (gate, entered chan struct{}) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.hold, g.mode, g.entered = make(chan struct{}), mode, make(chan struct{})
	return g.hold, g.entered
}

func (g *gatedStore) count() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.saves)
}

// fencedStore is a gatedStore that is a FencedKeyStore.
type fencedStore struct {
	gatedStore
	wmu sync.Mutex // makes the comparison and the write one step
}

func (f *fencedStore) SaveNewer(s State) error {
	return f.save(s, func(s State) error {
		f.wmu.Lock()
		defer f.wmu.Unlock()
		if cur, ok, _ := f.mem.Load(); ok && cur.Generation >= s.Generation {
			return ErrStaleState
		}
		return f.mem.Save(s)
	})
}

// events collects the events of an Endpoint, on its goroutine.
type events struct {
	mu  sync.Mutex
	evs []Event
}

func (v *events) add(e Event) { v.mu.Lock(); v.evs = append(v.evs, e); v.mu.Unlock() }

// has reports whether an event with mnemonic was told, once every
// Endpoint has told what it queued.
func (v *events) has(mnemonic string) bool {
	lane.Settle()
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, e := range v.evs {
		if e.Mnemonic == mnemonic {
			return true
		}
	}
	return false
}

// storePair is a pair whose controlled station saves to store, with its
// events collected safely, and which is ready.
func storePair(t *testing.T, store KeyStore, timeout time.Duration) (*pair, *events) {
	t.Helper()
	// The tests in a synctest bubble run in the year 2000, before the
	// certificates of the test identities are valid.
	p := newPair(t, func(a, b *Config) {
		b.Store, b.Settings.SaveTimeout = store, timeout
		a.IgnoreValidity, b.IgnoreValidity = true, true
	})
	ev := &events{}
	_, cb := configs()
	cb.Store, cb.Settings.SaveTimeout, cb.OnEvent, cb.IgnoreValidity = store, timeout, ev.add, true
	e, err := New(cb)
	if err != nil {
		t.Fatal(err)
	}
	p.b.e = e
	p.up()
	p.mustReady()
	return p, ev
}

// renew starts a session key change and runs it up to the controlled
// station's answer to the Session Key Change Request, which it returns
// with the error of that Receive.
func renew(t *testing.T, p *pair) (out [][]byte, err error) {
	t.Helper()
	if err := p.a.e.Renew(); err != nil {
		t.Fatal(err)
	}
	sp, _ := deliver(p.b.e, p.now, p.a.e.Tick(p.now))
	kh, _ := deliver(p.a.e, p.now, sp)
	return deliver(p.b.e, p.now, kh)
}

// TestC9SaveThatCommitsAndHangs: a Save that writes and then does not
// return within SaveTimeout leaves the association uncertain: the call
// that changed the keys returns at the bound, the save is counted as
// abandoned, and a further key change is discarded with
// ErrKeyStoreUncertain. When the save returns, the association is
// reconciled and the next key change is saved.
func TestC9SaveThatCommitsAndHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const timeout = 5 * time.Second
		g := &gatedStore{}
		p, ev := storePair(t, g, timeout)
		before := g.count()
		changes := p.b.count(StatSuccessfulSessionKeyChanges)

		gate, entered := g.holdNext(writeThenHold)
		start := time.Now()
		out, err := renew(t, p)
		if err != nil {
			t.Fatalf("the key change that is saved: %v", err)
		}
		<-entered
		if waited := time.Since(start); waited != timeout {
			t.Fatalf("the key change waited %v for Save, want SaveTimeout %v", waited, timeout)
		}
		st := p.b.e.Status()
		if !st.StoreUncertain || st.SavesAbandoned != 1 || !ev.has("KEY_STORE_UNCERTAIN") {
			t.Fatalf("after the bound: %+v, uncertain event %v", st, ev.has("KEY_STORE_UNCERTAIN"))
		}
		if got := p.b.count(StatSuccessfulSessionKeyChanges); got != changes+1 {
			t.Fatalf("session key changes %d, want %d", got, changes+1)
		}
		p.send(p.b, out)
		p.run()
		if !p.ready() {
			t.Fatal("the session the uncertain save is about is not in use")
		}

		// The next key change is fenced, and no Save starts for it.
		_, err = renew(t, p)
		if !errors.Is(err, ErrKeyStoreUncertain) {
			t.Fatalf("a key change while uncertain: %v, want ErrKeyStoreUncertain", err)
		}
		if got := p.b.count(StatSuccessfulSessionKeyChanges); got != changes+1 {
			t.Fatalf("a fenced key change was taken: %d changes", got)
		}
		if g.count() != before+1 {
			t.Fatalf("%d saves while one was in flight, want %d", g.count(), before+1)
		}

		close(gate)
		synctest.Wait()
		st = p.b.e.Status()
		if st.StoreUncertain || st.SavesAbandoned != 0 || !ev.has("KEY_STORE_RECONCILED") {
			t.Fatalf("after the save returned: %+v", st)
		}
		stored, _, _ := g.mem.Load()
		if stored.Generation != g.saves[len(g.saves)-1].Generation {
			t.Fatalf("stored generation %d, last saved %d", stored.Generation, g.saves[len(g.saves)-1].Generation)
		}

		// The controlling station repeats; the change is taken and saved.
		if !p.until(func() bool { return p.b.count(StatSuccessfulSessionKeyChanges) == changes+2 && p.ready() }, time.Minute) {
			t.Fatalf("no key change after reconciliation: %+v %v", p.b.e.Status(), p.b.errs)
		}
		if g.count() != before+2 {
			t.Fatalf("%d saves, want %d", g.count(), before+2)
		}
		if last, _, _ := g.mem.Load(); last.Generation <= stored.Generation {
			t.Fatalf("generation %d after %d", last.Generation, stored.Generation)
		}
	})
}

// TestC9SaveThatDoesNotWriteAndHangs: a Save that does not write and does
// not return within SaveTimeout, then fails, leaves the association
// uncertain until the Endpoint has written the full current state again.
func TestC9SaveThatDoesNotWriteAndHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := &gatedStore{}
		p, ev := storePair(t, g, time.Second)
		gate, entered := g.holdNext(holdThenFail)
		if _, err := renew(t, p); err != nil {
			t.Fatal(err)
		}
		<-entered
		if !p.b.e.Status().StoreUncertain {
			t.Fatal("not uncertain after the bound")
		}
		close(gate) // the held Save fails: it wrote nothing
		synctest.Wait()
		st := p.b.e.Status()
		if st.SavesAbandoned != 0 || !ev.has("KEY_STORE_ERR") {
			t.Fatalf("abandoned %d after it returned; KEY_STORE_ERR %v", st.SavesAbandoned, ev.has("KEY_STORE_ERR"))
		}
		// The Endpoint wrote the full state again, which the store took.
		if st.StoreUncertain || !ev.has("KEY_STORE_RECONCILED") {
			t.Fatalf("not reconciled by a rewrite: %+v", st)
		}
		stored, ok, _ := g.mem.Load()
		p.b.e.mu.Lock()
		cur := p.b.e.st
		p.b.e.mu.Unlock()
		if !ok || stored.ControlKey == nil || string(stored.ControlKey) != string(cur.ControlKey) {
			t.Fatal("the store does not hold the current session keys")
		}
	})
}

// TestC10SaveThatFails: a Save that returns an error, panics or ends its
// goroutine has a known outcome: KEY_STORE_ERR is reported, the keys are
// not fenced, and the next key change is taken.
func TestC10SaveThatFails(t *testing.T) {
	for name, fail := range map[string]func() error{
		"error":  func() error { return errors.New("full") },
		"panic":  func() error { panic("store broke") },
		"Goexit": func() error { runtime.Goexit(); return nil },
	} {
		t.Run(name, func(t *testing.T) {
			check := leakcheck.Check(t)
			g := &gatedStore{}
			p, ev := storePair(t, g, time.Minute)
			changes := p.b.count(StatSuccessfulSessionKeyChanges)
			g.mu.Lock()
			g.fail = fail
			g.mu.Unlock()
			out, err := renew(t, p)
			if err != nil {
				t.Fatal(err)
			}
			if st := p.b.e.Status(); st.StoreUncertain || st.SavesAbandoned != 0 || !ev.has("KEY_STORE_ERR") {
				t.Fatalf("%+v, KEY_STORE_ERR %v", st, ev.has("KEY_STORE_ERR"))
			}
			p.send(p.b, out)
			p.mustReady()
			if _, err := renew(t, p); err != nil {
				t.Fatalf("the next key change: %v", err)
			}
			if got := p.b.count(StatSuccessfulSessionKeyChanges); got != changes+2 {
				t.Fatalf("session key changes %d, want %d", got, changes+2)
			}
			check()
		})
	}
}

// TestC2SaveCallsTheEndpoint: Save may call the Endpoint it saves for; it
// is not called under the Endpoint's lock.
func TestC2SaveCallsTheEndpoint(t *testing.T) {
	check := leakcheck.Check(t)
	g := &gatedStore{}
	var e *Endpoint
	var seen []Status
	g.during = func() {
		if e != nil {
			seen = append(seen, e.Status())
			_ = e.Statistics()
		}
	}
	p, _ := storePair(t, g, time.Minute)
	e = p.b.e
	if _, err := renew(t, p); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 1 || !seen[0].Associated {
		t.Fatalf("Status from Save: %+v", seen)
	}
	check()
}

// TestC1SaveDoesNotHoldTheEndpoint: while a Save is held, the Endpoint
// answers other calls at once (Status, Protect, Detach of another
// connection); the call that changed the keys waits for the Save only.
func TestC1SaveDoesNotHoldTheEndpoint(t *testing.T) {
	check := leakcheck.Check(t)
	g := &gatedStore{}
	p, _ := storePair(t, g, time.Hour)
	gate, entered := g.holdNext(holdThenWrite)
	if err := p.a.e.Renew(); err != nil {
		t.Fatal(err)
	}
	sp, _ := deliver(p.b.e, p.now, p.a.e.Tick(p.now))
	kh, _ := deliver(p.a.e, p.now, sp)
	done := make(chan error, 1)
	go func() {
		_, err := deliver(p.b.e, p.now, kh)
		done <- err
	}()
	<-entered
	if st := p.b.e.Status(); !st.Associated || st.StoreUncertain {
		t.Fatalf("Status while Save is held: %+v", st)
	}
	if _, err := p.b.e.Protect(p.now, appData); err != nil {
		t.Fatalf("Protect while Save is held: %v", err)
	}
	p.b.e.Detach(new(int)) // not the owner: ignored, but takes the lock
	select {
	case err := <-done:
		t.Fatalf("the key change returned before its Save: %v", err)
	default:
	}
	close(gate)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	check()
}

// TestC9FencedStoreGenerations: a FencedKeyStore is written with SaveNewer
// and increasing generations, also across a restart (New continues from
// the generation it loaded); a write that is not newer than what the store
// holds does not replace it; MemoryStore is not a FencedKeyStore.
func TestC9FencedStoreGenerations(t *testing.T) {
	f := &fencedStore{}
	p, _ := storePair(t, f, time.Minute)
	if _, err := renew(t, p); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	saves := append([]State(nil), f.saves...)
	f.mu.Unlock()
	for i := 1; i < len(saves); i++ {
		if saves[i].Generation <= saves[i-1].Generation {
			t.Fatalf("generations %d then %d", saves[i-1].Generation, saves[i].Generation)
		}
	}
	last := saves[len(saves)-1]
	stored, _, _ := f.mem.Load()
	if stored.Generation != last.Generation {
		t.Fatalf("stored %d, last %d", stored.Generation, last.Generation)
	}
	// A write that reaches the store late does not replace newer state.
	if err := f.SaveNewer(saves[0]); !errors.Is(err, ErrStaleState) {
		t.Fatalf("an older write: %v, want ErrStaleState", err)
	}
	if cur, _, _ := f.mem.Load(); cur.Generation != last.Generation {
		t.Fatalf("an older write replaced generation %d with %d", last.Generation, cur.Generation)
	}
	var plain KeyStore = &MemoryStore{}
	if _, ok := plain.(FencedKeyStore); ok {
		t.Fatal("MemoryStore is a FencedKeyStore: a store embedding it would bypass its own Save")
	}

	// A restarted station continues from the stored generation.
	_, cb := configs()
	cb.Store = f
	e, err := New(cb)
	if err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	e.save()
	next := e.staged.Generation
	e.unlock()
	if next != last.Generation+1 {
		t.Fatalf("generation after a restart %d, want %d", next, last.Generation+1)
	}
}

// TestSaveTimeoutSetting: SaveTimeout defaults to DefaultSaveTimeout and
// is validated.
func TestSaveTimeoutSetting(t *testing.T) {
	if s := (Settings{}).withDefaults(Controlled); s.SaveTimeout != DefaultSaveTimeout {
		t.Fatalf("default %v", s.SaveTimeout)
	}
	for _, d := range []time.Duration{-1, 2 * time.Hour} {
		if err := (Settings{SaveTimeout: d}).validate(); !errors.Is(err, ErrConfig) {
			t.Fatalf("SaveTimeout %v: %v", d, err)
		}
	}
}

// TestC10EventHandlerThatEndsItsGoroutine: an OnEvent that ends its
// goroutine (runtime.Goexit) on the event of a session key change whose
// save the same call started leaves that save settled: once Save has
// returned, the keys are not fenced and the next key change is taken.
// OnEvent runs on the Endpoint's goroutine for events, so the call itself
// returns; the test drops its answer.
func TestC10EventHandlerThatEndsItsGoroutine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := &gatedStore{}
		p, _ := storePair(t, g, time.Minute)
		saves := g.count()
		var armed atomic.Bool
		armed.Store(true)
		p.b.e.cfg.OnEvent = func(e Event) {
			if armed.Load() && e.Mnemonic == "SKEY_PROC_SUCC" {
				runtime.Goexit()
			}
		}
		returned := make(chan struct{})
		go func() {
			defer close(returned)
			_, _ = renew(t, p)
		}()
		<-returned
		armed.Store(false)
		synctest.Wait() // the Save, on its own goroutine, has returned
		if g.count() == saves {
			t.Fatal("no save ran")
		}
		// The answer was dropped: the controlling station times out and
		// the pair recovers.
		if !p.until(p.ready, time.Hour) {
			t.Fatal("the pair is not ready again")
		}
		changes := p.b.count(StatSuccessfulSessionKeyChanges)
		out, err := renew(t, p)
		if err != nil {
			t.Fatalf("the next session key change: %v (status %+v)", err, p.b.e.Status())
		}
		p.send(p.b, out)
		p.mustReady()
		if got := p.b.count(StatSuccessfulSessionKeyChanges); got != changes+1 {
			t.Fatalf("session key changes %d, want %d", got, changes+1)
		}
	})
}

// TestC10EventHandlerThatEndsItsGoroutineWhileTheSaveHangs: an OnEvent
// that ends its goroutine while the save the same call started does not
// return leaves that save waited for at most SaveTimeout by the call and
// reported:
// Status shows it unconfirmed (StoreUncertain, SavesAbandoned), and once
// Save returns the association is reconciled and the next key change is
// taken.
func TestC10EventHandlerThatEndsItsGoroutineWhileTheSaveHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const timeout = 5 * time.Second
		g := &gatedStore{}
		p, ev := storePair(t, g, timeout)
		var armed atomic.Bool
		armed.Store(true)
		p.b.e.cfg.OnEvent = func(e Event) {
			ev.add(e)
			if armed.Load() && e.Mnemonic == "SKEY_PROC_SUCC" {
				runtime.Goexit()
			}
		}
		gate, entered := g.holdNext(writeThenHold)
		returned := make(chan struct{})
		start := time.Now()
		go func() {
			defer close(returned)
			_, _ = renew(t, p)
		}()
		<-entered
		<-returned
		armed.Store(false)
		if waited := time.Since(start); waited != timeout {
			t.Fatalf("the call returned after %v, want SaveTimeout %v", waited, timeout)
		}
		if st := p.b.e.Status(); !st.StoreUncertain || st.SavesAbandoned != 1 || !ev.has("KEY_STORE_UNCERTAIN") {
			t.Fatalf("after the bound: %+v, uncertain event %v", st, ev.has("KEY_STORE_UNCERTAIN"))
		}
		close(gate)
		synctest.Wait()
		if st := p.b.e.Status(); st.StoreUncertain || st.SavesAbandoned != 0 || !ev.has("KEY_STORE_RECONCILED") {
			t.Fatalf("after the save returned: %+v", st)
		}
		if !p.until(p.ready, time.Hour) {
			t.Fatal("the pair is not ready again")
		}
		changes := p.b.count(StatSuccessfulSessionKeyChanges)
		out, err := renew(t, p)
		if err != nil {
			t.Fatalf("the next session key change: %v (status %+v)", err, p.b.e.Status())
		}
		p.send(p.b, out)
		p.mustReady()
		if got := p.b.count(StatSuccessfulSessionKeyChanges); got != changes+1 {
			t.Fatalf("session key changes %d, want %d", got, changes+1)
		}
	})
}
