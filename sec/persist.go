// SPDX-License-Identifier: MIT

package sec

import (
	"errors"
	"fmt"
	"time"

	"github.com/otfabric/go-iec60870-5/internal/callback"
)

// Persistence of the association's State (a staged transaction).
//
// A change of the keys stages the new State with the next generation
// (save, under e.mu). The call that staged it persists it after releasing
// e.mu (unlock): KeyStore.Save runs on a goroutine of its own, one Save at
// a time per Endpoint, and the call waits for it at most
// Settings.SaveTimeout. A Save that returned, with or without an error,
// and one that panicked or ended its goroutine have a known outcome: the
// State is stored, or it is not (KEY_STORE_ERR). A Save that is still
// running at the bound has an unknown one: the Endpoint stops waiting,
// counts it as abandoned and becomes uncertain (KEY_STORE_UNCERTAIN).
//
// While a Save runs or the outcome is uncertain, a message that would
// change the keys (an Update Key Change or a Session Key Change, request
// or response) is discarded with ErrKeyStoreUncertain; the remote station
// repeats it. Uncertainty ends with reconciliation: a Save of the full,
// current State that returns nil (KEY_STORE_RECONCILED). When the
// abandoned Save returns, its outcome settles it, or the Endpoint writes
// the full State again; while it stays uncertain, the next call of the
// Endpoint after another SaveTimeout writes it again. A KeyStore that also
// implements FencedKeyStore is written with SaveNewer, so that a write
// that reaches the store late never replaces a newer State.

// DefaultSaveTimeout is the default of [Settings.SaveTimeout].
const DefaultSaveTimeout = time.Second

var (
	// ErrKeyStoreUncertain reports a key management message discarded
	// because the outcome of saving the association is not known yet (a
	// KeyStore.Save still runs or ran past Settings.SaveTimeout). The
	// remote station repeats it once the save has been reconciled.
	ErrKeyStoreUncertain = errors.New("sec: saving the association has not been confirmed")

	// ErrStaleState is what a [FencedKeyStore] returns from SaveNewer when
	// the State it holds is as new as the one given, or newer.
	ErrStaleState = errors.New("sec: a newer state of the association is stored")
)

// errSaveExited is the outcome of a KeyStore.Save that ended its goroutine
// (runtime.Goexit): nothing is known to be stored.
var errSaveExited = errors.New("sec: KeyStore.Save ended its goroutine")

// FencedKeyStore is a [KeyStore] that can make a write conditional on the
// generation it replaces. An Endpoint whose Store implements it saves
// with SaveNewer instead of Save. [MemoryStore] does not implement it, so
// that a store that embeds MemoryStore and overrides Save keeps being
// called through Save.
type FencedKeyStore interface {
	KeyStore
	// SaveNewer stores s only if s.Generation is greater than the
	// Generation of the State the store holds (zero when it holds none),
	// atomically with that comparison, and returns ErrStaleState
	// otherwise. It is how a write that reaches the store after a newer
	// one is kept from replacing it.
	SaveNewer(s State) error
}

// saveJob is one call of KeyStore.Save. finished and abandoned are under
// the Endpoint's mu.
type saveJob struct {
	st                  State
	done                chan struct{} // closed once the call has returned
	err                 error
	finished, abandoned bool
}

// save stages the State for persistence: the call that holds e.mu saves
// it after releasing the lock. A candidate (see bind.go) saves nothing.
// The caller holds e.mu.
func (e *Endpoint) save() {
	if e.parent != nil {
		return
	}
	e.gen++
	st := e.st.clone()
	st.Generation = e.gen
	e.staged = &st
}

// nextSave starts the save of the staged State, unless a save runs; while
// the outcome of an earlier one is uncertain it stages the current State
// again once SaveTimeout has passed since the last attempt. The caller
// holds e.mu and calls await with the result after releasing it.
func (e *Endpoint) nextSave() *saveJob {
	if e.saving {
		return nil
	}
	if e.staged == nil && e.uncertain && !time.Now().Before(e.retrySave) {
		e.save()
	}
	if e.staged == nil {
		return nil
	}
	j := &saveJob{st: *e.staged, done: make(chan struct{})}
	e.staged, e.saving = nil, true
	e.retrySave = time.Now().Add(e.cfg.Settings.SaveTimeout)
	go e.runSave(j)
	return j
}

// runSave calls the store for j. When the caller stopped waiting before
// it returned, the outcome is settled here.
func (e *Endpoint) runSave(j *saveJob) {
	var err error
	normal := false
	defer func() {
		if !normal {
			// runtime.Goexit: callback.Call cannot report it.
			err = errSaveExited
		}
		e.mu.Lock()
		j.err, j.finished = err, true
		if j.abandoned {
			e.abandonedSaves--
			e.settle(j)
			e.unlock()
		} else {
			e.mu.Unlock()
		}
		close(j.done)
	}()
	if cerr := callback.Call(e.log.Security(), "sec.KeyStore.Save", func() { err = e.store(j.st) }); cerr != nil {
		err = cerr
	}
	normal = true
}

func (e *Endpoint) store(st State) error {
	if f, ok := e.cfg.Store.(FencedKeyStore); ok {
		return f.SaveNewer(st)
	}
	return e.cfg.Store.Save(st)
}

// await waits for j at most SaveTimeout and settles it, or leaves it
// abandoned and the association uncertain. It is called without e.mu.
func (e *Endpoint) await(j *saveJob) {
	t := time.NewTimer(e.cfg.Settings.SaveTimeout)
	select {
	case <-j.done:
	case <-t.C:
	}
	t.Stop()
	e.mu.Lock()
	if j.finished {
		e.settle(j)
	} else {
		j.abandoned, e.uncertain = true, true
		e.abandonedSaves++
		e.pendingEvents = append(e.pendingEvents, Event{Stat: NumStats, Mnemonic: "KEY_STORE_UNCERTAIN", Severity: Alarm,
			Err: fmt.Errorf("%w: KeyStore.Save did not return within %v", ErrKeyStoreUncertain, e.cfg.Settings.SaveTimeout)})
	}
	e.unlock()
}

// settle records the known outcome of j. The caller holds e.mu.
func (e *Endpoint) settle(j *saveJob) {
	e.saving = false
	if j.err != nil {
		e.pendingEvents = append(e.pendingEvents, Event{Stat: NumStats, Mnemonic: "KEY_STORE_ERR", Severity: Alarm,
			Err: fmt.Errorf("sec: saving the association: %w", j.err)})
		return
	}
	if e.uncertain && e.staged == nil {
		// What the store holds is the current State.
		e.uncertain = false
		e.pendingEvents = append(e.pendingEvents, Event{Stat: NumStats, Mnemonic: "KEY_STORE_RECONCILED", Severity: Notice})
		e.notify()
	}
}

// keysFenced reports whether a change of the keys must wait: a save of
// the association runs or its outcome is uncertain. The caller holds the
// mu of the Endpoint (of its parent, for a candidate).
func (e *Endpoint) keysFenced() bool {
	r := e
	if e.parent != nil {
		r = e.parent
	}
	return r.saving || r.uncertain
}

// refuseKeyChange discards a key management message that would change the
// keys while they are fenced.
func (e *Endpoint) refuseKeyChange(what string) ([]byte, error) {
	e.inc(StatDiscardedMessages, nil)
	return nil, fmt.Errorf("%w: %s discarded", ErrKeyStoreUncertain, what)
}
